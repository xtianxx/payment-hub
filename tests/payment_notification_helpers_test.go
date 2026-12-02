//go:build integration

package tests

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"payment-hub/internal/notification"
	"payment-hub/internal/payment"
	"payment-hub/internal/testcontrol"
	"payment-hub/tests/harness"
)

const (
	notificationDestinationsEnvName = "PAYMENT_HUB_NOTIFICATION_DESTINATIONS"

	notificationDeliveryBudget = 10 * time.Second
	notificationRetryBudget    = 15 * time.Second
	notificationFinalBudget    = 60 * time.Second
	notificationPollInterval   = 10 * time.Millisecond
)

type notificationDestination struct {
	URL string `json:"url"`
	Key string `json:"key"`
}

func notificationNewKey(t *testing.T, label string) string {
	t.Helper()
	return "fake-notify-key-" + label + "-" + us1Epoch(t)
}

func notificationDestinationsJSON(t *testing.T, destinations map[string]notificationDestination) string {
	t.Helper()
	encoded, err := json.Marshal(destinations)
	if err != nil {
		t.Fatal("notification destination fixture encoding failed")
	}
	return string(encoded)
}

// notificationEnvRaw appends the destination value verbatim. It is needed for
// empty and invalid configuration cases that cannot be represented by a
// map-derived value.
func notificationEnvRaw(base []string, value string) []string {
	return append(base, notificationDestinationsEnvName+"="+value)
}

func notificationEnvFor(t *testing.T, base []string, destinations map[string]notificationDestination) []string {
	t.Helper()
	return append(base, notificationDestinationsEnvName+"="+notificationDestinationsJSON(t, destinations))
}

func notificationBeginArtifacts(t *testing.T, repoRoot string) *harness.Artifacts {
	t.Helper()
	artifacts, err := harness.BeginArtifacts(harness.ArtifactConfig{
		Root:       t.TempDir(),
		SourceRoot: repoRoot,
		RunID:      us1Epoch(t),
	})
	if err != nil {
		t.Fatal("notification artifacts begin failed")
	}
	t.Cleanup(func() {
		if _, err := artifacts.Finish(); err != nil {
			// Artifact completion is not a notification assertion. The source
			// manifest can also change while a parallel implementation lane is
			// writing, so surface it as diagnostics rather than a test failure.
			t.Logf("notification artifacts finish diagnostic: %v", err)
		}
	})
	return artifacts
}

func notificationStartObserver(t *testing.T, runID, epoch, socket string) *harness.Observer {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), us1BarrierBudget)
	defer cancel()
	observer, err := harness.StartObserver(ctx, harness.ObserverConfig{
		Socket:         socket,
		RunID:          runID,
		Epoch:          epoch,
		BarrierTimeout: us1BarrierBudget,
		Version:        testcontrol.Version2,
	})
	if err != nil || observer == nil {
		t.Fatal("notification v2 observer start failed")
	}
	t.Cleanup(func() { us1CloseObserver(t, observer) })
	return observer
}

func notificationStartApp(t *testing.T, artifacts *harness.Artifacts, binary, repoRoot, dsn, runID, epoch, socket, clientID string, generation uint64, env []string, lifetime time.Duration) (*harness.Process, string) {
	t.Helper()
	addr := us1FreeLoopbackAddr(t)
	base := us1AppEnv(t, dsn, addr, clientID, socket, runID, epoch, generation)
	base = append(base, "PAYMENT_HUB_TEST_CONTROL_VERSION=2")
	base = append(base, env...)
	process := us1StartApplication(t, artifacts, binary, repoRoot, generation, base, 10*time.Second, lifetime)
	us1WaitReady(t, addr)
	return process, addr
}

type notificationCaptureRequest struct {
	Method string
	Path   string
	Header http.Header
	Body   []byte
	At     time.Time
	Parsed notification.Message
}

type notificationCapture struct {
	mu       sync.Mutex
	requests []notificationCaptureRequest
}

func (capture *notificationCapture) add(request notificationCaptureRequest) {
	capture.mu.Lock()
	defer capture.mu.Unlock()
	capture.requests = append(capture.requests, request)
}

func (capture *notificationCapture) snapshot() []notificationCaptureRequest {
	capture.mu.Lock()
	defer capture.mu.Unlock()
	requests := make([]notificationCaptureRequest, len(capture.requests))
	copy(requests, capture.requests)
	return requests
}

func (capture *notificationCapture) count() int {
	capture.mu.Lock()
	defer capture.mu.Unlock()
	return len(capture.requests)
}

func notificationCaptureHandler(next http.Handler, capture *notificationCapture) http.Handler {
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		var raw []byte
		if request.Body != nil {
			body, err := io.ReadAll(io.LimitReader(request.Body, 8192))
			if err == nil {
				raw = body
			}
			request.Body = io.NopCloser(bytes.NewReader(raw))
		}
		var parsed notification.Message
		_ = json.Unmarshal(raw, &parsed)
		capture.add(notificationCaptureRequest{
			Method: request.Method,
			Path:   request.URL.Path,
			Header: request.Header.Clone(),
			Body:   raw,
			At:     time.Now(),
			Parsed: parsed,
		})
		next.ServeHTTP(writer, request)
	})
}

type notificationReceiver struct {
	handler *harness.NotificationReceiver
	capture *notificationCapture
	server  *httptest.Server
}

type notificationReceiverOptions struct {
	BeforeAccept func(context.Context, notification.Message) bool
	AfterCommit  func(context.Context, notification.Message) bool
}

func (receiver *notificationReceiver) URL() string { return receiver.server.URL + "/notify" }

func notificationStartReceiver(t *testing.T, fixture *harness.NotificationFixture, clientID, key string, options ...notificationReceiverOptions) *notificationReceiver {
	t.Helper()
	handler := fixture.Receiver(clientID, []byte(key))
	if len(options) > 0 {
		// Hooks are installed before the server goroutine exists. Callers keep
		// dynamic state inside their closures; the fields themselves are never
		// written after the receiver starts.
		handler.BeforeAccept = options[0].BeforeAccept
		handler.AfterCommit = options[0].AfterCommit
	}
	capture := &notificationCapture{}
	server := httptest.NewServer(notificationCaptureHandler(handler, capture))
	t.Cleanup(server.Close)
	return &notificationReceiver{handler: handler, capture: capture, server: server}
}

func notificationStartReceiverOn(t *testing.T, fixture *harness.NotificationFixture, clientID, key, network, address string) *notificationReceiver {
	t.Helper()
	handler := fixture.Receiver(clientID, []byte(key))
	capture := &notificationCapture{}
	server := httptest.NewUnstartedServer(notificationCaptureHandler(handler, capture))
	listener, err := net.Listen(network, address)
	if err != nil {
		t.Fatal("notification loopback listener failed")
	}
	server.Listener = listener
	server.Start()
	t.Cleanup(server.Close)
	return &notificationReceiver{handler: handler, capture: capture, server: server}
}

func notificationWaitRequests(t *testing.T, capture *notificationCapture, want int, budget time.Duration, label string) []notificationCaptureRequest {
	t.Helper()
	deadline := time.Now().Add(budget)
	for {
		requests := capture.snapshot()
		if len(requests) >= want {
			return requests
		}
		if !time.Now().Before(deadline) {
			t.Fatalf("%s did not reach %d request(s); observed %d", label, want, len(requests))
		}
		time.Sleep(notificationPollInterval)
	}
}

func notificationRequireNoNewRequests(t *testing.T, capture *notificationCapture, baseline int, window time.Duration, label string) {
	t.Helper()
	end := time.Now().Add(window)
	for time.Now().Before(end) {
		if count := capture.count(); count > baseline {
			t.Fatalf("%s observed an extra request after the terminal state: %d > %d", label, count, baseline)
		}
		time.Sleep(notificationPollInterval)
	}
}

func notificationRequireBody(t *testing.T, request notificationCaptureRequest, want notification.Message) {
	t.Helper()
	if request.Method != http.MethodPost {
		t.Fatalf("notification method = %q, want POST", request.Method)
	}
	if mediatype := request.Header.Get("Content-Type"); mediatype != "application/json" {
		t.Fatalf("notification Content-Type = %q, want application/json", mediatype)
	}
	signatures := request.Header.Values("Payment-Hub-Signature")
	if len(signatures) != 1 {
		t.Fatalf("notification signature header count = %d, want 1", len(signatures))
	}
	signature := signatures[0]
	if len(signature) != len("v1=")+64 || !strings.HasPrefix(signature, "v1=") {
		t.Fatalf("notification signature format is invalid")
	}
	for _, character := range signature[len("v1="):] {
		if (character < '0' || character > '9') && (character < 'a' || character > 'f') {
			t.Fatalf("notification signature is not lowercase hex")
		}
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(request.Body, &fields); err != nil {
		t.Fatalf("notification body is not a JSON object: %t", err != nil)
	}
	if len(fields) != 4 {
		t.Fatalf("notification field count = %d, want exactly 4", len(fields))
	}
	for _, name := range []string{"notification_id", "payment_id", "business_order_no", "result"} {
		raw, ok := fields[name]
		if !ok {
			t.Fatalf("notification body lacks %s", name)
		}
		var value string
		if err := json.Unmarshal(raw, &value); err != nil {
			t.Fatalf("notification field %s is not a string", name)
		}
	}
	if request.Parsed.NotificationID != want.NotificationID ||
		request.Parsed.PaymentID != want.PaymentID ||
		request.Parsed.BusinessOrderNo != want.BusinessOrderNo ||
		request.Parsed.Result != want.Result {
		t.Fatal("notification four-field body mismatch")
	}
}

type notificationDBState struct {
	NotificationID  string
	ClientID        string
	BusinessOrderNo string
	Result          string
	Status          string
	AttemptCount    int
	NextAttemptAt   pgtype.Timestamptz
	LastFailure     *string

	CurrentAttemptNumber     pgtype.Int2
	CurrentAttemptRegistered pgtype.Timestamptz
	CurrentAttemptDeadline   pgtype.Timestamptz
	CurrentAttemptFinished   pgtype.Timestamptz
	CurrentAttemptConfirmed  *bool
	ConfirmedAt              pgtype.Timestamptz
}

func notificationReadState(t *testing.T, pool *pgxpool.Pool, paymentID string) (notificationDBState, bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), us1RequestBudget)
	defer cancel()
	var state notificationDBState
	err := pool.QueryRow(ctx, `
		SELECT id::text, client_id, business_order_no, result, status, attempt_count,
		       next_attempt_at, last_failure, current_attempt_number,
		       current_attempt_registered_at, current_attempt_deadline,
		       current_attempt_finished_at, current_attempt_confirmed, confirmed_at
		FROM payment_notifications
		WHERE payment_order_id = $1
	`, paymentID).Scan(
		&state.NotificationID,
		&state.ClientID,
		&state.BusinessOrderNo,
		&state.Result,
		&state.Status,
		&state.AttemptCount,
		&state.NextAttemptAt,
		&state.LastFailure,
		&state.CurrentAttemptNumber,
		&state.CurrentAttemptRegistered,
		&state.CurrentAttemptDeadline,
		&state.CurrentAttemptFinished,
		&state.CurrentAttemptConfirmed,
		&state.ConfirmedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return notificationDBState{}, false
	}
	if err != nil {
		t.Fatalf("notification state read failed (%s)", us1SQLState(err))
	}
	return state, true
}

func notificationCount(t *testing.T, pool *pgxpool.Pool, paymentID string) int {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), us1RequestBudget)
	defer cancel()
	var count int
	if err := pool.QueryRow(ctx, `
		SELECT count(*) FROM payment_notifications WHERE payment_order_id = $1
	`, paymentID).Scan(&count); err != nil {
		t.Fatalf("notification count failed (%s)", us1SQLState(err))
	}
	return count
}

func notificationWaitState(t *testing.T, pool *pgxpool.Pool, paymentID string, budget time.Duration, label string, predicate func(notificationDBState) bool) notificationDBState {
	t.Helper()
	deadline := time.Now().Add(budget)
	for {
		state, found := notificationReadState(t, pool, paymentID)
		if found && predicate(state) {
			return state
		}
		if !time.Now().Before(deadline) {
			if !found {
				t.Fatalf("%s did not persist a notification", label)
			}
			t.Fatalf("%s did not reach the expected notification state: status=%s attempts=%d", label, state.Status, state.AttemptCount)
		}
		time.Sleep(notificationPollInterval)
	}
}

func notificationWaitConfirmed(t *testing.T, pool *pgxpool.Pool, paymentID string) notificationDBState {
	t.Helper()
	state := notificationWaitState(t, pool, paymentID, notificationDeliveryBudget, "notification confirmation", func(state notificationDBState) bool {
		return state.Status == "CONFIRMED"
	})
	if !state.ConfirmedAt.Valid || state.NextAttemptAt.Valid {
		t.Fatal("confirmed notification is missing its durable receipt or still scheduled")
	}
	return state
}

func notificationWaitAttempts(t *testing.T, pool *pgxpool.Pool, paymentID string, want int, budget time.Duration, label string) notificationDBState {
	t.Helper()
	return notificationWaitState(t, pool, paymentID, budget, label, func(state notificationDBState) bool {
		return state.AttemptCount == want
	})
}

func notificationRequireNoNotification(t *testing.T, pool *pgxpool.Pool, paymentID, label string) {
	t.Helper()
	if count := notificationCount(t, pool, paymentID); count != 0 {
		t.Fatalf("%s persisted %d notification(s), want zero", label, count)
	}
}

func notificationRequireOneNotification(t *testing.T, pool *pgxpool.Pool, paymentID, clientID, businessOrderNo, wantResult, label string) notificationDBState {
	t.Helper()
	if count := notificationCount(t, pool, paymentID); count != 1 {
		t.Fatalf("%s notification count = %d, want 1", label, count)
	}
	state, found := notificationReadState(t, pool, paymentID)
	if !found {
		t.Fatalf("%s notification row disappeared", label)
	}
	if state.ClientID != clientID || state.BusinessOrderNo != businessOrderNo || state.Result != wantResult {
		t.Fatalf("%s notification immutable content mismatch", label)
	}
	return state
}

func notificationEffectCount(t *testing.T, fixture *harness.NotificationFixture, clientID, notificationID string) int {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), us1RequestBudget)
	defer cancel()
	count, err := fixture.EffectCount(ctx, clientID, notificationID)
	if err != nil {
		t.Fatalf("notification effect count failed (%s)", us1SQLState(err))
	}
	return count
}

type notificationSubmission struct {
	Process         *harness.Process
	Addr            string
	Binding         harness.PaymentBinding
	Payment         us1Payment
	RequestID       string
	ClientID        string
	BusinessOrderNo string
	Amount          int64
}

// notificationSubmitBound starts the real app, holds the payment entry until
// the platform ID is known, binds the independently prepared Mock order
// association, and only then releases the Mock result. It never derives the
// association from a notification body.
func notificationSubmitBound(
	t *testing.T,
	artifacts *harness.Artifacts,
	observer *harness.Observer,
	binary, repoRoot, dsn, runID, epoch, socket, clientID, businessOrderNo string,
	generation uint64,
	destinations map[string]notificationDestination,
	fixture *harness.NotificationFixture,
	directive testcontrol.Directive,
	wantResult payment.Result,
	amount int64,
) notificationSubmission {
	t.Helper()
	env := []string{}
	if destinations != nil {
		env = notificationEnvFor(t, env, destinations)
	}
	process, addr := notificationStartApp(t, artifacts, binary, repoRoot, dsn, runID, epoch, socket, clientID, generation, env, notificationFinalBudget)

	hold, err := observer.HoldPaymentEntry(generation)
	if err != nil {
		t.Fatal("notification payment hold arm failed")
	}
	ctx, cancel := context.WithTimeout(context.Background(), us1RequestBudget)
	defer cancel()

	type postResult struct {
		response *http.Response
		body     []byte
		err      error
	}
	postCh := make(chan postResult, 1)
	go func() {
		response, body, err := us1PostPayment(ctx, addr, us1APIKey, businessOrderNo, amount, "CNY")
		postCh <- postResult{response: response, body: body, err: err}
	}()

	binding, err := hold.Wait(ctx)
	if err != nil {
		t.Fatal("notification payment hold wait failed")
	}
	if binding.Generation != generation || binding.OrderID == "" || payment.ValidateUUIDv4(binding.OrderID) != nil {
		t.Fatal("notification payment binding is invalid")
	}
	if err := fixture.BindOrder(ctx, clientID, businessOrderNo, binding.OrderID); err != nil {
		t.Fatal("notification Mock order binding failed")
	}
	if err := hold.Release(directive); err != nil {
		t.Fatal("notification payment hold release failed")
	}

	post := <-postCh
	if post.err != nil {
		t.Fatal("notification payment POST failed")
	}
	body, requestID := us1RequirePaymentResponse(t, post.response, post.body, http.StatusCreated, binding.OrderID, businessOrderNo, amount, "CNY", wantResult)
	return notificationSubmission{
		Process:         process,
		Addr:            addr,
		Binding:         binding,
		Payment:         body,
		RequestID:       requestID,
		ClientID:        clientID,
		BusinessOrderNo: businessOrderNo,
		Amount:          amount,
	}
}

func notificationSeedUnknownOrder(t *testing.T, pool *pgxpool.Pool, clientID, businessOrderNo string, amount int64) string {
	t.Helper()
	orderID := payment.NewUUIDv4()
	ctx, cancel := context.WithTimeout(context.Background(), us1RequestBudget)
	defer cancel()
	if _, err := pool.Exec(ctx, `
		INSERT INTO payment_orders
			(id, client_id, business_order_no, amount, currency, result, mock_transaction_id, registered_at, confirmed_at)
		VALUES ($1, $2, $3, $4, 'CNY', 'UNKNOWN', NULL, $5, NULL)
	`, orderID, clientID, businessOrderNo, amount, time.Now().UTC().Truncate(time.Microsecond)); err != nil {
		t.Fatalf("notification UNKNOWN order seed failed (%s)", us1SQLState(err))
	}
	return orderID
}

func notificationSeedMock(t *testing.T, pool *pgxpool.Pool, mockID, paymentID string, amount int64, result payment.Result) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), us1RequestBudget)
	defer cancel()
	if _, err := pool.Exec(ctx, `
		INSERT INTO mock_transactions
			(id, platform_reference_id, amount, currency, result, processed_at)
		VALUES ($1, $2, $3, 'CNY', $4, $5)
	`, mockID, paymentID, amount, string(result), time.Now().UTC().Truncate(time.Microsecond)); err != nil {
		t.Fatalf("notification Mock transaction seed failed (%s)", us1SQLState(err))
	}
	return mockID
}

func notificationCleanupBusiness(t *testing.T, pool *pgxpool.Pool, clientID, businessOrderNo string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), us1CleanupBudget)
	defer cancel()
	if _, err := pool.Exec(ctx, `
		DELETE FROM payment_notifications
		WHERE payment_order_id IN (
			SELECT id FROM payment_orders WHERE client_id = $1 AND business_order_no = $2
		)
	`, clientID, businessOrderNo); err != nil {
		t.Errorf("notification cleanup failed (%s)", us1SQLState(err))
	}
	us1CleanupBusiness(t, pool, clientID, businessOrderNo)
}

func notificationRequireQueryResult(t *testing.T, addr, paymentID, businessOrderNo string, amount int64, wantResult payment.Result, wantPayment us1Payment) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), us1RequestBudget)
	defer cancel()
	response, body, err := us1GetByID(ctx, addr, us1APIKey, paymentID)
	if err != nil {
		t.Fatal("notification GET by payment id failed")
	}
	byID, _ := us1RequirePaymentResponse(t, response, body, http.StatusOK, paymentID, businessOrderNo, amount, "CNY", wantResult)
	response, body, err = us1GetByBusinessOrderNo(ctx, addr, us1APIKey, businessOrderNo)
	if err != nil {
		t.Fatal("notification GET by business order number failed")
	}
	byBusiness, _ := us1RequirePaymentResponse(t, response, body, http.StatusOK, paymentID, businessOrderNo, amount, "CNY", wantResult)
	us1RequireSamePayment(t, byID, wantPayment)
	us1RequireSamePayment(t, byBusiness, wantPayment)
}

func notificationFormatState(state notificationDBState) string {
	return fmt.Sprintf("id=%s status=%s attempts=%d", state.NotificationID, state.Status, state.AttemptCount)
}

const (
	notificationReceiverProcessMarker = "PAYMENT_HUB_NOTICE_RECEIVER_PROCESS"
	notificationReceiverProcessSchema = "PAYMENT_HUB_NOTICE_RECEIVER_PROCESS_SCHEMA"
	notificationReceiverProcessClient = "PAYMENT_HUB_NOTICE_RECEIVER_PROCESS_CLIENT"
	notificationReceiverProcessKey    = "PAYMENT_HUB_NOTICE_RECEIVER_PROCESS_KEY"
	notificationReceiverProcessMode   = "PAYMENT_HUB_NOTICE_RECEIVER_PROCESS_MODE"

	notificationReceiverProcessCrash = "crash-before-ack"
	notificationReceiverProcessServe = "serve"
)

// TestPaymentNotificationReceiverChild is the child half of the receiver
// restart scenario. Without the parent marker it returns rather than skipping.
func TestPaymentNotificationReceiverChild(t *testing.T) {
	if os.Getenv(notificationReceiverProcessMarker) == "" {
		return
	}
	schema := os.Getenv(notificationReceiverProcessSchema)
	clientID := os.Getenv(notificationReceiverProcessClient)
	key := os.Getenv(notificationReceiverProcessKey)
	mode := os.Getenv(notificationReceiverProcessMode)
	control := os.NewFile(3, "notification-receiver-control")
	listenerFile := os.NewFile(4, "notification-receiver-listener")
	if schema == "" || clientID == "" || key == "" || control == nil || listenerFile == nil ||
		(mode != notificationReceiverProcessCrash && mode != notificationReceiverProcessServe) {
		t.Fatal("notification receiver process setup unavailable")
	}
	listener, err := net.FileListener(listenerFile)
	_ = listenerFile.Close()
	if err != nil {
		t.Fatal("notification receiver process listener unavailable")
	}
	defer listener.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	receiver := harness.ReceiverForSchema(t, schema, clientID, []byte(key))
	receiver.AfterCommit = func(_ context.Context, message notification.Message) bool {
		if mode == notificationReceiverProcessCrash {
			if _, err := fmt.Fprintf(control, "committed=%s\n", message.NotificationID); err != nil {
				return false
			}
			<-ctx.Done()
			return false
		}
		_, err := fmt.Fprintf(control, "request=%s\n", message.NotificationID)
		return err == nil
	}
	if _, err := io.WriteString(control, "listening\n"); err != nil {
		t.Fatal("notification receiver process signal failed")
	}
	server := &http.Server{Handler: receiver}
	go func() { _ = server.Serve(listener) }()
	<-ctx.Done()
	t.Fatal("notification receiver process returned before termination")
}

type notificationReceiverProcess struct {
	cmd     *exec.Cmd
	control *os.File
	reader  *bufio.Reader
}

// The listener fd is duplicated from the parent-owned socket, so the address
// survives a child SIGKILL and can be handed to the replacement process.
func notificationStartReceiverProcess(t *testing.T, listener net.Listener, schema, clientID, key, mode string) *notificationReceiverProcess {
	t.Helper()
	tcp, ok := listener.(*net.TCPListener)
	if !ok {
		t.Fatal("notification receiver listener is not TCP")
	}
	binary, err := os.Executable()
	if err != nil {
		t.Fatal("notification receiver test binary unavailable")
	}
	read, write, err := os.Pipe()
	if err != nil {
		t.Fatal("notification receiver control pipe unavailable")
	}
	listenerFile, err := tcp.File()
	if err != nil {
		_ = read.Close()
		_ = write.Close()
		t.Fatal("notification receiver listener clone unavailable")
	}
	child := exec.Command(binary, "-test.run", "^TestPaymentNotificationReceiverChild$")
	child.Env = append(os.Environ(),
		notificationReceiverProcessMarker+"=1",
		notificationReceiverProcessSchema+"="+schema,
		notificationReceiverProcessClient+"="+clientID,
		notificationReceiverProcessKey+"="+key,
		notificationReceiverProcessMode+"="+mode,
	)
	child.ExtraFiles = []*os.File{write, listenerFile}
	if err := child.Start(); err != nil {
		_ = read.Close()
		_ = write.Close()
		_ = listenerFile.Close()
		t.Fatal("notification receiver process could not start")
	}
	_ = write.Close()
	_ = listenerFile.Close()
	process := &notificationReceiverProcess{cmd: child, control: read, reader: bufio.NewReader(read)}
	t.Cleanup(process.stop)
	if line := process.readLine(t, notificationDeliveryBudget, "notification receiver process start"); line != "listening" {
		t.Fatal("notification receiver process did not reach its listener")
	}
	return process
}

func (p *notificationReceiverProcess) readLine(t *testing.T, budget time.Duration, label string) string {
	t.Helper()
	if err := p.control.SetReadDeadline(time.Now().Add(budget)); err != nil {
		t.Fatal("notification receiver control deadline unavailable")
	}
	line, err := p.reader.ReadString('\n')
	if err != nil {
		t.Fatalf("%s did not reach its boundary", label)
	}
	return strings.TrimSpace(line)
}

func (p *notificationReceiverProcess) kill(t *testing.T) {
	t.Helper()
	if p.cmd.ProcessState != nil {
		t.Fatal("notification receiver process exited before termination")
	}
	if err := p.cmd.Process.Kill(); err != nil {
		t.Fatal("notification receiver process could not be terminated")
	}
	exit, ok := p.cmd.Wait().(*exec.ExitError)
	if !ok || exit.ProcessState.Exited() {
		t.Fatal("notification receiver process did not terminate by signal")
	}
	status, ok := exit.ProcessState.Sys().(syscall.WaitStatus)
	if !ok || status.Signal() != syscall.SIGKILL {
		t.Fatal("notification receiver process did not terminate by SIGKILL")
	}
}

func (p *notificationReceiverProcess) stop() {
	if p == nil {
		return
	}
	_ = p.control.Close()
	if p.cmd != nil && p.cmd.ProcessState == nil {
		_ = p.cmd.Process.Kill()
		_ = p.cmd.Wait()
	}
}

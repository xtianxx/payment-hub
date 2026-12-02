//go:build integration

package tests

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"payment-hub/internal/notification"
	"payment-hub/internal/payment"
	"payment-hub/internal/testcontrol"
	"payment-hub/tests/harness"
)

func TestPaymentNotificationRecovery(t *testing.T) {
	repoRoot := us1RepoRoot(t)
	runID := us1RunID(t)
	dsn := us1TestDatabaseURL(t)
	binary := us1BuildApplication(t, repoRoot)

	t.Run("ack lost then retry confirms once", func(t *testing.T) {
		notificationRunAckLost(t, repoRoot, runID, dsn, binary)
	})

	t.Run("receiver process crash before ack retries the original notification", func(t *testing.T) {
		notificationRunReceiverCrashBeforeAck(t, repoRoot, runID, dsn, binary)
	})

	t.Run("receiver unavailable then recovers", func(t *testing.T) {
		notificationRunReceiverUnavailable(t, repoRoot, runID, dsn, binary)
	})

	t.Run("wrong acknowledgement exhausts three attempts", func(t *testing.T) {
		notificationRunWrongAckExhaustion(t, repoRoot, runID, dsn, binary)
	})

	t.Run("payment and query do not wait for the receiver", func(t *testing.T) {
		notificationRunNonBlocking(t, repoRoot, runID, dsn, binary)
	})
}

func notificationRecoverySetup(t *testing.T, repoRoot, runID string) (*harness.Artifacts, string, string, *pgxpool.Pool, *harness.Observer, string, string) {
	t.Helper()
	artifacts := notificationBeginArtifacts(t, repoRoot)
	clientID := us1UniqueClientID(t)
	businessOrderNo := us1UniqueBusinessOrderNo(t)
	pool := us1OpenPool(t)
	t.Cleanup(func() { notificationCleanupBusiness(t, pool, clientID, businessOrderNo) })
	socket := us1ObserverSocket(t)
	epoch := us1Epoch(t)
	observer := notificationStartObserver(t, runID, epoch, socket)
	return artifacts, clientID, businessOrderNo, pool, observer, socket, epoch
}

func notificationRunAckLost(t *testing.T, repoRoot, runID, dsn, binary string) {
	t.Helper()
	artifacts, clientID, businessOrderNo, pool, observer, socket, epoch := notificationRecoverySetup(t, repoRoot, runID)
	const amount int64 = 800
	fixture := harness.NewNotificationFixture(t)
	key := notificationNewKey(t, "ack-lost")
	var aborted atomic.Bool
	receiver := notificationStartReceiver(t, fixture, clientID, key, notificationReceiverOptions{
		AfterCommit: func(context.Context, notification.Message) bool {
			return !aborted.CompareAndSwap(false, true)
		},
	})
	destinations := map[string]notificationDestination{
		clientID: {URL: receiver.URL(), Key: key},
	}
	if err := observer.Expect(1); err != nil {
		t.Fatal("ack-lost observer expect failed")
	}
	submission := notificationSubmitBound(
		t, artifacts, observer, binary, repoRoot, dsn, runID, epoch, socket,
		clientID, businessOrderNo, 1, destinations, fixture, testcontrol.DirectiveSucceeded, payment.ResultSucceeded, amount,
	)
	first := notificationWaitRequests(t, receiver.capture, 1, notificationDeliveryBudget, "ack-lost first request")[0]
	want := notification.Message{
		NotificationID:  first.Parsed.NotificationID,
		PaymentID:       submission.Binding.OrderID,
		BusinessOrderNo: businessOrderNo,
		Result:          string(payment.ResultSucceeded),
	}
	notificationRequireBody(t, first, want)

	firstState := notificationWaitState(t, pool, submission.Binding.OrderID, notificationDeliveryBudget, "ack-lost first finish", func(state notificationDBState) bool {
		return state.AttemptCount == 1 && state.CurrentAttemptFinished.Valid
	})
	if !firstState.NextAttemptAt.Valid {
		t.Fatal("ack-lost first attempt did not schedule a retry")
	}
	if got, minimum := firstState.NextAttemptAt.Time.Sub(firstState.CurrentAttemptFinished.Time), 5*time.Second; got < minimum {
		t.Fatalf("ack-lost first retry delay = %s, want at least %s", got, minimum)
	}
	if effect := notificationEffectCount(t, fixture, clientID, want.NotificationID); effect != 1 {
		t.Fatalf("ack-lost first receipt effects = %d, want 1", effect)
	}

	requests := notificationWaitRequests(t, receiver.capture, 2, notificationRetryBudget, "ack-lost second request")
	second := requests[1]
	notificationRequireBody(t, second, want)
	if !second.At.After(first.At) {
		t.Fatal("ack-lost second request did not follow the first")
	}
	state := notificationWaitConfirmed(t, pool, submission.Binding.OrderID)
	if state.NotificationID != want.NotificationID || state.AttemptCount != 2 {
		t.Fatalf("ack-lost confirmed state mismatch: id=%s attempts=%d", state.NotificationID, state.AttemptCount)
	}
	if effect := notificationEffectCount(t, fixture, clientID, want.NotificationID); effect != 1 {
		t.Fatalf("ack-lost Mock effects = %d, want 1", effect)
	}
	notificationRequireQueryResult(t, submission.Addr, submission.Binding.OrderID, businessOrderNo, amount, payment.ResultSucceeded, submission.Payment)
	notificationRequireNoNewRequests(t, receiver.capture, 2, 500*time.Millisecond, "ack-lost confirmed notification")
	t.Log("lost acknowledgement: 2 registrations, 2 network requests, 1 Mock effect, 1 durable confirmation")
	us1StopProcess(t, submission.Process)
}

// The Hub is never restarted. The parent keeps the listening socket open
// across the receiver crash so the replacement process listens on the exact
// same address and schema; the production worker must perform the retry.
func notificationRunReceiverCrashBeforeAck(t *testing.T, repoRoot, runID, dsn, binary string) {
	t.Helper()
	artifacts, clientID, businessOrderNo, pool, observer, socket, epoch := notificationRecoverySetup(t, repoRoot, runID)
	const amount int64 = 810
	fixture := harness.NewNotificationFixture(t)
	key := notificationNewKey(t, "receiver-process")
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal("notification receiver loopback listener failed")
	}
	t.Cleanup(func() { _ = listener.Close() })
	endpoint := "http://" + listener.Addr().String() + "/notify"
	destinations := map[string]notificationDestination{
		clientID: {URL: endpoint, Key: key},
	}
	first := notificationStartReceiverProcess(t, listener, fixture.Schema(), clientID, key, notificationReceiverProcessCrash)
	if err := observer.Expect(1); err != nil {
		t.Fatal("receiver-crash observer expect failed")
	}
	submission := notificationSubmitBound(
		t, artifacts, observer, binary, repoRoot, dsn, runID, epoch, socket,
		clientID, businessOrderNo, 1, destinations, fixture, testcontrol.DirectiveSucceeded, payment.ResultSucceeded, amount,
	)
	committed := first.readLine(t, notificationDeliveryBudget, "receiver-crash first commit")
	if !strings.HasPrefix(committed, "committed=") {
		t.Fatal("receiver-crash first request did not commit before acknowledgement")
	}
	notificationID := strings.TrimPrefix(committed, "committed=")
	if notificationID == "" {
		t.Fatal("receiver-crash first request lacked a notification id")
	}
	state := notificationWaitState(t, pool, submission.Binding.OrderID, notificationDeliveryBudget, "receiver-crash in-flight attempt", func(state notificationDBState) bool {
		return state.Status == "PENDING" && state.AttemptCount == 1 && !state.CurrentAttemptFinished.Valid
	})
	if state.NotificationID != notificationID || state.ConfirmedAt.Valid ||
		(state.CurrentAttemptConfirmed != nil && *state.CurrentAttemptConfirmed) {
		t.Fatal("receiver-crash Hub confirmed before the acknowledgement")
	}
	if effect := notificationEffectCount(t, fixture, clientID, notificationID); effect != 1 {
		t.Fatalf("receiver-crash first Mock effects = %d, want 1", effect)
	}
	first.kill(t)

	second := notificationStartReceiverProcess(t, listener, fixture.Schema(), clientID, key, notificationReceiverProcessServe)
	retried := second.readLine(t, notificationRetryBudget, "receiver-crash retry")
	if retried != "request="+notificationID {
		t.Fatalf("receiver-crash Hub retried %q, want the original notification", retried)
	}
	state = notificationWaitConfirmed(t, pool, submission.Binding.OrderID)
	if state.NotificationID != notificationID || state.AttemptCount != 2 ||
		state.NextAttemptAt.Valid || state.CurrentAttemptConfirmed == nil || !*state.CurrentAttemptConfirmed {
		t.Fatalf("receiver-crash confirmed state mismatch: id=%s attempts=%d", state.NotificationID, state.AttemptCount)
	}
	if effect := notificationEffectCount(t, fixture, clientID, notificationID); effect != 1 {
		t.Fatalf("receiver-crash confirmed Mock effects = %d, want 1", effect)
	}
	notificationRequireQueryResult(t, submission.Addr, submission.Binding.OrderID, businessOrderNo, amount, payment.ResultSucceeded, submission.Payment)

	// T022: the notificationWaitConfirmed read above is the independent
	// terminal evidence: the test owns this database connection, the record is
	// CONFIRMED, no next attempt is scheduled, and the receipt has one effect.
	// Restart the Mock on the exact same address and isolated schema while the
	// Hub keeps running. The durable receipt and effect stay in the fixture DB.
	second.kill(t)
	third := notificationStartReceiverProcess(t, listener, fixture.Schema(), clientID, key, notificationReceiverProcessServe)
	notificationReplayTerminal(t, endpoint, key, notification.Message{
		NotificationID:  notificationID,
		PaymentID:       submission.Binding.OrderID,
		BusinessOrderNo: businessOrderNo,
		Result:          string(payment.ResultSucceeded),
	})
	if observed := third.readLine(t, notificationDeliveryBudget, "terminal replay"); observed != "request="+notificationID {
		t.Fatal("terminal replay was not received as the original notification")
	}

	after, found := notificationReadState(t, pool, submission.Binding.OrderID)
	if !found || after.Status != "CONFIRMED" || after.NextAttemptAt.Valid ||
		after.NotificationID != notificationID || after.AttemptCount != state.AttemptCount ||
		!after.ConfirmedAt.Valid || !after.ConfirmedAt.Time.Equal(state.ConfirmedAt.Time) {
		t.Fatalf("terminal replay changed the Hub notification: %s", notificationFormatState(after))
	}
	if count := notificationCount(t, pool, submission.Binding.OrderID); count != 1 {
		t.Fatalf("terminal replay changed the Hub notification record count: %d", count)
	}
	if effect := notificationEffectCount(t, fixture, clientID, notificationID); effect != 1 {
		t.Fatalf("terminal replay Mock effects = %d, want 1", effect)
	}

	us1StopProcess(t, submission.Process)
	t.Logf("T022 terminal replay: 2 observed Hub HTTP sends, 1 test-side manual replay, %d registrations unchanged, 1 notification record, 1 Mock effect", after.AttemptCount)
	t.Log("receiver process: 1 committed Mock effect before ACK, SIGKILL, same Hub retried the original notification to the same address, 1 durable confirmation, 1 effect, no next attempt; Mock restart acknowledged a test-side terminal replay with the same id without a second effect or registration")
}

// notificationReplayTerminal posts the original four-field contract to the
// restarted Mock with a signature over the exact bytes this helper sends. It
// never prints or returns the body or signature.
func notificationReplayTerminal(t *testing.T, endpoint, key string, message notification.Message) {
	t.Helper()
	body, err := json.Marshal(message)
	if err != nil || len(body) == 0 || len(body) > 4096 {
		t.Fatal("terminal replay body could not be constructed")
	}
	mac := hmac.New(sha256.New, []byte(key))
	_, _ = mac.Write(body)
	signature := "v1=" + hex.EncodeToString(mac.Sum(nil))

	ctx, cancel := context.WithTimeout(context.Background(), us1RequestBudget)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		t.Fatal("terminal replay request could not be constructed")
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set(notification.SignatureHeader, signature)
	dialer := &net.Dialer{Timeout: time.Second, KeepAlive: -1}
	client := &http.Client{
		Transport: &http.Transport{
			Proxy: nil,
			DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
				host, _, err := net.SplitHostPort(address)
				if err != nil {
					return nil, err
				}
				if host != "127.0.0.1" && host != "::1" {
					return nil, fmt.Errorf("terminal replay target is not loopback")
				}
				return dialer.DialContext(ctx, network, address)
			},
			DisableKeepAlives: true,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
		Timeout: notificationDeliveryBudget,
	}
	response, err := client.Do(request)
	if err != nil {
		t.Fatal("terminal replay request failed")
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("terminal replay status = %d, want 200", response.StatusCode)
	}
	contentTypes := response.Header.Values("Content-Type")
	if len(contentTypes) != 1 {
		t.Fatal("terminal replay acknowledgement content type count is invalid")
	}
	if mediaType, _, err := mime.ParseMediaType(contentTypes[0]); err != nil || mediaType != "application/json" {
		t.Fatal("terminal replay acknowledgement content type is invalid")
	}
	raw, err := io.ReadAll(io.LimitReader(response.Body, 64<<10+1))
	if err != nil || len(raw) > 64<<10 {
		t.Fatal("terminal replay acknowledgement could not be read")
	}
	notificationRequireTerminalAck(t, raw, message.NotificationID)
}

// notificationRequireTerminalAck accepts only the Mock's single-field
// notification_id response. Compacting first rejects extra fields, duplicate
// keys, and trailing data while keeping the comparison independent of the
// production acknowledgement parser.
func notificationRequireTerminalAck(t *testing.T, body []byte, wantID string) {
	t.Helper()
	expected, err := json.Marshal(struct {
		NotificationID string `json:"notification_id"`
	}{NotificationID: wantID})
	if err != nil {
		t.Fatal("terminal replay acknowledgement expectation could not be constructed")
	}
	var compacted bytes.Buffer
	if err := json.Compact(&compacted, body); err != nil {
		t.Fatal("terminal replay acknowledgement is not valid JSON")
	}
	if !bytes.Equal(compacted.Bytes(), expected) {
		t.Fatal("terminal replay acknowledgement does not match the expected single-field response")
	}
}

func notificationRunReceiverUnavailable(t *testing.T, repoRoot, runID, dsn, binary string) {
	t.Helper()
	artifacts, clientID, businessOrderNo, pool, observer, socket, epoch := notificationRecoverySetup(t, repoRoot, runID)
	const amount int64 = 820
	fixture := harness.NewNotificationFixture(t)
	key := notificationNewKey(t, "unavailable")
	var unavailable atomic.Bool
	unavailable.Store(true)
	receiver := notificationStartReceiver(t, fixture, clientID, key, notificationReceiverOptions{
		BeforeAccept: func(context.Context, notification.Message) bool {
			return !unavailable.Load()
		},
	})
	destinations := map[string]notificationDestination{
		clientID: {URL: receiver.URL(), Key: key},
	}
	if err := observer.Expect(1); err != nil {
		t.Fatal("unavailable observer expect failed")
	}
	submission := notificationSubmitBound(
		t, artifacts, observer, binary, repoRoot, dsn, runID, epoch, socket,
		clientID, businessOrderNo, 1, destinations, fixture, testcontrol.DirectiveSucceeded, payment.ResultSucceeded, amount,
	)
	first := notificationWaitRequests(t, receiver.capture, 1, notificationDeliveryBudget, "unavailable first request")[0]
	want := notification.Message{
		NotificationID:  first.Parsed.NotificationID,
		PaymentID:       submission.Binding.OrderID,
		BusinessOrderNo: businessOrderNo,
		Result:          string(payment.ResultSucceeded),
	}
	notificationRequireBody(t, first, want)
	notificationWaitState(t, pool, submission.Binding.OrderID, notificationDeliveryBudget, "unavailable first finish", func(state notificationDBState) bool {
		return state.AttemptCount == 1 && state.CurrentAttemptFinished.Valid
	})
	if effect := notificationEffectCount(t, fixture, clientID, want.NotificationID); effect != 0 {
		t.Fatalf("unavailable receiver effects before recovery = %d, want 0", effect)
	}
	unavailable.Store(false)
	requests := notificationWaitRequests(t, receiver.capture, 2, notificationRetryBudget, "unavailable recovery request")
	notificationRequireBody(t, requests[1], want)
	state := notificationWaitConfirmed(t, pool, submission.Binding.OrderID)
	if state.NotificationID != want.NotificationID {
		t.Fatal("unavailable recovery notification id changed")
	}
	if effect := notificationEffectCount(t, fixture, clientID, want.NotificationID); effect != 1 {
		t.Fatalf("unavailable recovery Mock effects = %d, want 1", effect)
	}
	notificationRequireQueryResult(t, submission.Addr, submission.Binding.OrderID, businessOrderNo, amount, payment.ResultSucceeded, submission.Payment)
	notificationRequireNoNewRequests(t, receiver.capture, 2, 500*time.Millisecond, "unavailable recovery confirmed")
	us1StopProcess(t, submission.Process)
}

func notificationStartWrongAckReceiver(t *testing.T, fixture *harness.NotificationFixture, clientID, key string) *notificationReceiver {
	t.Helper()
	handler := fixture.Receiver(clientID, []byte(key))
	capture := &notificationCapture{}
	inner := notificationCaptureHandler(handler, capture)
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		recorder := httptest.NewRecorder()
		inner.ServeHTTP(recorder, request)
		if recorder.Code == http.StatusOK {
			writer.Header().Set("Content-Type", "application/json")
			writer.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(writer, `{"notification_id":"wrong-notification-id"}`)
			return
		}
		for name, values := range recorder.Header() {
			for _, value := range values {
				writer.Header().Add(name, value)
			}
		}
		writer.WriteHeader(recorder.Code)
		_, _ = writer.Write(recorder.Body.Bytes())
	}))
	t.Cleanup(server.Close)
	return &notificationReceiver{handler: handler, capture: capture, server: server}
}

func notificationRunWrongAckExhaustion(t *testing.T, repoRoot, runID, dsn, binary string) {
	t.Helper()
	artifacts, clientID, businessOrderNo, pool, observer, socket, epoch := notificationRecoverySetup(t, repoRoot, runID)
	const amount int64 = 830
	fixture := harness.NewNotificationFixture(t)
	key := notificationNewKey(t, "wrong-ack")
	receiver := notificationStartWrongAckReceiver(t, fixture, clientID, key)
	destinations := map[string]notificationDestination{
		clientID: {URL: receiver.URL(), Key: key},
	}
	if err := observer.Expect(1); err != nil {
		t.Fatal("wrong-ack observer expect failed")
	}
	submission := notificationSubmitBound(
		t, artifacts, observer, binary, repoRoot, dsn, runID, epoch, socket,
		clientID, businessOrderNo, 1, destinations, fixture, testcontrol.DirectiveSucceeded, payment.ResultSucceeded, amount,
	)
	paymentID := submission.Binding.OrderID
	first := notificationWaitState(t, pool, paymentID, notificationDeliveryBudget, "wrong-ack first finish", func(state notificationDBState) bool {
		return state.AttemptCount == 1 && state.CurrentAttemptFinished.Valid
	})
	second := notificationWaitState(t, pool, paymentID, notificationRetryBudget, "wrong-ack second finish", func(state notificationDBState) bool {
		return state.AttemptCount == 2 && state.CurrentAttemptFinished.Valid
	})
	if !first.NextAttemptAt.Valid || first.NextAttemptAt.Time.Sub(first.CurrentAttemptFinished.Time) < 5*time.Second ||
		!second.CurrentAttemptRegistered.Valid || second.CurrentAttemptRegistered.Time.Before(first.NextAttemptAt.Time) {
		t.Fatal("wrong-ack second attempt did not respect the persisted retry time")
	}
	if !second.NextAttemptAt.Valid || second.NextAttemptAt.Time.Sub(second.CurrentAttemptFinished.Time) < 30*time.Second {
		t.Fatal("wrong-ack final retry was not scheduled at least 30 seconds later")
	}
	if got := receiver.capture.count(); got != 2 {
		t.Fatalf("before forcing the third attempt due, observed %d requests, want 2", got)
	}
	// The integration package has a fixed timeout. Advance only this fixture's
	// established due time; the store integration verifies the no-early-claim
	// boundary with an explicit clock and without rewriting persisted times.
	ctx, cancel := context.WithTimeout(context.Background(), us1RequestBudget)
	defer cancel()
	tag, err := pool.Exec(ctx, `UPDATE payment_notifications SET next_attempt_at=clock_timestamp()
		WHERE id=$1 AND status='PENDING' AND attempt_count=2 AND next_attempt_at=$2`,
		second.NotificationID, second.NextAttemptAt.Time)
	if err != nil || tag.RowsAffected() != 1 {
		t.Fatal("wrong-ack fixture could not make the third attempt due")
	}
	requests := notificationWaitRequests(t, receiver.capture, 3, notificationDeliveryBudget, "wrong-ack three attempts")
	want := notification.Message{
		NotificationID:  requests[0].Parsed.NotificationID,
		PaymentID:       submission.Binding.OrderID,
		BusinessOrderNo: businessOrderNo,
		Result:          string(payment.ResultSucceeded),
	}
	for _, request := range requests {
		notificationRequireBody(t, request, want)
	}
	state := notificationWaitState(t, pool, submission.Binding.OrderID, notificationDeliveryBudget, "wrong-ack exhausted", func(state notificationDBState) bool {
		return state.Status == "EXHAUSTED" && state.AttemptCount == 3
	})
	if state.NotificationID != want.NotificationID {
		t.Fatal("wrong-ack notification id changed at exhaustion")
	}
	if state.NextAttemptAt.Valid {
		t.Fatal("wrong-ack exhausted notification still scheduled a retry")
	}
	if state.LastFailure == nil || *state.LastFailure != string(notification.FailureInvalidAck) {
		t.Fatal("wrong-ack exhausted notification did not record INVALID_ACK")
	}
	if effect := notificationEffectCount(t, fixture, clientID, want.NotificationID); effect != 1 {
		t.Fatalf("wrong-ack Mock effects = %d, want 1", effect)
	}
	notificationRequireQueryResult(t, submission.Addr, submission.Binding.OrderID, businessOrderNo, amount, payment.ResultSucceeded, submission.Payment)
	notificationRequireNoNewRequests(t, receiver.capture, 3, 500*time.Millisecond, "wrong-ack exhausted notification")
	t.Log("wrong acknowledgement: 3 registrations, 3 network requests, 1 Mock effect, 0 durable confirmations")
	us1StopProcess(t, submission.Process)
}

func notificationRunNonBlocking(t *testing.T, repoRoot, runID, dsn, binary string) {
	t.Helper()
	artifacts, clientID, businessOrderNo, pool, observer, socket, epoch := notificationRecoverySetup(t, repoRoot, runID)
	const amount int64 = 840
	fixture := harness.NewNotificationFixture(t)
	key := notificationNewKey(t, "non-blocking")
	arrived := make(chan struct{}, 1)
	release := make(chan struct{})
	var releaseOnce sync.Once
	t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })
	receiver := notificationStartReceiver(t, fixture, clientID, key, notificationReceiverOptions{
		BeforeAccept: func(ctx context.Context, _ notification.Message) bool {
			select {
			case arrived <- struct{}{}:
			default:
			}
			select {
			case <-release:
				return true
			case <-ctx.Done():
				return false
			}
		},
	})
	destinations := map[string]notificationDestination{
		clientID: {URL: receiver.URL(), Key: key},
	}
	if err := observer.Expect(1); err != nil {
		t.Fatal("non-blocking observer expect failed")
	}
	started := time.Now()
	submission := notificationSubmitBound(
		t, artifacts, observer, binary, repoRoot, dsn, runID, epoch, socket,
		clientID, businessOrderNo, 1, destinations, fixture, testcontrol.DirectiveSucceeded, payment.ResultSucceeded, amount,
	)
	if elapsed := time.Since(started); elapsed >= 2*time.Second {
		t.Fatalf("payment waited for the blocked notification receiver: %s", elapsed)
	}
	select {
	case <-arrived:
	case <-time.After(us1BarrierBudget):
		t.Fatal("notification receiver was never reached")
	}
	queryStarted := time.Now()
	notificationRequireQueryResult(t, submission.Addr, submission.Binding.OrderID, businessOrderNo, amount, payment.ResultSucceeded, submission.Payment)
	if elapsed := time.Since(queryStarted); elapsed >= 2*time.Second {
		t.Fatalf("query waited for the blocked notification receiver: %s", elapsed)
	}
	releaseOnce.Do(func() { close(release) })
	requests := notificationWaitRequests(t, receiver.capture, 1, notificationDeliveryBudget, "non-blocking delivery")
	want := notification.Message{
		NotificationID:  requests[0].Parsed.NotificationID,
		PaymentID:       submission.Binding.OrderID,
		BusinessOrderNo: businessOrderNo,
		Result:          string(payment.ResultSucceeded),
	}
	notificationRequireBody(t, requests[0], want)
	notificationWaitConfirmed(t, pool, submission.Binding.OrderID)
	us1StopProcess(t, submission.Process)
}

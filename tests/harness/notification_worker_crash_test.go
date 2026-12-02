//go:build integration

package harness

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"payment-hub/internal/mock"
	"payment-hub/internal/notification"
	"payment-hub/internal/payment"
	"payment-hub/internal/postgres"
)

const (
	registrationChildClock = "PAYMENT_HUB_NOTICE_TEST_CHILD_CLOCK"
	registrationChildURL   = "PAYMENT_HUB_NOTICE_TEST_CHILD_URL"
	notificationChildCrash = "PAYMENT_HUB_NOTICE_TEST_CHILD_CRASH"
	crashBeforeSend        = "registered"
	crashBeforeFinish      = "received"
	notificationChildKey   = "ephemeral-worker-subprocess-test-key"
)

// The helper is a fresh test process running the production Worker and
// Store against real PostgreSQL. Its test-only repository decorator holds
// either a committed registration before HTTP or a valid ACK before
// settlement. No control point is exposed by the Hub server.
func TestNotificationRegistrationChild(t *testing.T) {
	raw, exists := os.LookupEnv(registrationChildClock)
	if !exists {
		return // Child-only entry point; the parent test starts and verifies it.
	}
	ns, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || ns <= 0 {
		t.Fatal("invalid controlled worker clock")
	}
	endpoint := os.Getenv(registrationChildURL)
	key := []byte(notificationChildKey)
	crashPoint := os.Getenv(notificationChildCrash)
	if crashPoint != crashBeforeSend && crashPoint != crashBeforeFinish {
		t.Fatal("invalid controlled worker crash point")
	}
	if err := notification.ValidateDestination(notification.Destination{URL: endpoint, Key: key}); err != nil {
		t.Fatal("invalid controlled worker destination")
	}
	signal := os.NewFile(3, "controlled-registration")
	if signal == nil {
		t.Fatal("controlled worker signal unavailable")
	}
	defer signal.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	store := postgres.NewStore(OpenCommittedPostgresPool(t), nil)
	repo := heldNotificationAttempt{Repository: store, now: time.Unix(0, ns).UTC(), signal: signal, crashPoint: crashPoint}
	worker := notification.NewWorker(repo, func(string) (notification.Destination, bool) {
		return notification.Destination{URL: endpoint, Key: key}, true
	})
	worker.Run(ctx)
	t.Fatal("controlled child returned before termination")
}

type heldNotificationAttempt struct {
	notification.Repository
	now        time.Time
	signal     *os.File
	crashPoint string
}

func (h heldNotificationAttempt) RegisterNext(ctx context.Context, _ time.Time) (*notification.Attempt, error) {
	attempt, err := h.Repository.RegisterNext(ctx, h.now)
	if attempt == nil || err != nil || h.crashPoint != crashBeforeSend {
		return attempt, err
	}
	return nil, h.hold(ctx)
}

func (h heldNotificationAttempt) Finish(ctx context.Context, attempt notification.Attempt, outcome notification.Outcome) error {
	if h.crashPoint == crashBeforeFinish && outcome.Confirmed {
		return h.hold(ctx)
	}
	return h.Repository.Finish(ctx, attempt, outcome)
}

func (h heldNotificationAttempt) hold(ctx context.Context) error {
	if _, err := io.WriteString(h.signal, h.crashPoint); err != nil {
		return err
	}
	<-ctx.Done()
	return ctx.Err()
}

func crashNotificationWorker(t *testing.T, endpoint string, now time.Time, crashPoint string) {
	t.Helper()
	binary, err := os.Executable()
	if err != nil {
		t.Fatal("controlled worker binary not available")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	got, send, err := os.Pipe()
	if err != nil {
		t.Fatal("controlled worker signal pipe unavailable")
	}
	defer got.Close()
	defer send.Close()
	child := exec.CommandContext(ctx, binary, "-test.run", "^TestNotificationRegistrationChild$")
	child.Env = append(os.Environ(),
		registrationChildClock+"="+strconv.FormatInt(now.UnixNano(), 10),
		registrationChildURL+"="+endpoint,
		notificationChildCrash+"="+crashPoint,
	)
	child.ExtraFiles = []*os.File{send}
	if err := child.Start(); err != nil {
		t.Fatal("controlled worker could not start")
	}
	_ = send.Close()
	waited := false
	defer func() {
		if !waited {
			_ = child.Process.Kill()
			_ = child.Wait()
		}
	}()
	marker := make([]byte, len(crashPoint))
	if _, err := io.ReadFull(got, marker); err != nil || string(marker) != crashPoint {
		t.Fatal("controlled worker did not reach the expected notification boundary")
	}
	if err := child.Process.Kill(); err != nil {
		t.Fatal("controlled worker could not be terminated")
	}
	err = child.Wait()
	waited = true
	exit, ok := err.(*exec.ExitError)
	if !ok || exit.ProcessState.Exited() || ctx.Err() != nil {
		t.Fatal("controlled worker did not terminate by signal")
	}
}

func TestNotificationRegisteredCrashIntegration(t *testing.T) {
	t.Run("restart after registration delivers original notification", func(t *testing.T) {
		testNotificationCrashRecovery(t, crashBeforeSend, 0)
	})
	t.Run("restart after receiving acknowledgement reuses original notification", func(t *testing.T) {
		testNotificationCrashRecovery(t, crashBeforeFinish, 1)
	})
	t.Run("three crashes exhaust without sending", testNotificationRegisteredCrashExhaustion)
	t.Run("third-attempt acknowledgement deadline", testNotificationWorkerDeadline)
}

func testNotificationCrashRecovery(t *testing.T, crashPoint string, requestsBefore int64) {
	db := OpenCommittedPostgresPool(t)
	client := "notice-restart-" + payment.NewUUIDv4()
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	t.Cleanup(func() { cleanupNotificationWorkerFixture(t, db, client) })
	store := postgres.NewStore(db, nil).WithNotificationsEnabled(func(id string) bool { return id == client })
	submit := payment.NewSubmitter(store, store, store, mock.NewChannel(db, nil), ctx)
	const orderNo = "restart-before-send"
	result, err := submit.Submit(ctx, payment.RequestID(payment.NewUUIDv4()), payment.RegisterOrderInput{
		ClientID: client, BusinessOrderNo: orderNo, Amount: 100, Currency: "CNY",
	})
	if err != nil || result.Order.Result != payment.ResultSucceeded {
		t.Fatal("payment did not reliably confirm for restart fixture")
	}
	paymentID := string(result.Order.ID)
	fixture := NewNotificationFixture(t)
	if err := fixture.BindOrder(ctx, client, orderNo, paymentID); err != nil {
		t.Fatal("restart fixture order binding failed")
	}
	key := []byte(notificationChildKey)
	receiver := fixture.Receiver(client, key)
	server := httptest.NewServer(receiver)
	defer server.Close()
	endpoint := server.URL + "/notify"

	firstClock := time.Now().UTC().Add(-time.Second)
	if crashPoint == crashBeforeSend {
		firstClock = time.Now().UTC().Add(-9 * time.Second)
	}
	crashNotificationWorker(t, endpoint, firstClock, crashPoint)
	before, found, err := store.InspectNotification(ctx, paymentID)
	if err != nil || !found || before.Status != "PENDING" || before.AttemptCount != 1 || receiver.Requests() != requestsBefore {
		t.Fatal("first process did not leave its original notification pending at the expected network boundary")
	}
	effectsBefore, err := fixture.EffectCount(ctx, client, before.NotificationID)
	if err != nil || int64(effectsBefore) != requestsBefore {
		t.Fatal("first process left an unexpected number of durable Mock effects")
	}
	worker := notification.NewWorker(store, func(id string) (notification.Destination, bool) {
		return notification.Destination{URL: endpoint, Key: key}, id == client
	})
	workerCtx, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		worker.Run(workerCtx)
	}()
	defer func() {
		stop()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Error("replacement worker did not stop")
		}
	}()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		after, found, err := store.InspectNotification(ctx, paymentID)
		if err != nil || !found || after.NotificationID != before.NotificationID || after.AttemptCount > 2 {
			t.Fatal("replacement worker changed the original notification or exceeded its expected attempt")
		}
		if after.Status == "CONFIRMED" {
			if after.AttemptCount != 2 {
				t.Fatal("replacement worker did not use the next attempt")
			}
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal("replacement worker did not confirm the original notification")
		case <-ticker.C:
		}
	}
	effects, err := fixture.EffectCount(ctx, client, before.NotificationID)
	order, orderFound, queryErr := store.FindOrderByID(ctx, client, result.Order.ID)
	if err != nil || effects != 1 || receiver.Requests() != requestsBefore+1 || queryErr != nil || !orderFound || order.Result != result.Order.Result {
		t.Fatal("restart did not produce one more network delivery with one total effect and the original payment intact")
	}
	t.Logf("restart at %s: 2 registrations, %d network request(s), 1 Mock effect, 1 durable confirmation", crashPoint, receiver.Requests())
}

func testNotificationRegisteredCrashExhaustion(t *testing.T) {
	db := OpenCommittedPostgresPool(t)
	client := "notice-crash-" + payment.NewUUIDv4()
	ctx, cancel := context.WithTimeout(context.Background(), 32*time.Second)
	defer cancel()
	t.Cleanup(func() { cleanupNotificationWorkerFixture(t, db, client) })
	store := postgres.NewStore(db, nil).WithNotificationsEnabled(func(id string) bool { return id == client })
	submit := payment.NewSubmitter(store, store, store, mock.NewChannel(db, nil), ctx)
	result, err := submit.Submit(ctx, payment.RequestID(payment.NewUUIDv4()), payment.RegisterOrderInput{
		ClientID: client, BusinessOrderNo: "crash-only", Amount: 100, Currency: "CNY",
	})
	if err != nil || result.Order.Result != payment.ResultSucceeded {
		t.Fatal("payment did not reliably confirm for controlled notification")
	}
	paymentID := string(result.Order.ID)

	var sends atomic.Int64
	destination := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { sends.Add(1) }))
	defer destination.Close()
	now := time.Now().UTC().Truncate(time.Microsecond)
	noticeID := ""
	for seq, advance := range []time.Duration{5 * time.Second, 30 * time.Second, 0} {
		crashNotificationWorker(t, destination.URL+"/notify", now, crashBeforeSend)
		var (
			id, status string
			count      int
			deadline   time.Time
			unfinished bool
		)
		err = db.QueryRow(ctx, `SELECT id::text, status, attempt_count, current_attempt_deadline,
			current_attempt_finished_at IS NULL FROM payment_notifications WHERE payment_order_id=$1`, paymentID).
			Scan(&id, &status, &count, &deadline, &unfinished)
		if err != nil || status != "PENDING" || count != seq+1 || !unfinished || !deadline.Equal(now.Add(notification.AttemptBudget)) {
			t.Fatalf("controlled registration %d is not reliably persisted", seq+1)
		}
		if noticeID == "" {
			noticeID = id
		} else if id != noticeID {
			t.Fatal("worker restart replaced the notification ID")
		}
		// Give the next independent process an instant at the originally
		// recorded deadline plus the required backoff. The DB remains real;
		// only the registration clock in the test wrapper is controlled.
		now = deadline.Add(advance)
	}
	next, err := store.RegisterNext(ctx, now)
	if next != nil || err != nil {
		t.Fatal("recovery attempted to exceed the registration budget")
	}
	view, found, err := store.InspectNotification(ctx, paymentID)
	if err != nil || !found || view.Status != "EXHAUSTED" || view.AttemptCount != 3 || view.NotificationID != noticeID {
		t.Fatal("recovered notification did not settle as exhausted")
	}
	if count := sends.Load(); count != 0 {
		t.Fatalf("registered without network delivery: got %d network requests, want zero", count)
	}
	order, found, err := store.FindOrderByID(ctx, client, result.Order.ID)
	if err != nil || !found || order.Result != payment.ResultSucceeded {
		t.Fatal("delivery exhaustion changed the confirmed payment")
	}
	t.Log("controlled restarts: 3 registrations, 0 network deliveries, payment unchanged")
}

func cleanupNotificationWorkerFixture(t *testing.T, db *pgxpool.Pool, client string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), cleanupBudget)
	defer cancel()
	for index, query := range []string{
		`DELETE FROM payment_notifications WHERE client_id=$1`,
		`DELETE FROM result_handling_records WHERE payment_order_id IN (SELECT id FROM payment_orders WHERE client_id=$1)`,
		`DELETE FROM mock_transactions WHERE platform_reference_id IN (SELECT id FROM payment_orders WHERE client_id=$1)`,
		`DELETE FROM payment_orders WHERE client_id=$1`,
	} {
		if _, err := db.Exec(ctx, query, client); err != nil {
			t.Errorf("notification controlled worker cleanup step %d failed", index+1)
			return
		}
	}
}

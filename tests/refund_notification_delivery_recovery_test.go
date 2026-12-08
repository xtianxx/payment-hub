//go:build integration

package tests

// T018 covers the real-process fault boundaries around one controlled refund
// notification delivery loop. The Hub side is always the production refund
// store and the production refund worker; the receiver side is the real durable
// harness receiver. No regular Hub process or application lifecycle is used.
//
// Three fault windows are exercised against real PostgreSQL:
//  1. the attempt registration is committed and the process dies before HTTP;
//  2. the receiver commits its receipt and Mock effect, generates a complete
//     success acknowledgement, and the process dies before one byte of that
//     acknowledgement reaches the Hub;
//  3. the Hub receives the complete acknowledgement and dies before the
//     confirmation is saved.
//
// A fourth scenario registers three attempts but performs zero HTTP sends, and
// a fifth receives the third attempt without a reliable acknowledgement. Both
// must stop at three registrations and never issue a fourth send. The receiver
// schema is reused across receiver process restarts, so the retry must be a
// same-id/same-body duplicate that produces one Mock effect. A sixth scenario
// runs one uninterrupted production loop with three real invalid-ack sends,
// controlled retry-boundary advancement, and the worker's own successful empty
// RegisterNext as the exhaustion milestone instead of a quiet sleep.

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"payment-hub/internal/notification"
	"payment-hub/internal/payment"
	"payment-hub/internal/postgres"
	"payment-hub/tests/harness"
)

const (
	refundDeliveryWaitBudget = 10 * time.Second

	refundDeliveryHubChildMarker   = "PAYMENT_HUB_REFUND_DELIVERY_HUB_CHILD"
	refundDeliveryHubChildClock    = "PAYMENT_HUB_REFUND_DELIVERY_HUB_CHILD_CLOCK"
	refundDeliveryHubChildEndpoint = "PAYMENT_HUB_REFUND_DELIVERY_HUB_CHILD_ENDPOINT"
	refundDeliveryHubChildKey      = "PAYMENT_HUB_REFUND_DELIVERY_HUB_CHILD_KEY"
	refundDeliveryHubChildClient   = "PAYMENT_HUB_REFUND_DELIVERY_HUB_CHILD_CLIENT"
	refundDeliveryHubChildCrash    = "PAYMENT_HUB_REFUND_DELIVERY_HUB_CHILD_CRASH"

	refundDeliveryCrashRegistered = "registered"
	refundDeliveryCrashReceived   = "received"

	refundDeliveryReceiverChildMarker = "PAYMENT_HUB_REFUND_DELIVERY_RECEIVER_CHILD"
	refundDeliveryReceiverChildSchema = "PAYMENT_HUB_REFUND_DELIVERY_RECEIVER_CHILD_SCHEMA"
	refundDeliveryReceiverChildMode   = "PAYMENT_HUB_REFUND_DELIVERY_RECEIVER_CHILD_MODE"
	refundDeliveryReceiverHold        = "hold"
	refundDeliveryReceiverServe       = "serve"
)

func TestRefundNotificationDeliveryRecovery(t *testing.T) {
	t.Run("registration committed before send restarts with the original notification", func(t *testing.T) {
		testRefundDeliveryRegisteredRecovery(t)
	})
	t.Run("receiver persisted before acknowledgement restarts and deduplicates", func(t *testing.T) {
		testRefundDeliveryReceiverRecovery(t)
	})
	t.Run("complete acknowledgement lost before save confirms once from the next attempt", func(t *testing.T) {
		testRefundDeliveryAckLostRecovery(t)
	})
	t.Run("three controlled registrations send nothing and exhaust", func(t *testing.T) {
		testRefundDeliveryRegistrationExhaustion(t)
	})
	t.Run("third attempt received without reliable acknowledgement never sends a fourth", func(t *testing.T) {
		testRefundDeliveryLastAttemptExhaustion(t)
	})
	t.Run("uninterrupted runtime sends three invalid-ack attempts and exhausts", func(t *testing.T) {
		testRefundDeliveryUninterruptedInvalidAckExhaustion(t)
	})
}

// TestRefundNotificationDeliveryHubChild is a child-only entry point. Without
// the parent marker it returns, because this package requires a real database.
func TestRefundNotificationDeliveryHubChild(t *testing.T) {
	if os.Getenv(refundDeliveryHubChildMarker) == "" {
		return
	}
	rawClock := os.Getenv(refundDeliveryHubChildClock)
	nanoseconds, err := strconv.ParseInt(rawClock, 10, 64)
	if err != nil || nanoseconds <= 0 {
		t.Fatal("invalid controlled refund delivery clock")
	}
	endpoint := os.Getenv(refundDeliveryHubChildEndpoint)
	key := []byte(os.Getenv(refundDeliveryHubChildKey))
	clientID := os.Getenv(refundDeliveryHubChildClient)
	crashPoint := os.Getenv(refundDeliveryHubChildCrash)
	if crashPoint != refundDeliveryCrashRegistered && crashPoint != refundDeliveryCrashReceived {
		t.Fatal("invalid controlled refund delivery crash point")
	}
	if err := notification.ValidateDestination(notification.Destination{URL: endpoint, Key: key}); err != nil {
		t.Fatal("invalid controlled refund delivery destination")
	}
	signal := os.NewFile(3, "controlled-refund-delivery")
	if signal == nil {
		t.Fatal("controlled refund delivery signal unavailable")
	}
	defer signal.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	store := postgres.NewRefundStore(harness.OpenRefundPostgresPool(t))
	repo := &refundDeliveryHeldRepository{
		RefundRepository: store,
		now:              time.Unix(0, nanoseconds).UTC(),
		signal:           signal,
		crashPoint:       crashPoint,
	}
	worker := notification.NewRefundWorker(repo, func(id string) (notification.Destination, bool) {
		if id != clientID {
			return notification.Destination{}, false
		}
		return notification.Destination{URL: endpoint, Key: key}, true
	})
	worker.Run(ctx)
	t.Fatal("controlled refund delivery child returned before termination")
}

// refundDeliveryHeldRepository wraps the real refund store. In the child
// process it holds the production loop at exactly one of the two persisted
// boundaries; the parent kills the process only after the pipe marker. The hold
// deliberately ignores the short Finish context so the production loop cannot
// continue past the controlled window while the parent makes its observations.
type refundDeliveryHeldRepository struct {
	notification.RefundRepository
	now        time.Time
	signal     *os.File
	crashPoint string
}

func (r *refundDeliveryHeldRepository) RegisterNext(ctx context.Context, _ time.Time) (*notification.RefundAttempt, error) {
	attempt, err := r.RefundRepository.RegisterNext(ctx, r.now)
	if err != nil || attempt == nil || r.crashPoint != refundDeliveryCrashRegistered {
		return attempt, err
	}
	if err := refundDeliverySignal(r.signal, refundDeliveryCrashRegistered); err != nil {
		return nil, err
	}
	refundDeliveryHoldProcess()
	return nil, nil
}

func (r *refundDeliveryHeldRepository) Finish(ctx context.Context, attempt notification.RefundAttempt, outcome notification.Outcome) error {
	if r.crashPoint == refundDeliveryCrashReceived && outcome.Confirmed {
		if err := refundDeliverySignal(r.signal, refundDeliveryCrashReceived); err != nil {
			return err
		}
		refundDeliveryHoldProcess()
	}
	return r.RefundRepository.Finish(ctx, attempt, outcome)
}

func refundDeliverySignal(signal *os.File, marker string) error {
	if signal == nil {
		return fmt.Errorf("refund delivery signal is unavailable")
	}
	_, err := fmt.Fprintln(signal, marker)
	return err
}

func refundDeliveryHoldProcess() {
	// The parent terminates the process after observing the pipe marker. A
	// bounded sleep avoids turning a missed marker into an immediate fallback.
	time.Sleep(30 * time.Second)
}

// TestRefundNotificationDeliveryReceiverChild is the child half of the receiver
// restart scenario. In hold mode it wraps the real persistent receiver in an
// outer httptest.ResponseRecorder, proves the handler generated a complete
// success acknowledgement, publishes only that fact over the pipe, and then
// blocks without touching the real ResponseWriter. The actual connection
// therefore receives zero response bytes before the parent kills the process.
// In serve mode it mirrors the recorder so the recreated receiver behaves like
// the normal handler at the same address.
func TestRefundNotificationDeliveryReceiverChild(t *testing.T) {
	if os.Getenv(refundDeliveryReceiverChildMarker) == "" {
		return
	}
	schema := os.Getenv(refundDeliveryReceiverChildSchema)
	mode := os.Getenv(refundDeliveryReceiverChildMode)
	if schema == "" || (mode != refundDeliveryReceiverHold && mode != refundDeliveryReceiverServe) {
		t.Fatal("controlled refund receiver setup unavailable")
	}
	control := os.NewFile(3, "controlled-refund-receiver-control")
	listenerFile := os.NewFile(4, "controlled-refund-receiver-listener")
	if control == nil || listenerFile == nil {
		t.Fatal("controlled refund receiver descriptors unavailable")
	}
	defer control.Close()
	listener, err := net.FileListener(listenerFile)
	_ = listenerFile.Close()
	if err != nil {
		t.Fatal("controlled refund receiver listener unavailable")
	}
	defer listener.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	fixture := harness.NewRefundNotificationFixtureForSchema(t, schema)
	receiver := fixture.Receiver()
	handler := http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		recorder := httptest.NewRecorder()
		receiver.ServeHTTP(recorder, request)
		var ack struct {
			NotificationID string `json:"notification_id"`
		}
		acknowledged := recorder.Code == http.StatusOK &&
			recorder.Header().Get("Content-Type") == "application/json" &&
			json.Unmarshal(recorder.Body.Bytes(), &ack) == nil &&
			ack.NotificationID != ""
		if mode == refundDeliveryReceiverHold && acknowledged {
			if err := refundDeliverySignal(control, "acked="+ack.NotificationID); err != nil {
				return
			}
			refundDeliveryHoldProcess()
			return
		}
		for name, values := range recorder.Header() {
			for _, value := range values {
				writer.Header().Add(name, value)
			}
		}
		writer.WriteHeader(recorder.Code)
		_, _ = writer.Write(recorder.Body.Bytes())
	})
	if _, err := fmt.Fprintln(control, "listening"); err != nil {
		t.Fatal("controlled refund receiver could not publish readiness")
	}
	server := &http.Server{Handler: handler}
	go func() { _ = server.Serve(listener) }()
	<-ctx.Done()
	t.Fatal("controlled refund receiver returned before termination")
}

func testRefundDeliveryRegisteredRecovery(t *testing.T) {
	f := newRefundFixture(t)
	key := notificationNewKey(t, "refund-delivery-registered")
	h := newRefundNotificationHarness(t, f, refundNotificationEnabledFor(f.clientA), nil)
	orderNo := refundUniqueOrderNo(t, "R-DELIVERY-REGISTERED")
	submitted := h.submit(t, f.clientA, f.paidA, orderNo)
	refundID := string(submitted.Order.ID)
	before := refundDeliveryReadRow(t, f, refundID)
	if before.status != "PENDING" || before.attemptCount != 0 || before.id == "" {
		t.Fatalf("registration fixture did not start with one pending notification: %+v", before)
	}

	receiverFixture := harness.NewRefundNotificationFixture(t)
	refundNotificationPrepare(t, receiverFixture, f.clientA, key, orderNo, refundID, f.paidA)
	receiver := refundNotificationStartReceiver(t, receiverFixture)

	firstClock := time.Now().UTC().Truncate(time.Microsecond)
	child := refundDeliveryStartHubChild(t, receiver.URL(), key, f.clientA, firstClock, refundDeliveryCrashRegistered)
	child.expect(t, refundDeliveryCrashRegistered)
	if requests := receiver.capture.count(); requests != 0 {
		t.Fatalf("registration boundary made %d network request(s), want zero", requests)
	}
	first := refundDeliveryReadRow(t, f, refundID)
	if first.id != before.id || first.status != "PENDING" || first.attemptCount != 1 ||
		first.currentNumber == nil || *first.currentNumber != 1 ||
		first.registeredAt == nil || !first.registeredAt.Equal(firstClock) ||
		first.deadline == nil || !first.deadline.Equal(firstClock.Add(notification.AttemptBudget)) ||
		first.finishedAt != nil || first.currentConfirmed != nil {
		t.Fatalf("registration boundary did not leave the original attempt pending: %+v", first)
	}
	child.kill(t)

	resumeAt := first.deadline.Add(5 * time.Second)
	stop := refundDeliveryStartClockWorker(t, h.store,
		refundNotificationLookup(map[string]notification.Destination{
			f.clientA: {URL: receiver.URL(), Key: []byte(key)},
		}), newRefundDeliveryClock(resumeAt))
	refundNotificationWaitConfirmed(t, f, refundID, refundDeliveryWaitBudget,
		"registration restart confirmation")
	stop()

	after := refundDeliveryReadRow(t, f, refundID)
	refundDeliveryRequireTimelyConfirmation(t, after)
	if after.id != before.id || after.status != "CONFIRMED" || after.attemptCount != 2 ||
		after.currentNumber == nil || *after.currentNumber != 2 ||
		after.nextAttemptAt != nil || after.confirmedAt == nil {
		t.Fatalf("registration restart did not confirm the original notification in exactly two attempts: %+v", after)
	}
	requests := receiver.capture.snapshot()
	if len(requests) != 1 {
		t.Fatalf("registration restart made %d network request(s), want one recovery send", len(requests))
	}
	want := refundDeliveryExpectedMessage(after)
	wantBody, err := json.Marshal(want)
	if err != nil {
		t.Fatal("registration restart expected body encoding failed")
	}
	refundDeliveryRequireSameDelivery(t, requests[0], want, wantBody, key)
	if effect := refundNotificationEffectCount(t, receiverFixture, f.clientA, before.id); effect != 1 {
		t.Fatalf("registration restart receiver effects = %d, want one", effect)
	}
	if got := f.countRefundNotifications(t, refundID); got != 1 {
		t.Fatalf("registration restart notification rows = %d, want one", got)
	}
	queried := h.query(t, f.clientA, orderNo)
	if queried.Result != "SUCCEEDED" {
		t.Fatalf("registration restart changed the original refund result to %s", queried.Result)
	}
	t.Logf("registration restart: attempts=%d requests=%d effects=1 notification=%s", after.attemptCount, len(requests), after.id)
}

func testRefundDeliveryReceiverRecovery(t *testing.T) {
	f := newRefundFixture(t)
	key := notificationNewKey(t, "refund-delivery-receiver")
	h := newRefundNotificationHarness(t, f, refundNotificationEnabledFor(f.clientA), nil)
	orderNo := refundUniqueOrderNo(t, "R-DELIVERY-RECEIVER")
	submitted := h.submit(t, f.clientA, f.paidA, orderNo)
	refundID := string(submitted.Order.ID)
	before := refundDeliveryReadRow(t, f, refundID)
	if before.status != "PENDING" || before.attemptCount != 0 || before.id == "" {
		t.Fatalf("receiver fixture did not start with one pending notification: %+v", before)
	}

	receiverFixture := harness.NewRefundNotificationFixture(t)
	refundNotificationPrepare(t, receiverFixture, f.clientA, key, orderNo, refundID, f.paidA)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal("controlled refund receiver listener could not be created")
	}
	t.Cleanup(func() { _ = listener.Close() })
	firstReceiver := refundDeliveryStartReceiverChild(t, listener, receiverFixture.Schema(), refundDeliveryReceiverHold)
	endpoint := "http://" + listener.Addr().String() + "/notify"

	workerStarted := time.Now()
	stop := refundDeliveryStartWorker(t, h.store,
		refundNotificationLookup(map[string]notification.Destination{
			f.clientA: {URL: endpoint, Key: []byte(key)},
		}))
	firstReceiver.expect(t, "acked="+before.id)
	elapsed := time.Since(workerStarted)
	if elapsed <= 0 || elapsed >= notification.AttemptBudget {
		t.Fatalf("controlled receiver persisted after %s, outside the real attempt window", elapsed)
	}
	if effect := refundNotificationEffectCount(t, receiverFixture, f.clientA, before.id); effect != 1 {
		t.Fatalf("controlled receiver effects before crash = %d, want one", effect)
	}
	first := refundDeliveryReadRow(t, f, refundID)
	if first.id != before.id || first.status != "PENDING" || first.attemptCount != 1 ||
		first.finishedAt != nil || first.currentConfirmed != nil {
		t.Fatalf("receiver boundary did not leave the first attempt unfinished before termination: %+v", first)
	}
	firstReceiver.kill(t)

	failed := refundDeliveryWaitRow(t, f, refundID, func(row refundDeliveryRow) bool {
		return row.status == "PENDING" && row.attemptCount == 1 && row.finishedAt != nil &&
			row.currentConfirmed != nil && !*row.currentConfirmed && row.nextAttemptAt != nil
	}, "receiver restart first attempt settlement")
	stop()

	if failed.lastFailure == nil ||
		(*failed.lastFailure != string(notification.FailureTransport) &&
			*failed.lastFailure != string(notification.FailureTimeout)) {
		t.Fatalf("withheld acknowledgement was not recorded as an unconfirmed delivery failure: %+v", failed)
	}

	secondReceiver := refundDeliveryStartReceiverChild(t, listener, receiverFixture.Schema(), refundDeliveryReceiverServe)
	stopRecovery := refundDeliveryStartClockWorker(t, h.store,
		refundNotificationLookup(map[string]notification.Destination{
			f.clientA: {URL: endpoint, Key: []byte(key)},
		}), newRefundDeliveryClock(*failed.nextAttemptAt))
	refundNotificationWaitConfirmed(t, f, refundID, refundDeliveryWaitBudget,
		"receiver restart confirmation")
	stopRecovery()

	after := refundDeliveryReadRow(t, f, refundID)
	refundDeliveryRequireTimelyConfirmation(t, after)
	if after.id != before.id || after.status != "CONFIRMED" || after.attemptCount != 2 ||
		after.nextAttemptAt != nil || after.confirmedAt == nil {
		t.Fatalf("receiver restart did not confirm the original notification in exactly two attempts: %+v", after)
	}
	if effect := refundNotificationEffectCount(t, receiverFixture, f.clientA, before.id); effect != 1 {
		t.Fatalf("receiver restart effects = %d, want one durable effect", effect)
	}

	// The same receiver schema now holds the original receipt. A validly signed
	// message with the same notification id but a different, fully prepared
	// refund correlation must be rejected without overwriting that receipt.
	secondOrderNo := refundUniqueOrderNo(t, "R-DELIVERY-CONFLICT")
	secondRefundID := payment.NewUUIDv4()
	secondPaymentID := f.seedPayment(t, f.clientA, 321, payment.ResultSucceeded)
	refundNotificationPrepare(t, receiverFixture, f.clientA, key, secondOrderNo, secondRefundID, secondPaymentID)
	conflict := notification.RefundMessage{
		EventType:      "refund.succeeded",
		NotificationID: before.id,
		PaymentID:      secondPaymentID,
		RefundID:       secondRefundID,
		RefundOrderNo:  secondOrderNo,
		Result:         "SUCCEEDED",
	}
	// First prove the alternate content is independently valid: the same bytes
	// under a fresh notification id must be accepted and processed once.
	probe := conflict
	probe.NotificationID = payment.NewUUIDv4()
	probeBody, err := json.Marshal(probe)
	if err != nil {
		t.Fatal("alternate refund correlation body encoding failed")
	}
	ctx, cancel := context.WithTimeout(context.Background(), us1RequestBudget)
	probeResponse, _, err := refundNotificationPostRaw(ctx, endpoint, probeBody, []byte(key))
	cancel()
	if err != nil {
		t.Fatal("alternate refund correlation request failed")
	}
	if probeResponse.StatusCode != http.StatusOK {
		t.Fatalf("validly signed and correlated alternate refund status = %d, want 200", probeResponse.StatusCode)
	}
	if effect := refundNotificationEffectCount(t, receiverFixture, f.clientA, probe.NotificationID); effect != 1 {
		t.Fatalf("alternate refund correlation effects = %d, want one", effect)
	}

	// Reuse the original notification id with that same valid alternate
	// content. Only the id collision with different content may reject it.
	conflictBody, err := json.Marshal(conflict)
	if err != nil {
		t.Fatal("same-id conflict body encoding failed")
	}
	ctx, cancel = context.WithTimeout(context.Background(), us1RequestBudget)
	conflictResponse, _, err := refundNotificationPostRaw(ctx, endpoint, conflictBody, []byte(key))
	cancel()
	if err != nil {
		t.Fatal("same-id conflict request failed")
	}
	if conflictResponse.StatusCode != http.StatusBadRequest {
		t.Fatalf("same-id different-content notification status = %d, want 400", conflictResponse.StatusCode)
	}
	if effect := refundNotificationEffectCount(t, receiverFixture, f.clientA, before.id); effect != 1 {
		t.Fatalf("same-id conflict changed the durable effect count to %d", effect)
	}

	// The original same-id/same-body message is still a duplicate acknowledgement
	// and must not add another effect.
	want := refundDeliveryExpectedMessage(after)
	wantBody, err := json.Marshal(want)
	if err != nil {
		t.Fatal("receiver restart expected body encoding failed")
	}
	ctx, cancel = context.WithTimeout(context.Background(), us1RequestBudget)
	replayResponse, replayBody, err := refundNotificationPostRaw(ctx, endpoint, wantBody, []byte(key))
	cancel()
	if err != nil {
		t.Fatal("receiver restart original replay failed")
	}
	if replayResponse.StatusCode != http.StatusOK {
		t.Fatalf("receiver restart original replay status = %d, want 200", replayResponse.StatusCode)
	}
	var ack struct {
		NotificationID string `json:"notification_id"`
	}
	if err := json.Unmarshal(replayBody, &ack); err != nil || ack.NotificationID != before.id {
		t.Fatal("receiver restart original replay did not echo the original notification id")
	}
	if effect := refundNotificationEffectCount(t, receiverFixture, f.clientA, before.id); effect != 1 {
		t.Fatalf("receiver restart original replay effects = %d, want one", effect)
	}
	if got := f.countRefundNotifications(t, refundID); got != 1 {
		t.Fatalf("receiver restart notification rows = %d, want one", got)
	}
	if queried := h.query(t, f.clientA, orderNo); queried.Result != "SUCCEEDED" {
		t.Fatalf("receiver restart changed the original refund result to %s", queried.Result)
	}
	secondReceiver.stop()
	t.Logf("receiver restart: attempts=%d effects=1 conflict=rejected replay=acknowledged first-failure=%s",
		after.attemptCount, *failed.lastFailure)
}

func testRefundDeliveryAckLostRecovery(t *testing.T) {
	f := newRefundFixture(t)
	key := notificationNewKey(t, "refund-delivery-ack-lost")
	h := newRefundNotificationHarness(t, f, refundNotificationEnabledFor(f.clientA), nil)
	orderNo := refundUniqueOrderNo(t, "R-DELIVERY-ACK-LOST")
	submitted := h.submit(t, f.clientA, f.paidA, orderNo)
	refundID := string(submitted.Order.ID)
	before := refundDeliveryReadRow(t, f, refundID)
	if before.status != "PENDING" || before.attemptCount != 0 || before.id == "" {
		t.Fatalf("ack-loss fixture did not start with one pending notification: %+v", before)
	}

	receiverFixture := harness.NewRefundNotificationFixture(t)
	refundNotificationPrepare(t, receiverFixture, f.clientA, key, orderNo, refundID, f.paidA)
	receiver := refundNotificationStartReceiver(t, receiverFixture)

	firstClock := time.Now().UTC().Truncate(time.Microsecond)
	child := refundDeliveryStartHubChild(t, receiver.URL(), key, f.clientA, firstClock, refundDeliveryCrashReceived)
	child.expect(t, refundDeliveryCrashReceived)
	first := refundDeliveryReadRow(t, f, refundID)
	if first.id != before.id || first.status != "PENDING" || first.attemptCount != 1 ||
		first.finishedAt != nil || first.currentConfirmed != nil {
		t.Fatalf("ack-loss boundary saved the acknowledgement before termination: %+v", first)
	}
	if requests := receiver.capture.count(); requests != 1 {
		t.Fatalf("ack-loss boundary reached %d receiver request(s), want one", requests)
	}
	if effect := refundNotificationEffectCount(t, receiverFixture, f.clientA, before.id); effect != 1 {
		t.Fatalf("ack-loss receiver effects = %d, want one before Hub termination", effect)
	}
	child.kill(t)

	resumeAt := first.deadline.Add(5 * time.Second)
	stop := refundDeliveryStartClockWorker(t, h.store,
		refundNotificationLookup(map[string]notification.Destination{
			f.clientA: {URL: receiver.URL(), Key: []byte(key)},
		}), newRefundDeliveryClock(resumeAt))
	refundNotificationWaitConfirmed(t, f, refundID, refundDeliveryWaitBudget,
		"ack-loss restart confirmation")
	stop()

	after := refundDeliveryReadRow(t, f, refundID)
	refundDeliveryRequireTimelyConfirmation(t, after)
	if after.id != before.id || after.status != "CONFIRMED" || after.attemptCount != 2 ||
		after.nextAttemptAt != nil || after.confirmedAt == nil {
		t.Fatalf("ack-loss restart did not confirm the original notification in exactly two attempts: %+v", after)
	}
	requests := receiver.capture.snapshot()
	if len(requests) != 2 {
		t.Fatalf("ack-loss restart made %d receiver request(s), want exactly two", len(requests))
	}
	want := refundDeliveryExpectedMessage(after)
	wantBody, err := json.Marshal(want)
	if err != nil {
		t.Fatal("ack-loss expected body encoding failed")
	}
	refundDeliveryRequireSameDelivery(t, requests[0], want, wantBody, key)
	refundDeliveryRequireSameDelivery(t, requests[1], want, wantBody, key)
	if !bytes.Equal(requests[0].Body, requests[1].Body) {
		t.Fatal("ack-loss retry changed the notification body")
	}
	if requests[0].Header.Get(notification.SignatureHeader) != requests[1].Header.Get(notification.SignatureHeader) {
		t.Fatal("ack-loss retry changed the notification signature")
	}
	if effect := refundNotificationEffectCount(t, receiverFixture, f.clientA, before.id); effect != 1 {
		t.Fatalf("ack-loss restart effects = %d, want one durable effect", effect)
	}
	if got := f.countRefundNotifications(t, refundID); got != 1 {
		t.Fatalf("ack-loss restart notification rows = %d, want one", got)
	}
	if queried := h.query(t, f.clientA, orderNo); queried.Result != "SUCCEEDED" {
		t.Fatalf("ack-loss restart changed the original refund result to %s", queried.Result)
	}
	t.Logf("ack-loss restart: attempts=%d requests=%d effects=1 same-body=true notification=%s",
		after.attemptCount, len(requests), after.id)
}

func testRefundDeliveryRegistrationExhaustion(t *testing.T) {
	f := newRefundFixture(t)
	key := notificationNewKey(t, "refund-delivery-exhaustion")
	h := newRefundNotificationHarness(t, f, refundNotificationEnabledFor(f.clientA), nil)
	orderNo := refundUniqueOrderNo(t, "R-DELIVERY-EXHAUSTION")
	submitted := h.submit(t, f.clientA, f.paidA, orderNo)
	refundID := string(submitted.Order.ID)
	before := refundDeliveryReadRow(t, f, refundID)
	if before.status != "PENDING" || before.attemptCount != 0 || before.id == "" {
		t.Fatalf("exhaustion fixture did not start with one pending notification: %+v", before)
	}

	receiverFixture := harness.NewRefundNotificationFixture(t)
	refundNotificationPrepare(t, receiverFixture, f.clientA, key, orderNo, refundID, f.paidA)
	receiver := refundNotificationStartReceiver(t, receiverFixture)

	now := time.Now().UTC().Truncate(time.Microsecond)
	var last refundDeliveryRow
	for number := 1; number <= notification.MaxAttempts; number++ {
		child := refundDeliveryStartHubChild(t, receiver.URL(), key, f.clientA, now, refundDeliveryCrashRegistered)
		child.expect(t, refundDeliveryCrashRegistered)
		row := refundDeliveryReadRow(t, f, refundID)
		if row.id != before.id || row.status != "PENDING" ||
			int(row.attemptCount) != number ||
			row.currentNumber == nil || int(*row.currentNumber) != number ||
			row.registeredAt == nil || !row.registeredAt.Equal(now) ||
			row.deadline == nil || !row.deadline.Equal(now.Add(notification.AttemptBudget)) ||
			row.finishedAt != nil || row.currentConfirmed != nil {
			child.kill(t)
			t.Fatalf("controlled registration %d is not the expected pending attempt: %+v", number, row)
		}
		child.kill(t)
		last = row
		switch number {
		case 1:
			now = row.deadline.Add(5 * time.Second)
		case 2:
			now = row.deadline.Add(30 * time.Second)
		}
	}
	if last.attemptCount != 3 {
		t.Fatalf("controlled registrations reached attempt_count=%d, want three", last.attemptCount)
	}
	if requests := receiver.capture.count(); requests != 0 {
		t.Fatalf("controlled registrations made %d network request(s), want zero", requests)
	}

	ctx, cancel := context.WithTimeout(context.Background(), us1RequestBudget)
	next, err := h.store.RegisterNext(ctx, *last.deadline)
	cancel()
	if err != nil || next != nil {
		t.Fatal("exhausted registration budget still produced a fourth attempt")
	}
	after := refundDeliveryReadRow(t, f, refundID)
	if after.id != before.id || after.status != "EXHAUSTED" || after.attemptCount != 3 ||
		after.finishedAt == nil || !after.finishedAt.Equal(*last.deadline) ||
		after.currentConfirmed == nil || *after.currentConfirmed ||
		after.nextAttemptAt != nil || after.confirmedAt != nil {
		t.Fatalf("exhausted notification did not settle as delivered-unconfirmed: %+v", after)
	}
	if requests := receiver.capture.count(); requests != 0 {
		t.Fatalf("exhausted notification sent %d network request(s), want zero", requests)
	}
	if got := f.countRefundNotifications(t, refundID); got != 1 {
		t.Fatalf("exhausted notification rows = %d, want one", got)
	}
	if queried := h.query(t, f.clientA, orderNo); queried.Result != "SUCCEEDED" {
		t.Fatalf("controlled exhaustion changed the original refund result to %s", queried.Result)
	}
	t.Logf("controlled registrations: attempts=3 requests=0 status=%s notification=%s", after.status, after.id)
}

func testRefundDeliveryLastAttemptExhaustion(t *testing.T) {
	f := newRefundFixture(t)
	key := notificationNewKey(t, "refund-delivery-last")
	h := newRefundNotificationHarness(t, f, refundNotificationEnabledFor(f.clientA), nil)
	orderNo := refundUniqueOrderNo(t, "R-DELIVERY-LAST")
	submitted := h.submit(t, f.clientA, f.paidA, orderNo)
	refundID := string(submitted.Order.ID)
	before := refundDeliveryReadRow(t, f, refundID)
	if before.status != "PENDING" || before.attemptCount != 0 || before.id == "" {
		t.Fatalf("last-attempt fixture did not start with one pending notification: %+v", before)
	}

	// Seed two earlier failed attempts through the real store. They are
	// registrations without any network send and deliberately carry no new
	// failure category, so the final state cannot invent a reason for the last
	// unacknowledged attempt.
	ctx, cancel := context.WithTimeout(context.Background(), us1RequestBudget)
	seedNow := time.Now().UTC().Truncate(time.Microsecond)
	first, err := h.store.RegisterNext(ctx, seedNow)
	if err != nil || first == nil || first.Number != 1 {
		cancel()
		t.Fatal("last-attempt fixture could not register its first attempt")
	}
	if err := h.store.Finish(ctx, *first, notification.Outcome{FinishedAt: first.Deadline}); err != nil {
		cancel()
		t.Fatal("last-attempt fixture could not settle its first attempt")
	}
	second, err := h.store.RegisterNext(ctx, first.Deadline.Add(5*time.Second))
	if err != nil || second == nil || second.Number != 2 {
		cancel()
		t.Fatal("last-attempt fixture could not register its second attempt")
	}
	if err := h.store.Finish(ctx, *second, notification.Outcome{FinishedAt: second.Deadline}); err != nil {
		cancel()
		t.Fatal("last-attempt fixture could not settle its second attempt")
	}
	cancel()
	thirdClock := second.Deadline.Add(30 * time.Second)

	receiverFixture := harness.NewRefundNotificationFixture(t)
	refundNotificationPrepare(t, receiverFixture, f.clientA, key, orderNo, refundID, f.paidA)
	receiver := refundNotificationStartReceiver(t, receiverFixture)

	child := refundDeliveryStartHubChild(t, receiver.URL(), key, f.clientA, thirdClock, refundDeliveryCrashReceived)
	child.expect(t, refundDeliveryCrashReceived)
	third := refundDeliveryReadRow(t, f, refundID)
	if third.id != before.id || third.status != "PENDING" || third.attemptCount != 3 ||
		third.finishedAt != nil || third.currentConfirmed != nil {
		t.Fatalf("last attempt was not received without a saved acknowledgement: %+v", third)
	}
	requests := receiver.capture.count()
	if requests != 1 {
		t.Fatalf("last attempt reached %d receiver request(s), want one", requests)
	}
	if effect := refundNotificationEffectCount(t, receiverFixture, f.clientA, before.id); effect != 1 {
		t.Fatalf("last attempt receiver effects = %d, want one", effect)
	}
	child.kill(t)

	// Recovery starts at the persisted third deadline. The first successful
	// RegisterNext must settle the abandoned last attempt and return no work.
	// The observation is the worker's own completed call, not a quiet sleep.
	results := make(chan refundDeliveryRegisterResult, 8)
	stop := refundDeliveryStartWorker(t, &refundDeliveryObservedRegisterRepository{
		RefundRepository: &refundDeliveryClockRepository{
			RefundRepository: h.store,
			now:              newRefundDeliveryClock(*third.deadline),
		},
		results: results,
	}, refundNotificationLookup(map[string]notification.Destination{
		f.clientA: {URL: receiver.URL(), Key: []byte(key)},
	}))
	defer stop()
	result := refundDeliveryAwaitRegisterResult(t, results)
	if result.err != nil {
		stop()
		t.Fatalf("last-attempt recovery RegisterNext returned an error instead of empty work")
	}
	if result.attempt != nil {
		stop()
		t.Fatalf("last-attempt recovery registered attempt %d after the third settlement", result.attempt.Number)
	}
	stop()

	after := refundDeliveryReadRow(t, f, refundID)
	if after.id != before.id || after.status != "EXHAUSTED" || after.attemptCount != 3 ||
		after.finishedAt == nil || !after.finishedAt.Equal(*third.deadline) ||
		after.currentConfirmed == nil || *after.currentConfirmed ||
		after.nextAttemptAt != nil || after.confirmedAt != nil {
		t.Fatalf("last attempt did not settle as exhausted without a fourth send: %+v", after)
	}
	if requests := receiver.capture.count(); requests != 1 {
		t.Fatalf("last-attempt recovery made %d total receiver request(s), want one", requests)
	}
	if effect := refundNotificationEffectCount(t, receiverFixture, f.clientA, before.id); effect != 1 {
		t.Fatalf("last-attempt recovery effects = %d, want one", effect)
	}
	if after.lastFailure != nil {
		t.Fatalf("last-attempt recovery invented failure category %q for the unobserved last receipt", *after.lastFailure)
	}
	if got := f.countRefundNotifications(t, refundID); got != 1 {
		t.Fatalf("last-attempt notification rows = %d, want one", got)
	}
	if queried := h.query(t, f.clientA, orderNo); queried.Result != "SUCCEEDED" {
		t.Fatalf("last-attempt exhaustion changed the original refund result to %s", queried.Result)
	}
	t.Logf("last attempt: attempts=3 requests=1 effects=1 status=%s no-fourth=true notification=%s",
		after.status, after.id)
}

// testRefundDeliveryUninterruptedInvalidAckExhaustion covers SC-004 with one
// production RefundWorker.Run loop against real PostgreSQL. The loop performs
// all three sends itself; the test never calls a send or settlement helper.
//
// The loopback receiver returns 200 JSON for a different notification id, so
// every real request receives an invalid acknowledgement. The 5s/30s retry gaps
// are not real sleeps: the test-only repository clock advances only after the
// parent independently reads the saved finish and next_attempt_at from
// PostgreSQL, then releases the same production loop. Every registration,
// completion, deadline, retry gap and exhaustion claim below comes from real
// persisted rows; the HTTP requests and invalid acknowledgements are real
// loopback traffic. The clock still includes real elapsed time, and each
// completion must be saved strictly before its persisted registration+3s
// deadline, so the logical advance cannot manufacture a timely settlement.
// This controlled advance is required because the existing database gate
// leaves the single ./tests package too little budget for a 35-second real
// wait.
func testRefundDeliveryUninterruptedInvalidAckExhaustion(t *testing.T) {
	f := newRefundFixture(t)
	key := notificationNewKey(t, "refund-delivery-uninterrupted")
	h := newRefundNotificationHarness(t, f, refundNotificationEnabledFor(f.clientA), nil)
	orderNo := refundUniqueOrderNo(t, "R-DELIVERY-UNINTERRUPTED")
	submitted := h.submit(t, f.clientA, f.paidA, orderNo)
	refundID := string(submitted.Order.ID)
	before := refundDeliveryReadRow(t, f, refundID)
	if before.status != "PENDING" || before.attemptCount != 0 || before.id == "" {
		t.Fatalf("uninterrupted fixture did not start with one pending notification: %+v", before)
	}

	capture, endpoint := refundDeliveryStartInvalidAckReceiver(t)
	clock := newRefundDeliveryAdvanceClock(time.Now().UTC().Add(2 * time.Minute))
	events := make(chan refundDeliveryGateEvent, 16)
	empty := make(chan error, 1)
	release := make(chan struct{})
	stop := refundDeliveryStartWorker(t, &refundDeliveryGatedRepository{
		RefundRepository: h.store,
		clock:            clock,
		events:           events,
		empty:            empty,
		release:          release,
	}, refundNotificationLookup(map[string]notification.Destination{
		f.clientA: {URL: endpoint, Key: []byte(key)},
	}))
	defer stop()
	// Defers run before t.Cleanup, so closing the gate first unblocks any held
	// production call before the worker stop cleanup waits for Run to return.
	defer close(release)

	var previousNextAttempt *time.Time
	for number := 1; number <= notification.MaxAttempts; number++ {
		refundDeliveryAwaitGate(t, events, refundDeliveryGateRegistered, number)
		registered := refundDeliveryReadRow(t, f, refundID)
		if registered.id != before.id || registered.status != "PENDING" ||
			int(registered.attemptCount) != number ||
			registered.currentNumber == nil || int(*registered.currentNumber) != number ||
			registered.registeredAt == nil || registered.deadline == nil ||
			!registered.deadline.Equal(registered.registeredAt.Add(notification.AttemptBudget)) ||
			registered.finishedAt != nil || registered.currentConfirmed != nil {
			t.Fatalf("uninterrupted registration %d is not a fresh three-second attempt: %+v", number, registered)
		}
		if previousNextAttempt != nil && registered.registeredAt.Before(*previousNextAttempt) {
			t.Fatalf("attempt %d was registered at %s before the saved previous next-attempt time %s",
				number, registered.registeredAt, previousNextAttempt)
		}
		refundDeliveryReleaseGate(t, release)

		refundDeliveryAwaitGate(t, events, refundDeliveryGateFinished, number)
		if requests := capture.count(); requests != number {
			t.Fatalf("attempt %d finished with %d real receiver request(s), want %d", number, requests, number)
		}
		finished := refundDeliveryReadRow(t, f, refundID)
		if finished.id != before.id || int(finished.attemptCount) != number ||
			finished.finishedAt == nil || finished.currentConfirmed == nil || *finished.currentConfirmed ||
			finished.registeredAt == nil || finished.deadline == nil ||
			finished.finishedAt.Before(*finished.registeredAt) ||
			!finished.finishedAt.Before(*finished.deadline) ||
			finished.lastFailure == nil || *finished.lastFailure != string(notification.FailureInvalidAck) {
			t.Fatalf("uninterrupted attempt %d did not save an invalid-ack completion before its deadline: %+v", number, finished)
		}
		if number < notification.MaxAttempts {
			delay := 5 * time.Second
			if number == 2 {
				delay = 30 * time.Second
			}
			wantNext := finished.finishedAt.Add(delay)
			if finished.nextAttemptAt == nil || !finished.nextAttemptAt.Equal(wantNext) {
				t.Fatalf("attempt %d next-attempt time = %v, want saved finish %s + %s",
					number, finished.nextAttemptAt, finished.finishedAt, delay)
			}
			previousNextAttempt = finished.nextAttemptAt
			clock.AdvanceTo(previousNextAttempt.Add(time.Millisecond))
		} else if finished.status != "EXHAUSTED" || finished.nextAttemptAt != nil ||
			finished.confirmedAt != nil {
			t.Fatalf("third uninterrupted attempt did not exhaust without another schedule: %+v", finished)
		}
		refundDeliveryReleaseGate(t, release)
	}

	// Let the same production loop perform its next RegisterNext. A successful
	// nil result is the empty-work milestone after the third settlement. An
	// error is not empty work, and any attempt event would be an unexpected
	// fourth registration, so both fail before the worker can be stopped.
	select {
	case err := <-empty:
		if err != nil {
			t.Fatalf("uninterrupted exhausted loop returned RegisterNext error instead of empty work")
		}
	case event := <-events:
		t.Fatalf("uninterrupted exhausted loop produced unexpected gate event %s/%d", event.kind, event.number)
	case <-time.After(refundDeliveryWaitBudget):
		t.Fatal("uninterrupted exhausted loop did not complete a successful empty RegisterNext")
	}
	stop()

	final := refundDeliveryReadRow(t, f, refundID)
	if final.id != before.id || final.status != "EXHAUSTED" ||
		final.attemptCount != 3 || final.nextAttemptAt != nil ||
		final.currentConfirmed == nil || *final.currentConfirmed ||
		final.finishedAt == nil || final.confirmedAt != nil {
		t.Fatalf("uninterrupted loop did not end as a three-registration exhaustion: %+v", final)
	}
	requests := capture.snapshot()
	if len(requests) != notification.MaxAttempts {
		t.Fatalf("uninterrupted loop made %d receiver request(s), want three", len(requests))
	}
	want := refundDeliveryExpectedMessage(final)
	wantBody, err := json.Marshal(want)
	if err != nil {
		t.Fatal("uninterrupted expected body encoding failed")
	}
	for _, request := range requests {
		refundDeliveryRequireSameDelivery(t, request, want, wantBody, key)
		if !bytes.Equal(requests[0].Body, request.Body) {
			t.Fatal("uninterrupted retry changed the notification body")
		}
	}
	if got := f.countRefundNotifications(t, refundID); got != 1 {
		t.Fatalf("uninterrupted notification rows = %d, want one", got)
	}
	if queried := h.query(t, f.clientA, orderNo); queried.Result != "SUCCEEDED" {
		t.Fatalf("uninterrupted delivery exhaustion changed the original refund result to %s", queried.Result)
	}
	t.Logf("uninterrupted loop: registrations=3 sends=3 invalid-acks=3 deadlines=registered+3s status=%s same-id=true same-body=true no-fourth=true",
		final.status)
}

// refundDeliveryAdvanceClock is a test-only logical clock. It includes real
// elapsed time, so a settlement still reflects the actual HTTP duration, and
// AdvanceTo only moves it forward after an independently observed DB state.
type refundDeliveryAdvanceClock struct {
	mu    sync.Mutex
	start time.Time
	base  time.Time
	jump  time.Duration
}

func newRefundDeliveryAdvanceClock(base time.Time) *refundDeliveryAdvanceClock {
	return &refundDeliveryAdvanceClock{start: time.Now(), base: base}
}

func (c *refundDeliveryAdvanceClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.currentLocked().UTC().Truncate(time.Microsecond)
}

func (c *refundDeliveryAdvanceClock) AdvanceTo(target time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	current := c.currentLocked()
	if target.After(current) {
		c.jump += target.Sub(current)
	}
}

func (c *refundDeliveryAdvanceClock) currentLocked() time.Time {
	return c.base.Add(time.Since(c.start)).Add(c.jump)
}

const (
	refundDeliveryGateRegistered = "registered"
	refundDeliveryGateFinished   = "finished"
)

type refundDeliveryGateEvent struct {
	kind   string
	number int
}

type refundDeliveryRegisterResult struct {
	attempt *notification.RefundAttempt
	err     error
}

// refundDeliveryObservedRegisterRepository reports the production worker's own
// completed RegisterNext result. The parent waits for a successful nil result;
// an error or an attempt is never treated as the empty-work milestone.
type refundDeliveryObservedRegisterRepository struct {
	notification.RefundRepository
	results chan<- refundDeliveryRegisterResult
}

func (r *refundDeliveryObservedRegisterRepository) RegisterNext(
	ctx context.Context,
	now time.Time,
) (*notification.RefundAttempt, error) {
	attempt, err := r.RefundRepository.RegisterNext(ctx, now)
	r.results <- refundDeliveryRegisterResult{attempt: attempt, err: err}
	return attempt, err
}

func refundDeliveryAwaitRegisterResult(
	t *testing.T,
	results <-chan refundDeliveryRegisterResult,
) refundDeliveryRegisterResult {
	t.Helper()
	select {
	case result := <-results:
		return result
	case <-time.After(refundDeliveryWaitBudget):
		t.Fatal("production refund loop did not complete its next RegisterNext")
	}
	return refundDeliveryRegisterResult{}
}

// refundDeliveryGatedRepository pauses the one production loop immediately
// after a committed registration or a committed finish. The parent reads the
// persisted row while the loop is held, then releases the same call.
type refundDeliveryGatedRepository struct {
	notification.RefundRepository
	clock   *refundDeliveryAdvanceClock
	events  chan<- refundDeliveryGateEvent
	empty   chan<- error
	release <-chan struct{}
}

func (r *refundDeliveryGatedRepository) RegisterNext(ctx context.Context, _ time.Time) (*notification.RefundAttempt, error) {
	attempt, err := r.RefundRepository.RegisterNext(ctx, r.clock.Now())
	if err != nil {
		select {
		case r.empty <- err:
		default:
		}
		return attempt, err
	}
	if attempt == nil {
		select {
		case r.empty <- nil:
		default:
		}
		return nil, nil
	}
	r.events <- refundDeliveryGateEvent{kind: refundDeliveryGateRegistered, number: attempt.Number}
	<-r.release
	return attempt, nil
}

func (r *refundDeliveryGatedRepository) Finish(
	ctx context.Context,
	attempt notification.RefundAttempt,
	outcome notification.Outcome,
) error {
	if !outcome.FinishedAt.IsZero() {
		outcome.FinishedAt = r.clock.Now()
	}
	if err := r.RefundRepository.Finish(ctx, attempt, outcome); err != nil {
		return err
	}
	r.events <- refundDeliveryGateEvent{kind: refundDeliveryGateFinished, number: attempt.Number}
	<-r.release
	return nil
}

func refundDeliveryAwaitGate(
	t *testing.T,
	events <-chan refundDeliveryGateEvent,
	kind string,
	number int,
) {
	t.Helper()
	select {
	case event := <-events:
		if event.kind != kind || event.number != number {
			t.Fatalf("uninterrupted gate event = %s/%d, want %s/%d", event.kind, event.number, kind, number)
		}
	case <-time.After(refundDeliveryWaitBudget):
		t.Fatalf("uninterrupted loop did not reach %s gate %d", kind, number)
	}
}

func refundDeliveryReleaseGate(t *testing.T, release chan<- struct{}) {
	t.Helper()
	select {
	case release <- struct{}{}:
	case <-time.After(refundDeliveryWaitBudget):
		t.Fatal("uninterrupted loop did not accept the test gate release")
	}
}

func refundDeliveryStartInvalidAckReceiver(t *testing.T) (*refundNotificationCapture, string) {
	t.Helper()
	capture := &refundNotificationCapture{}
	server := httptest.NewServer(refundNotificationCaptureHandler(http.HandlerFunc(
		func(writer http.ResponseWriter, _ *http.Request) {
			writer.Header().Set("Content-Type", "application/json")
			writer.WriteHeader(http.StatusOK)
			_, _ = writer.Write([]byte(`{"notification_id":"invalid-ack-id"}`))
		},
	), capture))
	t.Cleanup(server.Close)
	return capture, server.URL + "/invalid-ack"
}

// refundDeliveryHubProcess is one same-test-binary child running the real
// refund store and worker against real PostgreSQL.
type refundDeliveryHubProcess struct {
	cmd     *exec.Cmd
	control *os.File
	reader  *bufio.Reader
}

func refundDeliveryStartHubChild(
	t *testing.T,
	endpoint, key, clientID string,
	clock time.Time,
	crashPoint string,
) *refundDeliveryHubProcess {
	t.Helper()
	binary, err := os.Executable()
	if err != nil {
		t.Fatal("controlled refund delivery binary not available")
	}
	read, write, err := os.Pipe()
	if err != nil {
		t.Fatal("controlled refund delivery pipe unavailable")
	}
	child := exec.Command(binary, "-test.run", "^TestRefundNotificationDeliveryHubChild$")
	child.Env = append(os.Environ(),
		refundDeliveryHubChildMarker+"=1",
		refundDeliveryHubChildClock+"="+strconv.FormatInt(clock.UnixNano(), 10),
		refundDeliveryHubChildEndpoint+"="+endpoint,
		refundDeliveryHubChildKey+"="+key,
		refundDeliveryHubChildClient+"="+clientID,
		refundDeliveryHubChildCrash+"="+crashPoint,
	)
	child.ExtraFiles = []*os.File{write}
	if err := child.Start(); err != nil {
		_ = read.Close()
		_ = write.Close()
		t.Fatal("controlled refund delivery child could not start")
	}
	_ = write.Close()
	process := &refundDeliveryHubProcess{
		cmd:     child,
		control: read,
		reader:  bufio.NewReader(read),
	}
	t.Cleanup(process.stop)
	return process
}

func (p *refundDeliveryHubProcess) expect(t *testing.T, marker string) {
	t.Helper()
	if p == nil || p.control == nil || p.reader == nil {
		t.Fatal("controlled refund delivery process is unavailable")
	}
	if err := p.control.SetReadDeadline(time.Now().Add(refundDeliveryWaitBudget)); err != nil {
		t.Fatal("controlled refund delivery read deadline unavailable")
	}
	line, err := p.reader.ReadString('\n')
	if err != nil || strings.TrimSpace(line) != marker {
		t.Fatalf("controlled refund delivery marker = %q, want %q", strings.TrimSpace(line), marker)
	}
}

func (p *refundDeliveryHubProcess) kill(t *testing.T) {
	t.Helper()
	if p == nil || p.cmd == nil || p.cmd.Process == nil || p.cmd.ProcessState != nil {
		t.Fatal("controlled refund delivery process already exited")
	}
	if err := p.cmd.Process.Kill(); err != nil {
		t.Fatal("controlled refund delivery process could not be terminated")
	}
	exit, ok := p.cmd.Wait().(*exec.ExitError)
	if !ok || exit.ProcessState.Exited() {
		t.Fatal("controlled refund delivery process did not terminate by signal")
	}
	status, ok := exit.ProcessState.Sys().(syscall.WaitStatus)
	if !ok || status.Signal() != syscall.SIGKILL {
		t.Fatal("controlled refund delivery process was not terminated by SIGKILL")
	}
}

func (p *refundDeliveryHubProcess) stop() {
	if p == nil {
		return
	}
	if p.control != nil {
		_ = p.control.Close()
	}
	if p.cmd != nil && p.cmd.ProcessState == nil {
		_ = p.cmd.Process.Kill()
		_ = p.cmd.Wait()
	}
}

// refundDeliveryReceiverProcess is one same-test-binary receiver child bound to
// a parent-owned listener address that survives SIGKILL.
type refundDeliveryReceiverProcess struct {
	cmd     *exec.Cmd
	control *os.File
	reader  *bufio.Reader
}

func refundDeliveryStartReceiverChild(
	t *testing.T,
	listener net.Listener,
	schema, mode string,
) *refundDeliveryReceiverProcess {
	t.Helper()
	tcp, ok := listener.(*net.TCPListener)
	if !ok {
		t.Fatal("controlled refund receiver listener is not TCP")
	}
	binary, err := os.Executable()
	if err != nil {
		t.Fatal("controlled refund receiver binary not available")
	}
	read, write, err := os.Pipe()
	if err != nil {
		t.Fatal("controlled refund receiver pipe unavailable")
	}
	listenerFile, err := tcp.File()
	if err != nil {
		_ = read.Close()
		_ = write.Close()
		t.Fatal("controlled refund receiver listener clone unavailable")
	}
	child := exec.Command(binary, "-test.run", "^TestRefundNotificationDeliveryReceiverChild$")
	child.Env = append(os.Environ(),
		refundDeliveryReceiverChildMarker+"=1",
		refundDeliveryReceiverChildSchema+"="+schema,
		refundDeliveryReceiverChildMode+"="+mode,
	)
	child.ExtraFiles = []*os.File{write, listenerFile}
	if err := child.Start(); err != nil {
		_ = read.Close()
		_ = write.Close()
		_ = listenerFile.Close()
		t.Fatal("controlled refund receiver child could not start")
	}
	_ = write.Close()
	_ = listenerFile.Close()
	process := &refundDeliveryReceiverProcess{
		cmd:     child,
		control: read,
		reader:  bufio.NewReader(read),
	}
	t.Cleanup(process.stop)
	process.expect(t, "listening")
	return process
}

func (p *refundDeliveryReceiverProcess) expect(t *testing.T, marker string) {
	t.Helper()
	if p == nil || p.control == nil || p.reader == nil {
		t.Fatal("controlled refund receiver process is unavailable")
	}
	if err := p.control.SetReadDeadline(time.Now().Add(refundDeliveryWaitBudget)); err != nil {
		t.Fatal("controlled refund receiver read deadline unavailable")
	}
	line, err := p.reader.ReadString('\n')
	if err != nil || strings.TrimSpace(line) != marker {
		t.Fatalf("controlled refund receiver marker = %q, want %q", strings.TrimSpace(line), marker)
	}
}

func (p *refundDeliveryReceiverProcess) kill(t *testing.T) {
	t.Helper()
	if p == nil || p.cmd == nil || p.cmd.Process == nil || p.cmd.ProcessState != nil {
		t.Fatal("controlled refund receiver process already exited")
	}
	if err := p.cmd.Process.Kill(); err != nil {
		t.Fatal("controlled refund receiver process could not be terminated")
	}
	exit, ok := p.cmd.Wait().(*exec.ExitError)
	if !ok || exit.ProcessState.Exited() {
		t.Fatal("controlled refund receiver process did not terminate by signal")
	}
	status, ok := exit.ProcessState.Sys().(syscall.WaitStatus)
	if !ok || status.Signal() != syscall.SIGKILL {
		t.Fatal("controlled refund receiver process was not terminated by SIGKILL")
	}
}

func (p *refundDeliveryReceiverProcess) stop() {
	if p == nil {
		return
	}
	if p.control != nil {
		_ = p.control.Close()
	}
	if p.cmd != nil && p.cmd.ProcessState == nil {
		_ = p.cmd.Process.Kill()
		_ = p.cmd.Wait()
	}
}

// refundDeliveryClockRepository is the bounded test clock over the real refund
// store. Only registration and settlement timestamps use the offset clock; the
// HTTP request deadline remains the persisted absolute time, and Finish keeps
// the real elapsed duration by evaluating the clock at settlement.
type refundDeliveryClockRepository struct {
	notification.RefundRepository
	now func() time.Time
}

func (r *refundDeliveryClockRepository) RegisterNext(ctx context.Context, _ time.Time) (*notification.RefundAttempt, error) {
	return r.RefundRepository.RegisterNext(ctx, r.now().UTC().Truncate(time.Microsecond))
}

func (r *refundDeliveryClockRepository) Finish(
	ctx context.Context,
	attempt notification.RefundAttempt,
	outcome notification.Outcome,
) error {
	if !outcome.FinishedAt.IsZero() {
		outcome.FinishedAt = r.now().UTC().Truncate(time.Microsecond)
	}
	return r.RefundRepository.Finish(ctx, attempt, outcome)
}

func newRefundDeliveryClock(logicalStart time.Time) func() time.Time {
	started := time.Now()
	return func() time.Time {
		return logicalStart.Add(time.Since(started)).UTC().Truncate(time.Microsecond)
	}
}

func refundDeliveryStartClockWorker(
	t *testing.T,
	store *postgres.RefundStore,
	lookup func(string) (notification.Destination, bool),
	clock func() time.Time,
) func() {
	t.Helper()
	return refundDeliveryStartWorker(t, &refundDeliveryClockRepository{RefundRepository: store, now: clock}, lookup)
}

func refundDeliveryStartWorker(
	t *testing.T,
	repo notification.RefundRepository,
	lookup func(string) (notification.Destination, bool),
) func() {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	worker := notification.NewRefundWorker(repo, lookup)
	done := make(chan struct{})
	go func() {
		defer close(done)
		worker.Run(ctx)
	}()
	var once sync.Once
	stop := func() {
		once.Do(func() {
			cancel()
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Error("refund delivery worker did not stop")
			}
		})
	}
	t.Cleanup(stop)
	return stop
}

type refundDeliveryRow struct {
	id               string
	refundID         string
	paymentID        string
	clientID         string
	orderNo          string
	result           string
	status           string
	attemptCount     int16
	currentNumber    *int16
	registeredAt     *time.Time
	deadline         *time.Time
	finishedAt       *time.Time
	currentConfirmed *bool
	nextAttemptAt    *time.Time
	confirmedAt      *time.Time
	lastFailure      *string
}

func refundDeliveryReadRow(t *testing.T, f refundFixture, refundID string) refundDeliveryRow {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), us1RequestBudget)
	defer cancel()
	var row refundDeliveryRow
	err := f.pool.QueryRow(ctx, `
		SELECT id::text, refund_id::text, payment_order_id::text, client_id,
		       refund_order_no, result, status, attempt_count,
		       current_attempt_number, current_attempt_registered_at,
		       current_attempt_deadline, current_attempt_finished_at,
		       current_attempt_confirmed, next_attempt_at, confirmed_at, last_failure
		FROM refund_notifications
		WHERE refund_id = $1
	`, refundID).Scan(
		&row.id, &row.refundID, &row.paymentID, &row.clientID,
		&row.orderNo, &row.result, &row.status, &row.attemptCount,
		&row.currentNumber, &row.registeredAt, &row.deadline, &row.finishedAt,
		&row.currentConfirmed, &row.nextAttemptAt, &row.confirmedAt, &row.lastFailure,
	)
	if err != nil {
		t.Fatalf("controlled refund delivery row read failed (%s)", us1SQLState(err))
	}
	return row
}

func refundDeliveryWaitRow(
	t *testing.T,
	f refundFixture,
	refundID string,
	ready func(refundDeliveryRow) bool,
	label string,
) refundDeliveryRow {
	t.Helper()
	deadline := time.Now().Add(refundDeliveryWaitBudget)
	for {
		row := refundDeliveryReadRow(t, f, refundID)
		if ready(row) {
			return row
		}
		if !time.Now().Before(deadline) {
			t.Fatalf("%s did not reach the expected persisted state: %+v", label, row)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func refundDeliveryExpectedMessage(row refundDeliveryRow) notification.RefundMessage {
	return notification.RefundMessage{
		EventType:      "refund.succeeded",
		NotificationID: row.id,
		PaymentID:      row.paymentID,
		RefundID:       row.refundID,
		RefundOrderNo:  row.orderNo,
		Result:         row.result,
	}
}

func refundDeliveryRequireTimelyConfirmation(t *testing.T, row refundDeliveryRow) {
	t.Helper()
	if row.registeredAt == nil || row.confirmedAt == nil {
		t.Fatalf("confirmed refund notification lacks registration or confirmation time: %+v", row)
	}
	window := row.confirmedAt.Sub(*row.registeredAt)
	if window < 0 || window >= notification.AttemptBudget {
		t.Fatalf("refund confirmation window %s is not a real timely settlement", window)
	}
}

func refundDeliveryRequireSameDelivery(
	t *testing.T,
	request refundNotificationCaptureRequest,
	want notification.RefundMessage,
	wantBody []byte,
	key string,
) {
	t.Helper()
	if request.Method != http.MethodPost {
		t.Fatalf("refund delivery method = %q, want POST", request.Method)
	}
	if request.Parsed.NotificationID != want.NotificationID ||
		request.Parsed.PaymentID != want.PaymentID ||
		request.Parsed.RefundID != want.RefundID ||
		request.Parsed.RefundOrderNo != want.RefundOrderNo ||
		request.Parsed.EventType != want.EventType ||
		request.Parsed.Result != want.Result {
		t.Fatal("refund delivery six-field identity mismatch")
	}
	if !bytes.Equal(request.Body, wantBody) {
		t.Fatal("refund delivery body is not the expected same-id/same-body bytes")
	}
	if got, wantSignature := request.Header.Get(notification.SignatureHeader),
		refundNotificationSign(wantBody, []byte(key)); got != wantSignature {
		t.Fatal("refund delivery signature does not cover the expected body")
	}
}

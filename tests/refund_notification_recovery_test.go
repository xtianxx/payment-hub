//go:build integration

package tests

// T014 covers recovery and dual-instance first-confirmation behavior for refund
// notifications. The regular Hub runtime does not start refund notification
// delivery until T021, so these scenarios use an explicit test-controlled
// assembly: the production refund store, Mock refund channel, refund service,
// and refund notification worker, with eligibility fixed by the test. No public
// delivery switch or normal Hub environment is involved.
//
// The process-exit scenario runs the confirmation assembly in a separate real
// OS process and terminates it after the refund and its PENDING outbox row are
// committed but before any attempt is registered. A second test process runs
// only the delivery worker against the same database and must deliver the
// original notification id exactly once.
//
// The dual-instance scenario assembles two independent confirmation instances
// with the same per-client eligibility and lets each win one round through real
// PostgreSQL row contention. Only one delivery worker is started; the second
// instance keeps its confirmation eligibility. Actual Mock method invocation
// counts, not Mock row counts, prove that no recovery path re-initiated a refund.

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"payment-hub/internal/mock"
	"payment-hub/internal/notification"
	"payment-hub/internal/payment"
	"payment-hub/internal/postgres"
	"payment-hub/internal/refund"
	"payment-hub/tests/harness"
)

const (
	refundNotificationRecoveryChildModeEnv     = "PAYMENT_HUB_REFUND_NOTICE_RECOVERY_CHILD_MODE"
	refundNotificationRecoveryChildClientEnv   = "PAYMENT_HUB_REFUND_NOTICE_RECOVERY_CHILD_CLIENT"
	refundNotificationRecoveryChildPaymentEnv  = "PAYMENT_HUB_REFUND_NOTICE_RECOVERY_CHILD_PAYMENT"
	refundNotificationRecoveryChildOrderEnv    = "PAYMENT_HUB_REFUND_NOTICE_RECOVERY_CHILD_ORDER"
	refundNotificationRecoveryChildEndpointEnv = "PAYMENT_HUB_REFUND_NOTICE_RECOVERY_CHILD_ENDPOINT"

	refundNotificationRecoveryChildConfirm = "confirm"
	refundNotificationRecoveryChildDeliver = "deliver"

	// The receiver fixture and the delivery child must use the same test-only
	// key. It is fake material and is never logged.
	refundNotificationRecoveryKey = "fake-refund-notification-recovery-key"
)

var errRefundNotificationRecoveryHiddenCommitReceipt = errors.New(
	"refund notification recovery: hide post-commit receipt",
)

func TestRefundNotificationRecovery(t *testing.T) {
	t.Run("process exit before first attempt recovers the original notification id", func(t *testing.T) {
		testRefundNotificationRecoveryProcessExit(t)
	})
	t.Run("refund initiated before enablement is notified when queried after enablement", func(t *testing.T) {
		testRefundNotificationRecoveryAfterEnablement(t)
	})
	t.Run("successful refund replay and stale conflicting result preserve the single notification", func(t *testing.T) {
		testRefundNotificationRecoveryReplayConflict(t)
	})
	t.Run("two eligible instances each win one first confirmation and produce one notification", func(t *testing.T) {
		testRefundNotificationRecoveryDualInstance(t)
	})
	t.Run("query confirmation commit receipt unknown uses the bounded committed read-back", func(t *testing.T) {
		testRefundNotificationRecoveryQueryIndeterminate(t)
	})
}

// TestRefundNotificationRecoveryChild is the child-only entry point used by the
// process-exit scenario. A normal package run has no child mode set and does
// nothing.
func TestRefundNotificationRecoveryChild(t *testing.T) {
	mode := os.Getenv(refundNotificationRecoveryChildModeEnv)
	if mode == "" {
		return
	}
	switch mode {
	case refundNotificationRecoveryChildConfirm:
		refundNotificationRecoveryChildConfirmRefund(t)
	case refundNotificationRecoveryChildDeliver:
		refundNotificationRecoveryChildDeliverNotifications(t)
	default:
		t.Fatal("refund notification recovery: invalid child mode")
	}
}

func refundNotificationRecoveryChildConfirmRefund(t *testing.T) {
	clientID := os.Getenv(refundNotificationRecoveryChildClientEnv)
	paymentID := os.Getenv(refundNotificationRecoveryChildPaymentEnv)
	orderNo := os.Getenv(refundNotificationRecoveryChildOrderEnv)
	if clientID == "" || paymentID == "" || orderNo == "" {
		t.Fatal("refund notification recovery: incomplete confirmation child input")
	}
	signal := os.NewFile(3, "refund-notification-confirmed")
	if signal == nil {
		t.Fatal("refund notification recovery: confirmation signal unavailable")
	}
	defer signal.Close()

	pool := harness.OpenRefundPostgresPool(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	store := postgres.NewRefundStore(pool).WithNotificationsEnabled(func(id string) bool {
		return id == clientID
	})
	service := refund.NewService(store, mock.NewRefundChannel(pool, nil), ctx)
	result, err := service.Submit(ctx, payment.RequestID(payment.NewUUIDv4()), refund.SubmitInput{
		ClientID:       clientID,
		RefundOrderNo:  orderNo,
		PaymentOrderID: payment.PaymentOrderID(paymentID),
	})
	if err != nil || result.Order == nil || result.Order.Result != refund.ResultSucceeded {
		t.Fatal("refund notification recovery: confirmation child did not commit a successful refund")
	}
	if _, err := io.WriteString(signal, "committed"); err != nil {
		t.Fatal("refund notification recovery: confirmation child could not report the commit")
	}
	// The caller terminates this process. No delivery worker is started here,
	// so the first attempt cannot have been registered.
	<-ctx.Done()
	t.Fatal("refund notification recovery: confirmation child outlived its test window")
}

func refundNotificationRecoveryChildDeliverNotifications(t *testing.T) {
	clientID := os.Getenv(refundNotificationRecoveryChildClientEnv)
	endpoint := os.Getenv(refundNotificationRecoveryChildEndpointEnv)
	if clientID == "" || endpoint == "" {
		t.Fatal("refund notification recovery: incomplete delivery child input")
	}
	key := []byte(refundNotificationRecoveryKey)
	if err := notification.ValidateDestination(notification.Destination{URL: endpoint, Key: key}); err != nil {
		t.Fatal("refund notification recovery: invalid delivery child destination")
	}
	signal := os.NewFile(3, "refund-notification-worker-ready")
	if signal == nil {
		t.Fatal("refund notification recovery: delivery signal unavailable")
	}
	defer signal.Close()

	pool := harness.OpenRefundPostgresPool(t)
	store := postgres.NewRefundStore(pool).WithNotificationsEnabled(func(id string) bool {
		return id == clientID
	})
	worker := notification.NewRefundWorker(store, func(id string) (notification.Destination, bool) {
		if id != clientID {
			return notification.Destination{}, false
		}
		return notification.Destination{URL: endpoint, Key: key}, true
	})
	if _, err := io.WriteString(signal, "ready"); err != nil {
		t.Fatal("refund notification recovery: delivery child could not report readiness")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	worker.Run(ctx)
	t.Fatal("refund notification recovery: delivery child returned before its test window")
}

func testRefundNotificationRecoveryProcessExit(t *testing.T) {
	t.Helper()
	f := newRefundFixture(t)
	const amount int64 = 2100
	paymentID := f.seedPayment(t, f.clientA, amount, payment.ResultSucceeded)
	orderNo := refundUniqueOrderNo(t, "R-NOTIFY-RESTART")

	confirmer := refundNotificationRecoveryStartChild(t, refundNotificationRecoveryChildConfirm, map[string]string{
		refundNotificationRecoveryChildClientEnv:  f.clientA,
		refundNotificationRecoveryChildPaymentEnv: paymentID,
		refundNotificationRecoveryChildOrderEnv:   orderNo,
	})
	confirmer.awaitMarker(t, "committed")
	confirmer.kill(t)

	fact, found := f.readRefundByOrderNo(t, f.clientA, orderNo)
	if !found || fact.result != string(refund.ResultSucceeded) || fact.confirmedAt == nil {
		t.Fatal("refund notification recovery: process exit did not leave a committed successful refund")
	}
	state := refundNotificationRecoveryRequirePending(t, f, fact.id, paymentID, orderNo)
	refundNotificationRecoveryRequireNoAttempt(t, f, fact.id)
	if got := f.countRefundNotifications(t, fact.id); got != 1 {
		t.Fatalf("refund notification recovery: process exit persisted %d notification(s), want 1", got)
	}

	receiverFixture := harness.NewRefundNotificationFixture(t)
	refundNotificationPrepare(t, receiverFixture, f.clientA, refundNotificationRecoveryKey, orderNo, fact.id, paymentID)
	receiver := refundNotificationStartReceiver(t, receiverFixture)
	deliverer := refundNotificationRecoveryStartChild(t, refundNotificationRecoveryChildDeliver, map[string]string{
		refundNotificationRecoveryChildClientEnv:   f.clientA,
		refundNotificationRecoveryChildEndpointEnv: receiver.URL(),
	})
	deliverer.awaitMarker(t, "ready")

	confirmed := refundNotificationWaitConfirmed(t, f, fact.id, refundNotificationDeliveryBudget,
		"restart after pre-attempt process exit")
	if confirmed.id != state.id {
		t.Fatalf("refund notification recovery: restarted delivery changed the notification id: got %s want %s",
			confirmed.id, state.id)
	}
	if confirmed.attemptCount != 1 {
		t.Fatalf("refund notification recovery: restarted delivery used %d attempts, want 1", confirmed.attemptCount)
	}
	if confirmed.currentAttemptConfirmed == nil || !*confirmed.currentAttemptConfirmed {
		t.Fatal("refund notification recovery: restarted delivery lacks a confirmed current attempt")
	}

	request := refundNotificationWaitRequests(t, receiver.capture, 1,
		refundNotificationDeliveryBudget, "restart refund notification")[0]
	refundNotificationRequireMessage(t, request, notification.RefundMessage{
		NotificationID: state.id,
		PaymentID:      paymentID,
		RefundID:       fact.id,
		RefundOrderNo:  orderNo,
		EventType:      refundNotificationEventType,
		Result:         "SUCCEEDED",
	})
	if effect := refundNotificationEffectCount(t, receiverFixture, f.clientA, state.id); effect != 1 {
		t.Fatalf("refund notification recovery: restarted delivery produced %d Mock effect(s), want 1", effect)
	}
	deliverer.kill(t)
	if got := receiver.capture.count(); got != 1 {
		t.Fatalf("refund notification recovery: stopped delivery process left %d request(s), want exactly 1", got)
	}
	refundNotificationRecoveryRequireSettled(t, f, fact.id, state.id)

	if got := f.countRefundNotifications(t, fact.id); got != 1 {
		t.Fatalf("refund notification recovery: restart persisted %d notification(s), want 1", got)
	}
	t.Logf("refund notification recovery process exit: notification=%s attempts=1 requests=1 effects=1",
		state.id)
}

func testRefundNotificationRecoveryAfterEnablement(t *testing.T) {
	t.Helper()
	f := newRefundFixture(t)
	key := notificationNewKey(t, "refund-recovery-enable")
	life, cancelLife := context.WithCancel(context.Background())
	t.Cleanup(cancelLife)

	// The one real Mock initiation inserts its terminal fact and is then
	// disguised as an unavailable receipt. The Hub therefore keeps the refund
	// UNKNOWN even though the channel effect already exists.
	initiationMock := &refundNotificationRecoveryCountingMock{
		inner:                 mock.NewRefundChannel(f.pool, nil),
		hideInitiationReceipt: true,
	}
	disabledService := refund.NewService(
		postgres.NewRefundStore(f.pool),
		initiationMock,
		life,
	)
	orderNo := refundUniqueOrderNo(t, "R-NOTIFY-LATE-ENABLE")
	ctx, cancel := context.WithTimeout(context.Background(), us1RequestBudget)
	submitted, err := disabledService.Submit(ctx, payment.RequestID(payment.NewUUIDv4()), refund.SubmitInput{
		ClientID:       f.clientA,
		RefundOrderNo:  orderNo,
		PaymentOrderID: payment.PaymentOrderID(f.paidA),
	})
	cancel()
	if err != nil || submitted.Order == nil || submitted.Order.Result != refund.ResultUnknown {
		t.Fatalf("refund notification recovery: pre-enablement submission result = %v err=%v",
			submitted.Order, err)
	}
	refundID := string(submitted.Order.ID)
	if len(submitted.Issues) != 1 || submitted.Issues[0] != refund.IssueMockUnavailable {
		t.Fatalf("refund notification recovery: pre-enablement issues = %v, want MOCK_REFUND_UNAVAILABLE",
			submitted.Issues)
	}
	if initiationMock.initiations.Load() != 1 || initiationMock.verifications.Load() != 0 {
		t.Fatalf("refund notification recovery: pre-enablement Mock calls initiations=%d verifications=%d, want 1/0",
			initiationMock.initiations.Load(), initiationMock.verifications.Load())
	}
	mockFact, found := f.readMockRefundFact(t, refundID)
	if !found || mockFact.refundID != refundID || mockFact.paymentID != f.paidA ||
		mockFact.result != string(refund.ResultSucceeded) {
		t.Fatal("refund notification recovery: the hidden initiation receipt left no committed Mock fact")
	}
	if got := f.countRefundNotifications(t, refundID); got != 0 {
		t.Fatalf("refund notification recovery: disabled initiation persisted %d notification(s)", got)
	}

	enabledStore := postgres.NewRefundStore(f.pool).
		WithNotificationsEnabled(refundNotificationEnabledFor(f.clientA))
	queryMock := &refundNotificationRecoveryCountingMock{
		inner: mock.NewRefundChannel(f.pool, nil),
	}
	enabledService := refund.NewService(enabledStore, queryMock, life)

	ctx, cancel = context.WithTimeout(context.Background(), us1RequestBudget)
	queried, err := enabledService.Query(ctx, payment.RequestID(payment.NewUUIDv4()),
		refund.QueryInput{ClientID: f.clientA, RefundOrderNo: orderNo})
	cancel()
	if err != nil || queried.Order.Result != refund.ResultSucceeded || len(queried.Issues) != 0 {
		t.Fatalf("refund notification recovery: post-enablement query result = %s issues=%v err=%v",
			queried.Order.Result, queried.Issues, err)
	}
	if queryMock.initiations.Load() != 0 || queryMock.verifications.Load() != 1 {
		t.Fatalf("refund notification recovery: post-enablement query Mock calls initiations=%d verifications=%d, want 0/1",
			queryMock.initiations.Load(), queryMock.verifications.Load())
	}
	if total := initiationMock.initiations.Load() + queryMock.initiations.Load(); total != 1 {
		t.Fatalf("refund notification recovery: total real Mock initiations = %d, want exactly 1", total)
	}

	state := refundNotificationRecoveryRequirePending(t, f, refundID, f.paidA, orderNo)
	if got := f.countRefundNotifications(t, refundID); got != 1 {
		t.Fatalf("refund notification recovery: post-enablement query persisted %d notification(s), want 1", got)
	}

	receiverFixture := harness.NewRefundNotificationFixture(t)
	refundNotificationPrepare(t, receiverFixture, f.clientA, key, orderNo, refundID, f.paidA)
	receiver := refundNotificationStartReceiver(t, receiverFixture)
	stopWorker := refundNotificationStartWorker(t, enabledStore, refundNotificationLookup(map[string]notification.Destination{
		f.clientA: {URL: receiver.URL(), Key: []byte(key)},
	}))

	request := refundNotificationWaitRequests(t, receiver.capture, 1,
		refundNotificationDeliveryBudget, "post-enablement refund notification")[0]
	refundNotificationRequireMessage(t, request, notification.RefundMessage{
		NotificationID: state.id,
		PaymentID:      f.paidA,
		RefundID:       refundID,
		RefundOrderNo:  orderNo,
		EventType:      refundNotificationEventType,
		Result:         "SUCCEEDED",
	})
	confirmed := refundNotificationWaitConfirmed(t, f, refundID, refundNotificationDeliveryBudget,
		"post-enablement refund notification confirmation")
	if confirmed.id != state.id || confirmed.attemptCount != 1 {
		t.Fatalf("refund notification recovery: post-enablement delivery used id=%s attempts=%d",
			confirmed.id, confirmed.attemptCount)
	}
	if effect := refundNotificationEffectCount(t, receiverFixture, f.clientA, state.id); effect != 1 {
		t.Fatalf("refund notification recovery: post-enablement delivery produced %d Mock effect(s), want 1", effect)
	}

	// A replay of the original refund query is a read-only terminal read. It
	// must not re-initiate Mock or add another notification.
	ctx, cancel = context.WithTimeout(context.Background(), us1RequestBudget)
	replayed, err := enabledService.Query(ctx, payment.RequestID(payment.NewUUIDv4()),
		refund.QueryInput{ClientID: f.clientA, RefundOrderNo: orderNo})
	cancel()
	if err != nil || replayed.Order.Result != refund.ResultSucceeded || len(replayed.Issues) != 0 {
		t.Fatal("refund notification recovery: post-enablement replay query changed the refund")
	}
	if queryMock.initiations.Load() != 0 || queryMock.verifications.Load() != 1 {
		t.Fatalf("refund notification recovery: replay query changed Mock calls: initiations=%d verifications=%d",
			queryMock.initiations.Load(), queryMock.verifications.Load())
	}
	if got := f.countRefundNotifications(t, refundID); got != 1 {
		t.Fatalf("refund notification recovery: replay query persisted %d notification(s), want 1", got)
	}
	stopWorker()
	if got := receiver.capture.count(); got != 1 {
		t.Fatalf("refund notification recovery: stopped worker left %d request(s), want exactly 1", got)
	}
	refundNotificationRecoveryRequireSettled(t, f, refundID, state.id)

	t.Logf("refund notification recovery after enablement: notification=%s attempts=1 requests=1 effects=1 initiations=1 verify=1",
		state.id)
}

// testRefundNotificationRecoveryReplayConflict covers US2/AC3. A genuine
// UNKNOWN refund and its committed Mock terminal fact are created first; the
// real UNKNOWN row is captured before the first success confirmation. After
// the refund is SUCCEEDED and its single notification exists, replaying the
// original Submit parameters must reuse the same order without a new Mock
// initiation. The pre-success UNKNOWN copy is then presented to the real
// ConfirmRefund with the opposite terminal result; the current terminal record
// must be read back unchanged, including its notification and Mock fact.
func testRefundNotificationRecoveryReplayConflict(t *testing.T) {
	t.Helper()
	f := newRefundFixture(t)
	eligible := refundNotificationEnabledFor(f.clientA)
	life, cancelLife := context.WithCancel(context.Background())
	t.Cleanup(cancelLife)

	paymentID := f.seedPayment(t, f.clientA, 2600, payment.ResultSucceeded)
	orderNo := refundUniqueOrderNo(t, "R-NOTIFY-REPLAY")

	// One real Mock initiation commits the terminal fact, but this invocation's
	// receipt is hidden so the Hub keeps a real UNKNOWN row. This reuses the
	// production failure classification rather than forging an order identity.
	initiationMock := &refundNotificationRecoveryCountingMock{
		inner:                 mock.NewRefundChannel(f.pool, nil),
		hideInitiationReceipt: true,
	}
	disabledService := refund.NewService(postgres.NewRefundStore(f.pool), initiationMock, life)
	ctx, cancel := context.WithTimeout(context.Background(), us1RequestBudget)
	submitted, err := disabledService.Submit(ctx, payment.RequestID(payment.NewUUIDv4()),
		refund.SubmitInput{
			ClientID:       f.clientA,
			RefundOrderNo:  orderNo,
			PaymentOrderID: payment.PaymentOrderID(paymentID),
		})
	cancel()
	if err != nil || submitted.Order == nil || submitted.Order.Result != refund.ResultUnknown {
		t.Fatalf("refund notification recovery: replay setup submission result = %v err=%v",
			submitted.Order, err)
	}
	refundID := string(submitted.Order.ID)
	if len(submitted.Issues) != 1 || submitted.Issues[0] != refund.IssueMockUnavailable {
		t.Fatalf("refund notification recovery: replay setup issues = %v, want MOCK_REFUND_UNAVAILABLE",
			submitted.Issues)
	}
	if initiationMock.initiations.Load() != 1 || initiationMock.verifications.Load() != 0 {
		t.Fatalf("refund notification recovery: replay setup Mock calls initiations=%d verifications=%d, want 1/0",
			initiationMock.initiations.Load(), initiationMock.verifications.Load())
	}

	enabledStore := postgres.NewRefundStore(f.pool).WithNotificationsEnabled(eligible)
	// Capture the real UNKNOWN row before any success confirmation. This exact
	// value, not a fabricated candidate, is the stale order used later.
	ctx, cancel = context.WithTimeout(context.Background(), us1RequestBudget)
	unknown, found, err := enabledStore.LookupRefund(ctx, refund.QueryInput{
		ClientID: f.clientA, RefundOrderNo: orderNo,
	})
	cancel()
	if err != nil || !found {
		t.Fatal("refund notification recovery: real UNKNOWN refund row was not readable before success")
	}
	if string(unknown.ID) != refundID || unknown.ClientID != f.clientA ||
		unknown.RefundOrderNo != orderNo || string(unknown.PaymentOrderID) != paymentID ||
		unknown.Amount != 2600 || unknown.Currency != "CNY" {
		t.Fatal("refund notification recovery: pre-success UNKNOWN row identity mismatch")
	}
	if unknown.Result != refund.ResultUnknown || unknown.ConfirmedAt != nil {
		t.Fatal("refund notification recovery: pre-success row is not a genuine UNKNOWN record")
	}
	if got := f.countRefundNotifications(t, refundID); got != 0 {
		t.Fatalf("refund notification recovery: pre-success refund persisted %d notification(s), want 0", got)
	}

	queryMock := &refundNotificationRecoveryCountingMock{
		inner: mock.NewRefundChannel(f.pool, nil),
	}
	service := refund.NewService(enabledStore, queryMock, life)
	ctx, cancel = context.WithTimeout(context.Background(), us1RequestBudget)
	queried, err := service.Query(ctx, payment.RequestID(payment.NewUUIDv4()),
		refund.QueryInput{ClientID: f.clientA, RefundOrderNo: orderNo})
	cancel()
	if err != nil || queried.Order.Result != refund.ResultSucceeded || len(queried.Issues) != 0 ||
		string(queried.Order.ID) != refundID {
		t.Fatalf("refund notification recovery: first success query result = %s issues=%v err=%v",
			queried.Order.Result, queried.Issues, err)
	}
	if queryMock.initiations.Load() != 0 || queryMock.verifications.Load() != 1 {
		t.Fatalf("refund notification recovery: first success Mock calls initiations=%d verifications=%d, want 0/1",
			queryMock.initiations.Load(), queryMock.verifications.Load())
	}
	succeededOrder := queried.Order

	succeededRefund, found := f.readRefund(t, refundID)
	if !found || succeededRefund.result != string(refund.ResultSucceeded) ||
		succeededRefund.confirmedAt == nil {
		t.Fatal("refund notification recovery: first success did not persist a confirmed refund")
	}
	succeededNotification, found := f.readRefundNotification(t, refundID)
	if !found || succeededNotification.id == "" ||
		succeededNotification.refundID != refundID ||
		succeededNotification.paymentID != paymentID ||
		succeededNotification.client != f.clientA ||
		succeededNotification.orderNo != orderNo ||
		succeededNotification.result != string(refund.ResultSucceeded) ||
		succeededNotification.status != "PENDING" ||
		succeededNotification.attemptCount != 0 ||
		succeededNotification.nextAttemptAt != nil ||
		succeededNotification.currentAttemptFinishedAt != nil ||
		succeededNotification.currentAttemptConfirmed != nil ||
		succeededNotification.lastFailure != nil ||
		succeededNotification.confirmedAt != nil {
		t.Fatal("refund notification recovery: first success did not persist the single untouched notification")
	}
	if got := f.countRefundNotifications(t, refundID); got != 1 {
		t.Fatalf("refund notification recovery: first success persisted %d notification(s), want 1", got)
	}
	mockFactBefore, found := f.readMockRefundFact(t, refundID)
	if !found || mockFactBefore.refundID != refundID || mockFactBefore.paymentID != paymentID ||
		mockFactBefore.amount != 2600 || mockFactBefore.currency != "CNY" ||
		mockFactBefore.result != string(refund.ResultSucceeded) || mockFactBefore.decidedAt.IsZero() {
		t.Fatal("refund notification recovery: first success lacks its committed Mock terminal fact")
	}
	initiationsBeforeReplay := initiationMock.initiations.Load() + queryMock.initiations.Load()
	verificationsBeforeReplay := queryMock.verifications.Load()
	if initiationsBeforeReplay != 1 || verificationsBeforeReplay != 1 {
		t.Fatalf("refund notification recovery: first success Mock totals initiations=%d verifications=%d, want 1/1",
			initiationsBeforeReplay, verificationsBeforeReplay)
	}

	// Replay the client's original Submit parameters. The existing terminal
	// intent must be reused with no new Mock initiation.
	ctx, cancel = context.WithTimeout(context.Background(), us1RequestBudget)
	replayed, err := service.Submit(ctx, payment.RequestID(payment.NewUUIDv4()),
		refund.SubmitInput{
			ClientID:       f.clientA,
			RefundOrderNo:  orderNo,
			PaymentOrderID: payment.PaymentOrderID(paymentID),
		})
	cancel()
	if err != nil || replayed.Order == nil {
		t.Fatalf("refund notification recovery: replayed Submit result = %v err=%v", replayed.Order, err)
	}
	if replayed.Outcome != refund.RegistrationReused {
		t.Fatalf("refund notification recovery: replayed Submit outcome = %s, want REUSED", replayed.Outcome)
	}
	if len(replayed.Issues) != 0 ||
		string(replayed.Order.ID) != refundID ||
		replayed.Order.Result != refund.ResultSucceeded ||
		replayed.Order.ConfirmedAt == nil ||
		succeededOrder.ConfirmedAt == nil ||
		!replayed.Order.ConfirmedAt.Equal(*succeededOrder.ConfirmedAt) {
		t.Fatal("refund notification recovery: replayed Submit did not return the original confirmed refund")
	}
	if total := initiationMock.initiations.Load() + queryMock.initiations.Load(); total != initiationsBeforeReplay {
		t.Fatalf("refund notification recovery: replayed Submit changed Mock initiations: got %d want %d",
			total, initiationsBeforeReplay)
	}
	if queryMock.verifications.Load() != verificationsBeforeReplay {
		t.Fatalf("refund notification recovery: replayed Submit changed Mock verifications: got %d want %d",
			queryMock.verifications.Load(), verificationsBeforeReplay)
	}
	replayedRefund, found := f.readRefund(t, refundID)
	if !found {
		t.Fatal("refund notification recovery: replayed Submit removed the refund record")
	}
	refundNotificationRecoveryRequireSameRefund(t, succeededRefund, replayedRefund, "replayed Submit")
	replayedNotification, found := f.readRefundNotification(t, refundID)
	if !found {
		t.Fatal("refund notification recovery: replayed Submit removed the notification")
	}
	refundNotificationRecoveryRequireSameNotification(t, succeededNotification, replayedNotification, "replayed Submit")
	if got := f.countRefundNotifications(t, refundID); got != 1 {
		t.Fatalf("refund notification recovery: replayed Submit persisted %d notification(s), want 1", got)
	}
	replayedMockFact, found := f.readMockRefundFact(t, refundID)
	if !found {
		t.Fatal("refund notification recovery: replayed Submit removed the Mock fact")
	}
	refundNotificationRecoveryRequireSameMockFact(t, mockFactBefore, replayedMockFact, "replayed Submit")

	// Present the genuine pre-success UNKNOWN copy with the opposite terminal
	// result to the real ConfirmRefund. The already committed SUCCEEDED record
	// must be read back without rewriting the result, receipt, notification, or
	// Mock fact.
	if unknown.Result != refund.ResultUnknown || unknown.ConfirmedAt != nil {
		t.Fatal("refund notification recovery: stale candidate is no longer the captured UNKNOWN copy")
	}
	ctx, cancel = context.WithTimeout(context.Background(), us1RequestBudget)
	late, err := enabledStore.ConfirmRefund(ctx, unknown, refund.ResultFailed)
	cancel()
	if err != nil {
		t.Fatalf("refund notification recovery: late conflicting ConfirmRefund failed: %v", err)
	}
	if string(late.ID) != string(succeededOrder.ID) ||
		late.ClientID != succeededOrder.ClientID ||
		late.RefundOrderNo != succeededOrder.RefundOrderNo ||
		string(late.PaymentOrderID) != string(succeededOrder.PaymentOrderID) ||
		late.Amount != succeededOrder.Amount ||
		late.Currency != succeededOrder.Currency ||
		!late.RegisteredAt.Equal(succeededOrder.RegisteredAt) ||
		late.Result != refund.ResultSucceeded ||
		late.ConfirmedAt == nil ||
		succeededOrder.ConfirmedAt == nil ||
		!late.ConfirmedAt.Equal(*succeededOrder.ConfirmedAt) {
		t.Fatal("refund notification recovery: late conflicting result did not read back the original confirmed refund")
	}
	if total := initiationMock.initiations.Load() + queryMock.initiations.Load(); total != initiationsBeforeReplay {
		t.Fatalf("refund notification recovery: late conflict changed Mock initiations: got %d want %d",
			total, initiationsBeforeReplay)
	}
	if total := initiationMock.verifications.Load() + queryMock.verifications.Load(); total != verificationsBeforeReplay {
		t.Fatalf("refund notification recovery: late conflict changed Mock verifications: got %d want %d",
			total, verificationsBeforeReplay)
	}
	lateRefund, found := f.readRefund(t, refundID)
	if !found {
		t.Fatal("refund notification recovery: late conflict removed the refund record")
	}
	refundNotificationRecoveryRequireSameRefund(t, succeededRefund, lateRefund, "late conflict")
	lateNotification, found := f.readRefundNotification(t, refundID)
	if !found {
		t.Fatal("refund notification recovery: late conflict removed the notification")
	}
	refundNotificationRecoveryRequireSameNotification(t, succeededNotification, lateNotification, "late conflict")
	if got := f.countRefundNotifications(t, refundID); got != 1 {
		t.Fatalf("refund notification recovery: late conflict persisted %d notification(s), want 1", got)
	}
	lateMockFact, found := f.readMockRefundFact(t, refundID)
	if !found {
		t.Fatal("refund notification recovery: late conflict removed the Mock fact")
	}
	refundNotificationRecoveryRequireSameMockFact(t, mockFactBefore, lateMockFact, "late conflict")

	t.Logf("refund notification recovery replay/conflict: refund=%s notification=%s initiations=1 verifications=1 notifications=1",
		refundID, succeededNotification.id)
}

func refundNotificationRecoveryRequireSameRefund(
	t *testing.T,
	before, after refundDBFact,
	label string,
) {
	t.Helper()
	if !reflect.DeepEqual(before, after) {
		t.Fatalf("refund notification recovery: %s changed the refund record", label)
	}
}

func refundNotificationRecoveryRequireSameNotification(
	t *testing.T,
	before, after refundNotificationDBFact,
	label string,
) {
	t.Helper()
	if !reflect.DeepEqual(before, after) {
		t.Fatalf("refund notification recovery: %s changed the notification record", label)
	}
}

func refundNotificationRecoveryRequireSameMockFact(
	t *testing.T,
	before, after mockRefundDBFact,
	label string,
) {
	t.Helper()
	if !reflect.DeepEqual(before, after) {
		t.Fatalf("refund notification recovery: %s changed the Mock refund fact", label)
	}
}

func testRefundNotificationRecoveryQueryIndeterminate(t *testing.T) {
	t.Helper()
	f := newRefundFixture(t)
	eligible := refundNotificationEnabledFor(f.clientA)
	life, cancelLife := context.WithCancel(context.Background())
	t.Cleanup(cancelLife)

	t.Run("hidden commit receipt returns the same committed success after read-back", func(t *testing.T) {
		paymentID := f.seedPayment(t, f.clientA, 2400, payment.ResultSucceeded)
		orderNo := refundUniqueOrderNo(t, "R-NOTIFY-QUERY-COMMIT")
		refundID := f.seedRefundWithMockFact(t, f.clientA, paymentID, orderNo, refund.ResultSucceeded)

		store := postgres.NewRefundStore(f.pool).
			WithNotificationsEnabled(eligible).
			WithHooks(postgres.RefundHooks{
				AfterConfirmationCommit: func(context.Context, refund.RefundOrderID) error {
					return errRefundNotificationRecoveryHiddenCommitReceipt
				},
			})
		trace := &refundNotificationRecoveryStoreTrace{Store: store}
		mockChannel := &refundNotificationRecoveryCountingMock{
			inner: mock.NewRefundChannel(f.pool, nil),
		}
		service := refund.NewService(trace, mockChannel, life)

		ctx, cancel := context.WithTimeout(context.Background(), us1RequestBudget)
		queried, err := service.Query(ctx, payment.RequestID(payment.NewUUIDv4()),
			refund.QueryInput{ClientID: f.clientA, RefundOrderNo: orderNo})
		cancel()
		if err != nil || queried.Order.Result != refund.ResultSucceeded || len(queried.Issues) != 0 {
			t.Fatalf("refund notification recovery: hidden commit query result = %s issues=%v err=%v",
				queried.Order.Result, queried.Issues, err)
		}
		if string(queried.Order.ID) != refundID {
			t.Fatal("refund notification recovery: hidden commit query returned a different refund id")
		}
		if trace.confirms.Load() != 1 || trace.lookups.Load() != 2 {
			t.Fatalf("refund notification recovery: hidden commit confirm=%d lookups=%d, want 1/2 (initial read plus bounded read-back)",
				trace.confirms.Load(), trace.lookups.Load())
		}
		if mockChannel.initiations.Load() != 0 || mockChannel.verifications.Load() != 1 {
			t.Fatalf("refund notification recovery: hidden commit Mock calls initiations=%d verifications=%d, want 0/1",
				mockChannel.initiations.Load(), mockChannel.verifications.Load())
		}
		state := refundNotificationRecoveryRequirePending(t, f, refundID, paymentID, orderNo)
		fact, found := f.readRefund(t, refundID)
		if !found || fact.result != string(refund.ResultSucceeded) || fact.confirmedAt == nil {
			t.Fatal("refund notification recovery: hidden commit did not leave the refund committed")
		}
		if got := f.countRefundNotifications(t, refundID); got != 1 {
			t.Fatalf("refund notification recovery: hidden commit persisted %d notification(s), want 1", got)
		}
		t.Logf("refund notification recovery query hidden commit: refund=%s notification=%s confirms=1 read_backs=1",
			refundID, state.id)
	})

	t.Run("hidden rollback receipt keeps UNKNOWN and the next query confirms once", func(t *testing.T) {
		paymentID := f.seedPayment(t, f.clientA, 2500, payment.ResultSucceeded)
		orderNo := refundUniqueOrderNo(t, "R-NOTIFY-QUERY-ROLLBACK")
		refundID := f.seedRefundWithMockFact(t, f.clientA, paymentID, orderNo, refund.ResultSucceeded)

		store := postgres.NewRefundStore(f.pool).
			WithNotificationsEnabled(eligible).
			WithHooks(postgres.RefundHooks{
				BeforeConfirmationCommit: func(context.Context, refund.RefundOrderID) error {
					return fmt.Errorf("refund notification recovery: hide rollback receipt: %w",
						refund.ErrHideRollbackReceipt)
				},
			})
		trace := &refundNotificationRecoveryStoreTrace{Store: store}
		mockChannel := &refundNotificationRecoveryCountingMock{
			inner: mock.NewRefundChannel(f.pool, nil),
		}
		service := refund.NewService(trace, mockChannel, life)

		ctx, cancel := context.WithTimeout(context.Background(), us1RequestBudget)
		queried, err := service.Query(ctx, payment.RequestID(payment.NewUUIDv4()),
			refund.QueryInput{ClientID: f.clientA, RefundOrderNo: orderNo})
		cancel()
		if err != nil || queried.Order.Result != refund.ResultUnknown ||
			len(queried.Issues) != 1 || queried.Issues[0] != refund.IssueConfirmationUnavailable {
			t.Fatalf("refund notification recovery: hidden rollback query result = %s issues=%v err=%v",
				queried.Order.Result, queried.Issues, err)
		}
		if trace.confirms.Load() != 1 || trace.lookups.Load() != 2 {
			t.Fatalf("refund notification recovery: hidden rollback confirm=%d lookups=%d, want 1/2 (initial read plus bounded read-back)",
				trace.confirms.Load(), trace.lookups.Load())
		}
		fact, found := f.readRefund(t, refundID)
		if !found || fact.result != string(refund.ResultUnknown) || fact.confirmedAt != nil {
			t.Fatal("refund notification recovery: hidden rollback did not keep the refund UNKNOWN")
		}
		if got := f.countRefundNotifications(t, refundID); got != 0 {
			t.Fatalf("refund notification recovery: hidden rollback persisted %d notification(s), want 0", got)
		}

		normalStore := postgres.NewRefundStore(f.pool).WithNotificationsEnabled(eligible)
		normalMock := &refundNotificationRecoveryCountingMock{
			inner: mock.NewRefundChannel(f.pool, nil),
		}
		normalService := refund.NewService(normalStore, normalMock, life)
		ctx, cancel = context.WithTimeout(context.Background(), us1RequestBudget)
		recovered, err := normalService.Query(ctx, payment.RequestID(payment.NewUUIDv4()),
			refund.QueryInput{ClientID: f.clientA, RefundOrderNo: orderNo})
		cancel()
		if err != nil || recovered.Order.Result != refund.ResultSucceeded || len(recovered.Issues) != 0 {
			t.Fatalf("refund notification recovery: post-rollback query result = %s issues=%v err=%v",
				recovered.Order.Result, recovered.Issues, err)
		}
		if normalMock.initiations.Load() != 0 || normalMock.verifications.Load() != 1 {
			t.Fatalf("refund notification recovery: post-rollback Mock calls initiations=%d verifications=%d, want 0/1",
				normalMock.initiations.Load(), normalMock.verifications.Load())
		}
		state := refundNotificationRecoveryRequirePending(t, f, refundID, paymentID, orderNo)

		ctx, cancel = context.WithTimeout(context.Background(), us1RequestBudget)
		replayed, err := normalService.Query(ctx, payment.RequestID(payment.NewUUIDv4()),
			refund.QueryInput{ClientID: f.clientA, RefundOrderNo: orderNo})
		cancel()
		if err != nil || replayed.Order.Result != refund.ResultSucceeded || len(replayed.Issues) != 0 {
			t.Fatal("refund notification recovery: post-rollback replay changed the recovered refund")
		}
		if normalMock.initiations.Load() != 0 || normalMock.verifications.Load() != 1 {
			t.Fatalf("refund notification recovery: post-rollback replay changed Mock calls: initiations=%d verifications=%d",
				normalMock.initiations.Load(), normalMock.verifications.Load())
		}
		replayedState, found := f.readRefundNotification(t, refundID)
		if !found || replayedState.id != state.id || replayedState.status != "PENDING" {
			t.Fatal("refund notification recovery: post-rollback replay changed the single notification")
		}
		if got := f.countRefundNotifications(t, refundID); got != 1 {
			t.Fatalf("refund notification recovery: post-rollback query persisted %d notification(s), want 1", got)
		}
		t.Logf("refund notification recovery query hidden rollback: refund=%s notification=%s read_backs=1 verify=1",
			refundID, state.id)
	})
}

func testRefundNotificationRecoveryDualInstance(t *testing.T) {
	t.Helper()
	f := newRefundFixture(t)
	eligible := refundNotificationEnabledFor(f.clientA)
	hubA := newRefundNotificationRecoveryHub(t, f, "A", eligible)
	hubB := newRefundNotificationRecoveryHub(t, f, "B", eligible)

	rounds := []struct {
		winner string
		order  string
		amount int64
	}{
		{winner: "A", order: refundUniqueOrderNo(t, "R-NOTIFY-DUAL-A"), amount: 2200},
		{winner: "B", order: refundUniqueOrderNo(t, "R-NOTIFY-DUAL-B"), amount: 2300},
	}
	deliveries := make([]refundNotificationRecoveryRound, 0, len(rounds))
	for index := range rounds {
		round := rounds[index]
		deliveries = append(deliveries, refundNotificationRecoveryRunRound(
			t, f, hubA, hubB, round.winner, round.order, round.amount,
		))
	}

	if hubA.wins.Load() != 1 || hubB.wins.Load() != 1 {
		t.Fatalf("refund notification recovery: first-confirmation wins A=%d B=%d, want 1/1",
			hubA.wins.Load(), hubB.wins.Load())
	}
	// Recovery only reads the existing Mock terminal fact. Actual method calls,
	// not persisted Mock rows, prove that no instance started another refund.
	if hubA.mock.initiations.Load() != 0 || hubB.mock.initiations.Load() != 0 {
		t.Fatalf("refund notification recovery: recovery initiated Mock refunds A=%d B=%d, want 0/0",
			hubA.mock.initiations.Load(), hubB.mock.initiations.Load())
	}
	if hubA.mock.verifications.Load() != 2 || hubB.mock.verifications.Load() != 2 {
		t.Fatalf("refund notification recovery: verification calls A=%d B=%d, want 2/2",
			hubA.mock.verifications.Load(), hubB.mock.verifications.Load())
	}
	// Only one delivery worker is started below; both instances keep the same
	// confirmation eligibility they were assembled with.
	if !hubA.eligible(f.clientA) || !hubB.eligible(f.clientA) {
		t.Fatal("refund notification recovery: a confirmation instance lost its notification eligibility")
	}
	if got := f.countRefundNotifications(t, deliveries[0].refundID); got != 1 {
		t.Fatalf("refund notification recovery: round 1 persisted %d notification(s), want 1", got)
	}
	if got := f.countRefundNotifications(t, deliveries[1].refundID); got != 1 {
		t.Fatalf("refund notification recovery: round 2 persisted %d notification(s), want 1", got)
	}

	key := notificationNewKey(t, "refund-recovery-dual")
	receiverFixture := harness.NewRefundNotificationFixture(t)
	for _, delivery := range deliveries {
		refundNotificationPrepare(t, receiverFixture, f.clientA, key, delivery.orderNo,
			delivery.refundID, delivery.paymentID)
	}
	receiver := refundNotificationStartReceiver(t, receiverFixture)
	stopWorker := refundNotificationStartWorker(t,
		postgres.NewRefundStore(f.pool).WithNotificationsEnabled(eligible),
		refundNotificationLookup(map[string]notification.Destination{
			f.clientA: {URL: receiver.URL(), Key: []byte(key)},
		}),
	)

	requests := refundNotificationWaitRequests(t, receiver.capture, 2,
		refundNotificationDeliveryBudget, "dual-instance refund notifications")
	byRefund := make(map[string]refundNotificationCaptureRequest, len(requests))
	for _, request := range requests {
		byRefund[request.Parsed.RefundID] = request
	}
	for _, delivery := range deliveries {
		request, ok := byRefund[delivery.refundID]
		if !ok {
			t.Fatalf("refund notification recovery: no notification request for refund %s", delivery.refundID)
		}
		refundNotificationRequireMessage(t, request, notification.RefundMessage{
			NotificationID: delivery.notificationID,
			PaymentID:      delivery.paymentID,
			RefundID:       delivery.refundID,
			RefundOrderNo:  delivery.orderNo,
			EventType:      refundNotificationEventType,
			Result:         "SUCCEEDED",
		})
		confirmed := refundNotificationWaitConfirmed(t, f, delivery.refundID,
			refundNotificationDeliveryBudget, "dual-instance refund notification confirmation")
		if confirmed.id != delivery.notificationID || confirmed.attemptCount != 1 {
			t.Fatalf("refund notification recovery: dual-instance delivery id=%s attempts=%d",
				confirmed.id, confirmed.attemptCount)
		}
		if effect := refundNotificationEffectCount(t, receiverFixture, f.clientA,
			delivery.notificationID); effect != 1 {
			t.Fatalf("refund notification recovery: dual-instance delivery produced %d effect(s), want 1", effect)
		}
	}
	stopWorker()
	if got := receiver.capture.count(); got != 2 {
		t.Fatalf("refund notification recovery: single stopped delivery worker produced %d request(s), want exactly 2", got)
	}
	for _, delivery := range deliveries {
		refundNotificationRecoveryRequireSettled(t, f, delivery.refundID, delivery.notificationID)
	}

	t.Logf("refund notification recovery dual instance: wins A=1 B=1 notifications=2 requests=2 effects=2 mock_initiations=0")
}

type refundNotificationRecoveryRound struct {
	refundID       string
	paymentID      string
	orderNo        string
	notificationID string
}

// refundNotificationRecoveryRunRound starts both confirmation instances from
// the same committed UNKNOWN refund and Mock terminal fact. The selected
// winner acquires the real payment/refund locks and is held at the existing
// pre-commit hook after writing its candidate and outbox row. The loser then
// starts its own real ConfirmRefund for the same order and blocks on the same
// PostgreSQL row lock. Only after that block is independently observed is the
// winner released to commit; the loser then reads the committed terminal row
// back without creating another notification.
func refundNotificationRecoveryRunRound(
	t *testing.T,
	f refundFixture,
	hubA, hubB *refundNotificationRecoveryHub,
	winner, orderNo string,
	amount int64,
) refundNotificationRecoveryRound {
	t.Helper()
	winnerHub, loserHub := hubA, hubB
	if winner == hubB.name {
		winnerHub, loserHub = hubB, hubA
	} else if winner != hubA.name {
		t.Fatal("refund notification recovery: invalid round winner")
	}
	paymentID := f.seedPayment(t, f.clientA, amount, payment.ResultSucceeded)
	refundID := f.seedRefundWithMockFact(t, f.clientA, paymentID, orderNo, refund.ResultSucceeded)

	beforeWinsA := hubA.wins.Load()
	beforeWinsB := hubB.wins.Load()
	beforeInitiationsA := hubA.mock.initiations.Load()
	beforeInitiationsB := hubB.mock.initiations.Load()
	beforeVerificationsA := hubA.mock.verifications.Load()
	beforeVerificationsB := hubB.mock.verifications.Load()

	hold := newRefundNotificationRecoveryHold()
	winnerCtx, cancelWinner := context.WithTimeout(context.Background(), us1RequestBudget)
	defer cancelWinner()
	loserCtx, cancelLoser := context.WithTimeout(context.Background(), us1RequestBudget)
	defer cancelLoser()
	winnerQuery := winnerHub.startQuery(winnerCtx, orderNo, refundNotificationRecoveryQueryOptions{
		beforeCommit: func(ctx context.Context, _ refund.RefundOrderID) error {
			return hold.wait(ctx)
		},
	})
	refundNotificationRecoveryWaitHold(t, hold, winnerHub.name, orderNo)
	winnerPID := refundNotificationRecoveryWaitWinnerPID(t, f.pool, winnerHub.appName)

	loserQuery := loserHub.startQuery(loserCtx, orderNo, refundNotificationRecoveryQueryOptions{})
	waiters, depth, elapsed := refundWaitBlockingChain(t, f.pool, 1, winnerPID)
	refundNotificationRecoveryRequireBlocked(t, f.pool, loserHub.appName, winnerPID)
	close(hold.release)

	winnerResult := refundNotificationRecoveryAwaitQuery(t, winnerQuery, winnerHub.name, orderNo)
	if winnerResult.err != nil || winnerResult.result.Order.Result != refund.ResultSucceeded ||
		len(winnerResult.result.Issues) != 0 || string(winnerResult.result.Order.ID) != refundID {
		t.Fatal("refund notification recovery: winning confirmation did not save the expected refund")
	}
	loserResult := refundNotificationRecoveryAwaitQuery(t, loserQuery, loserHub.name, orderNo)
	if loserResult.err != nil || loserResult.result.Order.Result != refund.ResultSucceeded ||
		len(loserResult.result.Issues) != 0 || string(loserResult.result.Order.ID) != refundID {
		t.Fatal("refund notification recovery: losing confirmation did not read back the committed refund")
	}

	wantWinsA, wantWinsB := beforeWinsA, beforeWinsB
	if winnerHub == hubA {
		wantWinsA++
	} else {
		wantWinsB++
	}
	if hubA.wins.Load() != wantWinsA || hubB.wins.Load() != wantWinsB {
		t.Fatalf("refund notification recovery: first-confirmation wins A=%d B=%d, want A=%d B=%d",
			hubA.wins.Load(), hubB.wins.Load(), wantWinsA, wantWinsB)
	}
	if hubA.mock.initiations.Load() != beforeInitiationsA ||
		hubB.mock.initiations.Load() != beforeInitiationsB {
		t.Fatal("refund notification recovery: confirmation instance initiated a Mock refund")
	}
	if hubA.mock.verifications.Load() != beforeVerificationsA+1 ||
		hubB.mock.verifications.Load() != beforeVerificationsB+1 {
		t.Fatal("refund notification recovery: each confirmation instance must verify Mock exactly once")
	}

	state := refundNotificationRecoveryRequirePending(t, f, refundID, paymentID, orderNo)
	if got := f.countRefundNotifications(t, refundID); got != 1 {
		t.Fatalf("refund notification recovery: round persisted %d notification(s), want 1", got)
	}
	t.Logf("refund notification recovery round winner=%s loser=%s blocked_waiters=%d chain_depth=%d wait=%s",
		winnerHub.name, loserHub.name, waiters, depth, elapsed)
	return refundNotificationRecoveryRound{
		refundID: refundID, paymentID: paymentID, orderNo: orderNo, notificationID: state.id,
	}
}

func refundNotificationRecoveryRequirePending(
	t *testing.T,
	f refundFixture,
	refundID, paymentID, orderNo string,
) refundNotificationDBFact {
	t.Helper()
	state, found := f.readRefundNotification(t, refundID)
	if !found {
		t.Fatal("refund notification recovery: expected PENDING notification is missing")
	}
	if state.id == "" || payment.ValidateUUIDv4(state.id) != nil {
		t.Fatal("refund notification recovery: notification id is not UUIDv4")
	}
	if state.refundID != refundID || state.paymentID != paymentID ||
		state.client != f.clientA || state.orderNo != orderNo ||
		state.result != string(refund.ResultSucceeded) {
		t.Fatal("refund notification recovery: persisted notification identity mismatch")
	}
	if state.status != "PENDING" || state.attemptCount != 0 || state.nextAttemptAt != nil ||
		state.confirmedAt != nil || state.currentAttemptFinishedAt != nil ||
		state.currentAttemptConfirmed != nil || state.lastFailure != nil {
		t.Fatalf("refund notification recovery: notification is not an untouched PENDING row: status=%s attempts=%d",
			state.status, state.attemptCount)
	}
	return state
}

func refundNotificationRecoveryRequireNoAttempt(t *testing.T, f refundFixture, refundID string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), us1RequestBudget)
	defer cancel()
	var (
		number     *int16
		registered *time.Time
		deadline   *time.Time
	)
	err := f.pool.QueryRow(ctx, `
		SELECT current_attempt_number, current_attempt_registered_at, current_attempt_deadline
		FROM refund_notifications WHERE refund_id = $1
	`, refundID).Scan(&number, &registered, &deadline)
	if err != nil {
		t.Fatalf("refund notification recovery: notification attempt read failed (%s)", us1SQLState(err))
	}
	if number != nil || registered != nil || deadline != nil {
		t.Fatal("refund notification recovery: an attempt was registered before the controlled process exit")
	}
}

// refundNotificationRecoveryHold blocks the selected winner inside the real
// pre-commit hook, after its candidate refund update and outbox insert have
// acquired the transaction's row locks. It never delays the loser.
type refundNotificationRecoveryHold struct {
	entered chan struct{}
	release chan struct{}
}

func newRefundNotificationRecoveryHold() *refundNotificationRecoveryHold {
	return &refundNotificationRecoveryHold{
		entered: make(chan struct{}, 1),
		release: make(chan struct{}),
	}
}

func (hold *refundNotificationRecoveryHold) wait(ctx context.Context) error {
	select {
	case hold.entered <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case <-hold.release:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

type refundNotificationRecoveryQueryOptions struct {
	beforeCommit func(context.Context, refund.RefundOrderID) error
}

// refundNotificationRecoveryStoreTrace counts the two store calls that carry
// the bounded read-back evidence. It changes no SQL.
type refundNotificationRecoveryStoreTrace struct {
	refund.Store
	lookups  atomic.Int64
	confirms atomic.Int64
}

func (store *refundNotificationRecoveryStoreTrace) LookupRefund(
	ctx context.Context,
	input refund.QueryInput,
) (refund.RefundOrder, bool, error) {
	store.lookups.Add(1)
	return store.Store.LookupRefund(ctx, input)
}

func (store *refundNotificationRecoveryStoreTrace) ConfirmRefund(
	ctx context.Context,
	order refund.RefundOrder,
	result refund.Result,
) (refund.RefundOrder, error) {
	store.confirms.Add(1)
	return store.Store.ConfirmRefund(ctx, order, result)
}

type refundNotificationRecoveryCountingMock struct {
	inner                 refund.Mock
	hideInitiationReceipt bool
	initiations           atomic.Int64
	verifications         atomic.Int64
}

func (channel *refundNotificationRecoveryCountingMock) InitiateRefund(
	ctx context.Context,
	order refund.RefundOrder,
) (refund.MockRefundEvidence, error) {
	channel.initiations.Add(1)
	evidence, err := channel.inner.InitiateRefund(ctx, order)
	if err != nil || !channel.hideInitiationReceipt {
		return evidence, err
	}
	// The real channel committed its terminal fact. Hide only this invocation's
	// receipt so the Hub's existing failure semantics keep the refund UNKNOWN.
	return refund.MockRefundEvidence{}, refund.ErrUnavailable
}

func (channel *refundNotificationRecoveryCountingMock) VerifyRefund(
	ctx context.Context,
	order refund.RefundOrder,
) (refund.MockRefundEvidence, error) {
	channel.verifications.Add(1)
	return channel.inner.VerifyRefund(ctx, order)
}

type refundNotificationRecoveryHub struct {
	name     string
	fixture  refundFixture
	eligible func(string) bool
	life     context.Context
	db       *pgxpool.Pool
	appName  string
	mock     *refundNotificationRecoveryCountingMock
	wins     atomic.Int64
}

func newRefundNotificationRecoveryHub(
	t *testing.T,
	f refundFixture,
	name string,
	eligible func(string) bool,
) *refundNotificationRecoveryHub {
	t.Helper()
	if eligible == nil {
		t.Fatal("refund notification recovery: hub eligibility is required")
	}
	config := f.pool.Config().Copy()
	config.MaxConns = 1
	config.MinConns = 0
	if config.ConnConfig.RuntimeParams == nil {
		config.ConnConfig.RuntimeParams = make(map[string]string)
	}
	appName := "rnotif-" + name + "-" + payment.NewUUIDv4()
	config.ConnConfig.RuntimeParams["application_name"] = appName
	ctx, cancel := context.WithTimeout(context.Background(), us1RequestBudget)
	pool, err := pgxpool.NewWithConfig(ctx, config)
	cancel()
	if err != nil {
		t.Fatal("refund notification recovery: hub database pool is unavailable")
	}
	t.Cleanup(pool.Close)
	return &refundNotificationRecoveryHub{
		name:     name,
		fixture:  f,
		eligible: eligible,
		life:     context.Background(),
		db:       pool,
		appName:  appName,
		mock: &refundNotificationRecoveryCountingMock{
			inner: mock.NewRefundChannel(f.pool, nil),
		},
	}
}

func (hub *refundNotificationRecoveryHub) startQuery(
	ctx context.Context,
	orderNo string,
	options refundNotificationRecoveryQueryOptions,
) <-chan refundNotificationRecoveryQuery {
	hooks := postgres.RefundHooks{
		AfterConfirmationCommit: func(context.Context, refund.RefundOrderID) error {
			hub.wins.Add(1)
			return nil
		},
	}
	if options.beforeCommit != nil {
		hooks.BeforeConfirmationCommit = options.beforeCommit
	}
	store := postgres.NewRefundStore(hub.db).
		WithNotificationsEnabled(hub.eligible).
		WithHooks(hooks)
	service := refund.NewService(store, hub.mock, hub.life)
	result := make(chan refundNotificationRecoveryQuery, 1)
	go func() {
		query, err := service.Query(ctx, payment.RequestID(payment.NewUUIDv4()),
			refund.QueryInput{ClientID: hub.fixture.clientA, RefundOrderNo: orderNo})
		result <- refundNotificationRecoveryQuery{result: query, err: err}
	}()
	return result
}

type refundNotificationRecoveryQuery struct {
	result refund.QueryResult
	err    error
}

func refundNotificationRecoveryWaitHold(
	t *testing.T,
	hold *refundNotificationRecoveryHold,
	name, orderNo string,
) {
	t.Helper()
	timer := time.NewTimer(2 * time.Second)
	defer timer.Stop()
	select {
	case <-hold.entered:
	case <-timer.C:
		t.Fatalf("refund notification recovery: %s did not reach the pre-commit hold for %s", name, orderNo)
	}
}

// refundNotificationRecoveryWaitWinnerPID identifies the winner's real
// PostgreSQL backend while its confirmation transaction is held at the
// pre-commit hook. The dedicated one-connection pool gives that backend a
// unique application_name, so the observation does not rely on which business
// function returned first.
func refundNotificationRecoveryWaitWinnerPID(t *testing.T, pool *pgxpool.Pool, appName string) int {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		var pid int
		err := pool.QueryRow(ctx, `
			SELECT pid FROM pg_stat_activity
			WHERE datname = current_database()
			  AND application_name = $1
			  AND state = 'idle in transaction'
			  AND pid <> pg_backend_pid()
		`, appName).Scan(&pid)
		cancel()
		if err == nil {
			return pid
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			t.Fatalf("refund notification recovery: winner backend lookup failed (%s)", us1SQLState(err))
		}
		if time.Now().After(deadline) {
			t.Fatal("refund notification recovery: could not identify the held winner backend")
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// refundNotificationRecoveryRequireBlocked confirms that the loser's real
// backend is blocked by the winner's transaction. It uses a separate poll
// connection and pg_blocking_pids, never a business call counter.
func refundNotificationRecoveryRequireBlocked(
	t *testing.T,
	pool *pgxpool.Pool,
	loserAppName string,
	winnerPID int,
) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		var blocked int
		err := pool.QueryRow(ctx, `
			SELECT count(*) FROM pg_stat_activity
			WHERE datname = current_database()
			  AND application_name = $1
			  AND pid <> pg_backend_pid()
			  AND $2 = ANY(pg_blocking_pids(pid))
		`, loserAppName, winnerPID).Scan(&blocked)
		cancel()
		if err != nil {
			t.Fatalf("refund notification recovery: loser lock observation failed (%s)", us1SQLState(err))
		}
		if blocked == 1 {
			return
		}
		if blocked > 1 {
			t.Fatalf("refund notification recovery: %d loser backends blocked by the winner", blocked)
		}
		if time.Now().After(deadline) {
			t.Fatal("refund notification recovery: loser never blocked on the winner's real transaction")
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func refundNotificationRecoveryRequireSettled(
	t *testing.T,
	f refundFixture,
	refundID, notificationID string,
) {
	t.Helper()
	state, found := f.readRefundNotification(t, refundID)
	if !found || state.id != notificationID {
		t.Fatal("refund notification recovery: delivered notification row is missing or changed")
	}
	if state.status != "CONFIRMED" || state.attemptCount != 1 ||
		state.nextAttemptAt != nil || state.confirmedAt == nil ||
		state.currentAttemptFinishedAt == nil ||
		state.currentAttemptConfirmed == nil || !*state.currentAttemptConfirmed {
		t.Fatalf("refund notification recovery: notification is not durably confirmed without a next attempt: %+v",
			state)
	}
}

func refundNotificationRecoveryAwaitQuery(
	t *testing.T,
	result <-chan refundNotificationRecoveryQuery,
	name, orderNo string,
) refundNotificationRecoveryQuery {
	t.Helper()
	timer := time.NewTimer(us1RequestBudget)
	defer timer.Stop()
	select {
	case query := <-result:
		return query
	case <-timer.C:
		t.Fatalf("refund notification recovery: %s query did not finish for %s", name, orderNo)
		return refundNotificationRecoveryQuery{}
	}
}

type refundNotificationRecoveryChildProcess struct {
	cmd    *exec.Cmd
	reader *bufio.Reader
	ready  *os.File
	cancel context.CancelFunc
	waited bool
}

func refundNotificationRecoveryStartChild(
	t *testing.T,
	mode string,
	values map[string]string,
) *refundNotificationRecoveryChildProcess {
	t.Helper()
	binary, err := os.Executable()
	if err != nil {
		t.Fatal("refund notification recovery: child test binary is unavailable")
	}
	ready, signal, err := os.Pipe()
	if err != nil {
		t.Fatal("refund notification recovery: child signal pipe is unavailable")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	child := &refundNotificationRecoveryChildProcess{
		cmd:    exec.CommandContext(ctx, binary, "-test.run", "^TestRefundNotificationRecoveryChild$"),
		reader: bufio.NewReader(ready),
		ready:  ready,
		cancel: cancel,
	}
	child.cmd.Env = append(os.Environ(), refundNotificationRecoveryChildModeEnv+"="+mode)
	for name, value := range values {
		child.cmd.Env = append(child.cmd.Env, name+"="+value)
	}
	child.cmd.ExtraFiles = []*os.File{signal}
	if err := child.cmd.Start(); err != nil {
		_ = ready.Close()
		_ = signal.Close()
		cancel()
		t.Fatal("refund notification recovery: child test process could not start")
	}
	_ = signal.Close()
	t.Cleanup(func() {
		if !child.waited {
			_ = child.cmd.Process.Kill()
			_ = child.cmd.Wait()
			child.waited = true
		}
		_ = child.ready.Close()
		child.cancel()
	})
	return child
}

func (child *refundNotificationRecoveryChildProcess) awaitMarker(t *testing.T, want string) {
	t.Helper()
	marker := make([]byte, len(want))
	if _, err := io.ReadFull(child.reader, marker); err != nil || string(marker) != want {
		t.Fatal("refund notification recovery: child process did not reach the expected boundary")
	}
}

func (child *refundNotificationRecoveryChildProcess) kill(t *testing.T) {
	t.Helper()
	if child.waited {
		t.Fatal("refund notification recovery: child process was already waited")
	}
	if err := child.cmd.Process.Kill(); err != nil {
		t.Fatal("refund notification recovery: child process could not be terminated")
	}
	err := child.cmd.Wait()
	child.waited = true
	exit, ok := err.(*exec.ExitError)
	if !ok || exit.ProcessState.Exited() {
		t.Fatal("refund notification recovery: child process did not terminate by signal")
	}
}

//go:build integration

package tests

// T028 exercises the real late-request boundary across two v3 Hubs and the
// Mock refund channel. The test does not look at a response body as the source
// of truth: it keeps the committed Hub refund row, the committed Mock terminal
// row, and generation-scoped observer counts as independent evidence.
//
// Sequence:
//  1. Hub A registers one UNKNOWN refund and is held inside the real v3 Mock
//     initiation entry; its Mock choose callback returns FAILED.
//  2. While that choose is still held, a separate direct Mock channel carrying
//     the same old Hub refund ID enters its choose phase and blocks there. It
//     has not attempted its effect yet; it is the truly late call, not a second
//     Hub request.
//  3. Hub A's Mock FAILED row commits and the Hub is paused at the post-commit
//     REFUND_MOCK_COMMITTED point, before confirmation takes the original
//     payment lock. B's new refund order number is rejected as blocked and the
//     number stays unoccupied.
//  4. Hub A is released, persists FAILED, and only then is the direct late
//     SUCCEEDED intent released. It reads back the sealed old FAILED fact with
//     unchanged decided_at and produces zero refund effects.
//  5. B actively re-submits the previously rejected number and succeeds. The
//     only persistent effect belongs to that new refund ID, while the old
//     FAILED record remains queryable without an accidental Mock verification.
//
// The direct Mock channel is deliberately not connected to either Hub's v3
// observer, so the final observer counts contain Hub-originated calls only.
// No fixed sleep is used: every ordering point is a real channel, DB fact, or
// control barrier.

import (
	"context"
	"net/http"
	"testing"

	"payment-hub/internal/mock"
	"payment-hub/internal/payment"
	"payment-hub/internal/refund"
	"payment-hub/internal/testcontrol"
	"payment-hub/tests/harness"
)

type refundLateDirectResult struct {
	evidence refund.MockRefundEvidence
	err      error
}

func TestRefundLateRequest(t *testing.T) {
	repoRoot := us1RepoRoot(t)
	runID := us1RunID(t)
	binary := us1BuildApplication(t, repoRoot)

	pair := refundStartDualV3Pair(t, repoRoot, runID, binary)
	f := pair.fixture
	paymentID := f.paidA
	const amount int64 = 100
	oldOrderNo := refundUniqueOrderNo(t, "R-LATE-OLD")
	rejectedOrderNo := refundUniqueOrderNo(t, "R-LATE-NEW")

	// Arm both real control-lane fixtures before the first request: the hold
	// selects FAILED for A's one initiation, and the next-committed barrier
	// pauses A immediately after the Mock FAILED row commits.
	mockBarrier, err := pair.observerA.ArmNextCommittedPoint(1, testcontrol.PointRefundMockCommitted)
	if err != nil {
		t.Fatal("refund late request: Mock committed barrier arm failed")
	}
	hold, err := pair.observerA.HoldRefundInitiation(1)
	if err != nil {
		t.Fatal("refund late request: old initiation hold arm failed")
	}

	firstCtx, cancelFirst := context.WithTimeout(context.Background(), 2*us1RequestBudget)
	defer cancelFirst()
	firstPosts := make(chan refundConcurrentPost, 1)
	refundStartConcurrentPost(firstPosts, firstCtx, "old", pair.addrA, us2APIKeyA,
		paymentID, oldOrderNo, amount)

	oldBinding, err := hold.Wait(firstCtx)
	if err != nil {
		t.Fatal("refund late request: old initiation hold wait failed")
	}
	if oldBinding.RunID != runID || oldBinding.Epoch != pair.epochA || oldBinding.Generation != 1 ||
		oldBinding.RefundID == "" || payment.ValidateUUIDv4(oldBinding.RefundID) != nil {
		t.Fatal("refund late request: old initiation binding mismatch")
	}
	select {
	case got := <-firstPosts:
		t.Fatalf("refund late request: old POST completed before Mock release (err=%v)", got.err)
	default:
	}

	preFact, found := f.readRefund(t, oldBinding.RefundID)
	if !found || preFact.result != string(refund.ResultUnknown) || preFact.confirmedAt != nil {
		t.Fatal("refund late request: old registration was not durably UNKNOWN")
	}

	// This is a direct Mock-layer late invocation, not a Hub-originated call.
	// It carries the old Hub refund ID and is blocked in choose before any
	// insert attempt, while the old Hub registration is still UNKNOWN.
	lateOrder := refund.RefundOrder{
		ID:             refund.RefundOrderID(preFact.id),
		ClientID:       preFact.client,
		RefundOrderNo:  preFact.orderNo,
		PaymentOrderID: payment.PaymentOrderID(preFact.paymentID),
		Amount:         preFact.amount,
		Currency:       preFact.currency,
		Result:         refund.ResultUnknown,
		RegisteredAt:   preFact.registeredAt,
	}
	lateChooseEntered := make(chan refund.RefundOrder, 1)
	lateChooseRelease := make(chan struct{})
	lateChannel := mock.NewRefundChannel(f.pool, func(ctx context.Context, order refund.RefundOrder) (refund.Result, error) {
		lateChooseEntered <- order
		select {
		case <-lateChooseRelease:
			return refund.ResultSucceeded, nil
		case <-ctx.Done():
			return "", ctx.Err()
		}
	})
	lateCtx, cancelLate := context.WithTimeout(context.Background(), 2*us1RequestBudget)
	defer cancelLate()
	lateResults := make(chan refundLateDirectResult, 1)
	go func() {
		evidence, err := lateChannel.InitiateRefund(lateCtx, lateOrder)
		lateResults <- refundLateDirectResult{evidence: evidence, err: err}
	}()

	var observedLateOrder refund.RefundOrder
	select {
	case observedLateOrder = <-lateChooseEntered:
	case <-lateCtx.Done():
		t.Fatal("refund late request: direct late call did not enter choose")
	}
	if observedLateOrder.ID != lateOrder.ID ||
		observedLateOrder.RefundOrderNo != oldOrderNo ||
		observedLateOrder.PaymentOrderID != lateOrder.PaymentOrderID ||
		observedLateOrder.Amount != amount ||
		observedLateOrder.Currency != "CNY" {
		t.Fatal("refund late request: direct late call carried the wrong identity")
	}
	if fact, found := f.readMockRefundFact(t, oldBinding.RefundID); found {
		t.Fatalf("refund late request: direct late call reached the effect before FAILED was sealed (result=%s)", fact.result)
	}

	// Seal the old Mock FAILED row. The Hub is now paused by the post-commit
	// barrier and has not started the confirmation transaction, so the original
	// payment row is not locked.
	if err := hold.Release(testcontrol.DirectiveFailed); err != nil {
		t.Fatal("refund late request: old initiation hold release failed")
	}
	receipt, err := mockBarrier.Wait(firstCtx)
	if err != nil {
		t.Fatal("refund late request: Mock committed barrier wait failed")
	}
	if receipt.RunID != runID || receipt.Epoch != pair.epochA || receipt.Generation != 1 {
		t.Fatal("refund late request: Mock committed barrier receipt mismatch")
	}
	mockBinding, ok := mockBarrier.Binding()
	if !ok || mockBinding.Point != testcontrol.PointRefundMockCommitted ||
		mockBinding.OrderID != oldBinding.RefundID {
		t.Fatal("refund late request: Mock committed barrier bound the wrong refund")
	}
	failedMock, found := f.readMockRefundFact(t, oldBinding.RefundID)
	if !found || failedMock.refundID != oldBinding.RefundID || failedMock.paymentID != paymentID ||
		failedMock.amount != amount || failedMock.currency != "CNY" ||
		failedMock.result != string(refund.ResultFailed) {
		t.Fatal("refund late request: old Mock FAILED fact was not durably sealed")
	}
	stillUnknown, found := f.readRefund(t, oldBinding.RefundID)
	if !found || stillUnknown.result != string(refund.ResultUnknown) || stillUnknown.confirmedAt != nil {
		t.Fatal("refund late request: Hub confirmed before the post-commit barrier was released")
	}
	select {
	case got := <-firstPosts:
		t.Fatalf("refund late request: old POST completed while the Mock committed barrier was held (err=%v)", got.err)
	default:
	}
	refundLateRequireNoOriginalPaymentLock(t, f, paymentID)

	// While the old Hub row is still UNKNOWN, a different order number is
	// blocked by the existing registration and must not occupy that number.
	blockedCtx, cancelBlocked := context.WithTimeout(context.Background(), us1RequestBudget)
	blockedResp, blockedBody, blockedErr := refundPost(blockedCtx, pair.addrB, us2APIKeyA, paymentID, rejectedOrderNo)
	cancelBlocked()
	if blockedErr != nil {
		t.Fatal("refund late request: pre-failure blocked POST failed")
	}
	refundRequireBlocked(t, blockedResp, blockedBody, http.StatusConflict, oldOrderNo, refund.ResultUnknown)
	if fact, found := f.readRefundByOrderNo(t, f.clientA, rejectedOrderNo); found {
		t.Fatalf("refund late request: pre-failure rejected number was occupied as %s", fact.id)
	}
	registered, effects := f.countRefundFacts(t, paymentID)
	totalMock, succeededMock := f.countMockRefundFacts(t, paymentID)
	if registered != 1 || effects != 0 || totalMock != 1 || succeededMock != 0 {
		t.Fatalf("refund late request: pre-failure facts: registered=%d effects=%d mock=%d succeeded=%d",
			registered, effects, totalMock, succeededMock)
	}

	// Release Hub A's confirmation. The old failure is now durable before any
	// new registration is committed.
	if err := mockBarrier.Release(testcontrol.ActionContinue); err != nil {
		t.Fatal("refund late request: Mock committed barrier release failed")
	}
	firstPost := refundCollectConcurrentPosts(t, firstPosts, 1)[0]
	failed := refundRequireResponse(t, firstPost.response, firstPost.body, http.StatusCreated,
		oldBinding.RefundID, paymentID, oldOrderNo, amount, "CNY", refund.ResultFailed)
	failedFact, found := f.readRefund(t, failed.RefundID)
	if !found || failedFact.result != string(refund.ResultFailed) || failedFact.confirmedAt == nil {
		t.Fatal("refund late request: Hub FAILED was not durably confirmed")
	}
	select {
	case got := <-lateResults:
		t.Fatalf("refund late request: direct late call completed before Hub FAILED was persisted (err=%v)", got.err)
	default:
	}

	// The Hub has persisted FAILED, and no new registration has been submitted.
	// Release the direct late SUCCEEDED intent. Its unique-key arbitration must
	// read back the original sealed FAILED fact without changing its decision
	// time and without creating a refund effect.
	close(lateChooseRelease)
	var late refundLateDirectResult
	select {
	case late = <-lateResults:
	case <-lateCtx.Done():
		t.Fatal("refund late request: direct late call did not finish")
	}
	if late.err != nil {
		t.Fatalf("refund late request: direct late call error = %v, want nil read-back", late.err)
	}
	if late.evidence.Source != refund.MockRefundSourceInitiation {
		t.Fatalf("refund late request: direct late evidence source = %s, want INITIATION", late.evidence.Source)
	}
	if late.evidence.Fact == nil || !late.evidence.Fact.Sealed() {
		t.Fatal("refund late request: direct late call returned no sealed fact")
	}
	lateFact := *late.evidence.Fact
	if lateFact.RefundID() != refund.RefundOrderID(oldBinding.RefundID) ||
		lateFact.PaymentOrderID() != payment.PaymentOrderID(paymentID) ||
		lateFact.Amount() != amount ||
		lateFact.Currency() != "CNY" ||
		lateFact.Result() != refund.ResultFailed {
		t.Fatal("refund late request: direct late call did not read back the old FAILED fact")
	}
	if !lateFact.DecidedAt().Equal(failedMock.decidedAt) {
		t.Fatalf("refund late request: direct late call changed decided_at: got %s want %s",
			lateFact.DecidedAt(), failedMock.decidedAt)
	}

	failedMockAfterLate, found := f.readMockRefundFact(t, oldBinding.RefundID)
	if !found || !refundMockFactSame(failedMockAfterLate, failedMock) {
		t.Fatal("refund late request: direct late call changed the committed Mock fact")
	}
	failedFactAfterLate, found := f.readRefund(t, oldBinding.RefundID)
	if !found || !refundLateFactSame(failedFactAfterLate, failedFact) {
		t.Fatal("refund late request: direct late call changed the committed Hub refund fact")
	}
	registered, effects = f.countRefundFacts(t, paymentID)
	totalMock, succeededMock = f.countMockRefundFacts(t, paymentID)
	if registered != 1 || effects != 0 || totalMock != 1 || succeededMock != 0 {
		t.Fatalf("refund late request: late success changed facts: registered=%d effects=%d mock=%d succeeded=%d",
			registered, effects, totalMock, succeededMock)
	}

	// Only now does B actively re-submit the previously rejected number. The
	// new success must have its own refund ID and its own single effect.
	newCtx, cancelNew := context.WithTimeout(context.Background(), us1RequestBudget)
	newResp, newBody, newErr := refundPost(newCtx, pair.addrB, us2APIKeyA, paymentID, rejectedOrderNo)
	cancelNew()
	if newErr != nil {
		t.Fatal("refund late request: post-failure new-order POST failed")
	}
	newRefund := refundRequireResponse(t, newResp, newBody, http.StatusCreated,
		"", paymentID, rejectedOrderNo, amount, "CNY", refund.ResultSucceeded)
	if newRefund.RefundID == failed.RefundID {
		t.Fatal("refund late request: new success reused the old refund ID")
	}
	newFact, found := f.readRefund(t, newRefund.RefundID)
	if !found || newFact.client != f.clientA || newFact.paymentID != paymentID ||
		newFact.orderNo != rejectedOrderNo || newFact.amount != amount || newFact.currency != "CNY" ||
		newFact.result != string(refund.ResultSucceeded) || newFact.confirmedAt == nil {
		t.Fatal("refund late request: new success was not durably confirmed")
	}
	newMock, found := f.readMockRefundFact(t, newRefund.RefundID)
	if !found || newMock.refundID != newRefund.RefundID || newMock.paymentID != paymentID ||
		newMock.amount != amount || newMock.currency != "CNY" ||
		newMock.result != string(refund.ResultSucceeded) {
		t.Fatal("refund late request: new success lacks its Mock effect")
	}
	oldMockAfterNew, found := f.readMockRefundFact(t, oldBinding.RefundID)
	if !found || !refundMockFactSame(oldMockAfterNew, failedMock) {
		t.Fatal("refund late request: new success changed the old Mock FAILED fact")
	}
	oldFactAfterNew, found := f.readRefund(t, oldBinding.RefundID)
	if !found || !refundLateFactSame(oldFactAfterNew, failedFact) {
		t.Fatal("refund late request: new success changed the old Hub FAILED fact")
	}
	registered, effects = f.countRefundFacts(t, paymentID)
	totalMock, succeededMock = f.countMockRefundFacts(t, paymentID)
	if registered != 2 || effects != 1 || totalMock != 2 || succeededMock != 1 {
		t.Fatalf("refund late request: final facts: registered=%d effects=%d mock=%d succeeded=%d",
			registered, effects, totalMock, succeededMock)
	}

	// The old failure is still queryable after the new success. Because it is
	// already confirmed, this GET returns the stored fact directly and must not
	// start a Mock verification.
	oldGetCtx, cancelOldGet := context.WithTimeout(context.Background(), us1RequestBudget)
	oldGetResp, oldGetBody, oldGetErr := refundGet(oldGetCtx, pair.addrB, us2APIKeyA, oldOrderNo)
	cancelOldGet()
	if oldGetErr != nil {
		t.Fatal("refund late request: old FAILED GET after new success failed")
	}
	oldAfterNew := refundRequireResponse(t, oldGetResp, oldGetBody, http.StatusOK,
		failed.RefundID, paymentID, oldOrderNo, amount, "CNY", refund.ResultFailed)
	refundRequireSame(t, oldAfterNew, failed)
	registered, effects = f.countRefundFacts(t, paymentID)
	totalMock, succeededMock = f.countMockRefundFacts(t, paymentID)
	if registered != 2 || effects != 1 || totalMock != 2 || succeededMock != 1 {
		t.Fatalf("refund late request: old-record query changed facts: registered=%d effects=%d mock=%d succeeded=%d",
			registered, effects, totalMock, succeededMock)
	}

	pair.stop(t)
	countsA := refundSealedCounts(t, pair.observerA, pair.runID, pair.epochA, 1)
	countsB := refundSealedCounts(t, pair.observerB, pair.runID, pair.epochB, 1)
	if countsA != (harness.Counts{RefundInitiation: 1}) {
		t.Fatalf("refund late request: Hub A observer counts = %+v, want one initiation and no verification", countsA)
	}
	if countsB != (harness.Counts{RefundInitiation: 1}) {
		t.Fatalf("refund late request: Hub B observer counts = %+v, want one initiation and no verification", countsB)
	}
	pair.closeWithCounts(t, countsA, countsB)
	t.Logf("refund late request: old=%s failed_and_sealed, rejected=%s later_succeeded_as=%s, effect_total=1, direct_late_effect=0",
		failed.RefundID, rejectedOrderNo, newRefund.RefundID)
}

// refundLateRequireNoOriginalPaymentLock proves from a second connection that
// no Hub confirmation transaction holds the original payment row at the
// REFUND_MOCK_COMMITTED barrier. It takes the lock in NOWAIT mode and rolls
// back immediately; a held lock is a test failure rather than a timeout.
func refundLateRequireNoOriginalPaymentLock(t *testing.T, f refundFixture, paymentID string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), us1RequestBudget)
	defer cancel()
	tx, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatalf("refund late request: payment lock probe begin failed (%s)", us1SQLState(err))
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var lockedID string
	if err := tx.QueryRow(ctx, `
		SELECT id::text FROM payment_orders WHERE id = $1 FOR UPDATE NOWAIT
	`, paymentID).Scan(&lockedID); err != nil {
		t.Fatalf("refund late request: original payment was locked before confirmation (%s)", us1SQLState(err))
	}
	if lockedID != paymentID {
		t.Fatal("refund late request: payment lock probe selected a different payment")
	}
	if err := tx.Rollback(ctx); err != nil {
		t.Fatalf("refund late request: payment lock probe rollback failed (%s)", us1SQLState(err))
	}
}

func refundLateFactSame(got, want refundDBFact) bool {
	if got.id != want.id || got.client != want.client || got.paymentID != want.paymentID ||
		got.orderNo != want.orderNo || got.amount != want.amount || got.currency != want.currency ||
		got.result != want.result || !got.registeredAt.Equal(want.registeredAt) {
		return false
	}
	switch {
	case got.confirmedAt == nil && want.confirmedAt == nil:
		return true
	case got.confirmedAt != nil && want.confirmedAt != nil:
		return got.confirmedAt.Equal(*want.confirmedAt)
	default:
		return false
	}
}

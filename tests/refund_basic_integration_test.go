//go:build integration

package tests

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"payment-hub/internal/payment"
	"payment-hub/internal/refund"
	"payment-hub/internal/testcontrol"
	"payment-hub/tests/harness"
)

// TestRefundBasic is the real-HTTP US1 acceptance path. Two real Hub
// processes run against the dedicated restricted refund database with
// different configured client identities. The test verifies committed
// registration, Mock terminal facts, and confirmation facts through an
// independent database connection; it does not infer business success from
// response bodies alone.
//
// The read-only failure path is prepared as an already-registered UNKNOWN
// refund plus a matching immutable FAILED Mock fact, then recovered through a
// real query. A separate v3 refund initiation hold produces a real synchronous
// FAILED Mock decision. Rejection-only generations use the v3
// RefundInitiation/RefundVerification counts from SealedGeneration and
// FinalSnapshot to prove zero Mock entries for no-record, other-client-only,
// non-refundable, and cross-client payment requests. Persisted Mock rows are
// never used as a substitute for call counts.
func TestRefundBasic(t *testing.T) {
	f := newRefundFixture(t)
	repoRoot := us1RepoRoot(t)
	runID := us1RunID(t)
	binary := us1BuildApplication(t, repoRoot)
	artifactsA := refundBeginArtifacts(t, repoRoot, runID)
	artifactsB := refundBeginArtifacts(t, repoRoot, runID)
	epochA := us1Epoch(t)
	epochB := us1Epoch(t)
	socketA := us1ObserverSocket(t)
	socketB := us1ObserverSocket(t)
	observerA := refundStartV3Observer(t, runID, epochA, socketA)
	observerB := refundStartV3Observer(t, runID, epochB, socketB)
	if err := observerA.Expect(1); err != nil {
		t.Fatal("refund integration: observer A generation 1 expect failed")
	}
	if err := observerB.Expect(1); err != nil {
		t.Fatal("refund integration: observer B generation 1 expect failed")
	}
	processA, addrA := refundStartV3Hub(t, artifactsA, binary, repoRoot, f.dsn, f.clientA, us2APIKeyA, socketA, epochA, runID, 1)
	processB, addrB := refundStartV3Hub(t, artifactsB, binary, repoRoot, f.dsn, f.clientB, us2APIKeyB, socketB, epochB, runID, 1)
	if addrA == addrB {
		t.Fatal("refund integration: dual Hubs share an HTTP address")
	}
	t.Logf("refund basic dual Hub ready: client_a=%s client_b=%s", f.clientA, f.clientB)

	amountOneA := f.seedPayment(t, f.clientA, 1, payment.ResultSucceeded)
	amountMaxA := f.seedPayment(t, f.clientA, 1_000_000, payment.ResultSucceeded)
	sharedA := f.seedPayment(t, f.clientA, 700, payment.ResultSucceeded)
	bOnlyPayment := f.seedPayment(t, f.clientB, 400, payment.ResultSucceeded)
	failurePaymentB := f.seedPayment(t, f.clientB, 500, payment.ResultSucceeded)

	// Extra amount is not accepted. The same order number is then used for a
	// real refund, which proves the rejected request did not occupy it.
	orderBase := refundUniqueOrderNo(t, "R-BASE")
	extraAmount, err := json.Marshal(map[string]any{
		"payment_id":      f.paidA,
		"refund_order_no": orderBase,
		"amount":          100,
	})
	if err != nil {
		t.Fatal("refund integration: extra amount fixture marshal failed")
	}
	ctx, cancel := refundRequestContext()
	resp, body, err := refundPostRaw(ctx, addrA, us2APIKeyA, extraAmount)
	cancel()
	if err != nil {
		t.Fatal("refund integration: extra amount POST failed")
	}
	extraAmountRequestID, _ := refundRequireError(t, resp, body, http.StatusBadRequest, "INVALID_REQUEST")
	refundRequireNoRegistration(t, f, f.clientA, f.paidA, orderBase)
	t.Logf("refund extra amount rejected: request_id=%s", extraAmountRequestID)

	// Extra currency is not accepted either; the rejected order number is
	// later reused for the minimum allowed amount.
	orderOne := refundUniqueOrderNo(t, "R-ONE")
	extraCurrency, err := json.Marshal(map[string]any{
		"payment_id":      amountOneA,
		"refund_order_no": orderOne,
		"currency":        "USD",
	})
	if err != nil {
		t.Fatal("refund integration: extra currency fixture marshal failed")
	}
	ctx, cancel = refundRequestContext()
	resp, body, err = refundPostRaw(ctx, addrA, us2APIKeyA, extraCurrency)
	cancel()
	if err != nil {
		t.Fatal("refund integration: extra currency POST failed")
	}
	extraCurrencyRequestID, _ := refundRequireError(t, resp, body, http.StatusBadRequest, "INVALID_REQUEST")
	refundRequireNoRegistration(t, f, f.clientA, amountOneA, orderOne)
	t.Logf("refund extra currency rejected: request_id=%s", extraCurrencyRequestID)

	// A not-yet-successful payment is not refundable and does not occupy the
	// order number. The same number later refunds the maximum amount.
	orderMax := refundUniqueOrderNo(t, "R-MAX")
	ctx, cancel = refundRequestContext()
	resp, body, err = refundPost(ctx, addrA, us2APIKeyA, f.unknownA, orderMax)
	cancel()
	if err != nil {
		t.Fatal("refund integration: non-successful payment POST failed")
	}
	unknownRequestID, _ := refundRequireError(t, resp, body, http.StatusConflict, "PAYMENT_NOT_REFUNDABLE")
	refundRequireNoRegistration(t, f, f.clientA, f.unknownA, orderMax)
	t.Logf("refund non-successful payment rejected: request_id=%s", unknownRequestID)

	// A payment owned by another configured client is indistinguishable from
	// an absent payment and does not occupy the caller's order number. Hub B
	// later reuses the same number for its own payment.
	sharedOrder := refundUniqueOrderNo(t, "R-SHARED")
	ctx, cancel = refundRequestContext()
	resp, body, err = refundPost(ctx, addrB, us2APIKeyB, f.paidA, sharedOrder)
	cancel()
	if err != nil {
		t.Fatal("refund integration: cross-client payment POST failed")
	}
	crossRequestID, crossErr := refundRequireError(t, resp, body, http.StatusNotFound, "PAYMENT_NOT_FOUND")
	refundRequireNoRegistration(t, f, f.clientB, f.paidA, sharedOrder)

	missingPayment := payment.NewUUIDv4()
	missingPaymentOrder := refundUniqueOrderNo(t, "R-NOPAY")
	ctx, cancel = refundRequestContext()
	resp, body, err = refundPost(ctx, addrB, us2APIKeyB, missingPayment, missingPaymentOrder)
	cancel()
	if err != nil {
		t.Fatal("refund integration: absent payment POST failed")
	}
	_, absentErr := refundRequireError(t, resp, body, http.StatusNotFound, "PAYMENT_NOT_FOUND")
	refundRequireUniformError(t, crossErr, absentErr, "cross-client payment vs absent payment")
	refundRequireNoRegistration(t, f, f.clientB, missingPayment, missingPaymentOrder)
	t.Logf("refund cross-client and absent payment rejected: request_id=%s", crossRequestID)

	// Successful refunds inherit the original payment amount and CNY in
	// integer minor units, including both amount bounds. Location and GET use
	// the same Hub refund ID returned by the creating Hub.
	createdBase := refundExerciseSuccess(t, f, addrA, us2APIKeyA, f.clientA, f.paidA, orderBase, 100)
	createdOne := refundExerciseSuccess(t, f, addrA, us2APIKeyA, f.clientA, amountOneA, orderOne, 1)
	createdMax := refundExerciseSuccess(t, f, addrA, us2APIKeyA, f.clientA, amountMaxA, orderMax, 1_000_000)

	// Both clients may bind the same refund order number independently. Each
	// query only observes its own Hub refund.
	sharedAOrder := refundExerciseSuccess(t, f, addrA, us2APIKeyA, f.clientA, sharedA, sharedOrder, 700)
	sharedBOrder := refundExerciseSuccess(t, f, addrB, us2APIKeyB, f.clientB, f.paidB, sharedOrder, 100)
	if sharedAOrder.RefundID == sharedBOrder.RefundID {
		t.Fatal("refund integration: same order number across clients reused a refund ID")
	}
	bOnlyOrder := refundUniqueOrderNo(t, "R-B-ONLY")
	createdBOnly := refundExerciseSuccess(t, f, addrB, us2APIKeyB, f.clientB, bOnlyPayment, bOnlyOrder, 400)

	// A missing order number and an order number that exists only for another
	// client must be indistinguishable. All four probes return the same
	// business error, and none changes the other client's persisted facts.
	missingOrder := refundUniqueOrderNo(t, "R-MISSING")
	ctx, cancel = refundRequestContext()
	resp, body, err = refundGet(ctx, addrA, us2APIKeyA, missingOrder)
	cancel()
	if err != nil {
		t.Fatal("refund integration: missing refund GET failed")
	}
	_, missingAErr := refundRequireError(t, resp, body, http.StatusNotFound, "REFUND_NOT_FOUND")

	ctx, cancel = refundRequestContext()
	resp, body, err = refundGet(ctx, addrB, us2APIKeyB, missingOrder)
	cancel()
	if err != nil {
		t.Fatal("refund integration: cross-client missing refund GET failed")
	}
	_, missingBErr := refundRequireError(t, resp, body, http.StatusNotFound, "REFUND_NOT_FOUND")
	refundRequireUniformError(t, missingAErr, missingBErr, "missing refund across clients")

	ctx, cancel = refundRequestContext()
	resp, body, err = refundGet(ctx, addrA, us2APIKeyA, bOnlyOrder)
	cancel()
	if err != nil {
		t.Fatal("refund integration: other-client-only refund GET failed")
	}
	_, otherOnlyAErr := refundRequireError(t, resp, body, http.StatusNotFound, "REFUND_NOT_FOUND")
	refundRequireUniformError(t, missingAErr, otherOnlyAErr, "missing refund vs other-client-only refund at Hub A")

	ctx, cancel = refundRequestContext()
	resp, body, err = refundGet(ctx, addrB, us2APIKeyB, orderBase)
	cancel()
	if err != nil {
		t.Fatal("refund integration: Hub A refund probed from Hub B failed")
	}
	_, otherOnlyBErr := refundRequireError(t, resp, body, http.StatusNotFound, "REFUND_NOT_FOUND")
	refundRequireUniformError(t, missingBErr, otherOnlyBErr, "missing refund vs other-client-only refund at Hub B")

	if _, ok := f.readRefundByOrderNo(t, f.clientA, missingOrder); ok {
		t.Fatal("refund integration: Hub A missing refund was persisted")
	}
	if _, ok := f.readRefundByOrderNo(t, f.clientB, missingOrder); ok {
		t.Fatal("refund integration: Hub B missing refund was persisted")
	}
	for _, paymentID := range []string{f.paidB, bOnlyPayment} {
		registered, effects := f.countRefundFacts(t, paymentID)
		totalMock, succeededMock := f.countMockRefundFacts(t, paymentID)
		if registered != 1 || effects != 1 || totalMock != 1 || succeededMock != 1 {
			t.Fatalf("refund integration: cross-client query changed persisted facts: registered=%d effects=%d mock=%d succeeded=%d",
				registered, effects, totalMock, succeededMock)
		}
	}
	t.Logf("refund query isolation: missing=404 other-client-only=404 registered_a=%s registered_b=%s refund_b_only=%s",
		sharedAOrder.RefundID, sharedBOrder.RefundID, createdBOnly.RefundID)

	// Prepare one registered UNKNOWN refund with a matching immutable FAILED
	// Mock fact, without confirming the Hub order. Hub A (the other process)
	// must not see it. Hub B performs the real read-only verification and
	// persists FAILED; the successful Mock effect count must stay zero.
	failureOrder := refundUniqueOrderNo(t, "R-QUERY-FAIL")
	failureRefundID := f.seedRefundWithMockFact(t, f.clientB, failurePaymentB, failureOrder, refund.ResultFailed)
	t.Logf("refund seeded UNKNOWN registration plus FAILED Mock fact without Hub initiation: refund=%s", failureRefundID)
	beforeFailure, ok := f.readRefund(t, failureRefundID)
	if !ok || beforeFailure.client != f.clientB || beforeFailure.paymentID != failurePaymentB ||
		beforeFailure.orderNo != failureOrder || beforeFailure.amount != 500 ||
		beforeFailure.currency != "CNY" || beforeFailure.result != string(refund.ResultUnknown) ||
		beforeFailure.confirmedAt != nil {
		t.Fatal("refund integration: seeded UNKNOWN refund precondition mismatch")
	}
	mockBefore, ok := f.readMockRefundFact(t, failureRefundID)
	if !ok || mockBefore.refundID != failureRefundID || mockBefore.paymentID != failurePaymentB ||
		mockBefore.amount != 500 || mockBefore.currency != "CNY" ||
		mockBefore.result != string(refund.ResultFailed) {
		t.Fatal("refund integration: seeded FAILED Mock fact precondition mismatch")
	}
	registered, effects := f.countRefundFacts(t, failurePaymentB)
	totalMock, succeededMock := f.countMockRefundFacts(t, failurePaymentB)
	if registered != 1 || effects != 0 || totalMock != 1 || succeededMock != 0 {
		t.Fatalf("refund integration: seeded failure facts mismatch: registered=%d effects=%d mock=%d succeeded=%d",
			registered, effects, totalMock, succeededMock)
	}

	ctx, cancel = refundRequestContext()
	resp, body, err = refundGet(ctx, addrA, us2APIKeyA, failureOrder)
	cancel()
	if err != nil {
		t.Fatal("refund integration: cross-client failure refund GET failed")
	}
	refundRequireError(t, resp, body, http.StatusNotFound, "REFUND_NOT_FOUND")
	unchanged, ok := f.readRefund(t, failureRefundID)
	if !ok || unchanged.result != string(refund.ResultUnknown) || unchanged.confirmedAt != nil {
		t.Fatal("refund integration: cross-client query changed the seeded UNKNOWN refund")
	}
	mockAfterCross, ok := f.readMockRefundFact(t, failureRefundID)
	if !ok || !refundMockFactSame(mockAfterCross, mockBefore) {
		t.Fatal("refund integration: cross-client query changed the seeded Mock fact")
	}

	ctx, cancel = refundRequestContext()
	resp, body, err = refundGet(ctx, addrB, us2APIKeyB, failureOrder)
	cancel()
	if err != nil {
		t.Fatal("refund integration: failure refund GET failed")
	}
	confirmedFailure := refundRequireResponse(t, resp, body, http.StatusOK, failureRefundID,
		failurePaymentB, failureOrder, 500, "CNY", refund.ResultFailed)
	afterFailure, ok := f.readRefund(t, failureRefundID)
	if !ok || afterFailure.id != beforeFailure.id || afterFailure.client != beforeFailure.client ||
		afterFailure.paymentID != beforeFailure.paymentID || afterFailure.orderNo != beforeFailure.orderNo ||
		afterFailure.amount != beforeFailure.amount || afterFailure.currency != beforeFailure.currency ||
		!afterFailure.registeredAt.Equal(beforeFailure.registeredAt) ||
		afterFailure.result != string(refund.ResultFailed) || afterFailure.confirmedAt == nil {
		t.Fatal("refund integration: queried FAILED refund was not durably confirmed")
	}
	mockAfterQuery, ok := f.readMockRefundFact(t, failureRefundID)
	if !ok || !refundMockFactSame(mockAfterQuery, mockBefore) {
		t.Fatal("refund integration: query verification changed the immutable Mock FAILED fact")
	}
	registered, effects = f.countRefundFacts(t, failurePaymentB)
	totalMock, succeededMock = f.countMockRefundFacts(t, failurePaymentB)
	if registered != 1 || effects != 0 || totalMock != 1 || succeededMock != 0 {
		t.Fatalf("refund integration: FAILED confirmation changed effect counts: registered=%d effects=%d mock=%d succeeded=%d",
			registered, effects, totalMock, succeededMock)
	}

	// A confirmed result is returned directly and is not reconfirmed.
	ctx, cancel = refundRequestContext()
	resp, body, err = refundGet(ctx, addrB, us2APIKeyB, failureOrder)
	cancel()
	if err != nil {
		t.Fatal("refund integration: confirmed failure refund GET failed")
	}
	confirmedAgain := refundRequireResponse(t, resp, body, http.StatusOK, failureRefundID,
		failurePaymentB, failureOrder, 500, "CNY", refund.ResultFailed)
	refundRequireSame(t, confirmedAgain, confirmedFailure)
	registered, effects = f.countRefundFacts(t, failurePaymentB)
	totalMock, succeededMock = f.countMockRefundFacts(t, failurePaymentB)
	if registered != 1 || effects != 0 || totalMock != 1 || succeededMock != 0 {
		t.Fatalf("refund integration: repeated FAILED query changed persisted facts: registered=%d effects=%d mock=%d succeeded=%d",
			registered, effects, totalMock, succeededMock)
	}
	t.Logf("refund query confirmed seeded Mock FAILED: refund=%s registered=1 mock_terminal_facts=1 success_effects=0", failureRefundID)

	// Keep the successful identities referenced so a future refactor cannot
	// silently drop the bounds or base amount coverage.
	t.Logf("refund amounts inherited: base=%d min=%d max=%d currency=%s",
		createdBase.Amount, createdOne.Amount, createdMax.Amount, createdMax.Currency)

	// Seal the main generations before using dedicated generations for the
	// explicit synchronous FAILED and zero-call rejection evidence. The main
	// counts are independent of the persisted Mock rows.
	us1StopProcess(t, processA)
	us1StopProcess(t, processB)
	refundRequireSealedCounts(t, observerA, runID, epochA, 1, harness.Counts{RefundInitiation: 4})
	refundRequireSealedCounts(t, observerB, runID, epochB, 1, harness.Counts{RefundInitiation: 2, RefundVerification: 1})
	t.Logf("refund main generation counts: hub_a_initiation=4 hub_b_initiation=2 hub_b_verification=1")

	// One real synchronous Mock initiation explicitly returns FAILED. The hold
	// is generation-scoped and is the first and only refund initiation in this
	// dedicated generation, so the observer can bind it deterministically.
	syncFailedPayment := f.seedPayment(t, f.clientA, 321, payment.ResultSucceeded)
	syncFailedOrder := refundUniqueOrderNo(t, "R-SYNC-FAIL")
	if err := observerA.Expect(2); err != nil {
		t.Fatal("refund integration: observer A generation 2 expect failed")
	}
	processA2, addrA2 := refundStartV3Hub(t, artifactsA, binary, repoRoot, f.dsn, f.clientA, us2APIKeyA, socketA, epochA, runID, 2)

	hold, err := observerA.HoldRefundInitiation(2)
	if err != nil {
		t.Fatal("refund integration: synchronous failure hold arm failed")
	}
	type syncPostResult struct {
		response *http.Response
		body     []byte
		err      error
	}
	postCh := make(chan syncPostResult, 1)
	postCtx, postCancel := refundRequestContext()
	go func() {
		response, body, err := refundPost(postCtx, addrA2, us2APIKeyA, syncFailedPayment, syncFailedOrder)
		postCh <- syncPostResult{response: response, body: body, err: err}
	}()
	binding, err := hold.Wait(postCtx)
	if err != nil {
		postCancel()
		t.Fatal("refund integration: synchronous failure hold wait failed")
	}
	if binding.RunID != runID || binding.Epoch != epochA || binding.Generation != 2 ||
		binding.RefundID == "" || payment.ValidateUUIDv4(binding.RefundID) != nil {
		postCancel()
		t.Fatal("refund integration: synchronous failure hold binding mismatch")
	}
	select {
	case got := <-postCh:
		postCancel()
		t.Fatalf("refund integration: synchronous FAILED POST completed before release (err=%v)", got.err)
	default:
	}
	if err := hold.Release(testcontrol.DirectiveFailed); err != nil {
		postCancel()
		t.Fatal("refund integration: synchronous failure hold release failed")
	}
	syncPost := <-postCh
	postCancel()
	if syncPost.err != nil {
		t.Fatal("refund integration: synchronous FAILED POST failed")
	}
	failedSync := refundRequireResponse(t, syncPost.response, syncPost.body, http.StatusCreated,
		binding.RefundID, syncFailedPayment, syncFailedOrder, 321, "CNY", refund.ResultFailed)
	if failedSync.RefundID != binding.RefundID {
		t.Fatal("refund integration: synchronous FAILED response changed the held refund id")
	}
	syncFact, ok := f.readRefund(t, failedSync.RefundID)
	if !ok || syncFact.client != f.clientA || syncFact.paymentID != syncFailedPayment ||
		syncFact.orderNo != syncFailedOrder || syncFact.amount != 321 || syncFact.currency != "CNY" ||
		syncFact.result != string(refund.ResultFailed) || syncFact.confirmedAt == nil {
		t.Fatal("refund integration: synchronous FAILED refund was not durably confirmed")
	}
	syncMock, ok := f.readMockRefundFact(t, failedSync.RefundID)
	if !ok || syncMock.refundID != failedSync.RefundID || syncMock.paymentID != syncFailedPayment ||
		syncMock.amount != 321 || syncMock.currency != "CNY" || syncMock.result != string(refund.ResultFailed) {
		t.Fatal("refund integration: synchronous FAILED Mock fact mismatch")
	}
	registered, effects = f.countRefundFacts(t, syncFailedPayment)
	totalMock, succeededMock = f.countMockRefundFacts(t, syncFailedPayment)
	if registered != 1 || effects != 0 || totalMock != 1 || succeededMock != 0 {
		t.Fatalf("refund integration: synchronous FAILED facts mismatch: registered=%d effects=%d mock=%d succeeded=%d",
			registered, effects, totalMock, succeededMock)
	}

	ctx, cancel = refundRequestContext()
	syncGetResp, syncGetBody, syncGetErr := refundGet(ctx, addrA2, us2APIKeyA, syncFailedOrder)
	cancel()
	if syncGetErr != nil {
		t.Fatal("refund integration: synchronous FAILED GET failed")
	}
	syncFetched := refundRequireResponse(t, syncGetResp, syncGetBody, http.StatusOK,
		failedSync.RefundID, syncFailedPayment, syncFailedOrder, 321, "CNY", refund.ResultFailed)
	refundRequireSame(t, syncFetched, failedSync)

	us1StopProcess(t, processA2)
	refundRequireSealedCounts(t, observerA, runID, epochA, 2, harness.Counts{RefundInitiation: 1})
	t.Logf("refund synchronous FAILED confirmed: refund=%s registered=1 mock_terminal_facts=1 success_effects=0", failedSync.RefundID)

	// A dedicated generation exercises the four no-record/rejected paths. The
	// observer must see zero refund initiations and zero verifications even
	// though every request returns a real HTTP response.
	crossPaymentB := f.seedPayment(t, f.clientB, 222, payment.ResultSucceeded)
	if err := observerA.Expect(3); err != nil {
		t.Fatal("refund integration: observer A generation 3 expect failed")
	}
	processA3, addrA3 := refundStartV3Hub(t, artifactsA, binary, repoRoot, f.dsn, f.clientA, us2APIKeyA, socketA, epochA, runID, 3)
	zeroMissingOrder := refundUniqueOrderNo(t, "R-ZERO-MISSING")

	ctx, cancel = refundRequestContext()
	zeroResp, zeroBody, zeroErr := refundGet(ctx, addrA3, us2APIKeyA, zeroMissingOrder)
	cancel()
	if zeroErr != nil {
		t.Fatal("refund integration: zero-call missing refund GET failed")
	}
	refundRequireError(t, zeroResp, zeroBody, http.StatusNotFound, "REFUND_NOT_FOUND")

	ctx, cancel = refundRequestContext()
	zeroResp, zeroBody, zeroErr = refundGet(ctx, addrA3, us2APIKeyA, bOnlyOrder)
	cancel()
	if zeroErr != nil {
		t.Fatal("refund integration: zero-call other-client refund GET failed")
	}
	refundRequireError(t, zeroResp, zeroBody, http.StatusNotFound, "REFUND_NOT_FOUND")

	zeroUnknownOrder := refundUniqueOrderNo(t, "R-ZERO-UNKNOWN")
	ctx, cancel = refundRequestContext()
	zeroResp, zeroBody, zeroErr = refundPost(ctx, addrA3, us2APIKeyA, f.unknownA, zeroUnknownOrder)
	cancel()
	if zeroErr != nil {
		t.Fatal("refund integration: zero-call non-refundable POST failed")
	}
	refundRequireError(t, zeroResp, zeroBody, http.StatusConflict, "PAYMENT_NOT_REFUNDABLE")
	refundRequireNoRegistration(t, f, f.clientA, f.unknownA, zeroUnknownOrder)

	zeroCrossOrder := refundUniqueOrderNo(t, "R-ZERO-CROSS")
	ctx, cancel = refundRequestContext()
	zeroResp, zeroBody, zeroErr = refundPost(ctx, addrA3, us2APIKeyA, crossPaymentB, zeroCrossOrder)
	cancel()
	if zeroErr != nil {
		t.Fatal("refund integration: zero-call cross-client payment POST failed")
	}
	refundRequireError(t, zeroResp, zeroBody, http.StatusNotFound, "PAYMENT_NOT_FOUND")
	refundRequireNoRegistration(t, f, f.clientA, crossPaymentB, zeroCrossOrder)

	if fact, found := f.readRefundByOrderNo(t, f.clientA, zeroMissingOrder); found {
		t.Fatalf("refund integration: zero-call missing order was registered as %s", fact.id)
	}
	if fact, found := f.readRefundByOrderNo(t, f.clientA, bOnlyOrder); found {
		t.Fatalf("refund integration: zero-call other-client order leaked into Hub A as %s", fact.id)
	}
	registered, effects = f.countRefundFacts(t, bOnlyPayment)
	if registered != 1 || effects != 1 {
		t.Fatalf("refund integration: zero-call other-client query changed Hub B facts: registered=%d effects=%d", registered, effects)
	}

	us1StopProcess(t, processA3)
	refundRequireSealedCounts(t, observerA, runID, epochA, 3, harness.Counts{})
	t.Logf("refund zero-call rejection generation: mock_initiation=0 mock_verification=0")

	us1CloseObserver(t, observerA)
	us1CloseObserver(t, observerB)
	refundRequireFinalSnapshot(t, observerA, runID, epochA, harness.Counts{RefundInitiation: 5}, 3)
	refundRequireFinalSnapshot(t, observerB, runID, epochB, harness.Counts{RefundInitiation: 2, RefundVerification: 1}, 1)
	t.Logf("refund final observer totals: hub_a_initiation=5 hub_b_initiation=2 hub_b_verification=1")
}

func refundExerciseSuccess(t *testing.T, f refundFixture, addr, apiKey, client, paymentID, orderNo string, amount int64) refundHTTPRefund {
	t.Helper()
	ctx, cancel := refundRequestContext()
	resp, body, err := refundPost(ctx, addr, apiKey, paymentID, orderNo)
	cancel()
	if err != nil {
		t.Fatal("refund integration: refund POST failed")
	}
	created := refundRequireResponse(t, resp, body, http.StatusCreated, "", paymentID, orderNo, amount, "CNY", refund.ResultSucceeded)

	fact, ok := f.readRefund(t, created.RefundID)
	if !ok {
		t.Fatal("refund integration: successful refund was not persisted")
	}
	if fact.id != created.RefundID || fact.client != client || fact.paymentID != paymentID ||
		fact.orderNo != orderNo || fact.amount != amount || fact.currency != "CNY" ||
		fact.result != string(refund.ResultSucceeded) || fact.confirmedAt == nil ||
		fact.registeredAt.IsZero() || fact.registeredAt.Location() != time.UTC ||
		fact.confirmedAt.Location() != time.UTC {
		t.Fatal("refund integration: persisted successful refund fields mismatch")
	}
	mockFact, ok := f.readMockRefundFact(t, created.RefundID)
	if !ok {
		t.Fatal("refund integration: Mock refund terminal fact was not persisted")
	}
	if mockFact.refundID != created.RefundID || mockFact.paymentID != paymentID ||
		mockFact.amount != amount || mockFact.currency != "CNY" ||
		mockFact.result != string(refund.ResultSucceeded) || mockFact.decidedAt.IsZero() ||
		mockFact.decidedAt.Location() != time.UTC {
		t.Fatal("refund integration: persisted Mock refund terminal fact mismatch")
	}
	registered, effects := f.countRefundFacts(t, paymentID)
	totalMock, succeededMock := f.countMockRefundFacts(t, paymentID)
	if registered != 1 || effects != 1 || totalMock != 1 || succeededMock != 1 {
		t.Fatalf("refund integration: success facts mismatch: registered=%d effects=%d mock=%d succeeded=%d",
			registered, effects, totalMock, succeededMock)
	}

	ctx, cancel = refundRequestContext()
	resp, body, err = refundGet(ctx, addr, apiKey, orderNo)
	cancel()
	if err != nil {
		t.Fatal("refund integration: refund GET failed")
	}
	fetched := refundRequireResponse(t, resp, body, http.StatusOK, created.RefundID,
		paymentID, orderNo, amount, "CNY", refund.ResultSucceeded)
	refundRequireSame(t, fetched, created)

	registered, effects = f.countRefundFacts(t, paymentID)
	totalMock, succeededMock = f.countMockRefundFacts(t, paymentID)
	if registered != 1 || effects != 1 || totalMock != 1 || succeededMock != 1 {
		t.Fatalf("refund integration: confirmed query changed persisted facts: registered=%d effects=%d mock=%d succeeded=%d",
			registered, effects, totalMock, succeededMock)
	}
	t.Logf("refund success: client=%s payment=%s order=%s refund=%s amount=%d currency=%s registered=1 mock_terminal_facts=1 success_effects=1",
		client, paymentID, orderNo, created.RefundID, amount, created.Currency)
	return created
}

// refundRequireNoRegistration proves that a rejected request left no committed
// refund binding and no committed Mock terminal fact. Call counts are asserted
// separately from the v3 observer for dedicated zero-call generations; this
// helper never treats a persistent-row count as a Mock invocation count.
func refundRequireNoRegistration(t *testing.T, f refundFixture, client, paymentID, orderNo string) {
	t.Helper()
	if fact, ok := f.readRefundByOrderNo(t, client, orderNo); ok {
		t.Fatalf("refund integration: rejected order number was registered as %s", fact.id)
	}
	registered, effects := f.countRefundFacts(t, paymentID)
	totalMock, succeededMock := f.countMockRefundFacts(t, paymentID)
	if registered != 0 || effects != 0 || totalMock != 0 || succeededMock != 0 {
		t.Fatalf("refund integration: rejected request left persisted facts: registered=%d effects=%d mock=%d succeeded=%d",
			registered, effects, totalMock, succeededMock)
	}
}

func refundMockFactSame(got, want mockRefundDBFact) bool {
	return got.refundID == want.refundID &&
		got.paymentID == want.paymentID &&
		got.amount == want.amount &&
		got.currency == want.currency &&
		got.result == want.result &&
		got.decidedAt.Equal(want.decidedAt)
}

func refundRequireUniformError(t *testing.T, got, want refundHTTPError, label string) {
	t.Helper()
	if got.Code != want.Code || got.Message != want.Message {
		t.Fatalf("refund integration: %s responses differ", label)
	}
	if got.ExistingRefundOrderNo != nil || got.ExistingRefundResult != nil {
		t.Fatalf("refund integration: %s unexpectedly disclosed blocking details", label)
	}
}

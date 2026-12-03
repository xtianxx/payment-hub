//go:build integration

package tests

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"payment-hub/internal/payment"
	"payment-hub/internal/refund"
	"payment-hub/internal/testcontrol"
	"payment-hub/tests/harness"
)

// TestRefundConcurrency covers the dual-Hub registration races and the
// post-persisted-FAILED retry path. Every group keeps three independent
// evidence sources: the committed refund row, the committed Mock terminal row,
// and the v3 observer's generation-scoped initiation count. A Mock call is
// never inferred from a persistent row.
func TestRefundConcurrency(t *testing.T) {
	repoRoot := us1RepoRoot(t)
	runID := us1RunID(t)
	binary := us1BuildApplication(t, repoRoot)

	t.Run("same order same payment", func(t *testing.T) {
		testRefundConcurrentSameOrderSamePayment(t, repoRoot, runID, binary)
	})
	t.Run("same order different payments", func(t *testing.T) {
		testRefundConcurrentSameOrderDifferentPayments(t, repoRoot, runID, binary)
	})
	t.Run("different orders same payment", func(t *testing.T) {
		testRefundConcurrentDifferentOrdersSamePayment(t, repoRoot, runID, binary)
	})
	t.Run("persisted failure retry", func(t *testing.T) {
		testRefundPersistedFailureRetry(t, repoRoot, runID, binary)
	})
}

type refundConcurrentPost struct {
	label     string
	paymentID string
	orderNo   string
	amount    int64
	response  *http.Response
	body      []byte
	err       error
}

func refundStartConcurrentPost(posts chan<- refundConcurrentPost, ctx context.Context, label, addr, apiKey, paymentID, orderNo string, amount int64) {
	go func() {
		response, body, err := refundPost(ctx, addr, apiKey, paymentID, orderNo)
		posts <- refundConcurrentPost{
			label: label, paymentID: paymentID, orderNo: orderNo, amount: amount,
			response: response, body: body, err: err,
		}
	}()
}

func refundCollectConcurrentPosts(t *testing.T, posts <-chan refundConcurrentPost, want int) []refundConcurrentPost {
	t.Helper()
	collected := make([]refundConcurrentPost, 0, want)
	timer := time.NewTimer(2 * us1RequestBudget)
	defer timer.Stop()
	for len(collected) < want {
		select {
		case post := <-posts:
			if post.err != nil {
				t.Fatalf("refund concurrent %s POST failed: %v", post.label, post.err)
			}
			if post.response == nil || len(post.body) == 0 {
				t.Fatalf("refund concurrent %s POST returned no complete response", post.label)
			}
			collected = append(collected, post)
		case <-timer.C:
			t.Fatalf("refund concurrent POSTs did not complete: got %d want %d", len(collected), want)
		}
	}
	return collected
}

func refundSplitCreatedAndConflict(t *testing.T, posts []refundConcurrentPost) (refundConcurrentPost, refundConcurrentPost) {
	t.Helper()
	var created, conflict refundConcurrentPost
	createdCount := 0
	conflictCount := 0
	for _, post := range posts {
		switch post.response.StatusCode {
		case http.StatusCreated:
			created = post
			createdCount++
		case http.StatusConflict:
			conflict = post
			conflictCount++
		default:
			t.Fatalf("refund concurrent %s POST unexpected status %d", post.label, post.response.StatusCode)
		}
	}
	if createdCount != 1 || conflictCount != 1 {
		t.Fatalf("refund concurrent status set created=%d conflict=%d, want 1/1", createdCount, conflictCount)
	}
	return created, conflict
}

func refundRequireRaceCounts(t *testing.T, pair *refundV3HubPair, wantInitiation, wantVerification uint64) (harness.Counts, harness.Counts) {
	t.Helper()
	countsA := refundSealedCounts(t, pair.observerA, pair.runID, pair.epochA, 1)
	countsB := refundSealedCounts(t, pair.observerB, pair.runID, pair.epochB, 1)
	if countsA.Payment != 0 || countsB.Payment != 0 || countsA.Query != 0 || countsB.Query != 0 {
		t.Fatalf("refund race unexpectedly recorded payment/query observations: A=%+v B=%+v", countsA, countsB)
	}
	if countsA.RefundInitiation+countsB.RefundInitiation != wantInitiation {
		t.Fatalf("refund race initiation count: A=%d B=%d want total %d",
			countsA.RefundInitiation, countsB.RefundInitiation, wantInitiation)
	}
	if countsA.RefundVerification+countsB.RefundVerification != wantVerification {
		t.Fatalf("refund race verification count: A=%d B=%d want total %d",
			countsA.RefundVerification, countsB.RefundVerification, wantVerification)
	}
	return countsA, countsB
}

func refundRequireNoLeak(t *testing.T, body []byte, values ...string) {
	t.Helper()
	for _, value := range values {
		if value == "" {
			continue
		}
		if strings.Contains(string(body), value) {
			t.Fatal("refund error response disclosed a target payment identifier")
		}
	}
}

func testRefundConcurrentSameOrderSamePayment(t *testing.T, repoRoot, runID, binary string) {
	t.Helper()
	pair := refundStartDualV3Pair(t, repoRoot, runID, binary)
	f := pair.fixture
	paymentID := f.seedPayment(t, f.clientA, 1100, payment.ResultSucceeded)
	orderNo := refundUniqueOrderNo(t, "R-RACE-SAME")

	release, blockerPID := refundLockPaymentRow(t, f.pool, paymentID)
	ctx, cancel := context.WithTimeout(context.Background(), 2*us1RequestBudget)
	defer cancel()
	posts := make(chan refundConcurrentPost, 2)
	refundStartConcurrentPost(posts, ctx, "A", pair.addrA, us2APIKeyA, paymentID, orderNo, 1100)
	refundStartConcurrentPost(posts, ctx, "B", pair.addrB, us2APIKeyA, paymentID, orderNo, 1100)

	waiters, depth, elapsed := refundWaitBlockingChain(t, f.pool, 2, blockerPID)
	if waiters != 2 {
		t.Fatalf("refund same-order same-payment waiter count = %d, want 2", waiters)
	}
	t.Logf("refund same-order same-payment: observed %d independent PG waiters in blocking chain depth %d after %s", waiters, depth, elapsed)
	release()

	collected := refundCollectConcurrentPosts(t, posts, 2)
	var created, reused refundConcurrentPost
	createdCount := 0
	reusedCount := 0
	for _, post := range collected {
		switch post.response.StatusCode {
		case http.StatusCreated:
			created = post
			createdCount++
		case http.StatusOK:
			reused = post
			reusedCount++
		default:
			t.Fatalf("refund same-order same-payment %s status = %d, want 201/200", post.label, post.response.StatusCode)
		}
	}
	if createdCount != 1 || reusedCount != 1 {
		t.Fatalf("refund same-order same-payment status set created=%d reused=%d, want 1/1", createdCount, reusedCount)
	}

	createdRefund := refundRequireResponse(t, created.response, created.body, http.StatusCreated,
		"", paymentID, orderNo, 1100, "CNY", refund.ResultSucceeded)
	reusedRefund := refundRequireAllowedResponse(t, reused.response, reused.body, http.StatusOK,
		createdRefund.RefundID, paymentID, orderNo, 1100, "CNY", refund.ResultUnknown, refund.ResultSucceeded)
	if createdRefund.RefundID != reusedRefund.RefundID {
		t.Fatal("refund same-order same-payment reuse returned a different refund id")
	}

	// A bound order number changed to a payment owned by the real other
	// configured client and to an absent payment must be the same conflict
	// without leaking the target payment.
	otherPayment := f.seedPayment(t, f.clientB, 4400, payment.ResultSucceeded)
	absentPayment := payment.NewUUIDv4()
	conflictCtx, conflictCancel := context.WithTimeout(context.Background(), 2*us1RequestBudget)
	defer conflictCancel()
	resp, body, err := refundPost(conflictCtx, pair.addrB, us2APIKeyA, otherPayment, orderNo)
	if err != nil {
		t.Fatal("refund bound-order other-payment POST failed")
	}
	_, otherErr := refundRequireError(t, resp, body, http.StatusConflict, "REFUND_ORDER_NO_CONFLICT")
	refundRequireNoLeak(t, body, otherPayment)
	resp, body, err = refundPost(conflictCtx, pair.addrB, us2APIKeyA, absentPayment, orderNo)
	if err != nil {
		t.Fatal("refund bound-order absent-payment POST failed")
	}
	_, absentErr := refundRequireError(t, resp, body, http.StatusConflict, "REFUND_ORDER_NO_CONFLICT")
	refundRequireNoLeak(t, body, absentPayment)
	refundRequireUniformError(t, otherErr, absentErr, "bound order other-payment vs absent-payment")
	t.Logf("refund bound-order retarget: other-client payment and absent payment both returned REFUND_ORDER_NO_CONFLICT")

	bound, found := f.readRefundByOrderNo(t, f.clientA, orderNo)
	if !found || bound.id != createdRefund.RefundID || bound.paymentID != paymentID ||
		bound.result != string(refund.ResultSucceeded) {
		t.Fatal("refund bound-order conflict changed the original binding")
	}
	otherRegistered, otherEffects := f.countRefundFacts(t, otherPayment)
	if otherRegistered != 0 || otherEffects != 0 {
		t.Fatalf("refund bound-order conflict occupied the other payment: registered=%d effects=%d", otherRegistered, otherEffects)
	}
	registered, effects := f.countRefundFacts(t, paymentID)
	totalMock, succeededMock := f.countMockRefundFacts(t, paymentID)
	if registered != 1 || effects != 1 || totalMock != 1 || succeededMock != 1 {
		t.Fatalf("refund same-order same-payment facts: registered=%d effects=%d mock=%d succeeded=%d",
			registered, effects, totalMock, succeededMock)
	}

	pair.stop(t)
	countsA, countsB := refundRequireRaceCounts(t, pair, 1, 0)
	pair.closeWithCounts(t, countsA, countsB)
	t.Logf("refund same-order same-payment winner=%s reused=%s initiation_total=1 effect_total=1", created.label, reused.label)
}

func testRefundConcurrentSameOrderDifferentPayments(t *testing.T, repoRoot, runID, binary string) {
	t.Helper()
	pair := refundStartDualV3Pair(t, repoRoot, runID, binary)
	f := pair.fixture
	paymentOne := f.seedPayment(t, f.clientA, 1100, payment.ResultSucceeded)
	paymentTwo := f.seedPayment(t, f.clientA, 2200, payment.ResultSucceeded)
	candidatePayment := f.seedPayment(t, f.clientA, 3300, payment.ResultSucceeded)
	orderNo := refundUniqueOrderNo(t, "R-RACE-DIFF-PAY")

	release, blockerPID := refundBeginUncommittedCandidate(t, f.pool, f.clientA, orderNo, candidatePayment)
	ctx, cancel := context.WithTimeout(context.Background(), 2*us1RequestBudget)
	defer cancel()
	posts := make(chan refundConcurrentPost, 2)
	refundStartConcurrentPost(posts, ctx, "one", pair.addrA, us2APIKeyA, paymentOne, orderNo, 1100)
	refundStartConcurrentPost(posts, ctx, "two", pair.addrB, us2APIKeyA, paymentTwo, orderNo, 2200)

	waiters, depth, elapsed := refundWaitBlockingChain(t, f.pool, 2, blockerPID)
	if waiters != 2 {
		t.Fatalf("refund same-order different-payment waiter count = %d, want 2", waiters)
	}
	t.Logf("refund same-order different-payment: observed %d independent PG waiters in blocking chain depth %d after %s", waiters, depth, elapsed)
	release()

	collected := refundCollectConcurrentPosts(t, posts, 2)
	created, conflict := refundSplitCreatedAndConflict(t, collected)
	winningRefund := refundRequireResponse(t, created.response, created.body, http.StatusCreated,
		"", created.paymentID, orderNo, created.amount, "CNY", refund.ResultSucceeded)
	refundRequireError(t, conflict.response, conflict.body, http.StatusConflict, "REFUND_ORDER_NO_CONFLICT")

	winnerRegistered, winnerEffects := f.countRefundFacts(t, created.paymentID)
	winnerMock, winnerSucceeded := f.countMockRefundFacts(t, created.paymentID)
	if winnerRegistered != 1 || winnerEffects != 1 || winnerMock != 1 || winnerSucceeded != 1 {
		t.Fatalf("refund same-order different-payment winner facts: registered=%d effects=%d mock=%d succeeded=%d",
			winnerRegistered, winnerEffects, winnerMock, winnerSucceeded)
	}
	loserRegistered, loserEffects := f.countRefundFacts(t, conflict.paymentID)
	loserMock, loserSucceeded := f.countMockRefundFacts(t, conflict.paymentID)
	if loserRegistered != 0 || loserEffects != 0 || loserMock != 0 || loserSucceeded != 0 {
		t.Fatalf("refund order-number loser occupied its payment: registered=%d effects=%d mock=%d succeeded=%d",
			loserRegistered, loserEffects, loserMock, loserSucceeded)
	}
	candidateRegistered, candidateEffects := f.countRefundFacts(t, candidatePayment)
	if candidateRegistered != 0 || candidateEffects != 0 {
		t.Fatalf("refund candidate fixture leaked facts: registered=%d effects=%d", candidateRegistered, candidateEffects)
	}
	bound, found := f.readRefundByOrderNo(t, f.clientA, orderNo)
	if !found || bound.id != winningRefund.RefundID || bound.paymentID != created.paymentID {
		t.Fatal("refund order-number winner binding mismatch")
	}

	pair.stop(t)
	countsA, countsB := refundRequireRaceCounts(t, pair, 1, 0)
	pair.closeWithCounts(t, countsA, countsB)
	t.Logf("refund same-order different-payment winner=%s loser=%s initiation_total=1 effect_total=1 loser_occupied=0",
		created.label, conflict.label)
}

func testRefundConcurrentDifferentOrdersSamePayment(t *testing.T, repoRoot, runID, binary string) {
	t.Helper()
	pair := refundStartDualV3Pair(t, repoRoot, runID, binary)
	f := pair.fixture
	paymentID := f.seedPayment(t, f.clientA, 3300, payment.ResultSucceeded)
	orderOne := refundUniqueOrderNo(t, "R-RACE-ORDER-ONE")
	orderTwo := refundUniqueOrderNo(t, "R-RACE-ORDER-TWO")

	release, blockerPID := refundLockPaymentRow(t, f.pool, paymentID)
	ctx, cancel := context.WithTimeout(context.Background(), 2*us1RequestBudget)
	defer cancel()
	posts := make(chan refundConcurrentPost, 2)
	refundStartConcurrentPost(posts, ctx, "one", pair.addrA, us2APIKeyA, paymentID, orderOne, 3300)
	refundStartConcurrentPost(posts, ctx, "two", pair.addrB, us2APIKeyA, paymentID, orderTwo, 3300)

	waiters, depth, elapsed := refundWaitBlockingChain(t, f.pool, 2, blockerPID)
	if waiters != 2 {
		t.Fatalf("refund different-order same-payment waiter count = %d, want 2", waiters)
	}
	t.Logf("refund different-order same-payment: observed %d independent PG waiters in blocking chain depth %d after %s", waiters, depth, elapsed)
	release()

	collected := refundCollectConcurrentPosts(t, posts, 2)
	created, blocked := refundSplitCreatedAndConflict(t, collected)
	winningRefund := refundRequireResponse(t, created.response, created.body, http.StatusCreated,
		"", paymentID, created.orderNo, 3300, "CNY", refund.ResultSucceeded)
	refundRequireBlocked(t, blocked.response, blocked.body, http.StatusConflict,
		created.orderNo, refund.ResultUnknown, refund.ResultSucceeded)

	if fact, found := f.readRefundByOrderNo(t, f.clientA, blocked.orderNo); found {
		t.Fatalf("refund blocked loser order number was occupied as %s", fact.id)
	}
	bound, found := f.readRefundByOrderNo(t, f.clientA, created.orderNo)
	if !found || bound.id != winningRefund.RefundID || bound.paymentID != paymentID {
		t.Fatal("refund blocked winner binding mismatch")
	}
	registered, effects := f.countRefundFacts(t, paymentID)
	totalMock, succeededMock := f.countMockRefundFacts(t, paymentID)
	if registered != 1 || effects != 1 || totalMock != 1 || succeededMock != 1 {
		t.Fatalf("refund different-order same-payment facts: registered=%d effects=%d mock=%d succeeded=%d",
			registered, effects, totalMock, succeededMock)
	}

	pair.stop(t)
	countsA, countsB := refundRequireRaceCounts(t, pair, 1, 0)
	pair.closeWithCounts(t, countsA, countsB)
	t.Logf("refund different-order same-payment winner=%s blocked=%s initiation_total=1 effect_total=1 blocked_occupied=0",
		created.label, blocked.label)
}

func testRefundPersistedFailureRetry(t *testing.T, repoRoot, runID, binary string) {
	t.Helper()
	pair := refundStartDualV3Pair(t, repoRoot, runID, binary)
	f := pair.fixture
	paymentID := f.seedPayment(t, f.clientA, 5500, payment.ResultSucceeded)
	firstOrder := refundUniqueOrderNo(t, "R-FAIL-RETRY-ONE")
	rejectedOrder := refundUniqueOrderNo(t, "R-FAIL-RETRY-TWO")
	blockedOrder := refundUniqueOrderNo(t, "R-FAIL-RETRY-THREE")

	hold, err := pair.observerA.HoldRefundInitiation(1)
	if err != nil {
		t.Fatal("refund failure retry hold arm failed")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*us1RequestBudget)
	defer cancel()
	firstPosts := make(chan refundConcurrentPost, 1)
	refundStartConcurrentPost(firstPosts, ctx, "first", pair.addrA, us2APIKeyA, paymentID, firstOrder, 5500)
	binding, err := hold.Wait(ctx)
	if err != nil {
		t.Fatal("refund failure retry hold wait failed")
	}
	if binding.RunID != runID || binding.Epoch != pair.epochA || binding.Generation != 1 ||
		binding.RefundID == "" || payment.ValidateUUIDv4(binding.RefundID) != nil {
		t.Fatal("refund failure retry hold binding mismatch")
	}
	select {
	case got := <-firstPosts:
		t.Fatalf("refund failure retry POST completed while its initiation was held (err=%v)", got.err)
	default:
	}

	// While the first registration is committed UNKNOWN and its only Mock
	// initiation is held by the refund result-control seam, a different order
	// number is blocked without occupying that number or reaching Mock. This
	// is not a US3 late-request or commit-receipt fault scenario.
	ctx2, cancel2 := context.WithTimeout(context.Background(), 2*us1RequestBudget)
	blockedResp, blockedBody, blockedErr := refundPost(ctx2, pair.addrB, us2APIKeyA, paymentID, rejectedOrder)
	cancel2()
	if blockedErr != nil {
		t.Fatal("refund pre-failure blocked POST failed")
	}
	refundRequireBlocked(t, blockedResp, blockedBody, http.StatusConflict, firstOrder, refund.ResultUnknown)
	if fact, found := f.readRefundByOrderNo(t, f.clientA, rejectedOrder); found {
		t.Fatalf("refund pre-failure rejected order was occupied as %s", fact.id)
	}
	preFailureFact, found := f.readRefund(t, binding.RefundID)
	if !found || preFailureFact.result != string(refund.ResultUnknown) || preFailureFact.confirmedAt != nil {
		t.Fatal("refund pre-failure registration was not durably UNKNOWN")
	}
	registered, effects := f.countRefundFacts(t, paymentID)
	totalMock, succeededMock := f.countMockRefundFacts(t, paymentID)
	if registered != 1 || effects != 0 || totalMock != 0 || succeededMock != 0 {
		t.Fatalf("refund pre-failure facts: registered=%d effects=%d mock=%d succeeded=%d",
			registered, effects, totalMock, succeededMock)
	}

	if err := hold.Release(testcontrol.DirectiveFailed); err != nil {
		t.Fatal("refund failure retry hold release failed")
	}
	firstCollected := refundCollectConcurrentPosts(t, firstPosts, 1)
	firstPost := firstCollected[0]
	failedRefund := refundRequireResponse(t, firstPost.response, firstPost.body, http.StatusCreated,
		binding.RefundID, paymentID, firstOrder, 5500, "CNY", refund.ResultFailed)
	if failedRefund.RefundID != binding.RefundID {
		t.Fatal("refund persisted failure changed the original refund id")
	}
	failedFact, found := f.readRefund(t, failedRefund.RefundID)
	if !found || failedFact.result != string(refund.ResultFailed) || failedFact.confirmedAt == nil {
		t.Fatal("refund persisted failure was not durably confirmed")
	}
	failedMock, found := f.readMockRefundFact(t, failedRefund.RefundID)
	if !found || failedMock.result != string(refund.ResultFailed) {
		t.Fatal("refund persisted failure lacks its Mock terminal fact")
	}
	registered, effects = f.countRefundFacts(t, paymentID)
	totalMock, succeededMock = f.countMockRefundFacts(t, paymentID)
	if registered != 1 || effects != 0 || totalMock != 1 || succeededMock != 0 {
		t.Fatalf("refund persisted failure facts: registered=%d effects=%d mock=%d succeeded=%d",
			registered, effects, totalMock, succeededMock)
	}

	// Seal the hold generation before the recovery Hub performs the new success.
	us1StopProcess(t, pair.processA)
	refundRequireSealedCounts(t, pair.observerA, pair.runID, pair.epochA, 1, harness.Counts{RefundInitiation: 1})

	ctx3, cancel3 := context.WithTimeout(context.Background(), 2*us1RequestBudget)
	defer cancel3()
	getResp, getBody, getErr := refundGet(ctx3, pair.addrB, us2APIKeyA, firstOrder)
	if getErr != nil {
		t.Fatal("refund persisted failure GET failed")
	}
	getRefund := refundRequireResponse(t, getResp, getBody, http.StatusOK,
		failedRefund.RefundID, paymentID, firstOrder, 5500, "CNY", refund.ResultFailed)
	refundRequireSame(t, getRefund, failedRefund)

	replayResp, replayBody, replayErr := refundPost(ctx3, pair.addrB, us2APIKeyA, paymentID, firstOrder)
	if replayErr != nil {
		t.Fatal("refund persisted failure same-order replay failed")
	}
	replayRefund := refundRequireResponse(t, replayResp, replayBody, http.StatusOK,
		failedRefund.RefundID, paymentID, firstOrder, 5500, "CNY", refund.ResultFailed)
	refundRequireSame(t, replayRefund, failedRefund)

	// The previously unregistered blocked order number is reusable only after
	// the FAILED result is durably persisted. The new success owns a distinct
	// refund id and effect.
	newResp, newBody, newErr := refundPost(ctx3, pair.addrB, us2APIKeyA, paymentID, rejectedOrder)
	if newErr != nil {
		t.Fatal("refund post-failure new-order POST failed")
	}
	newRefund := refundRequireResponse(t, newResp, newBody, http.StatusCreated,
		"", paymentID, rejectedOrder, 5500, "CNY", refund.ResultSucceeded)
	if newRefund.RefundID == failedRefund.RefundID {
		t.Fatal("refund post-failure new order reused the failed refund id")
	}
	registered, effects = f.countRefundFacts(t, paymentID)
	totalMock, succeededMock = f.countMockRefundFacts(t, paymentID)
	if registered != 2 || effects != 1 || totalMock != 2 || succeededMock != 1 {
		t.Fatalf("refund post-failure facts: registered=%d effects=%d mock=%d succeeded=%d",
			registered, effects, totalMock, succeededMock)
	}
	newFact, found := f.readRefund(t, newRefund.RefundID)
	if !found || newFact.result != string(refund.ResultSucceeded) || newFact.confirmedAt == nil {
		t.Fatal("refund post-failure new refund was not durably confirmed")
	}

	// The original failure remains queryable after the new success.
	getAfterNewResp, getAfterNewBody, getAfterNewErr := refundGet(ctx3, pair.addrB, us2APIKeyA, firstOrder)
	if getAfterNewErr != nil {
		t.Fatal("refund original failure GET after new success failed")
	}
	failureAfterNew := refundRequireResponse(t, getAfterNewResp, getAfterNewBody, http.StatusOK,
		failedRefund.RefundID, paymentID, firstOrder, 5500, "CNY", refund.ResultFailed)
	refundRequireSame(t, failureAfterNew, failedRefund)

	// The successful new refund now blocks another new order number.
	ctx4, cancel4 := context.WithTimeout(context.Background(), 2*us1RequestBudget)
	blockedAgainResp, blockedAgainBody, blockedAgainErr := refundPost(ctx4, pair.addrB, us2APIKeyA, paymentID, blockedOrder)
	cancel4()
	if blockedAgainErr != nil {
		t.Fatal("refund post-success blocked POST failed")
	}
	refundRequireBlocked(t, blockedAgainResp, blockedAgainBody, http.StatusConflict, rejectedOrder, refund.ResultSucceeded)
	if fact, found := f.readRefundByOrderNo(t, f.clientA, blockedOrder); found {
		t.Fatalf("refund post-success blocked order was occupied as %s", fact.id)
	}

	us1StopProcess(t, pair.processB)
	countsA := refundSealedCounts(t, pair.observerA, pair.runID, pair.epochA, 1)
	countsB := refundSealedCounts(t, pair.observerB, pair.runID, pair.epochB, 1)
	if countsA.RefundInitiation != 1 || countsA.RefundVerification != 0 ||
		countsB.RefundInitiation != 1 || countsB.RefundVerification != 0 {
		t.Fatalf("refund failure retry observer counts: A=%+v B=%+v", countsA, countsB)
	}
	pair.closeWithCounts(t, countsA, countsB)
	t.Logf("refund persisted failure retry: failed=%s new=%s initiation_total=2 effect_total=1 replay_initiation=0 blocked_occupied=0",
		failedRefund.RefundID, newRefund.RefundID)
}

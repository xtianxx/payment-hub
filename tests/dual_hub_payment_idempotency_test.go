//go:build integration

package tests

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"payment-hub/internal/payment"
	"payment-hub/tests/harness"
)

// TestDualHubPaymentIdempotencyIntegration runs two complete Hub binaries at
// the same time against one isolated database, one client, and one payment
// intent. Both instances receive one real POST with identical parameters.
//
// The test first parks both registration INSERTs behind one uncommitted
// candidate row and observes two PG lock waiters from two distinct backends.
// Releasing the candidate then lets both requests decide the conflict at the
// same table key: exactly one inserts and performs the single production Mock
// Payment entry, while the other reuses the committed order. Each Hub owns an
// independent observer, so the final per-instance counts distinguish the one
// real payment call from the reused request instead of inferring the call from
// the mock_transactions row count alone.
func TestDualHubPaymentIdempotencyIntegration(t *testing.T) {
	const amount int64 = 100
	const currency = "CNY"

	repoRoot := us1RepoRoot(t)
	runID := us1RunID(t)
	dsn := us1TestDatabaseURL(t)
	binary := us1BuildApplication(t, repoRoot)

	clientID := us1UniqueClientID(t)
	businessOrderNo := us1UniqueBusinessOrderNo(t)
	pool := us1OpenPool(t)
	t.Cleanup(func() { us1CleanupBusiness(t, pool, clientID, businessOrderNo) })
	if orders, mocks, handling := us1CountBusinessRows(t, pool, clientID); orders != 0 || mocks != 0 || handling != 0 {
		t.Fatalf("dual-hub initial client rows are not empty: orders=%d mock=%d handling=%d", orders, mocks, handling)
	}

	epochA := us1Epoch(t)
	epochB := us1Epoch(t)
	if epochA == epochB {
		t.Fatal("dual-hub observer epochs are not distinct")
	}
	artifactsA := dualHubBeginInstanceArtifacts(t, repoRoot, runID, "a", epochA)
	artifactsB := dualHubBeginInstanceArtifacts(t, repoRoot, runID, "b", epochB)

	// One Observer can Expect two generations, but sharing one socket/epoch
	// would erase the per-instance attribution needed to prove that the reused
	// request never entered the production Mock Payment entry. Two observers
	// keep each process's call count independent. No payment-entry hold is
	// armed: the uncommitted candidate is the overlap barrier, and an armed
	// hold that never binds would make that observer uncertain at seal time.
	socketA := us1ObserverSocket(t)
	socketB := us1ObserverSocket(t)
	observerA := us1StartObserver(t, runID, epochA, socketA)
	observerB := us1StartObserver(t, runID, epochB, socketB)
	if err := observerA.Expect(1); err != nil {
		t.Fatal("dual-hub observer A expect failed")
	}
	if err := observerB.Expect(1); err != nil {
		t.Fatal("dual-hub observer B expect failed")
	}

	processA, addrA := us2StartGeneration(t, artifactsA, binary, repoRoot, dsn, clientID, us2APIKeyA, socketA, runID, epochA, 1)
	processB, addrB := us2StartGeneration(t, artifactsB, binary, repoRoot, dsn, clientID, us2APIKeyA, socketB, runID, epochB, 1)
	if addrA == addrB {
		t.Fatal("dual-hub instances share an HTTP address")
	}

	lockCtx, cancelLock := context.WithTimeout(context.Background(), 2*us1RequestBudget)
	tx, err := pool.Begin(lockCtx)
	if err != nil {
		cancelLock()
		t.Fatalf("dual-hub candidate transaction failed (%s)", us1SQLState(err))
	}
	var releaseOnce sync.Once
	releaseCandidate := func() {
		releaseOnce.Do(func() {
			rollbackCtx, rollbackCancel := context.WithTimeout(context.Background(), us1CleanupBudget)
			defer rollbackCancel()
			us2RequireRollback(t, tx.Rollback(rollbackCtx), "dual-hub candidate")
			cancelLock()
		})
	}
	t.Cleanup(releaseCandidate)

	var blockerPID int
	if err := tx.QueryRow(lockCtx, "SELECT pg_backend_pid()").Scan(&blockerPID); err != nil {
		us2RequireRollback(t, tx.Rollback(lockCtx), "dual-hub candidate pid")
		cancelLock()
		t.Fatalf("dual-hub candidate pid read failed (%s)", us1SQLState(err))
	}
	candidateID := payment.NewUUIDv4()
	us2CandidateInsert(t, lockCtx, tx, candidateID, clientID, businessOrderNo, amount)

	type postResult struct {
		name      string
		artifacts *harness.Artifacts
		response  *http.Response
		body      []byte
		err       error
	}
	posts := make(chan postResult, 2)
	postCtx, cancelPosts := context.WithTimeout(context.Background(), 2*us1RequestBudget)
	defer cancelPosts()
	startPost := func(name string, artifacts *harness.Artifacts, addr string) {
		go func() {
			response, body, err := us2PostIntent(postCtx, addr, us2APIKeyA, businessOrderNo, amount, currency)
			posts <- postResult{name: name, artifacts: artifacts, response: response, body: body, err: err}
		}()
	}
	startPost("A", artifactsA, addrA)
	startPost("B", artifactsB, addrB)

	waiterCount, waiterElapsed := us2WaitLockWaiters(t, pool, 2, blockerPID)
	if waiterCount != 2 {
		t.Fatalf("dual-hub PG waiter count mismatch: got %d want 2", waiterCount)
	}
	us2RecordBarrierBudget(t, artifactsA, 1, us1BarrierBudget, waiterElapsed)
	us2RecordBarrierBudget(t, artifactsB, 1, us1BarrierBudget, waiterElapsed)
	t.Logf("dual-hub observed %d PG lock waiters blocked by the uncommitted candidate after %s; no POST had completed", waiterCount, waiterElapsed)

	// Both requests must still be in flight when the two waiters are observed;
	// otherwise a response could not be attributed to the candidate barrier.
	select {
	case post := <-posts:
		t.Fatalf("dual-hub %s POST completed before the candidate release", post.name)
	default:
	}

	releaseCandidate()

	collected := make([]postResult, 0, 2)
	completionTimer := time.NewTimer(2 * us1RequestBudget)
	defer completionTimer.Stop()
	for len(collected) < 2 {
		select {
		case post := <-posts:
			collected = append(collected, post)
		case <-completionTimer.C:
			t.Fatal("dual-hub POSTs did not complete after the candidate release")
		}
	}

	type observedPost struct {
		name      string
		artifacts *harness.Artifacts
		response  *http.Response
		body      []byte
		payment   us1Payment
	}
	observed := make([]observedPost, 0, 2)
	for _, post := range collected {
		if post.err != nil {
			t.Fatalf("dual-hub %s POST failed", post.name)
		}
		if post.response == nil || len(post.body) == 0 {
			t.Fatalf("dual-hub %s POST returned no complete response", post.name)
		}
		envelope := us1ParseEnvelope(t, post.body)
		if envelope.Payment == nil || envelope.Error != nil {
			t.Fatalf("dual-hub %s POST response envelope mismatch", post.name)
		}
		observed = append(observed, observedPost{
			name:      post.name,
			artifacts: post.artifacts,
			response:  post.response,
			body:      post.body,
			payment:   *envelope.Payment,
		})
	}

	var winner, loser *observedPost
	for index := range observed {
		post := &observed[index]
		switch post.response.StatusCode {
		case http.StatusCreated:
			if winner != nil {
				t.Fatal("dual-hub more than one POST created the payment")
			}
			if payment.Result(post.payment.Result) != payment.ResultSucceeded {
				t.Fatalf("dual-hub %s created result mismatch: %s", post.name, post.payment.Result)
			}
			winner = post
		case http.StatusOK:
			if loser != nil {
				t.Fatal("dual-hub more than one POST reused the payment")
			}
			result := payment.Result(post.payment.Result)
			if result != payment.ResultSucceeded && result != payment.ResultUnknown {
				t.Fatalf("dual-hub %s reused result is invalid: %s", post.name, post.payment.Result)
			}
			loser = post
		default:
			t.Fatalf("dual-hub %s POST unexpected status %d", post.name, post.response.StatusCode)
		}
	}
	if winner == nil || loser == nil {
		t.Fatal("dual-hub POST status set is not one created and one reused")
	}
	paymentID := winner.payment.PaymentID
	if paymentID == "" || payment.ValidateUUIDv4(paymentID) != nil {
		t.Fatal("dual-hub created payment id is invalid")
	}
	if loser.payment.PaymentID != paymentID {
		t.Fatal("dual-hub reuse returned a different payment id")
	}
	if paymentID == candidateID {
		t.Fatal("dual-hub committed the uncommitted candidate row")
	}

	createdPayment, createdRequestID := us2RequirePaymentResponse(t, winner.response, winner.body, http.StatusCreated, paymentID, businessOrderNo, amount, currency, payment.ResultSucceeded, us2IssuesNone)
	us1RequireSamePayment(t, createdPayment, winner.payment)
	reusedResult := payment.Result(loser.payment.Result)
	reusedPayment, reusedRequestID := us2RequirePaymentResponse(t, loser.response, loser.body, http.StatusOK, paymentID, businessOrderNo, amount, currency, reusedResult, us2IssuesOptionalUnconfirmed)
	us1RequireSamePayment(t, reusedPayment, loser.payment)
	us2RecordHTTP(t, winner.artifacts, nil, 1, winner.response.StatusCode, createdRequestID, paymentID, string(createdPayment.Result))
	us2RecordHTTP(t, loser.artifacts, nil, 1, loser.response.StatusCode, reusedRequestID, paymentID, string(reusedPayment.Result))
	requestIDs := []string{createdRequestID, reusedRequestID}
	t.Logf("dual-hub POSTs: %s=201/%s %s=200/%s payment_id=%s", winner.name, createdPayment.Result, loser.name, reusedPayment.Result, paymentID)

	order := us2WaitOrderConfirmed(t, pool, clientID, businessOrderNo)
	if order.ID != paymentID {
		t.Fatal("dual-hub confirmed order id does not match the POST payment id")
	}
	us1RequireOrderState(t, order, clientID, businessOrderNo, paymentID, amount, currency, payment.ResultSucceeded)
	storedOrder, storedMock := us2VerifyStoredFacts(t, pool, artifactsA, nil, 1, clientID, businessOrderNo, paymentID, amount, payment.ResultSucceeded)
	if storedOrder.MockTransactionID != storedMock.ID {
		t.Fatal("dual-hub order does not reference the stored mock transaction")
	}
	us2VerifyStoredFacts(t, pool, artifactsB, nil, 1, clientID, businessOrderNo, paymentID, amount, payment.ResultSucceeded)
	t.Logf("dual-hub stored effects: orders=1 mock=1 handling=1 order_id=%s mock_id=%s", storedOrder.ID, storedMock.ID)

	type instance struct {
		name      string
		addr      string
		artifacts *harness.Artifacts
	}
	instances := []instance{
		{name: "A", addr: addrA, artifacts: artifactsA},
		{name: "B", addr: addrB, artifacts: artifactsB},
	}
	for _, inst := range instances {
		got, requestID, status := dualHubRequireGet(t, inst.addr, paymentID, businessOrderNo, amount, currency, true)
		us1RequireSamePayment(t, got, createdPayment)
		us2RecordHTTP(t, inst.artifacts, nil, 1, status, requestID, paymentID, string(got.Result))
		requestIDs = append(requestIDs, requestID)

		got, requestID, status = dualHubRequireGet(t, inst.addr, paymentID, businessOrderNo, amount, currency, false)
		us1RequireSamePayment(t, got, createdPayment)
		us2RecordHTTP(t, inst.artifacts, nil, 1, status, requestID, paymentID, string(got.Result))
		requestIDs = append(requestIDs, requestID)
	}
	us2RequireUniqueRequestIDs(t, requestIDs...)

	us1StopProcess(t, processA)
	us1StopProcess(t, processB)

	wantAPayment, wantBPayment := uint64(0), uint64(0)
	switch winner.artifacts {
	case artifactsA:
		wantAPayment = 1
	case artifactsB:
		wantBPayment = 1
	default:
		t.Fatal("dual-hub winner artifact identity is invalid")
	}
	countsA := dualHubRequireObserverCounts(t, "A", observerA, wantAPayment)
	countsB := dualHubRequireObserverCounts(t, "B", observerB, wantBPayment)
	if countsA.Query != 0 || countsB.Query != 0 {
		t.Fatalf("dual-hub observer query counts mismatch: A=%d B=%d", countsA.Query, countsB.Query)
	}
	if countsA.Payment+countsB.Payment != 1 {
		t.Fatalf("dual-hub production Mock Payment entry was not called exactly once: A=%d B=%d", countsA.Payment, countsB.Payment)
	}
	t.Logf("dual-hub production Mock Payment entries: A=%d B=%d total=%d winner=%s", countsA.Payment, countsB.Payment, countsA.Payment+countsB.Payment, winner.name)

	if err := artifactsA.RecordObserver(observerA); err != nil {
		t.Fatal("dual-hub observer A artifact record failed")
	}
	if err := artifactsB.RecordObserver(observerB); err != nil {
		t.Fatal("dual-hub observer B artifact record failed")
	}
	us1CloseObserver(t, observerA)
	us1CloseObserver(t, observerB)
	dualHubRequireFinalSnapshot(t, "A", observerA, runID, epochA, countsA)
	dualHubRequireFinalSnapshot(t, "B", observerB, runID, epochB, countsB)

	us2FinishArtifacts(t, artifactsA)
	us2FinishArtifacts(t, artifactsB)
}

// dualHubBeginInstanceArtifacts gives each Hub its own artifact tree so both
// observers can be recorded without violating the harness one-observer-per-tree
// contract. The epoch makes repeated runs with the same run ID independent.
func dualHubBeginInstanceArtifacts(t *testing.T, repoRoot, runID, instance, epoch string) *harness.Artifacts {
	t.Helper()
	rootBase := os.Getenv(us1ArtifactRootEnv)
	if rootBase == "" {
		t.Fatalf("dual-hub artifact root configuration %s is required", us1ArtifactRootEnv)
	}
	if err := us1ValidateArtifactRoot(rootBase); err != nil {
		t.Fatal("dual-hub artifact root is unsafe")
	}
	root := filepath.Join(rootBase, runID, "scenarios", "dual_hub", "payment_idempotency-"+instance+"-"+epoch)
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal("dual-hub instance artifact root creation failed")
	}
	if err := us1ValidateArtifactRoot(root); err != nil {
		t.Fatal("dual-hub instance artifact root is unsafe")
	}
	artifacts, err := harness.BeginArtifacts(harness.ArtifactConfig{
		Root:       root,
		SourceRoot: repoRoot,
		RunID:      runID,
	})
	if err != nil {
		t.Fatal("dual-hub instance artifacts begin failed")
	}
	state := us2RegisterScenarioState(artifacts, "dual_hub_payment_idempotency_"+instance)
	t.Cleanup(func() { _ = state.finishFailure(t) })
	return artifacts
}

func dualHubRequireGet(t *testing.T, addr, paymentID, businessOrderNo string, amount int64, currency string, byID bool) (us1Payment, string, int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), us1RequestBudget)
	defer cancel()
	var response *http.Response
	var body []byte
	var err error
	if byID {
		response, body, err = us1GetByID(ctx, addr, us2APIKeyA, paymentID)
	} else {
		response, body, err = us1GetByBusinessOrderNo(ctx, addr, us2APIKeyA, businessOrderNo)
	}
	if err != nil {
		t.Fatal("dual-hub final GET failed")
	}
	got, requestID := us2RequirePaymentResponse(t, response, body, http.StatusOK, paymentID, businessOrderNo, amount, currency, payment.ResultSucceeded, us2IssuesNone)
	return got, requestID, response.StatusCode
}

func dualHubRequireObserverCounts(t *testing.T, name string, observer *harness.Observer, wantPayment uint64) harness.Counts {
	t.Helper()
	counts, err := observer.Snapshot()
	if err != nil {
		t.Fatalf("dual-hub observer %s snapshot failed", name)
	}
	if counts.Payment != wantPayment {
		t.Fatalf("dual-hub observer %s Payment count mismatch: got %d want %d", name, counts.Payment, wantPayment)
	}
	return counts
}

func dualHubRequireFinalSnapshot(t *testing.T, name string, observer *harness.Observer, runID, epoch string, want harness.Counts) {
	t.Helper()
	final, ok := observer.FinalSnapshot()
	if !ok || !final.Trusted {
		t.Fatalf("dual-hub observer %s final snapshot is not trusted", name)
	}
	if final.RunID != runID || final.Epoch != epoch {
		t.Fatalf("dual-hub observer %s final identity mismatch", name)
	}
	if final.Counts != want {
		t.Fatalf("dual-hub observer %s final counts mismatch: got %+v want %+v", name, final.Counts, want)
	}
	if len(final.Receipts) != 1 || final.Receipts[0].Generation != 1 ||
		final.Receipts[0].RunID != runID || final.Receipts[0].Epoch != epoch {
		t.Fatalf("dual-hub observer %s final receipt mismatch", name)
	}
}

//go:build integration

package tests

import (
	"context"
	"net/http"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"payment-hub/internal/payment"
	"payment-hub/internal/postgres"
	"payment-hub/internal/testcontrol"
	"payment-hub/tests/harness"
)

const us2RetryBeforeReleaseScenario = "retry_before_release"

// us2RetryHoldBudget mirrors postgres.RegistrationBudget: the first request
// keeps spending its own registration budget while this test holds it at the
// committed REGISTERED point. If the window grows past that budget the first
// request can no longer return 201, so fail with the measured duration instead
// of letting it surface later as a status mismatch.
const us2RetryHoldBudget = postgres.RegistrationBudget

// us2BeginRetryBeforeReleaseArtifacts keeps this additional proof in the same
// per-run artifact tree without adding a ninth scenario to the fixed us2
// report contract: it never calls us2ReportRecord, so its result is visible
// only through the top-level test result and its own artifact directory.
func us2BeginRetryBeforeReleaseArtifacts(t *testing.T, repoRoot, runID string) *harness.Artifacts {
	t.Helper()
	collector := us2ReportInit(t, runID)
	root := us2ScenarioRoot(collector.root, collector.runID, us2RetryBeforeReleaseScenario)
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal("US2 retry-before-release artifact root creation failed")
	}
	if err := us1ValidateArtifactRoot(root); err != nil {
		t.Fatal("US2 retry-before-release artifact root is unsafe")
	}
	artifacts, err := harness.BeginArtifacts(harness.ArtifactConfig{
		Root:       root,
		SourceRoot: repoRoot,
		RunID:      runID,
	})
	if err != nil {
		t.Fatal("US2 retry-before-release artifacts begin failed")
	}
	state := us2RegisterScenarioState(artifacts, us2RetryBeforeReleaseScenario)
	t.Cleanup(func() { _ = state.finishFailure(t) })
	return artifacts
}

func us2RequireCompleteResponseBody(t *testing.T, response *http.Response, body []byte) {
	t.Helper()
	if response == nil {
		t.Fatal("US2 retry-before-release response is nil")
	}
	if len(body) == 0 {
		t.Fatal("US2 retry-before-release response body is empty")
	}
	if response.ContentLength >= 0 && int64(len(body)) != response.ContentLength {
		t.Fatalf("US2 retry-before-release response body was not fully read: got %d want %d", len(body), response.ContentLength)
	}
}

// us2RetryBeforeReleaseSnapshot reads the order row and the client-scoped row
// counts in one round trip. The midflight checks run while the first request is
// parked inside its own registration budget, so the hold window must stay as
// small as a single query.
func us2RetryBeforeReleaseSnapshot(t *testing.T, pool *pgxpool.Pool, clientID, businessOrderNo string) (us1OrderState, int, int, int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), us1RequestBudget)
	defer cancel()
	var state us1OrderState
	var confirmedAt pgtype.Timestamptz
	var orders, mocks, handling int
	err := pool.QueryRow(ctx, `
		SELECT o.id::text, o.client_id, o.business_order_no, o.amount, o.currency, o.result,
		       COALESCE(o.mock_transaction_id::text, ''), o.registered_at, o.confirmed_at,
		       (SELECT count(*) FROM payment_orders p WHERE p.client_id = o.client_id),
		       (SELECT count(*) FROM mock_transactions m
		          WHERE m.platform_reference_id IN (
		            SELECT p.id FROM payment_orders p WHERE p.client_id = o.client_id)),
		       (SELECT count(*) FROM result_handling_records r
		          WHERE r.payment_order_id IN (
		            SELECT p.id FROM payment_orders p WHERE p.client_id = o.client_id))
		FROM payment_orders o
		WHERE o.client_id = $1 AND o.business_order_no = $2
	`, clientID, businessOrderNo).Scan(
		&state.ID, &state.ClientID, &state.BusinessOrderNo, &state.Amount,
		&state.Currency, &state.Result, &state.MockTransactionID,
		&state.RegisteredAt, &confirmedAt, &orders, &mocks, &handling,
	)
	if err != nil {
		t.Fatalf("US2 retry-before-release snapshot failed (%s)", us1SQLState(err))
	}
	if confirmedAt.Valid {
		value := confirmedAt.Time.UTC()
		state.ConfirmedAt = &value
	}
	return state, orders, mocks, handling
}

// us2RunRetryBeforeRelease proves the ordering that the k6 same-intent audit
// cannot observe directly: while the first request is held at REGISTERED after
// its UNKNOWN registration committed, a same-intent retry is fully received
// and validated as 200 UNKNOWN before the barrier is released. Only then may
// the first request perform its one real Mock payment and return 201.
func us2RunRetryBeforeRelease(t *testing.T, pool *pgxpool.Pool, repoRoot, dsn, runID, binary string) {
	t.Helper()
	const amount int64 = 100
	const currency = "CNY"

	clientID := us1UniqueClientID(t)
	businessOrderNo := us1UniqueBusinessOrderNo(t)
	t.Cleanup(func() { us1CleanupBusiness(t, pool, clientID, businessOrderNo) })
	if orders, mocks, handling := us1CountBusinessRows(t, pool, clientID); orders != 0 || mocks != 0 || handling != 0 {
		t.Fatalf("US2 retry-before-release initial client rows are not empty: orders=%d mock=%d handling=%d", orders, mocks, handling)
	}

	artifacts := us2BeginRetryBeforeReleaseArtifacts(t, repoRoot, runID)
	socket := us1ObserverSocket(t)
	epoch := us1Epoch(t)
	observer := us1StartObserver(t, runID, epoch, socket)
	if err := observer.Expect(1); err != nil {
		t.Fatal("US2 retry-before-release observer expect failed")
	}
	process, addr := us2StartGeneration(t, artifacts, binary, repoRoot, dsn, clientID, us2APIKeyA, socket, runID, epoch, 1)

	barrier, err := observer.ArmNextCommittedPoint(1, testcontrol.PointRegistered)
	if err != nil {
		t.Fatal("US2 retry-before-release registered barrier arm failed")
	}

	requestCtx, cancelRequest := context.WithTimeout(context.Background(), us1RequestBudget)
	defer cancelRequest()

	type postResult struct {
		response *http.Response
		body     []byte
		err      error
	}
	firstCh := make(chan postResult, 1)
	go func() {
		response, body, err := us2PostIntent(requestCtx, addr, us2APIKeyA, businessOrderNo, amount, currency)
		firstCh <- postResult{response: response, body: body, err: err}
	}()

	if _, err := barrier.Wait(requestCtx); err != nil {
		t.Fatal("US2 retry-before-release registered barrier wait failed")
	}
	parkedAt := time.Now()
	binding, ok := barrier.Binding()
	if !ok || binding.RunID != runID || binding.Epoch != epoch ||
		binding.Generation != 1 || binding.Point != testcontrol.PointRegistered ||
		binding.OrderID == "" || payment.ValidateUUIDv4(binding.OrderID) != nil {
		t.Fatal("US2 retry-before-release registered barrier binding is invalid")
	}

	midOrder, orders, mocks, handling := us2RetryBeforeReleaseSnapshot(t, pool, clientID, businessOrderNo)
	if midOrder.ID != binding.OrderID || midOrder.ClientID != clientID ||
		midOrder.BusinessOrderNo != businessOrderNo || midOrder.Amount != amount ||
		midOrder.Currency != currency || midOrder.Result != string(payment.ResultUnknown) ||
		midOrder.MockTransactionID != "" || midOrder.ConfirmedAt != nil {
		t.Fatal("US2 retry-before-release first registration is not an unpaid UNKNOWN order")
	}
	if orders != 1 || mocks != 0 || handling != 0 {
		t.Fatalf("US2 retry-before-release midflight row counts mismatch: orders=%d mock=%d handling=%d", orders, mocks, handling)
	}

	retryCtx, cancelRetry := context.WithTimeout(context.Background(), us1RequestBudget)
	retryResponse, retryBody, retryErr := us2PostIntent(retryCtx, addr, us2APIKeyA, businessOrderNo, amount, currency)
	cancelRetry()
	if retryErr != nil {
		t.Fatal("US2 retry-before-release retry POST failed")
	}
	us2RequireCompleteResponseBody(t, retryResponse, retryBody)
	retried, retryRequestID := us2RequirePaymentResponse(t, retryResponse, retryBody, http.StatusOK, binding.OrderID, businessOrderNo, amount, currency, payment.ResultUnknown, us2IssuesNone)
	us2RecordHTTP(t, artifacts, nil, 1, retryResponse.StatusCode, retryRequestID, binding.OrderID, string(retried.Result))

	// The retry was both fully received and verified before this point. The
	// first request must still be parked at REGISTERED; otherwise the retry
	// result could not be attributed to the pre-payment barrier.
	select {
	case post := <-firstCh:
		if post.response != nil {
			t.Fatalf("US2 retry-before-release first POST returned before barrier release: status=%d", post.response.StatusCode)
		}
		t.Fatal("US2 retry-before-release first POST ended before barrier release")
	default:
	}

	afterRetryOrder, orders, mocks, handling := us2RetryBeforeReleaseSnapshot(t, pool, clientID, businessOrderNo)
	us2RequireOrderUnchanged(t, midOrder, afterRetryOrder)
	if orders != 1 || mocks != 0 || handling != 0 {
		t.Fatalf("US2 retry-before-release retry changed midflight rows: orders=%d mock=%d handling=%d", orders, mocks, handling)
	}

	hold, err := observer.HoldPaymentEntry(1)
	if err != nil {
		t.Fatal("US2 retry-before-release payment hold arm failed")
	}
	holdWindow := time.Since(parkedAt)
	us2RecordBarrierBudget(t, artifacts, 1, us2RetryHoldBudget, holdWindow)
	if err := barrier.Release(testcontrol.ActionContinue); err != nil {
		t.Fatal("US2 retry-before-release registered barrier release failed")
	}
	if holdWindow > us2RetryHoldBudget {
		t.Fatalf("US2 retry-before-release parked the first request for %s, beyond its own %s registration budget; the first response cannot be a fresh 201", holdWindow, us2RetryHoldBudget)
	}
	holdCtx, cancelHold := context.WithTimeout(context.Background(), us1RequestBudget)
	paymentBinding, holdErr := hold.Wait(holdCtx)
	cancelHold()
	if holdErr != nil {
		t.Fatal("US2 retry-before-release payment hold wait failed")
	}
	if paymentBinding.Generation != 1 || paymentBinding.OrderID != binding.OrderID ||
		paymentBinding.RunID != binding.RunID || paymentBinding.Epoch != binding.Epoch {
		t.Fatal("US2 retry-before-release payment binding does not match the registered order")
	}
	if err := hold.Release(testcontrol.DirectiveSucceeded); err != nil {
		t.Fatal("US2 retry-before-release payment hold release failed")
	}

	post := <-firstCh
	if post.err != nil {
		t.Fatal("US2 retry-before-release first POST failed")
	}
	us2RequireCompleteResponseBody(t, post.response, post.body)
	created, createdRequestID := us2RequirePaymentResponse(t, post.response, post.body, http.StatusCreated, binding.OrderID, businessOrderNo, amount, currency, payment.ResultSucceeded, us2IssuesNone)
	us2RecordHTTP(t, artifacts, nil, 1, post.response.StatusCode, createdRequestID, binding.OrderID, string(created.Result))

	getCtx, cancelGet := context.WithTimeout(context.Background(), us1RequestBudget)
	getResponse, getBody, getErr := us1GetByID(getCtx, addr, us2APIKeyA, binding.OrderID)
	cancelGet()
	if getErr != nil {
		t.Fatal("US2 retry-before-release GET by payment id failed")
	}
	us2RequireCompleteResponseBody(t, getResponse, getBody)
	got, getRequestID := us2RequirePaymentResponse(t, getResponse, getBody, http.StatusOK, binding.OrderID, businessOrderNo, amount, currency, payment.ResultSucceeded, us2IssuesNone)
	us2RecordHTTP(t, artifacts, nil, 1, getResponse.StatusCode, getRequestID, binding.OrderID, string(got.Result))
	us1RequireSamePayment(t, got, created)
	us2RequireUniqueRequestIDs(t, retryRequestID, createdRequestID, getRequestID)

	us2VerifyStoredFacts(t, pool, artifacts, nil, 1, clientID, businessOrderNo, binding.OrderID, amount, payment.ResultSucceeded)
	us2FinalizeScenario(t, artifacts, nil, us2RetryBeforeReleaseScenario, observer, process, harness.Counts{Payment: 1, Query: 0}, []uint64{1}, us2ReportChecks{})
}

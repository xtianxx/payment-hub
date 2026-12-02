//go:build integration && haproxy

package tests

// TestDualHubPaymentReplyLoss proves one controlled client-response-loss and
// HAProxy failover sequence across two Hub processes sharing one isolated
// PostgreSQL database.
//
// The first POST is sent while hub-b is deliberately not started. HAProxy's
// only UP server is hub-a, so the test does not depend on round-robin choosing
// the first backend. The test-only reply-loss proxy sits between the client and
// the real HAProxy frontend. It forwards each request to that frontend and
// truncates exactly the first complete 201 response for the target business
// order. Before failover, the test verifies the persisted result directly in
// PostgreSQL. It then starts hub-b, waits for both servers to be UP, stops
// hub-a normally, waits for hub-a DOWN and hub-b UP, and retries the same POST
// with the original parameters through the same client ingress. Finally it
// queries the order. After hub-b exits, it verifies that the order, Mock
// transaction, and handling record are each present exactly once.
//
// Scope: this lab verifies controlled ordering and graceful-stop semantics
// (harness SIGTERM, not SIGKILL). It makes no claim about behavior inside
// HAProxy's failure-detection window and no end-to-end exactly-once claim
// outside the controlled sequence exercised here.

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/url"
	"syscall"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"payment-hub/internal/payment"
)

func TestDualHubPaymentReplyLoss(t *testing.T) {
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
		t.Fatalf("dual-hub reply loss initial client rows are not empty: orders=%d mock=%d handling=%d",
			orders, mocks, handling)
	}

	// Each Hub gets its own artifact tree, observer, epoch, and generation 1.
	// That keeps per-instance attribution independent while still using the
	// same run/client/business key for both processes.
	artifactsA := haproxyLabBeginArtifacts(t, repoRoot, runID)
	artifactsB := haproxyLabBeginArtifacts(t, repoRoot, runID)

	epochA := us1Epoch(t)
	epochB := us1Epoch(t)
	if epochA == epochB {
		t.Fatal("dual-hub reply loss observer epochs are not distinct")
	}
	socketA := us1ObserverSocket(t)
	socketB := us1ObserverSocket(t)
	observerA := us1StartObserver(t, runID, epochA, socketA)
	observerB := us1StartObserver(t, runID, epochB, socketB)
	if err := observerA.Expect(1); err != nil {
		t.Fatal("dual-hub reply loss observer A expect failed")
	}
	if err := observerB.Expect(1); err != nil {
		t.Fatal("dual-hub reply loss observer B expect failed")
	}

	addrA := us1FreeLoopbackAddr(t)
	addrB := us1FreeLoopbackAddr(t)
	if addrA == addrB {
		t.Fatal("dual-hub reply loss instances share an HTTP address")
	}

	processA := us1StartApplication(t, artifactsA, binary, repoRoot, 1,
		us2AppEnv(t, dsn, addrA, clientID, us2APIKeyA, socketA, runID, epochA, 1),
		10*time.Second, haproxyLabProcessLifetime)
	us1WaitReady(t, addrA)

	// hub-b is configured in HAProxy but has not been started yet. The first
	// client request therefore cannot be routed to it.
	proxy := haproxyLabStart(t, runID, addrA, addrB)
	statsClient := &http.Client{Timeout: haproxyLabStatsRequestLimit}
	dualHubReplyLossRequireOnlyAUp(t, statsClient, proxy)
	t.Logf("dual-hub reply loss first request path is fixed to hub-a; hub-b is not started (proxy=%s stats=%s)",
		proxy.proxyAddr, proxy.statsAddr)

	lossProxy, err := newClientReplyLossProxy("http://"+proxy.proxyAddr, businessOrderNo)
	if err != nil {
		t.Fatal("dual-hub reply loss test-only proxy construction failed")
	}
	if err := lossProxy.Start(); err != nil {
		t.Fatal("dual-hub reply loss test-only proxy start failed")
	}
	t.Cleanup(func() { _ = lossProxy.Close() })
	clientIngress := lossProxy.Addr()
	client := &http.Client{
		Timeout:   5 * time.Second,
		Transport: &http.Transport{DisableKeepAlives: true},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	// First POST: fault proxy -> real HAProxy -> hub-a. The proxy forwards the
	// request exactly once, receives the complete 201, and truncates it before
	// writing any downstream byte. A hidden automatic POST replay would show
	// up as an extra exchange and is rejected below.
	response, _, err := clientReplyLossPost(client, clientIngress, businessOrderNo, "Bearer "+us2APIKeyA)
	dualHubReplyLossRequireTransportError(t, response, err)
	firstAudit := waitClientReplyLossProxyAudit(t, lossProxy, 1)
	dualHubReplyLossRequireAuditShape(t, firstAudit, proxy.proxyAddr, businessOrderNo)
	first := firstAudit.Exchanges[0]
	paymentID := dualHubReplyLossRequireSwallowed201(t, first, businessOrderNo, amount)
	t.Logf("dual-hub reply loss first POST: client transport error, proxy saw complete 201 payment_id=%s request_id=%s and truncated it",
		paymentID, first.UpstreamRequestID)

	// Independent DB read before any failover proves hub-a completed the Mock
	// call and durably persisted the confirmed order under the same business
	// key that the client will retry.
	order, mock := dualHubReplyLossRequirePersistedFacts(t, pool, clientID, businessOrderNo, paymentID, amount)
	t.Logf("dual-hub reply loss independent DB before failover: order=%s result=%s mock=%s handling=1",
		order.ID, order.Result, mock.ID)

	processB := us1StartApplication(t, artifactsB, binary, repoRoot, 1,
		us2AppEnv(t, dsn, addrB, clientID, us2APIKeyA, socketB, runID, epochB, 1),
		10*time.Second, haproxyLabProcessLifetime)
	us1WaitReady(t, addrB)
	haproxyLabWaitInitialUp(t, statsClient, proxy, haproxyLabUpBudget)
	t.Logf("dual-hub reply loss hub-b started; HAProxy reports both servers UP")

	stopStart := time.Now()
	exitA := us1StopProcess(t, processA)
	haproxyLabRequireNormalStop(t, exitA)
	downElapsed := haproxyLabWaitDown(t, statsClient, proxy, stopStart, haproxyLabDownBudget)
	haproxyLabWaitServer(t, statsClient, proxy, haproxyLabServerB, "UP", haproxyLabFinalStateBudget, "post-failover hub-b")
	haproxyLabWaitServer(t, statsClient, proxy, haproxyLabServerA, "DOWN", haproxyLabFinalStateBudget, "post-failover hub-a")

	// A has sealed its observer generation. Its one Payment entry is trusted
	// backend evidence that the truncated 201 came from hub-a.
	countsA := dualHubRequireObserverCounts(t, "A", observerA, 1)
	if countsA.Query != 0 {
		t.Fatalf("dual-hub reply loss hub-a observer Query count mismatch: %d", countsA.Query)
	}
	t.Logf("dual-hub reply loss hub-a normal stop (harness SIGTERM, not SIGKILL); hub-a DOWN and hub-b UP after %s; hub-a Mock Pay=%d",
		downElapsed.Round(time.Millisecond), countsA.Payment)

	// Retry through the same client ingress with the same business key and
	// parameters. hub-a is DOWN, so HAProxy must use hub-b. The existing
	// confirmed order must be reused with no second Mock call.
	retryResponse, retryBody, retryErr := clientReplyLossPost(client, clientIngress, businessOrderNo, "Bearer "+us2APIKeyA)
	if retryErr != nil {
		t.Fatal("dual-hub reply loss retry POST failed")
	}
	dualHubReplyLossRequireWitness(t, retryResponse, haproxyLabServerB, "retry")
	retryPayment, retryRequestID := us2RequirePaymentResponse(t, retryResponse, retryBody,
		http.StatusOK, paymentID, businessOrderNo, amount, currency, payment.ResultSucceeded, us2IssuesNone)
	us2RecordHTTP(t, artifactsB, nil, 1, retryResponse.StatusCode, retryRequestID, retryPayment.PaymentID, string(retryPayment.Result))
	t.Logf("dual-hub reply loss retry POST: hub-b 200 SUCCEEDED payment_id=%s request_id=%s",
		retryPayment.PaymentID, retryRequestID)

	queryCtx, cancelQuery := context.WithTimeout(context.Background(), us1RequestBudget)
	queryResponse, queryBody, queryErr := us1GetByBusinessOrderNo(queryCtx, clientIngress, us2APIKeyA, businessOrderNo)
	cancelQuery()
	if queryErr != nil {
		t.Fatal("dual-hub reply loss query GET failed")
	}
	dualHubReplyLossRequireWitness(t, queryResponse, haproxyLabServerB, "query")
	queryPayment, queryRequestID := us2RequirePaymentResponse(t, queryResponse, queryBody,
		http.StatusOK, paymentID, businessOrderNo, amount, currency, payment.ResultSucceeded, us2IssuesNone)
	us1RequireSamePayment(t, queryPayment, retryPayment)
	us2RecordHTTP(t, artifactsB, nil, 1, queryResponse.StatusCode, queryRequestID, queryPayment.PaymentID, string(queryPayment.Result))
	us2RequireUniqueRequestIDs(t, first.UpstreamRequestID, retryRequestID, queryRequestID)
	t.Logf("dual-hub reply loss query GET: hub-b 200 SUCCEEDED payment_id=%s request_id=%s",
		queryPayment.PaymentID, queryRequestID)

	finalAudit := waitClientReplyLossProxyAudit(t, lossProxy, 3)
	dualHubReplyLossRequireAuditShape(t, finalAudit, proxy.proxyAddr, businessOrderNo)
	if err := clientReplyLossProxyOrderError(finalAudit.Exchanges[0], finalAudit.Exchanges[1], finalAudit.Exchanges[2]); err != nil {
		t.Fatal(err)
	}
	dualHubReplyLossRequireSwallowed201(t, finalAudit.Exchanges[0], businessOrderNo, amount)
	dualHubReplyLossRequirePass(t, finalAudit.Exchanges[1], http.MethodPost, http.StatusOK, businessOrderNo, paymentID, amount)
	dualHubReplyLossRequirePass(t, finalAudit.Exchanges[2], http.MethodGet, http.StatusOK, businessOrderNo, paymentID, amount)
	if finalAudit.Exchanges[1].UpstreamRequestID != retryRequestID {
		t.Fatal("dual-hub reply loss proxy retry request_id does not match the retry HTTP response")
	}
	if finalAudit.Exchanges[2].UpstreamRequestID != queryRequestID {
		t.Fatal("dual-hub reply loss proxy query request_id does not match the query HTTP response")
	}

	exitB := us1StopProcess(t, processB)
	t.Logf("dual-hub reply loss hub-b normal stop (harness SIGTERM, not SIGKILL) exit=%d", exitB.Code)

	storedOrder, storedMock := us2VerifyStoredFacts(t, pool, artifactsA, nil, 1,
		clientID, businessOrderNo, paymentID, amount, payment.ResultSucceeded)
	if storedOrder.MockTransactionID != storedMock.ID {
		t.Fatal("dual-hub reply loss stored order does not reference the stored Mock transaction")
	}
	us2RequireFactsUnchanged(t, order, storedOrder, mock, storedMock)
	t.Logf("dual-hub reply loss independent DB after hub-b exit: order=1 mock=1 handling=1 payment_id=%s mock_id=%s",
		storedOrder.ID, storedMock.ID)

	countsB := dualHubRequireObserverCounts(t, "B", observerB, 0)
	if countsB.Query != 0 {
		t.Fatalf("dual-hub reply loss hub-b observer Query count mismatch: %d", countsB.Query)
	}
	if countsA.Payment+countsB.Payment != 1 {
		t.Fatalf("dual-hub reply loss production Mock Payment total mismatch: A=%d B=%d",
			countsA.Payment, countsB.Payment)
	}

	if err := artifactsA.RecordObserver(observerA); err != nil {
		t.Fatal("dual-hub reply loss observer A artifact record failed")
	}
	if err := artifactsB.RecordObserver(observerB); err != nil {
		t.Fatal("dual-hub reply loss observer B artifact record failed")
	}
	us1CloseObserver(t, observerA)
	us1CloseObserver(t, observerB)
	dualHubRequireFinalSnapshot(t, "A", observerA, runID, epochA, countsA)
	dualHubRequireFinalSnapshot(t, "B", observerB, runID, epochB, countsB)
	t.Logf("dual-hub reply loss observers finalized: hub-a Mock Pay=%d hub-b Mock Pay=%d; total=1",
		countsA.Payment, countsB.Payment)

	us1FinishArtifacts(t, artifactsA)
	us1FinishArtifacts(t, artifactsB)
}

// dualHubReplyLossRequireOnlyAUp fixes the first request path without relying
// on round-robin. hub-b may be configured, but it must not be UP while the
// first POST is sent.
func dualHubReplyLossRequireOnlyAUp(t *testing.T, client *http.Client, proxy *haproxyLabProxy) {
	t.Helper()
	haproxyLabWaitServer(t, client, proxy, haproxyLabServerA, "UP", haproxyLabUpBudget, "initial hub-a")
	states, err := haproxyLabServerStates(client, proxy.statsAddr)
	if err != nil {
		t.Fatal("HAProxy lab initial stats read failed")
	}
	if states[haproxyLabServerA] != "UP" {
		t.Fatalf("HAProxy lab initial hub-a state mismatch: %q", states[haproxyLabServerA])
	}
	if states[haproxyLabServerB] == "UP" {
		t.Fatal("HAProxy lab initial hub-b unexpectedly reached UP before the first request")
	}
}

func dualHubReplyLossRequireTransportError(t *testing.T, response *http.Response, err error) {
	t.Helper()
	if err == nil {
		t.Fatal("dual-hub reply loss first POST unexpectedly completed without a transport error")
	}
	if response != nil {
		t.Fatal("dual-hub reply loss first POST returned an HTTP response together with a transport error")
	}
	var urlErr *url.Error
	if !errors.As(err, &urlErr) || urlErr.Err == nil {
		t.Fatalf("dual-hub reply loss first POST did not return an explicit HTTP transport error: %T", err)
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		t.Fatalf("dual-hub reply loss first POST failed by timeout instead of a connection reset: %v", err)
	}
	if !errors.Is(err, syscall.ECONNRESET) {
		t.Fatalf("dual-hub reply loss first POST did not observe a connection reset: %v", err)
	}
}

func dualHubReplyLossRequireAuditShape(t *testing.T, audit clientReplyLossProxyAudit, proxyAddr, businessOrderNo string) {
	t.Helper()
	if audit.Schema != clientReplyLossProxySchema ||
		audit.UpstreamURL != "http://"+proxyAddr ||
		audit.TargetOrderNo != businessOrderNo ||
		audit.SwallowedCount != 1 {
		t.Fatalf("dual-hub reply loss proxy audit shape mismatch: %+v", audit)
	}
	for index := range audit.Exchanges {
		if audit.Exchanges[index].Index != index+1 {
			t.Fatalf("dual-hub reply loss proxy exchange index mismatch: got %d want %d",
				audit.Exchanges[index].Index, index+1)
		}
	}
}

func dualHubReplyLossRequireSwallowed201(t *testing.T, exchange clientReplyLossProxyExchange, businessOrderNo string, amount int64) string {
	t.Helper()
	if exchange.Method != http.MethodPost ||
		!exchange.Target || !exchange.Swallowed ||
		exchange.UpstreamStatus != http.StatusCreated ||
		!exchange.UpstreamBodyComplete || exchange.UpstreamBodyBytes <= 0 ||
		exchange.UpstreamBodySHA256 == "" || !exchange.UpstreamParseOK ||
		exchange.UpstreamContentType != "application/json" ||
		exchange.UpstreamOrderNo != businessOrderNo ||
		exchange.UpstreamAmount == nil || *exchange.UpstreamAmount != amount ||
		exchange.UpstreamCurrency != "CNY" ||
		exchange.UpstreamResult != string(payment.ResultSucceeded) ||
		!exchange.UpstreamConfirmedAt ||
		payment.ValidateUUIDv4(exchange.UpstreamPaymentID) != nil ||
		payment.ValidateUUIDv4(exchange.UpstreamRequestID) != nil {
		t.Fatalf("dual-hub reply loss first 201 was not a complete SUCCEEDED response: %+v", exchange)
	}
	if exchange.DownstreamStatus != 0 || exchange.DownstreamBodyBytes != 0 ||
		!exchange.Hijacked || !exchange.Closed || exchange.Failure != "" {
		t.Fatalf("dual-hub reply loss first 201 was not truncated before any downstream byte: %+v", exchange)
	}
	return exchange.UpstreamPaymentID
}

func dualHubReplyLossRequirePass(t *testing.T, exchange clientReplyLossProxyExchange, method string, status int, businessOrderNo, paymentID string, amount int64) {
	t.Helper()
	if exchange.Method != method ||
		!exchange.Target || exchange.Swallowed ||
		exchange.UpstreamStatus != status ||
		exchange.DownstreamStatus != status ||
		exchange.DownstreamBodyBytes <= 0 ||
		!exchange.UpstreamBodyComplete || !exchange.UpstreamParseOK ||
		exchange.UpstreamContentType != "application/json" ||
		exchange.UpstreamOrderNo != businessOrderNo ||
		exchange.UpstreamPaymentID != paymentID ||
		exchange.UpstreamAmount == nil || *exchange.UpstreamAmount != amount ||
		exchange.UpstreamCurrency != "CNY" ||
		exchange.UpstreamResult != string(payment.ResultSucceeded) ||
		!exchange.UpstreamConfirmedAt || exchange.Failure != "" ||
		payment.ValidateUUIDv4(exchange.UpstreamRequestID) != nil {
		t.Fatalf("dual-hub reply loss pass-through mismatch: %+v", exchange)
	}
}

func dualHubReplyLossRequireWitness(t *testing.T, response *http.Response, want, phase string) {
	t.Helper()
	if response == nil {
		t.Fatalf("dual-hub reply loss %s response is nil", phase)
	}
	if got := response.Header.Get(haproxyLabWitnessHeader); got != want {
		t.Fatalf("dual-hub reply loss %s backend witness mismatch: got %q want %q", phase, got, want)
	}
}

func dualHubReplyLossRequirePersistedFacts(t *testing.T, pool *pgxpool.Pool, clientID, businessOrderNo, paymentID string, amount int64) (us1OrderState, us1MockState) {
	t.Helper()
	order := us2WaitOrderConfirmed(t, pool, clientID, businessOrderNo)
	if order.ID != paymentID {
		t.Fatalf("dual-hub reply loss first 201 payment id does not match the independent DB order: proxy=%s db=%s",
			paymentID, order.ID)
	}
	us1RequireOrderState(t, order, clientID, businessOrderNo, paymentID, amount, "CNY", payment.ResultSucceeded)
	mock := us1ReadMockState(t, pool, paymentID)
	us1RequireMockState(t, mock, paymentID, amount, "CNY", payment.ResultSucceeded)
	if order.MockTransactionID != mock.ID {
		t.Fatal("dual-hub reply loss stored order does not reference the stored Mock transaction")
	}
	handling := us1ReadHandlingState(t, pool, paymentID)
	us1RequireHandlingState(t, handling, paymentID, mock.ID, amount, "CNY", payment.ResultSucceeded)
	orders, mocks, handlingCount := us1CountBusinessRows(t, pool, clientID)
	if orders != 1 || mocks != 1 || handlingCount != 1 {
		t.Fatalf("dual-hub reply loss independent pre-stop row counts mismatch: orders=%d mock=%d handling=%d",
			orders, mocks, handlingCount)
	}
	return order, mock
}

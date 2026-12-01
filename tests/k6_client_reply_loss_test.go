//go:build integration && k6correctness

package tests

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"payment-hub/internal/httpapi"
	"payment-hub/internal/mock"
	"payment-hub/internal/payment"
	"payment-hub/internal/postgres"
)

const (
	k6ClientReplyLossEvidenceSchema = "payment-hub.k6-client-reply-loss.evidence.v1"
	k6ClientReplyLossPoolMaxConns   = 16
)

type k6ClientReplyLossHost struct {
	addr     string
	baseURL  string
	clientID string
	apiKey   string
	counter  *clientReplyLossMockCounter
}

type clientReplyLossMockCounter struct {
	inner  *mock.Channel
	mu     sync.Mutex
	counts map[payment.PaymentOrderID]int
}

func newClientReplyLossMockCounter(inner *mock.Channel) *clientReplyLossMockCounter {
	return &clientReplyLossMockCounter{
		inner:  inner,
		counts: make(map[payment.PaymentOrderID]int),
	}
}

func (counter *clientReplyLossMockCounter) Pay(ctx context.Context, request payment.MockPaymentRequest) (payment.MockTransaction, error) {
	if counter != nil {
		counter.mu.Lock()
		counter.counts[request.PlatformReferenceID]++
		counter.mu.Unlock()
	}
	return counter.inner.Pay(ctx, request)
}

func (counter *clientReplyLossMockCounter) FindTransactionByPlatformReference(ctx context.Context, platformReferenceID payment.PaymentOrderID) (payment.MockTransaction, bool, error) {
	return counter.inner.FindTransactionByPlatformReference(ctx, platformReferenceID)
}

func (counter *clientReplyLossMockCounter) Snapshot() map[string]int {
	counts := make(map[string]int)
	if counter == nil {
		return counts
	}
	counter.mu.Lock()
	defer counter.mu.Unlock()
	for id, count := range counter.counts {
		counts[string(id)] = count
	}
	return counts
}

func (counter *clientReplyLossMockCounter) Reset() {
	if counter == nil {
		return
	}
	counter.mu.Lock()
	counter.counts = make(map[payment.PaymentOrderID]int)
	counter.mu.Unlock()
}

type k6ClientReplyLossMockCallAudit struct {
	ExpectedOrders int    `json:"expected_orders"`
	UniqueOrders   int    `json:"unique_orders"`
	TotalCalls     int    `json:"total_calls"`
	TargetCalls    int    `json:"target_calls"`
	PlanDigest     string `json:"plan_digest"`
}

// TestK6ClientReplyLossCorrectness is the explicit k6-driven client HTTP
// response-loss suite. It is compiled only with the k6correctness tag. The
// application graph is assembled in this test process from the real router,
// PostgreSQL store, payment submitter/query service, and Mock channel; no
// deployed binary or runtime wiring is claimed.
func TestK6ClientReplyLossCorrectness(t *testing.T) {
	repoRoot := us1RepoRoot(t)
	runID := us1RunID(t)
	pool := us1OpenPool(t)

	k6 := os.Getenv(k6RecoveryK6Env)
	if k6 == "" {
		t.Fatalf("%s is required for the k6 client reply loss suite", k6RecoveryK6Env)
	}
	if info, err := os.Stat(k6); err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0o111 == 0 {
		t.Fatalf("%s does not point to an executable file", k6RecoveryK6Env)
	}
	script := filepath.Join(repoRoot, "tests", "benchmark", "correctness", "scenarios", "reply_loss_recovery", "scenario.js")
	if info, err := os.Stat(script); err != nil || !info.Mode().IsRegular() {
		t.Fatal("k6 client reply loss scenario script is unavailable")
	}
	rounds := os.Getenv(k6RecoveryRoundsEnv)
	if rounds == "" {
		rounds = "2"
	}
	if rounds != "1" && rounds != "2" {
		t.Fatalf("%s must be 1 or 2", k6RecoveryRoundsEnv)
	}

	// One real in-process application graph serves both rounds. Round 1 proves
	// the single client-response loss and removes its rows; round 2 then drives
	// the target probe and the 6000-order background through this same instance.
	clientID := us1UniqueClientID(t)
	apiKey := k6RecoveryGeneratedAPIKey()
	t.Cleanup(func() {
		k6RecoveryCleanupClient(t, pool, runID, "client_reply_loss", "app", clientID)
	})
	host := k6ClientReplyLossStartHost(t, pool, clientID, apiKey)

	if !t.Run("client_reply_loss_single", func(t *testing.T) {
		k6ClientReplyLossRunSingle(t, pool, repoRoot, runID, k6, script, host)
	}) {
		t.Log("client reply loss round 2 not started because round 1 failed")
		return
	}
	if rounds == "1" {
		t.Log("client reply loss round 2 skipped by explicit PAYMENT_HUB_K6_ROUNDS=1")
		return
	}
	t.Run("client_reply_loss_background", func(t *testing.T) {
		k6ClientReplyLossRunBackground(t, pool, repoRoot, runID, k6, script, host)
	})
}

func k6ClientReplyLossRunSingle(t *testing.T, pool *pgxpool.Pool, repoRoot, runID, k6, script string, host *k6ClientReplyLossHost) {
	t.Helper()
	const scenarioName = "client_reply_loss_single"
	clientID := host.clientID
	businessOrderNo := "c1" + runID + "t"
	if err := payment.ValidateBusinessOrderNo(businessOrderNo); err != nil {
		t.Fatal("k6 client reply loss target business order number is invalid")
	}

	root, artifacts := k6RecoveryBeginArtifacts(t, repoRoot, runID, scenarioName)
	proxy := k6ClientReplyLossStartProxy(t, host.baseURL, businessOrderNo)

	summaryPath := filepath.Join(root, "k6", "target", "summary.json")
	env := k6RecoveryTargetEnv(proxy.Addr(), "client_single", businessOrderNo, summaryPath, host.apiKey, runID)
	provided, consolePath := k6RecoveryStartK6(t, k6, repoRoot, script, root, "target", env)
	summary, k6Exit := k6RecoveryWait(t, provided, summaryPath, consolePath)
	k6RecoveryRequireSummaryShape(t, summary, "client_single", businessOrderNo)
	k6RecoveryRequireExit(t, k6Exit)
	k6ClientReplyLossRequireSchedule(t, summary, 3, false)

	submit := k6RecoverySingleRecord(t, summary, "target_submit")
	replay := k6RecoverySingleRecord(t, summary, "target_replay")
	query := k6RecoverySingleRecord(t, summary, "target_query")
	k6ClientReplyLossRequireSubmitFailure(t, submit)
	k6RecoveryRequireRequestIDs(t, []k6RecoveryRecord{replay, query})
	if replay.RequestID == query.RequestID {
		t.Fatal("k6 client reply loss retry and query reused a request_id")
	}

	proxyAudit := waitClientReplyLossProxyAudit(t, proxy, 3)
	k6ClientReplyLossRequireProxyShape(t, proxyAudit, businessOrderNo)
	first := proxyAudit.Exchanges[0]
	second := proxyAudit.Exchanges[1]
	third := proxyAudit.Exchanges[2]
	k6ClientReplyLossRequireProxyOrder(t, first, second, third)
	k6ClientReplyLossRequireProxySwallow(t, first, businessOrderNo)
	k6ClientReplyLossRequireProxyPass(t, second, http.StatusOK, businessOrderNo, first.UpstreamPaymentID)
	k6ClientReplyLossRequireProxyPass(t, third, http.StatusOK, businessOrderNo, first.UpstreamPaymentID)
	k6ClientReplyLossRequireReplayQuery(t, replay, query, businessOrderNo, first.UpstreamPaymentID)
	k6ClientReplyLossRequireK6Order(t, submit, replay, query)

	order, mockTransaction, records := k6ClientReplyLossRequireTargetFacts(
		t, pool, clientID, businessOrderNo, first.UpstreamPaymentID,
		first.UpstreamRequestID, replay.RequestID, query.RequestID,
	)
	k6RecoveryRequireTotalCounts(t, pool, 1, 1, 1)
	mockAudit := k6ClientReplyLossRequireMockCalls(
		t, host.counter, map[string]bool{first.UpstreamPaymentID: true}, first.UpstreamPaymentID,
	)

	k6ClientReplyLossRequireProxyTarget(t, proxyAudit, businessOrderNo)
	t.Logf("client reply loss single: upstream=201, swallowed=%d, downstream_bytes=0, k6_error=%d, target_mock_calls=%d",
		proxyAudit.SwallowedCount, *submit.TransportErrorCode, mockAudit.TargetCalls)
	k6ClientReplyLossWriteEvidence(t, root, "client-reply-loss", map[string]any{
		"schema":          k6ClientReplyLossEvidenceSchema,
		"scenario":        scenarioName,
		"run_id":          runID,
		"client_id":       clientID,
		"target_order_no": businessOrderNo,
		"target_amount":   k6RecoveryTargetAmount,
		"currency":        k6RecoveryCurrency,
		"app":             k6ClientReplyLossAppEvidence(host),
		"proxy":           proxyAudit,
		"k6":              k6RecoveryK6Evidence(k6Exit, summaryPath, summary),
		"http":            map[string]any{"submit": submit, "replay": replay, "query": query},
		"db":              k6RecoveryDBEvidence(order, mockTransaction, records),
		"mock_pay_calls":  mockAudit,
		"same_instance":   true,
		"stop":            map[string]any{"round_complete": true},
	}, host.apiKey, k6ClientReplyLossDatabasePassword(pool))

	// The parent host is reused by round 2. Remove only this round's rows and
	// reset the independent Mock call counter so the background audit sees a
	// clean 6000+1 plan on the same application instance. This runs before the
	// artifacts are sealed so the cleanup evidence lands inside the round report.
	us1CleanupBusiness(t, pool, clientID, businessOrderNo)
	counts := k6ClientReplyLossCountClient(t, pool, clientID)
	if counts != [3]int{0, 0, 0} {
		t.Fatalf("k6 client reply loss round 1 cleanup left rows: orders=%d mock=%d handling=%d",
			counts[0], counts[1], counts[2])
	}
	host.counter.Reset()
	k6RecoveryWriteEvidence(t, root, "round-cleanup", map[string]any{
		"schema": k6ClientReplyLossEvidenceSchema, "scenario": scenarioName,
		"orders": counts[0], "mocks": counts[1], "handling": counts[2],
		"same_instance": true,
	})
	k6RecoveryFinishArtifacts(t, artifacts)
}

func k6ClientReplyLossRunBackground(t *testing.T, pool *pgxpool.Pool, repoRoot, runID, k6, script string, host *k6ClientReplyLossHost) {
	t.Helper()
	const scenarioName = "client_reply_loss_background"
	clientID := host.clientID
	businessOrderNo := "c2" + runID + "t"
	backgroundPrefix := "c2" + runID + "b"
	if err := payment.ValidateBusinessOrderNo(businessOrderNo); err != nil {
		t.Fatal("k6 client reply loss background target business order number is invalid")
	}
	if err := payment.ValidateBusinessOrderNo(backgroundPrefix + "00000000"); err != nil {
		t.Fatal("k6 client reply loss background prefix is invalid")
	}

	root, artifacts := k6RecoveryBeginArtifacts(t, repoRoot, runID, scenarioName)
	proxy := k6ClientReplyLossStartProxy(t, host.baseURL, businessOrderNo)

	summaryPath := filepath.Join(root, "k6", "mixed", "summary.json")
	env := k6RecoveryMixedEnv(
		proxy.Addr(), host.addr, host.apiKey, host.apiKey,
		businessOrderNo, backgroundPrefix, summaryPath, runID,
	)
	env["MODE"] = "client_mixed"
	provided, consolePath := k6RecoveryStartK6(t, k6, repoRoot, script, root, "mixed", env)
	summary, k6Exit := k6RecoveryWait(t, provided, summaryPath, consolePath)
	k6RecoveryRequireSummaryShape(t, summary, "client_mixed", businessOrderNo)
	k6RecoveryRequireExit(t, k6Exit)
	k6ClientReplyLossRequireSchedule(t, summary, k6RecoveryBackgroundPlan+3, true)

	submit := k6RecoverySingleRecord(t, summary, "target_submit")
	replay := k6RecoverySingleRecord(t, summary, "target_replay")
	query := k6RecoverySingleRecord(t, summary, "target_query")
	backgroundRecords := k6RecoveryRecordsByRole(summary.Records, "background")
	if len(backgroundRecords) != k6RecoveryBackgroundPlan {
		t.Fatalf("k6 client reply loss background record count mismatch: %d", len(backgroundRecords))
	}
	k6ClientReplyLossRequireSubmitFailure(t, submit)
	k6RecoveryRequireRequestIDs(t, append(append([]k6RecoveryRecord{}, backgroundRecords...), replay, query))
	if replay.RequestID == query.RequestID {
		t.Fatal("k6 client reply loss retry and query reused a request_id")
	}

	proxyAudit := waitClientReplyLossProxyAudit(t, proxy, 3)
	k6ClientReplyLossRequireProxyShape(t, proxyAudit, businessOrderNo)
	first := proxyAudit.Exchanges[0]
	second := proxyAudit.Exchanges[1]
	third := proxyAudit.Exchanges[2]
	k6ClientReplyLossRequireProxyOrder(t, first, second, third)
	k6ClientReplyLossRequireProxySwallow(t, first, businessOrderNo)
	k6ClientReplyLossRequireProxyPass(t, second, http.StatusOK, businessOrderNo, first.UpstreamPaymentID)
	k6ClientReplyLossRequireProxyPass(t, third, http.StatusOK, businessOrderNo, first.UpstreamPaymentID)
	k6ClientReplyLossRequireReplayQuery(t, replay, query, businessOrderNo, first.UpstreamPaymentID)
	k6ClientReplyLossRequireK6Order(t, submit, replay, query)
	windowEvidence := k6ClientReplyLossRequireWindow(t, submit, replay, query, backgroundRecords)

	order, mockTransaction, records := k6ClientReplyLossRequireTargetFacts(
		t, pool, clientID, businessOrderNo, first.UpstreamPaymentID,
		first.UpstreamRequestID, replay.RequestID, query.RequestID,
	)

	orders, mocks, handling := k6RecoveryLoadFacts(t, pool, clientID)
	if len(orders) != k6RecoveryBackgroundPlan+1 {
		t.Fatalf("k6 client reply loss order count mismatch: %d", len(orders))
	}
	expectedCalls := make(map[string]bool, len(orders))
	for _, fact := range orders {
		expectedCalls[fact.ID] = true
	}
	if !expectedCalls[first.UpstreamPaymentID] {
		t.Fatal("k6 client reply loss target order is missing from PostgreSQL")
	}
	delete(orders, businessOrderNo)
	delete(mocks, first.UpstreamPaymentID)
	delete(handling, first.UpstreamPaymentID)
	backgroundAudit := k6RecoveryRequireBackgroundFactsFrom(
		t, orders, mocks, handling, backgroundPrefix, backgroundRecords,
	)
	k6RecoveryRequireTotalCounts(
		t, pool,
		k6RecoveryBackgroundPlan+1,
		k6RecoveryBackgroundPlan+1,
		k6RecoveryBackgroundPlan+1,
	)
	mockAudit := k6ClientReplyLossRequireMockCalls(t, host.counter, expectedCalls, first.UpstreamPaymentID)

	k6ClientReplyLossRequireProxyTarget(t, proxyAudit, businessOrderNo)
	t.Logf("client reply loss background: upstream=201, swallowed=%d, downstream_bytes=0, k6_error=%d, target_mock_calls=%d, background_records=%d, overlapping_background=%v",
		proxyAudit.SwallowedCount, *submit.TransportErrorCode, mockAudit.TargetCalls,
		len(backgroundRecords), windowEvidence["background_overlapping_records"])
	k6ClientReplyLossWriteEvidence(t, root, "client-reply-loss", map[string]any{
		"schema":          k6ClientReplyLossEvidenceSchema,
		"scenario":        scenarioName,
		"run_id":          runID,
		"client_id":       clientID,
		"target_order_no": businessOrderNo,
		"target_amount":   k6RecoveryTargetAmount,
		"currency":        k6RecoveryCurrency,
		"app":             k6ClientReplyLossAppEvidence(host),
		"proxy":           proxyAudit,
		"k6":              k6RecoveryK6Evidence(k6Exit, summaryPath, summary),
		"http":            map[string]any{"submit": submit, "replay": replay, "query": query},
		"db": map[string]any{
			"target":     k6RecoveryDBEvidence(order, mockTransaction, records),
			"background": k6RecoveryBackgroundEvidence(backgroundPrefix, backgroundRecords, backgroundAudit),
		},
		"mock_pay_calls":          mockAudit,
		"window":                  windowEvidence,
		"same_instance":           true,
		"same_instance_as_round1": true,
		"round1_target_order_no":  "c1" + runID + "t",
		"stop":                    map[string]any{"round_complete": true},
	}, host.apiKey, k6ClientReplyLossDatabasePassword(pool))
	k6RecoveryFinishArtifacts(t, artifacts)
}

func k6ClientReplyLossStartHost(t *testing.T, basePool *pgxpool.Pool, clientID, apiKey string) *k6ClientReplyLossHost {
	t.Helper()
	appPool := k6ClientReplyLossOpenHostPool(t, basePool)
	lifecycle, cancelLifecycle := context.WithCancel(context.Background())
	store := postgres.NewStore(appPool, nil)
	channel := mock.NewChannel(appPool, nil)
	counter := newClientReplyLossMockCounter(channel)
	submitter := payment.NewSubmitter(store, store, store, counter, lifecycle)
	query := payment.NewQueryService(store, store, counter, lifecycle)
	router, err := httpapi.NewRouterWithPayments(
		func(context.Context) error { return nil },
		httpapi.AuthConfig{ClientID: clientID, APIKey: apiKey},
		submitter,
		query,
	)
	if err != nil || router == nil {
		cancelLifecycle()
		t.Fatal("k6 client reply loss real router composition failed")
	}
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		cancelLifecycle()
		t.Fatal("k6 client reply loss application listener failed")
	}
	server := httptest.NewUnstartedServer(router)
	server.Listener = listener
	server.Start()
	addr := listener.Addr().String()
	host, _, err := net.SplitHostPort(addr)
	if err != nil || host != "127.0.0.1" {
		server.Close()
		cancelLifecycle()
		t.Fatal("k6 client reply loss application did not bind IPv4 loopback")
	}
	t.Cleanup(func() {
		server.Close()
		cancelLifecycle()
	})
	return &k6ClientReplyLossHost{
		addr:     addr,
		baseURL:  "http://" + addr,
		clientID: clientID,
		apiKey:   apiKey,
		counter:  counter,
	}
}

func k6ClientReplyLossOpenHostPool(t *testing.T, base *pgxpool.Pool) *pgxpool.Pool {
	t.Helper()
	if base == nil {
		t.Fatal("k6 client reply loss base PostgreSQL pool is nil")
	}
	config := base.Config()
	if config == nil {
		t.Fatal("k6 client reply loss host pool config is nil")
	}
	config.MaxConns = k6ClientReplyLossPoolMaxConns
	config.MinConns = 0
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	appPool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil || appPool == nil {
		t.Fatal("k6 client reply loss host PostgreSQL pool creation failed")
	}
	pingCtx, cancelPing := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancelPing()
	if err := appPool.Ping(pingCtx); err != nil {
		appPool.Close()
		t.Fatal("k6 client reply loss host PostgreSQL pool is not usable")
	}
	t.Cleanup(func() { appPool.Close() })
	return appPool
}

func k6ClientReplyLossStartProxy(t *testing.T, upstreamURL, targetOrderNo string) *clientReplyLossProxy {
	t.Helper()
	proxy, err := newClientReplyLossProxy(upstreamURL, targetOrderNo)
	if err != nil || proxy == nil {
		t.Fatal("k6 client reply loss proxy construction failed")
	}
	if err := proxy.Start(); err != nil {
		t.Fatal("k6 client reply loss proxy start failed")
	}
	t.Cleanup(func() { _ = proxy.Close() })
	host, _, err := net.SplitHostPort(proxy.Addr())
	if err != nil || host != "127.0.0.1" {
		t.Fatal("k6 client reply loss proxy did not bind IPv4 loopback")
	}
	return proxy
}

func k6ClientReplyLossRequireSchedule(t *testing.T, summary *k6RecoverySummary, wantRecords int, background bool) {
	t.Helper()
	if len(summary.Records) != wantRecords {
		t.Fatalf("k6 client reply loss record count mismatch: got %d want %d", len(summary.Records), wantRecords)
	}
	httpRequests, ok := k6RecoveryMetricCount(summary, "http_reqs")
	if !ok || httpRequests != int64(wantRecords) {
		t.Fatalf("k6 client reply loss http_reqs mismatch: got %d want %d", httpRequests, wantRecords)
	}
	if dropped, ok := k6RecoveryMetricCount(summary, "dropped_iterations"); ok && dropped != 0 {
		t.Fatalf("k6 client reply loss dropped %d iterations", dropped)
	}
	if !background {
		return
	}
	for _, name := range []string{"background_started", "background_completed", "background_request_count"} {
		count, ok := k6RecoveryMetricCount(summary, name)
		if !ok || count != k6RecoveryBackgroundPlan {
			t.Fatalf("k6 client reply loss %s mismatch: got %d", name, count)
		}
	}
	if boundary, ok := k6RecoveryMetricCount(summary, "background_boundary_skipped"); ok && boundary > 1 {
		t.Fatalf("k6 client reply loss background boundary skips exceeded one: %d", boundary)
	}
	if started, ok := k6RecoveryMetricCount(summary, "probe_started"); !ok || started != 1 {
		t.Fatalf("k6 client reply loss probe_started mismatch: got %d", started)
	}
	if completed, ok := k6RecoveryMetricCount(summary, "probe_completed"); !ok || completed != 1 {
		t.Fatalf("k6 client reply loss probe_completed mismatch: got %d", completed)
	}
	if requests, ok := k6RecoveryMetricCount(summary, "probe_request_count"); !ok || requests != 3 {
		t.Fatalf("k6 client reply loss probe_request_count mismatch: got %d", requests)
	}
}

func k6ClientReplyLossRequireSubmitFailure(t *testing.T, record k6RecoveryRecord) {
	t.Helper()
	if record.Status != 0 || record.ResponseReceived || record.ParseOK || record.PaymentPresent ||
		record.PaymentID != "" || record.Amount != nil || record.Currency != "" || record.Result != "" ||
		record.ConfirmedAt != nil || record.RequestID != "" || record.ErrorPresent ||
		record.IssuesPresent || len(record.Issues) != 0 || record.BusinessErrorCode != "" ||
		record.OrderNo != "OTHER" {
		t.Fatalf("k6 client reply loss target submit was not a pure transport failure: %+v", record)
	}
	if record.TransportErrorCode == nil || *record.TransportErrorCode != clientReplyLossResetErrorCode {
		got := 0
		if record.TransportErrorCode != nil {
			got = *record.TransportErrorCode
		}
		t.Fatalf("k6 client reply loss did not observe a connection reset (want %d, got %d)",
			clientReplyLossResetErrorCode, got)
	}
	if record.StartedAtMS <= 0 || record.FinishedAtMS < record.StartedAtMS {
		t.Fatal("k6 client reply loss target submit timestamps are invalid")
	}
}

func k6ClientReplyLossRequireReplayQuery(t *testing.T, replay, query k6RecoveryRecord, businessOrderNo, paymentID string) {
	t.Helper()
	for label, record := range map[string]k6RecoveryRecord{"retry": replay, "query": query} {
		if record.Status != http.StatusOK || !record.ResponseReceived || !record.ParseOK ||
			!record.PaymentPresent || record.ErrorPresent || record.PaymentID != paymentID ||
			record.OrderNo != businessOrderNo || !record.LocationOK {
			t.Fatalf("k6 client reply loss %s response shape mismatch: %+v", label, record)
		}
		k6RecoveryRequireIssues(t, record, "")
		k6RecoveryRequirePaymentFact(t, record, payment.ResultSucceeded)
		if payment.ValidateUUIDv4(record.RequestID) != nil {
			t.Fatalf("k6 client reply loss %s lacks a valid request_id", label)
		}
	}
	if replay.RequestID == query.RequestID {
		t.Fatal("k6 client reply loss retry and query request_id are not independent")
	}
}

func k6ClientReplyLossRequireProxyShape(t *testing.T, audit clientReplyLossProxyAudit, businessOrderNo string) {
	t.Helper()
	if audit.Schema != clientReplyLossProxySchema || audit.TargetOrderNo != businessOrderNo ||
		audit.SwallowedCount != 1 || len(audit.Exchanges) != 3 {
		t.Fatalf("k6 client reply loss proxy audit shape mismatch: %+v", audit)
	}
	for i, want := range []int{1, 2, 3} {
		if audit.Exchanges[i].Index != want {
			t.Fatalf("k6 client reply loss proxy exchange %d index = %d, want %d",
				i, audit.Exchanges[i].Index, want)
		}
	}
}

func k6ClientReplyLossRequireProxyTarget(t *testing.T, audit clientReplyLossProxyAudit, businessOrderNo string) {
	t.Helper()
	if audit.TargetOrderNo != businessOrderNo || audit.SwallowedCount != 1 {
		t.Fatal("k6 client reply loss proxy target evidence mismatch")
	}
	for _, exchange := range audit.Exchanges {
		if !exchange.Target {
			t.Fatal("k6 client reply loss proxy recorded a non-target exchange on the target path")
		}
	}
}

// k6ClientReplyLossRequireK6Order compares only k6's own millisecond clock
// values. It deliberately allows equality at the millisecond boundary; the
// high-resolution causal proof is kept inside the proxy audit instead.
func k6ClientReplyLossK6OrderError(submit, replay, query k6RecoveryRecord) error {
	for label, record := range map[string]k6RecoveryRecord{
		"submit": submit,
		"retry":  replay,
		"query":  query,
	} {
		if record.StartedAtMS <= 0 || record.FinishedAtMS < record.StartedAtMS {
			return fmt.Errorf("k6 client reply loss %s millisecond timestamps are invalid", label)
		}
	}
	if submit.StartedAtMS > replay.StartedAtMS || replay.StartedAtMS > query.StartedAtMS {
		return fmt.Errorf("k6 client reply loss request start order mismatch: submit=%d retry=%d query=%d",
			submit.StartedAtMS, replay.StartedAtMS, query.StartedAtMS)
	}
	if submit.FinishedAtMS > replay.StartedAtMS {
		return fmt.Errorf("k6 client reply loss submit did not finish before retry: submit_finish=%d retry_start=%d",
			submit.FinishedAtMS, replay.StartedAtMS)
	}
	if replay.FinishedAtMS > query.StartedAtMS {
		return fmt.Errorf("k6 client reply loss retry did not finish before query: retry_finish=%d query_start=%d",
			replay.FinishedAtMS, query.StartedAtMS)
	}
	return nil
}

func k6ClientReplyLossRequireK6Order(t *testing.T, submit, replay, query k6RecoveryRecord) {
	t.Helper()
	if err := k6ClientReplyLossK6OrderError(submit, replay, query); err != nil {
		t.Fatal(err)
	}
}

// k6ClientReplyLossRequireProxyOrder proves causal order inside the same proxy:
// the first upstream response was fully received before the retry request
// started, and the retry response was fully received before the query request
// started. Both sides of each comparison come from the same time.Now clock at
// nanosecond resolution; no k6 millisecond value is mixed in here.
func k6ClientReplyLossRequireProxyOrder(t *testing.T, first, second, third clientReplyLossProxyExchange) {
	t.Helper()
	if err := clientReplyLossProxyOrderError(first, second, third); err != nil {
		t.Fatal(err)
	}
}

func k6ClientReplyLossRequireProxySwallow(t *testing.T, exchange clientReplyLossProxyExchange, businessOrderNo string) {
	t.Helper()
	if !exchange.Target || !exchange.Swallowed || exchange.UpstreamStatus != http.StatusCreated ||
		!exchange.UpstreamBodyComplete || exchange.UpstreamBodyBytes <= 0 ||
		exchange.UpstreamBodySHA256 == "" || !exchange.UpstreamParseOK ||
		exchange.UpstreamContentType != "application/json" ||
		exchange.UpstreamOrderNo != businessOrderNo || exchange.UpstreamAmount == nil ||
		*exchange.UpstreamAmount != k6RecoveryTargetAmount ||
		exchange.UpstreamCurrency != k6RecoveryCurrency ||
		exchange.UpstreamResult != string(payment.ResultSucceeded) ||
		!exchange.UpstreamConfirmedAt || payment.ValidateUUIDv4(exchange.UpstreamPaymentID) != nil ||
		payment.ValidateUUIDv4(exchange.UpstreamRequestID) != nil {
		t.Fatalf("k6 client reply loss proxy did not capture the real target 201 SUCCEEDED: %+v", exchange)
	}
	if exchange.DownstreamStatus != 0 || exchange.DownstreamBodyBytes != 0 ||
		!exchange.Hijacked || !exchange.Closed || exchange.Failure != "" {
		t.Fatalf("k6 client reply loss proxy did not send zero bytes before reset: %+v", exchange)
	}
}

func k6ClientReplyLossRequireProxyPass(t *testing.T, exchange clientReplyLossProxyExchange, status int, businessOrderNo, paymentID string) {
	t.Helper()
	if !exchange.Target || exchange.Swallowed || exchange.UpstreamStatus != status ||
		exchange.DownstreamStatus != status || exchange.DownstreamBodyBytes <= 0 ||
		!exchange.UpstreamBodyComplete || !exchange.UpstreamParseOK ||
		exchange.UpstreamContentType != "application/json" ||
		exchange.UpstreamOrderNo != businessOrderNo || exchange.UpstreamPaymentID != paymentID ||
		exchange.UpstreamAmount == nil || *exchange.UpstreamAmount != k6RecoveryTargetAmount ||
		exchange.UpstreamCurrency != k6RecoveryCurrency ||
		exchange.UpstreamResult != string(payment.ResultSucceeded) ||
		!exchange.UpstreamConfirmedAt || exchange.Failure != "" {
		t.Fatalf("k6 client reply loss proxy pass-through mismatch: %+v", exchange)
	}
}

func k6ClientReplyLossRequireWindow(t *testing.T, submit, replay, query k6RecoveryRecord, background []k6RecoveryRecord) map[string]any {
	t.Helper()
	if len(background) != k6RecoveryBackgroundPlan {
		t.Fatalf("k6 client reply loss background window record count mismatch: %d", len(background))
	}
	minStart, maxEnd := background[0].StartedAtMS, background[0].FinishedAtMS
	beforeFault, afterQuery, overlapping := false, false, 0
	for _, record := range background {
		if record.StartedAtMS == 0 || record.FinishedAtMS < record.StartedAtMS {
			t.Fatal("k6 client reply loss background record timestamps are invalid")
		}
		if record.StartedAtMS < minStart {
			minStart = record.StartedAtMS
		}
		if record.FinishedAtMS > maxEnd {
			maxEnd = record.FinishedAtMS
		}
		if record.FinishedAtMS <= submit.StartedAtMS {
			beforeFault = true
		}
		if record.StartedAtMS >= query.FinishedAtMS {
			afterQuery = true
		}
		if record.StartedAtMS <= query.FinishedAtMS && record.FinishedAtMS >= submit.StartedAtMS {
			overlapping++
		}
	}
	if submit.StartedAtMS < minStart || submit.FinishedAtMS > maxEnd ||
		replay.StartedAtMS < minStart || replay.FinishedAtMS > maxEnd ||
		query.StartedAtMS < minStart || query.FinishedAtMS > maxEnd {
		t.Fatal("k6 client reply loss target fault/retry is outside the observed background window")
	}
	if submit.FinishedAtMS > replay.StartedAtMS || replay.FinishedAtMS > query.StartedAtMS {
		t.Fatal("k6 client reply loss fault, retry and query were not sequential")
	}
	if !beforeFault || !afterQuery {
		t.Fatalf("k6 client reply loss fault/retry was not bracketed by real background traffic: before=%t after=%t overlapping=%d",
			beforeFault, afterQuery, overlapping)
	}
	return map[string]any{
		"background_start_ms":            minStart,
		"background_end_ms":              maxEnd,
		"fault_start_ms":                 submit.StartedAtMS,
		"fault_end_ms":                   submit.FinishedAtMS,
		"retry_start_ms":                 replay.StartedAtMS,
		"retry_end_ms":                   replay.FinishedAtMS,
		"query_start_ms":                 query.StartedAtMS,
		"query_end_ms":                   query.FinishedAtMS,
		"background_before_fault":        beforeFault,
		"background_after_query":         afterQuery,
		"background_overlapping_records": overlapping,
	}
}

func k6ClientReplyLossRequireTargetFacts(t *testing.T, pool *pgxpool.Pool, clientID, businessOrderNo, orderID, submitRequestID, replayRequestID, queryRequestID string) (us1OrderState, us1MockState, []us3Record) {
	t.Helper()
	order := us1ReadOrderState(t, pool, clientID, businessOrderNo)
	if order.ID != orderID || order.ClientID != clientID ||
		order.BusinessOrderNo != businessOrderNo ||
		order.Amount != k6RecoveryTargetAmount ||
		order.Currency != k6RecoveryCurrency || order.Result != string(payment.ResultSucceeded) ||
		order.MockTransactionID == "" || order.ConfirmedAt == nil ||
		payment.ValidateUUIDv4(order.MockTransactionID) != nil ||
		order.RegisteredAt.Location() != time.UTC ||
		order.ConfirmedAt.Location() != time.UTC {
		t.Fatal("k6 client reply loss target order is not a confirmed SUCCEEDED fact")
	}
	mockTransaction := us1ReadMockState(t, pool, orderID)
	k6RecoveryRequireMockFact(t, mockTransaction, orderID)
	if order.MockTransactionID != mockTransaction.ID ||
		mockTransaction.ID == orderID ||
		mockTransaction.ProcessedAt.Location() != time.UTC ||
		payment.ValidateUUIDv4(mockTransaction.ID) != nil {
		t.Fatal("k6 client reply loss target order Mock transaction id mismatch")
	}
	records := us3ReadRecords(t, pool, orderID)
	if len(records) != 1 {
		t.Fatalf("k6 client reply loss target handling record count mismatch: %d", len(records))
	}
	record, found := us3FindRecordByRequest(records, "PAYMENT", submitRequestID)
	if !found || record.Decision != "ACCEPT_CONFIRMATION" ||
		record.ResultBefore != "UNKNOWN" || record.ResultAfter != "SUCCEEDED" ||
		record.ReasonCode != "" {
		t.Fatal("k6 client reply loss target PAYMENT record mismatch")
	}
	if record.Evidence.PlatformReferenceID == nil || *record.Evidence.PlatformReferenceID != orderID ||
		record.Evidence.MockTransactionID == nil || *record.Evidence.MockTransactionID != mockTransaction.ID ||
		record.Evidence.Amount == nil || *record.Evidence.Amount != k6RecoveryTargetAmount ||
		record.Evidence.Currency == nil || *record.Evidence.Currency != k6RecoveryCurrency ||
		record.Evidence.Result == nil || *record.Evidence.Result != "SUCCEEDED" ||
		len(record.Evidence.Differences) != 0 {
		t.Fatal("k6 client reply loss target PAYMENT evidence mismatch")
	}
	for _, requestID := range []string{replayRequestID, queryRequestID} {
		for _, source := range []string{"PAYMENT", "QUERY"} {
			if _, found := us3FindRecordByRequest(records, source, requestID); found {
				t.Fatal("k6 client reply loss target retry/query wrote a handling record")
			}
		}
	}
	return order, mockTransaction, records
}

func k6ClientReplyLossRequireMockCalls(t *testing.T, counter *clientReplyLossMockCounter, expected map[string]bool, targetID string) k6ClientReplyLossMockCallAudit {
	t.Helper()
	counts := counter.Snapshot()
	if len(counts) != len(expected) {
		t.Fatalf("k6 client reply loss Mock pay unique-order count mismatch: got %d want %d", len(counts), len(expected))
	}
	total := 0
	for id := range expected {
		count, ok := counts[id]
		if !ok {
			t.Fatalf("k6 client reply loss Mock pay call missing for order %s", id)
		}
		if count != 1 {
			t.Fatalf("k6 client reply loss Mock pay call count for order %s is %d, want 1", id, count)
		}
		total += count
	}
	for id, count := range counts {
		if !expected[id] {
			t.Fatalf("k6 client reply loss Mock pay call for unexpected order %s", id)
		}
		if count != 1 {
			t.Fatalf("k6 client reply loss Mock pay call count for order %s is %d, want 1", id, count)
		}
	}
	if total != len(expected) {
		t.Fatalf("k6 client reply loss Mock pay total mismatch: got %d want %d", total, len(expected))
	}
	if counts[targetID] != 1 {
		t.Fatalf("k6 client reply loss target Mock pay call count is %d, want exactly 1", counts[targetID])
	}
	ids := make([]string, 0, len(expected))
	for id := range expected {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	digest := clientReplyLossDigest([]byte(strings.Join(ids, "\n")))
	return k6ClientReplyLossMockCallAudit{
		ExpectedOrders: len(expected),
		UniqueOrders:   len(counts),
		TotalCalls:     total,
		TargetCalls:    counts[targetID],
		PlanDigest:     digest,
	}
}

func k6ClientReplyLossCountClient(t *testing.T, pool *pgxpool.Pool, clientID string) [3]int {
	t.Helper()
	orders, mocks, handling := us1CountBusinessRows(t, pool, clientID)
	return [3]int{orders, mocks, handling}
}

func k6ClientReplyLossAppEvidence(host *k6ClientReplyLossHost) map[string]any {
	return map[string]any{
		"kind":              "in_process_real_router_store_submitter_query_mock",
		"address":           host.addr,
		"same_instance":     true,
		"deployment_binary": false,
		"test_mode":         "off",
	}
}

func k6ClientReplyLossDatabasePassword(pool *pgxpool.Pool) string {
	if pool == nil || pool.Config() == nil || pool.Config().ConnConfig == nil {
		return ""
	}
	return pool.Config().ConnConfig.Password
}

func k6ClientReplyLossWriteEvidence(t *testing.T, root, name string, value any, apiKey, databasePassword string) {
	t.Helper()
	k6RecoveryWriteEvidence(t, root, name, value)
	data, err := os.ReadFile(filepath.Join(root, name+".json"))
	if err != nil {
		t.Fatalf("k6 client reply loss evidence readback failed")
	}
	if apiKey != "" && bytes.Contains(data, []byte(apiKey)) {
		t.Fatal("k6 client reply loss evidence captured the API key")
	}
	if databasePassword != "" && bytes.Contains(data, []byte(databasePassword)) {
		t.Fatal("k6 client reply loss evidence captured the database password")
	}
	var decoded any
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatal("k6 client reply loss evidence is not valid JSON")
	}
}

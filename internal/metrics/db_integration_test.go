//go:build metricsintegration

package metrics_test

// Focused real-PostgreSQL checks for the four P0 database histograms. The test
// requires one isolated database supplied through
// PAYMENT_HUB_METRICS_TEST_DATABASE_URL; it never reads a shared/global pool
// and never starts Docker itself. The verification command applies the three
// migrations to that database before running this root.
//
// This file is intentionally not guarded by an integration build tag so the
// CI metadata contract selects it. It remains a manual opt-in: without the
// dedicated environment variable the root skips and the default test run opens
// no database.

import (
	"context"
	"errors"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"

	"payment-hub/internal/metrics"
	"payment-hub/internal/mock"
	"payment-hub/internal/payment"
	"payment-hub/internal/postgres"
)

const (
	metricsIntegrationDatabaseEnv = "PAYMENT_HUB_METRICS_TEST_DATABASE_URL"
	metricsIntegrationAppName     = "payment_hub_metrics_integration"
	metricsIntegrationBudget      = 5 * time.Second
)

func TestDBMetricsIntegration(t *testing.T) {
	dsn := metricsIntegrationDSN(t)

	t.Run("pool_exhaustion_cancel_implicit_and_hold", func(t *testing.T) {
		testPoolExhaustionAndImplicitAcquire(t, dsn)
	})
	t.Run("transaction_excludes_acquire_wait", func(t *testing.T) {
		testTransactionExcludesAcquireWait(t, dsn)
	})
	t.Run("lock_wait_distinguishes_transaction_and_commit", func(t *testing.T) {
		testLockWaitDistinguishesTransactionAndCommit(t, dsn)
	})
	t.Run("mock_payment_committed_and_duplicate_not_counted", func(t *testing.T) {
		testMockPaymentCommitted(t, dsn)
	})
	t.Run("commit_failure_rollback_and_begin_failure", func(t *testing.T) {
		testTransactionFailures(t, dsn)
	})
}

func metricsIntegrationDSN(t *testing.T) string {
	t.Helper()
	raw := os.Getenv(metricsIntegrationDatabaseEnv)
	if raw == "" {
		t.Skipf("%s is required for the focused database metrics integration test", metricsIntegrationDatabaseEnv)
	}
	parsed, err := url.Parse(raw)
	if err != nil || (parsed.Scheme != "postgres" && parsed.Scheme != "postgresql") {
		t.Fatalf("%s is not a postgres URL", metricsIntegrationDatabaseEnv)
	}
	host := parsed.Hostname()
	if host != "127.0.0.1" && host != "::1" && !strings.EqualFold(host, "localhost") {
		t.Fatalf("%s must target a loopback host", metricsIntegrationDatabaseEnv)
	}
	if parsed.Port() == "" || parsed.Path == "" || parsed.Path == "/" {
		t.Fatalf("%s must include an explicit port and database", metricsIntegrationDatabaseEnv)
	}
	return raw
}

func openMetricsIntegrationPool(t *testing.T, dsn string, maxConns int32, appName string) (*pgxpool.Pool, *metrics.DBMetrics, *prometheus.Registry) {
	t.Helper()
	config, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatalf("parse integration pool config: %v", err)
	}
	config.MaxConns = maxConns
	config.MinConns = 0
	if config.ConnConfig.RuntimeParams == nil {
		config.ConnConfig.RuntimeParams = map[string]string{}
	}
	config.ConnConfig.RuntimeParams["search_path"] = "public"
	config.ConnConfig.RuntimeParams["application_name"] = appName
	dbMetrics := metrics.NewDBMetrics()
	config.ConnConfig.Tracer = dbMetrics

	ctx, cancel := context.WithTimeout(context.Background(), metricsIntegrationBudget)
	defer cancel()
	pool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		t.Fatalf("create integration pool: %v", err)
	}
	t.Cleanup(pool.Close)
	registry := prometheus.NewRegistry()
	dbMetrics.Register(registry)
	return pool, dbMetrics, registry
}

func openDirectConnection(t *testing.T, dsn, appName string) *pgx.Conn {
	t.Helper()
	config, err := pgx.ParseConfig(dsn)
	if err != nil {
		t.Fatalf("parse direct connection config: %v", err)
	}
	if config.RuntimeParams == nil {
		config.RuntimeParams = map[string]string{}
	}
	config.RuntimeParams["search_path"] = "public"
	config.RuntimeParams["application_name"] = appName
	ctx, cancel := context.WithTimeout(context.Background(), metricsIntegrationBudget)
	defer cancel()
	conn, err := pgx.ConnectConfig(ctx, config)
	if err != nil {
		t.Fatalf("connect direct integration connection: %v", err)
	}
	t.Cleanup(func() {
		closeCtx, closeCancel := context.WithTimeout(context.Background(), metricsIntegrationBudget)
		defer closeCancel()
		_ = conn.Close(closeCtx)
	})
	return conn
}

func metricsIntegrationHistogram(t *testing.T, registry *prometheus.Registry, name string, labels map[string]string) (uint64, float64) {
	t.Helper()
	families, err := registry.Gather()
	if err != nil {
		t.Fatalf("gather integration registry: %v", err)
	}
	for _, family := range families {
		if family.GetName() != name {
			continue
		}
		for _, metric := range family.GetMetric() {
			matched := len(metric.GetLabel()) == len(labels)
			for _, pair := range metric.GetLabel() {
				if labels[pair.GetName()] != pair.GetValue() {
					matched = false
					break
				}
			}
			if matched {
				histogram := metric.GetHistogram()
				return histogram.GetSampleCount(), histogram.GetSampleSum()
			}
		}
	}
	return 0, 0
}

func metricsIntegrationHistogramTotal(t *testing.T, registry *prometheus.Registry, name string) uint64 {
	t.Helper()
	families, err := registry.Gather()
	if err != nil {
		t.Fatalf("gather integration registry: %v", err)
	}
	for _, family := range families {
		if family.GetName() != name {
			continue
		}
		var total uint64
		for _, metric := range family.GetMetric() {
			total += metric.GetHistogram().GetSampleCount()
		}
		return total
	}
	return 0
}

func requireHistogramAtLeast(t *testing.T, registry *prometheus.Registry, name string, labels map[string]string, minCount uint64, minSum float64) {
	t.Helper()
	count, sum := metricsIntegrationHistogram(t, registry, name, labels)
	if count < minCount {
		t.Fatalf("%s%v count = %d, want at least %d", name, labels, count, minCount)
	}
	if sum < minSum {
		t.Fatalf("%s%v sum = %v, want at least %v", name, labels, sum, minSum)
	}
}

func histogramDelta(t *testing.T, registry *prometheus.Registry, name string, labels map[string]string, beforeCount uint64, beforeSum float64) (uint64, float64) {
	t.Helper()
	afterCount, afterSum := metricsIntegrationHistogram(t, registry, name, labels)
	if afterCount < beforeCount || afterSum < beforeSum {
		t.Fatalf("%s%v moved backwards", name, labels)
	}
	return afterCount - beforeCount, afterSum - beforeSum
}

func newMetricsOrder(t *testing.T, pool *pgxpool.Pool) (payment.PaymentOrderID, string, string) {
	t.Helper()
	orderID := payment.PaymentOrderID(payment.NewUUIDv4())
	clientID := "metrics-client-" + payment.NewUUIDv4()[:8]
	businessOrderNo := "metrics-order-" + payment.NewUUIDv4()[:8]
	ctx, cancel := context.WithTimeout(context.Background(), metricsIntegrationBudget)
	defer cancel()
	_, err := pool.Exec(ctx, `INSERT INTO payment_orders
		(id, client_id, business_order_no, amount, currency, result, registered_at)
		VALUES ($1, $2, $3, 1234, 'CNY', 'UNKNOWN', $4)`,
		string(orderID), clientID, businessOrderNo, time.Now().UTC().Truncate(time.Microsecond))
	if err != nil {
		t.Fatalf("insert integration order: %v", err)
	}
	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), metricsIntegrationBudget)
		defer cleanupCancel()
		_, _ = pool.Exec(cleanupCtx, `DELETE FROM result_handling_records WHERE payment_order_id = $1`, string(orderID))
		_, _ = pool.Exec(cleanupCtx, `DELETE FROM payment_orders WHERE id = $1`, string(orderID))
	})
	return orderID, clientID, businessOrderNo
}

func newMetricsKeepUnknownObservation(orderID payment.PaymentOrderID, clientID string) payment.Observation {
	code := "NO_MATCH"
	return payment.Observation{
		ID:             payment.ResultHandlingRecordID(payment.NewUUIDv4()),
		PaymentOrderID: orderID,
		ClientID:       clientID,
		RequestID:      payment.RequestID(payment.NewUUIDv4()),
		Source:         payment.SourceQuery,
		ObservedAt:     time.Now().UTC().Truncate(time.Microsecond),
		Reason:         &payment.Reason{Code: code},
	}
}

func testPoolExhaustionAndImplicitAcquire(t *testing.T, dsn string) {
	pool, _, registry := openMetricsIntegrationPool(t, dsn, 1, metricsIntegrationAppName+"_pool")
	ctx, cancel := context.WithTimeout(context.Background(), metricsIntegrationBudget)
	defer cancel()
	if err := pool.Ping(ctx); err != nil {
		t.Fatalf("warm integration pool: %v", err)
	}
	holdCountBefore, holdSumBefore := metricsIntegrationHistogram(t, registry, "payment_hub_db_pool_hold_duration_seconds", nil)

	conn, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatalf("acquire held connection: %v", err)
	}
	t.Cleanup(conn.Release)

	timeoutCtx, timeoutCancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
	start := time.Now()
	_, err = pool.Acquire(timeoutCtx)
	timeoutElapsed := time.Since(start)
	timeoutCancel()
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("exhausted pool timeout err = %v, want DeadlineExceeded", err)
	}
	if timeoutElapsed < 60*time.Millisecond {
		t.Fatalf("exhausted pool timeout waited %v, want at least 60ms", timeoutElapsed)
	}

	cancelCtx, cancelAcquire := context.WithCancel(context.Background())
	timer := time.AfterFunc(40*time.Millisecond, cancelAcquire)
	start = time.Now()
	_, err = pool.Acquire(cancelCtx)
	cancelElapsed := time.Since(start)
	if !timer.Stop() {
		<-cancelCtx.Done()
	}
	cancelAcquire()
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("exhausted pool cancel err = %v, want Canceled", err)
	}
	if cancelElapsed < 30*time.Millisecond {
		t.Fatalf("exhausted pool cancel waited %v, want at least 30ms", cancelElapsed)
	}

	conn.Release()

	var value int
	if err := pool.QueryRow(ctx, `SELECT 1`).Scan(&value); err != nil {
		t.Fatalf("implicit QueryRow acquire: %v", err)
	}
	if value != 1 {
		t.Fatalf("implicit QueryRow value = %d, want 1", value)
	}

	requireHistogramAtLeast(t, registry, "payment_hub_db_pool_acquire_duration_seconds", map[string]string{
		"result": "timeout",
	}, 1, 0.06)
	requireHistogramAtLeast(t, registry, "payment_hub_db_pool_acquire_duration_seconds", map[string]string{
		"result": "canceled",
	}, 1, 0.03)
	okCount, okSum := metricsIntegrationHistogram(t, registry, "payment_hub_db_pool_acquire_duration_seconds", map[string]string{
		"result": "ok",
	})
	if okCount < 3 || okSum <= 0 {
		t.Fatalf("ok acquire count/sum = %d/%v, want at least 3 and >0", okCount, okSum)
	}

	holdCount, holdSum := histogramDelta(t, registry, "payment_hub_db_pool_hold_duration_seconds", nil, holdCountBefore, holdSumBefore)
	if holdCount < 1 || holdSum < 0.1 {
		t.Fatalf("hold after releasing the exhausted-pool connection = %d/%v, want at least 1 and 100ms", holdCount, holdSum)
	}
	if got := pool.Stat().MaxConns(); got != 1 {
		t.Fatalf("max connections = %d, want the single controlled pool of 1", got)
	}
}

func testTransactionExcludesAcquireWait(t *testing.T, dsn string) {
	pool, dbMetrics, registry := openMetricsIntegrationPool(t, dsn, 1, metricsIntegrationAppName+"_txn_acquire")
	ctx, cancel := context.WithTimeout(context.Background(), metricsIntegrationBudget)
	defer cancel()
	if err := pool.Ping(ctx); err != nil {
		t.Fatalf("warm integration pool: %v", err)
	}
	beginStarted := make(chan struct{})
	signalingDB := &beginSignalDB{pool: pool, began: beginStarted}
	store := postgres.NewStoreWithMetrics(signalingDB, postgres.NewHooks(nil), dbMetrics)

	conn, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatalf("acquire blocking connection: %v", err)
	}
	t.Cleanup(conn.Release)
	acquireBefore, acquireSumBefore := metricsIntegrationHistogram(t, registry, "payment_hub_db_pool_acquire_duration_seconds", map[string]string{
		"result": "ok",
	})
	transactionBefore, transactionSumBefore := metricsIntegrationHistogram(t, registry, "payment_hub_db_transaction_duration_seconds", map[string]string{
		"operation": "register_order",
		"result":    "committed",
	})
	commitBefore, commitSumBefore := metricsIntegrationHistogram(t, registry, "payment_hub_db_commit_duration_seconds", map[string]string{
		"operation": "register_order",
		"result":    "ok",
	})

	type registerResult struct {
		result payment.RegisterOrderResult
		err    error
	}
	input := payment.RegisterOrderInput{
		ClientID:        "metrics-client-" + payment.NewUUIDv4()[:8],
		BusinessOrderNo: "metrics-order-" + payment.NewUUIDv4()[:8],
		Amount:          1234,
		Currency:        "CNY",
	}
	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), metricsIntegrationBudget)
		defer cleanupCancel()
		_, _ = pool.Exec(cleanupCtx, `DELETE FROM result_handling_records WHERE payment_order_id IN
			(SELECT id FROM payment_orders WHERE client_id = $1 AND business_order_no = $2)`, input.ClientID, input.BusinessOrderNo)
		_, _ = pool.Exec(cleanupCtx, `DELETE FROM payment_orders WHERE client_id = $1 AND business_order_no = $2`, input.ClientID, input.BusinessOrderNo)
	})
	done := make(chan registerResult, 1)
	go func() {
		result, registerErr := store.RegisterOrder(ctx, input)
		done <- registerResult{result: result, err: registerErr}
	}()
	select {
	case <-beginStarted:
	case <-time.After(metricsIntegrationBudget):
		t.Fatal("registration did not start its BeginTx acquire")
	}

	time.Sleep(250 * time.Millisecond)
	conn.Release()
	var registered registerResult
	select {
	case registered = <-done:
	case <-time.After(metricsIntegrationBudget):
		t.Fatal("registration did not finish after releasing the pool")
	}
	if registered.err != nil {
		t.Fatalf("registration with delayed acquire: %v", registered.err)
	}
	if registered.result.Outcome != payment.RegisterOutcomeCreated {
		t.Fatalf("registration outcome = %s, want created", registered.result.Outcome)
	}

	acquireCount, acquireSum := histogramDelta(t, registry, "payment_hub_db_pool_acquire_duration_seconds", map[string]string{
		"result": "ok",
	}, acquireBefore, acquireSumBefore)
	transactionCount, transactionSum := histogramDelta(t, registry, "payment_hub_db_transaction_duration_seconds", map[string]string{
		"operation": "register_order",
		"result":    "committed",
	}, transactionBefore, transactionSumBefore)
	commitCount, commitSum := histogramDelta(t, registry, "payment_hub_db_commit_duration_seconds", map[string]string{
		"operation": "register_order",
		"result":    "ok",
	}, commitBefore, commitSumBefore)
	if acquireCount != 1 || acquireSum < 0.2 {
		t.Fatalf("transaction acquire count/sum = %d/%v, want 1 and at least 200ms", acquireCount, acquireSum)
	}
	if transactionCount != 1 || transactionSum <= 0 {
		t.Fatalf("transaction count/sum = %d/%v, want 1 and >0", transactionCount, transactionSum)
	}
	if transactionSum >= acquireSum {
		t.Fatalf("transaction duration %v must exclude the %v acquire wait", transactionSum, acquireSum)
	}
	if commitCount != 1 || commitSum <= 0 {
		t.Fatalf("commit count/sum = %d/%v, want 1 and >0", commitCount, commitSum)
	}
}

func testLockWaitDistinguishesTransactionAndCommit(t *testing.T, dsn string) {
	pool, dbMetrics, registry := openMetricsIntegrationPool(t, dsn, 1, metricsIntegrationAppName+"_lock")
	ctx, cancel := context.WithTimeout(context.Background(), metricsIntegrationBudget)
	defer cancel()
	if err := pool.Ping(ctx); err != nil {
		t.Fatalf("warm integration pool: %v", err)
	}
	store := postgres.NewStoreWithMetrics(pool, postgres.NewHooks(nil), dbMetrics)

	orderID, clientID, _ := newMetricsOrder(t, pool)
	blocker := openDirectConnection(t, dsn, metricsIntegrationAppName+"_blocker")
	blockerTx, err := blocker.Begin(ctx)
	if err != nil {
		t.Fatalf("begin blocker transaction: %v", err)
	}
	if _, err := blockerTx.Exec(ctx, `SELECT id FROM payment_orders WHERE id = $1 AND client_id = $2 FOR UPDATE`, string(orderID), clientID); err != nil {
		_ = blockerTx.Rollback(ctx)
		t.Fatalf("lock integration order: %v", err)
	}

	observation := newMetricsKeepUnknownObservation(orderID, clientID)
	transactionBefore, transactionSumBefore := metricsIntegrationHistogram(t, registry, "payment_hub_db_transaction_duration_seconds", map[string]string{
		"operation": "save_observation",
		"result":    "committed",
	})
	commitBefore, commitSumBefore := metricsIntegrationHistogram(t, registry, "payment_hub_db_commit_duration_seconds", map[string]string{
		"operation": "save_observation",
		"result":    "ok",
	})
	holdCountBefore, holdSumBefore := metricsIntegrationHistogram(t, registry, "payment_hub_db_pool_hold_duration_seconds", nil)

	type saveResult struct {
		result payment.SaveObservationResult
		err    error
	}
	done := make(chan saveResult, 1)
	go func() {
		result, saveErr := store.SaveObservation(ctx, observation)
		done <- saveResult{result: result, err: saveErr}
	}()

	deadline := time.Now().Add(2 * time.Second)
	waiting := 0
	for time.Now().Before(deadline) {
		if err := blockerTx.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity
			WHERE application_name = $1 AND wait_event_type = 'Lock'`,
			metricsIntegrationAppName+"_lock").Scan(&waiting); err != nil {
			_ = blockerTx.Rollback(ctx)
			t.Fatalf("inspect waiting save query: %v", err)
		}
		if waiting > 0 {
			break
		}
		time.Sleep(2 * time.Millisecond)
	}
	if waiting == 0 {
		_ = blockerTx.Rollback(ctx)
		t.Fatal("save_observation did not wait on the controlled row lock")
	}
	time.Sleep(300 * time.Millisecond)
	if err := blockerTx.Commit(ctx); err != nil {
		t.Fatalf("commit blocker transaction: %v", err)
	}

	var saved saveResult
	select {
	case saved = <-done:
	case <-time.After(metricsIntegrationBudget):
		t.Fatal("save_observation did not finish after releasing the row lock")
	}
	if saved.err != nil {
		t.Fatalf("save_observation with lock wait: %v", saved.err)
	}
	if saved.result.Record.ID != observation.ID {
		t.Fatalf("saved record = %s, want %s", saved.result.Record.ID, observation.ID)
	}

	transactionCount, transactionSum := histogramDelta(t, registry, "payment_hub_db_transaction_duration_seconds", map[string]string{
		"operation": "save_observation",
		"result":    "committed",
	}, transactionBefore, transactionSumBefore)
	commitCount, commitSum := histogramDelta(t, registry, "payment_hub_db_commit_duration_seconds", map[string]string{
		"operation": "save_observation",
		"result":    "ok",
	}, commitBefore, commitSumBefore)
	holdCount, holdSum := histogramDelta(t, registry, "payment_hub_db_pool_hold_duration_seconds", nil, holdCountBefore, holdSumBefore)
	if transactionCount != 1 || transactionSum < 0.25 {
		t.Fatalf("save transaction count/sum = %d/%v, want 1 and at least 250ms lock wait", transactionCount, transactionSum)
	}
	if commitCount != 1 || commitSum <= 0 {
		t.Fatalf("save commit count/sum = %d/%v, want 1 and >0", commitCount, commitSum)
	}
	if transactionSum-commitSum < 0.25 {
		t.Fatalf("transaction %v minus commit %v = %v, want at least the 250ms lock wait", transactionSum, commitSum, transactionSum-commitSum)
	}
	if holdCount < 2 || holdSum < transactionSum {
		t.Fatalf("save hold count/sum = %d/%v, want at least 2 and at least the transaction time", holdCount, holdSum)
	}
}

func testMockPaymentCommitted(t *testing.T, dsn string) {
	pool, dbMetrics, registry := openMetricsIntegrationPool(t, dsn, 1, metricsIntegrationAppName+"_mock")
	ctx, cancel := context.WithTimeout(context.Background(), metricsIntegrationBudget)
	defer cancel()
	channel := mock.NewChannelWithMetrics(pool, mock.NewHooks(nil), dbMetrics)
	reference := payment.PaymentOrderID(payment.NewUUIDv4())
	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), metricsIntegrationBudget)
		defer cleanupCancel()
		_, _ = pool.Exec(cleanupCtx, `DELETE FROM mock_transactions WHERE platform_reference_id = $1`, string(reference))
	})

	request := payment.MockPaymentRequest{
		PlatformReferenceID: reference,
		Amount:              1234,
		Currency:            "CNY",
	}
	transaction, err := channel.Pay(ctx, request)
	if err != nil {
		t.Fatalf("mock payment: %v", err)
	}
	if transaction.Result != payment.ResultSucceeded {
		t.Fatalf("mock result = %s, want SUCCEEDED", transaction.Result)
	}
	requireHistogramAtLeast(t, registry, "payment_hub_db_transaction_duration_seconds", map[string]string{
		"operation": "mock_payment",
		"result":    "committed",
	}, 1, 0)
	requireHistogramAtLeast(t, registry, "payment_hub_db_commit_duration_seconds", map[string]string{
		"operation": "mock_payment",
		"result":    "ok",
	}, 1, 0)

	duplicate, err := channel.Pay(ctx, request)
	if err != nil {
		t.Fatalf("duplicate mock payment: %v", err)
	}
	if duplicate.ID != transaction.ID {
		t.Fatalf("duplicate mock transaction = %s, want %s", duplicate.ID, transaction.ID)
	}
	count, _ := metricsIntegrationHistogram(t, registry, "payment_hub_db_transaction_duration_seconds", map[string]string{
		"operation": "mock_payment",
		"result":    "committed",
	})
	if count != 1 {
		t.Fatalf("mock_payment committed count = %d, want 1 after duplicate reuse", count)
	}
}

// beginSignalDB proves the acquire attempt has started before the test releases
// the only pool connection. It never changes transaction or query behavior.
type beginSignalDB struct {
	pool  *pgxpool.Pool
	began chan struct{}
	once  sync.Once
}

func (db *beginSignalDB) BeginTx(ctx context.Context, options pgx.TxOptions) (pgx.Tx, error) {
	db.once.Do(func() { close(db.began) })
	return db.pool.BeginTx(ctx, options)
}

func (db *beginSignalDB) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	return db.pool.QueryRow(ctx, sql, args...)
}

type faultDB struct {
	pool *pgxpool.Pool

	beginAfterAcquireErr error
	commitErr            error
	commitReal           bool
	rollbackErr          error
	rollbackReal         bool
}

func (db *faultDB) BeginTx(ctx context.Context, options pgx.TxOptions) (pgx.Tx, error) {
	if db.beginAfterAcquireErr != nil {
		conn, err := db.pool.Acquire(ctx)
		if err != nil {
			return nil, err
		}
		conn.Release()
		return nil, db.beginAfterAcquireErr
	}
	tx, err := db.pool.BeginTx(ctx, options)
	if err != nil {
		return nil, err
	}
	return &faultTx{Tx: tx, db: db}, nil
}

func (db *faultDB) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	return db.pool.QueryRow(ctx, sql, args...)
}

type faultTx struct {
	pgx.Tx
	db *faultDB
}

func (tx *faultTx) Commit(ctx context.Context) error {
	if tx.db.commitReal {
		if err := tx.Tx.Commit(ctx); err != nil {
			return err
		}
		return tx.db.commitErr
	}
	if tx.db.commitErr != nil {
		return tx.db.commitErr
	}
	return tx.Tx.Commit(ctx)
}

func (tx *faultTx) Rollback(ctx context.Context) error {
	if tx.db.rollbackReal {
		if err := tx.Tx.Rollback(ctx); err != nil {
			return err
		}
		return tx.db.rollbackErr
	}
	if tx.db.rollbackErr != nil {
		return tx.db.rollbackErr
	}
	return tx.Tx.Rollback(ctx)
}

func testTransactionFailures(t *testing.T, dsn string) {
	t.Run("commit failure records one commit_error", func(t *testing.T) {
		pool, dbMetrics, registry := openMetricsIntegrationPool(t, dsn, 1, metricsIntegrationAppName+"_commit_fail")
		db := &faultDB{
			pool:       pool,
			commitReal: true,
			commitErr:  errors.New("synthetic commit reply failure"),
		}
		store := postgres.NewStoreWithMetrics(db, postgres.NewHooks(nil), dbMetrics)
		ctx, cancel := context.WithTimeout(context.Background(), metricsIntegrationBudget)
		defer cancel()

		clientID := "metrics-client-" + payment.NewUUIDv4()[:8]
		businessOrderNo := "metrics-order-" + payment.NewUUIDv4()[:8]
		result, err := store.RegisterOrder(ctx, payment.RegisterOrderInput{
			ClientID:        clientID,
			BusinessOrderNo: businessOrderNo,
			Amount:          1234,
			Currency:        "CNY",
		})
		if !errors.Is(err, payment.ErrIndeterminate) {
			t.Fatalf("commit failure err = %v, want ErrIndeterminate", err)
		}
		if result.Order.ID != "" {
			t.Fatal("commit failure returned an order")
		}

		var orderID string
		if err := pool.QueryRow(ctx, `SELECT id::text FROM payment_orders WHERE client_id = $1 AND business_order_no = $2`, clientID, businessOrderNo).Scan(&orderID); err != nil {
			t.Fatalf("read committed row after synthetic commit failure: %v", err)
		}
		t.Cleanup(func() {
			cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), metricsIntegrationBudget)
			defer cleanupCancel()
			_, _ = pool.Exec(cleanupCtx, `DELETE FROM result_handling_records WHERE payment_order_id = $1`, orderID)
			_, _ = pool.Exec(cleanupCtx, `DELETE FROM payment_orders WHERE id = $1`, orderID)
		})

		transactionCount, _ := metricsIntegrationHistogram(t, registry, "payment_hub_db_transaction_duration_seconds", map[string]string{
			"operation": "register_order",
			"result":    "commit_error",
		})
		totalCount := metricsIntegrationHistogramTotal(t, registry, "payment_hub_db_transaction_duration_seconds")
		if transactionCount != 1 || totalCount != 1 {
			t.Fatalf("commit_error observations = %d, total = %d, want 1 and 1", transactionCount, totalCount)
		}
		requireHistogramAtLeast(t, registry, "payment_hub_db_commit_duration_seconds", map[string]string{
			"operation": "register_order",
			"result":    "error",
		}, 1, 0)
	})

	t.Run("rollback error and normal rollback are distinct", func(t *testing.T) {
		pool, dbMetrics, registry := openMetricsIntegrationPool(t, dsn, 1, metricsIntegrationAppName+"_rollback")
		ctx, cancel := context.WithTimeout(context.Background(), metricsIntegrationBudget)
		defer cancel()

		missingOrder := payment.PaymentOrderID(payment.NewUUIDv4())
		missingClient := "metrics-client-" + payment.NewUUIDv4()[:8]

		plainStore := postgres.NewStoreWithMetrics(pool, postgres.NewHooks(nil), dbMetrics)
		if _, err := plainStore.SaveObservation(ctx, newMetricsKeepUnknownObservation(missingOrder, missingClient)); !errors.Is(err, payment.ErrNotFound) {
			t.Fatalf("missing order save err = %v, want ErrNotFound", err)
		}
		requireHistogramAtLeast(t, registry, "payment_hub_db_transaction_duration_seconds", map[string]string{
			"operation": "save_observation",
			"result":    "rolled_back",
		}, 1, 0)

		faultStore := postgres.NewStoreWithMetrics(&faultDB{
			pool:         pool,
			rollbackReal: true,
			rollbackErr:  errors.New("synthetic rollback failure"),
		}, postgres.NewHooks(nil), dbMetrics)
		if _, err := faultStore.SaveObservation(ctx, newMetricsKeepUnknownObservation(missingOrder, missingClient)); !errors.Is(err, payment.ErrNotFound) {
			t.Fatalf("missing order save with rollback fault err = %v, want ErrNotFound", err)
		}
		requireHistogramAtLeast(t, registry, "payment_hub_db_transaction_duration_seconds", map[string]string{
			"operation": "save_observation",
			"result":    "rollback_error",
		}, 1, 0)

		rolledBackCount, _ := metricsIntegrationHistogram(t, registry, "payment_hub_db_transaction_duration_seconds", map[string]string{
			"operation": "save_observation",
			"result":    "rolled_back",
		})
		rollbackErrorCount, _ := metricsIntegrationHistogram(t, registry, "payment_hub_db_transaction_duration_seconds", map[string]string{
			"operation": "save_observation",
			"result":    "rollback_error",
		})
		if rolledBackCount != 1 || rollbackErrorCount != 1 {
			t.Fatalf("rollback observations = %d/%d, want 1 and 1", rolledBackCount, rollbackErrorCount)
		}
	})

	t.Run("begin failure after acquire is begin_error", func(t *testing.T) {
		pool, dbMetrics, registry := openMetricsIntegrationPool(t, dsn, 1, metricsIntegrationAppName+"_begin_fail")
		store := postgres.NewStoreWithMetrics(&faultDB{
			pool:                 pool,
			beginAfterAcquireErr: errors.New("synthetic begin failure"),
		}, postgres.NewHooks(nil), dbMetrics)
		ctx, cancel := context.WithTimeout(context.Background(), metricsIntegrationBudget)
		defer cancel()
		_, err := store.RegisterOrder(ctx, payment.RegisterOrderInput{
			ClientID:        "metrics-client-" + payment.NewUUIDv4()[:8],
			BusinessOrderNo: "metrics-order-" + payment.NewUUIDv4()[:8],
			Amount:          1234,
			Currency:        "CNY",
		})
		if !errors.Is(err, payment.ErrUnavailable) {
			t.Fatalf("begin failure err = %v, want ErrUnavailable", err)
		}
		requireHistogramAtLeast(t, registry, "payment_hub_db_transaction_duration_seconds", map[string]string{
			"operation": "register_order",
			"result":    "begin_error",
		}, 1, 0)
		requireHistogramAtLeast(t, registry, "payment_hub_db_pool_acquire_duration_seconds", map[string]string{
			"result": "ok",
		}, 1, 0)
	})
}

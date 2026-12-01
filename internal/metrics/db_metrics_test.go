package metrics

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
)

type dbMetricsTestTx struct {
	pgx.Tx

	commitErr   error
	rollbackErr error

	commitCalls   int
	rollbackCalls int
}

func (tx *dbMetricsTestTx) Commit(context.Context) error {
	tx.commitCalls++
	return tx.commitErr
}

func (tx *dbMetricsTestTx) Rollback(context.Context) error {
	tx.rollbackCalls++
	return tx.rollbackErr
}

func newDBMetricsTestRegistry(t *testing.T) (*DBMetrics, *prometheus.Registry) {
	t.Helper()
	dbMetrics := NewDBMetrics()
	registry := prometheus.NewRegistry()
	dbMetrics.Register(registry)
	return dbMetrics, registry
}

func gatherDBFamily(t *testing.T, registry *prometheus.Registry, name string) *dto.MetricFamily {
	t.Helper()
	families, err := registry.Gather()
	if err != nil {
		t.Fatalf("gather registry: %v", err)
	}
	for _, family := range families {
		if family.GetName() == name {
			return family
		}
	}
	t.Fatalf("metric family %s is missing", name)
	return nil
}

func dbHistogramWithLabels(t *testing.T, registry *prometheus.Registry, name string, labels map[string]string) *dto.Histogram {
	t.Helper()
	family := gatherDBFamily(t, registry, name)
	for _, metric := range family.GetMetric() {
		matched := len(metric.GetLabel()) == len(labels)
		for _, pair := range metric.GetLabel() {
			if labels[pair.GetName()] != pair.GetValue() {
				matched = false
				break
			}
		}
		if matched {
			return metric.GetHistogram()
		}
	}
	t.Fatalf("metric %s%v is missing; family has %d series", name, labels, len(family.GetMetric()))
	return nil
}

func dbHistogramTotalCount(t *testing.T, registry *prometheus.Registry, name string) uint64 {
	t.Helper()
	families, err := registry.Gather()
	if err != nil {
		t.Fatalf("gather registry: %v", err)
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

func beginInstrumentedTransaction(t *testing.T, dbMetrics *DBMetrics) (*Transaction, *pgx.Conn) {
	t.Helper()
	ctx, transaction := dbMetrics.BeginTransaction(context.Background(), TransactionOperationRegisterOrder)
	ctx = dbMetrics.TraceAcquireStart(ctx, nil, pgxpool.TraceAcquireStartData{})
	conn := &pgx.Conn{}
	dbMetrics.TraceAcquireEnd(ctx, nil, pgxpool.TraceAcquireEndData{Conn: conn})
	transaction.BeginSucceeded()
	return transaction, conn
}

func TestDBMetricNamesLabelsAndBucketsMatchContract(t *testing.T) {
	dbMetrics, registry := newDBMetricsTestRegistry(t)

	ctx := context.WithValue(context.Background(), acquireStartKey{}, time.Now())
	conn := &pgx.Conn{}
	dbMetrics.TraceAcquireEnd(ctx, nil, pgxpool.TraceAcquireEndData{Conn: conn})
	dbMetrics.TraceRelease(nil, pgxpool.TraceReleaseData{Conn: conn})
	transaction, _ := beginInstrumentedTransaction(t, dbMetrics)
	fake := &dbMetricsTestTx{}
	if err := transaction.Commit(context.Background(), fake); err != nil {
		t.Fatalf("commit: %v", err)
	}

	families, err := registry.Gather()
	if err != nil {
		t.Fatalf("gather registry: %v", err)
	}
	if got := len(families); got != 4 {
		t.Fatalf("family count = %d, want 4", got)
	}

	wantLabels := map[string][]string{
		"payment_hub_db_pool_acquire_duration_seconds": {"result"},
		"payment_hub_db_pool_hold_duration_seconds":    nil,
		"payment_hub_db_transaction_duration_seconds":  {"operation", "result"},
		"payment_hub_db_commit_duration_seconds":       {"operation", "result"},
	}
	buckets := DBDurationBuckets()
	if len(buckets) == 0 || buckets[0] > 0.001 || buckets[len(buckets)-1] < 1 {
		t.Fatalf("buckets must cover sub-millisecond through seconds: %v", buckets)
	}
	for _, family := range families {
		name := family.GetName()
		want, ok := wantLabels[name]
		if !ok {
			t.Fatalf("unexpected database metric %s", name)
		}
		if family.GetHelp() == "" {
			t.Fatalf("%s has empty help text", name)
		}
		if family.GetType() != dto.MetricType_HISTOGRAM {
			t.Fatalf("%s type = %v, want histogram", name, family.GetType())
		}
		for _, metric := range family.GetMetric() {
			got := make([]string, 0, len(metric.GetLabel()))
			for _, pair := range metric.GetLabel() {
				got = append(got, pair.GetName())
			}
			if strings.Join(got, ",") != strings.Join(want, ",") {
				t.Fatalf("%s labels = %v, want %v", name, got, want)
			}
			histogram := metric.GetHistogram()
			if len(histogram.GetBucket()) != len(buckets) {
				t.Fatalf("%s finite buckets = %d, want %d", name, len(histogram.GetBucket()), len(buckets))
			}
			if histogram.GetSampleSum() < 0 {
				t.Fatalf("%s sample sum is negative", name)
			}
		}
	}
}

func TestDBMetricsAcquireResultsAndHoldSeconds(t *testing.T) {
	dbMetrics, registry := newDBMetricsTestRegistry(t)

	past := time.Now().Add(-25 * time.Millisecond)
	for _, testCase := range []struct {
		result string
		err    error
	}{
		{result: acquireResultCanceled, err: context.Canceled},
		{result: acquireResultTimeout, err: context.DeadlineExceeded},
		{result: acquireResultError, err: errors.New("synthetic acquire failure")},
	} {
		ctx := context.WithValue(context.Background(), acquireStartKey{}, past)
		dbMetrics.TraceAcquireEnd(ctx, nil, pgxpool.TraceAcquireEndData{Err: testCase.err})
		histogram := dbHistogramWithLabels(t, registry, "payment_hub_db_pool_acquire_duration_seconds", map[string]string{
			"result": testCase.result,
		})
		if histogram.GetSampleCount() != 1 {
			t.Fatalf("%s acquire count = %d, want 1", testCase.result, histogram.GetSampleCount())
		}
		if histogram.GetSampleSum() < 0.024 {
			t.Fatalf("%s acquire sum = %v, want at least 24ms", testCase.result, histogram.GetSampleSum())
		}
	}

	conn := &pgx.Conn{}
	ctx := context.WithValue(context.Background(), acquireStartKey{}, past)
	dbMetrics.TraceAcquireEnd(ctx, nil, pgxpool.TraceAcquireEndData{Conn: conn})
	okHistogram := dbHistogramWithLabels(t, registry, "payment_hub_db_pool_acquire_duration_seconds", map[string]string{
		"result": acquireResultOK,
	})
	if okHistogram.GetSampleCount() != 1 {
		t.Fatalf("ok acquire count = %d, want 1", okHistogram.GetSampleCount())
	}

	dbMetrics.holdMu.Lock()
	dbMetrics.holdStarted[conn] = time.Now().Add(-2 * time.Second)
	dbMetrics.holdMu.Unlock()
	dbMetrics.TraceRelease(nil, pgxpool.TraceReleaseData{Conn: conn})
	holdFamily := gatherDBFamily(t, registry, "payment_hub_db_pool_hold_duration_seconds")
	hold := holdFamily.GetMetric()[0].GetHistogram()
	if hold.GetSampleCount() != 1 {
		t.Fatalf("hold count = %d, want 1", hold.GetSampleCount())
	}
	if hold.GetSampleSum() < 2 {
		t.Fatalf("hold sum = %v, want at least 2 seconds", hold.GetSampleSum())
	}
	dbMetrics.holdMu.Lock()
	defer dbMetrics.holdMu.Unlock()
	if len(dbMetrics.holdStarted) != 0 {
		t.Fatalf("hold map still has %d entries after release", len(dbMetrics.holdStarted))
	}
}

func TestDBMetricsTransactionCommitAndNoDoubleCount(t *testing.T) {
	dbMetrics, registry := newDBMetricsTestRegistry(t)
	transaction, _ := beginInstrumentedTransaction(t, dbMetrics)
	fake := &dbMetricsTestTx{}
	if err := transaction.Commit(context.Background(), fake); err != nil {
		t.Fatalf("commit: %v", err)
	}
	if fake.commitCalls != 1 {
		t.Fatalf("commit calls = %d, want 1", fake.commitCalls)
	}

	committed := dbHistogramWithLabels(t, registry, "payment_hub_db_transaction_duration_seconds", map[string]string{
		"operation": string(TransactionOperationRegisterOrder),
		"result":    transactionResultCommitted,
	})
	if committed.GetSampleCount() != 1 {
		t.Fatalf("committed count = %d, want 1", committed.GetSampleCount())
	}
	commitOK := dbHistogramWithLabels(t, registry, "payment_hub_db_commit_duration_seconds", map[string]string{
		"operation": string(TransactionOperationRegisterOrder),
		"result":    commitResultOK,
	})
	if commitOK.GetSampleCount() != 1 {
		t.Fatalf("commit ok count = %d, want 1", commitOK.GetSampleCount())
	}

	fake.rollbackErr = pgx.ErrTxClosed
	if err := transaction.Rollback(context.Background(), fake); !errors.Is(err, pgx.ErrTxClosed) {
		t.Fatalf("rollback err = %v, want ErrTxClosed", err)
	}
	if fake.rollbackCalls != 1 {
		t.Fatalf("rollback calls = %d, want 1", fake.rollbackCalls)
	}
	if got := dbHistogramTotalCount(t, registry, "payment_hub_db_transaction_duration_seconds"); got != 1 {
		t.Fatalf("transaction observations = %d, want 1 after deferred ErrTxClosed", got)
	}
	assertNoDBLabelValue(t, registry, "payment_hub_db_transaction_duration_seconds", "result", transactionResultRolledBack)
}

func TestDBMetricsTransactionRollbackAndNoDoubleCount(t *testing.T) {
	dbMetrics, registry := newDBMetricsTestRegistry(t)
	transaction, _ := beginInstrumentedTransaction(t, dbMetrics)
	fake := &dbMetricsTestTx{}
	if err := transaction.Rollback(context.Background(), fake); err != nil {
		t.Fatalf("rollback: %v", err)
	}
	if fake.rollbackCalls != 1 {
		t.Fatalf("rollback calls = %d, want 1", fake.rollbackCalls)
	}
	rolledBack := dbHistogramWithLabels(t, registry, "payment_hub_db_transaction_duration_seconds", map[string]string{
		"operation": string(TransactionOperationRegisterOrder),
		"result":    transactionResultRolledBack,
	})
	if rolledBack.GetSampleCount() != 1 {
		t.Fatalf("rolled_back count = %d, want 1", rolledBack.GetSampleCount())
	}

	fake.rollbackErr = pgx.ErrTxClosed
	if err := transaction.Rollback(context.Background(), fake); !errors.Is(err, pgx.ErrTxClosed) {
		t.Fatalf("second rollback err = %v, want ErrTxClosed", err)
	}
	if fake.rollbackCalls != 2 {
		t.Fatalf("rollback calls = %d, want 2", fake.rollbackCalls)
	}
	if got := dbHistogramTotalCount(t, registry, "payment_hub_db_transaction_duration_seconds"); got != 1 {
		t.Fatalf("transaction observations = %d, want 1", got)
	}
}

func TestDBMetricsTransactionCommitErrors(t *testing.T) {
	for _, testCase := range []struct {
		name         string
		commitErr    error
		commitResult string
	}{
		{name: "canceled", commitErr: context.Canceled, commitResult: commitResultCanceled},
		{name: "timeout", commitErr: context.DeadlineExceeded, commitResult: commitResultTimeout},
		{name: "pgx explicit rollback", commitErr: pgx.ErrTxCommitRollback, commitResult: commitResultRollback},
		{name: "other error", commitErr: errors.New("synthetic commit error"), commitResult: commitResultError},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			dbMetrics, registry := newDBMetricsTestRegistry(t)
			transaction, _ := beginInstrumentedTransaction(t, dbMetrics)
			fake := &dbMetricsTestTx{commitErr: testCase.commitErr}
			if err := transaction.Commit(context.Background(), fake); !errors.Is(err, testCase.commitErr) {
				t.Fatalf("commit err = %v, want %v", err, testCase.commitErr)
			}
			commitHistogram := dbHistogramWithLabels(t, registry, "payment_hub_db_commit_duration_seconds", map[string]string{
				"operation": string(TransactionOperationRegisterOrder),
				"result":    testCase.commitResult,
			})
			if commitHistogram.GetSampleCount() != 1 {
				t.Fatalf("commit %s count = %d, want 1", testCase.commitResult, commitHistogram.GetSampleCount())
			}
			transactionHistogram := dbHistogramWithLabels(t, registry, "payment_hub_db_transaction_duration_seconds", map[string]string{
				"operation": string(TransactionOperationRegisterOrder),
				"result":    transactionResultCommitError,
			})
			if transactionHistogram.GetSampleCount() != 1 {
				t.Fatalf("commit_error count = %d, want 1", transactionHistogram.GetSampleCount())
			}

			if err := transaction.Rollback(context.Background(), &dbMetricsTestTx{}); err != nil {
				t.Fatalf("cleanup rollback: %v", err)
			}
			if got := dbHistogramTotalCount(t, registry, "payment_hub_db_transaction_duration_seconds"); got != 1 {
				t.Fatalf("transaction observations = %d, want 1 after cleanup rollback", got)
			}
		})
	}
}

func TestDBMetricsTransactionRollbackError(t *testing.T) {
	dbMetrics, registry := newDBMetricsTestRegistry(t)
	transaction, _ := beginInstrumentedTransaction(t, dbMetrics)
	fake := &dbMetricsTestTx{rollbackErr: errors.New("synthetic rollback error")}
	if err := transaction.Rollback(context.Background(), fake); err == nil {
		t.Fatal("rollback error was swallowed")
	}
	histogram := dbHistogramWithLabels(t, registry, "payment_hub_db_transaction_duration_seconds", map[string]string{
		"operation": string(TransactionOperationRegisterOrder),
		"result":    transactionResultRollbackError,
	})
	if histogram.GetSampleCount() != 1 {
		t.Fatalf("rollback_error count = %d, want 1", histogram.GetSampleCount())
	}
}

func TestDBMetricsBeginErrorExcludesAcquireFailure(t *testing.T) {
	t.Run("acquire failure is not a transaction", func(t *testing.T) {
		dbMetrics, registry := newDBMetricsTestRegistry(t)
		ctx, transaction := dbMetrics.BeginTransaction(context.Background(), TransactionOperationRegisterOrder)
		ctx = dbMetrics.TraceAcquireStart(ctx, nil, pgxpool.TraceAcquireStartData{})
		dbMetrics.TraceAcquireEnd(ctx, nil, pgxpool.TraceAcquireEndData{Err: context.DeadlineExceeded})
		transaction.BeginFailed()

		if got := dbHistogramTotalCount(t, registry, "payment_hub_db_transaction_duration_seconds"); got != 0 {
			t.Fatalf("transaction observations = %d, want 0", got)
		}
		timeout := dbHistogramWithLabels(t, registry, "payment_hub_db_pool_acquire_duration_seconds", map[string]string{
			"result": acquireResultTimeout,
		})
		if timeout.GetSampleCount() != 1 {
			t.Fatalf("timeout acquire count = %d, want 1", timeout.GetSampleCount())
		}
	})

	t.Run("begin failure after acquire is begin_error", func(t *testing.T) {
		dbMetrics, registry := newDBMetricsTestRegistry(t)
		ctx, transaction := dbMetrics.BeginTransaction(context.Background(), TransactionOperationRegisterOrder)
		ctx = dbMetrics.TraceAcquireStart(ctx, nil, pgxpool.TraceAcquireStartData{})
		dbMetrics.TraceAcquireEnd(ctx, nil, pgxpool.TraceAcquireEndData{Conn: &pgx.Conn{}})
		transaction.BeginFailed()

		histogram := dbHistogramWithLabels(t, registry, "payment_hub_db_transaction_duration_seconds", map[string]string{
			"operation": string(TransactionOperationRegisterOrder),
			"result":    transactionResultBeginError,
		})
		if histogram.GetSampleCount() != 1 {
			t.Fatalf("begin_error count = %d, want 1", histogram.GetSampleCount())
		}
	})
}

func TestDBMetricsRejectsUnknownOperation(t *testing.T) {
	dbMetrics, registry := newDBMetricsTestRegistry(t)
	ctx, transaction := dbMetrics.BeginTransaction(context.Background(), TransactionOperation("arbitrary"))
	if transaction != nil {
		t.Fatal("unknown operation created a transaction handle")
	}
	transaction.BeginSucceeded()
	transaction.BeginFailed()
	if got := dbHistogramTotalCount(t, registry, "payment_hub_db_transaction_duration_seconds"); got != 0 {
		t.Fatalf("unknown operation created %d transaction observations", got)
	}
	if ctx == nil {
		t.Fatal("begin transaction returned a nil context")
	}
}

func TestDBMetricsDisabledHandleIsNilSafe(t *testing.T) {
	ctx, transaction := (*DBMetrics)(nil).BeginTransaction(context.Background(), TransactionOperationSaveObservation)
	if transaction != nil {
		t.Fatal("nil metrics returned a transaction handle")
	}
	tx := &dbMetricsTestTx{}
	if err := transaction.Commit(ctx, tx); err != nil {
		t.Fatalf("nil transaction commit: %v", err)
	}
	if err := transaction.Rollback(ctx, tx); err != nil {
		t.Fatalf("nil transaction rollback: %v", err)
	}
	transaction.BeginSucceeded()
	transaction.BeginFailed()
	transaction.RollbackDiscard(ctx, tx)
	if tx.commitCalls != 1 || tx.rollbackCalls != 2 {
		t.Fatalf("underlying calls = commit %d rollback %d, want 1 and 2", tx.commitCalls, tx.rollbackCalls)
	}
}

func assertNoDBLabelValue(t *testing.T, registry *prometheus.Registry, name, labelName, labelValue string) {
	t.Helper()
	family := gatherDBFamily(t, registry, name)
	for _, metric := range family.GetMetric() {
		for _, pair := range metric.GetLabel() {
			if pair.GetName() == labelName && pair.GetValue() == labelValue {
				t.Fatalf("%s unexpectedly has %s=%s", name, labelName, labelValue)
			}
		}
	}
}

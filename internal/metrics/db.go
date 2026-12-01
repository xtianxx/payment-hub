package metrics

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"
)

// dbDurationBuckets covers sub-millisecond pool waits through the multi-second
// budgets of the short payment transactions. The slice is private so callers
// cannot change the boundaries of an existing registry.
var dbDurationBuckets = []float64{
	0.0005, 0.001, 0.0025, 0.005, 0.01, 0.025,
	0.05, 0.1, 0.25, 0.5, 1, 2.5, 5,
}

// DBDurationBuckets returns a copy of the canonical finite boundaries.
func DBDurationBuckets() []float64 {
	return append([]float64(nil), dbDurationBuckets...)
}

// TransactionOperation is the closed set of instrumented write transactions.
// A SaveObservation transaction may be started by a query in addition to a
// payment submission; the operation label deliberately does not claim a single
// caller.
type TransactionOperation string

const (
	TransactionOperationRegisterOrder   TransactionOperation = "register_order"
	TransactionOperationMockPayment     TransactionOperation = "mock_payment"
	TransactionOperationSaveObservation TransactionOperation = "save_observation"
)

const (
	acquireResultOK       = "ok"
	acquireResultCanceled = "canceled"
	acquireResultTimeout  = "timeout"
	acquireResultError    = "error"

	commitResultOK       = "ok"
	commitResultCanceled = "canceled"
	commitResultTimeout  = "timeout"
	commitResultRollback = "rollback"
	commitResultError    = "error"

	transactionResultCommitted     = "committed"
	transactionResultRolledBack    = "rolled_back"
	transactionResultCommitError   = "commit_error"
	transactionResultRollbackError = "rollback_error"
	transactionResultBeginError    = "begin_error"
)

// acquireStartKey carries the TraceAcquireStart timestamp to TraceAcquireEnd.
type acquireStartKey struct{}

// transactionContextKey carries the one Transaction attempt to the acquire
// tracer. A successful acquire writes its end time directly onto the handle;
// an acquire failure leaves the start time zero so the attempt is never
// counted as a transaction.
type transactionContextKey struct{}

// DBMetrics records the four P0 database histograms and implements the pgxpool
// acquire/release tracers. It is installed only when the metrics listener is
// enabled, so a metrics-disabled runtime has no tracer and no hold map.
//
// The acquire histogram covers every Acquire on the one runtime pool, including
// implicit acquires behind QueryRow/BeginTx/Ping. The hold histogram covers the
// matching regular Release. AcquireAllIdle does not go through Acquire and is
// not included. The transaction and commit histograms cover only the three
// explicit write paths that opt in through BeginTransaction.
type DBMetrics struct {
	acquireDuration     *prometheus.HistogramVec
	holdDuration        prometheus.Histogram
	transactionDuration *prometheus.HistogramVec
	commitDuration      *prometheus.HistogramVec

	holdMu      sync.Mutex
	holdStarted map[*pgx.Conn]time.Time
}

// NewDBMetrics builds the database histograms without registering them. The
// application registers them on the metrics runtime's registry once that
// runtime exists, while the tracer is already active so startup checks are
// observable.
func NewDBMetrics() *DBMetrics {
	return &DBMetrics{
		acquireDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Namespace: "payment_hub",
			Name:      "db_pool_acquire_duration_seconds",
			Help:      "Duration of Acquire calls on the single runtime pool, labeled by result.",
			Buckets:   dbDurationBuckets,
		}, []string{"result"}),
		holdDuration: prometheus.NewHistogram(prometheus.HistogramOpts{
			Namespace: "payment_hub",
			Name:      "db_pool_hold_duration_seconds",
			Help:      "Duration a connection was held from a successful Acquire to Release on the single runtime pool.",
			Buckets:   dbDurationBuckets,
		}),
		transactionDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Namespace: "payment_hub",
			Name:      "db_transaction_duration_seconds",
			Help:      "Duration from the BeginTx acquire to commit or rollback completion, labeled by operation and result.",
			Buckets:   dbDurationBuckets,
		}, []string{"operation", "result"}),
		commitDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Namespace: "payment_hub",
			Name:      "db_commit_duration_seconds",
			Help:      "Duration of Commit calls on instrumented payment transactions, labeled by operation and result.",
			Buckets:   dbDurationBuckets,
		}, []string{"operation", "result"}),
		holdStarted: make(map[*pgx.Conn]time.Time),
	}
}

// Register adds the database histograms to registerer. A nil metrics or
// registerer is a no-op so callers do not need a separate optional branch.
func (metrics *DBMetrics) Register(registerer prometheus.Registerer) {
	if metrics == nil || registerer == nil {
		return
	}
	registerer.MustRegister(
		metrics.acquireDuration,
		metrics.holdDuration,
		metrics.transactionDuration,
		metrics.commitDuration,
	)
}

// TraceAcquireStart implements pgxpool.AcquireTracer. The returned context
// carries the start timestamp to TraceAcquireEnd and preserves any per-BeginTx
// transaction handle placed there by the caller.
func (metrics *DBMetrics) TraceAcquireStart(ctx context.Context, _ *pgxpool.Pool, _ pgxpool.TraceAcquireStartData) context.Context {
	return context.WithValue(ctx, acquireStartKey{}, time.Now())
}

// TraceAcquireEnd implements pgxpool.AcquireTracer. It records one acquire
// duration and, on success, publishes the acquire end to a waiting BeginTx
// transaction attempt and starts the connection hold measurement.
func (metrics *DBMetrics) TraceAcquireEnd(ctx context.Context, _ *pgxpool.Pool, data pgxpool.TraceAcquireEndData) {
	if metrics == nil {
		return
	}
	start, ok := ctx.Value(acquireStartKey{}).(time.Time)
	if !ok {
		return
	}
	end := time.Now()
	metrics.acquireDuration.WithLabelValues(acquireResult(data.Err)).Observe(end.Sub(start).Seconds())
	if data.Err != nil {
		return
	}
	if transaction, ok := ctx.Value(transactionContextKey{}).(*Transaction); ok {
		transaction.started = end
	}
	if data.Conn == nil {
		return
	}
	metrics.holdMu.Lock()
	metrics.holdStarted[data.Conn] = end
	metrics.holdMu.Unlock()
}

// TraceRelease implements pgxpool.ReleaseTracer. Release is called only for the
// regular pgxpool Conn.Release path; AcquireAllIdle and hijacked connections
// are intentionally outside this measurement.
func (metrics *DBMetrics) TraceRelease(_ *pgxpool.Pool, data pgxpool.TraceReleaseData) {
	if metrics == nil || data.Conn == nil {
		return
	}
	metrics.holdMu.Lock()
	start, ok := metrics.holdStarted[data.Conn]
	if ok {
		delete(metrics.holdStarted, data.Conn)
	}
	metrics.holdMu.Unlock()
	if ok {
		metrics.holdDuration.Observe(time.Since(start).Seconds())
	}
}

// TraceQueryStart implements pgx.QueryTracer. ConnConfig.Tracer must implement
// QueryTracer for the pool tracer to be accepted; database SQL text and
// arguments are never inspected or recorded.
func (*DBMetrics) TraceQueryStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryStartData) context.Context {
	return ctx
}

// TraceQueryEnd implements pgx.QueryTracer as a no-op.
func (*DBMetrics) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// BeginTransaction creates the per-BeginTx handle and returns the context that
// carries it to the acquire tracer. The returned context is passed only to
// BeginTx; it does not extend or replace the caller's operation deadline. An
// unknown operation is rejected before any label can be created. A nil metrics
// safely returns the original context and a nil handle.
func (metrics *DBMetrics) BeginTransaction(ctx context.Context, operation TransactionOperation) (context.Context, *Transaction) {
	if metrics == nil || !operation.valid() {
		return ctx, nil
	}
	transaction := &Transaction{
		metrics:   metrics,
		operation: string(operation),
	}
	return context.WithValue(ctx, transactionContextKey{}, transaction), transaction
}

// Transaction is the per-attempt handle for transaction and commit duration.
// All methods are safe on a nil handle, which is what a metrics-disabled
// runtime uses; the underlying pgx transaction behavior is never replaced.
type Transaction struct {
	metrics   *DBMetrics
	operation string
	started   time.Time
	finished  bool
}

// BeginSucceeded confirms that a successful acquire already set the start time.
// If no acquire was recorded (for example, the tracer was not installed with
// this handle), the transaction is not observed rather than silently including
// the acquire wait.
func (transaction *Transaction) BeginSucceeded() {
	if transaction == nil || transaction.finished {
		return
	}
	if transaction.started.IsZero() {
		transaction.finished = true
	}
}

// BeginFailed records begin_error only when the attempt had already completed
// its pool acquire. An acquire failure is already represented in the acquire
// histogram and must never be counted as a transaction.
func (transaction *Transaction) BeginFailed() {
	if transaction == nil || transaction.finished {
		return
	}
	if !transaction.started.IsZero() {
		transaction.metrics.transactionDuration.WithLabelValues(
			transaction.operation,
			transactionResultBeginError,
		).Observe(time.Since(transaction.started).Seconds())
	}
	transaction.finished = true
}

// Commit calls the underlying pgx Commit unchanged and records both the commit
// duration and the transaction result. The transaction duration ends at the
// commit return; any later cleanup rollback belongs to the hold measurement and
// is not counted a second time.
func (transaction *Transaction) Commit(ctx context.Context, tx pgx.Tx) error {
	if transaction == nil {
		return tx.Commit(ctx)
	}
	start := time.Now()
	err := tx.Commit(ctx)
	end := time.Now()
	if !transaction.finished && !transaction.started.IsZero() {
		transaction.metrics.commitDuration.WithLabelValues(
			transaction.operation,
			commitResult(err),
		).Observe(end.Sub(start).Seconds())
		transaction.metrics.transactionDuration.WithLabelValues(
			transaction.operation,
			transactionResultAfterCommit(err),
		).Observe(end.Sub(transaction.started).Seconds())
		transaction.finished = true
	}
	return err
}

// Rollback calls the underlying pgx Rollback unchanged and records the
// transaction result only for the first end event. ErrTxClosed after a commit is
// expected and is never counted as a second transaction; the rollback still
// executes so existing cleanup semantics are preserved.
func (transaction *Transaction) Rollback(ctx context.Context, tx pgx.Tx) error {
	err := tx.Rollback(ctx)
	if transaction == nil || transaction.finished {
		return err
	}
	if errors.Is(err, pgx.ErrTxClosed) {
		transaction.finished = true
		return err
	}
	if !transaction.started.IsZero() {
		result := transactionResultRolledBack
		if err != nil {
			result = transactionResultRollbackError
		}
		transaction.metrics.transactionDuration.WithLabelValues(
			transaction.operation,
			result,
		).Observe(time.Since(transaction.started).Seconds())
	}
	transaction.finished = true
	return err
}

// RollbackDiscard is the deferred cleanup form that intentionally ignores the
// rollback error, matching the existing defer tx.Rollback behavior without
// adding a closure at each transaction site.
func (transaction *Transaction) RollbackDiscard(ctx context.Context, tx pgx.Tx) {
	_ = transaction.Rollback(ctx, tx)
}

func acquireResult(err error) string {
	switch {
	case err == nil:
		return acquireResultOK
	case errors.Is(err, context.Canceled):
		return acquireResultCanceled
	case errors.Is(err, context.DeadlineExceeded):
		return acquireResultTimeout
	default:
		return acquireResultError
	}
}

func commitResult(err error) string {
	switch {
	case err == nil:
		return commitResultOK
	case errors.Is(err, context.Canceled):
		return commitResultCanceled
	case errors.Is(err, context.DeadlineExceeded):
		return commitResultTimeout
	case errors.Is(err, pgx.ErrTxCommitRollback):
		return commitResultRollback
	default:
		return commitResultError
	}
}

func transactionResultAfterCommit(err error) string {
	if err == nil {
		return transactionResultCommitted
	}
	return transactionResultCommitError
}

// valid keeps the operation label a closed set even though the type is a
// string. An unknown value is rejected by BeginTransaction and never observed.
func (operation TransactionOperation) valid() bool {
	switch operation {
	case TransactionOperationRegisterOrder,
		TransactionOperationMockPayment,
		TransactionOperationSaveObservation:
		return true
	default:
		return false
	}
}

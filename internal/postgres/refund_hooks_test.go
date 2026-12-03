//go:build integration

package postgres_test

// Focused real-PostgreSQL hooks for the two refund commit seams. The tests
// reuse the refund-lane fixtures in this package and add only a statement trace
// wrapper. They prove that the pre-confirmation hook runs after the candidate
// UPDATE and its in-transaction re-read, and that an explicit hidden-rollback
// control signal performs a real rollback before reporting an unknown receipt.

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"payment-hub/internal/payment"
	"payment-hub/internal/postgres"
	"payment-hub/internal/refund"
	"payment-hub/tests/harness"
)

// refundHookTraceDB records the SQL statements and successful transaction
// boundaries observed through the store's narrow DB surface. It wraps the real
// pool, so every assertion is backed by real PostgreSQL behavior.
type refundHookTraceDB struct {
	pool *pgxpool.Pool

	mu                 sync.Mutex
	statements         []string
	commits            int
	realRollback       int
	rollbackClosedOnce bool
	rollbackClosedSent bool
}

func (db *refundHookTraceDB) BeginTx(ctx context.Context, opts pgx.TxOptions) (pgx.Tx, error) {
	tx, err := db.pool.BeginTx(ctx, opts)
	if err != nil {
		return nil, err
	}
	return &refundHookTraceTx{Tx: tx, db: db}, nil
}

func (db *refundHookTraceDB) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	db.record(sql)
	return db.pool.QueryRow(ctx, sql, args...)
}

func (db *refundHookTraceDB) record(sql string) {
	db.mu.Lock()
	defer db.mu.Unlock()
	db.statements = append(db.statements, strings.ToLower(sql))
}

func (db *refundHookTraceDB) recordCommit() {
	db.mu.Lock()
	defer db.mu.Unlock()
	db.commits++
}

func (db *refundHookTraceDB) recordRealRollback() {
	db.mu.Lock()
	defer db.mu.Unlock()
	db.realRollback++
}

func (db *refundHookTraceDB) takeClosedRollback() bool {
	db.mu.Lock()
	defer db.mu.Unlock()
	if !db.rollbackClosedOnce || db.rollbackClosedSent {
		return false
	}
	db.rollbackClosedSent = true
	return true
}

func (db *refundHookTraceDB) snapshot() ([]string, int, int) {
	db.mu.Lock()
	defer db.mu.Unlock()
	return append([]string(nil), db.statements...), db.commits, db.realRollback
}

func (db *refundHookTraceDB) countStatement(part string) int {
	statements, _, _ := db.snapshot()
	count := 0
	for _, statement := range statements {
		if strings.Contains(statement, part) {
			count++
		}
	}
	return count
}

func (db *refundHookTraceDB) commitCount() int {
	_, commits, _ := db.snapshot()
	return commits
}

func (db *refundHookTraceDB) realRollbackCount() int {
	_, _, rollbacks := db.snapshot()
	return rollbacks
}

type refundHookTraceTx struct {
	pgx.Tx
	db *refundHookTraceDB
}

func (tx *refundHookTraceTx) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	tx.db.record(sql)
	return tx.Tx.QueryRow(ctx, sql, args...)
}

func (tx *refundHookTraceTx) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	tx.db.record(sql)
	return tx.Tx.Exec(ctx, sql, args...)
}

func (tx *refundHookTraceTx) Commit(ctx context.Context) error {
	err := tx.Tx.Commit(ctx)
	if err == nil {
		tx.db.recordCommit()
	}
	return err
}

func (tx *refundHookTraceTx) Rollback(ctx context.Context) error {
	err := tx.Tx.Rollback(ctx)
	if err == nil {
		tx.db.recordRealRollback()
		if tx.db.takeClosedRollback() {
			// Simulate a transaction that was already closed: the underlying
			// rollback happened, but this invocation cannot use a non-nil
			// Rollback result as proof for the hidden-receipt seam.
			return pgx.ErrTxClosed
		}
	}
	return err
}

func TestRefundStoreRegistrationHideRollbackHook(t *testing.T) {
	observer := harness.OpenRefundPostgresPool(t)
	writer := harness.OpenRefundPostgresPool(t)
	client := refundTestNewClientID()
	paymentID := refundTestNewPayment(t, observer, client, 6200, payment.ResultSucceeded)
	orderNo := refundTestNewOrderNo()
	trace := &refundHookTraceDB{pool: writer}

	var insertedBeforeHook, committedBeforeHook bool
	store := postgres.NewRefundStore(trace).WithHooks(postgres.RefundHooks{
		BeforeRegistrationCommit: func(context.Context, refund.RefundOrderID) error {
			insertedBeforeHook = trace.countStatement("insert into refund_orders") == 1
			committedBeforeHook = trace.commitCount() != 0
			return fmt.Errorf("refund store test: hide registration receipt: %w", refund.ErrHideRollbackReceipt)
		},
	})

	decision, err := store.RegisterRefund(
		refundTestContext(t), refundStoreNewInput(client, orderNo, paymentID),
	)
	if err != nil {
		t.Fatalf("hidden-rollback registration returned an error: %s", refundTestSQLState(err))
	}
	if decision.Outcome != refund.RegistrationIndeterminate || decision.Order != nil || decision.Blocking != nil {
		t.Fatalf("hidden-rollback registration outcome = %s, want INDETERMINATE", decision.Outcome)
	}
	if decision.GrantsMockInitiation() {
		t.Fatal("hidden-rollback registration granted Mock initiation")
	}
	if !insertedBeforeHook || committedBeforeHook {
		t.Fatalf("registration hook ran at insert=%t commit=%t, want after insert before commit",
			insertedBeforeHook, committedBeforeHook)
	}
	if trace.commitCount() != 0 {
		t.Fatal("hidden-rollback registration attempted a commit")
	}
	if trace.realRollbackCount() == 0 {
		t.Fatal("hidden-rollback registration did not actually roll back")
	}
	if _, found := refundStoreReadRefund(t, observer, client, orderNo); found {
		t.Fatal("hidden-rollback registration left a committed row")
	}
}

func TestRefundStoreRegistrationHideRollbackRequiresConfirmedRollback(t *testing.T) {
	observer := harness.OpenRefundPostgresPool(t)
	writer := harness.OpenRefundPostgresPool(t)
	client := refundTestNewClientID()
	paymentID := refundTestNewPayment(t, observer, client, 6250, payment.ResultSucceeded)
	orderNo := refundTestNewOrderNo()
	faultDB := &refundStorePhaseDB{pool: writer, rollbackFault: true}
	store := postgres.NewRefundStore(faultDB).WithHooks(postgres.RefundHooks{
		BeforeRegistrationCommit: func(context.Context, refund.RefundOrderID) error {
			return fmt.Errorf("refund store test: rollback receipt fault: %w", refund.ErrHideRollbackReceipt)
		},
	})

	decision, err := store.RegisterRefund(
		refundTestContext(t), refundStoreNewInput(client, orderNo, paymentID),
	)
	if !errors.Is(err, refund.ErrUnavailable) {
		t.Fatalf("failed rollback receipt returned %v, want unavailable", err)
	}
	if decision.Outcome == refund.RegistrationIndeterminate || decision.GrantsMockInitiation() {
		t.Fatal("failed rollback receipt was reported as a hidden commit")
	}
	if faultDB.rollbackFaults.Load() == 0 {
		t.Fatal("rollback receipt fault was not injected")
	}
	if _, found := refundStoreReadRefund(t, observer, client, orderNo); found {
		t.Fatal("failed rollback receipt left a committed row")
	}
}

func TestRefundStoreConfirmationHookCommitSeam(t *testing.T) {
	observer := harness.OpenRefundPostgresPool(t)
	writer := harness.OpenRefundPostgresPool(t)
	client := refundTestNewClientID()
	paymentID := refundTestNewPayment(t, observer, client, 6300, payment.ResultSucceeded)
	order := refundStoreSeedUnknown(t, observer, refund.RefundOrderID(payment.NewUUIDv4()),
		client, refundTestNewOrderNo(), paymentID, 6300)
	refundStoreSeedMock(t, observer, order, refund.ResultSucceeded)
	trace := &refundHookTraceDB{pool: writer}

	var sawUpdate, sawReRead, sawCommit bool
	store := postgres.NewRefundStore(trace).WithHooks(postgres.RefundHooks{
		BeforeConfirmationCommit: func(context.Context, refund.RefundOrderID) error {
			statements, commits, _ := trace.snapshot()
			updateIndex := -1
			for i, statement := range statements {
				if strings.Contains(statement, "update refund_orders") {
					updateIndex = i
				}
			}
			sawUpdate = updateIndex >= 0
			for i := updateIndex + 1; sawUpdate && i < len(statements); i++ {
				if strings.Contains(statements[i], "from refund_orders") &&
					!strings.Contains(statements[i], "for update") {
					sawReRead = true
				}
			}
			sawCommit = commits != 0
			return fmt.Errorf("refund store test: hide confirmation receipt: %w", refund.ErrHideRollbackReceipt)
		},
	})

	saved, err := store.ConfirmRefund(refundTestContext(t), order, refund.ResultSucceeded)
	if !errors.Is(err, refund.ErrConfirmationIndeterminate) {
		t.Fatalf("hidden-rollback confirmation returned %v, want confirmation indeterminate", err)
	}
	if saved.Result == refund.ResultSucceeded || saved.Result == refund.ResultFailed {
		t.Fatal("hidden-rollback confirmation returned the candidate terminal result")
	}
	if !sawUpdate || !sawReRead || sawCommit {
		t.Fatalf("confirmation hook ran with update=%t reread=%t commit=%t, want update+reread before commit",
			sawUpdate, sawReRead, sawCommit)
	}
	if trace.commitCount() != 0 {
		t.Fatal("hidden-rollback confirmation attempted a commit")
	}
	if trace.realRollbackCount() == 0 {
		t.Fatal("hidden-rollback confirmation did not actually roll back the candidate")
	}
	if row, found := refundStoreReadRefundByID(t, observer, order.ID); !found ||
		row.Result != refund.ResultUnknown || row.ConfirmedAt != nil {
		t.Fatal("hidden-rollback confirmation left the candidate terminal result committed")
	}
}

func TestRefundStoreHiddenRollbackRejectsClosedTransaction(t *testing.T) {
	observer := harness.OpenRefundPostgresPool(t)
	writer := harness.OpenRefundPostgresPool(t)

	t.Run("registration", func(t *testing.T) {
		client := refundTestNewClientID()
		paymentID := refundTestNewPayment(t, observer, client, 6400, payment.ResultSucceeded)
		orderNo := refundTestNewOrderNo()
		trace := &refundHookTraceDB{pool: writer, rollbackClosedOnce: true}
		store := postgres.NewRefundStore(trace).WithHooks(postgres.RefundHooks{
			BeforeRegistrationCommit: func(context.Context, refund.RefundOrderID) error {
				return fmt.Errorf("refund store test: closed rollback: %w", refund.ErrHideRollbackReceipt)
			},
		})

		decision, err := store.RegisterRefund(
			refundTestContext(t), refundStoreNewInput(client, orderNo, paymentID),
		)
		if !errors.Is(err, refund.ErrUnavailable) {
			t.Fatalf("closed rollback returned %v, want unavailable", err)
		}
		if decision.Outcome == refund.RegistrationIndeterminate || decision.GrantsMockInitiation() {
			t.Fatal("an already-closed transaction was reported as a hidden commit")
		}
		if trace.realRollbackCount() == 0 {
			t.Fatal("closed-rollback registration did not attempt a real rollback")
		}
		if _, found := refundStoreReadRefund(t, observer, client, orderNo); found {
			t.Fatal("closed-rollback registration left a committed row")
		}
	})

	t.Run("confirmation", func(t *testing.T) {
		client := refundTestNewClientID()
		paymentID := refundTestNewPayment(t, observer, client, 6450, payment.ResultSucceeded)
		order := refundStoreSeedUnknown(t, observer, refund.RefundOrderID(payment.NewUUIDv4()),
			client, refundTestNewOrderNo(), paymentID, 6450)
		refundStoreSeedMock(t, observer, order, refund.ResultSucceeded)
		trace := &refundHookTraceDB{pool: writer, rollbackClosedOnce: true}
		store := postgres.NewRefundStore(trace).WithHooks(postgres.RefundHooks{
			BeforeConfirmationCommit: func(context.Context, refund.RefundOrderID) error {
				return fmt.Errorf("refund store test: closed rollback: %w", refund.ErrHideRollbackReceipt)
			},
		})

		saved, err := store.ConfirmRefund(refundTestContext(t), order, refund.ResultSucceeded)
		if !errors.Is(err, refund.ErrUnavailable) {
			t.Fatalf("closed confirmation rollback returned %v, want unavailable", err)
		}
		if errors.Is(err, refund.ErrConfirmationIndeterminate) ||
			saved.Result == refund.ResultSucceeded || saved.Result == refund.ResultFailed {
			t.Fatal("an already-closed transaction was reported as a hidden confirmation")
		}
		if trace.realRollbackCount() == 0 {
			t.Fatal("closed-rollback confirmation did not attempt a real rollback")
		}
		if row, found := refundStoreReadRefundByID(t, observer, order.ID); !found ||
			row.Result != refund.ResultUnknown || row.ConfirmedAt != nil {
			t.Fatal("closed-rollback confirmation changed the refund row")
		}
	})
}

func TestRefundStoreConfirmationHookRequiresConfirmedRollback(t *testing.T) {
	observer := harness.OpenRefundPostgresPool(t)
	writer := harness.OpenRefundPostgresPool(t)
	client := refundTestNewClientID()
	paymentID := refundTestNewPayment(t, observer, client, 6350, payment.ResultSucceeded)
	order := refundStoreSeedUnknown(t, observer, refund.RefundOrderID(payment.NewUUIDv4()),
		client, refundTestNewOrderNo(), paymentID, 6350)
	refundStoreSeedMock(t, observer, order, refund.ResultSucceeded)
	faultDB := &refundStorePhaseDB{pool: writer, rollbackFault: true}
	store := postgres.NewRefundStore(faultDB).WithHooks(postgres.RefundHooks{
		BeforeConfirmationCommit: func(context.Context, refund.RefundOrderID) error {
			return fmt.Errorf("refund store test: rollback receipt fault: %w", refund.ErrHideRollbackReceipt)
		},
	})

	saved, err := store.ConfirmRefund(refundTestContext(t), order, refund.ResultSucceeded)
	if !errors.Is(err, refund.ErrUnavailable) {
		t.Fatalf("failed confirmation rollback receipt returned %v, want unavailable", err)
	}
	if saved.Result == refund.ResultSucceeded || saved.Result == refund.ResultFailed {
		t.Fatal("failed confirmation rollback receipt returned a terminal candidate")
	}
	if faultDB.rollbackFaults.Load() == 0 {
		t.Fatal("confirmation rollback receipt fault was not injected")
	}
	if row, found := refundStoreReadRefundByID(t, observer, order.ID); !found ||
		row.Result != refund.ResultUnknown || row.ConfirmedAt != nil {
		t.Fatal("failed confirmation rollback changed the refund row")
	}
}

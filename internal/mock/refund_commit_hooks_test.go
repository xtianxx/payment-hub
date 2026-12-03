//go:build integration

package mock

// Focused real-PostgreSQL tests for the Mock refund commit hooks. They reuse
// the Mock refund fixtures and add only a statement trace wrapper. The tests
// prove that hooks run only around the commit of a successfully inserted
// candidate, that an explicit hidden-rollback request performs a real rollback,
// and that both the explicit rollback and a hidden post-commit receipt use one
// bounded read-back of the same refund ID without resending the effect.

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"payment-hub/internal/refund"
	"payment-hub/tests/harness"
)

type refundMockTraceDB struct {
	pool *pgxpool.Pool

	mu                 sync.Mutex
	statements         []string
	commits            int
	realRollback       int
	rollbackClosedOnce bool
	rollbackClosedSent bool
}

func (db *refundMockTraceDB) BeginTx(ctx context.Context, opts pgx.TxOptions) (pgx.Tx, error) {
	tx, err := db.pool.BeginTx(ctx, opts)
	if err != nil {
		return nil, err
	}
	return &refundMockTraceTx{Tx: tx, db: db}, nil
}

func (db *refundMockTraceDB) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	db.record(sql)
	return db.pool.QueryRow(ctx, sql, args...)
}

func (db *refundMockTraceDB) record(sql string) {
	db.mu.Lock()
	defer db.mu.Unlock()
	db.statements = append(db.statements, strings.ToLower(sql))
}

func (db *refundMockTraceDB) recordCommit() {
	db.mu.Lock()
	defer db.mu.Unlock()
	db.commits++
}

func (db *refundMockTraceDB) recordRealRollback() {
	db.mu.Lock()
	defer db.mu.Unlock()
	db.realRollback++
}

func (db *refundMockTraceDB) takeClosedRollback() bool {
	db.mu.Lock()
	defer db.mu.Unlock()
	if !db.rollbackClosedOnce || db.rollbackClosedSent {
		return false
	}
	db.rollbackClosedSent = true
	return true
}

func (db *refundMockTraceDB) count(part string) int {
	db.mu.Lock()
	defer db.mu.Unlock()
	count := 0
	for _, statement := range db.statements {
		if strings.Contains(statement, part) {
			count++
		}
	}
	return count
}

func (db *refundMockTraceDB) insertCount() int {
	return db.count("insert into mock_refund_transactions")
}

func (db *refundMockTraceDB) readBackCount() int {
	db.mu.Lock()
	defer db.mu.Unlock()
	count := 0
	for _, statement := range db.statements {
		if strings.Contains(statement, "select") &&
			strings.Contains(statement, "from mock_refund_transactions") {
			count++
		}
	}
	return count
}

func (db *refundMockTraceDB) commitCount() int {
	db.mu.Lock()
	defer db.mu.Unlock()
	return db.commits
}

func (db *refundMockTraceDB) realRollbackCount() int {
	db.mu.Lock()
	defer db.mu.Unlock()
	return db.realRollback
}

type refundMockTraceTx struct {
	pgx.Tx
	db *refundMockTraceDB
}

func (tx *refundMockTraceTx) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	tx.db.record(sql)
	return tx.Tx.QueryRow(ctx, sql, args...)
}

func (tx *refundMockTraceTx) Commit(ctx context.Context) error {
	err := tx.Tx.Commit(ctx)
	if err == nil {
		tx.db.recordCommit()
	}
	return err
}

func (tx *refundMockTraceTx) Rollback(ctx context.Context) error {
	err := tx.Tx.Rollback(ctx)
	if err == nil {
		tx.db.recordRealRollback()
		if tx.db.takeClosedRollback() {
			// Simulate an already-closed transaction: the underlying rollback
			// happened, but the non-nil result must not become hidden-receipt
			// proof.
			return pgx.ErrTxClosed
		}
	}
	return err
}

func TestRefundMockCommitHooksBeforeRollback(t *testing.T) {
	pool := harness.OpenRefundPostgresPool(t)
	order := refundMockSeedOrder(t, pool, 2468)
	trace := &refundMockTraceDB{pool: pool}
	ctx, cancel := context.WithTimeout(context.Background(), refundMockTestBudget)
	defer cancel()

	var insertedBeforeHook, committedBeforeHook bool
	channel := NewRefundChannel(trace, nil).WithCommitHooks(
		func(context.Context, refund.RefundOrderID) error {
			insertedBeforeHook = trace.insertCount() == 1
			committedBeforeHook = trace.commitCount() != 0
			return fmt.Errorf("mock refund test: hide rollback receipt: %w", refund.ErrHideRollbackReceipt)
		},
		nil,
	)

	evidence, err := channel.InitiateRefund(ctx, order)
	if !errors.Is(err, refund.ErrUnavailable) {
		t.Fatalf("hidden Mock rollback returned %v, want unavailable", err)
	}
	if evidence.Fact != nil {
		t.Fatal("hidden Mock rollback returned evidence")
	}
	if !insertedBeforeHook || committedBeforeHook {
		t.Fatalf("Mock hook ran at insert=%t commit=%t, want after insert before commit",
			insertedBeforeHook, committedBeforeHook)
	}
	if trace.insertCount() != 1 {
		t.Fatalf("hidden Mock rollback attempted %d inserts, want 1", trace.insertCount())
	}
	if trace.commitCount() != 0 {
		t.Fatal("hidden Mock rollback attempted a commit")
	}
	if trace.realRollbackCount() == 0 {
		t.Fatal("hidden Mock rollback did not actually roll back")
	}
	if trace.readBackCount() != 1 {
		t.Fatalf("hidden Mock rollback performed %d read-backs, want 1", trace.readBackCount())
	}
	if stored := refundMockStoredFact(t, pool, order); stored.found || stored.count != 0 {
		t.Fatal("hidden Mock rollback left a committed fact")
	}
}

func TestRefundMockCommitHooksClosedRollbackCannotHideReceipt(t *testing.T) {
	pool := harness.OpenRefundPostgresPool(t)
	order := refundMockSeedOrder(t, pool, 1357)
	trace := &refundMockTraceDB{pool: pool, rollbackClosedOnce: true}
	ctx, cancel := context.WithTimeout(context.Background(), refundMockTestBudget)
	defer cancel()

	channel := NewRefundChannel(trace, nil).WithCommitHooks(
		func(context.Context, refund.RefundOrderID) error {
			return fmt.Errorf("mock refund test: closed rollback: %w", refund.ErrHideRollbackReceipt)
		},
		nil,
	)

	evidence, err := channel.InitiateRefund(ctx, order)
	if !errors.Is(err, refund.ErrUnavailable) {
		t.Fatalf("closed Mock rollback returned %v, want unavailable", err)
	}
	if evidence.Fact != nil {
		t.Fatal("closed Mock rollback returned evidence")
	}
	if trace.insertCount() != 1 {
		t.Fatalf("closed Mock rollback attempted %d inserts, want 1", trace.insertCount())
	}
	if trace.commitCount() != 0 {
		t.Fatal("closed Mock rollback attempted a commit")
	}
	if trace.realRollbackCount() == 0 {
		t.Fatal("closed Mock rollback did not attempt a real rollback")
	}
	if trace.readBackCount() != 0 {
		t.Fatalf("closed Mock rollback performed %d read-backs, want 0", trace.readBackCount())
	}
	if stored := refundMockStoredFact(t, pool, order); stored.found {
		t.Fatal("closed Mock rollback left a committed fact")
	}
}

func TestRefundMockCommitHooksOrdinaryBeforeError(t *testing.T) {
	pool := harness.OpenRefundPostgresPool(t)
	order := refundMockSeedOrder(t, pool, 3579)
	trace := &refundMockTraceDB{pool: pool}
	ctx, cancel := context.WithTimeout(context.Background(), refundMockTestBudget)
	defer cancel()

	var afterCalled bool
	channel := NewRefundChannel(trace, nil).WithCommitHooks(
		func(context.Context, refund.RefundOrderID) error {
			return errors.New("mock refund test: ordinary precommit fault")
		},
		func(context.Context, refund.RefundOrderID) error {
			afterCalled = true
			return nil
		},
	)

	evidence, err := channel.InitiateRefund(ctx, order)
	if !errors.Is(err, refund.ErrUnavailable) {
		t.Fatalf("ordinary Mock precommit error returned %v, want unavailable", err)
	}
	if evidence.Fact != nil {
		t.Fatal("ordinary Mock precommit error returned evidence")
	}
	if afterCalled {
		t.Fatal("post-commit hook ran after an ordinary precommit error")
	}
	if trace.insertCount() != 1 {
		t.Fatalf("ordinary Mock precommit error attempted %d inserts, want 1", trace.insertCount())
	}
	if trace.commitCount() != 0 {
		t.Fatal("ordinary Mock precommit error attempted a commit")
	}
	if trace.realRollbackCount() == 0 {
		t.Fatal("ordinary Mock precommit error did not actually roll back")
	}
	if trace.readBackCount() != 0 {
		t.Fatalf("ordinary Mock precommit error performed %d read-backs, want 0", trace.readBackCount())
	}
	if stored := refundMockStoredFact(t, pool, order); stored.found {
		t.Fatal("ordinary Mock precommit error left a committed fact")
	}
}

func TestRefundMockCommitHooksAfterErrorRecovers(t *testing.T) {
	pool := harness.OpenRefundPostgresPool(t)
	order := refundMockSeedOrder(t, pool, 4680)
	trace := &refundMockTraceDB{pool: pool}
	ctx, cancel := context.WithTimeout(context.Background(), refundMockTestBudget)
	defer cancel()

	var committedBeforeAfter bool
	channel := NewRefundChannel(trace, nil).WithCommitHooks(
		nil,
		func(context.Context, refund.RefundOrderID) error {
			committedBeforeAfter = trace.commitCount() == 1
			return errors.New("mock refund test: postcommit reply hidden")
		},
	)

	evidence, err := channel.InitiateRefund(ctx, order)
	if err != nil {
		t.Fatalf("hidden postcommit receipt was not recovered: %v", err)
	}
	requireRefundMockFact(t, evidence, refund.MockRefundSourceInitiation, order, refund.ResultSucceeded)
	if !committedBeforeAfter {
		t.Fatal("post-commit hook ran before the commit was confirmed")
	}
	if trace.insertCount() != 1 {
		t.Fatalf("hidden postcommit receipt attempted %d inserts, want 1", trace.insertCount())
	}
	if trace.commitCount() != 1 {
		t.Fatalf("hidden postcommit receipt observed %d commits, want 1", trace.commitCount())
	}
	if trace.readBackCount() != 1 {
		t.Fatalf("hidden postcommit receipt performed %d read-backs, want 1", trace.readBackCount())
	}
	if stored := refundMockStoredFact(t, pool, order); !stored.found ||
		stored.count != 1 || stored.result != refund.ResultSucceeded {
		t.Fatalf("hidden postcommit receipt stored %+v, want one SUCCEEDED fact", stored)
	}
}

func TestRefundMockCommitHooksOnlyForInsertedCandidate(t *testing.T) {
	pool := harness.OpenRefundPostgresPool(t)
	order := refundMockSeedOrder(t, pool, 5791)
	trace := &refundMockTraceDB{pool: pool}
	ctx, cancel := context.WithTimeout(context.Background(), refundMockTestBudget)
	defer cancel()

	first, err := NewRefundChannel(trace, nil).InitiateRefund(ctx, order)
	if err != nil {
		t.Fatalf("setup Mock initiation failed: %v", err)
	}
	requireRefundMockFact(t, first, refund.MockRefundSourceInitiation, order, refund.ResultSucceeded)

	beforeCalls, afterCalls := 0, 0
	duplicate := NewRefundChannel(trace, nil).WithCommitHooks(
		func(context.Context, refund.RefundOrderID) error {
			beforeCalls++
			return nil
		},
		func(context.Context, refund.RefundOrderID) error {
			afterCalls++
			return nil
		},
	)
	evidence, err := duplicate.InitiateRefund(ctx, order)
	if err != nil {
		t.Fatalf("duplicate Mock initiation failed: %v", err)
	}
	requireRefundMockFact(t, evidence, refund.MockRefundSourceInitiation, order, refund.ResultSucceeded)
	if beforeCalls != 0 || afterCalls != 0 {
		t.Fatalf("duplicate candidate called commit hooks before=%d after=%d, want 0/0", beforeCalls, afterCalls)
	}
	if trace.insertCount() != 2 {
		t.Fatalf("duplicate candidate made %d insert attempts, want one per call", trace.insertCount())
	}
	if trace.commitCount() != 1 {
		t.Fatalf("duplicate candidate observed %d commits, want 1", trace.commitCount())
	}
	if trace.readBackCount() != 1 {
		t.Fatalf("duplicate candidate performed %d read-backs, want 1", trace.readBackCount())
	}
	if stored := refundMockStoredFact(t, pool, order); !stored.found || stored.count != 1 ||
		stored.result != refund.ResultSucceeded {
		t.Fatalf("duplicate candidate stored %+v, want one committed SUCCEEDED fact", stored)
	}
}

func TestRefundMockWithCommitHooksCopiesAndDefaultsToNil(t *testing.T) {
	base := NewRefundChannel(nil, nil)
	before := func(context.Context, refund.RefundOrderID) error { return nil }
	derived := base.WithCommitHooks(before, before)
	if derived == base {
		t.Fatal("WithCommitHooks returned the receiver instead of a value copy")
	}
	if base.beforeCommit != nil || base.afterCommit != nil {
		t.Fatal("WithCommitHooks mutated the receiver")
	}
	if derived.beforeCommit == nil || derived.afterCommit == nil {
		t.Fatal("WithCommitHooks did not store both hooks")
	}
	plain := base.WithCommitHooks(nil, nil)
	if plain.beforeCommit != nil || plain.afterCommit != nil {
		t.Fatal("WithCommitHooks(nil, nil) did not preserve nil behavior")
	}
	var nilChannel *RefundChannel
	if nilChannel.WithCommitHooks(before, before) != nil {
		t.Fatal("nil receiver WithCommitHooks returned a channel")
	}
}

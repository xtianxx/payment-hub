//go:build integration

package postgres_test

// T013 real-PostgreSQL confirmation-commit boundary for the refund
// notification outbox.
//
// The test uses only the launcher-provided ordinary refund database and its
// restricted runtime role. It reuses the existing refund observation stops:
//
//   - BeforeConfirmationCommit with refund.ErrHideRollbackReceipt performs the
//     real rollback and then reports an unknown confirmation receipt;
//   - AfterConfirmationCommit never runs before a successful COMMIT, so an
//     error there hides only the receipt of an already committed transaction.
//
// The one extra test-only DB wrapper injects an outbox INSERT failure by
// writing a conflicting pending notification for the same refund inside the
// same real transaction. The product's own INSERT, unchanged, then receives a
// genuine PostgreSQL unique violation. The restricted runtime role has no
// CREATE/TRIGGER privilege, so no temporary trigger, product seam, or migration
// change is introduced to make the failure observable.
//
// Every branch is inspected through a fresh independent pool, using one SQL
// statement for the refund result and the notification counts, before any store
// read-back or recovery query can mask a partial commit.

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"payment-hub/internal/payment"
	"payment-hub/internal/postgres"
	"payment-hub/internal/refund"
	"payment-hub/tests/harness"
)

const refundConfirmationSnapshotSQL = `SELECT r.result, r.confirmed_at,
	(SELECT count(*) FROM refund_notifications n WHERE n.refund_id = r.id),
	(SELECT count(*) FROM refund_notifications n WHERE n.client_id = r.client_id),
	(SELECT count(*) FROM refund_notifications n WHERE n.payment_order_id = r.payment_order_id)
	FROM refund_orders r
	WHERE r.id = $1`

type refundConfirmationSnapshot struct {
	found                bool
	result               refund.Result
	confirmedAt          *time.Time
	refundNotifications  int
	clientNotifications  int
	paymentNotifications int
}

func refundConfirmationSnapshotRead(
	ctx context.Context,
	pool *pgxpool.Pool,
	id refund.RefundOrderID,
) (refundConfirmationSnapshot, error) {
	var (
		state       string
		confirmedAt *time.Time
		snapshot    refundConfirmationSnapshot
	)
	err := pool.QueryRow(ctx, refundConfirmationSnapshotSQL, string(id)).Scan(
		&state,
		&confirmedAt,
		&snapshot.refundNotifications,
		&snapshot.clientNotifications,
		&snapshot.paymentNotifications,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return refundConfirmationSnapshot{}, nil
	}
	if err != nil {
		return refundConfirmationSnapshot{}, err
	}
	snapshot.found = true
	snapshot.result = refund.Result(state)
	snapshot.confirmedAt = confirmedAt
	return snapshot, nil
}

func refundConfirmationSnapshotRequire(
	t *testing.T,
	pool *pgxpool.Pool,
	id refund.RefundOrderID,
	label string,
) refundConfirmationSnapshot {
	t.Helper()
	snapshot, err := refundConfirmationSnapshotRead(refundTestContext(t), pool, id)
	if err != nil {
		t.Fatalf("%s: independent committed read failed (SQLSTATE %s)", label, refundTestSQLState(err))
	}
	if !snapshot.found {
		t.Fatalf("%s: refund row is missing", label)
	}
	return snapshot
}

func refundConfirmationRequireNotCommitted(t *testing.T, snapshot refundConfirmationSnapshot, label string) {
	t.Helper()
	if !snapshot.found {
		t.Fatalf("%s: refund row is missing", label)
	}
	if snapshot.result != refund.ResultUnknown || snapshot.confirmedAt != nil {
		t.Fatalf("%s: refund result/confirmed_at = %s/%v, want UNKNOWN/NULL",
			label, snapshot.result, snapshot.confirmedAt)
	}
	if snapshot.refundNotifications != 0 || snapshot.clientNotifications != 0 ||
		snapshot.paymentNotifications != 0 {
		t.Fatalf("%s: notification counts by refund/client/payment = %d/%d/%d, want 0/0/0",
			label, snapshot.refundNotifications, snapshot.clientNotifications,
			snapshot.paymentNotifications)
	}
}

func refundConfirmationRequireCommitted(t *testing.T, snapshot refundConfirmationSnapshot, label string) {
	t.Helper()
	if !snapshot.found {
		t.Fatalf("%s: refund row is missing", label)
	}
	if snapshot.result != refund.ResultSucceeded || snapshot.confirmedAt == nil {
		t.Fatalf("%s: refund result/confirmed_at = %s/%v, want SUCCEEDED/non-NULL",
			label, snapshot.result, snapshot.confirmedAt)
	}
	if snapshot.refundNotifications != 1 || snapshot.clientNotifications != 1 ||
		snapshot.paymentNotifications != 1 {
		t.Fatalf("%s: notification counts by refund/client/payment = %d/%d/%d, want 1/1/1",
			label, snapshot.refundNotifications, snapshot.clientNotifications,
			snapshot.paymentNotifications)
	}
}

func TestRefundNotificationConfirmation(t *testing.T) {
	observer := harness.OpenRefundPostgresPool(t)
	writer := harness.OpenRefundPostgresPool(t)

	t.Run("outbox insert failure leaves UNKNOWN with no notification", func(t *testing.T) {
		order := refundNotificationOutboxRegister(t, writer, observer, refund.ResultSucceeded)
		faultDB := &refundNotificationConfirmationFaultDB{
			pool:                       writer,
			injectOutboxInsertConflict: true,
		}
		hookRan := false
		store := postgres.NewRefundStore(faultDB).
			WithNotificationsEnabled(func(clientID string) bool {
				return clientID == order.ClientID
			}).
			WithHooks(postgres.RefundHooks{
				BeforeConfirmationCommit: func(context.Context, refund.RefundOrderID) error {
					hookRan = true
					return nil
				},
			})

		saved, err := store.ConfirmRefund(refundTestContext(t), order, refund.ResultSucceeded)
		if !errors.Is(err, refund.ErrUnavailable) {
			t.Fatalf("outbox insert failure returned %v, want unavailable", err)
		}
		refundStoreRequireSafeError(t, err, "outbox insert failure")
		if saved.Result == refund.ResultSucceeded || saved.Result == refund.ResultFailed {
			t.Fatal("outbox insert failure returned the candidate terminal result")
		}
		if hookRan {
			t.Fatal("outbox insert failure reached the pre-commit observation")
		}
		seedErr, insertState, insertConstraint := faultDB.injectionFailure()
		if seedErr != nil {
			t.Fatalf("conflicting outbox fixture insert failed: %v", seedErr)
		}
		if got := faultDB.injections.Load(); got != 1 {
			t.Fatalf("outbox insert conflict injections = %d, want one", got)
		}
		if insertState != "23505" || insertConstraint != refundNotificationsRefundKey {
			t.Fatalf("outbox insert failure = SQLSTATE %s constraint %q, want a real %s violation",
				insertState, insertConstraint, refundNotificationsRefundKey)
		}
		if got := faultDB.commits.Load(); got != 0 {
			t.Fatalf("outbox insert failure attempted COMMIT %d time(s)", got)
		}
		if got := faultDB.realRollbacks.Load(); got == 0 {
			t.Fatal("outbox insert failure did not really roll back")
		}

		// A fresh independent pool observes both tables in one statement before
		// any store read-back. Neither the refund candidate nor the outbox row
		// may survive the failed insert.
		committed := harness.OpenRefundPostgresPool(t)
		snapshot := refundConfirmationSnapshotRequire(t, committed, order.ID, "outbox insert failure")
		refundConfirmationRequireNotCommitted(t, snapshot, "outbox insert failure")
	})

	t.Run("unknown commit receipt after a real commit shows SUCCEEDED and one notification", func(t *testing.T) {
		order := refundNotificationOutboxRegister(t, writer, observer, refund.ResultSucceeded)
		trace := &refundHookTraceDB{pool: writer}
		var postCommit refundConfirmationSnapshot
		store := postgres.NewRefundStore(trace).
			WithNotificationsEnabled(func(clientID string) bool {
				return clientID == order.ClientID
			}).
			WithHooks(postgres.RefundHooks{
				AfterConfirmationCommit: func(ctx context.Context, refundID refund.RefundOrderID) error {
					if refundID != order.ID {
						return errors.New("post-commit hook saw a different refund id")
					}
					snapshot, err := refundConfirmationSnapshotRead(ctx, observer, order.ID)
					if err != nil {
						return err
					}
					postCommit = snapshot
					return errors.New("refund notification confirmation test: hide post-commit receipt")
				},
			})

		saved, err := store.ConfirmRefund(refundTestContext(t), order, refund.ResultSucceeded)
		if !errors.Is(err, refund.ErrConfirmationIndeterminate) {
			t.Fatalf("hidden post-commit receipt returned %v, want confirmation indeterminate", err)
		}
		refundStoreRequireSafeError(t, err, "hidden post-commit receipt")
		if saved.Result == refund.ResultSucceeded || saved.Result == refund.ResultFailed {
			t.Fatal("hidden post-commit receipt returned the candidate terminal result")
		}
		if got := trace.commitCount(); got != 1 {
			t.Fatalf("hidden post-commit receipt COMMIT count = %d, want one", got)
		}
		if got := trace.realRollbackCount(); got != 0 {
			t.Fatalf("hidden post-commit receipt real rollback count = %d, want zero", got)
		}
		refundConfirmationRequireCommitted(t, postCommit, "post-commit observation")

		committed := harness.OpenRefundPostgresPool(t)
		snapshot := refundConfirmationSnapshotRequire(t, committed, order.ID, "hidden post-commit receipt")
		refundConfirmationRequireCommitted(t, snapshot, "hidden post-commit receipt")

		fact, found := refundNotificationOutboxRead(t, committed, order.ID)
		if !found {
			t.Fatal("actually committed confirmation did not persist a refund notification")
		}
		if payment.ValidateUUIDv4(fact.id) != nil {
			t.Fatalf("notification id %q is not UUIDv4", fact.id)
		}
		if fact.refundID != string(order.ID) || fact.paymentID != string(order.PaymentOrderID) ||
			fact.client != order.ClientID || fact.orderNo != order.RefundOrderNo ||
			fact.result != "SUCCEEDED" {
			t.Fatalf("notification identity mismatch: %+v", fact)
		}
		if fact.status != "PENDING" || fact.attemptCount != 0 ||
			fact.nextAttemptAt != nil || fact.currentAttemptNumber != nil ||
			fact.currentAttemptRegisteredAt != nil || fact.currentAttemptDeadline != nil ||
			fact.currentAttemptFinishedAt != nil || fact.currentAttemptConfirmed != nil ||
			fact.lastFailure != nil || fact.confirmedAt != nil {
			t.Fatalf("new notification is not pristine PENDING: %+v", fact)
		}
		if snapshot.confirmedAt == nil ||
			!fact.createdAt.Equal(*snapshot.confirmedAt) ||
			!fact.updatedAt.Equal(*snapshot.confirmedAt) {
			t.Fatalf("notification timestamps do not match the refund confirmation: created=%v updated=%v confirmed=%v",
				fact.createdAt, fact.updatedAt, snapshot.confirmedAt)
		}
	})

	t.Run("unknown commit receipt after a real rollback leaves UNKNOWN with no notification", func(t *testing.T) {
		order := refundNotificationOutboxRegister(t, writer, observer, refund.ResultSucceeded)
		trace := &refundHookTraceDB{pool: writer}
		var beforeCommit refundConfirmationSnapshot
		store := postgres.NewRefundStore(trace).
			WithNotificationsEnabled(func(clientID string) bool {
				return clientID == order.ClientID
			}).
			WithHooks(postgres.RefundHooks{
				BeforeConfirmationCommit: func(ctx context.Context, refundID refund.RefundOrderID) error {
					if refundID != order.ID {
						return errors.New("pre-commit hook saw a different refund id")
					}
					snapshot, err := refundConfirmationSnapshotRead(ctx, observer, order.ID)
					if err != nil {
						return err
					}
					beforeCommit = snapshot
					return fmt.Errorf(
						"refund notification confirmation test: hide rollback receipt: %w",
						refund.ErrHideRollbackReceipt,
					)
				},
			})

		saved, err := store.ConfirmRefund(refundTestContext(t), order, refund.ResultSucceeded)
		if !errors.Is(err, refund.ErrConfirmationIndeterminate) {
			t.Fatalf("hidden rollback receipt returned %v, want confirmation indeterminate", err)
		}
		refundStoreRequireSafeError(t, err, "hidden rollback receipt")
		if saved.Result == refund.ResultSucceeded || saved.Result == refund.ResultFailed {
			t.Fatal("hidden rollback receipt returned the candidate terminal result")
		}
		if got := trace.commitCount(); got != 0 {
			t.Fatalf("hidden rollback receipt attempted COMMIT %d time(s)", got)
		}
		if got := trace.realRollbackCount(); got == 0 {
			t.Fatal("hidden rollback receipt did not really roll back")
		}
		refundConfirmationRequireNotCommitted(t, beforeCommit, "pre-commit observation")

		committed := harness.OpenRefundPostgresPool(t)
		snapshot := refundConfirmationSnapshotRequire(t, committed, order.ID, "hidden rollback receipt")
		refundConfirmationRequireNotCommitted(t, snapshot, "hidden rollback receipt")
	})
}

var (
	_ postgres.DB = (*refundNotificationConfirmationFaultDB)(nil)
	_ pgx.Tx      = (*refundNotificationConfirmationFaultTx)(nil)
)

// refundNotificationConfirmationFaultDB is a narrow real-pool wrapper for the
// pre-commit outbox write failure. It never changes the schema and never
// fabricates a database error: its conflicting fixture row is written by the
// same restricted role inside the same transaction, then the product's own
// INSERT is executed unchanged and fails on the real unique constraint.
type refundNotificationConfirmationFaultDB struct {
	pool                       *pgxpool.Pool
	injectOutboxInsertConflict bool

	injected      atomic.Bool
	injections    atomic.Int32
	commits       atomic.Int32
	realRollbacks atomic.Int32

	mu              sync.Mutex
	seedErr         error
	outboxInsertErr error
}

func (db *refundNotificationConfirmationFaultDB) BeginTx(ctx context.Context, opts pgx.TxOptions) (pgx.Tx, error) {
	tx, err := db.pool.BeginTx(ctx, opts)
	if err != nil {
		return nil, err
	}
	return &refundNotificationConfirmationFaultTx{Tx: tx, db: db}, nil
}

func (db *refundNotificationConfirmationFaultDB) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	return db.pool.QueryRow(ctx, sql, args...)
}

func (db *refundNotificationConfirmationFaultDB) recordSeedFailure(err error) {
	db.mu.Lock()
	defer db.mu.Unlock()
	db.seedErr = err
}

func (db *refundNotificationConfirmationFaultDB) recordOutboxInsertFailure(err error) {
	db.mu.Lock()
	defer db.mu.Unlock()
	db.outboxInsertErr = err
}

func (db *refundNotificationConfirmationFaultDB) injectionFailure() (seed error, state, constraint string) {
	db.mu.Lock()
	defer db.mu.Unlock()
	var pgErr *pgconn.PgError
	if errors.As(db.outboxInsertErr, &pgErr) {
		state = pgErr.Code
		constraint = pgErr.ConstraintName
	} else if db.outboxInsertErr != nil {
		state = "none"
	}
	return db.seedErr, state, constraint
}

type refundNotificationConfirmationFaultTx struct {
	pgx.Tx
	db *refundNotificationConfirmationFaultDB
}

func (tx *refundNotificationConfirmationFaultTx) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	if tx.db.injectOutboxInsertConflict &&
		strings.Contains(strings.ToLower(sql), "insert into refund_notifications") &&
		len(args) == 7 &&
		tx.db.injected.CompareAndSwap(false, true) {
		// Write one conflicting PENDING row for the same refund through the
		// same real transaction. The product's own INSERT below is left
		// unchanged, so PostgreSQL reports the genuine refund-id unique
		// violation and the transaction is rolled back as a whole.
		now := time.Now().UTC()
		if _, err := tx.Tx.Exec(ctx, refundNotificationInsertPendingSQL,
			payment.NewUUIDv4(), args[1], args[2], args[3], args[4], args[5],
			"PENDING", now, now,
		); err != nil {
			tx.db.recordSeedFailure(err)
			return pgconn.CommandTag{}, err
		}
		tx.db.injections.Add(1)
		tag, err := tx.Tx.Exec(ctx, sql, args...)
		tx.db.recordOutboxInsertFailure(err)
		return tag, err
	}
	return tx.Tx.Exec(ctx, sql, args...)
}

func (tx *refundNotificationConfirmationFaultTx) Commit(ctx context.Context) error {
	tx.db.commits.Add(1)
	return tx.Tx.Commit(ctx)
}

func (tx *refundNotificationConfirmationFaultTx) Rollback(ctx context.Context) error {
	err := tx.Tx.Rollback(ctx)
	if err == nil {
		tx.db.realRollbacks.Add(1)
	}
	return err
}

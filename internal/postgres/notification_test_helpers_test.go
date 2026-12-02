//go:build integration

package postgres_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"payment-hub/internal/payment"
	"payment-hub/internal/postgres"
)

const notificationTestBudget = 5 * time.Second

var (
	errNotificationTestCommitUnknown  = errors.New("notification test commit reply unknown")
	errNotificationTestCommitRollback = errors.New("notification test commit rollback")
	errNotificationTestInsertFault    = errors.New("notification test outbox insert fault")
)

type notificationTestRow struct {
	ID                         string
	PaymentOrderID             string
	ClientID                   string
	BusinessOrderNo            string
	Result                     string
	Status                     string
	AttemptCount               int16
	NextAttemptAt              *time.Time
	CurrentAttemptNumber       *int16
	CurrentAttemptRegisteredAt *time.Time
	CurrentAttemptDeadline     *time.Time
	CurrentAttemptFinishedAt   *time.Time
	CurrentAttemptConfirmed    *bool
	LastFailure                *string
	CreatedAt                  time.Time
	ConfirmedAt                *time.Time
}

func notificationTestNewClientID() string {
	return committedTestNewClientID()
}

func notificationTestNewUnknownOrder(t *testing.T, pool *pgxpool.Pool, clientID string) payment.PaymentOrder {
	t.Helper()
	order := committedTestNewUnknownOrder(clientID, committedTestNewBusinessOrderNo(), 4321)
	committedTestInsertOrder(t, pool, order)
	return order
}

func notificationTestEnabledStore(pool *pgxpool.Pool, clientID string) *postgres.Store {
	return postgres.NewStore(pool, nil).WithNotificationsEnabled(func(id string) bool {
		return id == clientID
	})
}

func notificationTestAcceptFirst(t *testing.T, pool *pgxpool.Pool, clientID string) (payment.PaymentOrder, string) {
	t.Helper()
	order := notificationTestNewUnknownOrder(t, pool, clientID)
	store := notificationTestEnabledStore(pool, clientID)
	observation := committedTestAcceptedObservation(order, nil)
	ctx, cancel := context.WithTimeout(context.Background(), notificationTestBudget)
	defer cancel()
	if _, err := store.SaveObservation(ctx, observation); err != nil {
		t.Fatalf("first accepted save failed: %s", committedTestErrorClass(err))
	}
	row, found := notificationTestReadRow(t, pool, order.ID)
	if !found {
		t.Fatal("first accepted save did not create an outbox row")
	}
	return order, row.ID
}

func notificationTestReadRow(t *testing.T, pool *pgxpool.Pool, orderID payment.PaymentOrderID) (notificationTestRow, bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), notificationTestBudget)
	defer cancel()
	var row notificationTestRow
	err := pool.QueryRow(ctx, `SELECT id::text, payment_order_id::text, client_id, business_order_no,
		result, status, attempt_count, next_attempt_at,
		current_attempt_number, current_attempt_registered_at, current_attempt_deadline,
		current_attempt_finished_at, current_attempt_confirmed, last_failure, created_at, confirmed_at
		FROM payment_notifications WHERE payment_order_id = $1`, string(orderID)).Scan(
		&row.ID,
		&row.PaymentOrderID,
		&row.ClientID,
		&row.BusinessOrderNo,
		&row.Result,
		&row.Status,
		&row.AttemptCount,
		&row.NextAttemptAt,
		&row.CurrentAttemptNumber,
		&row.CurrentAttemptRegisteredAt,
		&row.CurrentAttemptDeadline,
		&row.CurrentAttemptFinishedAt,
		&row.CurrentAttemptConfirmed,
		&row.LastFailure,
		&row.CreatedAt,
		&row.ConfirmedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return notificationTestRow{}, false
	}
	if err != nil {
		t.Fatalf("notification row read failed (SQLSTATE %s)", committedTestSQLState(err))
	}
	return row, true
}

func notificationTestCount(t *testing.T, pool *pgxpool.Pool, orderID payment.PaymentOrderID) int {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), notificationTestBudget)
	defer cancel()
	var count int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM payment_notifications WHERE payment_order_id = $1`, string(orderID)).Scan(&count); err != nil {
		t.Fatalf("notification count failed (SQLSTATE %s)", committedTestSQLState(err))
	}
	return count
}

func notificationTestRequireTime(t *testing.T, label string, got *time.Time, want time.Time) {
	t.Helper()
	if got == nil {
		t.Fatalf("%s: expected a timestamp, got NULL", label)
	}
	if !got.Equal(want) {
		t.Fatalf("%s: timestamp does not match the persisted fact", label)
	}
}

// notificationTestDB is a narrow real-pool wrapper with explicit commit and
// SQL faults. It never changes the migrated schema.
type notificationTestDB struct {
	pool                   *pgxpool.Pool
	commitUnknown          bool
	commitRollback         bool
	failNotificationInsert bool
}

func (db *notificationTestDB) BeginTx(ctx context.Context, opts pgx.TxOptions) (pgx.Tx, error) {
	tx, err := db.pool.BeginTx(ctx, opts)
	if err != nil {
		return nil, err
	}
	return &notificationTestTx{Tx: tx, db: db}, nil
}

func (db *notificationTestDB) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	return db.pool.QueryRow(ctx, sql, args...)
}

type notificationTestTx struct {
	pgx.Tx
	db *notificationTestDB
}

func (tx *notificationTestTx) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	if tx.db.failNotificationInsert && strings.Contains(strings.ToLower(sql), "insert into payment_notifications") {
		return pgconn.CommandTag{}, errNotificationTestInsertFault
	}
	return tx.Tx.Exec(ctx, sql, args...)
}

func (tx *notificationTestTx) Commit(ctx context.Context) error {
	switch {
	case tx.db.commitUnknown:
		if err := tx.Tx.Commit(ctx); err != nil {
			return err
		}
		return errNotificationTestCommitUnknown
	case tx.db.commitRollback:
		if err := tx.Tx.Rollback(ctx); err != nil && !errors.Is(err, pgx.ErrTxClosed) {
			return err
		}
		return errNotificationTestCommitRollback
	default:
		return tx.Tx.Commit(ctx)
	}
}

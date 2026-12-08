//go:build integration

package postgres_test

// Focused real-PostgreSQL contract for the refund notification outbox created
// by the first reliable UNKNOWN -> SUCCEEDED confirmation. The test observes
// the committed row directly through an independent restricted pool and uses a
// pre-commit hook to prove the refund and notification are still invisible to
// other connections until the same transaction commits.

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"payment-hub/internal/payment"
	"payment-hub/internal/postgres"
	"payment-hub/internal/refund"
	"payment-hub/tests/harness"
)

type refundNotificationOutboxFact struct {
	id, refundID, paymentID, client, orderNo, result, status string
	attemptCount                                             int16
	nextAttemptAt                                            *time.Time
	currentAttemptNumber                                     *int16
	currentAttemptRegisteredAt                               *time.Time
	currentAttemptDeadline                                   *time.Time
	currentAttemptFinishedAt                                 *time.Time
	currentAttemptConfirmed                                  *bool
	lastFailure                                              *string
	createdAt, updatedAt                                     time.Time
	confirmedAt                                              *time.Time
}

func refundNotificationOutboxRead(t *testing.T, pool *pgxpool.Pool, refundID refund.RefundOrderID) (refundNotificationOutboxFact, bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var fact refundNotificationOutboxFact
	err := pool.QueryRow(ctx, `
		SELECT id::text, refund_id::text, payment_order_id::text, client_id,
		       refund_order_no, result, status, attempt_count, next_attempt_at,
		       current_attempt_number, current_attempt_registered_at,
		       current_attempt_deadline, current_attempt_finished_at,
		       current_attempt_confirmed, last_failure, created_at, updated_at,
		       confirmed_at
		FROM refund_notifications WHERE refund_id = $1
	`, string(refundID)).Scan(
		&fact.id, &fact.refundID, &fact.paymentID, &fact.client, &fact.orderNo,
		&fact.result, &fact.status, &fact.attemptCount, &fact.nextAttemptAt,
		&fact.currentAttemptNumber, &fact.currentAttemptRegisteredAt,
		&fact.currentAttemptDeadline, &fact.currentAttemptFinishedAt,
		&fact.currentAttemptConfirmed, &fact.lastFailure, &fact.createdAt,
		&fact.updatedAt, &fact.confirmedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return refundNotificationOutboxFact{}, false
	}
	if err != nil {
		t.Fatalf("refund notification outbox read failed (SQLSTATE %s)", refundTestSQLState(err))
	}
	return fact, true
}

func refundNotificationOutboxCount(t *testing.T, pool *pgxpool.Pool, refundID refund.RefundOrderID) int {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var count int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM refund_notifications WHERE refund_id = $1`, string(refundID),
	).Scan(&count); err != nil {
		t.Fatalf("refund notification outbox count failed (SQLSTATE %s)", refundTestSQLState(err))
	}
	return count
}

func refundNotificationOutboxRegister(
	t *testing.T,
	writer, observer *pgxpool.Pool,
	mockResult refund.Result,
) refund.RefundOrder {
	t.Helper()
	client := refundTestNewClientID()
	// Retire this root's still-PENDING fixture before the pool closes so a
	// later global RegisterNext cannot claim it.
	harness.RetirePendingRefundNotificationFixtures(t, writer, client)
	paymentID := refundTestNewPayment(t, observer, client, 4800, payment.ResultSucceeded)
	ctx := refundTestContext(t)
	registered, err := postgres.NewRefundStore(writer).RegisterRefund(
		ctx, refundStoreNewInput(client, refundTestNewOrderNo(), paymentID),
	)
	if err != nil || registered.Outcome != refund.RegistrationCreated || registered.Order == nil {
		t.Fatalf("refund notification outbox setup registration failed: outcome=%s err=%v",
			registered.Outcome, err)
	}
	order := *registered.Order
	if mockResult != "" {
		refundStoreSeedMock(t, observer, order, mockResult)
	}
	return order
}

func TestRefundNotificationOutbox(t *testing.T) {
	observer := harness.OpenRefundPostgresPool(t)
	writer := harness.OpenRefundPostgresPool(t)

	t.Run("nil receiver and clone keep the eligibility predicate fixed", func(t *testing.T) {
		var nilStore *postgres.RefundStore
		if got := nilStore.WithNotificationsEnabled(func(string) bool { return true }); got != nil {
			t.Fatal("nil refund store clone returned a non-nil store")
		}

		disabled := postgres.NewRefundStore(writer)
		seen := ""
		enabled := disabled.WithNotificationsEnabled(func(clientID string) bool {
			seen = clientID
			return clientID == "never-matches"
		})
		if enabled == nil || enabled == disabled {
			t.Fatal("WithNotificationsEnabled did not return an independent store")
		}
		if seen != "" {
			t.Fatal("eligibility predicate was evaluated before confirmation")
		}

		// The disabled receiver stays disabled after the clone is created.
		first := refundNotificationOutboxRegister(t, writer, observer, refund.ResultSucceeded)
		if _, err := disabled.ConfirmRefund(refundTestContext(t), first, refund.ResultSucceeded); err != nil {
			t.Fatalf("disabled-store confirmation failed: %v", err)
		}
		if got := refundNotificationOutboxCount(t, observer, first.ID); got != 0 {
			t.Fatalf("disabled store persisted %d notification(s), want zero", got)
		}

		// The clone's fixed predicate is evaluated only for this actual
		// confirmation and its false result still commits the refund alone.
		second := refundNotificationOutboxRegister(t, writer, observer, refund.ResultSucceeded)
		if _, err := enabled.ConfirmRefund(refundTestContext(t), second, refund.ResultSucceeded); err != nil {
			t.Fatalf("clone-store confirmation failed: %v", err)
		}
		if seen != second.ClientID {
			t.Fatalf("eligibility predicate saw client %q want %q", seen, second.ClientID)
		}
		if got := refundNotificationOutboxCount(t, observer, second.ID); got != 0 {
			t.Fatalf("non-matching clone predicate persisted %d notification(s), want zero", got)
		}
	})

	t.Run("enabled client receives one pre-commit durable notification", func(t *testing.T) {
		order := refundNotificationOutboxRegister(t, writer, observer, refund.ResultSucceeded)

		var precommitRefund, precommitNotifications int
		store := postgres.NewRefundStore(writer).
			WithNotificationsEnabled(func(clientID string) bool { return clientID == order.ClientID }).
			WithHooks(postgres.RefundHooks{
				BeforeConfirmationCommit: func(ctx context.Context, refundID refund.RefundOrderID) error {
					if refundID != order.ID {
						return errors.New("pre-commit hook received a different refund id")
					}
					var result string
					if err := observer.QueryRow(ctx,
						`SELECT result FROM refund_orders WHERE id = $1`, string(order.ID),
					).Scan(&result); err != nil {
						return err
					}
					if result != string(refund.ResultUnknown) {
						return errors.New("refund became visible before commit")
					}
					if err := observer.QueryRow(ctx,
						`SELECT count(*) FROM refund_notifications WHERE refund_id = $1`, string(order.ID),
					).Scan(&precommitNotifications); err != nil {
						return err
					}
					if precommitNotifications != 0 {
						return errors.New("notification became visible before commit")
					}
					precommitRefund = 1
					return nil
				},
			})

		saved, err := store.ConfirmRefund(refundTestContext(t), order, refund.ResultSucceeded)
		if err != nil {
			t.Fatalf("enabled confirmation failed: %v", err)
		}
		if precommitRefund != 1 {
			t.Fatal("pre-commit hook was not reached")
		}
		if saved.Result != refund.ResultSucceeded || saved.ConfirmedAt == nil {
			t.Fatal("confirmation did not return the committed SUCCEEDED refund")
		}

		fact, found := refundNotificationOutboxRead(t, observer, order.ID)
		if !found {
			t.Fatal("confirmation did not persist a refund notification")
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
		if !fact.createdAt.Equal(*saved.ConfirmedAt) || !fact.updatedAt.Equal(*saved.ConfirmedAt) {
			t.Fatalf("notification timestamps do not match confirmation: created=%v updated=%v confirmed=%v",
				fact.createdAt, fact.updatedAt, *saved.ConfirmedAt)
		}
		if got := refundNotificationOutboxCount(t, observer, order.ID); got != 1 {
			t.Fatalf("notification count = %d, want exactly one", got)
		}

		// The already-confirmed read-only path must not add another row.
		again, err := store.ConfirmRefund(refundTestContext(t), saved, refund.ResultSucceeded)
		if err != nil {
			t.Fatalf("already-confirmed readback failed: %v", err)
		}
		if again.Result != refund.ResultSucceeded || again.ConfirmedAt == nil {
			t.Fatal("already-confirmed readback changed the terminal state")
		}
		if got := refundNotificationOutboxCount(t, observer, order.ID); got != 1 {
			t.Fatalf("read-only replay persisted %d notifications, want one", got)
		}
	})

	t.Run("explicit FAILED does not create a notification", func(t *testing.T) {
		order := refundNotificationOutboxRegister(t, writer, observer, refund.ResultFailed)
		store := postgres.NewRefundStore(writer).
			WithNotificationsEnabled(func(clientID string) bool { return clientID == order.ClientID })
		saved, err := store.ConfirmRefund(refundTestContext(t), order, refund.ResultFailed)
		if err != nil {
			t.Fatalf("FAILED confirmation failed: %v", err)
		}
		if saved.Result != refund.ResultFailed || saved.ConfirmedAt == nil {
			t.Fatal("FAILED confirmation did not persist its terminal result")
		}
		if got := refundNotificationOutboxCount(t, observer, order.ID); got != 0 {
			t.Fatalf("FAILED confirmation persisted %d notification(s), want zero", got)
		}
	})

	t.Run("already confirmed success is not backfilled after enablement", func(t *testing.T) {
		order := refundNotificationOutboxRegister(t, writer, observer, refund.ResultSucceeded)
		disabled := postgres.NewRefundStore(writer)
		saved, err := disabled.ConfirmRefund(refundTestContext(t), order, refund.ResultSucceeded)
		if err != nil {
			t.Fatalf("pre-enablement confirmation failed: %v", err)
		}
		if got := refundNotificationOutboxCount(t, observer, order.ID); got != 0 {
			t.Fatalf("pre-enablement confirmation persisted %d notification(s)", got)
		}

		enabled := disabled.WithNotificationsEnabled(func(clientID string) bool {
			return clientID == order.ClientID
		})
		replayed, err := enabled.ConfirmRefund(refundTestContext(t), saved, refund.ResultSucceeded)
		if err != nil {
			t.Fatalf("post-enablement readback failed: %v", err)
		}
		if replayed.Result != refund.ResultSucceeded || replayed.ConfirmedAt == nil {
			t.Fatal("post-enablement readback changed the terminal state")
		}
		if got := refundNotificationOutboxCount(t, observer, order.ID); got != 0 {
			t.Fatalf("post-enablement read-only path backfilled %d notification(s)", got)
		}
	})
}

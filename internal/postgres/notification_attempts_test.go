//go:build integration

package postgres_test

import (
	"context"
	"testing"
	"time"

	"payment-hub/internal/notification"
	"payment-hub/internal/payment"
	"payment-hub/internal/postgres"
	"payment-hub/tests/harness"
)

func TestNotificationAttemptRegistrationIntegration(t *testing.T) {
	writer := harness.OpenCommittedPostgresPool(t)

	t.Run("first registration commits and is not repeated", func(t *testing.T) {
		clientID := notificationTestNewClientID()
		committedTestCleanup(t, writer, clientID)
		order, _ := notificationTestAcceptFirst(t, writer, clientID)
		store := postgres.NewStore(writer, nil)
		now := time.Now().UTC().Truncate(time.Microsecond)
		ctx, cancel := context.WithTimeout(context.Background(), notificationTestBudget)
		defer cancel()

		attempt, err := store.RegisterNext(ctx, now)
		if err != nil {
			t.Fatalf("first registration failed: %v", err)
		}
		if attempt == nil {
			t.Fatal("first registration returned no attempt")
		}
		if attempt.ClientID != clientID || attempt.Number != 1 ||
			attempt.Message.PaymentID != string(order.ID) ||
			attempt.Message.BusinessOrderNo != order.BusinessOrderNo ||
			attempt.Message.Result != string(payment.ResultSucceeded) ||
			!attempt.RegisteredAt.Equal(now) ||
			!attempt.Deadline.Equal(now.Add(notification.AttemptBudget)) {
			t.Fatal("first attempt does not match the committed notification")
		}
		row, found := notificationTestReadRow(t, writer, order.ID)
		if !found || row.AttemptCount != 1 || row.Status != "PENDING" ||
			row.CurrentAttemptNumber == nil || *row.CurrentAttemptNumber != 1 ||
			row.NextAttemptAt != nil || row.CurrentAttemptFinishedAt != nil {
			t.Fatal("first registration was not durably recorded")
		}
		notificationTestRequireTime(t, "registered_at", row.CurrentAttemptRegisteredAt, now)
		notificationTestRequireTime(t, "deadline", row.CurrentAttemptDeadline, now.Add(notification.AttemptBudget))

		if second, err := store.RegisterNext(ctx, now.Add(time.Second)); err != nil {
			t.Fatalf("registration while an attempt is open failed: %v", err)
		} else if second != nil {
			t.Fatal("registration while an attempt is open returned a second attempt")
		}

		if err := store.Finish(ctx, *attempt, notification.Outcome{
			FinishedAt: now.Add(500 * time.Millisecond),
			Confirmed:  true,
		}); err != nil {
			t.Fatalf("confirmed finish failed: %v", err)
		}
		row, found = notificationTestReadRow(t, writer, order.ID)
		if !found || row.Status != "CONFIRMED" || row.AttemptCount != 1 ||
			row.CurrentAttemptConfirmed == nil || !*row.CurrentAttemptConfirmed ||
			row.NextAttemptAt != nil || row.ConfirmedAt == nil {
			t.Fatal("confirmed finish did not persist the terminal state")
		}
		if later, err := store.RegisterNext(ctx, now.Add(time.Hour)); err != nil {
			t.Fatalf("registration after confirmation failed: %v", err)
		} else if later != nil {
			t.Fatal("confirmed notification was registered again")
		}
	})

	t.Run("registration with unknown commit returns only a verified attempt", func(t *testing.T) {
		clientID := notificationTestNewClientID()
		committedTestCleanup(t, writer, clientID)
		order, _ := notificationTestAcceptFirst(t, writer, clientID)
		db := &notificationTestDB{pool: writer, commitUnknown: true}
		store := postgres.NewStore(db, nil)
		now := time.Now().UTC().Truncate(time.Microsecond)
		ctx, cancel := context.WithTimeout(context.Background(), notificationTestBudget)
		defer cancel()

		attempt, err := store.RegisterNext(ctx, now)
		if err != nil || attempt == nil || attempt.Number != 1 {
			t.Fatalf("unknown registration commit was not verified: %v", err)
		}
		row, found := notificationTestReadRow(t, writer, order.ID)
		if !found || row.AttemptCount != 1 {
			t.Fatal("verified registration was not durably recorded")
		}

		realStore := postgres.NewStore(writer, nil)
		if duplicate, err := realStore.RegisterNext(ctx, now); err != nil {
			t.Fatalf("post-unknown registration failed: %v", err)
		} else if duplicate != nil {
			t.Fatal("unknown registration commit was duplicated")
		}
	})

	t.Run("registration with rolled back commit returns no attempt", func(t *testing.T) {
		clientID := notificationTestNewClientID()
		committedTestCleanup(t, writer, clientID)
		order, _ := notificationTestAcceptFirst(t, writer, clientID)
		db := &notificationTestDB{pool: writer, commitRollback: true}
		store := postgres.NewStore(db, nil)
		now := time.Now().UTC().Truncate(time.Microsecond)
		ctx, cancel := context.WithTimeout(context.Background(), notificationTestBudget)
		defer cancel()

		attempt, err := store.RegisterNext(ctx, now)
		if err == nil || attempt != nil {
			t.Fatal("rolled back registration authorized a send")
		}
		row, found := notificationTestReadRow(t, writer, order.ID)
		if !found || row.AttemptCount != 0 || row.CurrentAttemptNumber != nil {
			t.Fatal("rolled back registration consumed an attempt")
		}

		realStore := postgres.NewStore(writer, nil)
		retried, err := realStore.RegisterNext(ctx, now)
		if err != nil || retried == nil || retried.Number != 1 {
			t.Fatalf("retry after rolled back registration did not start at attempt 1: %v", err)
		}
	})
}

func TestNotificationSchemaRejectsAttemptWithoutNumber(t *testing.T) {
	pool := harness.OpenCommittedPostgresPool(t)
	ctx, cancel := context.WithTimeout(context.Background(), notificationTestBudget)
	defer cancel()

	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("schema test transaction start failed (SQLSTATE %s)", committedTestSQLState(err))
	}
	defer func() { _ = tx.Rollback(context.Background()) }()

	order := committedTestNewUnknownOrder(
		notificationTestNewClientID(), committedTestNewBusinessOrderNo(), 1)
	if _, err := tx.Exec(ctx, `INSERT INTO payment_orders
		(id, client_id, business_order_no, amount, currency, result, mock_transaction_id, registered_at, confirmed_at)
		VALUES ($1, $2, $3, $4, $5, 'UNKNOWN', NULL, $6, NULL)`,
		string(order.ID), order.ClientID, order.BusinessOrderNo, order.Amount, order.Currency,
		order.RegisteredAt); err != nil {
		t.Fatalf("schema test order insert failed (SQLSTATE %s)", committedTestSQLState(err))
	}

	registeredAt := time.Now().UTC().Truncate(time.Microsecond)
	if _, err = tx.Exec(ctx, `INSERT INTO payment_notifications
		(id, payment_order_id, client_id, business_order_no, result, status,
		 attempt_count, next_attempt_at,
		 current_attempt_number, current_attempt_registered_at, current_attempt_deadline,
		 current_attempt_finished_at, current_attempt_confirmed, last_failure,
		 created_at, updated_at, confirmed_at)
		VALUES ($1, $2, $3, $4, 'SUCCEEDED', 'PENDING', 1, NULL,
		        NULL, $5, $6, NULL, NULL, NULL, $5, $5, NULL)`,
		payment.NewUUIDv4(), string(order.ID), order.ClientID, order.BusinessOrderNo,
		registeredAt, registeredAt.Add(notification.AttemptBudget)); err != nil {
		got := committedTestSQLState(err)
		if got == "23514" {
			return
		}
		t.Fatalf("attempt row without a number was rejected with SQLSTATE %s, want 23514", got)
	}
	t.Fatal("attempt row with a registered count but NULL attempt number was accepted")
}

func checkNotificationConfirmationDeadlineBoundary(t *testing.T) {
	writer := harness.OpenCommittedPostgresPool(t)

	prepare := func(t *testing.T, registeredAt time.Time) (*postgres.Store, payment.PaymentOrder, *notification.Attempt) {
		t.Helper()
		clientID := notificationTestNewClientID()
		committedTestCleanup(t, writer, clientID)
		order, _ := notificationTestAcceptFirst(t, writer, clientID)
		store := postgres.NewStore(writer, nil)
		ctx, cancel := context.WithTimeout(context.Background(), notificationTestBudget)
		defer cancel()
		attempt, err := store.RegisterNext(ctx, registeredAt)
		if err != nil || attempt == nil {
			t.Fatalf("registration for deadline boundary failed: %v", err)
		}
		return store, order, attempt
	}

	t.Run("timely receipt commits after the wall deadline", func(t *testing.T) {
		registeredAt := time.Now().UTC().Add(-30 * time.Second).Truncate(time.Microsecond)
		store, order, attempt := prepare(t, registeredAt)
		if !time.Now().UTC().After(attempt.Deadline) {
			t.Fatal("fixture wall clock did not pass the persisted deadline")
		}

		timely := attempt.Deadline.Add(-time.Microsecond)
		ctx, cancel := context.WithTimeout(context.Background(), notificationTestBudget)
		defer cancel()
		if err := store.Finish(ctx, *attempt, notification.Outcome{
			FinishedAt: timely,
			Confirmed:  true,
		}); err != nil {
			t.Fatalf("timely receipt was rejected after the wall deadline: %v", err)
		}
		row, found := notificationTestReadRow(t, writer, order.ID)
		if !found || row.Status != "CONFIRMED" || row.ConfirmedAt == nil {
			t.Fatal("timely receipt did not persist the confirmed terminal state")
		}
		notificationTestRequireTime(t, "confirmed time", row.ConfirmedAt, timely)
	})

	for _, test := range []struct {
		name       string
		finishedAt func(deadline time.Time) time.Time
	}{
		{name: "at the persisted deadline", finishedAt: func(deadline time.Time) time.Time {
			return deadline
		}},
		{name: "after the persisted deadline", finishedAt: func(deadline time.Time) time.Time {
			return deadline.Add(time.Microsecond)
		}},
		{name: "sub-microsecond later with the same persisted deadline", finishedAt: func(deadline time.Time) time.Time {
			return deadline.Add(time.Nanosecond)
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			registeredAt := time.Now().UTC().Add(-30 * time.Second).Truncate(time.Microsecond)
			store, order, attempt := prepare(t, registeredAt)
			ctx, cancel := context.WithTimeout(context.Background(), notificationTestBudget)
			defer cancel()

			if err := store.Finish(ctx, *attempt, notification.Outcome{
				FinishedAt: test.finishedAt(attempt.Deadline),
				Confirmed:  true,
			}); err == nil {
				t.Fatal("confirmation at or after the persisted deadline was accepted")
			}
			row, found := notificationTestReadRow(t, writer, order.ID)
			if !found || row.Status != "PENDING" || row.AttemptCount != 1 ||
				row.CurrentAttemptFinishedAt != nil || row.NextAttemptAt != nil ||
				row.ConfirmedAt != nil {
				t.Fatal("rejected confirmation changed the persisted attempt or notification state")
			}

			timely := attempt.Deadline.Add(-time.Microsecond)
			if err := store.Finish(ctx, *attempt, notification.Outcome{
				FinishedAt: timely,
				Confirmed:  true,
			}); err != nil {
				t.Fatalf("timely receipt after a rejected boundary confirmation failed: %v", err)
			}
			row, found = notificationTestReadRow(t, writer, order.ID)
			if !found || row.Status != "CONFIRMED" || row.ConfirmedAt == nil {
				t.Fatal("timely receipt did not confirm after a rejected boundary confirmation")
			}
			notificationTestRequireTime(t, "confirmed time", row.ConfirmedAt, timely)
		})
	}
}

func TestNotificationAttemptFinishIntegration(t *testing.T) {
	t.Run("confirmation deadline boundary", checkNotificationConfirmationDeadlineBoundary)
	writer := harness.OpenCommittedPostgresPool(t)

	t.Run("unconfirmed attempts wait five then thirty seconds and exhaust", func(t *testing.T) {
		clientID := notificationTestNewClientID()
		committedTestCleanup(t, writer, clientID)
		order, _ := notificationTestAcceptFirst(t, writer, clientID)
		store := postgres.NewStore(writer, nil)
		t0 := time.Now().UTC().Truncate(time.Microsecond)
		ctx, cancel := context.WithTimeout(context.Background(), notificationTestBudget)
		defer cancel()

		first, err := store.RegisterNext(ctx, t0)
		if err != nil || first == nil {
			t.Fatalf("first registration failed: %v", err)
		}
		if err := store.Finish(ctx, *first, notification.Outcome{
			FinishedAt: t0.Add(time.Second),
			Failure:    notification.FailureTimeout,
		}); err != nil {
			t.Fatalf("first unconfirmed finish failed: %v", err)
		}
		row, _ := notificationTestReadRow(t, writer, order.ID)
		if row.Status != "PENDING" || row.AttemptCount != 1 ||
			row.CurrentAttemptConfirmed == nil || *row.CurrentAttemptConfirmed ||
			row.LastFailure == nil || *row.LastFailure != string(notification.FailureTimeout) {
			t.Fatal("first unconfirmed finish did not persist its outcome")
		}
		notificationTestRequireTime(t, "first retry time", row.NextAttemptAt, t0.Add(6*time.Second))

		if early, err := store.RegisterNext(ctx, t0.Add(6*time.Second-time.Microsecond)); err != nil {
			t.Fatalf("early retry registration failed: %v", err)
		} else if early != nil {
			t.Fatal("second attempt was registered before the five-second retry time")
		}
		second, err := store.RegisterNext(ctx, t0.Add(6*time.Second))
		if err != nil || second == nil || second.Number != 2 {
			t.Fatalf("second registration failed: %v", err)
		}
		if err := store.Finish(ctx, *second, notification.Outcome{
			FinishedAt: t0.Add(7 * time.Second),
			Failure:    notification.FailureInvalidAck,
		}); err != nil {
			t.Fatalf("second unconfirmed finish failed: %v", err)
		}
		row, _ = notificationTestReadRow(t, writer, order.ID)
		if row.AttemptCount != 2 || row.LastFailure == nil || *row.LastFailure != string(notification.FailureInvalidAck) {
			t.Fatal("second unconfirmed finish did not persist its outcome")
		}
		notificationTestRequireTime(t, "second retry time", row.NextAttemptAt, t0.Add(37*time.Second))

		if early, err := store.RegisterNext(ctx, t0.Add(37*time.Second-time.Microsecond)); err != nil {
			t.Fatalf("early final registration failed: %v", err)
		} else if early != nil {
			t.Fatal("third attempt was registered before the thirty-second retry time")
		}
		third, err := store.RegisterNext(ctx, t0.Add(37*time.Second))
		if err != nil || third == nil || third.Number != 3 {
			t.Fatalf("third registration failed: %v", err)
		}
		if err := store.Finish(ctx, *third, notification.Outcome{
			FinishedAt: t0.Add(38 * time.Second),
			Failure:    notification.FailureTransport,
		}); err != nil {
			t.Fatalf("final unconfirmed finish failed: %v", err)
		}
		row, _ = notificationTestReadRow(t, writer, order.ID)
		if row.Status != "EXHAUSTED" || row.AttemptCount != 3 || row.NextAttemptAt != nil ||
			row.ConfirmedAt != nil || row.LastFailure == nil || *row.LastFailure != string(notification.FailureTransport) {
			t.Fatal("final unconfirmed finish did not exhaust the notification")
		}
		if fourth, err := store.RegisterNext(ctx, t0.Add(24*time.Hour)); err != nil {
			t.Fatalf("registration after exhaustion failed: %v", err)
		} else if fourth != nil {
			t.Fatal("exhausted notification registered a fourth attempt")
		}
	})

	t.Run("expired registrations settle at their saved deadlines", func(t *testing.T) {
		clientID := notificationTestNewClientID()
		committedTestCleanup(t, writer, clientID)
		order, _ := notificationTestAcceptFirst(t, writer, clientID)
		store := postgres.NewStore(writer, nil)
		t0 := time.Now().UTC().Truncate(time.Microsecond)
		ctx, cancel := context.WithTimeout(context.Background(), notificationTestBudget)
		defer cancel()

		first, err := store.RegisterNext(ctx, t0)
		if err != nil || first == nil {
			t.Fatalf("first registration failed: %v", err)
		}
		firstDeadline := first.Deadline
		if recovered, err := store.RegisterNext(ctx, firstDeadline.Add(500*time.Millisecond)); err != nil {
			t.Fatalf("expired registration recovery failed: %v", err)
		} else if recovered != nil {
			t.Fatal("recovery registered a retry before its five-second wait")
		}
		row, _ := notificationTestReadRow(t, writer, order.ID)
		if row.AttemptCount != 1 || row.Status != "PENDING" ||
			row.CurrentAttemptConfirmed == nil || *row.CurrentAttemptConfirmed ||
			row.LastFailure != nil {
			t.Fatal("expired registration was not settled without inventing a failure")
		}
		notificationTestRequireTime(t, "expired finish", row.CurrentAttemptFinishedAt, firstDeadline)
		notificationTestRequireTime(t, "expired retry time", row.NextAttemptAt, firstDeadline.Add(5*time.Second))

		second, err := store.RegisterNext(ctx, firstDeadline.Add(5*time.Second))
		if err != nil || second == nil || second.Number != 2 {
			t.Fatalf("second registration after recovery failed: %v", err)
		}
		secondDeadline := second.Deadline
		if recovered, err := store.RegisterNext(ctx, secondDeadline.Add(time.Second)); err != nil {
			t.Fatalf("second expired registration recovery failed: %v", err)
		} else if recovered != nil {
			t.Fatal("recovery registered the final attempt before its thirty-second wait")
		}
		row, _ = notificationTestReadRow(t, writer, order.ID)
		if row.AttemptCount != 2 || row.Status != "PENDING" {
			t.Fatal("second expired registration did not stay pending")
		}
		notificationTestRequireTime(t, "second expired finish", row.CurrentAttemptFinishedAt, secondDeadline)
		notificationTestRequireTime(t, "second expired retry time", row.NextAttemptAt, secondDeadline.Add(30*time.Second))

		third, err := store.RegisterNext(ctx, secondDeadline.Add(30*time.Second))
		if err != nil || third == nil || third.Number != 3 {
			t.Fatalf("final registration after recovery failed: %v", err)
		}
		thirdDeadline := third.Deadline
		if recovered, err := store.RegisterNext(ctx, thirdDeadline.Add(time.Second)); err != nil {
			t.Fatalf("final expired registration recovery failed: %v", err)
		} else if recovered != nil {
			t.Fatal("final expired registration registered a fourth attempt")
		}
		row, _ = notificationTestReadRow(t, writer, order.ID)
		if row.Status != "EXHAUSTED" || row.AttemptCount != 3 || row.NextAttemptAt != nil ||
			row.LastFailure != nil {
			t.Fatal("final expired registration did not exhaust the notification without a reason")
		}
		notificationTestRequireTime(t, "final expired finish", row.CurrentAttemptFinishedAt, thirdDeadline)
		if fourth, err := store.RegisterNext(ctx, thirdDeadline.Add(24*time.Hour)); err != nil {
			t.Fatalf("registration after recovered exhaustion failed: %v", err)
		} else if fourth != nil {
			t.Fatal("recovered exhaustion registered another attempt")
		}
	})

	t.Run("old attempt finish never rewrites a newer attempt", func(t *testing.T) {
		clientID := notificationTestNewClientID()
		committedTestCleanup(t, writer, clientID)
		order, _ := notificationTestAcceptFirst(t, writer, clientID)
		store := postgres.NewStore(writer, nil)
		t0 := time.Now().UTC().Truncate(time.Microsecond)
		ctx, cancel := context.WithTimeout(context.Background(), notificationTestBudget)
		defer cancel()

		first, err := store.RegisterNext(ctx, t0)
		if err != nil || first == nil {
			t.Fatalf("first registration failed: %v", err)
		}
		if err := store.Finish(ctx, *first, notification.Outcome{
			FinishedAt: t0.Add(time.Second),
			Failure:    notification.FailureTimeout,
		}); err != nil {
			t.Fatalf("first unconfirmed finish failed: %v", err)
		}
		second, err := store.RegisterNext(ctx, t0.Add(6*time.Second))
		if err != nil || second == nil || second.Number != 2 {
			t.Fatalf("second registration failed: %v", err)
		}

		// A late confirmed finish for attempt 1 must not confirm the
		// notification or close attempt 2.
		if err := store.Finish(ctx, *first, notification.Outcome{
			FinishedAt: t0.Add(2 * time.Second),
			Confirmed:  true,
		}); err != nil {
			t.Fatalf("stale finish returned an unexpected error: %v", err)
		}
		row, _ := notificationTestReadRow(t, writer, order.ID)
		if row.Status != "PENDING" || row.AttemptCount != 2 ||
			row.CurrentAttemptNumber == nil || *row.CurrentAttemptNumber != 2 ||
			row.CurrentAttemptFinishedAt != nil || row.ConfirmedAt != nil ||
			row.NextAttemptAt != nil {
			t.Fatal("old attempt finish rewrote the newer attempt or terminal state")
		}

		if err := store.Finish(ctx, *second, notification.Outcome{
			FinishedAt: t0.Add(7 * time.Second),
			Confirmed:  true,
		}); err != nil {
			t.Fatalf("second confirmed finish failed: %v", err)
		}
		row, _ = notificationTestReadRow(t, writer, order.ID)
		if row.Status != "CONFIRMED" || row.AttemptCount != 2 || row.ConfirmedAt == nil {
			t.Fatal("second confirmed finish did not persist the terminal state")
		}
		if err := store.Finish(ctx, *first, notification.Outcome{
			FinishedAt: t0.Add(8 * time.Second),
			Failure:    notification.FailureTransport,
		}); err != nil {
			t.Fatalf("stale finish after confirmation returned an unexpected error: %v", err)
		}
		after, _ := notificationTestReadRow(t, writer, order.ID)
		if after.Status != "CONFIRMED" || after.ConfirmedAt == nil || !after.ConfirmedAt.Equal(*row.ConfirmedAt) {
			t.Fatal("stale finish rewrote the confirmed terminal state")
		}
	})

	t.Run("unknown finish commit is verified as terminal", func(t *testing.T) {
		clientID := notificationTestNewClientID()
		committedTestCleanup(t, writer, clientID)
		order, _ := notificationTestAcceptFirst(t, writer, clientID)
		t0 := time.Now().UTC().Truncate(time.Microsecond)
		ctx, cancel := context.WithTimeout(context.Background(), notificationTestBudget)
		defer cancel()

		faultDB := &notificationTestDB{pool: writer, commitUnknown: true}
		faultStore := postgres.NewStore(faultDB, nil)
		attempt, err := faultStore.RegisterNext(ctx, t0)
		if err != nil || attempt == nil {
			t.Fatalf("registration before unknown finish failed: %v", err)
		}
		if err := faultStore.Finish(ctx, *attempt, notification.Outcome{
			FinishedAt: t0.Add(time.Second),
			Confirmed:  true,
		}); err != nil {
			t.Fatalf("unknown finish commit was not verified: %v", err)
		}
		row, _ := notificationTestReadRow(t, writer, order.ID)
		if row.Status != "CONFIRMED" || row.ConfirmedAt == nil || row.NextAttemptAt != nil {
			t.Fatal("unknown finish commit did not persist the verified terminal state")
		}
		if later, err := postgres.NewStore(writer, nil).RegisterNext(ctx, t0.Add(time.Hour)); err != nil {
			t.Fatalf("registration after verified finish failed: %v", err)
		} else if later != nil {
			t.Fatal("verified finish was not treated as terminal")
		}
	})

	t.Run("rolled back finish does not claim success or spend another attempt", func(t *testing.T) {
		clientID := notificationTestNewClientID()
		committedTestCleanup(t, writer, clientID)
		order, _ := notificationTestAcceptFirst(t, writer, clientID)
		t0 := time.Now().UTC().Truncate(time.Microsecond)
		ctx, cancel := context.WithTimeout(context.Background(), notificationTestBudget)
		defer cancel()

		faultDB := &notificationTestDB{pool: writer, commitRollback: true}
		faultStore := postgres.NewStore(faultDB, nil)
		store := postgres.NewStore(writer, nil)
		attempt, err := store.RegisterNext(ctx, t0)
		if err != nil || attempt == nil {
			t.Fatalf("registration before unknown finish failed: %v", err)
		}
		if err := faultStore.Finish(ctx, *attempt, notification.Outcome{
			FinishedAt: t0.Add(time.Second),
			Failure:    notification.FailureTimeout,
		}); err == nil {
			t.Fatal("rolled back finish claimed success")
		}
		row, _ := notificationTestReadRow(t, writer, order.ID)
		if row.Status != "PENDING" || row.AttemptCount != 1 ||
			row.CurrentAttemptFinishedAt != nil || row.NextAttemptAt != nil || row.LastFailure != nil {
			t.Fatal("rolled back finish wrote a partial outcome")
		}

		if early, err := store.RegisterNext(ctx, t0.Add(2*time.Second)); err != nil {
			t.Fatalf("registration before saved deadline failed: %v", err)
		} else if early != nil {
			t.Fatal("rolled back finish released another attempt before the saved deadline")
		}
		if recovered, err := store.RegisterNext(ctx, t0.Add(notification.AttemptBudget+time.Second)); err != nil {
			t.Fatalf("recovery after rolled back finish failed: %v", err)
		} else if recovered != nil {
			t.Fatal("recovery released a retry before the five-second wait")
		}
		row, _ = notificationTestReadRow(t, writer, order.ID)
		if row.AttemptCount != 1 || row.Status != "PENDING" || row.LastFailure != nil {
			t.Fatal("rolled back finish consumed or duplicated the attempt")
		}
	})

	t.Run("known failure survives recovery and a blank later finish", func(t *testing.T) {
		clientID := notificationTestNewClientID()
		committedTestCleanup(t, writer, clientID)
		order, notificationID := notificationTestAcceptFirst(t, writer, clientID)
		store := postgres.NewStore(writer, nil)
		t0 := time.Now().UTC().Truncate(time.Microsecond)
		ctx, cancel := context.WithTimeout(context.Background(), notificationTestBudget)
		defer cancel()

		first, err := store.RegisterNext(ctx, t0)
		if err != nil || first == nil {
			t.Fatalf("first registration failed: %v", err)
		}
		if err := store.Finish(ctx, *first, notification.Outcome{
			FinishedAt: t0.Add(time.Second),
			Failure:    notification.FailureInvalidAck,
		}); err != nil {
			t.Fatalf("first unconfirmed finish failed: %v", err)
		}

		second, err := store.RegisterNext(ctx, t0.Add(6*time.Second))
		if err != nil || second == nil || second.Number != 2 {
			t.Fatalf("second registration failed: %v", err)
		}
		if recovered, err := store.RegisterNext(ctx, second.Deadline.Add(time.Second)); err != nil {
			t.Fatalf("unobserved recovery failed: %v", err)
		} else if recovered != nil {
			t.Fatal("recovery released a retry before the thirty-second wait")
		}
		row, _ := notificationTestReadRow(t, writer, order.ID)
		if row.AttemptCount != 2 || row.Status != "PENDING" ||
			row.LastFailure == nil || *row.LastFailure != string(notification.FailureInvalidAck) {
			t.Fatal("unobserved recovery overwrote the last known failure")
		}
		notificationTestRequireTime(t, "recovered finish", row.CurrentAttemptFinishedAt, second.Deadline)
		notificationTestRequireTime(t, "recovered retry", row.NextAttemptAt, second.Deadline.Add(30*time.Second))

		inspection, found, err := store.InspectNotification(ctx, string(order.ID))
		if err != nil || !found {
			t.Fatalf("inspection after unobserved recovery failed: found=%v err=%v", found, err)
		}
		if inspection.NotificationID != notificationID || inspection.AttemptCount != 2 ||
			inspection.Status != "PENDING" || inspection.LastFailure == nil ||
			*inspection.LastFailure != string(notification.FailureInvalidAck) {
			t.Fatal("inspection after unobserved recovery lost the last known failure")
		}

		third, err := store.RegisterNext(ctx, second.Deadline.Add(30*time.Second))
		if err != nil || third == nil || third.Number != 3 {
			t.Fatalf("third registration failed: %v", err)
		}
		// A blank outcome contributes no new reason. The unknown-commit
		// read-back must still recognize the retained older failure.
		blankStore := postgres.NewStore(&notificationTestDB{pool: writer, commitUnknown: true}, nil)
		if err := blankStore.Finish(ctx, *third, notification.Outcome{
			FinishedAt: third.Deadline.Add(-time.Second),
		}); err != nil {
			t.Fatalf("blank finish with a retained failure failed read-back: %v", err)
		}
		row, _ = notificationTestReadRow(t, writer, order.ID)
		if row.Status != "EXHAUSTED" || row.AttemptCount != 3 ||
			row.LastFailure == nil || *row.LastFailure != string(notification.FailureInvalidAck) {
			t.Fatal("blank later finish erased the last known failure")
		}
		inspection, found, err = store.InspectNotification(ctx, string(order.ID))
		if err != nil || !found {
			t.Fatalf("inspection after blank finish failed: found=%v err=%v", found, err)
		}
		if inspection.Status != "EXHAUSTED" || inspection.AttemptCount != 3 ||
			inspection.LastFailure == nil ||
			*inspection.LastFailure != string(notification.FailureInvalidAck) {
			t.Fatal("inspection after blank finish lost the last known failure")
		}
	})

	t.Run("duplicate blank finish tolerates a retained known failure", func(t *testing.T) {
		clientID := notificationTestNewClientID()
		committedTestCleanup(t, writer, clientID)
		order, _ := notificationTestAcceptFirst(t, writer, clientID)
		store := postgres.NewStore(writer, nil)
		t0 := time.Now().UTC().Truncate(time.Microsecond)
		ctx, cancel := context.WithTimeout(context.Background(), notificationTestBudget)
		defer cancel()

		first, err := store.RegisterNext(ctx, t0)
		if err != nil || first == nil {
			t.Fatalf("first registration failed: %v", err)
		}
		if err := store.Finish(ctx, *first, notification.Outcome{
			FinishedAt: t0.Add(time.Second),
			Failure:    notification.FailureInvalidAck,
		}); err != nil {
			t.Fatalf("first unconfirmed finish failed: %v", err)
		}
		second, err := store.RegisterNext(ctx, t0.Add(6*time.Second))
		if err != nil || second == nil || second.Number != 2 {
			t.Fatalf("second registration failed: %v", err)
		}

		finishedAt := t0.Add(7 * time.Second)
		if err := store.Finish(ctx, *second, notification.Outcome{FinishedAt: finishedAt}); err != nil {
			t.Fatalf("blank second finish failed: %v", err)
		}
		row, _ := notificationTestReadRow(t, writer, order.ID)
		if row.LastFailure == nil || *row.LastFailure != string(notification.FailureInvalidAck) {
			t.Fatal("blank second finish erased the last known failure")
		}
		notificationTestRequireTime(t, "blank retry time", row.NextAttemptAt, finishedAt.Add(30*time.Second))

		if err := store.Finish(ctx, *second, notification.Outcome{FinishedAt: finishedAt}); err != nil {
			t.Fatalf("duplicate blank finish rejected a retained failure: %v", err)
		}
		after, _ := notificationTestReadRow(t, writer, order.ID)
		if after.AttemptCount != 2 || after.Status != "PENDING" ||
			after.LastFailure == nil || *after.LastFailure != string(notification.FailureInvalidAck) {
			t.Fatal("duplicate blank finish changed the attempt or retained failure")
		}
		notificationTestRequireTime(t, "duplicate blank retry time", after.NextAttemptAt, finishedAt.Add(30*time.Second))
	})

	t.Run("no reliable reason stays empty through recovery", func(t *testing.T) {
		clientID := notificationTestNewClientID()
		committedTestCleanup(t, writer, clientID)
		order, notificationID := notificationTestAcceptFirst(t, writer, clientID)
		store := postgres.NewStore(writer, nil)
		t0 := time.Now().UTC().Truncate(time.Microsecond)
		ctx, cancel := context.WithTimeout(context.Background(), notificationTestBudget)
		defer cancel()

		first, err := store.RegisterNext(ctx, t0)
		if err != nil || first == nil {
			t.Fatalf("first registration failed: %v", err)
		}
		firstDeadline := first.Deadline
		if recovered, err := store.RegisterNext(ctx, firstDeadline.Add(time.Second)); err != nil {
			t.Fatalf("first unobserved recovery failed: %v", err)
		} else if recovered != nil {
			t.Fatal("first recovery released a retry before the five-second wait")
		}
		row, _ := notificationTestReadRow(t, writer, order.ID)
		if row.AttemptCount != 1 || row.Status != "PENDING" || row.LastFailure != nil {
			t.Fatal("first unobserved recovery invented a failure")
		}
		inspection, found, err := store.InspectNotification(ctx, string(order.ID))
		if err != nil || !found {
			t.Fatalf("first inspection failed: found=%v err=%v", found, err)
		}
		if inspection.NotificationID != notificationID || inspection.AttemptCount != 1 ||
			inspection.Status != "PENDING" || inspection.LastFailure != nil {
			t.Fatal("first inspection did not keep an unknown failure empty")
		}

		second, err := store.RegisterNext(ctx, firstDeadline.Add(5*time.Second))
		if err != nil || second == nil || second.Number != 2 {
			t.Fatalf("second registration failed: %v", err)
		}
		secondFinishedAt := second.RegisteredAt.Add(time.Second)
		blankStore := postgres.NewStore(&notificationTestDB{pool: writer, commitUnknown: true}, nil)
		if err := blankStore.Finish(ctx, *second, notification.Outcome{FinishedAt: secondFinishedAt}); err != nil {
			t.Fatalf("blank second finish with no known reason failed: %v", err)
		}
		row, _ = notificationTestReadRow(t, writer, order.ID)
		if row.AttemptCount != 2 || row.LastFailure != nil {
			t.Fatal("blank finish with no known reason persisted an invented failure")
		}
		notificationTestRequireTime(t, "second blank retry time", row.NextAttemptAt, secondFinishedAt.Add(30*time.Second))

		third, err := store.RegisterNext(ctx, secondFinishedAt.Add(30*time.Second))
		if err != nil || third == nil || third.Number != 3 {
			t.Fatalf("third registration failed: %v", err)
		}
		if recovered, err := store.RegisterNext(ctx, third.Deadline.Add(time.Second)); err != nil {
			t.Fatalf("final unobserved recovery failed: %v", err)
		} else if recovered != nil {
			t.Fatal("final recovery registered a fourth attempt")
		}
		row, _ = notificationTestReadRow(t, writer, order.ID)
		if row.Status != "EXHAUSTED" || row.AttemptCount != 3 || row.LastFailure != nil {
			t.Fatal("final unobserved recovery did not exhaust with an empty failure")
		}
		inspection, found, err = store.InspectNotification(ctx, string(order.ID))
		if err != nil || !found {
			t.Fatalf("final inspection failed: found=%v err=%v", found, err)
		}
		if inspection.Status != "EXHAUSTED" || inspection.AttemptCount != 3 ||
			inspection.LastFailure != nil {
			t.Fatal("final inspection did not keep the unknown failure empty")
		}
	})
}

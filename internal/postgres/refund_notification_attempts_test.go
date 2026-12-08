//go:build integration

package postgres_test

// Focused real-PostgreSQL contract for the refund notification attempt state
// machine. The test runs only through the launcher-provided restricted runtime
// role, seeds a committed PENDING refund notification with the existing refund
// fixture, and reuses the project commit-receipt wrapper for ambiguous commit
// replies. It covers deadline settlement, conditional finishing, both actual
// outcomes behind an unknown commit reply for registration and finish,
// persisted-deadline recovery without an invented failure reason, the
// three/five/thirty-second boundaries, original-ID continuity, and the
// third-attempt timely/late terminal rules without a fourth attempt.

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"payment-hub/internal/notification"
	"payment-hub/internal/postgres"
	"payment-hub/tests/harness"
)

func refundNotificationAttemptsSeed(t *testing.T, pool *pgxpool.Pool, amount int64) (refundNotificationSeed, string) {
	t.Helper()
	seed := refundNotificationSeedTerminal(t, pool, amount, "SUCCEEDED")
	id := refundNotificationInsertPending(t, pool, seed)
	return seed, id
}

func refundNotificationAttemptsRequireTime(t *testing.T, label string, got *time.Time, want time.Time) {
	t.Helper()
	if got == nil {
		t.Fatalf("%s: got NULL, want %s", label, want.UTC().Format(time.RFC3339Nano))
	}
	if !got.Equal(want) {
		t.Fatalf("%s: got %s, want %s", label,
			got.UTC().Format(time.RFC3339Nano), want.UTC().Format(time.RFC3339Nano))
	}
}

func refundNotificationAttemptsRequireNoTime(t *testing.T, label string, got *time.Time) {
	t.Helper()
	if got != nil {
		t.Fatalf("%s: got %s, want NULL", label, got.UTC().Format(time.RFC3339Nano))
	}
}

func refundNotificationAttemptsRequireIdentity(
	t *testing.T,
	attempt *notification.RefundAttempt,
	seed refundNotificationSeed,
	id string,
	number int,
	registeredAt, deadline time.Time,
) {
	t.Helper()
	if attempt == nil {
		t.Fatalf("attempt %d: got nil", number)
	}
	if attempt.Number != number ||
		attempt.ClientID != seed.clientID ||
		attempt.Message.NotificationID != id ||
		attempt.Message.RefundID != seed.refundID ||
		attempt.Message.PaymentID != string(seed.paymentID) ||
		attempt.Message.RefundOrderNo != seed.orderNo ||
		attempt.Message.Result != "SUCCEEDED" ||
		attempt.Message.EventType != "refund.succeeded" ||
		!attempt.RegisteredAt.Equal(registeredAt) ||
		!attempt.Deadline.Equal(deadline) {
		t.Fatalf("attempt %d identity/deadline mismatch: %+v registered=%s deadline=%s want=%s/%s",
			number, *attempt,
			attempt.RegisteredAt.UTC().Format(time.RFC3339Nano),
			attempt.Deadline.UTC().Format(time.RFC3339Nano),
			registeredAt.UTC().Format(time.RFC3339Nano),
			deadline.UTC().Format(time.RFC3339Nano))
	}
}

func refundNotificationAttemptsRequireNoFourth(
	t *testing.T,
	ctx context.Context,
	store *postgres.RefundStore,
	after time.Time,
) {
	t.Helper()
	next, err := store.RegisterNext(ctx, after)
	if err != nil {
		t.Fatalf("registration after the terminal state failed: %v", err)
	}
	if next != nil {
		t.Fatalf("terminal notification registered attempt %d", next.Number)
	}
}

func TestRefundNotificationAttempts(t *testing.T) {
	observer := harness.OpenRefundPostgresPool(t)
	writer := harness.OpenRefundPostgresPool(t)

	t.Run("three-second budget, five- and thirty-second retries, stable id", func(t *testing.T) {
		seed, id := refundNotificationAttemptsSeed(t, writer, 5100)
		store := postgres.NewRefundStore(writer)
		ctx := refundTestContext(t)
		t0 := time.Now().UTC().Truncate(time.Microsecond)

		first, err := store.RegisterNext(ctx, t0)
		if err != nil {
			t.Fatalf("first registration failed: %v", err)
		}
		refundNotificationAttemptsRequireIdentity(t, first, seed, id, 1, t0, t0.Add(3*time.Second))

		row := refundNotificationRead(t, observer, id)
		if row.status != "PENDING" || row.attemptCount != 1 ||
			row.currentAttemptNumber == nil || *row.currentAttemptNumber != 1 ||
			row.currentAttemptFinishedAt != nil || row.currentAttemptConfirmed != nil ||
			row.nextAttemptAt != nil ||
			row.lastFailure != nil || row.confirmedAt != nil {
			t.Fatalf("first registration did not leave one open attempt: %+v", row)
		}
		refundNotificationAttemptsRequireTime(t, "first registered time",
			row.currentAttemptRegisteredAt, t0)
		refundNotificationAttemptsRequireTime(t, "first deadline",
			row.currentAttemptDeadline, t0.Add(3*time.Second))

		firstFinished := t0.Add(time.Second)
		if err := store.Finish(ctx, *first, notification.Outcome{
			FinishedAt: firstFinished,
			Failure:    notification.FailureTransport,
		}); err != nil {
			t.Fatalf("first unconfirmed finish failed: %v", err)
		}
		row = refundNotificationRead(t, observer, id)
		if row.status != "PENDING" || row.attemptCount != 1 ||
			row.currentAttemptFinishedAt == nil || row.currentAttemptConfirmed == nil ||
			*row.currentAttemptConfirmed ||
			row.lastFailure == nil || *row.lastFailure != string(notification.FailureTransport) {
			t.Fatalf("first unconfirmed finish did not persist its outcome: %+v", row)
		}
		refundNotificationAttemptsRequireTime(t, "first finished time",
			row.currentAttemptFinishedAt, firstFinished)
		refundNotificationAttemptsRequireTime(t, "first five-second retry time",
			row.nextAttemptAt, t0.Add(6*time.Second))

		if early, err := store.RegisterNext(ctx, t0.Add(6*time.Second-time.Microsecond)); err != nil {
			t.Fatalf("early second registration failed: %v", err)
		} else if early != nil {
			t.Fatalf("second attempt was registered before the five-second retry time")
		}

		second, err := store.RegisterNext(ctx, t0.Add(6*time.Second))
		if err != nil {
			t.Fatalf("second registration failed: %v", err)
		}
		refundNotificationAttemptsRequireIdentity(t, second, seed, id, 2,
			t0.Add(6*time.Second), t0.Add(9*time.Second))
		if second.Message.NotificationID != id {
			t.Fatalf("second attempt changed the original notification id")
		}

		secondFinished := t0.Add(7 * time.Second)
		if err := store.Finish(ctx, *second, notification.Outcome{
			FinishedAt: secondFinished,
			Failure:    notification.FailureInvalidAck,
		}); err != nil {
			t.Fatalf("second unconfirmed finish failed: %v", err)
		}
		row = refundNotificationRead(t, observer, id)
		if row.status != "PENDING" || row.attemptCount != 2 ||
			row.currentAttemptConfirmed == nil || *row.currentAttemptConfirmed ||
			row.lastFailure == nil || *row.lastFailure != string(notification.FailureInvalidAck) {
			t.Fatalf("second unconfirmed finish did not persist its outcome: %+v", row)
		}
		refundNotificationAttemptsRequireTime(t, "second thirty-second retry time",
			row.nextAttemptAt, t0.Add(37*time.Second))

		if early, err := store.RegisterNext(ctx, t0.Add(37*time.Second-time.Microsecond)); err != nil {
			t.Fatalf("early third registration failed: %v", err)
		} else if early != nil {
			t.Fatalf("third attempt was registered before the thirty-second retry time")
		}

		third, err := store.RegisterNext(ctx, t0.Add(37*time.Second))
		if err != nil {
			t.Fatalf("third registration failed: %v", err)
		}
		refundNotificationAttemptsRequireIdentity(t, third, seed, id, 3,
			t0.Add(37*time.Second), t0.Add(40*time.Second))

		thirdFinished := t0.Add(38 * time.Second)
		if err := store.Finish(ctx, *third, notification.Outcome{
			FinishedAt: thirdFinished,
			Failure:    notification.FailureInvalidAck,
		}); err != nil {
			t.Fatalf("final unconfirmed finish failed: %v", err)
		}
		row = refundNotificationRead(t, observer, id)
		if row.status != "EXHAUSTED" || row.attemptCount != 3 ||
			row.currentAttemptNumber == nil || *row.currentAttemptNumber != 3 ||
			row.currentAttemptFinishedAt == nil || row.currentAttemptConfirmed == nil ||
			*row.currentAttemptConfirmed || row.nextAttemptAt != nil ||
			row.lastFailure == nil || *row.lastFailure != string(notification.FailureInvalidAck) ||
			row.confirmedAt != nil {
			t.Fatalf("final unconfirmed finish did not exhaust the notification: %+v", row)
		}
		refundNotificationAttemptsRequireTime(t, "third finished time",
			row.currentAttemptFinishedAt, thirdFinished)
		refundNotificationAttemptsRequireNoFourth(t, ctx, store, t0.Add(24*time.Hour))
	})

	t.Run("expired registrations settle at saved deadlines without a reason", func(t *testing.T) {
		seed, id := refundNotificationAttemptsSeed(t, writer, 5200)
		store := postgres.NewRefundStore(writer)
		ctx := refundTestContext(t)
		t0 := time.Now().UTC().Truncate(time.Microsecond)

		first, err := store.RegisterNext(ctx, t0)
		if err != nil {
			t.Fatalf("first registration failed: %v", err)
		}
		refundNotificationAttemptsRequireIdentity(t, first, seed, id, 1, t0, t0.Add(3*time.Second))
		firstDeadline := first.Deadline

		if recovered, err := store.RegisterNext(ctx, firstDeadline.Add(500*time.Millisecond)); err != nil {
			t.Fatalf("first expired registration recovery failed: %v", err)
		} else if recovered != nil {
			t.Fatalf("recovery released the five-second retry before it was due")
		}
		row := refundNotificationRead(t, observer, id)
		if row.status != "PENDING" || row.attemptCount != 1 ||
			row.currentAttemptFinishedAt == nil || row.currentAttemptConfirmed == nil ||
			*row.currentAttemptConfirmed || row.lastFailure != nil || row.confirmedAt != nil {
			t.Fatalf("first expired registration was not settled without inventing a reason: %+v", row)
		}
		refundNotificationAttemptsRequireTime(t, "first expired finish time",
			row.currentAttemptFinishedAt, firstDeadline)
		refundNotificationAttemptsRequireTime(t, "first recovered five-second retry",
			row.nextAttemptAt, firstDeadline.Add(5*time.Second))

		second, err := store.RegisterNext(ctx, firstDeadline.Add(5*time.Second))
		if err != nil {
			t.Fatalf("second registration after recovery failed: %v", err)
		}
		refundNotificationAttemptsRequireIdentity(t, second, seed, id, 2,
			firstDeadline.Add(5*time.Second), firstDeadline.Add(8*time.Second))
		secondDeadline := second.Deadline

		if recovered, err := store.RegisterNext(ctx, secondDeadline.Add(time.Second)); err != nil {
			t.Fatalf("second expired registration recovery failed: %v", err)
		} else if recovered != nil {
			t.Fatalf("recovery registered the final attempt before its thirty-second wait")
		}
		row = refundNotificationRead(t, observer, id)
		if row.status != "PENDING" || row.attemptCount != 2 || row.lastFailure != nil {
			t.Fatalf("second expired registration did not stay pending without a reason: %+v", row)
		}
		refundNotificationAttemptsRequireTime(t, "second expired finish time",
			row.currentAttemptFinishedAt, secondDeadline)
		refundNotificationAttemptsRequireTime(t, "second recovered thirty-second retry",
			row.nextAttemptAt, secondDeadline.Add(30*time.Second))

		third, err := store.RegisterNext(ctx, secondDeadline.Add(30*time.Second))
		if err != nil {
			t.Fatalf("third registration after recovery failed: %v", err)
		}
		refundNotificationAttemptsRequireIdentity(t, third, seed, id, 3,
			secondDeadline.Add(30*time.Second), secondDeadline.Add(33*time.Second))
		thirdDeadline := third.Deadline

		if recovered, err := store.RegisterNext(ctx, thirdDeadline.Add(time.Second)); err != nil {
			t.Fatalf("final expired registration recovery failed: %v", err)
		} else if recovered != nil {
			t.Fatalf("final recovery registered a fourth attempt")
		}
		row = refundNotificationRead(t, observer, id)
		if row.status != "EXHAUSTED" || row.attemptCount != 3 ||
			row.currentAttemptNumber == nil || *row.currentAttemptNumber != 3 ||
			row.currentAttemptFinishedAt == nil || row.currentAttemptConfirmed == nil ||
			*row.currentAttemptConfirmed || row.nextAttemptAt != nil ||
			row.lastFailure != nil || row.confirmedAt != nil {
			t.Fatalf("final expired registration did not exhaust without a reason: %+v", row)
		}
		refundNotificationAttemptsRequireTime(t, "final expired finish time",
			row.currentAttemptFinishedAt, thirdDeadline)
		refundNotificationAttemptsRequireNoFourth(t, ctx, store, thirdDeadline.Add(24*time.Hour))
	})

	t.Run("conditional finish only closes the current open attempt once", func(t *testing.T) {
		seed, id := refundNotificationAttemptsSeed(t, writer, 5300)
		store := postgres.NewRefundStore(writer)
		ctx := refundTestContext(t)
		t0 := time.Now().UTC().Truncate(time.Microsecond)

		first, err := store.RegisterNext(ctx, t0)
		if err != nil {
			t.Fatalf("first registration failed: %v", err)
		}
		refundNotificationAttemptsRequireIdentity(t, first, seed, id, 1, t0, t0.Add(3*time.Second))

		firstFinished := t0.Add(time.Second)
		if err := store.Finish(ctx, *first, notification.Outcome{
			FinishedAt: firstFinished,
			Failure:    notification.FailureTransport,
		}); err != nil {
			t.Fatalf("first unconfirmed finish failed: %v", err)
		}

		// A timer before the retry time must not settle or close a finished
		// attempt a second time.
		if early, err := store.RegisterNext(ctx, t0.Add(5*time.Second)); err != nil {
			t.Fatalf("registration before the retry time failed: %v", err)
		} else if early != nil {
			t.Fatalf("registration before the retry time released an attempt")
		}
		row := refundNotificationRead(t, observer, id)
		if row.status != "PENDING" || row.attemptCount != 1 ||
			row.currentAttemptFinishedAt == nil || row.nextAttemptAt == nil {
			t.Fatalf("early poll rewrote the finished attempt: %+v", row)
		}
		refundNotificationAttemptsRequireTime(t, "finished attempt after early poll",
			row.currentAttemptFinishedAt, firstFinished)
		refundNotificationAttemptsRequireTime(t, "retry time after early poll",
			row.nextAttemptAt, t0.Add(6*time.Second))

		second, err := store.RegisterNext(ctx, t0.Add(6*time.Second))
		if err != nil {
			t.Fatalf("second registration failed: %v", err)
		}
		refundNotificationAttemptsRequireIdentity(t, second, seed, id, 2,
			t0.Add(6*time.Second), t0.Add(9*time.Second))

		// The old attempt object must not confirm or rewrite the newer open
		// attempt.
		if err := store.Finish(ctx, *first, notification.Outcome{
			FinishedAt: t0.Add(2 * time.Second),
			Confirmed:  true,
		}); err != nil {
			t.Fatalf("stale finish returned an unexpected error: %v", err)
		}
		row = refundNotificationRead(t, observer, id)
		if row.status != "PENDING" || row.attemptCount != 2 ||
			row.currentAttemptNumber == nil || *row.currentAttemptNumber != 2 ||
			row.currentAttemptFinishedAt != nil || row.currentAttemptConfirmed != nil ||
			row.nextAttemptAt != nil || row.confirmedAt != nil {
			t.Fatalf("stale finish rewrote the newer open attempt: %+v", row)
		}

		secondFinished := t0.Add(7 * time.Second)
		if err := store.Finish(ctx, *second, notification.Outcome{
			FinishedAt: secondFinished,
			Confirmed:  true,
		}); err != nil {
			t.Fatalf("second confirmed finish failed: %v", err)
		}
		row = refundNotificationRead(t, observer, id)
		if row.status != "CONFIRMED" || row.attemptCount != 2 ||
			row.confirmedAt == nil || row.nextAttemptAt != nil ||
			row.currentAttemptConfirmed == nil || !*row.currentAttemptConfirmed {
			t.Fatalf("second confirmed finish did not persist the terminal state: %+v", row)
		}
		refundNotificationAttemptsRequireTime(t, "second confirmed time",
			row.confirmedAt, secondFinished)

		// Repeating the same close of the now-terminal notification is a
		// no-op and never rewrites the confirmation.
		if err := store.Finish(ctx, *second, notification.Outcome{
			FinishedAt: secondFinished,
			Confirmed:  true,
		}); err != nil {
			t.Fatalf("duplicate confirmed finish returned an unexpected error: %v", err)
		}
		after := refundNotificationRead(t, observer, id)
		if after.status != "CONFIRMED" || after.confirmedAt == nil ||
			!after.confirmedAt.Equal(secondFinished) {
			t.Fatalf("duplicate finish rewrote the confirmed terminal state: %+v", after)
		}
		refundNotificationAttemptsRequireNoFourth(t, ctx, store, t0.Add(24*time.Hour))
	})

	t.Run("registration with an unknown commit reply is verified once", func(t *testing.T) {
		seed, id := refundNotificationAttemptsSeed(t, writer, 5400)
		ctx := refundTestContext(t)
		t0 := time.Now().UTC().Truncate(time.Microsecond)

		faultStore := postgres.NewRefundStore(&notificationTestDB{pool: writer, commitUnknown: true})
		attempt, err := faultStore.RegisterNext(ctx, t0)
		if err != nil {
			t.Fatalf("unknown registration commit was not read back: %v", err)
		}
		refundNotificationAttemptsRequireIdentity(t, attempt, seed, id, 1,
			t0, t0.Add(3*time.Second))

		row := refundNotificationRead(t, observer, id)
		if row.status != "PENDING" || row.attemptCount != 1 ||
			row.currentAttemptFinishedAt != nil || row.nextAttemptAt != nil {
			t.Fatalf("verified registration was not durably recorded: %+v", row)
		}
		refundNotificationAttemptsRequireTime(t, "unknown-commit registered time",
			row.currentAttemptRegisteredAt, t0)

		realStore := postgres.NewRefundStore(writer)
		if duplicate, err := realStore.RegisterNext(ctx, t0.Add(time.Second)); err != nil {
			t.Fatalf("registration after the unknown commit reply failed: %v", err)
		} else if duplicate != nil {
			t.Fatalf("unknown registration commit was duplicated")
		}

		if err := realStore.Finish(ctx, *attempt, notification.Outcome{
			FinishedAt: t0.Add(time.Second),
			Confirmed:  true,
		}); err != nil {
			t.Fatalf("confirmed finish after the unknown registration commit failed: %v", err)
		}
		refundNotificationAttemptsRequireNoFourth(t, ctx, realStore, t0.Add(24*time.Hour))
	})

	t.Run("registration with a rolled-back commit reply authorizes no send", func(t *testing.T) {
		seed, id := refundNotificationAttemptsSeed(t, writer, 5500)
		ctx := refundTestContext(t)
		t0 := time.Now().UTC().Truncate(time.Microsecond)

		faultStore := postgres.NewRefundStore(&notificationTestDB{pool: writer, commitRollback: true})
		attempt, err := faultStore.RegisterNext(ctx, t0)
		if err == nil || attempt != nil {
			t.Fatalf("rolled-back registration authorized a send: err=%v attempt=%v", err, attempt)
		}

		row := refundNotificationRead(t, observer, id)
		if row.status != "PENDING" || row.attemptCount != 0 ||
			row.currentAttemptNumber != nil || row.currentAttemptRegisteredAt != nil ||
			row.currentAttemptDeadline != nil || row.currentAttemptFinishedAt != nil ||
			row.currentAttemptConfirmed != nil || row.nextAttemptAt != nil {
			t.Fatalf("rolled-back registration consumed an attempt or wrote partial state: %+v", row)
		}

		realStore := postgres.NewRefundStore(writer)
		retried, err := realStore.RegisterNext(ctx, t0)
		if err != nil {
			t.Fatalf("registration retry after the rolled-back commit failed: %v", err)
		}
		refundNotificationAttemptsRequireIdentity(t, retried, seed, id, 1,
			t0, t0.Add(3*time.Second))
		row = refundNotificationRead(t, observer, id)
		if row.attemptCount != 1 || row.currentAttemptNumber == nil ||
			*row.currentAttemptNumber != 1 {
			t.Fatalf("retry after the rolled-back commit did not start at attempt one: %+v", row)
		}

		if err := realStore.Finish(ctx, *retried, notification.Outcome{
			FinishedAt: t0.Add(time.Second),
			Confirmed:  true,
		}); err != nil {
			t.Fatalf("confirmed finish after the retried registration failed: %v", err)
		}
		refundNotificationAttemptsRequireNoFourth(t, ctx, realStore, t0.Add(24*time.Hour))
	})

	t.Run("finish with an unknown commit reply is read back as terminal", func(t *testing.T) {
		seed, id := refundNotificationAttemptsSeed(t, writer, 5600)
		ctx := refundTestContext(t)
		t0 := time.Now().UTC().Truncate(time.Microsecond)

		realStore := postgres.NewRefundStore(writer)
		attempt, err := realStore.RegisterNext(ctx, t0)
		if err != nil {
			t.Fatalf("registration before the unknown finish failed: %v", err)
		}
		refundNotificationAttemptsRequireIdentity(t, attempt, seed, id, 1,
			t0, t0.Add(3*time.Second))

		finishedAt := t0.Add(time.Second)
		faultStore := postgres.NewRefundStore(&notificationTestDB{pool: writer, commitUnknown: true})
		if err := faultStore.Finish(ctx, *attempt, notification.Outcome{
			FinishedAt: finishedAt,
			Confirmed:  true,
		}); err != nil {
			t.Fatalf("unknown finish commit was not read back: %v", err)
		}

		row := refundNotificationRead(t, observer, id)
		if row.status != "CONFIRMED" || row.attemptCount != 1 ||
			row.currentAttemptConfirmed == nil || !*row.currentAttemptConfirmed ||
			row.nextAttemptAt != nil || row.confirmedAt == nil {
			t.Fatalf("unknown finish commit did not persist the verified terminal state: %+v", row)
		}
		refundNotificationAttemptsRequireTime(t, "unknown-commit confirmed time",
			row.confirmedAt, finishedAt)
		refundNotificationAttemptsRequireNoFourth(t, ctx, realStore, t0.Add(24*time.Hour))
	})

	t.Run("rolled-back finish keeps the attempt open for deadline recovery", func(t *testing.T) {
		seed, id := refundNotificationAttemptsSeed(t, writer, 5700)
		ctx := refundTestContext(t)
		t0 := time.Now().UTC().Truncate(time.Microsecond)

		realStore := postgres.NewRefundStore(writer)
		first, err := realStore.RegisterNext(ctx, t0)
		if err != nil {
			t.Fatalf("registration before the rolled-back finish failed: %v", err)
		}
		refundNotificationAttemptsRequireIdentity(t, first, seed, id, 1,
			t0, t0.Add(3*time.Second))

		faultStore := postgres.NewRefundStore(&notificationTestDB{pool: writer, commitRollback: true})
		if err := faultStore.Finish(ctx, *first, notification.Outcome{
			FinishedAt: t0.Add(time.Second),
			Failure:    notification.FailureTransport,
		}); err == nil {
			t.Fatalf("rolled-back finish claimed success")
		}
		row := refundNotificationRead(t, observer, id)
		if row.status != "PENDING" || row.attemptCount != 1 ||
			row.currentAttemptFinishedAt != nil || row.currentAttemptConfirmed != nil ||
			row.nextAttemptAt != nil || row.lastFailure != nil || row.confirmedAt != nil {
			t.Fatalf("rolled-back finish wrote a partial outcome: %+v", row)
		}

		if early, err := realStore.RegisterNext(ctx, t0.Add(time.Second)); err != nil {
			t.Fatalf("registration before the saved deadline failed: %v", err)
		} else if early != nil {
			t.Fatalf("rolled-back finish released another attempt before the saved deadline")
		}

		deadline := first.Deadline
		if recovered, err := realStore.RegisterNext(ctx, deadline.Add(500*time.Millisecond)); err != nil {
			t.Fatalf("recovery after the rolled-back finish failed: %v", err)
		} else if recovered != nil {
			t.Fatalf("recovery released the retry before the five-second wait")
		}
		row = refundNotificationRead(t, observer, id)
		if row.status != "PENDING" || row.attemptCount != 1 || row.lastFailure != nil {
			t.Fatalf("rolled-back finish recovery invented or duplicated state: %+v", row)
		}
		refundNotificationAttemptsRequireTime(t, "recovered finish time",
			row.currentAttemptFinishedAt, deadline)
		refundNotificationAttemptsRequireTime(t, "recovered retry time",
			row.nextAttemptAt, deadline.Add(5*time.Second))

		second, err := realStore.RegisterNext(ctx, deadline.Add(5*time.Second))
		if err != nil {
			t.Fatalf("second registration after the rolled-back finish failed: %v", err)
		}
		refundNotificationAttemptsRequireIdentity(t, second, seed, id, 2,
			deadline.Add(5*time.Second), deadline.Add(8*time.Second))

		secondFinished := deadline.Add(6 * time.Second)
		if err := realStore.Finish(ctx, *second, notification.Outcome{
			FinishedAt: secondFinished,
			Confirmed:  true,
		}); err != nil {
			t.Fatalf("confirmed finish after recovery failed: %v", err)
		}
		refundNotificationAttemptsRequireNoFourth(t, ctx, realStore, deadline.Add(24*time.Hour))
	})

	t.Run("commit reply held past the transaction window is verified with a live context", func(t *testing.T) {
		seed, id := refundNotificationAttemptsSeed(t, writer, 6000)
		t0 := time.Now().UTC().Truncate(time.Microsecond)

		registrationDB := &notificationTestDB{pool: writer, commitReplyAfterCtx: true}
		registrationStore := postgres.NewRefundStore(registrationDB)
		registrationCtx, registrationCancel := context.WithTimeout(
			refundTestContext(t), notificationTestTransactionBudget,
		)
		defer registrationCancel()
		registrationDeadline, ok := registrationCtx.Deadline()
		if !ok {
			t.Fatal("registration budget context has no deadline")
		}

		attempt, err := registrationStore.RegisterNext(registrationCtx, t0)
		if err != nil {
			t.Fatalf("registration with a reply lost at the transaction deadline was not verified: %v", err)
		}
		registrationDB.requireReadbackContext(t, registrationDeadline)
		refundNotificationAttemptsRequireIdentity(t, attempt, seed, id, 1,
			t0, t0.Add(3*time.Second))

		row := refundNotificationRead(t, observer, id)
		if row.status != "PENDING" || row.attemptCount != 1 ||
			row.currentAttemptNumber == nil || *row.currentAttemptNumber != 1 ||
			row.currentAttemptFinishedAt != nil || row.nextAttemptAt != nil {
			t.Fatalf("verified registration was not durably recorded: %+v", row)
		}

		finishDB := &notificationTestDB{pool: writer, commitReplyAfterCtx: true}
		finishStore := postgres.NewRefundStore(finishDB)
		finishCtx, finishCancel := context.WithTimeout(
			refundTestContext(t), notificationTestTransactionBudget,
		)
		defer finishCancel()
		finishDeadline, ok := finishCtx.Deadline()
		if !ok {
			t.Fatal("finish budget context has no deadline")
		}

		finishedAt := t0.Add(time.Second)
		if err := finishStore.Finish(finishCtx, *attempt, notification.Outcome{
			FinishedAt: finishedAt,
			Confirmed:  true,
		}); err != nil {
			t.Fatalf("finish with a reply lost at the transaction deadline was not verified: %v", err)
		}
		finishDB.requireReadbackContext(t, finishDeadline)

		row = refundNotificationRead(t, observer, id)
		if row.status != "CONFIRMED" || row.attemptCount != 1 ||
			row.currentAttemptConfirmed == nil || !*row.currentAttemptConfirmed ||
			row.confirmedAt == nil {
			t.Fatalf("verified finish was not durably recorded: %+v", row)
		}
		refundNotificationAttemptsRequireTime(t, "verified finish time",
			row.confirmedAt, finishedAt)
		refundNotificationAttemptsRequireNoFourth(t, refundTestContext(t),
			postgres.NewRefundStore(writer), t0.Add(24*time.Hour))
	})

	t.Run("reply held past the transaction window without a commit authorizes no send", func(t *testing.T) {
		seed, id := refundNotificationAttemptsSeed(t, writer, 6100)
		t0 := time.Now().UTC().Truncate(time.Microsecond)

		registrationDB := &notificationTestDB{pool: writer, rollbackReplyAfterCtx: true}
		registrationStore := postgres.NewRefundStore(registrationDB)
		registrationCtx, registrationCancel := context.WithTimeout(
			refundTestContext(t), notificationTestTransactionBudget,
		)
		defer registrationCancel()
		registrationDeadline, ok := registrationCtx.Deadline()
		if !ok {
			t.Fatal("registration budget context has no deadline")
		}

		attempt, err := registrationStore.RegisterNext(registrationCtx, t0)
		if err == nil || attempt != nil {
			t.Fatalf("uncommitted registration authorized a send: err=%v attempt=%v", err, attempt)
		}
		registrationDB.requireReadbackContext(t, registrationDeadline)

		row := refundNotificationRead(t, observer, id)
		if row.status != "PENDING" || row.attemptCount != 0 ||
			row.currentAttemptNumber != nil || row.currentAttemptRegisteredAt != nil ||
			row.currentAttemptDeadline != nil || row.currentAttemptFinishedAt != nil ||
			row.currentAttemptConfirmed != nil || row.nextAttemptAt != nil {
			t.Fatalf("uncommitted registration consumed an attempt or wrote partial state: %+v", row)
		}

		realStore := postgres.NewRefundStore(writer)
		retried, err := realStore.RegisterNext(refundTestContext(t), t0)
		if err != nil {
			t.Fatalf("registration retry after the uncommitted reply failed: %v", err)
		}
		refundNotificationAttemptsRequireIdentity(t, retried, seed, id, 1,
			t0, t0.Add(3*time.Second))

		finishDB := &notificationTestDB{pool: writer, rollbackReplyAfterCtx: true}
		finishStore := postgres.NewRefundStore(finishDB)
		finishCtx, finishCancel := context.WithTimeout(
			refundTestContext(t), notificationTestTransactionBudget,
		)
		defer finishCancel()
		finishDeadline, ok := finishCtx.Deadline()
		if !ok {
			t.Fatal("finish budget context has no deadline")
		}

		if err := finishStore.Finish(finishCtx, *retried, notification.Outcome{
			FinishedAt: t0.Add(time.Second),
			Confirmed:  true,
		}); err == nil {
			t.Fatalf("uncommitted finish claimed success")
		}
		finishDB.requireReadbackContext(t, finishDeadline)

		row = refundNotificationRead(t, observer, id)
		if row.status != "PENDING" || row.attemptCount != 1 ||
			row.currentAttemptFinishedAt != nil || row.currentAttemptConfirmed != nil ||
			row.nextAttemptAt != nil || row.lastFailure != nil || row.confirmedAt != nil {
			t.Fatalf("uncommitted finish wrote a partial outcome: %+v", row)
		}

		if err := realStore.Finish(refundTestContext(t), *retried, notification.Outcome{
			FinishedAt: t0.Add(time.Second),
			Confirmed:  true,
		}); err != nil {
			t.Fatalf("confirmed finish after the uncommitted reply failed: %v", err)
		}
		refundNotificationAttemptsRequireNoFourth(t, refundTestContext(t), realStore,
			t0.Add(24*time.Hour))
	})

	t.Run("third timely receipt saved after the deadline still confirms", func(t *testing.T) {
		seed, id := refundNotificationAttemptsSeed(t, writer, 5800)
		store := postgres.NewRefundStore(writer)
		ctx := refundTestContext(t)
		base := time.Now().UTC().Add(-time.Minute).Truncate(time.Microsecond)

		first, err := store.RegisterNext(ctx, base)
		if err != nil {
			t.Fatalf("first registration failed: %v", err)
		}
		refundNotificationAttemptsRequireIdentity(t, first, seed, id, 1,
			base, base.Add(3*time.Second))
		if err := store.Finish(ctx, *first, notification.Outcome{
			FinishedAt: base.Add(time.Second),
			Failure:    notification.FailureTransport,
		}); err != nil {
			t.Fatalf("first unconfirmed finish failed: %v", err)
		}

		second, err := store.RegisterNext(ctx, base.Add(6*time.Second))
		if err != nil {
			t.Fatalf("second registration failed: %v", err)
		}
		refundNotificationAttemptsRequireIdentity(t, second, seed, id, 2,
			base.Add(6*time.Second), base.Add(9*time.Second))
		if err := store.Finish(ctx, *second, notification.Outcome{
			FinishedAt: base.Add(7 * time.Second),
			Failure:    notification.FailureInvalidAck,
		}); err != nil {
			t.Fatalf("second unconfirmed finish failed: %v", err)
		}

		third, err := store.RegisterNext(ctx, base.Add(37*time.Second))
		if err != nil {
			t.Fatalf("third registration failed: %v", err)
		}
		refundNotificationAttemptsRequireIdentity(t, third, seed, id, 3,
			base.Add(37*time.Second), base.Add(40*time.Second))
		if !time.Now().UTC().After(third.Deadline) {
			t.Fatalf("fixture wall clock did not pass the persisted third deadline")
		}

		timely := third.Deadline.Add(-time.Microsecond)
		if err := store.Finish(ctx, *third, notification.Outcome{
			FinishedAt: timely,
			Confirmed:  true,
		}); err != nil {
			t.Fatalf("timely third receipt was rejected when saved after the deadline: %v", err)
		}
		row := refundNotificationRead(t, observer, id)
		if row.status != "CONFIRMED" || row.attemptCount != 3 ||
			row.currentAttemptConfirmed == nil || !*row.currentAttemptConfirmed ||
			row.nextAttemptAt != nil || row.confirmedAt == nil {
			t.Fatalf("timely third receipt saved after the deadline did not confirm: %+v", row)
		}
		refundNotificationAttemptsRequireTime(t, "third confirmed time",
			row.confirmedAt, timely)
		refundNotificationAttemptsRequireNoFourth(t, ctx, store, base.Add(24*time.Hour))
	})

	t.Run("truly late third attempt exhausts and stays terminal", func(t *testing.T) {
		seed, id := refundNotificationAttemptsSeed(t, writer, 5900)
		store := postgres.NewRefundStore(writer)
		ctx := refundTestContext(t)
		base := time.Now().UTC().Add(-time.Minute).Truncate(time.Microsecond)

		first, err := store.RegisterNext(ctx, base)
		if err != nil {
			t.Fatalf("first registration failed: %v", err)
		}
		refundNotificationAttemptsRequireIdentity(t, first, seed, id, 1,
			base, base.Add(3*time.Second))
		if err := store.Finish(ctx, *first, notification.Outcome{
			FinishedAt: base.Add(time.Second),
			Failure:    notification.FailureTransport,
		}); err != nil {
			t.Fatalf("first unconfirmed finish failed: %v", err)
		}

		second, err := store.RegisterNext(ctx, base.Add(6*time.Second))
		if err != nil {
			t.Fatalf("second registration failed: %v", err)
		}
		refundNotificationAttemptsRequireIdentity(t, second, seed, id, 2,
			base.Add(6*time.Second), base.Add(9*time.Second))
		if err := store.Finish(ctx, *second, notification.Outcome{
			FinishedAt: base.Add(7 * time.Second),
			Failure:    notification.FailureInvalidAck,
		}); err != nil {
			t.Fatalf("second unconfirmed finish failed: %v", err)
		}

		third, err := store.RegisterNext(ctx, base.Add(37*time.Second))
		if err != nil {
			t.Fatalf("third registration failed: %v", err)
		}
		refundNotificationAttemptsRequireIdentity(t, third, seed, id, 3,
			base.Add(37*time.Second), base.Add(40*time.Second))
		deadline := third.Deadline
		if !time.Now().UTC().After(deadline) {
			t.Fatalf("fixture wall clock did not pass the persisted third deadline")
		}

		for _, finishedAt := range []time.Time{deadline, deadline.Add(time.Microsecond)} {
			if err := store.Finish(ctx, *third, notification.Outcome{
				FinishedAt: finishedAt,
				Confirmed:  true,
			}); err == nil {
				t.Fatalf("confirmation at or after the persisted deadline was accepted")
			}
		}
		row := refundNotificationRead(t, observer, id)
		if row.status != "PENDING" || row.attemptCount != 3 ||
			row.currentAttemptFinishedAt != nil || row.currentAttemptConfirmed != nil ||
			row.nextAttemptAt != nil || row.confirmedAt != nil {
			t.Fatalf("rejected late confirmations changed the open third attempt: %+v", row)
		}

		lateFailureAt := deadline.Add(time.Microsecond)
		if err := store.Finish(ctx, *third, notification.Outcome{
			FinishedAt: lateFailureAt,
			Failure:    notification.FailureTimeout,
		}); err != nil {
			t.Fatalf("late third timeout outcome failed: %v", err)
		}
		row = refundNotificationRead(t, observer, id)
		if row.status != "EXHAUSTED" || row.attemptCount != 3 ||
			row.currentAttemptConfirmed == nil || *row.currentAttemptConfirmed ||
			row.currentAttemptFinishedAt == nil ||
			row.nextAttemptAt != nil || row.confirmedAt != nil ||
			row.lastFailure == nil || *row.lastFailure != string(notification.FailureTimeout) {
			t.Fatalf("truly late third attempt did not exhaust with its reason: %+v", row)
		}
		refundNotificationAttemptsRequireTime(t, "late exhausted finish time",
			row.currentAttemptFinishedAt, lateFailureAt)

		// A timely-looking receipt that arrives only after the terminal state
		// is already persisted must not resurrect the notification.
		if err := store.Finish(ctx, *third, notification.Outcome{
			FinishedAt: deadline.Add(-time.Microsecond),
			Confirmed:  true,
		}); err != nil {
			t.Fatalf("late confirmation against the exhausted state failed: %v", err)
		}
		after := refundNotificationRead(t, observer, id)
		if after.status != "EXHAUSTED" || after.confirmedAt != nil ||
			after.currentAttemptConfirmed == nil || *after.currentAttemptConfirmed ||
			after.currentAttemptFinishedAt == nil ||
			!after.currentAttemptFinishedAt.Equal(lateFailureAt) {
			t.Fatalf("late confirmation rewrote the exhausted terminal state: %+v", after)
		}
		refundNotificationAttemptsRequireNoFourth(t, ctx, store, deadline.Add(24*time.Hour))
	})
}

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

func TestNotificationInspectIntegration(t *testing.T) {
	writer := harness.OpenCommittedPostgresPool(t)
	clientID := notificationTestNewClientID()
	committedTestCleanup(t, writer, clientID)
	order, notificationID := notificationTestAcceptFirst(t, writer, clientID)
	store := postgres.NewStore(writer, nil)
	ctx, cancel := context.WithTimeout(context.Background(), notificationTestBudget)
	defer cancel()

	inspection, found, err := store.InspectNotification(ctx, string(order.ID))
	if err != nil || !found {
		t.Fatalf("initial inspection failed: found=%v err=%v", found, err)
	}
	if inspection.NotificationID != notificationID ||
		inspection.AttemptCount != 0 ||
		inspection.Status != "PENDING" ||
		inspection.LastFailure != nil {
		t.Fatal("initial inspection does not expose the expected four facts")
	}

	t0 := time.Now().UTC().Truncate(time.Microsecond)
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
	inspection, found, err = store.InspectNotification(ctx, string(order.ID))
	if err != nil || !found {
		t.Fatalf("inspection after failure failed: found=%v err=%v", found, err)
	}
	if inspection.NotificationID != notificationID || inspection.AttemptCount != 1 ||
		inspection.Status != "PENDING" ||
		inspection.LastFailure == nil || *inspection.LastFailure != string(notification.FailureTimeout) {
		t.Fatal("inspection does not expose the registered count or sanitized failure")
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
	third, err := store.RegisterNext(ctx, t0.Add(37*time.Second))
	if err != nil || third == nil || third.Number != 3 {
		t.Fatalf("third registration failed: %v", err)
	}
	if err := store.Finish(ctx, *third, notification.Outcome{
		FinishedAt: t0.Add(38 * time.Second),
		Failure:    notification.FailureTransport,
	}); err != nil {
		t.Fatalf("third unconfirmed finish failed: %v", err)
	}
	inspection, found, err = store.InspectNotification(ctx, string(order.ID))
	if err != nil || !found {
		t.Fatalf("exhausted inspection failed: found=%v err=%v", found, err)
	}
	if inspection.NotificationID != notificationID || inspection.AttemptCount != 3 ||
		inspection.Status != "EXHAUSTED" ||
		inspection.LastFailure == nil || *inspection.LastFailure != string(notification.FailureTransport) {
		t.Fatal("exhausted inspection does not expose the terminal facts")
	}

	unknownOrderID := payment.PaymentOrderID(payment.NewUUIDv4())
	if _, found, err := store.InspectNotification(ctx, string(unknownOrderID)); err != nil || found {
		t.Fatalf("unknown payment ID inspection did not report absence: found=%v err=%v", found, err)
	}
	withoutNotification := notificationTestNewUnknownOrder(t, writer, notificationTestNewClientID())
	committedTestCleanup(t, writer, withoutNotification.ClientID)
	if _, found, err := store.InspectNotification(ctx, string(withoutNotification.ID)); err != nil || found {
		t.Fatalf("order without notification inspection did not report absence: found=%v err=%v", found, err)
	}
}

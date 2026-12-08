//go:build integration

package postgres_test

// Focused real-PostgreSQL contract for the maintainer-only refund notification
// inspection required by SC-006. It drives the actual refund notification
// state machine, so the four reported facts come from committed rows rather
// than from test-side fabricated values. Covered here:
//   - a reliably observed TIMEOUT is visible, and a later reliable INVALID_ACK
//     becomes the last known category;
//   - an explicit UNOBSERVED finish adds no guessed category and does not
//     overwrite a previous reliable category;
//   - a later interrupted/expired attempt keeps the previous reliable category
//     instead of erasing or replacing it with a guess;
//   - a notification that never had a reliable reason keeps LastFailure nil
//     through retries and exhaustion;
//   - an unknown refund ID and a refund without a notification row report
//     absence and create no notification;
//   - the projection exposes exactly the four sanitized facts, with no client,
//     order, payment, or full payload fields;
//   - invalid boundaries and unavailable storage use the existing stable
//     notification errors.

import (
	"context"
	"reflect"
	"strings"
	"testing"
	"time"

	"payment-hub/internal/notification"
	"payment-hub/internal/payment"
	"payment-hub/internal/postgres"
	"payment-hub/tests/harness"
)

const (
	refundNotificationInspectInvalidInput = "postgres: notification input is invalid"
	refundNotificationInspectUnavailable  = "postgres: notification storage is unavailable"
)

func refundNotificationInspectFailure(value notification.Failure) *notification.Failure {
	return &value
}

func refundNotificationInspectRequireError(t *testing.T, label string, err error, want string) {
	t.Helper()
	if err == nil {
		t.Fatalf("%s: got nil error, want %q", label, want)
	}
	if got := err.Error(); got != want {
		t.Fatalf("%s: error = %q, want %q", label, got, want)
	}
}

func refundNotificationInspectRequire(
	t *testing.T,
	label string,
	store *postgres.RefundStore,
	refundID, wantNotificationID string,
	wantAttemptCount int,
	wantStatus string,
	wantFailure *notification.Failure,
) {
	t.Helper()
	inspection, found, err := store.InspectRefundNotification(refundTestContext(t), refundID)
	if err != nil {
		t.Fatalf("%s: inspection failed", label)
	}
	if !found {
		t.Fatalf("%s: notification was not found", label)
	}
	if inspection.NotificationID != wantNotificationID ||
		inspection.AttemptCount != wantAttemptCount ||
		inspection.Status != wantStatus {
		t.Fatalf("%s: got id=%q attempts=%d status=%q, want id=%q attempts=%d status=%q",
			label,
			inspection.NotificationID, inspection.AttemptCount, inspection.Status,
			wantNotificationID, wantAttemptCount, wantStatus)
	}
	if wantFailure == nil {
		if inspection.LastFailure != nil {
			t.Fatalf("%s: LastFailure = %q, want nil (unknown must not be guessed)",
				label, *inspection.LastFailure)
		}
		return
	}
	if inspection.LastFailure == nil {
		t.Fatalf("%s: LastFailure = nil, want %q", label, *wantFailure)
	}
	if *inspection.LastFailure != string(*wantFailure) {
		t.Fatalf("%s: LastFailure = %q, want %q", label, *inspection.LastFailure, *wantFailure)
	}
}

func TestRefundNotificationInspect(t *testing.T) {
	writer := harness.OpenRefundPostgresPool(t)
	store := postgres.NewRefundStore(writer)

	t.Run("known failures update and later expiry keeps the last reliable category", func(t *testing.T) {
		seed, notificationID := refundNotificationAttemptsSeed(t, writer, 6401)
		ctx := refundTestContext(t)
		t0 := time.Now().UTC().Truncate(time.Microsecond)

		first, err := store.RegisterNext(ctx, t0)
		if err != nil || first == nil {
			t.Fatalf("first registration failed: err=%v", err)
		}
		if first.Message.NotificationID != notificationID {
			t.Fatalf("first registration used notification %q, want %q",
				first.Message.NotificationID, notificationID)
		}
		if err := store.Finish(ctx, *first, notification.Outcome{
			FinishedAt: t0.Add(time.Second),
			Failure:    notification.FailureTimeout,
		}); err != nil {
			t.Fatalf("first unconfirmed finish failed: %v", err)
		}
		refundNotificationInspectRequire(t, "after TIMEOUT", store,
			seed.refundID, notificationID, 1, "PENDING",
			refundNotificationInspectFailure(notification.FailureTimeout))

		second, err := store.RegisterNext(ctx, t0.Add(6*time.Second))
		if err != nil || second == nil || second.Number != 2 {
			number := 0
			if second != nil {
				number = second.Number
			}
			t.Fatalf("second registration failed: number=%d err=%v", number, err)
		}
		if second.Message.NotificationID != notificationID {
			t.Fatalf("second registration changed notification ID %q", second.Message.NotificationID)
		}
		if err := store.Finish(ctx, *second, notification.Outcome{
			FinishedAt: t0.Add(7 * time.Second),
			Failure:    notification.FailureInvalidAck,
		}); err != nil {
			t.Fatalf("second unconfirmed finish failed: %v", err)
		}
		refundNotificationInspectRequire(t, "after INVALID_ACK", store,
			seed.refundID, notificationID, 2, "PENDING",
			refundNotificationInspectFailure(notification.FailureInvalidAck))

		third, err := store.RegisterNext(ctx, t0.Add(37*time.Second))
		if err != nil || third == nil || third.Number != 3 {
			number := 0
			if third != nil {
				number = third.Number
			}
			t.Fatalf("third registration failed: number=%d err=%v", number, err)
		}
		if third.Message.NotificationID != notificationID {
			t.Fatalf("third registration changed notification ID %q", third.Message.NotificationID)
		}

		// Leave the third attempt unfinished. The saved deadline settlement has
		// no observed reason and must keep the previous reliable category.
		if recovered, err := store.RegisterNext(ctx, third.Deadline.Add(time.Second)); err != nil {
			t.Fatalf("final unobserved settlement failed: %v", err)
		} else if recovered != nil {
			t.Fatalf("final settlement registered attempt %d", recovered.Number)
		}
		refundNotificationInspectRequire(t, "after final expiry", store,
			seed.refundID, notificationID, 3, "EXHAUSTED",
			refundNotificationInspectFailure(notification.FailureInvalidAck))

		row := refundNotificationRead(t, writer, notificationID)
		if row.lastFailure == nil || *row.lastFailure != string(notification.FailureInvalidAck) {
			t.Fatal("final expiry did not retain the last reliable failure category")
		}
	})

	t.Run("explicit UNOBSERVED finish is not a guessed category", func(t *testing.T) {
		seed, notificationID := refundNotificationAttemptsSeed(t, writer, 6405)
		ctx := refundTestContext(t)
		t0 := time.Now().UTC().Truncate(time.Microsecond)

		first, err := store.RegisterNext(ctx, t0)
		if err != nil || first == nil {
			t.Fatalf("first registration failed: err=%v", err)
		}
		if first.Message.NotificationID != notificationID {
			t.Fatalf("first registration used notification %q, want %q",
				first.Message.NotificationID, notificationID)
		}
		if err := store.Finish(ctx, *first, notification.Outcome{
			FinishedAt: t0.Add(time.Second),
			Failure:    notification.FailureUnobserved,
		}); err != nil {
			t.Fatalf("first explicit UNOBSERVED finish failed: %v", err)
		}
		refundNotificationInspectRequire(t, "after explicit UNOBSERVED with no prior reason", store,
			seed.refundID, notificationID, 1, "PENDING", nil)

		second, err := store.RegisterNext(ctx, t0.Add(6*time.Second))
		if err != nil || second == nil || second.Number != 2 {
			number := 0
			if second != nil {
				number = second.Number
			}
			t.Fatalf("second registration failed: number=%d err=%v", number, err)
		}
		if err := store.Finish(ctx, *second, notification.Outcome{
			FinishedAt: t0.Add(7 * time.Second),
			Failure:    notification.FailureTimeout,
		}); err != nil {
			t.Fatalf("second reliable finish failed: %v", err)
		}
		refundNotificationInspectRequire(t, "after reliable TIMEOUT", store,
			seed.refundID, notificationID, 2, "PENDING",
			refundNotificationInspectFailure(notification.FailureTimeout))

		third, err := store.RegisterNext(ctx, t0.Add(37*time.Second))
		if err != nil || third == nil || third.Number != 3 {
			number := 0
			if third != nil {
				number = third.Number
			}
			t.Fatalf("third registration failed: number=%d err=%v", number, err)
		}
		if err := store.Finish(ctx, *third, notification.Outcome{
			FinishedAt: t0.Add(38 * time.Second),
			Failure:    notification.FailureUnobserved,
		}); err != nil {
			t.Fatalf("third explicit UNOBSERVED finish failed: %v", err)
		}
		refundNotificationInspectRequire(t, "after explicit UNOBSERVED over TIMEOUT", store,
			seed.refundID, notificationID, 3, "EXHAUSTED",
			refundNotificationInspectFailure(notification.FailureTimeout))

		row := refundNotificationRead(t, writer, notificationID)
		if row.lastFailure == nil || *row.lastFailure != string(notification.FailureTimeout) {
			t.Fatal("explicit UNOBSERVED finish overwrote the previous reliable failure")
		}
	})

	t.Run("unknown reason stays empty through retries and exhaustion", func(t *testing.T) {
		seed, notificationID := refundNotificationAttemptsSeed(t, writer, 6402)
		ctx := refundTestContext(t)
		t0 := time.Now().UTC().Truncate(time.Microsecond)

		first, err := store.RegisterNext(ctx, t0)
		if err != nil || first == nil {
			t.Fatalf("first registration failed: err=%v", err)
		}
		if first.Message.NotificationID != notificationID {
			t.Fatalf("first registration used notification %q, want %q",
				first.Message.NotificationID, notificationID)
		}
		refundNotificationInspectRequire(t, "before any finish", store,
			seed.refundID, notificationID, 1, "PENDING", nil)

		if recovered, err := store.RegisterNext(ctx, first.Deadline.Add(time.Second)); err != nil {
			t.Fatalf("first unobserved settlement failed: %v", err)
		} else if recovered != nil {
			t.Fatalf("first settlement registered attempt %d", recovered.Number)
		}
		refundNotificationInspectRequire(t, "after first unobserved expiry", store,
			seed.refundID, notificationID, 1, "PENDING", nil)

		second, err := store.RegisterNext(ctx, first.Deadline.Add(5*time.Second))
		if err != nil || second == nil || second.Number != 2 {
			number := 0
			if second != nil {
				number = second.Number
			}
			t.Fatalf("second registration failed: number=%d err=%v", number, err)
		}
		if recovered, err := store.RegisterNext(ctx, second.Deadline.Add(time.Second)); err != nil {
			t.Fatalf("second unobserved settlement failed: %v", err)
		} else if recovered != nil {
			t.Fatalf("second settlement registered attempt %d", recovered.Number)
		}
		refundNotificationInspectRequire(t, "after second unobserved expiry", store,
			seed.refundID, notificationID, 2, "PENDING", nil)

		third, err := store.RegisterNext(ctx, second.Deadline.Add(30*time.Second))
		if err != nil || third == nil || third.Number != 3 {
			number := 0
			if third != nil {
				number = third.Number
			}
			t.Fatalf("third registration failed: number=%d err=%v", number, err)
		}
		if recovered, err := store.RegisterNext(ctx, third.Deadline.Add(time.Second)); err != nil {
			t.Fatalf("third unobserved settlement failed: %v", err)
		} else if recovered != nil {
			t.Fatalf("third settlement registered attempt %d", recovered.Number)
		}
		refundNotificationInspectRequire(t, "after third unobserved expiry", store,
			seed.refundID, notificationID, 3, "EXHAUSTED", nil)
	})

	t.Run("missing notification is reported without creation", func(t *testing.T) {
		unknownRefundID := payment.NewUUIDv4()
		before := refundTestRequireRowCount(t, writer, "notifications before unknown inspection",
			"SELECT count(*) FROM refund_notifications")
		inspection, found, err := store.InspectRefundNotification(refundTestContext(t), unknownRefundID)
		if err != nil {
			t.Fatalf("unknown refund ID inspection failed: %v", err)
		}
		if found {
			t.Fatal("unknown refund ID inspection reported a notification")
		}
		if inspection != (postgres.NotificationInspection{}) {
			t.Fatalf("unknown refund ID inspection invented facts: %+v", inspection)
		}
		after := refundTestRequireRowCount(t, writer, "notifications after unknown inspection",
			"SELECT count(*) FROM refund_notifications")
		if after != before {
			t.Fatalf("unknown refund ID inspection changed the notification count from %d to %d", before, after)
		}

		seed := refundNotificationSeedTerminal(t, writer, 6403, "SUCCEEDED")
		inspection, found, err = store.InspectRefundNotification(refundTestContext(t), seed.refundID)
		if err != nil {
			t.Fatalf("notification-free refund inspection failed: %v", err)
		}
		if found {
			t.Fatal("notification-free refund inspection reported a notification")
		}
		if inspection != (postgres.NotificationInspection{}) {
			t.Fatalf("notification-free refund inspection invented facts: %+v", inspection)
		}
		if count := refundTestRequireRowCount(t, writer, "notifications for notification-free refund",
			"SELECT count(*) FROM refund_notifications WHERE refund_id = $1", seed.refundID); count != 0 {
			t.Fatalf("notification-free refund inspection created %d notification rows", count)
		}
	})

	t.Run("projection exposes only the four sanitized facts", func(t *testing.T) {
		typ := reflect.TypeOf(postgres.NotificationInspection{})
		wantFields := []string{"NotificationID", "AttemptCount", "Status", "LastFailure"}
		if typ.NumField() != len(wantFields) {
			t.Fatalf("NotificationInspection has %d fields, want exactly %d", typ.NumField(), len(wantFields))
		}
		for index, want := range wantFields {
			field := typ.Field(index)
			if field.Name != want || !field.IsExported() {
				t.Fatalf("NotificationInspection field %d = %q exported=%v, want %q",
					index, field.Name, field.IsExported(), want)
			}
		}
		if got := typ.Field(3).Type; got != reflect.TypeOf((*string)(nil)) {
			t.Fatalf("LastFailure type = %s, want *string so unknown stays nil", got)
		}

		seed, notificationID := refundNotificationAttemptsSeed(t, writer, 6404)
		ctx := refundTestContext(t)
		t0 := time.Now().UTC().Truncate(time.Microsecond)
		first, err := store.RegisterNext(ctx, t0)
		if err != nil || first == nil {
			t.Fatalf("projection registration failed: err=%v", err)
		}
		if err := store.Finish(ctx, *first, notification.Outcome{
			FinishedAt: t0.Add(time.Second),
			Failure:    notification.FailureTimeout,
		}); err != nil {
			t.Fatalf("projection unconfirmed finish failed: %v", err)
		}
		inspection, found, err := store.InspectRefundNotification(ctx, seed.refundID)
		if err != nil || !found {
			t.Fatalf("projection inspection failed: found=%v err=%v", found, err)
		}
		if inspection.NotificationID != notificationID {
			t.Fatalf("projection notification ID = %q, want %q", inspection.NotificationID, notificationID)
		}
		rendered := strings.ToLower(strings.Join([]string{
			inspection.NotificationID,
			inspection.Status,
			func() string {
				if inspection.LastFailure == nil {
					return ""
				}
				return *inspection.LastFailure
			}(),
		}, " "))
		for _, sensitive := range []struct {
			name  string
			value string
		}{
			{"client ID", strings.ToLower(seed.clientID)},
			{"refund order number", strings.ToLower(seed.orderNo)},
			{"payment ID", strings.ToLower(string(seed.paymentID))},
			{"refund ID", strings.ToLower(seed.refundID)},
			{"signature", "signature"},
			{"payload", "payload"},
		} {
			if strings.Contains(rendered, sensitive.value) {
				t.Fatalf("projection leaked a forbidden %s field", sensitive.name)
			}
		}
	})

	t.Run("boundaries and storage failure use existing stable errors", func(t *testing.T) {
		for _, refundID := range []string{
			"",
			"not-a-uuid",
			"00000000-0000-0000-0000-000000000000",
		} {
			inspection, found, err := store.InspectRefundNotification(refundTestContext(t), refundID)
			refundNotificationInspectRequireError(t, "invalid refund ID", err,
				refundNotificationInspectInvalidInput)
			if found || inspection != (postgres.NotificationInspection{}) {
				t.Fatalf("invalid refund ID %q exposed facts: found=%v inspection=%+v",
					refundID, found, inspection)
			}
		}

		inspection, found, err := store.InspectRefundNotification(nil, payment.NewUUIDv4())
		refundNotificationInspectRequireError(t, "nil context", err,
			refundNotificationInspectInvalidInput)
		if found || inspection != (postgres.NotificationInspection{}) {
			t.Fatalf("nil context exposed facts: found=%v inspection=%+v", found, inspection)
		}

		canceled, cancel := context.WithCancel(context.Background())
		cancel()
		inspection, found, err = store.InspectRefundNotification(canceled, payment.NewUUIDv4())
		refundNotificationInspectRequireError(t, "canceled context", err,
			refundNotificationInspectUnavailable)
		if found || inspection != (postgres.NotificationInspection{}) {
			t.Fatalf("canceled context exposed facts: found=%v inspection=%+v", found, inspection)
		}

		var nilStore *postgres.RefundStore
		inspection, found, err = nilStore.InspectRefundNotification(refundTestContext(t), payment.NewUUIDv4())
		refundNotificationInspectRequireError(t, "nil store", err,
			refundNotificationInspectUnavailable)
		if found || inspection != (postgres.NotificationInspection{}) {
			t.Fatalf("nil store exposed facts: found=%v inspection=%+v", found, inspection)
		}

		inspection, found, err = postgres.NewRefundStore(nil).InspectRefundNotification(
			refundTestContext(t), payment.NewUUIDv4())
		refundNotificationInspectRequireError(t, "unavailable storage", err,
			refundNotificationInspectUnavailable)
		if found || inspection != (postgres.NotificationInspection{}) {
			t.Fatalf("unavailable storage exposed facts: found=%v inspection=%+v", found, inspection)
		}
	})
}

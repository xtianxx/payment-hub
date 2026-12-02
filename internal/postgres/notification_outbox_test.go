//go:build integration

package postgres_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"payment-hub/internal/payment"
	"payment-hub/internal/postgres"
	"payment-hub/tests/harness"
)

func TestNotificationOutboxIntegration(t *testing.T) {
	writer := harness.OpenCommittedPostgresPool(t)

	t.Run("first accepted confirmation stores one stable outbox row", func(t *testing.T) {
		clientID := notificationTestNewClientID()
		committedTestCleanup(t, writer, clientID)
		order := notificationTestNewUnknownOrder(t, writer, clientID)
		store := notificationTestEnabledStore(writer, clientID)
		observation := committedTestAcceptedObservation(order, nil)
		ctx, cancel := context.WithTimeout(context.Background(), notificationTestBudget)
		defer cancel()

		result, err := store.SaveObservation(ctx, observation)
		if err != nil {
			t.Fatalf("first accepted save failed: %s", committedTestErrorClass(err))
		}
		if result.Record.Decision != payment.DecisionAcceptConfirmation {
			t.Fatal("first accepted save did not record ACCEPT_CONFIRMATION")
		}
		if result.Order.Result != payment.ResultSucceeded || result.Order.ConfirmedAt == nil {
			t.Fatal("first accepted save did not return the committed confirmation")
		}

		row, found := notificationTestReadRow(t, writer, order.ID)
		if !found {
			t.Fatal("first accepted save did not persist an outbox row")
		}
		if row.PaymentOrderID != string(order.ID) {
			t.Fatal("outbox row does not identify the accepted payment")
		}
		if payment.ValidateUUIDv4(row.ID) != nil {
			t.Fatal("notification ID is not a UUIDv4")
		}
		if row.PaymentOrderID != string(order.ID) || row.ClientID != clientID ||
			row.BusinessOrderNo != order.BusinessOrderNo || row.Result != string(payment.ResultSucceeded) {
			t.Fatal("outbox row does not preserve the bound business content")
		}
		if row.Status != "PENDING" || row.AttemptCount != 0 || row.NextAttemptAt != nil ||
			row.CurrentAttemptNumber != nil || row.CurrentAttemptRegisteredAt != nil ||
			row.CurrentAttemptDeadline != nil || row.CurrentAttemptFinishedAt != nil ||
			row.CurrentAttemptConfirmed != nil || row.LastFailure != nil || row.ConfirmedAt != nil {
			t.Fatal("new outbox row is not the expected untried pending state")
		}

		// Replaying the exact same observation reuses the committed record and
		// never creates or rewrites a notification.
		if _, err := store.SaveObservation(ctx, observation); err != nil {
			t.Fatalf("same observation replay failed: %s", committedTestErrorClass(err))
		}
		replayed, found := notificationTestReadRow(t, writer, order.ID)
		if !found || replayed.ID != row.ID || notificationTestCount(t, writer, order.ID) != 1 {
			t.Fatal("same observation replay changed the outbox identity or count")
		}

		// A genuinely new observation of the already confirmed order is
		// KEEP_CONFIRMED and must not create a second notification.
		secondObservation := committedTestAcceptedObservation(result.Order, nil)
		second, err := store.SaveObservation(ctx, secondObservation)
		if err != nil {
			t.Fatalf("confirmed-order observation failed: %s", committedTestErrorClass(err))
		}
		if second.Record.Decision != payment.DecisionKeepConfirmed {
			t.Fatal("confirmed-order observation was not KEEP_CONFIRMED")
		}
		if notificationTestCount(t, writer, order.ID) != 1 {
			t.Fatal("confirmed-order observation created a second notification")
		}
	})

	t.Run("disabled unknown or pre-confirmed orders get no outbox row", func(t *testing.T) {
		disabledClient := notificationTestNewClientID()
		committedTestCleanup(t, writer, disabledClient)
		disabledOrder := notificationTestNewUnknownOrder(t, writer, disabledClient)
		disabledStore := postgres.NewStore(writer, nil)
		ctx, cancel := context.WithTimeout(context.Background(), notificationTestBudget)
		defer cancel()
		if _, err := disabledStore.SaveObservation(ctx, committedTestAcceptedObservation(disabledOrder, nil)); err != nil {
			t.Fatalf("disabled-client accepted save failed: %s", committedTestErrorClass(err))
		}
		if notificationTestCount(t, writer, disabledOrder.ID) != 0 {
			t.Fatal("disabled client received an outbox row")
		}

		unknownClient := notificationTestNewClientID()
		committedTestCleanup(t, writer, unknownClient)
		unknownOrder := notificationTestNewUnknownOrder(t, writer, unknownClient)
		if _, err := notificationTestEnabledStore(writer, unknownClient).SaveObservation(
			ctx, committedTestKeepUnknownObservation(unknownOrder)); err != nil {
			t.Fatalf("keep-unknown save failed: %s", committedTestErrorClass(err))
		}
		if notificationTestCount(t, writer, unknownOrder.ID) != 0 {
			t.Fatal("UNKNOWN order received an outbox row")
		}

		preConfirmedClient := notificationTestNewClientID()
		committedTestCleanup(t, writer, preConfirmedClient)
		mockID := payment.MockTransactionID(payment.NewUUIDv4())
		preConfirmed := committedTestNewConfirmedOrder(
			preConfirmedClient, committedTestNewBusinessOrderNo(), 4321,
			payment.ResultSucceeded, mockID, time.Date(2026, time.November, 9, 12, 0, 0, 0, time.UTC),
		)
		committedTestInsertOrder(t, writer, preConfirmed)
		preConfirmedObservation := committedTestAcceptedObservation(preConfirmed, &mockID)
		if _, err := notificationTestEnabledStore(writer, preConfirmedClient).SaveObservation(
			ctx, preConfirmedObservation); err != nil {
			t.Fatalf("pre-confirmed observation failed: %s", committedTestErrorClass(err))
		}
		if notificationTestCount(t, writer, preConfirmed.ID) != 0 {
			t.Fatal("previously confirmed order received a backfilled outbox row")
		}
	})

	t.Run("replay of a pre-enable accepted record does not backfill", func(t *testing.T) {
		clientID := notificationTestNewClientID()
		committedTestCleanup(t, writer, clientID)
		order := notificationTestNewUnknownOrder(t, writer, clientID)
		observation := committedTestAcceptedObservation(order, nil)
		ctx, cancel := context.WithTimeout(context.Background(), notificationTestBudget)
		defer cancel()

		if _, err := postgres.NewStore(writer, nil).SaveObservation(ctx, observation); err != nil {
			t.Fatalf("disabled accepted save failed: %s", committedTestErrorClass(err))
		}
		if notificationTestCount(t, writer, order.ID) != 0 {
			t.Fatal("disabled accepted save created an outbox row")
		}

		// The same committed observation is replayed through a now-enabled
		// Store. Existing records are never interpreted through current config.
		if _, err := notificationTestEnabledStore(writer, clientID).SaveObservation(ctx, observation); err != nil {
			t.Fatalf("enabled replay failed: %s", committedTestErrorClass(err))
		}
		if notificationTestCount(t, writer, order.ID) != 0 {
			t.Fatal("replay of a pre-enable record backfilled an outbox row")
		}
	})

	t.Run("unknown commit verifies the predetermined outbox row", func(t *testing.T) {
		clientID := notificationTestNewClientID()
		committedTestCleanup(t, writer, clientID)
		order := notificationTestNewUnknownOrder(t, writer, clientID)
		db := &notificationTestDB{pool: writer, commitUnknown: true}
		store := postgres.NewStore(db, nil).WithNotificationsEnabled(func(id string) bool {
			return id == clientID
		})
		observation := committedTestAcceptedObservation(order, nil)
		ctx, cancel := context.WithTimeout(context.Background(), notificationTestBudget)
		defer cancel()

		if _, err := store.SaveObservation(ctx, observation); err != nil {
			t.Fatalf("unknown-commit accepted save did not verify its outbox: %s", committedTestErrorClass(err))
		}
		row, found := notificationTestReadRow(t, writer, order.ID)
		if !found || row.Status != "PENDING" {
			t.Fatal("committed outbox row is not visible after unknown commit")
		}
		if notificationTestCount(t, writer, order.ID) != 1 {
			t.Fatal("unknown commit produced a duplicate or missing outbox row")
		}
		if _, err := notificationTestEnabledStore(writer, clientID).SaveObservation(ctx, observation); err != nil {
			t.Fatalf("real-store replay after unknown commit failed: %s", committedTestErrorClass(err))
		}
		if notificationTestCount(t, writer, order.ID) != 1 {
			t.Fatal("replay after unknown commit changed the outbox count")
		}
	})

	t.Run("rolled back and failed outbox writes leave no partial confirmation", func(t *testing.T) {
		for _, test := range []struct {
			name string
			db   *notificationTestDB
		}{
			{name: "commit rollback", db: &notificationTestDB{pool: writer, commitRollback: true}},
			{name: "outbox insert failure", db: &notificationTestDB{pool: writer, failNotificationInsert: true}},
		} {
			t.Run(test.name, func(t *testing.T) {
				clientID := notificationTestNewClientID()
				committedTestCleanup(t, writer, clientID)
				order := notificationTestNewUnknownOrder(t, writer, clientID)
				store := postgres.NewStore(test.db, nil).WithNotificationsEnabled(func(id string) bool {
					return id == clientID
				})
				observation := committedTestAcceptedObservation(order, nil)
				ctx, cancel := context.WithTimeout(context.Background(), notificationTestBudget)
				defer cancel()

				if _, err := store.SaveObservation(ctx, observation); err == nil {
					t.Fatal("failed save reported success")
				} else if errors.Is(err, payment.ErrObservationConflict) {
					t.Fatalf("failed save returned an observation conflict: %s", committedTestErrorClass(err))
				}

				row, found := committedTestReadOrder(t, writer, order.ID)
				if !found || row.Result != string(payment.ResultUnknown) || row.ConfirmedAt != nil {
					t.Fatal("failed save partially committed the payment confirmation")
				}
				if _, found := committedTestReadRecord(t, writer, observation.ID); found {
					t.Fatal("failed save partially committed the handling record")
				}
				if notificationTestCount(t, writer, order.ID) != 0 {
					t.Fatal("failed save partially committed the outbox row")
				}

				// The caller may retry the same observation. Only that retried
				// commit may create the single notification.
				retryStore := postgres.NewStore(writer, nil).WithNotificationsEnabled(func(id string) bool {
					return id == clientID
				})
				if _, err := retryStore.SaveObservation(ctx, observation); err != nil {
					t.Fatalf("retry after failed save failed: %s", committedTestErrorClass(err))
				}
				if notificationTestCount(t, writer, order.ID) != 1 {
					t.Fatal("retry did not create exactly one outbox row")
				}
			})
		}
	})
}

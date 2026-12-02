//go:build integration

package harness

import (
	"context"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"payment-hub/internal/mock"
	"payment-hub/internal/notification"
	"payment-hub/internal/payment"
	"payment-hub/internal/postgres"
)

// Hold the loop only after A's first failed attempt and retry time are
// persisted. The test can then confirm B before any further registration.
type crossOrderRetryGate struct {
	notification.Repository
	paymentID string
	failed    chan struct{}
	resume    <-chan struct{}
}

func (gate crossOrderRetryGate) Finish(ctx context.Context, attempt notification.Attempt, outcome notification.Outcome) error {
	err := gate.Repository.Finish(ctx, attempt, outcome)
	if err == nil && attempt.Message.PaymentID == gate.paymentID && attempt.Number == 1 && !outcome.Confirmed {
		close(gate.failed)
		select {
		case <-gate.resume:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return err
}

func TestNotificationCrossOrderDeliveryIntegration(t *testing.T) {
	db := OpenCommittedPostgresPool(t)
	client := "notice-order-" + payment.NewUUIDv4()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	t.Cleanup(func() { cleanupNotificationWorkerFixture(t, db, client) })
	store := postgres.NewStore(db, nil).WithNotificationsEnabled(func(id string) bool { return id == client })
	submit := payment.NewSubmitter(store, store, store, mock.NewChannel(db, nil), ctx)
	fixture := NewNotificationFixture(t)
	const (
		first  = "order-a"
		second = "order-b"
	)
	orders := make(map[string]payment.PaymentOrder, 2)
	submitOrder := func(businessOrderNo string) {
		result, err := submit.Submit(ctx, payment.RequestID(payment.NewUUIDv4()), payment.RegisterOrderInput{
			ClientID: client, BusinessOrderNo: businessOrderNo, Amount: 100, Currency: "CNY",
		})
		if err != nil || result.Order.Result != payment.ResultSucceeded || result.Order.ConfirmedAt == nil {
			t.Fatal("payment did not reliably confirm for cross-order fixture")
		}
		orders[businessOrderNo] = result.Order
		if err := fixture.BindOrder(ctx, client, businessOrderNo, string(result.Order.ID)); err != nil {
			t.Fatal("cross-order test binding failed")
		}
	}
	submitOrder(first)

	key := []byte("ephemeral-cross-order-notification-key")
	receiver := fixture.Receiver(client, key)
	var firstRequests atomic.Int64
	receiver.BeforeAccept = func(_ context.Context, msg notification.Message) bool {
		// A's first request fails before the Mock has persisted any effect.
		return msg.BusinessOrderNo != first || firstRequests.Add(1) > 1
	}
	accepted := make(chan notification.Message, 4)
	receiver.AfterCommit = func(_ context.Context, msg notification.Message) bool {
		select {
		case accepted <- msg:
			return true
		default:
			return false
		}
	}
	server := httptest.NewServer(receiver)
	defer server.Close()
	workerCtx, stopWorker := context.WithCancel(ctx)
	runDone := make(chan struct{})
	failed, resume := make(chan struct{}), make(chan struct{})
	repo := crossOrderRetryGate{Repository: store, paymentID: string(orders[first].ID), failed: failed, resume: resume}
	worker := notification.NewWorker(repo, func(id string) (notification.Destination, bool) {
		return notification.Destination{URL: server.URL + "/notify", Key: key}, id == client
	})
	go func() {
		defer close(runDone)
		worker.Run(workerCtx)
	}()
	defer func() {
		stopWorker()
		select {
		case <-runDone:
		case <-time.After(3 * time.Second):
			t.Error("cross-order worker did not stop")
		}
	}()

	select {
	case <-failed:
	case <-ctx.Done():
		t.Fatal("A did not enter retry waiting before B was confirmed")
	}
	submitOrder(second)
	if !orders[first].ConfirmedAt.Before(*orders[second].ConfirmedAt) {
		t.Fatal("fixture did not establish confirmation order A then B")
	}
	close(resume)

	for _, want := range []string{second, first} {
		select {
		case msg := <-accepted:
			if msg.BusinessOrderNo != want || msg.PaymentID != string(orders[want].ID) || msg.Result != "SUCCEEDED" {
				t.Fatal("Mock did not reliably accept B then A with the original order association")
			}
			if count, err := fixture.EffectCount(ctx, client, msg.NotificationID); err != nil || count != 1 {
				t.Fatal("cross-order Mock did not persist exactly one effect")
			}
		case <-ctx.Done():
			t.Fatal("timed out waiting for cross-order durable receipt")
		}
	}
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for name, order := range orders {
		wantAttempts := 1
		if name == first {
			wantAttempts = 2
		}
		for {
			status, found, err := store.InspectNotification(ctx, string(order.ID))
			if err != nil || !found {
				t.Fatal("cross-order notification state unavailable")
			}
			if status.Status == "CONFIRMED" {
				if status.AttemptCount != wantAttempts {
					t.Fatal("cross-order confirmed notification has wrong attempt count")
				}
				break
			}
			select {
			case <-ctx.Done():
				t.Fatal("timed out waiting for cross-order durable acknowledgement")
			case <-ticker.C:
			}
		}
		byID, foundID, errID := store.FindOrderByID(ctx, client, order.ID)
		byNo, foundNo, errNo := store.FindOrderByBusinessOrderNo(ctx, client, name)
		if errID != nil || errNo != nil || !foundID || !foundNo || byID.ID != order.ID || byNo.ID != order.ID ||
			byID.Result != order.Result || byNo.Result != order.Result {
			t.Fatal("cross-order delivery changed order query facts")
		}
	}
	if receiver.Requests() != 3 {
		t.Fatal("cross-order delivery did not observe exactly three network attempts")
	}
	t.Log("payments confirmed A → B; Mock received B → A; 3 requests, 2 distinct effects, 2 durable confirmations")
}

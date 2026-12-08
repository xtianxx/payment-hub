//go:build integration

package tests

// T008 exercises the refund-success notification result path against the real
// restricted PostgreSQL runtime role. The assembly is deliberately in-process:
// the refund service, the real Mock refund channel, the refund store, and the
// refund notification worker are wired directly. No Hub process, regular Hub
// environment, or application lifecycle is used here.
//
// This file also pins the minimal T011 receiver dependency expected by these
// scenarios. T011 owns the real harness implementation; this file only wraps
// the real handler with an httptest raw-request capture. The capture observes
// the exact bytes and headers while the harness handler performs signature,
// type, correlation, persistence, acknowledgement, and duplicate handling.
// The two roles are intentionally not substitutes for each other.
//
// Expected T011 harness surface:
//
//	fixture := harness.NewRefundNotificationFixture(t)
//	err := fixture.PrepareRefund(ctx, clientID, key []byte, refundOrderNo, refundID, paymentID string)
//	handler := fixture.Receiver() // http.Handler
//	effectCount, err := fixture.EffectCount(ctx, clientID, notificationID string)
//
// The independent correlation prepared through PrepareRefund is never learned
// from the notification under test.
//
// No-send claims do not use a fixed quiet window. After all refund/query work
// and an independent outbox-row assertion, a real refund worker delegates to
// the real store through a test-only RefundRepository and must observe one
// successful empty RegisterNext before the absence of a request is accepted.

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	application "payment-hub/internal/app"
	"payment-hub/internal/mock"
	"payment-hub/internal/notification"
	"payment-hub/internal/payment"
	"payment-hub/internal/postgres"
	"payment-hub/internal/refund"
	"payment-hub/tests/harness"
)

const (
	refundNotificationDeliveryBudget = 10 * time.Second
	refundNotificationPollInterval   = 10 * time.Millisecond
	refundNotificationEventType      = "refund.succeeded"

	// refundNotificationDestinationsEnvName is the production refund-only
	// destination value consumed by app.Run. The test never passes it through a
	// public test switch; it is ordinary runtime configuration.
	refundNotificationDestinationsEnvName = "PAYMENT_HUB_REFUND_NOTIFICATION_DESTINATIONS"
)

func TestRefundNotificationResult(t *testing.T) {
	t.Run("normal success delivers one consistent refund notification", func(t *testing.T) {
		f := newRefundFixture(t)
		key := notificationNewKey(t, "refund-success")
		h := newRefundNotificationHarness(t, f, refundNotificationEnabledFor(f.clientA), nil)
		orderNo := refundUniqueOrderNo(t, "R-NOTIFY-OK")

		submitted := h.submit(t, f.clientA, f.paidA, orderNo)
		refundID := string(submitted.Order.ID)
		if submitted.Order.Result != refund.ResultSucceeded {
			t.Fatalf("normal refund result = %s, want SUCCEEDED", submitted.Order.Result)
		}

		receiverFixture := harness.NewRefundNotificationFixture(t)
		refundNotificationPrepare(t, receiverFixture, f.clientA, key, orderNo, refundID, f.paidA)
		receiver := refundNotificationStartReceiver(t, receiverFixture)
		lookup := refundNotificationLookup(map[string]notification.Destination{
			f.clientA: {URL: receiver.URL(), Key: []byte(key)},
		})
		stopWorker := refundNotificationStartWorker(t, h.store, lookup)

		request := refundNotificationWaitRequests(t, receiver.capture, 1,
			refundNotificationDeliveryBudget, "normal refund notification")[0]
		want := notification.RefundMessage{
			NotificationID: request.Parsed.NotificationID,
			PaymentID:      f.paidA,
			RefundID:       refundID,
			RefundOrderNo:  orderNo,
			EventType:      refundNotificationEventType,
			Result:         "SUCCEEDED",
		}
		if want.NotificationID == "" {
			t.Fatal("normal refund notification lacks a notification id")
		}
		refundNotificationRequireMessage(t, request, want)

		state := refundNotificationWaitConfirmed(t, f, refundID, refundNotificationDeliveryBudget,
			"normal refund notification confirmation")
		if state.id != want.NotificationID {
			t.Fatalf("persisted notification id = %s, delivered id = %s", state.id, want.NotificationID)
		}
		if state.client != f.clientA || state.paymentID != f.paidA ||
			state.orderNo != orderNo || state.result != "SUCCEEDED" {
			t.Fatal("persisted refund notification immutable content mismatch")
		}
		if state.attemptCount != 1 || state.nextAttemptAt != nil {
			t.Fatalf("normal refund notification attempts = %d, want exactly one finished attempt", state.attemptCount)
		}
		if effect := refundNotificationEffectCount(t, receiverFixture, f.clientA, want.NotificationID); effect != 1 {
			t.Fatalf("normal refund notification Mock effects = %d, want 1", effect)
		}

		// The original refund query must agree with the delivered message. The
		// notification is delivered before this query, so the notification did
		// not depend on the client reading the refund first.
		queried := h.query(t, f.clientA, orderNo)
		if string(queried.ID) != want.RefundID ||
			string(queried.PaymentOrderID) != want.PaymentID ||
			queried.RefundOrderNo != want.RefundOrderNo ||
			queried.Result != refund.ResultSucceeded {
			t.Fatal("original refund query and notification identity disagree")
		}
		if queried.Amount <= 0 || queried.Currency != "CNY" {
			t.Fatal("original refund query lacks the persisted payment snapshot")
		}

		// Repeated read-only queries must not add a second notification.
		h.query(t, f.clientA, orderNo)
		if got := f.countRefundNotifications(t, refundID); got != 1 {
			t.Fatalf("refund notification count after replay = %d, want 1", got)
		}

		// The confirmed notification has no ready work. Stop the original
		// worker, then prove the real repository returns an empty registration
		// at least once before asserting the capture did not grow.
		stopWorker()
		refundNotificationRequireIdle(t, f, h.store, lookup, receiver.capture,
			1, 1, refundID, "confirmed refund notification")
	})

	t.Run("sustained UNKNOWN produces no notification", func(t *testing.T) {
		f := newRefundFixture(t)
		key := notificationNewKey(t, "refund-unknown")
		chooseUnavailable := func(context.Context, refund.RefundOrder) (refund.Result, error) {
			return "", refund.ErrUnavailable
		}
		h := newRefundNotificationHarness(t, f, refundNotificationEnabledFor(f.clientA), chooseUnavailable)
		orderNo := refundUniqueOrderNo(t, "R-NOTIFY-UNKNOWN")

		submitted := h.submit(t, f.clientA, f.paidA, orderNo)
		refundID := string(submitted.Order.ID)
		if submitted.Order.Result != refund.ResultUnknown {
			t.Fatalf("unavailable Mock result produced %s, want UNKNOWN", submitted.Order.Result)
		}

		receiverFixture := harness.NewRefundNotificationFixture(t)
		refundNotificationPrepare(t, receiverFixture, f.clientA, key, orderNo, refundID, f.paidA)
		receiver := refundNotificationStartReceiver(t, receiverFixture)

		for attempt := 0; attempt < 2; attempt++ {
			queried := h.query(t, f.clientA, orderNo)
			if queried.Result != refund.ResultUnknown {
				t.Fatalf("sustained UNKNOWN query %d returned %s", attempt+1, queried.Result)
			}
		}
		if got := f.countRefundNotifications(t, refundID); got != 0 {
			t.Fatalf("sustained UNKNOWN persisted %d notification(s), want zero", got)
		}
		refundNotificationRequireIdle(t, f, h.store, refundNotificationLookup(map[string]notification.Destination{
			f.clientA: {URL: receiver.URL(), Key: []byte(key)},
		}), receiver.capture, 0, 0, refundID, "sustained UNKNOWN refund")
	})

	t.Run("explicit FAILED produces no notification", func(t *testing.T) {
		f := newRefundFixture(t)
		key := notificationNewKey(t, "refund-failed")
		chooseFailed := func(context.Context, refund.RefundOrder) (refund.Result, error) {
			return refund.ResultFailed, nil
		}
		h := newRefundNotificationHarness(t, f, refundNotificationEnabledFor(f.clientA), chooseFailed)
		orderNo := refundUniqueOrderNo(t, "R-NOTIFY-FAILED")

		submitted := h.submit(t, f.clientA, f.paidA, orderNo)
		refundID := string(submitted.Order.ID)
		if submitted.Order.Result != refund.ResultFailed {
			t.Fatalf("failed Mock result produced %s, want FAILED", submitted.Order.Result)
		}

		receiverFixture := harness.NewRefundNotificationFixture(t)
		refundNotificationPrepare(t, receiverFixture, f.clientA, key, orderNo, refundID, f.paidA)
		receiver := refundNotificationStartReceiver(t, receiverFixture)

		queried := h.query(t, f.clientA, orderNo)
		if queried.Result != refund.ResultFailed {
			t.Fatalf("confirmed FAILED query returned %s", queried.Result)
		}
		if got := f.countRefundNotifications(t, refundID); got != 0 {
			t.Fatalf("explicit FAILED persisted %d notification(s), want zero", got)
		}
		refundNotificationRequireIdle(t, f, h.store, refundNotificationLookup(map[string]notification.Destination{
			f.clientA: {URL: receiver.URL(), Key: []byte(key)},
		}), receiver.capture, 0, 0, refundID, "explicit FAILED refund")
	})

	t.Run("success before enablement is not retroactively notified", func(t *testing.T) {
		f := newRefundFixture(t)
		key := notificationNewKey(t, "refund-before-enable")
		disabled := newRefundNotificationHarness(t, f, refundNotificationEnabledFor(), nil)
		orderNo := refundUniqueOrderNo(t, "R-NOTIFY-BEFORE")
		submitted := disabled.submit(t, f.clientA, f.paidA, orderNo)
		refundID := string(submitted.Order.ID)
		if submitted.Order.Result != refund.ResultSucceeded {
			t.Fatalf("pre-enablement refund result = %s, want SUCCEEDED", submitted.Order.Result)
		}
		if got := f.countRefundNotifications(t, refundID); got != 0 {
			t.Fatalf("disabled pre-enablement refund persisted %d notification(s)", got)
		}

		enabledStore := postgres.NewRefundStore(f.pool).
			WithNotificationsEnabled(refundNotificationEnabledFor(f.clientA))
		enabledService := refund.NewService(enabledStore, mock.NewRefundChannel(f.pool, nil), disabled.life)

		ctx, cancel := context.WithTimeout(context.Background(), us1RequestBudget)
		queried, err := enabledService.Query(ctx, payment.RequestID(payment.NewUUIDv4()),
			refund.QueryInput{ClientID: f.clientA, RefundOrderNo: orderNo})
		cancel()
		if err != nil {
			t.Fatal("post-enablement refund query failed")
		}
		if queried.Order.Result != refund.ResultSucceeded || len(queried.Issues) != 0 {
			t.Fatalf("post-enablement query result = %s issues=%v", queried.Order.Result, queried.Issues)
		}
		if got := f.countRefundNotifications(t, refundID); got != 0 {
			t.Fatalf("post-enablement query backfilled %d notification(s)", got)
		}

		// The read-only already-confirmed path must not create the outbox row
		// either. This is not a new confirmation attempt.
		ctx, cancel = context.WithTimeout(context.Background(), us1RequestBudget)
		replayed, err := enabledStore.ConfirmRefund(ctx, *submitted.Order, refund.ResultSucceeded)
		cancel()
		if err != nil {
			t.Fatal("already-confirmed refund replay failed")
		}
		if replayed.Result != refund.ResultSucceeded {
			t.Fatalf("already-confirmed refund replay returned %s", replayed.Result)
		}
		if got := f.countRefundNotifications(t, refundID); got != 0 {
			t.Fatalf("already-confirmed replay backfilled %d notification(s)", got)
		}

		receiverFixture := harness.NewRefundNotificationFixture(t)
		refundNotificationPrepare(t, receiverFixture, f.clientA, key, orderNo, refundID, f.paidA)
		receiver := refundNotificationStartReceiver(t, receiverFixture)
		refundNotificationRequireIdle(t, f, enabledStore, refundNotificationLookup(map[string]notification.Destination{
			f.clientA: {URL: receiver.URL(), Key: []byte(key)},
		}), receiver.capture, 0, 0, refundID, "pre-enablement success")
	})

	t.Run("disabled client keeps refund and query unchanged", func(t *testing.T) {
		f := newRefundFixture(t)
		key := notificationNewKey(t, "refund-disabled")
		h := newRefundNotificationHarness(t, f, refundNotificationEnabledFor(f.clientA), nil)
		orderNo := refundUniqueOrderNo(t, "R-NOTIFY-DISABLED")

		submitted := h.submit(t, f.clientB, f.paidB, orderNo)
		refundID := string(submitted.Order.ID)
		if submitted.Order.Result != refund.ResultSucceeded {
			t.Fatalf("disabled-client refund result = %s, want SUCCEEDED", submitted.Order.Result)
		}

		receiverFixture := harness.NewRefundNotificationFixture(t)
		refundNotificationPrepare(t, receiverFixture, f.clientB, key, orderNo, refundID, f.paidB)
		receiver := refundNotificationStartReceiver(t, receiverFixture)

		queried := h.query(t, f.clientB, orderNo)
		if queried.Result != refund.ResultSucceeded {
			t.Fatalf("disabled-client query result = %s", queried.Result)
		}
		if got := f.countRefundNotifications(t, refundID); got != 0 {
			t.Fatalf("disabled client persisted %d notification(s), want zero", got)
		}
		refundNotificationRequireIdle(t, f, h.store, refundNotificationLookup(map[string]notification.Destination{
			f.clientA: {URL: receiver.URL(), Key: []byte(key)},
			f.clientB: {URL: receiver.URL(), Key: []byte(key)},
		}), receiver.capture, 0, 0, refundID, "disabled client refund")
	})

	t.Run("two clients reusing one refund order number stay isolated", func(t *testing.T) {
		f := newRefundFixture(t)
		keyA := notificationNewKey(t, "refund-shared-no-a")
		keyB := notificationNewKey(t, "refund-shared-no-b")
		h := newRefundNotificationHarness(t, f, refundNotificationEnabledFor(f.clientA, f.clientB), nil)
		orderNo := refundUniqueOrderNo(t, "R-NOTIFY-SHARED")

		submittedA := h.submit(t, f.clientA, f.paidA, orderNo)
		submittedB := h.submit(t, f.clientB, f.paidB, orderNo)
		refundIDA, refundIDB := string(submittedA.Order.ID), string(submittedB.Order.ID)
		if refundIDA == refundIDB {
			t.Fatal("two clients sharing a refund order number received the same Hub refund id")
		}

		fixtureA := harness.NewRefundNotificationFixture(t)
		refundNotificationPrepare(t, fixtureA, f.clientA, keyA, orderNo, refundIDA, f.paidA)
		receiverA := refundNotificationStartReceiver(t, fixtureA)
		fixtureB := harness.NewRefundNotificationFixture(t)
		refundNotificationPrepare(t, fixtureB, f.clientB, keyB, orderNo, refundIDB, f.paidB)
		receiverB := refundNotificationStartReceiver(t, fixtureB)

		refundNotificationStartWorker(t, h.store, refundNotificationLookup(map[string]notification.Destination{
			f.clientA: {URL: receiverA.URL(), Key: []byte(keyA)},
			f.clientB: {URL: receiverB.URL(), Key: []byte(keyB)},
		}))

		requestA := refundNotificationWaitRequests(t, receiverA.capture, 1,
			refundNotificationDeliveryBudget, "same-order-number client A notification")[0]
		requestB := refundNotificationWaitRequests(t, receiverB.capture, 1,
			refundNotificationDeliveryBudget, "same-order-number client B notification")[0]
		refundNotificationRequireMessage(t, requestA, notification.RefundMessage{
			NotificationID: requestA.Parsed.NotificationID,
			PaymentID:      f.paidA,
			RefundID:       refundIDA,
			RefundOrderNo:  orderNo,
			EventType:      refundNotificationEventType,
			Result:         "SUCCEEDED",
		})
		refundNotificationRequireMessage(t, requestB, notification.RefundMessage{
			NotificationID: requestB.Parsed.NotificationID,
			PaymentID:      f.paidB,
			RefundID:       refundIDB,
			RefundOrderNo:  orderNo,
			EventType:      refundNotificationEventType,
			Result:         "SUCCEEDED",
		})

		if requestA.Parsed.NotificationID == requestB.Parsed.NotificationID ||
			requestA.Parsed.RefundID == requestB.Parsed.RefundID ||
			requestA.Parsed.PaymentID == requestB.Parsed.PaymentID {
			t.Fatal("same-order-number notifications share an identity field")
		}
		if receiverA.capture.count() != 1 || receiverB.capture.count() != 1 {
			t.Fatalf("same-order-number delivery crossed receivers: A=%d B=%d",
				receiverA.capture.count(), receiverB.capture.count())
		}

		stateA := refundNotificationWaitConfirmed(t, f, refundIDA, refundNotificationDeliveryBudget,
			"same-order-number client A confirmation")
		stateB := refundNotificationWaitConfirmed(t, f, refundIDB, refundNotificationDeliveryBudget,
			"same-order-number client B confirmation")
		if stateA.client != f.clientA || stateA.paymentID != f.paidA ||
			stateB.client != f.clientB || stateB.paymentID != f.paidB {
			t.Fatal("same-order-number persisted notifications crossed clients")
		}
		if effect := refundNotificationEffectCount(t, fixtureA, f.clientA, requestA.Parsed.NotificationID); effect != 1 {
			t.Fatalf("same-order-number client A effects = %d", effect)
		}
		if effect := refundNotificationEffectCount(t, fixtureB, f.clientB, requestB.Parsed.NotificationID); effect != 1 {
			t.Fatalf("same-order-number client B effects = %d", effect)
		}

		queriedA := h.query(t, f.clientA, orderNo)
		queriedB := h.query(t, f.clientB, orderNo)
		if string(queriedA.PaymentOrderID) != f.paidA || string(queriedB.PaymentOrderID) != f.paidB {
			t.Fatal("same-order-number refund queries crossed clients")
		}
	})

	t.Run("independent destinations receive only their own notification", func(t *testing.T) {
		f := newRefundFixture(t)
		keyA := notificationNewKey(t, "refund-destination-a")
		keyB := notificationNewKey(t, "refund-destination-b")
		h := newRefundNotificationHarness(t, f, refundNotificationEnabledFor(f.clientA, f.clientB), nil)
		orderA := refundUniqueOrderNo(t, "R-NOTIFY-DEST-A")
		orderB := refundUniqueOrderNo(t, "R-NOTIFY-DEST-B")

		submittedA := h.submit(t, f.clientA, f.paidA, orderA)
		submittedB := h.submit(t, f.clientB, f.paidB, orderB)

		fixtureA := harness.NewRefundNotificationFixture(t)
		refundNotificationPrepare(t, fixtureA, f.clientA, keyA, orderA, string(submittedA.Order.ID), f.paidA)
		receiverA := refundNotificationStartReceiver(t, fixtureA)
		fixtureB := harness.NewRefundNotificationFixture(t)
		refundNotificationPrepare(t, fixtureB, f.clientB, keyB, orderB, string(submittedB.Order.ID), f.paidB)
		receiverB := refundNotificationStartReceiver(t, fixtureB)
		if receiverA.URL() == receiverB.URL() {
			t.Fatal("independent destination scenario reused one receiver address")
		}

		refundNotificationStartWorker(t, h.store, refundNotificationLookup(map[string]notification.Destination{
			f.clientA: {URL: receiverA.URL(), Key: []byte(keyA)},
			f.clientB: {URL: receiverB.URL(), Key: []byte(keyB)},
		}))

		requestA := refundNotificationWaitRequests(t, receiverA.capture, 1,
			refundNotificationDeliveryBudget, "independent destination A notification")[0]
		requestB := refundNotificationWaitRequests(t, receiverB.capture, 1,
			refundNotificationDeliveryBudget, "independent destination B notification")[0]
		refundNotificationRequireMessage(t, requestA, notification.RefundMessage{
			NotificationID: requestA.Parsed.NotificationID,
			PaymentID:      f.paidA,
			RefundID:       string(submittedA.Order.ID),
			RefundOrderNo:  orderA,
			EventType:      refundNotificationEventType,
			Result:         "SUCCEEDED",
		})
		refundNotificationRequireMessage(t, requestB, notification.RefundMessage{
			NotificationID: requestB.Parsed.NotificationID,
			PaymentID:      f.paidB,
			RefundID:       string(submittedB.Order.ID),
			RefundOrderNo:  orderB,
			EventType:      refundNotificationEventType,
			Result:         "SUCCEEDED",
		})
		if receiverA.capture.count() != 1 || receiverB.capture.count() != 1 {
			t.Fatalf("independent destination routing crossed: A=%d B=%d",
				receiverA.capture.count(), receiverB.capture.count())
		}
		if effect := refundNotificationEffectCount(t, fixtureA, f.clientA, requestA.Parsed.NotificationID); effect != 1 {
			t.Fatalf("independent destination A effects = %d", effect)
		}
		if effect := refundNotificationEffectCount(t, fixtureB, f.clientB, requestB.Parsed.NotificationID); effect != 1 {
			t.Fatalf("independent destination B effects = %d", effect)
		}
	})

	t.Run("shared destination accepts both clients with their own keys", func(t *testing.T) {
		f := newRefundFixture(t)
		keyA := notificationNewKey(t, "refund-shared-address-a")
		keyB := notificationNewKey(t, "refund-shared-address-b")
		h := newRefundNotificationHarness(t, f, refundNotificationEnabledFor(f.clientA, f.clientB), nil)
		orderA := refundUniqueOrderNo(t, "R-NOTIFY-SHARED-A")
		orderB := refundUniqueOrderNo(t, "R-NOTIFY-SHARED-B")

		submittedA := h.submit(t, f.clientA, f.paidA, orderA)
		submittedB := h.submit(t, f.clientB, f.paidB, orderB)

		sharedFixture := harness.NewRefundNotificationFixture(t)
		refundNotificationPrepare(t, sharedFixture, f.clientA, keyA, orderA, string(submittedA.Order.ID), f.paidA)
		refundNotificationPrepare(t, sharedFixture, f.clientB, keyB, orderB, string(submittedB.Order.ID), f.paidB)
		receiver := refundNotificationStartReceiver(t, sharedFixture)

		refundNotificationStartWorker(t, h.store, refundNotificationLookup(map[string]notification.Destination{
			f.clientA: {URL: receiver.URL(), Key: []byte(keyA)},
			f.clientB: {URL: receiver.URL(), Key: []byte(keyB)},
		}))

		requests := refundNotificationWaitRequests(t, receiver.capture, 2,
			refundNotificationDeliveryBudget, "shared destination notifications")
		byRefund := make(map[string]refundNotificationCaptureRequest, 2)
		for _, request := range requests {
			byRefund[request.Parsed.RefundID] = request
		}
		requestA, okA := byRefund[string(submittedA.Order.ID)]
		requestB, okB := byRefund[string(submittedB.Order.ID)]
		if !okA || !okB {
			t.Fatal("shared destination did not receive both refund notifications")
		}
		refundNotificationRequireMessage(t, requestA, notification.RefundMessage{
			NotificationID: requestA.Parsed.NotificationID,
			PaymentID:      f.paidA,
			RefundID:       string(submittedA.Order.ID),
			RefundOrderNo:  orderA,
			EventType:      refundNotificationEventType,
			Result:         "SUCCEEDED",
		})
		refundNotificationRequireMessage(t, requestB, notification.RefundMessage{
			NotificationID: requestB.Parsed.NotificationID,
			PaymentID:      f.paidB,
			RefundID:       string(submittedB.Order.ID),
			RefundOrderNo:  orderB,
			EventType:      refundNotificationEventType,
			Result:         "SUCCEEDED",
		})
		refundNotificationWaitEffect(t, sharedFixture, f.clientA, requestA.Parsed.NotificationID, 1,
			refundNotificationDeliveryBudget, "shared destination client A effect")
		refundNotificationWaitEffect(t, sharedFixture, f.clientB, requestB.Parsed.NotificationID, 1,
			refundNotificationDeliveryBudget, "shared destination client B effect")
		refundNotificationWaitConfirmed(t, f, string(submittedA.Order.ID), refundNotificationDeliveryBudget,
			"shared destination client A confirmation")
		refundNotificationWaitConfirmed(t, f, string(submittedB.Order.ID), refundNotificationDeliveryBudget,
			"shared destination client B confirmation")
	})

	t.Run("valid own signature with the wrong original payment is rejected without occupying the id", func(t *testing.T) {
		f := newRefundFixture(t)
		key := notificationNewKey(t, "refund-wrong-payment")
		disabled := newRefundNotificationHarness(t, f, refundNotificationEnabledFor(), nil)
		orderNo := refundUniqueOrderNo(t, "R-NOTIFY-MISMATCH")
		submitted := disabled.submit(t, f.clientA, f.paidA, orderNo)
		refundID := string(submitted.Order.ID)
		if submitted.Order.Result != refund.ResultSucceeded {
			t.Fatalf("mismatch fixture refund result = %s", submitted.Order.Result)
		}

		receiverFixture := harness.NewRefundNotificationFixture(t)
		refundNotificationPrepare(t, receiverFixture, f.clientA, key, orderNo, refundID, f.paidA)
		receiver := refundNotificationStartReceiver(t, receiverFixture)

		notificationID := payment.NewUUIDv4()
		wrongPayment := f.seedPayment(t, f.clientA, 777, payment.ResultSucceeded)
		wrongBody, err := json.Marshal(notification.RefundMessage{
			NotificationID: notificationID,
			PaymentID:      wrongPayment,
			RefundID:       refundID,
			RefundOrderNo:  orderNo,
			EventType:      refundNotificationEventType,
			Result:         "SUCCEEDED",
		})
		if err != nil {
			t.Fatal("wrong-payment refund notification encoding failed")
		}
		ctx, cancel := context.WithTimeout(context.Background(), us1RequestBudget)
		wrongResponse, _, err := refundNotificationPostRaw(ctx, receiver.URL(), wrongBody, []byte(key))
		cancel()
		if err != nil {
			t.Fatal("wrong-payment refund notification request failed")
		}
		if wrongResponse.StatusCode == http.StatusOK {
			t.Fatal("wrong-payment refund notification was acknowledged")
		}
		if effect := refundNotificationEffectCount(t, receiverFixture, f.clientA, notificationID); effect != 0 {
			t.Fatalf("wrong-payment notification produced %d Mock effect(s), want zero", effect)
		}

		correctBody, err := json.Marshal(notification.RefundMessage{
			NotificationID: notificationID,
			PaymentID:      f.paidA,
			RefundID:       refundID,
			RefundOrderNo:  orderNo,
			EventType:      refundNotificationEventType,
			Result:         "SUCCEEDED",
		})
		if err != nil {
			t.Fatal("corrected refund notification encoding failed")
		}
		ctx, cancel = context.WithTimeout(context.Background(), us1RequestBudget)
		correctResponse, ackBody, err := refundNotificationPostRaw(ctx, receiver.URL(), correctBody, []byte(key))
		cancel()
		if err != nil {
			t.Fatal("corrected refund notification request failed")
		}
		if correctResponse.StatusCode != http.StatusOK {
			t.Fatalf("corrected refund notification status = %d, want 200", correctResponse.StatusCode)
		}
		if mediaType := correctResponse.Header.Get("Content-Type"); !strings.HasPrefix(mediaType, "application/json") {
			t.Fatalf("corrected refund notification ack content type = %q", mediaType)
		}
		var ack struct {
			NotificationID string `json:"notification_id"`
		}
		if err := json.Unmarshal(ackBody, &ack); err != nil {
			t.Fatal("corrected refund notification ack is not JSON")
		}
		if ack.NotificationID != notificationID {
			t.Fatal("corrected refund notification ack did not echo the original id")
		}
		if effect := refundNotificationEffectCount(t, receiverFixture, f.clientA, notificationID); effect != 1 {
			t.Fatalf("corrected notification Mock effects = %d, want 1", effect)
		}
	})

	t.Run("production app wiring", func(t *testing.T) {
		t.Run("refund only delivers six fields and leaves payment notifications disabled", func(t *testing.T) {
			testRefundNotificationProductionRefundOnly(t)
		})
		t.Run("co-located payment and refund destinations keep both contracts", func(t *testing.T) {
			testRefundNotificationProductionCoLocated(t)
		})
		t.Run("payment-only configuration sends the legacy payment body and forms no refund notification", func(t *testing.T) {
			testRefundNotificationProductionPaymentOnly(t)
		})
		t.Run("separate destinations receive only their own notification category", func(t *testing.T) {
			testRefundNotificationProductionSeparateDestinations(t)
		})
		t.Run("blocked refund receipt does not block refunds, queries, or payment confirmation", func(t *testing.T) {
			testRefundNotificationProductionBlockedReceipt(t)
		})
	})
}

// testRefundNotificationProductionRefundOnly starts the real application in
// process with only the refund destination enabled. The refund is an
// independently prepared UNKNOWN row with an independent Mock fact; the
// ordinary HTTP refund query is the first reliable success confirmation.
// Payment notifications stay disabled and must not be formed for a payment
// confirmed by the same application.
func testRefundNotificationProductionRefundOnly(t *testing.T) {
	t.Helper()
	f := newRefundFixture(t)
	key := notificationNewKey(t, "t021-refund-only")

	refundOrderNo := refundUniqueOrderNo(t, "R-T021-REFUND-ONLY")
	refundID := f.seedRefundWithMockFact(t, f.clientA, f.paidA, refundOrderNo, refund.ResultSucceeded)
	receiverFixture := harness.NewRefundNotificationFixture(t)
	refundNotificationPrepare(t, receiverFixture, f.clientA, key, refundOrderNo, refundID, f.paidA)
	receiver := refundNotificationStartReceiver(t, receiverFixture)

	paymentOrderNo := us1UniqueBusinessOrderNo(t)
	const paymentAmount int64 = 150
	paymentID := notificationSeedUnknownOrder(t, f.pool, f.clientA, paymentOrderNo, paymentAmount)
	notificationSeedMock(t, f.pool, payment.NewUUIDv4(), paymentID, paymentAmount, payment.ResultSucceeded)

	subject := refundNotificationStartInProcessApp(t, f.dsn, f.clientA,
		[]string{refundNotificationDestinationsEnvName + "=" +
			refundNotificationDestinationValue(t, f.clientA, receiver.URL(), key)})
	addr := subject.addr
	if got := f.countRefundNotifications(t, refundID); got != 0 {
		t.Fatalf("refund-only app formed %d notification(s) before the original query", got)
	}

	// The app confirms a real payment through its ordinary query path. With
	// payment notifications disabled, it must not persist a payment row.
	ctx, cancel := refundRequestContext()
	paymentResponse, paymentBody, err := us1GetByBusinessOrderNo(ctx, addr, us1APIKey, paymentOrderNo)
	cancel()
	if err != nil {
		t.Fatal("T021 refund-only payment query failed")
	}
	us1RequirePaymentResponse(t, paymentResponse, paymentBody, http.StatusOK,
		paymentID, paymentOrderNo, paymentAmount, "CNY", payment.ResultSucceeded)
	if got := notificationCount(t, f.pool, paymentID); got != 0 {
		t.Fatalf("refund-only app persisted %d payment notification(s), want zero", got)
	}

	ctx, cancel = refundRequestContext()
	refundResponse, refundBody, err := refundGet(ctx, addr, us1APIKey, refundOrderNo)
	cancel()
	if err != nil {
		t.Fatal("T021 refund-only refund query failed")
	}
	queried := refundRequireResponse(t, refundResponse, refundBody, http.StatusOK,
		refundID, f.paidA, refundOrderNo, 100, "CNY", refund.ResultSucceeded)

	request := refundNotificationWaitRequests(t, receiver.capture, 1,
		refundNotificationDeliveryBudget, "T021 refund-only delivery")[0]
	want := notification.RefundMessage{
		NotificationID: request.Parsed.NotificationID,
		PaymentID:      f.paidA,
		RefundID:       refundID,
		RefundOrderNo:  refundOrderNo,
		EventType:      refundNotificationEventType,
		Result:         "SUCCEEDED",
	}
	refundNotificationRequireMessage(t, request, want)
	state := refundNotificationWaitConfirmed(t, f, refundID, refundNotificationDeliveryBudget,
		"T021 refund-only confirmation")
	if state.id != want.NotificationID || state.client != f.clientA ||
		state.paymentID != f.paidA || state.orderNo != refundOrderNo || state.result != "SUCCEEDED" {
		t.Fatal("refund-only persisted notification identity mismatch")
	}
	if state.attemptCount != 1 || state.nextAttemptAt != nil {
		t.Fatalf("refund-only attempts = %d, want one finished attempt", state.attemptCount)
	}
	if effect := refundNotificationEffectCount(t, receiverFixture, f.clientA, want.NotificationID); effect != 1 {
		t.Fatalf("refund-only receiver effects = %d, want 1", effect)
	}
	if got := receiver.capture.count(); got != 1 {
		t.Fatalf("refund-only requests = %d, want exactly one", got)
	}
	if queried.PaymentID != want.PaymentID ||
		queried.RefundOrderNo != want.RefundOrderNo ||
		queried.Result != string(refund.ResultSucceeded) {
		t.Fatal("refund-only HTTP query and delivered notification disagree")
	}
	if got := notificationCount(t, f.pool, f.paidA); got != 0 {
		t.Fatalf("refund success formed %d payment notification(s), want zero", got)
	}
	refundNotificationStopInProcessApp(t, subject)
	t.Logf("refund-only in-process production path: attempts=%d effects=1 payment_notifications=0",
		state.attemptCount)
}

// testRefundNotificationProductionCoLocated starts the real in-process
// application with payment and refund destinations at the same explicit URL
// and key. Both messages are prepared independently and confirmed through
// their ordinary HTTP query paths. The shared receiver must accept the old
// four-field payment body and the new six-field refund body without mixing
// their effects.
func testRefundNotificationProductionCoLocated(t *testing.T) {
	t.Helper()
	f := newRefundFixture(t)
	key := notificationNewKey(t, "t021-co-located")

	refundOrderNo := refundUniqueOrderNo(t, "R-T021-CO-LOCATED")
	refundID := f.seedRefundWithMockFact(t, f.clientA, f.paidA, refundOrderNo, refund.ResultSucceeded)
	refundFixture := harness.NewRefundNotificationFixture(t)
	refundNotificationPrepare(t, refundFixture, f.clientA, key, refundOrderNo, refundID, f.paidA)

	paymentOrderNo := us1UniqueBusinessOrderNo(t)
	const paymentAmount int64 = 250
	paymentID := notificationSeedUnknownOrder(t, f.pool, f.clientA, paymentOrderNo, paymentAmount)
	notificationSeedMock(t, f.pool, payment.NewUUIDv4(), paymentID, paymentAmount, payment.ResultSucceeded)
	paymentFixture := harness.NewNotificationFixture(t)
	ctx, cancel := refundRequestContext()
	if err := paymentFixture.BindOrder(ctx, f.clientA, paymentOrderNo, paymentID); err != nil {
		cancel()
		t.Fatal("co-located payment receiver binding failed")
	}
	cancel()

	receiver := refundNotificationStartCoLocatedReceiver(t, refundFixture,
		paymentFixture.Receiver(f.clientA, []byte(key)))
	destination := refundNotificationDestinationValue(t, f.clientA, receiver.URL(), key)
	subject := refundNotificationStartInProcessApp(t, f.dsn, f.clientA,
		[]string{
			notificationDestinationsEnvName + "=" + destination,
			refundNotificationDestinationsEnvName + "=" + destination,
		})
	addr := subject.addr
	if got := f.countRefundNotifications(t, refundID); got != 0 {
		t.Fatalf("co-located app formed %d refund notification(s) before the original query", got)
	}
	if got := notificationCount(t, f.pool, paymentID); got != 0 {
		t.Fatalf("co-located app formed %d payment notification(s) before the original query", got)
	}

	ctx, cancel = refundRequestContext()
	paymentResponse, paymentBody, err := us1GetByBusinessOrderNo(ctx, addr, us1APIKey, paymentOrderNo)
	cancel()
	if err != nil {
		t.Fatal("co-located payment query failed")
	}
	us1RequirePaymentResponse(t, paymentResponse, paymentBody, http.StatusOK,
		paymentID, paymentOrderNo, paymentAmount, "CNY", payment.ResultSucceeded)

	ctx, cancel = refundRequestContext()
	refundResponse, refundBody, err := refundGet(ctx, addr, us1APIKey, refundOrderNo)
	cancel()
	if err != nil {
		t.Fatal("co-located refund query failed")
	}
	refundRequireResponse(t, refundResponse, refundBody, http.StatusOK,
		refundID, f.paidA, refundOrderNo, 100, "CNY", refund.ResultSucceeded)

	requests := refundNotificationWaitRequests(t, receiver.capture, 2,
		refundNotificationDeliveryBudget, "co-located payment and refund notifications")
	var paymentRequest, refundRequest *refundNotificationCaptureRequest
	for index := range requests {
		request := requests[index]
		switch len(request.Fields) {
		case 4:
			if paymentRequest != nil {
				t.Fatal("co-located destination received more than one legacy payment body")
			}
			paymentRequest = &requests[index]
		case 6:
			if refundRequest != nil {
				t.Fatal("co-located destination received more than one refund body")
			}
			refundRequest = &requests[index]
		default:
			t.Fatalf("co-located request has %d fields, want either 4 or 6", len(request.Fields))
		}
	}
	if paymentRequest == nil || refundRequest == nil {
		t.Fatal("co-located destination did not receive both notification contracts")
	}

	wantPayment := notification.Message{
		NotificationID:  paymentRequest.Parsed.NotificationID,
		PaymentID:       paymentID,
		BusinessOrderNo: paymentOrderNo,
		Result:          string(payment.ResultSucceeded),
	}
	refundNotificationRequireLegacyPaymentMessage(t, *paymentRequest, wantPayment)
	wantRefund := notification.RefundMessage{
		NotificationID: refundRequest.Parsed.NotificationID,
		PaymentID:      f.paidA,
		RefundID:       refundID,
		RefundOrderNo:  refundOrderNo,
		EventType:      refundNotificationEventType,
		Result:         "SUCCEEDED",
	}
	refundNotificationRequireMessage(t, *refundRequest, wantRefund)

	paymentState := notificationWaitConfirmed(t, f.pool, paymentID)
	if paymentState.NotificationID != wantPayment.NotificationID ||
		paymentState.AttemptCount != 1 || paymentState.NextAttemptAt.Valid {
		t.Fatal("co-located payment notification did not persist one confirmed attempt")
	}
	refundState := refundNotificationWaitConfirmed(t, f, refundID, refundNotificationDeliveryBudget,
		"co-located refund confirmation")
	if refundState.id != wantRefund.NotificationID ||
		refundState.client != f.clientA || refundState.paymentID != f.paidA ||
		refundState.orderNo != refundOrderNo || refundState.result != "SUCCEEDED" ||
		refundState.attemptCount != 1 {
		t.Fatal("co-located refund notification did not persist one confirmed attempt")
	}

	if effect := notificationEffectCount(t, paymentFixture, f.clientA, wantPayment.NotificationID); effect != 1 {
		t.Fatalf("co-located payment effects = %d, want 1", effect)
	}
	if effect := refundNotificationEffectCount(t, refundFixture, f.clientA, wantRefund.NotificationID); effect != 1 {
		t.Fatalf("co-located refund effects = %d, want 1", effect)
	}
	if effect := refundNotificationEffectCount(t, refundFixture, f.clientA, wantPayment.NotificationID); effect != 0 {
		t.Fatalf("co-located payment body formed %d refund effect(s), want zero", effect)
	}
	if effect := notificationEffectCount(t, paymentFixture, f.clientA, wantRefund.NotificationID); effect != 0 {
		t.Fatalf("co-located refund body formed %d payment effect(s), want zero", effect)
	}
	if got := receiver.capture.count(); got != 2 {
		t.Fatalf("co-located requests = %d, want exactly two", got)
	}
	if got := notificationCount(t, f.pool, paymentID); got != 1 {
		t.Fatalf("co-located payment notification rows = %d, want 1", got)
	}
	if got := f.countRefundNotifications(t, refundID); got != 1 {
		t.Fatalf("co-located refund notification rows = %d, want 1", got)
	}
	if got := notificationCount(t, f.pool, f.paidA); got != 0 {
		t.Fatalf("co-located refund formed %d payment notification(s)", got)
	}
	refundNotificationStopInProcessApp(t, subject)
	t.Logf("co-located in-process production path: payment_attempts=%d refund_attempts=%d requests=2 effects=1/1",
		paymentState.AttemptCount, refundState.attemptCount)
}

// testRefundNotificationProductionPaymentOnly starts the real application in
// process with only the payment destination configured for the client. Both
// the payment and the refund are independently prepared and confirmed through
// the ordinary HTTP query paths. The refund succeeds, but because no refund
// destination is configured it must not form an outbox row. The payment
// notification keeps the legacy four-field contract.
func testRefundNotificationProductionPaymentOnly(t *testing.T) {
	t.Helper()
	f := newRefundFixture(t)
	key := notificationNewKey(t, "t025-payment-only")

	refundOrderNo := refundUniqueOrderNo(t, "R-T025-PAYMENT-ONLY")
	refundID := f.seedRefundWithMockFact(t, f.clientA, f.paidA, refundOrderNo, refund.ResultSucceeded)

	paymentOrderNo := us1UniqueBusinessOrderNo(t)
	const paymentAmount int64 = 150
	paymentID := notificationSeedUnknownOrder(t, f.pool, f.clientA, paymentOrderNo, paymentAmount)
	notificationSeedMock(t, f.pool, payment.NewUUIDv4(), paymentID, paymentAmount, payment.ResultSucceeded)
	paymentFixture := harness.NewNotificationFixture(t)
	ctx, cancel := refundRequestContext()
	if err := paymentFixture.BindOrder(ctx, f.clientA, paymentOrderNo, paymentID); err != nil {
		cancel()
		t.Fatal("payment-only receiver order binding failed")
	}
	cancel()
	paymentReceiver := refundNotificationStartPaymentReceiver(t, paymentFixture, f.clientA, key)

	// Only the payment destination is present. The refund destination value is
	// deliberately absent, so the regular app must not start refund delivery.
	subject := refundNotificationStartInProcessApp(t, f.dsn, f.clientA,
		[]string{notificationDestinationsEnvName + "=" +
			refundNotificationDestinationValue(t, f.clientA, paymentReceiver.URL(), key)})
	addr := subject.addr
	if got := f.countRefundNotifications(t, refundID); got != 0 {
		t.Fatalf("payment-only app formed %d refund notification(s) before the refund query", got)
	}
	if got := notificationCount(t, f.pool, paymentID); got != 0 {
		t.Fatalf("payment-only app formed %d payment notification(s) before the payment query", got)
	}

	ctx, cancel = refundRequestContext()
	paymentResponse, paymentBody, err := us1GetByBusinessOrderNo(ctx, addr, us1APIKey, paymentOrderNo)
	cancel()
	if err != nil {
		t.Fatal("payment-only payment query failed")
	}
	us1RequirePaymentResponse(t, paymentResponse, paymentBody, http.StatusOK,
		paymentID, paymentOrderNo, paymentAmount, "CNY", payment.ResultSucceeded)

	ctx, cancel = refundRequestContext()
	refundResponse, refundBody, err := refundGet(ctx, addr, us1APIKey, refundOrderNo)
	cancel()
	if err != nil {
		t.Fatal("payment-only refund query failed")
	}
	queried := refundRequireResponse(t, refundResponse, refundBody, http.StatusOK,
		refundID, f.paidA, refundOrderNo, 100, "CNY", refund.ResultSucceeded)
	if got := f.countRefundNotifications(t, refundID); got != 0 {
		t.Fatalf("payment-only refund query formed %d notification(s), want zero", got)
	}

	request := refundNotificationWaitRequests(t, paymentReceiver.capture, 1,
		refundNotificationDeliveryBudget, "payment-only legacy payment notification")[0]
	wantPayment := notification.Message{
		NotificationID:  request.Parsed.NotificationID,
		PaymentID:       paymentID,
		BusinessOrderNo: paymentOrderNo,
		Result:          string(payment.ResultSucceeded),
	}
	if wantPayment.NotificationID == "" {
		t.Fatal("payment-only legacy notification lacks a notification id")
	}
	refundNotificationRequireLegacyPaymentMessage(t, request, wantPayment)
	paymentState := notificationWaitConfirmed(t, f.pool, paymentID)
	if paymentState.NotificationID != wantPayment.NotificationID ||
		paymentState.ClientID != f.clientA ||
		paymentState.BusinessOrderNo != paymentOrderNo ||
		paymentState.Result != string(payment.ResultSucceeded) ||
		paymentState.AttemptCount != 1 || paymentState.NextAttemptAt.Valid {
		t.Fatal("payment-only legacy notification did not persist one confirmed attempt")
	}
	if effect := notificationEffectCount(t, paymentFixture, f.clientA, wantPayment.NotificationID); effect != 1 {
		t.Fatalf("payment-only legacy notification effects = %d, want 1", effect)
	}

	// Stop the regular app before asserting the absence of refund delivery.
	// The durable refund success and the zero outbox rows are the provable
	// state; no fixed quiet window is used.
	refundNotificationStopInProcessApp(t, subject)

	if got := paymentReceiver.capture.count(); got != 1 {
		t.Fatalf("payment-only network requests after shutdown = %d, want exactly one", got)
	}
	if got := notificationCount(t, f.pool, paymentID); got != 1 {
		t.Fatalf("payment-only payment notification rows after shutdown = %d, want 1", got)
	}
	if got := f.countRefundNotifications(t, refundID); got != 0 {
		t.Fatalf("payment-only refund notification rows after shutdown = %d, want zero", got)
	}
	persisted, found := f.readRefund(t, refundID)
	if !found || persisted.result != string(refund.ResultSucceeded) || persisted.confirmedAt == nil {
		t.Fatal("payment-only refund is not durably SUCCEEDED after shutdown")
	}
	if queried.PaymentID != f.paidA || queried.RefundOrderNo != refundOrderNo ||
		queried.Result != string(refund.ResultSucceeded) {
		t.Fatal("payment-only refund query and persisted refund disagree")
	}
	if got := notificationCount(t, f.pool, f.paidA); got != 0 {
		t.Fatalf("payment-only refund success formed %d payment notification(s), want zero", got)
	}
	t.Logf("payment-only in-process production path: payment_attempts=%d requests=1 refund_notifications=0",
		paymentState.AttemptCount)
}

// testRefundNotificationProductionSeparateDestinations starts the real
// application in process with payment and refund destinations on different
// endpoints for the same client. Each notification is independently prepared
// and confirmed through the ordinary HTTP query path. The payment endpoint
// must receive only the legacy four-field body and the refund endpoint only
// the six-field refund body, each exactly once with its own effect.
func testRefundNotificationProductionSeparateDestinations(t *testing.T) {
	t.Helper()
	f := newRefundFixture(t)
	key := notificationNewKey(t, "t025-separate-destinations")

	refundOrderNo := refundUniqueOrderNo(t, "R-T025-SEPARATE")
	refundID := f.seedRefundWithMockFact(t, f.clientA, f.paidA, refundOrderNo, refund.ResultSucceeded)
	refundFixture := harness.NewRefundNotificationFixture(t)
	refundNotificationPrepare(t, refundFixture, f.clientA, key, refundOrderNo, refundID, f.paidA)
	refundReceiver := refundNotificationStartReceiver(t, refundFixture)

	paymentOrderNo := us1UniqueBusinessOrderNo(t)
	const paymentAmount int64 = 250
	paymentID := notificationSeedUnknownOrder(t, f.pool, f.clientA, paymentOrderNo, paymentAmount)
	notificationSeedMock(t, f.pool, payment.NewUUIDv4(), paymentID, paymentAmount, payment.ResultSucceeded)
	paymentFixture := harness.NewNotificationFixture(t)
	ctx, cancel := refundRequestContext()
	if err := paymentFixture.BindOrder(ctx, f.clientA, paymentOrderNo, paymentID); err != nil {
		cancel()
		t.Fatal("separate destination payment receiver binding failed")
	}
	cancel()
	paymentReceiver := refundNotificationStartPaymentReceiver(t, paymentFixture, f.clientA, key)
	if paymentReceiver.URL() == refundReceiver.URL() {
		t.Fatal("separate destination scenario reused one receiver address")
	}

	subject := refundNotificationStartInProcessApp(t, f.dsn, f.clientA,
		[]string{
			notificationDestinationsEnvName + "=" +
				refundNotificationDestinationValue(t, f.clientA, paymentReceiver.URL(), key),
			refundNotificationDestinationsEnvName + "=" +
				refundNotificationDestinationValue(t, f.clientA, refundReceiver.URL(), key),
		})
	addr := subject.addr
	if got := f.countRefundNotifications(t, refundID); got != 0 {
		t.Fatalf("separate destination app formed %d refund notification(s) before queries", got)
	}
	if got := notificationCount(t, f.pool, paymentID); got != 0 {
		t.Fatalf("separate destination app formed %d payment notification(s) before queries", got)
	}

	ctx, cancel = refundRequestContext()
	paymentResponse, paymentBody, err := us1GetByBusinessOrderNo(ctx, addr, us1APIKey, paymentOrderNo)
	cancel()
	if err != nil {
		t.Fatal("separate destination payment query failed")
	}
	us1RequirePaymentResponse(t, paymentResponse, paymentBody, http.StatusOK,
		paymentID, paymentOrderNo, paymentAmount, "CNY", payment.ResultSucceeded)

	ctx, cancel = refundRequestContext()
	refundResponse, refundBody, err := refundGet(ctx, addr, us1APIKey, refundOrderNo)
	cancel()
	if err != nil {
		t.Fatal("separate destination refund query failed")
	}
	refundRequireResponse(t, refundResponse, refundBody, http.StatusOK,
		refundID, f.paidA, refundOrderNo, 100, "CNY", refund.ResultSucceeded)

	paymentRequest := refundNotificationWaitRequests(t, paymentReceiver.capture, 1,
		refundNotificationDeliveryBudget, "separate destination payment notification")[0]
	refundRequest := refundNotificationWaitRequests(t, refundReceiver.capture, 1,
		refundNotificationDeliveryBudget, "separate destination refund notification")[0]

	wantPayment := notification.Message{
		NotificationID:  paymentRequest.Parsed.NotificationID,
		PaymentID:       paymentID,
		BusinessOrderNo: paymentOrderNo,
		Result:          string(payment.ResultSucceeded),
	}
	if wantPayment.NotificationID == "" {
		t.Fatal("separate destination payment notification lacks an id")
	}
	refundNotificationRequireLegacyPaymentMessage(t, paymentRequest, wantPayment)
	wantRefund := notification.RefundMessage{
		NotificationID: refundRequest.Parsed.NotificationID,
		PaymentID:      f.paidA,
		RefundID:       refundID,
		RefundOrderNo:  refundOrderNo,
		EventType:      refundNotificationEventType,
		Result:         "SUCCEEDED",
	}
	if wantRefund.NotificationID == "" {
		t.Fatal("separate destination refund notification lacks an id")
	}
	refundNotificationRequireMessage(t, refundRequest, wantRefund)

	paymentState := notificationWaitConfirmed(t, f.pool, paymentID)
	if paymentState.NotificationID != wantPayment.NotificationID ||
		paymentState.ClientID != f.clientA ||
		paymentState.BusinessOrderNo != paymentOrderNo ||
		paymentState.Result != string(payment.ResultSucceeded) ||
		paymentState.AttemptCount != 1 || paymentState.NextAttemptAt.Valid {
		t.Fatal("separate destination payment notification did not persist one confirmed attempt")
	}
	refundState := refundNotificationWaitConfirmed(t, f, refundID, refundNotificationDeliveryBudget,
		"separate destination refund confirmation")
	if refundState.id != wantRefund.NotificationID ||
		refundState.client != f.clientA || refundState.paymentID != f.paidA ||
		refundState.orderNo != refundOrderNo || refundState.result != "SUCCEEDED" ||
		refundState.attemptCount != 1 || refundState.nextAttemptAt != nil {
		t.Fatal("separate destination refund notification did not persist one confirmed attempt")
	}

	if effect := notificationEffectCount(t, paymentFixture, f.clientA, wantPayment.NotificationID); effect != 1 {
		t.Fatalf("separate destination payment effects = %d, want 1", effect)
	}
	if effect := refundNotificationEffectCount(t, refundFixture, f.clientA, wantRefund.NotificationID); effect != 1 {
		t.Fatalf("separate destination refund effects = %d, want 1", effect)
	}
	if effect := refundNotificationEffectCount(t, refundFixture, f.clientA, wantPayment.NotificationID); effect != 0 {
		t.Fatalf("payment body reached the refund receiver %d time(s), want zero", effect)
	}
	if effect := notificationEffectCount(t, paymentFixture, f.clientA, wantRefund.NotificationID); effect != 0 {
		t.Fatalf("refund body reached the payment receiver %d time(s), want zero", effect)
	}
	if got := notificationCount(t, f.pool, paymentID); got != 1 {
		t.Fatalf("separate destination payment rows = %d, want 1", got)
	}
	if got := f.countRefundNotifications(t, refundID); got != 1 {
		t.Fatalf("separate destination refund rows = %d, want 1", got)
	}
	if got := notificationCount(t, f.pool, f.paidA); got != 0 {
		t.Fatalf("separate destination refund success formed %d payment notification(s), want zero", got)
	}

	// Both deliveries are durably confirmed, so stopping the application can
	// no longer produce a new attempt. Exact network counts are read after
	// shutdown; no fixed quiet window is used.
	refundNotificationStopInProcessApp(t, subject)

	if got := paymentReceiver.capture.count(); got != 1 {
		t.Fatalf("separate destination payment requests after shutdown = %d, want exactly one", got)
	}
	if got := refundReceiver.capture.count(); got != 1 {
		t.Fatalf("separate destination refund requests after shutdown = %d, want exactly one", got)
	}
	if got := notificationCount(t, f.pool, paymentID); got != 1 {
		t.Fatalf("separate destination payment rows after shutdown = %d, want 1", got)
	}
	if got := f.countRefundNotifications(t, refundID); got != 1 {
		t.Fatalf("separate destination refund rows after shutdown = %d, want 1", got)
	}
	t.Logf("separate destination in-process production path: payment_attempts=%d refund_attempts=%d requests=1/1 effects=1/1",
		paymentState.AttemptCount, refundState.attemptCount)
}

// testRefundNotificationProductionBlockedReceipt starts the real application
// with both destinations configured. The refund receiver withholds the first
// refund notification response on a channel. While that one HTTP attempt is
// still open, a second refund is submitted through the real API, the first
// refund is queried by its original order number, and an independent payment
// notification is delivered and durably confirmed. Only then is the refund
// response released with a controlled non-200 failure; the persisted attempt
// failure must not change the already confirmed refund result. The same single
// refund worker then delivers the second refund notification normally.
func testRefundNotificationProductionBlockedReceipt(t *testing.T) {
	t.Helper()
	f := newRefundFixture(t)
	key := notificationNewKey(t, "t026-blocked-receipt")

	firstOrderNo := refundUniqueOrderNo(t, "R-T026-BLOCKED")
	firstRefundID := f.seedRefundWithMockFact(t, f.clientA, f.paidA, firstOrderNo, refund.ResultSucceeded)
	refundFixture := harness.NewRefundNotificationFixture(t)
	refundNotificationPrepare(t, refundFixture, f.clientA, key, firstOrderNo, firstRefundID, f.paidA)
	refundReceiver := refundNotificationStartBlockedReceiver(t, refundFixture, firstRefundID)

	paymentOrderNo := us1UniqueBusinessOrderNo(t)
	const paymentAmount int64 = 175
	paymentID := notificationSeedUnknownOrder(t, f.pool, f.clientA, paymentOrderNo, paymentAmount)
	notificationSeedMock(t, f.pool, payment.NewUUIDv4(), paymentID, paymentAmount, payment.ResultSucceeded)
	paymentFixture := harness.NewNotificationFixture(t)
	ctx, cancel := refundRequestContext()
	if err := paymentFixture.BindOrder(ctx, f.clientA, paymentOrderNo, paymentID); err != nil {
		cancel()
		t.Fatal("blocked receipt payment receiver binding failed")
	}
	cancel()
	paymentReceiver := refundNotificationStartPaymentReceiver(t, paymentFixture, f.clientA, key)

	secondPaymentID := f.seedPayment(t, f.clientA, 250, payment.ResultSucceeded)
	secondOrderNo := refundUniqueOrderNo(t, "R-T026-SECOND")

	subject := refundNotificationStartInProcessApp(t, f.dsn, f.clientA,
		[]string{
			notificationDestinationsEnvName + "=" +
				refundNotificationDestinationValue(t, f.clientA, paymentReceiver.URL(), key),
			refundNotificationDestinationsEnvName + "=" +
				refundNotificationDestinationValue(t, f.clientA, refundReceiver.URL(), key),
		})
	addr := subject.addr

	// Trigger the first refund notification through the ordinary HTTP query
	// path; this query is also the first reliable success confirmation.
	ctx, cancel = refundRequestContext()
	firstResponse, firstBody, err := refundGet(ctx, addr, us1APIKey, firstOrderNo)
	cancel()
	if err != nil {
		t.Fatal("blocked receipt first refund query failed")
	}
	refundRequireResponse(t, firstResponse, firstBody, http.StatusOK,
		firstRefundID, f.paidA, firstOrderNo, 100, "CNY", refund.ResultSucceeded)
	firstNotification, found := f.readRefundNotification(t, firstRefundID)
	if !found || firstNotification.id == "" {
		t.Fatal("blocked receipt first refund notification was not persisted")
	}

	// Wait on the controlled receiver's entry channel, not a quiet interval,
	// and verify the exact signed body while its response is still withheld.
	select {
	case <-refundReceiver.gate.entered:
	case <-time.After(refundNotificationDeliveryBudget):
		t.Fatal("blocked refund notification never reached the controlled receiver")
	}
	enteredRequests := refundReceiver.capture.snapshot()
	if len(enteredRequests) != 1 {
		t.Fatalf("blocked refund receiver requests before release = %d, want 1", len(enteredRequests))
	}
	firstRequest := enteredRequests[0]
	wantFirst := notification.RefundMessage{
		NotificationID: firstNotification.id,
		PaymentID:      f.paidA,
		RefundID:       firstRefundID,
		RefundOrderNo:  firstOrderNo,
		EventType:      refundNotificationEventType,
		Result:         "SUCCEEDED",
	}
	refundNotificationRequireMessage(t, firstRequest, wantFirst)
	if got, want := firstRequest.Header.Get(notification.SignatureHeader),
		refundNotificationSign(firstRequest.Body, []byte(key)); got != want {
		t.Fatal("blocked refund notification signature does not match the configured key")
	}

	// The response is still withheld. A second real refund submission for the
	// same client uses an independent original payment.
	ctx, cancel = refundRequestContext()
	secondResponse, secondBody, err := refundPost(ctx, addr, us1APIKey, secondPaymentID, secondOrderNo)
	cancel()
	if err != nil {
		t.Fatal("blocked receipt second refund POST failed")
	}
	secondRefund := refundRequireResponse(t, secondResponse, secondBody, http.StatusCreated,
		"", secondPaymentID, secondOrderNo, 250, "CNY", refund.ResultSucceeded)
	secondRefundID := secondRefund.RefundID
	if secondRefundID == "" || secondRefundID == firstRefundID {
		t.Fatal("blocked receipt second refund did not receive an independent refund id")
	}
	// The single worker is still held in the first attempt, so this preparation
	// cannot race an earlier second delivery.
	refundNotificationPrepare(t, refundFixture, f.clientA, key, secondOrderNo, secondRefundID, secondPaymentID)

	// The original refund remains readable by its original order number while
	// the notification attempt is open.
	ctx, cancel = refundRequestContext()
	blockedQueryResponse, blockedQueryBody, err := refundGet(ctx, addr, us1APIKey, firstOrderNo)
	cancel()
	if err != nil {
		t.Fatal("blocked receipt original refund query failed")
	}
	refundRequireResponse(t, blockedQueryResponse, blockedQueryBody, http.StatusOK,
		firstRefundID, f.paidA, firstOrderNo, 100, "CNY", refund.ResultSucceeded)

	// An independent payment notification must complete through its own
	// receiver and persist CONFIRMED while the refund attempt is open.
	ctx, cancel = refundRequestContext()
	paymentResponse, paymentBody, err := us1GetByBusinessOrderNo(ctx, addr, us1APIKey, paymentOrderNo)
	cancel()
	if err != nil {
		t.Fatal("blocked receipt independent payment query failed")
	}
	us1RequirePaymentResponse(t, paymentResponse, paymentBody, http.StatusOK,
		paymentID, paymentOrderNo, paymentAmount, "CNY", payment.ResultSucceeded)
	paymentRequest := refundNotificationWaitRequests(t, paymentReceiver.capture, 1,
		refundNotificationDeliveryBudget, "blocked receipt independent payment notification")[0]
	wantPayment := notification.Message{
		NotificationID:  paymentRequest.Parsed.NotificationID,
		PaymentID:       paymentID,
		BusinessOrderNo: paymentOrderNo,
		Result:          string(payment.ResultSucceeded),
	}
	if wantPayment.NotificationID == "" {
		t.Fatal("blocked receipt independent payment notification lacks an id")
	}
	refundNotificationRequireLegacyPaymentMessage(t, paymentRequest, wantPayment)
	paymentState := notificationWaitConfirmed(t, f.pool, paymentID)
	if paymentState.NotificationID != wantPayment.NotificationID ||
		paymentState.ClientID != f.clientA ||
		paymentState.BusinessOrderNo != paymentOrderNo ||
		paymentState.Result != string(payment.ResultSucceeded) ||
		paymentState.AttemptCount != 1 || paymentState.NextAttemptAt.Valid {
		t.Fatal("blocked receipt independent payment notification did not persist CONFIRMED")
	}
	if effect := notificationEffectCount(t, paymentFixture, f.clientA, wantPayment.NotificationID); effect != 1 {
		t.Fatalf("blocked receipt independent payment effects = %d, want 1", effect)
	}

	// Immediately before releasing the response, the first refund attempt is
	// still registered and neither finished nor confirmed.
	openAttempt, found := f.readRefundNotification(t, firstRefundID)
	if !found || openAttempt.status != "PENDING" || openAttempt.attemptCount != 1 ||
		openAttempt.currentAttemptFinishedAt != nil || openAttempt.currentAttemptConfirmed != nil ||
		openAttempt.nextAttemptAt != nil {
		t.Fatal("blocked refund attempt was not open before the controlled release")
	}
	if got := refundReceiver.capture.count(); got != 1 {
		t.Fatalf("blocked refund receiver requests before release = %d, want exactly one", got)
	}

	// Release the same HTTP attempt with a controlled non-200 failure.
	refundReceiver.gate.Release()

	failed := refundNotificationWaitAttemptFinished(t, f, firstRefundID,
		refundNotificationDeliveryBudget, "blocked refund attempt failure")
	if failed.status != "PENDING" || failed.attemptCount != 1 ||
		failed.currentAttemptFinishedAt == nil ||
		failed.currentAttemptConfirmed == nil || *failed.currentAttemptConfirmed ||
		failed.lastFailure == nil || *failed.lastFailure != string(notification.FailureInvalidAck) ||
		failed.nextAttemptAt == nil || failed.confirmedAt != nil {
		t.Fatal("blocked refund attempt did not persist the controlled INVALID_ACK failure")
	}
	persistedFirst, found := f.readRefund(t, firstRefundID)
	if !found || persistedFirst.result != string(refund.ResultSucceeded) ||
		persistedFirst.confirmedAt == nil {
		t.Fatal("refund result changed after the controlled delivery failure")
	}

	// The original refund is still readable as SUCCEEDED after the failure.
	ctx, cancel = refundRequestContext()
	afterFailureResponse, afterFailureBody, err := refundGet(ctx, addr, us1APIKey, firstOrderNo)
	cancel()
	if err != nil {
		t.Fatal("blocked receipt post-failure refund query failed")
	}
	refundRequireResponse(t, afterFailureResponse, afterFailureBody, http.StatusOK,
		firstRefundID, f.paidA, firstOrderNo, 100, "CNY", refund.ResultSucceeded)

	// The same worker now settles the second refund notification. It must be
	// accepted normally and must not overwrite the first attempt's failure.
	secondState := refundNotificationWaitConfirmed(t, f, secondRefundID,
		refundNotificationDeliveryBudget, "second refund notification")
	if secondState.id == "" || secondState.client != f.clientA ||
		secondState.paymentID != secondPaymentID || secondState.orderNo != secondOrderNo ||
		secondState.result != "SUCCEEDED" || secondState.attemptCount != 1 ||
		secondState.nextAttemptAt != nil {
		t.Fatal("second refund notification did not persist one confirmed attempt")
	}
	secondRequests := refundReceiver.capture.snapshot()
	var secondRequest *refundNotificationCaptureRequest
	for index := range secondRequests {
		if secondRequests[index].Parsed.RefundID == secondRefundID {
			secondRequest = &secondRequests[index]
			break
		}
	}
	if secondRequest == nil {
		t.Fatal("second refund notification did not reach the receiver")
	}
	refundNotificationRequireMessage(t, *secondRequest, notification.RefundMessage{
		NotificationID: secondState.id,
		PaymentID:      secondPaymentID,
		RefundID:       secondRefundID,
		RefundOrderNo:  secondOrderNo,
		EventType:      refundNotificationEventType,
		Result:         "SUCCEEDED",
	})
	if effect := refundNotificationEffectCount(t, refundFixture, f.clientA, secondState.id); effect != 1 {
		t.Fatalf("second refund notification effects = %d, want 1", effect)
	}
	if got := refundReceiver.capture.count(); got != 2 {
		t.Fatalf("refund receiver requests after second confirmation = %d, want exactly two", got)
	}
	refundNotificationStopInProcessApp(t, subject)

	// After shutdown the blocked attempt remains a persisted failure, the
	// second attempt remains confirmed, and the first 5s retry was not due.
	finalFirst, found := f.readRefundNotification(t, firstRefundID)
	if !found || finalFirst.status != "PENDING" || finalFirst.attemptCount != 1 ||
		finalFirst.lastFailure == nil || *finalFirst.lastFailure != string(notification.FailureInvalidAck) ||
		finalFirst.nextAttemptAt == nil {
		t.Fatal("blocked refund attempt failure was not durable after shutdown")
	}
	finalFirstRefund, found := f.readRefund(t, firstRefundID)
	if !found || finalFirstRefund.result != string(refund.ResultSucceeded) ||
		finalFirstRefund.confirmedAt == nil {
		t.Fatal("first refund result was not durable SUCCEEDED after shutdown")
	}
	finalSecond, found := f.readRefundNotification(t, secondRefundID)
	if !found || finalSecond.status != "CONFIRMED" || finalSecond.attemptCount != 1 {
		t.Fatal("second refund notification was not durably CONFIRMED after shutdown")
	}
	if got := refundReceiver.capture.count(); got != 2 {
		t.Fatalf("refund receiver requests after shutdown = %d, want exactly two", got)
	}
	if got := paymentReceiver.capture.count(); got != 1 {
		t.Fatalf("payment receiver requests after shutdown = %d, want exactly one", got)
	}
	t.Logf("blocked receipt production path: first_attempt=%d first_failure=%s second_attempt=%d refund_result=%s",
		finalFirst.attemptCount, *finalFirst.lastFailure, finalSecond.attemptCount, finalFirstRefund.result)
}

type refundNotificationInProcessApp struct {
	addr    string
	cancel  context.CancelFunc
	exited  chan struct{}
	mu      sync.Mutex
	runErr  error
	stopped bool
}

// refundNotificationStartInProcessApp runs the production app.Run assembly in
// this test binary with an independent cancellable lifecycle. The lookup is
// backed only by the supplied normal runtime configuration, so ambient
// variables (including test-mode and PG* variables) are not observed.
func refundNotificationStartInProcessApp(
	t *testing.T,
	dsn, clientID string,
	extraEnv []string,
) *refundNotificationInProcessApp {
	t.Helper()
	addr := us1FreeLoopbackAddr(t)
	env := refundNotificationProductionEnv(t, dsn, addr, clientID, us1APIKey, extraEnv...)
	lookup := refundNotificationEnvLookup(t, env)
	ctx, cancel := context.WithCancel(context.Background())
	subject := &refundNotificationInProcessApp{
		addr:   addr,
		cancel: cancel,
		exited: make(chan struct{}),
	}
	go func() {
		err := application.Run(ctx, lookup, io.Discard)
		subject.mu.Lock()
		subject.runErr = err
		subject.mu.Unlock()
		close(subject.exited)
	}()
	t.Cleanup(func() { refundNotificationStopInProcessApp(t, subject) })
	refundNotificationWaitInProcessReady(t, subject)
	return subject
}

func refundNotificationWaitInProcessReady(t *testing.T, subject *refundNotificationInProcessApp) {
	t.Helper()
	deadline := time.Now().Add(us1ReadyBudget)
	readyURL := "http://" + subject.addr + "/readyz"
	for {
		select {
		case <-subject.exited:
			subject.cancel()
			subject.mu.Lock()
			err := subject.runErr
			subject.stopped = true
			subject.mu.Unlock()
			t.Fatalf("in-process app.Run exited before readiness: %v", err)
		default:
		}
		requestCtx, cancel := context.WithTimeout(context.Background(), time.Second)
		response, body, err := us1HTTPGet(requestCtx, readyURL, "")
		cancel()
		if err == nil && response.StatusCode == http.StatusOK {
			if string(body) != `{"status":"ready"}` {
				t.Fatal("in-process app.Run readiness body mismatch")
			}
			if !strings.HasPrefix(response.Header.Get("Content-Type"), "application/json") {
				t.Fatal("in-process app.Run readiness content type mismatch")
			}
			if !strings.Contains(response.Header.Get("Cache-Control"), "no-store") {
				t.Fatal("in-process app.Run readiness cache policy mismatch")
			}
			return
		}
		if !time.Now().Before(deadline) {
			t.Fatal("in-process app.Run readiness timed out")
		}
		time.Sleep(refundNotificationPollInterval)
	}
}

func refundNotificationStopInProcessApp(t *testing.T, subject *refundNotificationInProcessApp) {
	t.Helper()
	if subject == nil {
		return
	}
	subject.mu.Lock()
	if subject.stopped {
		subject.mu.Unlock()
		return
	}
	subject.stopped = true
	subject.mu.Unlock()

	subject.cancel()
	select {
	case <-subject.exited:
		subject.mu.Lock()
		err := subject.runErr
		subject.mu.Unlock()
		if err != nil {
			t.Errorf("in-process app.Run returned an error after shutdown: %v", err)
		}
	case <-time.After(us1RequestBudget):
		t.Error("in-process app.Run did not exit after cancellation")
	}
}

func refundNotificationEnvLookup(t *testing.T, env []string) func(string) (string, bool) {
	t.Helper()
	values := make(map[string]string, len(env))
	for _, entry := range env {
		name, value, ok := strings.Cut(entry, "=")
		if !ok || name == "" {
			t.Fatal("in-process app environment entry is invalid")
		}
		values[name] = value
	}
	return func(name string) (string, bool) {
		value, ok := values[name]
		return value, ok
	}
}

// refundNotificationProductionEnv uses ordinary runtime configuration only. It
// deliberately leaves every test-mode variable unset.
func refundNotificationProductionEnv(t *testing.T, dsn, addr, clientID, apiKey string, extra ...string) []string {
	t.Helper()
	env := []string{
		"PAYMENT_HUB_CLIENT_ID=" + clientID,
		"PAYMENT_HUB_API_KEY=" + apiKey,
		"PAYMENT_HUB_DATABASE_URL=" + dsn,
		"PAYMENT_HUB_HTTP_ADDR=" + addr,
		"TMPDIR=" + us1IsolatedTempDir(t),
		"TZ=UTC",
	}
	return append(env, extra...)
}

func refundNotificationDestinationValue(t *testing.T, clientID, url, key string) string {
	t.Helper()
	encoded, err := json.Marshal(map[string]notificationDestination{
		clientID: {URL: url, Key: key},
	})
	if err != nil {
		t.Fatal("refund notification destination encoding failed")
	}
	return string(encoded)
}

func refundNotificationStartCoLocatedReceiver(
	t *testing.T,
	refundFixture *harness.RefundNotificationFixture,
	paymentHandler http.Handler,
) *refundNotificationTestReceiver {
	t.Helper()
	capture := &refundNotificationCapture{}
	handler := refundFixture.Receiver().WithPaymentFallback(paymentHandler)
	server := httptest.NewServer(refundNotificationCaptureHandler(handler, capture))
	t.Cleanup(server.Close)
	return &refundNotificationTestReceiver{capture: capture, server: server}
}

func refundNotificationRequireLegacyPaymentMessage(
	t *testing.T,
	request refundNotificationCaptureRequest,
	want notification.Message,
) {
	t.Helper()
	if request.Method != http.MethodPost {
		t.Fatalf("legacy payment notification method = %q, want POST", request.Method)
	}
	if contentType := request.Header.Get("Content-Type"); contentType != "application/json" {
		t.Fatalf("legacy payment notification Content-Type = %q, want application/json", contentType)
	}
	signatures := request.Header.Values(notification.SignatureHeader)
	if len(signatures) != 1 {
		t.Fatalf("legacy payment signature header count = %d, want 1", len(signatures))
	}
	signature := signatures[0]
	if len(signature) != len("v1=")+64 || !strings.HasPrefix(signature, "v1=") {
		t.Fatal("legacy payment signature format is invalid")
	}
	for _, character := range signature[len("v1="):] {
		if (character < '0' || character > '9') && (character < 'a' || character > 'f') {
			t.Fatal("legacy payment signature is not lowercase hex")
		}
	}
	if len(request.Fields) != 4 {
		t.Fatalf("legacy payment field count = %d, want exactly 4", len(request.Fields))
	}
	for _, name := range []string{"notification_id", "payment_id", "business_order_no", "result"} {
		raw, ok := request.Fields[name]
		if !ok {
			t.Fatalf("legacy payment body lacks %s", name)
		}
		var value string
		if err := json.Unmarshal(raw, &value); err != nil {
			t.Fatalf("legacy payment field %s is not a string", name)
		}
	}
	var message notification.Message
	if err := json.Unmarshal(request.Body, &message); err != nil {
		t.Fatal("legacy payment body is not a valid message")
	}
	if message != want {
		t.Fatal("legacy payment four-field message mismatch")
	}
}

// refundNotificationHarness is the controlled in-process assembly used by this
// file. It never starts a Hub process or loads a Hub environment.
type refundNotificationHarness struct {
	store   *postgres.RefundStore
	service *refund.Service
	life    context.Context
}

func newRefundNotificationHarness(
	t *testing.T,
	f refundFixture,
	enabled func(string) bool,
	choose func(context.Context, refund.RefundOrder) (refund.Result, error),
) *refundNotificationHarness {
	t.Helper()
	life, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	store := postgres.NewRefundStore(f.pool).WithNotificationsEnabled(enabled)
	service := refund.NewService(store, mock.NewRefundChannel(f.pool, choose), life)
	return &refundNotificationHarness{store: store, service: service, life: life}
}

func (h *refundNotificationHarness) submit(t *testing.T, clientID, paymentID, orderNo string) refund.SubmitResult {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), us1RequestBudget)
	defer cancel()
	result, err := h.service.Submit(ctx, payment.RequestID(payment.NewUUIDv4()), refund.SubmitInput{
		ClientID:       clientID,
		RefundOrderNo:  orderNo,
		PaymentOrderID: payment.PaymentOrderID(paymentID),
	})
	if err != nil {
		t.Fatal("in-process refund submission failed")
	}
	if result.Order == nil {
		t.Fatal("in-process refund submission returned no order")
	}
	if result.Order.ClientID != clientID || result.Order.RefundOrderNo != orderNo ||
		string(result.Order.PaymentOrderID) != paymentID {
		t.Fatal("in-process refund submission returned a different identity")
	}
	return result
}

func (h *refundNotificationHarness) query(t *testing.T, clientID, orderNo string) refund.RefundOrder {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), us1RequestBudget)
	defer cancel()
	result, err := h.service.Query(ctx, payment.RequestID(payment.NewUUIDv4()),
		refund.QueryInput{ClientID: clientID, RefundOrderNo: orderNo})
	if err != nil {
		t.Fatal("in-process refund query failed")
	}
	if len(result.Issues) != 0 {
		t.Fatalf("in-process refund query returned issues: %v", result.Issues)
	}
	return result.Order
}

func refundNotificationEnabledFor(clientIDs ...string) func(string) bool {
	enabled := make(map[string]struct{}, len(clientIDs))
	for _, clientID := range clientIDs {
		enabled[clientID] = struct{}{}
	}
	return func(clientID string) bool {
		_, ok := enabled[clientID]
		return ok
	}
}

func refundNotificationLookup(destinations map[string]notification.Destination) func(string) (notification.Destination, bool) {
	return func(clientID string) (notification.Destination, bool) {
		destination, ok := destinations[clientID]
		if !ok {
			return notification.Destination{}, false
		}
		destination.Key = append([]byte(nil), destination.Key...)
		return destination, true
	}
}

func refundNotificationStartWorker(
	t *testing.T,
	store *postgres.RefundStore,
	lookup func(string) (notification.Destination, bool),
) func() {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	worker := notification.NewRefundWorker(store, lookup)
	done := make(chan struct{})
	go func() {
		defer close(done)
		worker.Run(ctx)
	}()
	var once sync.Once
	stop := func() {
		once.Do(func() {
			cancel()
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Error("refund notification worker did not stop")
			}
		})
	}
	t.Cleanup(stop)
	return stop
}

// refundNotificationIdlePoll is the first real RegisterNext verdict observed
// by the idle helper. A nil error with a nil attempt is the only value that
// proves there was no ready work. An error or a non-nil attempt is never
// treated as an empty poll.
type refundNotificationIdlePoll struct {
	attempt *notification.RefundAttempt
	err     error
}

// refundNotificationIdleRepository delegates to the real refund repository
// while recording the first RegisterNext verdict. It never invents an empty
// result and never suppresses an attempt or an error.
type refundNotificationIdleRepository struct {
	base  notification.RefundRepository
	once  sync.Once
	first chan refundNotificationIdlePoll
}

var _ notification.RefundRepository = (*refundNotificationIdleRepository)(nil)

func newRefundNotificationIdleRepository(base notification.RefundRepository) *refundNotificationIdleRepository {
	return &refundNotificationIdleRepository{
		base:  base,
		first: make(chan refundNotificationIdlePoll, 1),
	}
}

func (r *refundNotificationIdleRepository) RegisterNext(
	ctx context.Context,
	now time.Time,
) (*notification.RefundAttempt, error) {
	attempt, err := r.base.RegisterNext(ctx, now)
	r.once.Do(func() {
		r.first <- refundNotificationIdlePoll{attempt: attempt, err: err}
	})
	return attempt, err
}

func (r *refundNotificationIdleRepository) Finish(
	ctx context.Context,
	attempt notification.RefundAttempt,
	outcome notification.Outcome,
) error {
	return r.base.Finish(ctx, attempt, outcome)
}

// refundNotificationRequireIdle proves that a real refund delivery loop sees
// no ready work. The caller must first finish every refund/query operation and
// independently assert the outbox row count. The worker then delegates to the
// real store through a test-only repository wrapper and must complete at least
// one successful empty RegisterNext before the absence of a request is claimed.
func refundNotificationRequireIdle(
	t *testing.T,
	f refundFixture,
	store *postgres.RefundStore,
	lookup func(string) (notification.Destination, bool),
	capture *refundNotificationCapture,
	wantRequests, wantRows int,
	refundID, label string,
) {
	t.Helper()
	if store == nil {
		t.Fatalf("%s idle refund repository is unavailable", label)
	}
	if got := f.countRefundNotifications(t, refundID); got != wantRows {
		t.Fatalf("%s outbox rows before idle poll = %d, want %d", label, got, wantRows)
	}

	repo := newRefundNotificationIdleRepository(store)
	ctx, cancel := context.WithCancel(context.Background())
	worker := notification.NewRefundWorker(repo, lookup)
	done := make(chan struct{})
	go func() {
		defer close(done)
		worker.Run(ctx)
	}()
	stopped := false
	stop := func() {
		if stopped {
			return
		}
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("idle refund notification worker did not stop")
		}
		stopped = true
	}
	defer stop()

	var first refundNotificationIdlePoll
	select {
	case first = <-repo.first:
	case <-time.After(refundNotificationDeliveryBudget):
		stop()
		t.Fatalf("%s idle refund worker did not complete a RegisterNext poll", label)
	}
	stop()

	if first.err != nil {
		t.Fatalf("%s idle RegisterNext failed; an error is not an empty poll", label)
	}
	if first.attempt != nil {
		t.Fatalf("%s idle RegisterNext returned a pending attempt despite %d outbox row(s)",
			label, wantRows)
	}

	// The successful nil return above is the occurrence point. Only now may
	// the absence of a request be claimed; no fixed quiet window is used.
	if got := capture.count(); got != wantRequests {
		t.Fatalf("%s requests after empty RegisterNext = %d, want %d", label, got, wantRequests)
	}
	if got := f.countRefundNotifications(t, refundID); got != wantRows {
		t.Fatalf("%s outbox rows after empty RegisterNext = %d, want %d", label, got, wantRows)
	}
}

func refundNotificationPrepare(
	t *testing.T,
	fixture *harness.RefundNotificationFixture,
	clientID, key, orderNo, refundID, paymentID string,
) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), us1RequestBudget)
	defer cancel()
	if err := fixture.PrepareRefund(ctx, clientID, []byte(key), orderNo, refundID, paymentID); err != nil {
		t.Fatal("refund notification receiver correlation preparation failed")
	}
}

func refundNotificationEffectCount(
	t *testing.T,
	fixture *harness.RefundNotificationFixture,
	clientID, notificationID string,
) int {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), us1RequestBudget)
	defer cancel()
	count, err := fixture.EffectCount(ctx, clientID, notificationID)
	if err != nil {
		t.Fatal("refund notification receiver effect count failed")
	}
	return count
}

func refundNotificationWaitEffect(
	t *testing.T,
	fixture *harness.RefundNotificationFixture,
	clientID, notificationID string,
	want int,
	budget time.Duration,
	label string,
) {
	t.Helper()
	deadline := time.Now().Add(budget)
	for {
		ctx, cancel := context.WithTimeout(context.Background(), us1RequestBudget)
		count, err := fixture.EffectCount(ctx, clientID, notificationID)
		cancel()
		if err != nil {
			t.Fatalf("%s effect count failed", label)
		}
		if count == want {
			return
		}
		if !time.Now().Before(deadline) {
			t.Fatalf("%s effects = %d, want %d", label, count, want)
		}
		time.Sleep(refundNotificationPollInterval)
	}
}

func refundNotificationWaitConfirmed(
	t *testing.T,
	f refundFixture,
	refundID string,
	budget time.Duration,
	label string,
) refundNotificationDBFact {
	t.Helper()
	deadline := time.Now().Add(budget)
	for {
		fact, found := f.readRefundNotification(t, refundID)
		if found && fact.status == "CONFIRMED" {
			if fact.confirmedAt == nil || fact.nextAttemptAt != nil {
				t.Fatalf("%s confirmed notification lacks a durable receipt or is still scheduled", label)
			}
			return fact
		}
		if !time.Now().Before(deadline) {
			if !found {
				t.Fatalf("%s did not persist a refund notification", label)
			}
			t.Fatalf("%s notification status = %s, want CONFIRMED", label, fact.status)
		}
		time.Sleep(refundNotificationPollInterval)
	}
}

// refundNotificationWaitAttemptFinished waits for the persisted completion of
// one registered refund attempt. It does not infer an outcome from a quiet
// interval; the returned row is the first one with a recorded finish time.
func refundNotificationWaitAttemptFinished(
	t *testing.T,
	f refundFixture,
	refundID string,
	budget time.Duration,
	label string,
) refundNotificationDBFact {
	t.Helper()
	deadline := time.Now().Add(budget)
	for {
		fact, found := f.readRefundNotification(t, refundID)
		if found && fact.currentAttemptFinishedAt != nil {
			return fact
		}
		if !time.Now().Before(deadline) {
			if !found {
				t.Fatalf("%s did not persist a refund notification", label)
			}
			t.Fatal("refund notification attempt did not record a finish")
		}
		time.Sleep(refundNotificationPollInterval)
	}
}

// refundNotificationCaptureRequest is the raw request observed by the
// httptest capture in front of the real harness receiver.
type refundNotificationCaptureRequest struct {
	Method string
	Path   string
	Header http.Header
	Body   []byte
	Fields map[string]json.RawMessage
	Parsed notification.RefundMessage
	At     time.Time
}

type refundNotificationCapture struct {
	mu       sync.Mutex
	requests []refundNotificationCaptureRequest
}

func (capture *refundNotificationCapture) add(request refundNotificationCaptureRequest) {
	capture.mu.Lock()
	defer capture.mu.Unlock()
	capture.requests = append(capture.requests, request)
}

func (capture *refundNotificationCapture) snapshot() []refundNotificationCaptureRequest {
	capture.mu.Lock()
	defer capture.mu.Unlock()
	requests := make([]refundNotificationCaptureRequest, len(capture.requests))
	copy(requests, capture.requests)
	return requests
}

func (capture *refundNotificationCapture) count() int {
	capture.mu.Lock()
	defer capture.mu.Unlock()
	return len(capture.requests)
}

// refundNotificationCaptureHandler observes the exact request body and headers
// before passing the same request to the real receiver handler. The capture
// never parses, signs, correlates, acknowledges, or persists on behalf of the
// receiver.
func refundNotificationCaptureHandler(next http.Handler, capture *refundNotificationCapture) http.Handler {
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		var raw []byte
		if request.Body != nil {
			body, err := io.ReadAll(io.LimitReader(request.Body, 8192))
			if err == nil {
				raw = body
			}
			request.Body = io.NopCloser(bytes.NewReader(raw))
		}
		var fields map[string]json.RawMessage
		_ = json.Unmarshal(raw, &fields)
		var parsed notification.RefundMessage
		_ = json.Unmarshal(raw, &parsed)
		capture.add(refundNotificationCaptureRequest{
			Method: request.Method,
			Path:   request.URL.Path,
			Header: request.Header.Clone(),
			Body:   raw,
			Fields: fields,
			Parsed: parsed,
			At:     time.Now(),
		})
		next.ServeHTTP(writer, request)
	})
}

type refundNotificationTestReceiver struct {
	capture *refundNotificationCapture
	server  *httptest.Server
}

func (receiver *refundNotificationTestReceiver) URL() string {
	return receiver.server.URL + "/refund-notification"
}

func refundNotificationStartReceiver(
	t *testing.T,
	fixture *harness.RefundNotificationFixture,
) *refundNotificationTestReceiver {
	t.Helper()
	capture := &refundNotificationCapture{}
	server := httptest.NewServer(refundNotificationCaptureHandler(fixture.Receiver(), capture))
	t.Cleanup(server.Close)
	return &refundNotificationTestReceiver{capture: capture, server: server}
}

// refundNotificationPaymentReceiver is the plain HTTP receiver for the legacy
// payment notification contract. It wraps the independent harness payment
// receiver with the same raw-request capture used for refund endpoints.
type refundNotificationPaymentReceiver struct {
	capture *refundNotificationCapture
	server  *httptest.Server
}

func (receiver *refundNotificationPaymentReceiver) URL() string {
	return receiver.server.URL + "/payment-notification"
}

func refundNotificationStartPaymentReceiver(
	t *testing.T,
	fixture *harness.NotificationFixture,
	clientID, key string,
) *refundNotificationPaymentReceiver {
	t.Helper()
	capture := &refundNotificationCapture{}
	server := httptest.NewServer(refundNotificationCaptureHandler(
		fixture.Receiver(clientID, []byte(key)), capture))
	t.Cleanup(server.Close)
	return &refundNotificationPaymentReceiver{capture: capture, server: server}
}

// refundNotificationReceiptGate withholds the response for the first registered
// attempt of one refund and later releases it with a controlled non-200
// status. Every other request, including a later refund notification, is
// delegated to the real harness receiver. The entry channel is the only way a
// test learns that the attempt is actually in flight; no quiet interval is
// used.
type refundNotificationReceiptGate struct {
	firstRefundID string
	next          http.Handler
	entered       chan struct{}
	release       chan struct{}
	enteredOnce   sync.Once
	releaseOnce   sync.Once
}

func (gate *refundNotificationReceiptGate) Release() {
	if gate == nil {
		return
	}
	gate.releaseOnce.Do(func() {
		close(gate.release)
	})
}

func (gate *refundNotificationReceiptGate) ServeHTTP(writer http.ResponseWriter, request *http.Request) {
	if gate == nil || gate.next == nil || request == nil {
		http.Error(writer, "notification unavailable", http.StatusServiceUnavailable)
		return
	}
	raw, err := io.ReadAll(io.LimitReader(request.Body, 8192))
	if err != nil {
		http.Error(writer, "invalid notification", http.StatusBadRequest)
		return
	}
	request.Body = io.NopCloser(bytes.NewReader(raw))
	var message notification.RefundMessage
	if err := json.Unmarshal(raw, &message); err != nil || message.RefundID != gate.firstRefundID {
		gate.next.ServeHTTP(writer, request)
		return
	}

	first := false
	gate.enteredOnce.Do(func() {
		first = true
		close(gate.entered)
	})
	if !first {
		gate.next.ServeHTTP(writer, request)
		return
	}

	select {
	case <-gate.release:
		writer.Header().Set("Content-Type", "text/plain")
		writer.WriteHeader(http.StatusServiceUnavailable)
	case <-request.Context().Done():
	}
}

// refundNotificationBlockedReceiver is the controlled refund endpoint used to
// hold one HTTP attempt open. The capture observes the exact request bytes
// before the gate decides whether to block or delegate.
type refundNotificationBlockedReceiver struct {
	capture *refundNotificationCapture
	server  *httptest.Server
	gate    *refundNotificationReceiptGate
}

func (receiver *refundNotificationBlockedReceiver) URL() string {
	return receiver.server.URL + "/refund-notification"
}

func refundNotificationStartBlockedReceiver(
	t *testing.T,
	fixture *harness.RefundNotificationFixture,
	firstRefundID string,
) *refundNotificationBlockedReceiver {
	t.Helper()
	capture := &refundNotificationCapture{}
	gate := &refundNotificationReceiptGate{
		firstRefundID: firstRefundID,
		next:          fixture.Receiver(),
		entered:       make(chan struct{}),
		release:       make(chan struct{}),
	}
	server := httptest.NewServer(refundNotificationCaptureHandler(gate, capture))
	t.Cleanup(server.Close)
	// LIFO ordering releases any withheld handler before closing the server.
	t.Cleanup(gate.Release)
	return &refundNotificationBlockedReceiver{capture: capture, server: server, gate: gate}
}

func refundNotificationWaitRequests(
	t *testing.T,
	capture *refundNotificationCapture,
	want int,
	budget time.Duration,
	label string,
) []refundNotificationCaptureRequest {
	t.Helper()
	deadline := time.Now().Add(budget)
	for {
		requests := capture.snapshot()
		if len(requests) >= want {
			return requests
		}
		if !time.Now().Before(deadline) {
			t.Fatalf("%s reached %d request(s), want %d", label, len(requests), want)
		}
		time.Sleep(refundNotificationPollInterval)
	}
}

func refundNotificationRequireMessage(
	t *testing.T,
	request refundNotificationCaptureRequest,
	want notification.RefundMessage,
) {
	t.Helper()
	if request.Method != http.MethodPost {
		t.Fatalf("refund notification method = %q, want POST", request.Method)
	}
	if contentType := request.Header.Get("Content-Type"); contentType != "application/json" {
		t.Fatalf("refund notification Content-Type = %q, want application/json", contentType)
	}
	signatures := request.Header.Values(notification.SignatureHeader)
	if len(signatures) != 1 {
		t.Fatalf("refund notification signature header count = %d, want 1", len(signatures))
	}
	signature := signatures[0]
	if len(signature) != len("v1=")+64 || !strings.HasPrefix(signature, "v1=") {
		t.Fatal("refund notification signature format is invalid")
	}
	for _, character := range signature[len("v1="):] {
		if (character < '0' || character > '9') && (character < 'a' || character > 'f') {
			t.Fatal("refund notification signature is not lowercase hex")
		}
	}
	if len(request.Fields) != 6 {
		t.Fatalf("refund notification field count = %d, want exactly 6", len(request.Fields))
	}
	for _, name := range []string{
		"notification_id", "payment_id", "refund_id", "refund_order_no", "event_type", "result",
	} {
		raw, ok := request.Fields[name]
		if !ok {
			t.Fatalf("refund notification body lacks %s", name)
		}
		var value string
		if err := json.Unmarshal(raw, &value); err != nil {
			t.Fatalf("refund notification field %s is not a string", name)
		}
	}
	if request.Parsed.NotificationID != want.NotificationID ||
		request.Parsed.PaymentID != want.PaymentID ||
		request.Parsed.RefundID != want.RefundID ||
		request.Parsed.RefundOrderNo != want.RefundOrderNo ||
		request.Parsed.EventType != want.EventType ||
		request.Parsed.Result != want.Result {
		t.Fatal("refund notification six-field message mismatch")
	}
}

func refundNotificationPostRaw(
	ctx context.Context,
	target string,
	body, key []byte,
) (*http.Response, []byte, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(body))
	if err != nil {
		return nil, nil, err
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set(notification.SignatureHeader, refundNotificationSign(body, key))
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		return nil, nil, err
	}
	defer response.Body.Close()
	responseBody, err := io.ReadAll(response.Body)
	if err != nil {
		return response, nil, err
	}
	return response, responseBody, nil
}

func refundNotificationSign(body, key []byte) string {
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write(body)
	return "v1=" + hex.EncodeToString(mac.Sum(nil))
}

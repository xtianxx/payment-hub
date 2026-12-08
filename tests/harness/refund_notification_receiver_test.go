//go:build integration

package harness

// Focused contract checks for the refund notification receiver. These use the
// ordinary isolated test database fixture schema only; they do not run a Hub,
// the refund service, or the restricted refund runtime database.

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"payment-hub/internal/notification"
	"payment-hub/internal/payment"
)

func TestRefundNotificationReceiverIntegration(t *testing.T) {
	t.Run("durable receipt rejects same id with different content", func(t *testing.T) {
		fixture := NewRefundNotificationFixture(t)
		const clientID = "refund-receiver-durable"
		key := []byte("refund-receiver-durable-key")
		orderA, refundA, paymentA := "refund-order-durable-a", payment.NewUUIDv4(), payment.NewUUIDv4()
		prepareRefundReceiverFixture(t, fixture, clientID, key, orderA, refundA, paymentA)
		handler := fixture.Receiver()

		notificationID := payment.NewUUIDv4()
		bodyA := refundReceiverMessageBody(t, notification.RefundMessage{
			EventType: "refund.succeeded", NotificationID: notificationID,
			PaymentID: paymentA, RefundID: refundA, RefundOrderNo: orderA, Result: "SUCCEEDED",
		})
		response := refundReceiverPost(t, handler, bodyA, key)
		refundReceiverRequireAck(t, response, notificationID)
		refundReceiverRequireEffect(t, fixture, clientID, notificationID, 1)

		// A valid same-content redelivery is acknowledged without a new effect.
		response = refundReceiverPost(t, handler, bodyA, key)
		refundReceiverRequireAck(t, response, notificationID)
		refundReceiverRequireEffect(t, fixture, clientID, notificationID, 1)

		// Prepare a second independently valid refund for the same client, then
		// reuse the accepted notification id with different correlated content.
		orderB, refundB, paymentB := "refund-order-durable-b", payment.NewUUIDv4(), payment.NewUUIDv4()
		prepareRefundReceiverFixture(t, fixture, clientID, key, orderB, refundB, paymentB)
		bodyB := refundReceiverMessageBody(t, notification.RefundMessage{
			EventType: "refund.succeeded", NotificationID: notificationID,
			PaymentID: paymentB, RefundID: refundB, RefundOrderNo: orderB, Result: "SUCCEEDED",
		})
		response = refundReceiverPost(t, handler, bodyB, key)
		if response.Code != http.StatusBadRequest {
			t.Fatalf("same-id different-content status = %d, want 400", response.Code)
		}
		refundReceiverRequireEffect(t, fixture, clientID, notificationID, 1)

		var storedPayment, storedRefund, storedOrder, storedResult string
		if err := fixture.db.QueryRow(refundReceiverTestContext(t), `
			SELECT payment_id, refund_id, refund_order_no, result
			FROM `+fixture.table("receipts")+`
			WHERE client_id = $1 AND notification_id = $2`,
			clientID, notificationID,
		).Scan(&storedPayment, &storedRefund, &storedOrder, &storedResult); err != nil {
			t.Fatal("refund receiver receipt readback failed")
		}
		if storedPayment != paymentA || storedRefund != refundA ||
			storedOrder != orderA || storedResult != "SUCCEEDED" {
			t.Fatal("same-id different-content overwrote the original receipt")
		}
	})

	t.Run("wrong original payment is rejected before occupying the id", func(t *testing.T) {
		fixture := NewRefundNotificationFixture(t)
		const clientID = "refund-receiver-payment-check"
		key := []byte("refund-receiver-payment-check-key")
		orderNo, refundID, paymentID := "refund-order-payment-check", payment.NewUUIDv4(), payment.NewUUIDv4()
		prepareRefundReceiverFixture(t, fixture, clientID, key, orderNo, refundID, paymentID)
		handler := fixture.Receiver()

		notificationID := payment.NewUUIDv4()
		wrongBody := refundReceiverMessageBody(t, notification.RefundMessage{
			EventType: "refund.succeeded", NotificationID: notificationID,
			PaymentID: payment.NewUUIDv4(), RefundID: refundID, RefundOrderNo: orderNo, Result: "SUCCEEDED",
		})
		response := refundReceiverPost(t, handler, wrongBody, key)
		if response.Code != http.StatusBadRequest {
			t.Fatalf("wrong-payment status = %d, want 400", response.Code)
		}
		refundReceiverRequireEffect(t, fixture, clientID, notificationID, 0)

		correctBody := refundReceiverMessageBody(t, notification.RefundMessage{
			EventType: "refund.succeeded", NotificationID: notificationID,
			PaymentID: paymentID, RefundID: refundID, RefundOrderNo: orderNo, Result: "SUCCEEDED",
		})
		response = refundReceiverPost(t, handler, correctBody, key)
		refundReceiverRequireAck(t, response, notificationID)
		refundReceiverRequireEffect(t, fixture, clientID, notificationID, 1)
	})

	t.Run("shared endpoint selects exactly one client by signature", func(t *testing.T) {
		fixture := NewRefundNotificationFixture(t)
		keyA := []byte("refund-receiver-shared-key-a")
		keyB := []byte("refund-receiver-shared-key-b")
		const clientA, clientB = "refund-receiver-shared-a", "refund-receiver-shared-b"
		orderA, refundA, paymentA := "refund-order-shared-a", payment.NewUUIDv4(), payment.NewUUIDv4()
		orderB, refundB, paymentB := "refund-order-shared-b", payment.NewUUIDv4(), payment.NewUUIDv4()
		prepareRefundReceiverFixture(t, fixture, clientA, keyA, orderA, refundA, paymentA)
		prepareRefundReceiverFixture(t, fixture, clientB, keyB, orderB, refundB, paymentB)
		handler := fixture.Receiver()

		notificationA, notificationB := payment.NewUUIDv4(), payment.NewUUIDv4()
		bodyA := refundReceiverMessageBody(t, notification.RefundMessage{
			EventType: "refund.succeeded", NotificationID: notificationA,
			PaymentID: paymentA, RefundID: refundA, RefundOrderNo: orderA, Result: "SUCCEEDED",
		})
		bodyB := refundReceiverMessageBody(t, notification.RefundMessage{
			EventType: "refund.succeeded", NotificationID: notificationB,
			PaymentID: paymentB, RefundID: refundB, RefundOrderNo: orderB, Result: "SUCCEEDED",
		})

		refundReceiverRequireAck(t, refundReceiverPost(t, handler, bodyA, keyA), notificationA)
		refundReceiverRequireEffect(t, fixture, clientA, notificationA, 1)
		refundReceiverRequireEffect(t, fixture, clientB, notificationA, 0)
		refundReceiverRequireAck(t, refundReceiverPost(t, handler, bodyB, keyB), notificationB)
		refundReceiverRequireEffect(t, fixture, clientB, notificationB, 1)

		// The body's refund id must not choose the client. The signature
		// selects client A here, whose prepared correlations do not contain B's
		// refund identity.
		crossResponse := refundReceiverPost(t, handler, bodyB, keyA)
		if crossResponse.Code != http.StatusBadRequest {
			t.Fatalf("cross-client body status = %d, want 400", crossResponse.Code)
		}
		refundReceiverRequireEffect(t, fixture, clientB, notificationB, 1)

		// Two configured clients sharing one key cannot be uniquely identified
		// by the signature, so the request is rejected even though one
		// correlation matches the body.
		sharedKey := []byte("refund-receiver-shared-key-ambiguous")
		const clientC, clientD = "refund-receiver-ambiguous-c", "refund-receiver-ambiguous-d"
		orderC, refundC, paymentC := "refund-order-ambiguous-c", payment.NewUUIDv4(), payment.NewUUIDv4()
		orderD, refundD, paymentD := "refund-order-ambiguous-d", payment.NewUUIDv4(), payment.NewUUIDv4()
		prepareRefundReceiverFixture(t, fixture, clientC, sharedKey, orderC, refundC, paymentC)
		prepareRefundReceiverFixture(t, fixture, clientD, sharedKey, orderD, refundD, paymentD)
		notificationC := payment.NewUUIDv4()
		bodyC := refundReceiverMessageBody(t, notification.RefundMessage{
			EventType: "refund.succeeded", NotificationID: notificationC,
			PaymentID: paymentC, RefundID: refundC, RefundOrderNo: orderC, Result: "SUCCEEDED",
		})
		ambiguous := refundReceiverPost(t, handler, bodyC, sharedKey)
		if ambiguous.Code != http.StatusBadRequest {
			t.Fatalf("ambiguous shared-key status = %d, want 400", ambiguous.Code)
		}
		refundReceiverRequireEffect(t, fixture, clientC, notificationC, 0)
		refundReceiverRequireEffect(t, fixture, clientD, notificationC, 0)

		unknown := refundReceiverPost(t, handler, bodyC, []byte("refund-receiver-unknown-key"))
		if unknown.Code != http.StatusBadRequest {
			t.Fatalf("unknown signer status = %d, want 400", unknown.Code)
		}
		refundReceiverRequireEffect(t, fixture, clientC, notificationC, 0)
	})

	t.Run("payment fallback is bounded to old payment shapes", func(t *testing.T) {
		paymentFixture := NewNotificationFixture(t)
		const paymentClient = "refund-receiver-payment-client"
		paymentKey := []byte("refund-receiver-payment-key")
		businessOrderNo := "refund-receiver-payment-order"
		paymentID := payment.NewUUIDv4()
		ctx := refundReceiverTestContext(t)
		if err := paymentFixture.BindOrder(ctx, paymentClient, businessOrderNo, paymentID); err != nil {
			t.Fatal("payment fallback order binding failed")
		}
		paymentReceiver := paymentFixture.Receiver(paymentClient, paymentKey)

		refundFixture := NewRefundNotificationFixture(t)
		handler := refundFixture.Receiver().WithPaymentFallback(paymentReceiver)

		paymentNotificationID := payment.NewUUIDv4()
		paymentBody, err := json.Marshal(notification.Message{
			NotificationID: paymentNotificationID, PaymentID: paymentID,
			BusinessOrderNo: businessOrderNo, Result: "SUCCEEDED",
		})
		if err != nil {
			t.Fatal("payment fallback body encoding failed")
		}
		refundReceiverRequireAck(t, refundReceiverPost(t, handler, paymentBody, paymentKey), paymentNotificationID)
		if count, err := paymentFixture.EffectCount(ctx, paymentClient, paymentNotificationID); err != nil || count != 1 {
			t.Fatalf("payment fallback effects = %d err=%v, want 1", count, err)
		}
		if got := paymentReceiver.Requests(); got != 1 {
			t.Fatalf("payment fallback requests = %d, want 1", got)
		}

		// An unknown refund event type is refund-shaped and must not reach the
		// old payment parser, even though all four payment fields are present.
		unknownType := refundReceiverMessageBody(t, notification.RefundMessage{
			EventType: "payment.succeeded", NotificationID: payment.NewUUIDv4(),
			PaymentID: paymentID, RefundID: payment.NewUUIDv4(),
			RefundOrderNo: "refund-order-unknown-type", Result: "SUCCEEDED",
		})
		if response := refundReceiverPost(t, handler, unknownType, paymentKey); response.Code != http.StatusBadRequest {
			t.Fatalf("unknown refund type status = %d, want 400", response.Code)
		}
		if got := paymentReceiver.Requests(); got != 1 {
			t.Fatalf("unknown refund type reached payment fallback: requests = %d", got)
		}

		// A malformed refund-shaped body is rejected before any fallback.
		malformed := []byte(`{"event_type":"refund.succeeded",`)
		if response := refundReceiverPost(t, handler, malformed, paymentKey); response.Code != http.StatusBadRequest {
			t.Fatalf("malformed refund shape status = %d, want 400", response.Code)
		}
		if got := paymentReceiver.Requests(); got != 1 {
			t.Fatalf("malformed refund shape reached payment fallback: requests = %d", got)
		}

		// A malformed body without refund markers is also not sent to the old
		// parser: the refund receiver cannot classify it.
		if response := refundReceiverPost(t, handler, []byte(`{"notification_id":`), paymentKey); response.Code != http.StatusBadRequest {
			t.Fatalf("malformed unclassified status = %d, want 400", response.Code)
		}
		if got := paymentReceiver.Requests(); got != 1 {
			t.Fatalf("malformed unclassified body reached payment fallback: requests = %d", got)
		}
	})

	t.Run("receiver restart over the same schema keeps one effect", func(t *testing.T) {
		fixture := NewRefundNotificationFixture(t)
		const clientID = "refund-receiver-restart"
		key := []byte("refund-receiver-restart-key")
		orderNo, refundID, paymentID := "refund-order-restart", payment.NewUUIDv4(), payment.NewUUIDv4()
		prepareRefundReceiverFixture(t, fixture, clientID, key, orderNo, refundID, paymentID)

		notificationID := payment.NewUUIDv4()
		body := refundReceiverMessageBody(t, notification.RefundMessage{
			EventType: "refund.succeeded", NotificationID: notificationID,
			PaymentID: paymentID, RefundID: refundID, RefundOrderNo: orderNo, Result: "SUCCEEDED",
		})
		refundReceiverRequireAck(t, refundReceiverPost(t, fixture.Receiver(), body, key), notificationID)
		refundReceiverRequireEffect(t, fixture, clientID, notificationID, 1)

		reopened := NewRefundNotificationFixtureForSchema(t, fixture.Schema())
		refundReceiverRequireAck(t, refundReceiverPost(t, reopened.Receiver(), body, key), notificationID)
		refundReceiverRequireEffect(t, reopened, clientID, notificationID, 1)
	})
}

func prepareRefundReceiverFixture(
	t *testing.T,
	fixture *RefundNotificationFixture,
	clientID string,
	key []byte,
	orderNo, refundID, paymentID string,
) {
	t.Helper()
	if err := fixture.PrepareRefund(refundReceiverTestContext(t), clientID, key, orderNo, refundID, paymentID); err != nil {
		t.Fatal("refund receiver correlation preparation failed")
	}
}

func refundReceiverMessageBody(t *testing.T, message notification.RefundMessage) []byte {
	t.Helper()
	body, err := json.Marshal(message)
	if err != nil {
		t.Fatal("refund receiver message encoding failed")
	}
	return body
}

func refundReceiverPost(
	t *testing.T,
	handler http.Handler,
	body, key []byte,
) *httptest.ResponseRecorder {
	t.Helper()
	request := httptest.NewRequest(http.MethodPost, "/refund-notification", bytes.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set(notification.SignatureHeader, refundReceiverSignature(body, key))
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	return recorder
}

func refundReceiverRequireAck(t *testing.T, recorder *httptest.ResponseRecorder, wantID string) {
	t.Helper()
	if recorder.Code != http.StatusOK {
		t.Fatalf("refund receiver status = %d, want 200", recorder.Code)
	}
	if contentType := recorder.Header().Get("Content-Type"); contentType != "application/json" {
		t.Fatalf("refund receiver ack content type = %q", contentType)
	}
	var ack struct {
		NotificationID string `json:"notification_id"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &ack); err != nil {
		t.Fatal("refund receiver ack is not JSON")
	}
	if ack.NotificationID != wantID {
		t.Fatal("refund receiver ack did not echo the original id")
	}
}

func refundReceiverRequireEffect(
	t *testing.T,
	fixture *RefundNotificationFixture,
	clientID, notificationID string,
	want int,
) {
	t.Helper()
	count, err := fixture.EffectCount(refundReceiverTestContext(t), clientID, notificationID)
	if err != nil {
		t.Fatal("refund receiver effect count failed")
	}
	if count != want {
		t.Fatalf("refund receiver effects = %d, want %d", count, want)
	}
}

func refundReceiverTestContext(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), verifyBudget)
	t.Cleanup(cancel)
	return ctx
}

func refundReceiverSignature(body, key []byte) string {
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write(body)
	return "v1=" + hex.EncodeToString(mac.Sum(nil))
}

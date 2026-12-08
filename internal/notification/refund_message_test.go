package notification

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const (
	refundTestNotificationID = "refund-notice-8f2a1c"
	refundTestPaymentID      = "8b3e19bd-909a-467d-94c7-bf713984f03c"
	refundTestRefundID       = "02f83297-1f61-4733-b9a3-e9c9df61f6c2"
	refundTestRefundOrderNo  = "demo-refund-001"
)

func testRefundMessage() RefundMessage {
	return RefundMessage{
		EventType:      "refund.succeeded",
		NotificationID: refundTestNotificationID,
		PaymentID:      refundTestPaymentID,
		RefundID:       refundTestRefundID,
		RefundOrderNo:  refundTestRefundOrderNo,
		Result:         "SUCCEEDED",
	}
}

func mustRefundMessageBody(t *testing.T, message RefundMessage) []byte {
	t.Helper()
	body, err := json.Marshal(message)
	if err != nil {
		t.Fatalf("marshal refund message: %v", err)
	}
	return body
}

func refundTestJSON(eventType, notificationID, paymentID, refundID, refundOrderNo, result string) string {
	return fmt.Sprintf(
		`{"event_type":%q,"notification_id":%q,"payment_id":%q,"refund_id":%q,"refund_order_no":%q,"result":%q}`,
		eventType, notificationID, paymentID, refundID, refundOrderNo, result,
	)
}

func TestParseRefundRequestVerifiesExactRawBytes(t *testing.T) {
	t.Parallel()

	key := []byte(testKey)
	message := testRefundMessage()
	body := []byte(" \n" + refundTestJSON(
		message.EventType,
		message.NotificationID,
		message.PaymentID,
		message.RefundID,
		message.RefundOrderNo,
		message.Result,
	) + "\n ")

	parsed, err := ParseRefundRequest(body, signTestBody(body, key), key)
	if err != nil {
		t.Fatalf("ParseRefundRequest rejected a valid signed body: %v", err)
	}
	if parsed != message {
		t.Fatal("parsed refund message fields differ from the expected message")
	}

	trimmed := bytes.TrimSpace(body)
	if _, err := ParseRefundRequest(trimmed, signTestBody(body, key), key); !errors.Is(err, ErrInvalidSignature) {
		t.Fatalf("signature over different raw bytes error = %v, want ErrInvalidSignature", err)
	}
}

func TestParseRefundRequestSignatureCoversEventType(t *testing.T) {
	t.Parallel()

	key := []byte(testKey)
	message := testRefundMessage()
	body := mustRefundMessageBody(t, message)
	signature := signTestBody(body, key)

	tampered := bytes.Replace(body, []byte(`"refund.succeeded"`), []byte(`"refund.failed"`), 1)
	if bytes.Equal(tampered, body) {
		t.Fatal("test body did not contain the expected event_type")
	}
	if _, err := ParseRefundRequest(tampered, signature, key); !errors.Is(err, ErrInvalidSignature) {
		t.Fatalf("tampered event_type with original signature error = %v, want ErrInvalidSignature", err)
	}
	if _, err := ParseRefundRequest(tampered, signTestBody(tampered, key), key); !errors.Is(err, ErrInvalidMessage) {
		t.Fatalf("unknown event_type with valid signature error = %v, want ErrInvalidMessage", err)
	}

	paymentType := bytes.Replace(body, []byte(`"refund.succeeded"`), []byte(`"payment.succeeded"`), 1)
	if _, err := ParseRefundRequest(paymentType, signTestBody(paymentType, key), key); !errors.Is(err, ErrInvalidMessage) {
		t.Fatalf("payment event_type with valid signature error = %v, want ErrInvalidMessage", err)
	}
}

func TestParseRefundRequestSignatureDefense(t *testing.T) {
	t.Parallel()

	key := []byte(testKey)
	body := mustRefundMessageBody(t, testRefundMessage())
	valid := signTestBody(body, key)

	tests := []struct {
		name      string
		body      []byte
		signature string
		key       []byte
	}{
		{name: "missing signature", body: body, signature: "", key: key},
		{name: "wrong key", body: body, signature: signTestBody(body, []byte("other-key")), key: key},
		{name: "tampered body", body: append(append([]byte(nil), body...), ' '), signature: valid, key: key},
		{name: "uppercase digest", body: body, signature: "v1=" + strings.ToUpper(valid[len("v1="):]), key: key},
		{name: "wrong version prefix", body: body, signature: "v2=" + valid[len("v1="):], key: key},
		{name: "missing prefix", body: body, signature: valid[len("v1="):], key: key},
		{name: "short digest", body: body, signature: valid[:len(valid)-1], key: key},
		{name: "long digest", body: body, signature: valid + "0", key: key},
		{name: "trailing space", body: body, signature: valid + " ", key: key},
		{name: "empty key", body: body, signature: signTestBody(body, nil), key: nil},
	}

	for _, test := range tests {
		test := test
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			if _, err := ParseRefundRequest(test.body, test.signature, test.key); !errors.Is(err, ErrInvalidSignature) {
				t.Fatalf("error = %v, want ErrInvalidSignature", err)
			}
		})
	}
}

func TestParseRefundRequestStrictFields(t *testing.T) {
	t.Parallel()

	key := []byte(testKey)
	message := testRefundMessage()
	valid := refundTestJSON(
		message.EventType,
		message.NotificationID,
		message.PaymentID,
		message.RefundID,
		message.RefundOrderNo,
		message.Result,
	)
	without := func(name string) string {
		parts := map[string]string{
			"event_type":      fmt.Sprintf(`"event_type":%q`, message.EventType),
			"notification_id": fmt.Sprintf(`"notification_id":%q`, message.NotificationID),
			"payment_id":      fmt.Sprintf(`"payment_id":%q`, message.PaymentID),
			"refund_id":       fmt.Sprintf(`"refund_id":%q`, message.RefundID),
			"refund_order_no": fmt.Sprintf(`"refund_order_no":%q`, message.RefundOrderNo),
			"result":          fmt.Sprintf(`"result":%q`, message.Result),
		}
		body := valid
		part := parts[name]
		body = strings.Replace(body, ","+part, "", 1)
		if strings.Contains(body, part) {
			body = strings.Replace(body, part+",", "", 1)
		}
		body = strings.Replace(body, part, "", 1)
		return body
	}
	with := func(extra string) string {
		return strings.TrimSuffix(valid, "}") + "," + extra + "}"
	}
	duplicate := func(name, value string) string {
		return strings.TrimSuffix(valid, "}") + fmt.Sprintf(`,%q:%q}`, name, value)
	}

	tests := []struct {
		name string
		body []byte
	}{
		{name: "empty body", body: []byte("")},
		{name: "whitespace only", body: []byte(" \n\t")},
		{name: "top level array", body: []byte("[" + valid + "]")},
		{name: "top level string", body: []byte(`"refund"`)},
		{name: "top level null", body: []byte("null")},
		{name: "missing event type", body: []byte(without("event_type"))},
		{name: "missing notification id", body: []byte(without("notification_id"))},
		{name: "missing payment id", body: []byte(without("payment_id"))},
		{name: "missing refund id", body: []byte(without("refund_id"))},
		{name: "missing refund order no", body: []byte(without("refund_order_no"))},
		{name: "missing result", body: []byte(without("result"))},
		{name: "extra field", body: []byte(with(`"amount":"1"`))},
		{name: "duplicate event type", body: []byte(duplicate("event_type", message.EventType))},
		{name: "duplicate escaped event type", body: []byte(strings.TrimSuffix(valid, "}") + `,"\u0065vent_type":"` + message.EventType + `"}`)},
		{name: "duplicate notification id", body: []byte(duplicate("notification_id", message.NotificationID))},
		{name: "duplicate payment id", body: []byte(duplicate("payment_id", message.PaymentID))},
		{name: "duplicate refund id", body: []byte(duplicate("refund_id", message.RefundID))},
		{name: "duplicate refund order no", body: []byte(duplicate("refund_order_no", message.RefundOrderNo))},
		{name: "duplicate result", body: []byte(duplicate("result", message.Result))},
		{name: "empty notification id", body: []byte(refundTestJSON(message.EventType, "", message.PaymentID, message.RefundID, message.RefundOrderNo, message.Result))},
		{name: "numeric notification id", body: []byte(`{"event_type":` + fmt.Sprintf("%q", message.EventType) + `,"notification_id":7,"payment_id":` + fmt.Sprintf("%q", message.PaymentID) + `,"refund_id":` + fmt.Sprintf("%q", message.RefundID) + `,"refund_order_no":` + fmt.Sprintf("%q", message.RefundOrderNo) + `,"result":` + fmt.Sprintf("%q", message.Result) + `}`)},
		{name: "null event type", body: []byte(`{"event_type":null,"notification_id":` + fmt.Sprintf("%q", message.NotificationID) + `,"payment_id":` + fmt.Sprintf("%q", message.PaymentID) + `,"refund_id":` + fmt.Sprintf("%q", message.RefundID) + `,"refund_order_no":` + fmt.Sprintf("%q", message.RefundOrderNo) + `,"result":` + fmt.Sprintf("%q", message.Result) + `}`)},
		{name: "uppercase payment id", body: []byte(refundTestJSON(message.EventType, message.NotificationID, strings.ToUpper(message.PaymentID), message.RefundID, message.RefundOrderNo, message.Result))},
		{name: "invalid payment id", body: []byte(refundTestJSON(message.EventType, message.NotificationID, "not-a-uuid", message.RefundID, message.RefundOrderNo, message.Result))},
		{name: "numeric payment id", body: []byte(`{"event_type":` + fmt.Sprintf("%q", message.EventType) + `,"notification_id":` + fmt.Sprintf("%q", message.NotificationID) + `,"payment_id":42,"refund_id":` + fmt.Sprintf("%q", message.RefundID) + `,"refund_order_no":` + fmt.Sprintf("%q", message.RefundOrderNo) + `,"result":` + fmt.Sprintf("%q", message.Result) + `}`)},
		{name: "uppercase refund id", body: []byte(refundTestJSON(message.EventType, message.NotificationID, message.PaymentID, strings.ToUpper(message.RefundID), message.RefundOrderNo, message.Result))},
		{name: "invalid refund id", body: []byte(refundTestJSON(message.EventType, message.NotificationID, message.PaymentID, "not-a-uuid", message.RefundOrderNo, message.Result))},
		{name: "numeric refund id", body: []byte(`{"event_type":` + fmt.Sprintf("%q", message.EventType) + `,"notification_id":` + fmt.Sprintf("%q", message.NotificationID) + `,"payment_id":` + fmt.Sprintf("%q", message.PaymentID) + `,"refund_id":42,"refund_order_no":` + fmt.Sprintf("%q", message.RefundOrderNo) + `,"result":` + fmt.Sprintf("%q", message.Result) + `}`)},
		{name: "empty refund order no", body: []byte(refundTestJSON(message.EventType, message.NotificationID, message.PaymentID, message.RefundID, "", message.Result))},
		{name: "too long refund order no", body: []byte(refundTestJSON(message.EventType, message.NotificationID, message.PaymentID, message.RefundID, strings.Repeat("a", 65), message.Result))},
		{name: "invalid refund order character", body: []byte(refundTestJSON(message.EventType, message.NotificationID, message.PaymentID, message.RefundID, "refund/1", message.Result))},
		{name: "non ascii refund order no", body: []byte(refundTestJSON(message.EventType, message.NotificationID, message.PaymentID, message.RefundID, "退款-1", message.Result))},
		{name: "lowercase result", body: []byte(refundTestJSON(message.EventType, message.NotificationID, message.PaymentID, message.RefundID, message.RefundOrderNo, "succeeded"))},
		{name: "failed result", body: []byte(refundTestJSON(message.EventType, message.NotificationID, message.PaymentID, message.RefundID, message.RefundOrderNo, "FAILED"))},
		{name: "unknown result", body: []byte(refundTestJSON(message.EventType, message.NotificationID, message.PaymentID, message.RefundID, message.RefundOrderNo, "UNKNOWN"))},
		{name: "numeric result", body: []byte(`{"event_type":` + fmt.Sprintf("%q", message.EventType) + `,"notification_id":` + fmt.Sprintf("%q", message.NotificationID) + `,"payment_id":` + fmt.Sprintf("%q", message.PaymentID) + `,"refund_id":` + fmt.Sprintf("%q", message.RefundID) + `,"refund_order_no":` + fmt.Sprintf("%q", message.RefundOrderNo) + `,"result":1}`)},
		{name: "trailing garbage", body: []byte(valid + "{}")},
		{name: "invalid utf8", body: []byte("{\"event_type\":\"refund.succeeded\",\"notification_id\":\"bad\xff\",\"payment_id\":\"" + message.PaymentID + "\",\"refund_id\":\"" + message.RefundID + "\",\"refund_order_no\":\"" + message.RefundOrderNo + "\",\"result\":\"" + message.Result + "\"}")},
	}

	for _, test := range tests {
		test := test
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			signature := signTestBody(test.body, key)
			if _, err := ParseRefundRequest(test.body, signature, key); !errors.Is(err, ErrInvalidMessage) {
				t.Fatalf("error = %v, want ErrInvalidMessage", err)
			}
		})
	}
}

func TestParseRefundRequestBodySizeBoundary(t *testing.T) {
	t.Parallel()

	key := []byte(testKey)
	base := mustRefundMessageBody(t, testRefundMessage())
	if len(base) > maxMessageBytes {
		t.Fatalf("base refund body is already %d bytes", len(base))
	}
	atLimit := append(append([]byte(nil), base...), bytes.Repeat([]byte(" "), maxMessageBytes-len(base))...)
	if len(atLimit) != maxMessageBytes {
		t.Fatalf("boundary body length = %d, want %d", len(atLimit), maxMessageBytes)
	}
	if _, err := ParseRefundRequest(atLimit, signTestBody(atLimit, key), key); err != nil {
		t.Fatalf("ParseRefundRequest rejected the exact body limit: %v", err)
	}

	overLimit := append(append([]byte(nil), atLimit...), ' ')
	if _, err := ParseRefundRequest(overLimit, signTestBody(overLimit, key), key); !errors.Is(err, ErrInvalidMessage) {
		t.Fatalf("over-limit error = %v, want ErrInvalidMessage", err)
	}
}

func TestPaymentAndRefundParsersRemainStrictlySeparated(t *testing.T) {
	t.Parallel()

	key := []byte(testKey)
	payment := testMessage()
	paymentBody := mustMessageBody(t, payment)
	if _, err := ParseRequest(paymentBody, signTestBody(paymentBody, key), key); err != nil {
		t.Fatalf("existing payment parser rejected a valid payment body: %v", err)
	}
	if _, err := ParseRefundRequest(paymentBody, signTestBody(paymentBody, key), key); !errors.Is(err, ErrInvalidMessage) {
		t.Fatalf("refund parser accepted a payment body: %v", err)
	}

	refund := testRefundMessage()
	refundBody := mustRefundMessageBody(t, refund)
	if _, err := ParseRefundRequest(refundBody, signTestBody(refundBody, key), key); err != nil {
		t.Fatalf("refund parser rejected a valid refund body: %v", err)
	}
	if _, err := ParseRequest(refundBody, signTestBody(refundBody, key), key); !errors.Is(err, ErrInvalidMessage) {
		t.Fatalf("existing payment parser accepted a refund body: %v", err)
	}
}

func TestDeliveryRefundPostsStrictContractAndConfirms(t *testing.T) {
	t.Parallel()

	message := testRefundMessage()
	key := []byte(testKey)
	expectedSignature := signTestBody(mustRefundMessageBody(t, message), key)

	var (
		mu  sync.Mutex
		got struct {
			method      string
			path        string
			contentType string
			signature   string
			body        []byte
		}
	)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error("could not read refund request body")
		}
		mu.Lock()
		got.method = r.Method
		got.path = r.URL.Path
		got.contentType = r.Header.Get("Content-Type")
		got.signature = r.Header.Get(SignatureHeader)
		got.body = body
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(ackBody(message.NotificationID))
	}))
	defer server.Close()

	deadline := time.Now().Add(2 * time.Second)
	outcome, cancelled := deliverRefundAttempt(
		context.Background(),
		newTestHTTPClient(),
		Destination{URL: server.URL + "/refund", Key: key},
		message,
		deadline,
		time.Now,
	)
	if cancelled {
		t.Fatal("refund delivery reported cancellation")
	}
	if !outcome.Confirmed {
		t.Fatal("refund delivery was not confirmed")
	}
	if outcome.Failure != "" {
		t.Fatal("confirmed refund delivery reported a failure")
	}
	if outcome.FinishedAt.IsZero() || !outcome.FinishedAt.Before(deadline) {
		t.Fatal("confirmed refund delivery did not finish before the deadline")
	}

	mu.Lock()
	gotMethod := got.method
	gotPath := got.path
	gotContentType := got.contentType
	gotSignature := got.signature
	gotBody := append([]byte(nil), got.body...)
	mu.Unlock()

	if gotMethod != http.MethodPost {
		t.Fatal("refund request method is not POST")
	}
	if gotPath != "/refund" {
		t.Fatal("refund request path is not /refund")
	}
	if gotContentType != "application/json" {
		t.Fatal("refund request Content-Type is not application/json")
	}
	if !signaturePattern.MatchString(gotSignature) {
		t.Fatal("refund request signature does not match the required format")
	}
	if gotSignature != expectedSignature {
		t.Fatal("refund request signature does not match the expected message HMAC")
	}

	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write(gotBody)
	wantSignature := "v1=" + hex.EncodeToString(mac.Sum(nil))
	if gotSignature != wantSignature {
		t.Fatal("refund request signature does not cover the captured body bytes")
	}

	var fields map[string]json.RawMessage
	if err := json.Unmarshal(gotBody, &fields); err != nil {
		t.Fatal("refund request body is not a JSON object")
	}
	if len(fields) != 6 {
		t.Fatalf("refund request body has %d fields, want 6", len(fields))
	}
	for _, name := range []string{"event_type", "notification_id", "payment_id", "refund_id", "refund_order_no", "result"} {
		raw, ok := fields[name]
		if !ok {
			t.Fatalf("request body missing %q", name)
		}
		var value string
		if err := json.Unmarshal(raw, &value); err != nil {
			t.Fatalf("refund request field %q is not a string", name)
		}
	}

	var decoded RefundMessage
	if err := json.Unmarshal(gotBody, &decoded); err != nil {
		t.Fatal("could not decode sent refund message")
	}
	if decoded != message {
		t.Fatal("sent refund message fields differ from the expected message")
	}
}

func TestDeliveryRefundRejectsInvalidInputsWithoutSending(t *testing.T) {
	t.Parallel()

	key := []byte(testKey)
	future := func() time.Time { return time.Now().Add(2 * time.Second) }

	tests := []struct {
		name     string
		message  RefundMessage
		deadline time.Time
		dest     Destination
		want     Failure
	}{
		{
			name:     "invalid event type",
			message:  func() RefundMessage { m := testRefundMessage(); m.EventType = "payment.succeeded"; return m }(),
			deadline: future(),
			want:     FailureConfiguration,
		},
		{
			name: "oversized message",
			message: func() RefundMessage {
				m := testRefundMessage()
				m.NotificationID = strings.Repeat("x", maxMessageBytes+1)
				return m
			}(),
			deadline: future(),
			want:     FailureConfiguration,
		},
		{
			name:     "invalid destination",
			message:  testRefundMessage(),
			deadline: future(),
			dest:     Destination{URL: "http://example.com:18080/refund", Key: key},
			want:     FailureConfiguration,
		},
	}

	for _, test := range tests {
		test := test
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			var hits atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits.Add(1)
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write(ackBody(test.message.NotificationID))
			}))
			defer server.Close()

			destination := test.dest
			if destination.URL == "" {
				destination = Destination{URL: server.URL + "/refund", Key: key}
			}
			outcome, cancelled := deliverRefundAttempt(
				context.Background(),
				newTestHTTPClient(),
				destination,
				test.message,
				test.deadline,
				time.Now,
			)
			if cancelled {
				t.Fatal("refund delivery reported cancellation")
			}
			if outcome.Confirmed {
				t.Fatal("invalid refund input was confirmed")
			}
			if outcome.Failure != test.want {
				t.Fatalf("failure = %q, want %q", outcome.Failure, test.want)
			}
			if destination.URL == server.URL+"/refund" && hits.Load() != 0 {
				t.Fatalf("invalid refund input reached the receiver %d times", hits.Load())
			}
		})
	}
}

func TestDeliveryRefundDoesNotSendExpiredAttempt(t *testing.T) {
	t.Parallel()

	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(ackBody(testRefundMessage().NotificationID))
	}))
	defer server.Close()

	deadline := time.Now().Add(-time.Second)
	outcome, cancelled := deliverRefundAttempt(
		context.Background(),
		newTestHTTPClient(),
		Destination{URL: server.URL + "/refund", Key: []byte(testKey)},
		testRefundMessage(),
		deadline,
		time.Now,
	)
	if cancelled {
		t.Fatal("refund delivery reported cancellation")
	}
	if outcome.Confirmed {
		t.Fatal("expired refund attempt was confirmed")
	}
	if outcome.Failure != FailureTimeout {
		t.Fatalf("failure = %q, want %q", outcome.Failure, FailureTimeout)
	}
	if !outcome.FinishedAt.Equal(deadline) {
		t.Fatalf("finish time = %v, want original deadline %v", outcome.FinishedAt, deadline)
	}
	if hits.Load() != 0 {
		t.Fatalf("expired refund attempt reached the receiver %d times", hits.Load())
	}
}

func TestDeliveryRefundRejectsMismatchedAck(t *testing.T) {
	t.Parallel()

	message := testRefundMessage()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(ackBody(message.NotificationID + "-other"))
	}))
	defer server.Close()

	outcome, cancelled := deliverRefundAttempt(
		context.Background(),
		newTestHTTPClient(),
		Destination{URL: server.URL + "/refund", Key: []byte(testKey)},
		message,
		time.Now().Add(2*time.Second),
		time.Now,
	)
	if cancelled {
		t.Fatal("refund delivery reported cancellation")
	}
	if outcome.Confirmed {
		t.Fatal("mismatched refund acknowledgment was confirmed")
	}
	if outcome.Failure != FailureInvalidAck {
		t.Fatalf("failure = %q, want %q", outcome.Failure, FailureInvalidAck)
	}
}

func TestDeliveryRefundRejectsLateAck(t *testing.T) {
	t.Parallel()

	message := testRefundMessage()
	deadline := time.Now().Add(40 * time.Millisecond)
	client := &http.Client{
		Transport: refundRoundTripFunc(func(request *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body: &refundDelayedReadCloser{
					delay:  120 * time.Millisecond,
					reader: bytes.NewReader(ackBody(message.NotificationID)),
				},
				Request: request,
			}, nil
		}),
	}

	outcome, cancelled := deliverRefundAttempt(
		context.Background(),
		client,
		Destination{URL: "http://127.0.0.1:18080/refund", Key: []byte(testKey)},
		message,
		deadline,
		time.Now,
	)
	if cancelled {
		t.Fatal("refund delivery reported cancellation")
	}
	if outcome.Confirmed {
		t.Fatal("late refund acknowledgment was confirmed")
	}
	if outcome.Failure != FailureTimeout {
		t.Fatalf("failure = %q, want %q", outcome.Failure, FailureTimeout)
	}
	if !outcome.FinishedAt.Equal(deadline) {
		t.Fatalf("finish time = %v, want deadline %v", outcome.FinishedAt, deadline)
	}
}

type refundRoundTripFunc func(*http.Request) (*http.Response, error)

func (f refundRoundTripFunc) RoundTrip(request *http.Request) (*http.Response, error) {
	return f(request)
}

type refundDelayedReadCloser struct {
	delay  time.Duration
	reader *bytes.Reader
	slept  bool
}

func (r *refundDelayedReadCloser) Read(p []byte) (int, error) {
	if !r.slept {
		time.Sleep(r.delay)
		r.slept = true
	}
	return r.reader.Read(p)
}

func (r *refundDelayedReadCloser) Close() error {
	return nil
}

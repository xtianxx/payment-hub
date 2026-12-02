package notification

import (
	"errors"
	"fmt"
	"strings"
	"testing"
)

func TestParseRequestVerifiesExactRawBytes(t *testing.T) {
	t.Parallel()

	key := []byte(testKey)
	message := testMessage()
	body := []byte(" \n" + fmt.Sprintf(
		`{"notification_id":%q, "payment_id":%q, "business_order_no":%q, "result":%q}`,
		message.NotificationID, message.PaymentID, message.BusinessOrderNo, message.Result,
	) + "\n ")

	parsed, err := ParseRequest(body, signTestBody(body, key), key)
	if err != nil {
		t.Fatalf("ParseRequest rejected a valid signed body: %v", err)
	}
	if parsed != message {
		t.Fatalf("parsed = %+v, want %+v", parsed, message)
	}

	trimmed := []byte(strings.TrimSpace(string(body)))
	if _, err := ParseRequest(trimmed, signTestBody(body, key), key); !errors.Is(err, ErrInvalidSignature) {
		t.Fatalf("signature over different raw bytes error = %v, want ErrInvalidSignature", err)
	}
}

func TestParseRequestSignatureDefense(t *testing.T) {
	t.Parallel()

	key := []byte(testKey)
	body := mustMessageBody(t, testMessage())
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
			if _, err := ParseRequest(test.body, test.signature, test.key); !errors.Is(err, ErrInvalidSignature) {
				t.Fatalf("error = %v, want ErrInvalidSignature", err)
			}
		})
	}
}

func TestParseRequestBodyDefense(t *testing.T) {
	t.Parallel()

	key := []byte(testKey)
	message := testMessage()

	field := func(name, value string) string {
		return fmt.Sprintf(`{%q:%q}`, name, value)
	}
	allFields := fmt.Sprintf(
		`{"notification_id":%q,"payment_id":%q,"business_order_no":%q,"result":%q}`,
		message.NotificationID, message.PaymentID, message.BusinessOrderNo, message.Result,
	)

	tests := []struct {
		name string
		body []byte
	}{
		{name: "empty body", body: []byte("")},
		{name: "whitespace only", body: []byte(" \n\t")},
		{name: "top level array", body: []byte("[" + allFields + "]")},
		{name: "top level string", body: []byte(`"hello"`)},
		{name: "top level null", body: []byte("null")},
		{name: "missing notification id", body: []byte(field("payment_id", message.PaymentID))},
		{name: "missing payment id", body: []byte(field("notification_id", message.NotificationID))},
		{name: "missing result", body: []byte(fmt.Sprintf(
			`{"notification_id":%q,"payment_id":%q,"business_order_no":%q}`,
			message.NotificationID, message.PaymentID, message.BusinessOrderNo,
		))},
		{name: "extra field", body: []byte(fmt.Sprintf(
			`{"notification_id":%q,"payment_id":%q,"business_order_no":%q,"result":%q,"amount":"1"}`,
			message.NotificationID, message.PaymentID, message.BusinessOrderNo, message.Result,
		))},
		{name: "duplicate notification id", body: []byte(fmt.Sprintf(
			`{"notification_id":%q,"notification_id":%q,"payment_id":%q,"business_order_no":%q,"result":%q}`,
			message.NotificationID, message.NotificationID, message.PaymentID, message.BusinessOrderNo, message.Result,
		))},
		{name: "duplicate escaped notification id", body: []byte(fmt.Sprintf(
			`{"notification_id":%q,"\u006eotification_id":%q,"payment_id":%q,"business_order_no":%q,"result":%q}`,
			message.NotificationID, message.NotificationID, message.PaymentID, message.BusinessOrderNo, message.Result,
		))},
		{name: "empty notification id", body: []byte(fmt.Sprintf(
			`{"notification_id":"","payment_id":%q,"business_order_no":%q,"result":%q}`,
			message.PaymentID, message.BusinessOrderNo, message.Result,
		))},
		{name: "numeric notification id", body: []byte(fmt.Sprintf(
			`{"notification_id":7,"payment_id":%q,"business_order_no":%q,"result":%q}`,
			message.PaymentID, message.BusinessOrderNo, message.Result,
		))},
		{name: "null notification id", body: []byte(fmt.Sprintf(
			`{"notification_id":null,"payment_id":%q,"business_order_no":%q,"result":%q}`,
			message.PaymentID, message.BusinessOrderNo, message.Result,
		))},
		{name: "uppercase payment id", body: []byte(fmt.Sprintf(
			`{"notification_id":%q,"payment_id":%q,"business_order_no":%q,"result":%q}`,
			message.NotificationID, strings.ToUpper(message.PaymentID), message.BusinessOrderNo, message.Result,
		))},
		{name: "invalid payment id", body: []byte(fmt.Sprintf(
			`{"notification_id":%q,"payment_id":"not-a-uuid","business_order_no":%q,"result":%q}`,
			message.NotificationID, message.BusinessOrderNo, message.Result,
		))},
		{name: "numeric payment id", body: []byte(fmt.Sprintf(
			`{"notification_id":%q,"payment_id":42,"business_order_no":%q,"result":%q}`,
			message.NotificationID, message.BusinessOrderNo, message.Result,
		))},
		{name: "too long business order", body: []byte(fmt.Sprintf(
			`{"notification_id":%q,"payment_id":%q,"business_order_no":%q,"result":%q}`,
			message.NotificationID, message.PaymentID, strings.Repeat("a", 65), message.Result,
		))},
		{name: "invalid business order character", body: []byte(fmt.Sprintf(
			`{"notification_id":%q,"payment_id":%q,"business_order_no":"order/1","result":%q}`,
			message.NotificationID, message.PaymentID, message.Result,
		))},
		{name: "empty business order", body: []byte(fmt.Sprintf(
			`{"notification_id":%q,"payment_id":%q,"business_order_no":"","result":%q}`,
			message.NotificationID, message.PaymentID, message.Result,
		))},
		{name: "unknown result", body: []byte(fmt.Sprintf(
			`{"notification_id":%q,"payment_id":%q,"business_order_no":%q,"result":"UNKNOWN"}`,
			message.NotificationID, message.PaymentID, message.BusinessOrderNo,
		))},
		{name: "lowercase result", body: []byte(fmt.Sprintf(
			`{"notification_id":%q,"payment_id":%q,"business_order_no":%q,"result":"succeeded"}`,
			message.NotificationID, message.PaymentID, message.BusinessOrderNo,
		))},
		{name: "numeric result", body: []byte(fmt.Sprintf(
			`{"notification_id":%q,"payment_id":%q,"business_order_no":%q,"result":1}`,
			message.NotificationID, message.PaymentID, message.BusinessOrderNo,
		))},
		{name: "trailing garbage", body: []byte(allFields + "{}")},
		{name: "invalid utf8", body: []byte("{\"notification_id\":\"bad\xff\",\"payment_id\":\"" + message.PaymentID + "\",\"business_order_no\":\"" + message.BusinessOrderNo + "\",\"result\":\"" + message.Result + "\"}")},
		{name: "oversized body", body: []byte(allFields + strings.Repeat(" ", 1<<20))},
	}

	for _, test := range tests {
		test := test
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			signature := signTestBody(test.body, key)
			if _, err := ParseRequest(test.body, signature, key); !errors.Is(err, ErrInvalidMessage) {
				t.Fatalf("error = %v, want ErrInvalidMessage", err)
			}
		})
	}
}

func TestParseRequestAcceptsBothResultsWithoutCorrelation(t *testing.T) {
	t.Parallel()

	key := []byte(testKey)
	for _, result := range []string{"SUCCEEDED", "FAILED"} {
		result := result
		t.Run(result, func(t *testing.T) {
			t.Parallel()
			message := Message{
				NotificationID:  "notice-" + strings.ToLower(result),
				PaymentID:       "8b3e19bd-909a-467d-94c7-bf713984f03c",
				BusinessOrderNo: "ORDER-With_Case-1",
				Result:          result,
			}
			body := mustMessageBody(t, message)
			first, err := ParseRequest(body, signTestBody(body, key), key)
			if err != nil {
				t.Fatalf("first ParseRequest: %v", err)
			}
			second, err := ParseRequest(body, signTestBody(body, key), key)
			if err != nil {
				t.Fatalf("second ParseRequest: %v", err)
			}
			if first != message || second != message {
				t.Fatalf("parsed messages = %+v / %+v, want %+v", first, second, message)
			}
		})
	}
}

package notification

import (
	"bytes"
	"encoding/json"
	"io"
	"strings"
	"unicode/utf8"

	"payment-hub/internal/payment"
)

// RefundMessage is the exact six-string-field refund-success notification
// contract. Field order is stable for local encoding, but receivers must not
// rely on JSON key order or whitespace.
type RefundMessage struct {
	EventType      string `json:"event_type"`
	NotificationID string `json:"notification_id"`
	PaymentID      string `json:"payment_id"`
	RefundID       string `json:"refund_id"`
	RefundOrderNo  string `json:"refund_order_no"`
	Result         string `json:"result"`
}

// ParseRefundRequest verifies the v1 HMAC over the exact body bytes and then
// parses the strict six-field refund-success contract. It rejects unknown,
// duplicate, missing, or non-string fields, unknown event types, and invalid
// business values. It deliberately does not look up order correlation or keep
// deduplication state; those belong to the receiver.
func ParseRefundRequest(body []byte, signature string, key []byte) (RefundMessage, error) {
	if len(body) > maxMessageBytes {
		return RefundMessage{}, invalidMessage("body too large")
	}
	if err := verifySignature(body, signature, key); err != nil {
		return RefundMessage{}, err
	}
	if !utf8.Valid(body) {
		return RefundMessage{}, invalidMessage("body is not valid UTF-8")
	}

	message, err := decodeRefundMessage(body)
	if err != nil {
		return RefundMessage{}, err
	}
	if err := validateRefundMessage(message); err != nil {
		return RefundMessage{}, err
	}
	return message, nil
}

func decodeRefundMessage(body []byte) (RefundMessage, error) {
	if len(body) == 0 {
		return RefundMessage{}, invalidMessage("empty body")
	}

	decoder := json.NewDecoder(bytes.NewReader(body))
	token, err := decoder.Token()
	if err != nil {
		return RefundMessage{}, invalidMessage("body is not JSON")
	}
	if delim, ok := token.(json.Delim); !ok || delim != '{' {
		return RefundMessage{}, invalidMessage("body is not a JSON object")
	}

	var message RefundMessage
	seen := make(map[string]struct{}, 6)
	for decoder.More() {
		token, err := decoder.Token()
		if err != nil {
			return RefundMessage{}, invalidMessage("invalid object key")
		}
		key, ok := token.(string)
		if !ok {
			return RefundMessage{}, invalidMessage("invalid object key")
		}
		if _, duplicate := seen[key]; duplicate {
			return RefundMessage{}, invalidMessage("duplicate field")
		}
		seen[key] = struct{}{}

		var raw json.RawMessage
		if err := decoder.Decode(&raw); err != nil {
			return RefundMessage{}, invalidMessage("invalid field value")
		}

		switch key {
		case "event_type":
			message.EventType, err = decodeJSONString(raw)
		case "notification_id":
			message.NotificationID, err = decodeJSONString(raw)
		case "payment_id":
			message.PaymentID, err = decodeJSONString(raw)
		case "refund_id":
			message.RefundID, err = decodeJSONString(raw)
		case "refund_order_no":
			message.RefundOrderNo, err = decodeJSONString(raw)
		case "result":
			message.Result, err = decodeJSONString(raw)
		default:
			return RefundMessage{}, invalidMessage("unexpected field")
		}
		if err != nil {
			return RefundMessage{}, invalidMessage("field is not a string")
		}
	}

	token, err = decoder.Token()
	if err != nil {
		return RefundMessage{}, invalidMessage("unterminated object")
	}
	if delim, ok := token.(json.Delim); !ok || delim != '}' {
		return RefundMessage{}, invalidMessage("unterminated object")
	}
	if _, err := decoder.Token(); err != io.EOF {
		return RefundMessage{}, invalidMessage("trailing JSON data")
	}

	for _, required := range []string{
		"event_type",
		"notification_id",
		"payment_id",
		"refund_id",
		"refund_order_no",
		"result",
	} {
		if _, ok := seen[required]; !ok {
			return RefundMessage{}, invalidMessage("missing field")
		}
	}
	if len(seen) != 6 {
		return RefundMessage{}, invalidMessage("unexpected field count")
	}
	return message, nil
}

func validateRefundMessage(message RefundMessage) error {
	if message.EventType != "refund.succeeded" {
		return invalidMessage("event_type is not refund.succeeded")
	}
	if message.NotificationID == "" {
		return invalidMessage("empty notification_id")
	}
	if !utf8.ValidString(message.NotificationID) {
		return invalidMessage("notification_id is not valid UTF-8")
	}
	if payment.ValidateUUIDv4(message.PaymentID) != nil || message.PaymentID != strings.ToLower(message.PaymentID) {
		return invalidMessage("payment_id is not a lowercase UUIDv4")
	}
	if payment.ValidateUUIDv4(message.RefundID) != nil || message.RefundID != strings.ToLower(message.RefundID) {
		return invalidMessage("refund_id is not a lowercase UUIDv4")
	}
	if payment.ValidateBusinessOrderNo(message.RefundOrderNo) != nil {
		return invalidMessage("invalid refund_order_no")
	}
	if message.Result != "SUCCEEDED" {
		return invalidMessage("result is not SUCCEEDED")
	}
	return nil
}

package notification

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"unicode/utf8"

	"payment-hub/internal/payment"
)

// maxMessageBytes bounds both locally generated bodies and bodies accepted by
// ParseRequest. The contract has four short fields; anything larger is invalid.
const maxMessageBytes = 4096

var (
	ErrInvalidSignature   = errors.New("notification: invalid signature")
	ErrInvalidMessage     = errors.New("notification: invalid message")
	ErrInvalidDestination = errors.New("notification: invalid destination")
)

// ParseRequest verifies the v1 HMAC over the exact body bytes and then parses
// the four-field notification contract. It deliberately does not look up
// order correlation or keep deduplication state; those belong to the receiver.
func ParseRequest(body []byte, signature string, key []byte) (Message, error) {
	if len(body) > maxMessageBytes {
		return Message{}, invalidMessage("body too large")
	}
	if err := verifySignature(body, signature, key); err != nil {
		return Message{}, err
	}
	if !utf8.Valid(body) {
		return Message{}, invalidMessage("body is not valid UTF-8")
	}

	message, err := decodeMessage(body)
	if err != nil {
		return Message{}, err
	}
	if err := validateMessage(message); err != nil {
		return Message{}, err
	}
	return message, nil
}

func verifySignature(body []byte, signature string, key []byte) error {
	if len(key) == 0 {
		return ErrInvalidSignature
	}
	const prefix = "v1="
	if len(signature) != len(prefix)+sha256.Size*2 || !strings.HasPrefix(signature, prefix) {
		return ErrInvalidSignature
	}
	for i := len(prefix); i < len(signature); i++ {
		c := signature[i]
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return ErrInvalidSignature
		}
	}

	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write(body)
	want := prefix + hex.EncodeToString(mac.Sum(nil))
	if subtle.ConstantTimeCompare([]byte(signature), []byte(want)) != 1 {
		return ErrInvalidSignature
	}
	return nil
}

func decodeMessage(body []byte) (Message, error) {
	if len(body) == 0 {
		return Message{}, invalidMessage("empty body")
	}

	decoder := json.NewDecoder(bytes.NewReader(body))
	token, err := decoder.Token()
	if err != nil {
		return Message{}, invalidMessage("body is not JSON")
	}
	if delim, ok := token.(json.Delim); !ok || delim != '{' {
		return Message{}, invalidMessage("body is not a JSON object")
	}

	var message Message
	seen := make(map[string]struct{}, 4)
	for decoder.More() {
		token, err := decoder.Token()
		if err != nil {
			return Message{}, invalidMessage("invalid object key")
		}
		key, ok := token.(string)
		if !ok {
			return Message{}, invalidMessage("invalid object key")
		}
		if _, duplicate := seen[key]; duplicate {
			return Message{}, invalidMessage("duplicate field")
		}
		seen[key] = struct{}{}

		var raw json.RawMessage
		if err := decoder.Decode(&raw); err != nil {
			return Message{}, invalidMessage("invalid field value")
		}

		switch key {
		case "notification_id":
			message.NotificationID, err = decodeJSONString(raw)
		case "payment_id":
			message.PaymentID, err = decodeJSONString(raw)
		case "business_order_no":
			message.BusinessOrderNo, err = decodeJSONString(raw)
		case "result":
			message.Result, err = decodeJSONString(raw)
		default:
			return Message{}, invalidMessage("unexpected field")
		}
		if err != nil {
			return Message{}, invalidMessage("field is not a string")
		}
	}

	token, err = decoder.Token()
	if err != nil {
		return Message{}, invalidMessage("unterminated object")
	}
	if delim, ok := token.(json.Delim); !ok || delim != '}' {
		return Message{}, invalidMessage("unterminated object")
	}
	if _, err := decoder.Token(); err != io.EOF {
		return Message{}, invalidMessage("trailing JSON data")
	}

	for _, required := range []string{"notification_id", "payment_id", "business_order_no", "result"} {
		if _, ok := seen[required]; !ok {
			return Message{}, invalidMessage("missing field")
		}
	}
	if len(seen) != 4 {
		return Message{}, invalidMessage("unexpected field count")
	}
	return message, nil
}

func decodeJSONString(raw json.RawMessage) (string, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '"' {
		return "", errors.New("not a JSON string")
	}
	var value string
	if err := json.Unmarshal(trimmed, &value); err != nil {
		return "", err
	}
	return value, nil
}

func validateMessage(message Message) error {
	if message.NotificationID == "" {
		return invalidMessage("empty notification_id")
	}
	if !utf8.ValidString(message.NotificationID) {
		return invalidMessage("notification_id is not valid UTF-8")
	}
	if payment.ValidateUUIDv4(message.PaymentID) != nil || message.PaymentID != strings.ToLower(message.PaymentID) {
		return invalidMessage("payment_id is not a lowercase UUIDv4")
	}
	if payment.ValidateBusinessOrderNo(message.BusinessOrderNo) != nil {
		return invalidMessage("invalid business_order_no")
	}
	switch message.Result {
	case "SUCCEEDED", "FAILED":
	default:
		return invalidMessage("result is not a terminal result")
	}
	return nil
}

func invalidMessage(reason string) error {
	return fmt.Errorf("%w: %s", ErrInvalidMessage, reason)
}

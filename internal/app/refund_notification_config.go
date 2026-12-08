package app

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"unicode/utf8"

	"payment-hub/internal/notification"
	"payment-hub/internal/payment"
)

// refundNotificationDestinationsEnvName is the independent, documented
// environment value for refund-success notification delivery. It uses the same
// per-client JSON object shape as the payment notification value, but is read
// separately and is never inferred from PAYMENT_HUB_NOTIFICATION_DESTINATIONS.
//
// Example:
//
//	PAYMENT_HUB_REFUND_NOTIFICATION_DESTINATIONS='{"client-a":{"url":"http://127.0.0.1:18082/refund","key":"fake-refund-notify-key-a"}}'
//
// Each entry requires url. The optional key may be omitted (or left empty) only
// when the same client already has a checked payment notification key; that key
// is then reused. When present, the key must be HMAC-SHA256-equivalent to the
// same client's payment notification key if one exists. A key may never be
// shared with another client across either notification type or with the
// payment API key.
const refundNotificationDestinationsEnvName = "PAYMENT_HUB_REFUND_NOTIFICATION_DESTINATIONS"

// errRefundNotificationConfig is deliberately value-free. Configuration
// failures must never echo a destination URL, notification key, or payment API
// key.
var errRefundNotificationConfig = errors.New("app: invalid refund notification configuration")

// refundNotificationConfig holds only enabled, already-validated refund
// destinations. The destination keys are sensitive and are never serialized or
// formatted.
type refundNotificationConfig struct {
	destinations map[string]notification.Destination
}

// LoadRefundNotificationConfig reads the single refund destination object
// through the injected lookup. Missing, empty, and "{}" values mean disabled.
// The checked payment configuration is used only to enforce the shared
// per-client notification key and cross-type isolation rules; it is not
// modified and no payment address is ever used as a refund fallback.
//
// When any client is configured, every refund entry is validated: the client id
// must be valid, the URL must be the literal http loopback form with an
// explicit port, and an effective notification key must be present. A missing
// refund key is allowed only when the same client already has a payment
// notification key; an explicitly supplied key must match that key under
// HMAC-SHA256 normalization. All failures return the same value-free sentinel.
func LoadRefundNotificationConfig(lookup func(string) (string, bool), paymentConfig notificationConfig, paymentAPIKey string) (refundNotificationConfig, error) {
	if lookup == nil {
		return refundNotificationConfig{}, errRefundNotificationConfig
	}
	value, ok := lookup(refundNotificationDestinationsEnvName)
	if !ok || strings.TrimSpace(value) == "" {
		return refundNotificationConfig{}, nil
	}
	config, err := parseRefundNotificationDestinations(value, paymentConfig, paymentAPIKey)
	if err != nil {
		return refundNotificationConfig{}, errRefundNotificationConfig
	}
	return config, nil
}

func parseRefundNotificationDestinations(value string, paymentConfig notificationConfig, paymentAPIKey string) (refundNotificationConfig, error) {
	if !utf8.ValidString(value) {
		return refundNotificationConfig{}, errRefundNotificationConfig
	}
	decoder := json.NewDecoder(strings.NewReader(value))

	token, err := decoder.Token()
	if err != nil {
		return refundNotificationConfig{}, errRefundNotificationConfig
	}
	if delimiter, ok := token.(json.Delim); !ok || delimiter != '{' {
		return refundNotificationConfig{}, errRefundNotificationConfig
	}

	destinations := make(map[string]notification.Destination)
	paymentKeyMaterial := notificationHMACKeyMaterial([]byte(paymentAPIKey))
	hasPaymentAPIKey := paymentAPIKey != ""
	var refundKeyMaterials [][sha256.BlockSize]byte
	for decoder.More() {
		token, err = decoder.Token()
		if err != nil {
			return refundNotificationConfig{}, errRefundNotificationConfig
		}
		clientID, ok := token.(string)
		if !ok || payment.ValidateClientID(clientID) != nil {
			return refundNotificationConfig{}, errRefundNotificationConfig
		}
		if _, exists := destinations[clientID]; exists {
			return refundNotificationConfig{}, errRefundNotificationConfig
		}

		entry, err := decodeRefundNotificationEntry(decoder)
		if err != nil {
			return refundNotificationConfig{}, errRefundNotificationConfig
		}

		paymentDestination, hasPaymentDestination := paymentConfig.destinations[clientID]
		paymentKeyAvailable := hasPaymentDestination && len(paymentDestination.Key) > 0

		key := []byte(entry.key)
		if len(key) == 0 {
			// A refund-only client must supply its own key. A client that
			// already has a payment notification key may safely reuse it, but
			// keys from other clients are never borrowed.
			if !paymentKeyAvailable {
				return refundNotificationConfig{}, errRefundNotificationConfig
			}
			key = append([]byte(nil), paymentDestination.Key...)
		}

		keyMaterial := notificationHMACKeyMaterial(key)
		if hasPaymentAPIKey && notificationKeyMaterialEqual(paymentKeyMaterial, keyMaterial) {
			return refundNotificationConfig{}, errRefundNotificationConfig
		}
		if len(entry.key) > 0 && paymentKeyAvailable &&
			!notificationKeyMaterialEqual(notificationHMACKeyMaterial(paymentDestination.Key), keyMaterial) {
			return refundNotificationConfig{}, errRefundNotificationConfig
		}
		for paymentClientID, destination := range paymentConfig.destinations {
			if paymentClientID == clientID || len(destination.Key) == 0 {
				continue
			}
			if notificationKeyMaterialEqual(notificationHMACKeyMaterial(destination.Key), keyMaterial) {
				return refundNotificationConfig{}, errRefundNotificationConfig
			}
		}
		for _, refundMaterial := range refundKeyMaterials {
			if notificationKeyMaterialEqual(refundMaterial, keyMaterial) {
				return refundNotificationConfig{}, errRefundNotificationConfig
			}
		}

		destination := notification.Destination{URL: entry.url, Key: key}
		if err := notification.ValidateDestination(destination); err != nil {
			return refundNotificationConfig{}, errRefundNotificationConfig
		}

		refundKeyMaterials = append(refundKeyMaterials, keyMaterial)
		destinations[clientID] = destination
	}

	token, err = decoder.Token()
	if err != nil {
		return refundNotificationConfig{}, errRefundNotificationConfig
	}
	if delimiter, ok := token.(json.Delim); !ok || delimiter != '}' {
		return refundNotificationConfig{}, errRefundNotificationConfig
	}
	if _, err := decoder.Token(); err != io.EOF {
		return refundNotificationConfig{}, errRefundNotificationConfig
	}

	return refundNotificationConfig{destinations: destinations}, nil
}

type refundNotificationDestinationEntry struct {
	url string
	key string
}

func decodeRefundNotificationEntry(decoder *json.Decoder) (refundNotificationDestinationEntry, error) {
	token, err := decoder.Token()
	if err != nil {
		return refundNotificationDestinationEntry{}, errRefundNotificationConfig
	}
	if delimiter, ok := token.(json.Delim); !ok || delimiter != '{' {
		return refundNotificationDestinationEntry{}, errRefundNotificationConfig
	}

	var entry refundNotificationDestinationEntry
	seen := make(map[string]bool, 2)
	for decoder.More() {
		token, err = decoder.Token()
		if err != nil {
			return refundNotificationDestinationEntry{}, errRefundNotificationConfig
		}
		name, ok := token.(string)
		if !ok || seen[name] {
			return refundNotificationDestinationEntry{}, errRefundNotificationConfig
		}
		switch name {
		case "url", "key":
		default:
			return refundNotificationDestinationEntry{}, errRefundNotificationConfig
		}
		seen[name] = true

		token, err = decoder.Token()
		if err != nil {
			return refundNotificationDestinationEntry{}, errRefundNotificationConfig
		}
		value, ok := token.(string)
		if !ok {
			return refundNotificationDestinationEntry{}, errRefundNotificationConfig
		}
		switch name {
		case "url":
			entry.url = value
		case "key":
			entry.key = value
		}
	}

	token, err = decoder.Token()
	if err != nil {
		return refundNotificationDestinationEntry{}, errRefundNotificationConfig
	}
	if delimiter, ok := token.(json.Delim); !ok || delimiter != '}' {
		return refundNotificationDestinationEntry{}, errRefundNotificationConfig
	}
	if !seen["url"] {
		return refundNotificationDestinationEntry{}, errRefundNotificationConfig
	}
	return entry, nil
}

// Enabled reports whether at least one client has a usable refund destination.
func (config refundNotificationConfig) Enabled() bool {
	return len(config.destinations) > 0
}

// EnabledForClient reports whether this client is configured for refund
// delivery. It is used as the persistence gate so disabled and unknown clients
// never form refund notifications.
func (config refundNotificationConfig) EnabledForClient(clientID string) bool {
	_, ok := config.destinations[clientID]
	return ok
}

// Lookup returns a copy of the refund destination for the given client. The
// worker receives no mutable alias into the validated configuration.
func (config refundNotificationConfig) Lookup(clientID string) (notification.Destination, bool) {
	destination, ok := config.destinations[clientID]
	if !ok {
		return notification.Destination{}, false
	}
	destination.Key = append([]byte(nil), destination.Key...)
	return destination, true
}

// String and GoString keep accidental diagnostics value-free even if the
// configuration is formatted with %v or %#v.
func (config refundNotificationConfig) String() string {
	if !config.Enabled() {
		return "refund notification destinations disabled"
	}
	return fmt.Sprintf("refund notification destinations enabled for %d client(s)", len(config.destinations))
}

func (config refundNotificationConfig) GoString() string {
	return config.String()
}

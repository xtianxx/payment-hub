package app

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"unicode/utf8"

	"payment-hub/internal/notification"
	"payment-hub/internal/payment"
)

// notificationDestinationsEnvName is the single documented environment value
// for per-client notification delivery. It contains one JSON object keyed by
// client_id. An unavailable, empty or empty-object value disables all
// notification delivery without changing any existing payment or query
// configuration.
//
// Example:
//
//	PAYMENT_HUB_NOTIFICATION_DESTINATIONS='{"client-a":{"url":"http://127.0.0.1:18080/notify","key":"fake-notify-key-a"}}'
//
// Each value must contain exactly url and key. Multiple enabled clients are
// allowed; their keys must be distinct under HMAC-SHA256 normalization and must
// not be equivalent to the payment API key.
const notificationDestinationsEnvName = "PAYMENT_HUB_NOTIFICATION_DESTINATIONS"

// errNotificationConfig is deliberately value-free. Configuration failures
// must never echo a destination URL, notification key, or payment API key.
var errNotificationConfig = errors.New("app: invalid notification configuration")

// notificationConfig holds only enabled, already-validated destinations. The
// destination keys are sensitive and are never serialized or formatted.
type notificationConfig struct {
	destinations map[string]notification.Destination
}

// LoadNotificationConfig reads the single notification destination object
// through the injected lookup. Missing, empty, and "{}" values mean disabled.
// When any client is configured, every entry is validated: the client id must
// be valid, the URL must be the literal http loopback form with an explicit
// port, and the notification key must be non-empty and not HMAC-SHA256-
// equivalent to another enabled client's key or the existing payment API key.
// All failures return the same value-free sentinel.
func LoadNotificationConfig(lookup func(string) (string, bool), paymentAPIKey string) (notificationConfig, error) {
	if lookup == nil {
		return notificationConfig{}, errNotificationConfig
	}
	value, ok := lookup(notificationDestinationsEnvName)
	if !ok || strings.TrimSpace(value) == "" {
		return notificationConfig{}, nil
	}
	config, err := parseNotificationDestinations(value, paymentAPIKey)
	if err != nil {
		return notificationConfig{}, errNotificationConfig
	}
	return config, nil
}

func parseNotificationDestinations(value, paymentAPIKey string) (notificationConfig, error) {
	if !utf8.ValidString(value) {
		return notificationConfig{}, errNotificationConfig
	}
	decoder := json.NewDecoder(strings.NewReader(value))

	token, err := decoder.Token()
	if err != nil {
		return notificationConfig{}, errNotificationConfig
	}
	if delimiter, ok := token.(json.Delim); !ok || delimiter != '{' {
		return notificationConfig{}, errNotificationConfig
	}

	destinations := make(map[string]notification.Destination)
	paymentKeyMaterial := notificationHMACKeyMaterial([]byte(paymentAPIKey))
	hasPaymentAPIKey := paymentAPIKey != ""
	var enabledKeyMaterials [][sha256.BlockSize]byte
	for decoder.More() {
		token, err = decoder.Token()
		if err != nil {
			return notificationConfig{}, errNotificationConfig
		}
		clientID, ok := token.(string)
		if !ok || payment.ValidateClientID(clientID) != nil {
			return notificationConfig{}, errNotificationConfig
		}
		if _, exists := destinations[clientID]; exists {
			return notificationConfig{}, errNotificationConfig
		}

		entry, err := decodeNotificationEntry(decoder)
		if err != nil {
			return notificationConfig{}, errNotificationConfig
		}

		key := []byte(entry.key)
		if len(key) == 0 {
			return notificationConfig{}, errNotificationConfig
		}
		keyMaterial := notificationHMACKeyMaterial(key)
		if hasPaymentAPIKey && notificationKeyMaterialEqual(paymentKeyMaterial, keyMaterial) {
			return notificationConfig{}, errNotificationConfig
		}
		for _, enabledMaterial := range enabledKeyMaterials {
			if notificationKeyMaterialEqual(enabledMaterial, keyMaterial) {
				return notificationConfig{}, errNotificationConfig
			}
		}

		destination := notification.Destination{URL: entry.url, Key: key}
		if err := notification.ValidateDestination(destination); err != nil {
			return notificationConfig{}, errNotificationConfig
		}

		enabledKeyMaterials = append(enabledKeyMaterials, keyMaterial)
		destinations[clientID] = destination
	}

	token, err = decoder.Token()
	if err != nil {
		return notificationConfig{}, errNotificationConfig
	}
	if delimiter, ok := token.(json.Delim); !ok || delimiter != '}' {
		return notificationConfig{}, errNotificationConfig
	}
	if _, err := decoder.Token(); err != io.EOF {
		return notificationConfig{}, errNotificationConfig
	}

	return notificationConfig{destinations: destinations}, nil
}

type notificationDestinationEntry struct {
	url string
	key string
}

func decodeNotificationEntry(decoder *json.Decoder) (notificationDestinationEntry, error) {
	token, err := decoder.Token()
	if err != nil {
		return notificationDestinationEntry{}, errNotificationConfig
	}
	if delimiter, ok := token.(json.Delim); !ok || delimiter != '{' {
		return notificationDestinationEntry{}, errNotificationConfig
	}

	var entry notificationDestinationEntry
	seen := make(map[string]bool, 2)
	for decoder.More() {
		token, err = decoder.Token()
		if err != nil {
			return notificationDestinationEntry{}, errNotificationConfig
		}
		name, ok := token.(string)
		if !ok || seen[name] {
			return notificationDestinationEntry{}, errNotificationConfig
		}
		switch name {
		case "url", "key":
		default:
			return notificationDestinationEntry{}, errNotificationConfig
		}
		seen[name] = true

		token, err = decoder.Token()
		if err != nil {
			return notificationDestinationEntry{}, errNotificationConfig
		}
		value, ok := token.(string)
		if !ok {
			return notificationDestinationEntry{}, errNotificationConfig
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
		return notificationDestinationEntry{}, errNotificationConfig
	}
	if delimiter, ok := token.(json.Delim); !ok || delimiter != '}' {
		return notificationDestinationEntry{}, errNotificationConfig
	}
	if !seen["url"] || !seen["key"] {
		return notificationDestinationEntry{}, errNotificationConfig
	}
	return entry, nil
}

// Enabled reports whether at least one client has a usable destination.
func (config notificationConfig) Enabled() bool {
	return len(config.destinations) > 0
}

// EnabledForClient reports whether this client is configured for delivery. It
// is used as the persistence gate so disabled and unknown clients keep their
// existing payment behavior.
func (config notificationConfig) EnabledForClient(clientID string) bool {
	_, ok := config.destinations[clientID]
	return ok
}

// Lookup returns a copy of the destination for the given client. The worker
// receives no mutable alias into the validated configuration.
func (config notificationConfig) Lookup(clientID string) (notification.Destination, bool) {
	destination, ok := config.destinations[clientID]
	if !ok {
		return notification.Destination{}, false
	}
	destination.Key = append([]byte(nil), destination.Key...)
	return destination, true
}

// String and GoString keep accidental diagnostics value-free even if the
// configuration is formatted with %v or %#v.
func (config notificationConfig) String() string {
	if !config.Enabled() {
		return "notification destinations disabled"
	}
	return fmt.Sprintf("notification destinations enabled for %d client(s)", len(config.destinations))
}

func (config notificationConfig) GoString() string {
	return config.String()
}

// notificationHMACKeyMaterial returns the fixed-size key block used by
// HMAC-SHA256. A key longer than the block size is first reduced with SHA-256;
// every key is then zero-padded to the block size. Comparing these blocks
// rejects keys that are byte-for-byte different but produce the same HMAC key.
func notificationHMACKeyMaterial(key []byte) [sha256.BlockSize]byte {
	var material [sha256.BlockSize]byte
	if len(key) > sha256.BlockSize {
		digest := sha256.Sum256(key)
		copy(material[:], digest[:])
		return material
	}
	copy(material[:], key)
	return material
}

func notificationKeyMaterialEqual(first, second [sha256.BlockSize]byte) bool {
	return subtle.ConstantTimeCompare(first[:], second[:]) == 1
}

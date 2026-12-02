package app

import (
	"crypto/sha256"
	"fmt"
	"strings"
	"testing"
)

const (
	notificationConfigTestAPIKey = "FAKE-payment-api-key.9~a+/b=="
	notificationConfigTestKeyA   = "FAKE-notification-key-A"
	notificationConfigTestKeyB   = "FAKE-notification-key-B"
	notificationConfigTestCanary = "FAKE_NOTIFICATION_CONFIG_CANARY"
)

func notificationConfigTestLookup(value string, present bool) (func(string) (string, bool), *[]string) {
	asked := make([]string, 0, 1)
	lookup := func(name string) (string, bool) {
		asked = append(asked, name)
		if !present {
			return "", false
		}
		return value, true
	}
	return lookup, &asked
}

func notificationConfigTestLoad(t *testing.T, value string, present bool, apiKey string) (notificationConfig, error, []string) {
	t.Helper()
	lookup, asked := notificationConfigTestLookup(value, present)
	config, err := LoadNotificationConfig(lookup, apiKey)
	return config, err, *asked
}

func TestLoadNotificationConfigDisabled(t *testing.T) {
	cases := []struct {
		name    string
		value   string
		present bool
	}{
		{name: "unset"},
		{name: "empty", present: true},
		{name: "spaces", value: "   ", present: true},
		{name: "empty object", value: "{}", present: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			config, err, asked := notificationConfigTestLoad(t, tc.value, tc.present, notificationConfigTestAPIKey)
			if err != nil {
				t.Fatalf("disabled notification configuration was rejected")
			}
			if config.Enabled() {
				t.Fatal("disabled notification configuration reported enabled")
			}
			if config.EnabledForClient("client-a") {
				t.Fatal("disabled notification configuration enabled a client")
			}
			if _, ok := config.Lookup("client-a"); ok {
				t.Fatal("disabled notification configuration produced a destination")
			}
			if len(asked) != 1 || asked[0] != notificationDestinationsEnvName {
				t.Fatal("notification configuration read names outside the single documented environment value")
			}
		})
	}
}

func TestLoadNotificationConfigValidDestinations(t *testing.T) {
	value := `{
		"client-a": {"url": "http://127.0.0.1:18080/notify", "key": "` + notificationConfigTestKeyA + `"},
		"client-b": {"url": "http://[::1]:18081/notify", "key": "` + notificationConfigTestKeyB + `"}
	}`
	config, err, asked := notificationConfigTestLoad(t, value, true, notificationConfigTestAPIKey)
	if err != nil {
		t.Fatalf("valid notification configuration was rejected")
	}
	if !config.Enabled() {
		t.Fatal("valid notification configuration reported disabled")
	}
	for clientID, wantURL := range map[string]string{
		"client-a": "http://127.0.0.1:18080/notify",
		"client-b": "http://[::1]:18081/notify",
	} {
		if !config.EnabledForClient(clientID) {
			t.Fatalf("configured client was not enabled")
		}
		destination, ok := config.Lookup(clientID)
		if !ok {
			t.Fatalf("configured client did not produce a destination")
		}
		if destination.URL != wantURL {
			t.Fatalf("configured destination URL was not preserved")
		}
		if len(destination.Key) == 0 {
			t.Fatalf("configured destination key was empty")
		}
	}
	if config.EnabledForClient("client-c") {
		t.Fatal("unknown client was enabled")
	}
	if len(asked) != 1 || asked[0] != notificationDestinationsEnvName {
		t.Fatal("notification configuration read names outside the single documented environment value")
	}

	// A worker must not be able to mutate the validated configuration through
	// the returned key slice.
	destination, _ := config.Lookup("client-a")
	destination.Key[0] = 'X'
	again, _ := config.Lookup("client-a")
	if string(again.Key) != notificationConfigTestKeyA {
		t.Fatal("notification destination lookup exposed a mutable key alias")
	}

	// Formatting the configuration must not reveal destinations or keys.
	for _, formatted := range []string{
		fmt.Sprintf("%v", config),
		fmt.Sprintf("%+v", config),
		fmt.Sprintf("%#v", config),
	} {
		if strings.Contains(formatted, notificationConfigTestKeyA) ||
			strings.Contains(formatted, notificationConfigTestKeyB) ||
			strings.Contains(formatted, "127.0.0.1") ||
			strings.Contains(formatted, "::1") {
			t.Fatal("formatted notification configuration exposed a sensitive value")
		}
	}
}

func TestLoadNotificationConfigRejectsInvalidDestinations(t *testing.T) {
	validA := `{"url":"http://127.0.0.1:18080/notify","key":"` + notificationConfigTestKeyA + `"}`
	validB := `{"url":"http://[::1]:18081/notify","key":"` + notificationConfigTestKeyB + `"}`

	cases := []struct {
		name   string
		value  string
		apiKey string
	}{
		{name: "malformed JSON", value: `not-json`},
		{name: "top-level null", value: `null`},
		{name: "top-level array", value: `[]`},
		{name: "trailing JSON", value: `{} {}`},
		{name: "invalid client id", value: `{"bad.client":` + validA + `}`},
		{name: "duplicate client key", value: `{"client-a":` + validA + `,"client-a":` + validB + `}`},
		{name: "unknown entry field", value: `{"client-a":{"url":"http://127.0.0.1:18080/notify","key":"` + notificationConfigTestKeyA + `","extra":"x"}}`},
		{name: "duplicate entry field", value: `{"client-a":{"url":"http://127.0.0.1:18080/notify","url":"http://127.0.0.1:18081/notify","key":"` + notificationConfigTestKeyA + `"}}`},
		{name: "missing key", value: `{"client-a":{"url":"http://127.0.0.1:18080/notify"}}`},
		{name: "missing url", value: `{"client-a":{"key":"` + notificationConfigTestKeyA + `"}}`},
		{name: "non-string url", value: `{"client-a":{"url":42,"key":"` + notificationConfigTestKeyA + `"}}`},
		{name: "empty key", value: `{"client-a":{"url":"http://127.0.0.1:18080/notify","key":""}}`},
		{name: "duplicate key across clients", value: `{"client-a":` + validA + `,"client-b":{"url":"http://127.0.0.1:18081/notify","key":"` + notificationConfigTestKeyA + `"}}`},
		{name: "HMAC-normalized duplicate across clients", value: `{"client-a":{"url":"http://127.0.0.1:18080/notify","key":"` + notificationConfigTestKeyA + `"},"client-b":{"url":"http://127.0.0.1:18081/notify","key":"` + notificationConfigTestKeyA + `\u0000"}}`},
		{name: "payment API key reuse", value: `{"client-a":` + validA + `}`, apiKey: notificationConfigTestKeyA},
		{name: "HMAC-normalized payment API key reuse", value: `{"client-a":{"url":"http://127.0.0.1:18080/notify","key":"` + notificationConfigTestKeyA + `\u0000"}}`, apiKey: notificationConfigTestKeyA},
		{name: "external host", value: `{"client-a":{"url":"http://example.com:18080/notify","key":"` + notificationConfigTestKeyA + `"}}`},
		{name: "https", value: `{"client-a":{"url":"https://127.0.0.1:18080/notify","key":"` + notificationConfigTestKeyA + `"}}`},
		{name: "hostname loopback", value: `{"client-a":{"url":"http://localhost:18080/notify","key":"` + notificationConfigTestKeyA + `"}}`},
		{name: "other IPv4 loopback", value: `{"client-a":{"url":"http://127.0.0.2:18080/notify","key":"` + notificationConfigTestKeyA + `"}}`},
		{name: "wildcard IPv4", value: `{"client-a":{"url":"http://0.0.0.0:18080/notify","key":"` + notificationConfigTestKeyA + `"}}`},
		{name: "external IPv6", value: `{"client-a":{"url":"http://[2001:db8::1]:18080/notify","key":"` + notificationConfigTestKeyA + `"}}`},
		{name: "missing port", value: `{"client-a":{"url":"http://127.0.0.1/notify","key":"` + notificationConfigTestKeyA + `"}}`},
		{name: "zero port", value: `{"client-a":{"url":"http://127.0.0.1:0/notify","key":"` + notificationConfigTestKeyA + `"}}`},
		{name: "overflow port", value: `{"client-a":{"url":"http://127.0.0.1:65536/notify","key":"` + notificationConfigTestKeyA + `"}}`},
		{name: "user info", value: `{"client-a":{"url":"http://user:pass@127.0.0.1:18080/notify","key":"` + notificationConfigTestKeyA + `"}}`},
		{name: "query", value: `{"client-a":{"url":"http://127.0.0.1:18080/notify?next=1","key":"` + notificationConfigTestKeyA + `"}}`},
		{name: "fragment", value: `{"client-a":{"url":"http://127.0.0.1:18080/notify#fragment","key":"` + notificationConfigTestKeyA + `"}}`},
		{name: "empty path", value: `{"client-a":{"url":"http://127.0.0.1:18080","key":"` + notificationConfigTestKeyA + `"}}`},
		{name: "IPv6 missing port", value: `{"client-a":{"url":"http://[::1]/notify","key":"` + notificationConfigTestKeyA + `"}}`},
		{name: "IPv6 zone", value: `{"client-a":{"url":"http://[::1%25lo]:18080/notify","key":"` + notificationConfigTestKeyA + `"}}`},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			apiKey := notificationConfigTestAPIKey
			if tc.apiKey != "" {
				apiKey = tc.apiKey
			}
			_, err, _ := notificationConfigTestLoad(t, tc.value, true, apiKey)
			if err == nil {
				t.Fatal("invalid notification configuration was accepted")
			}
			for _, sensitive := range []string{
				notificationConfigTestKeyA,
				notificationConfigTestKeyB,
				notificationConfigTestAPIKey,
				"127.0.0.1",
				"::1",
				"example.com",
				notificationConfigTestCanary,
			} {
				if strings.Contains(err.Error(), sensitive) {
					t.Fatal("notification configuration error echoed a sensitive value")
				}
			}
		})
	}
}

func TestLoadNotificationConfigNilLookup(t *testing.T) {
	if _, err := LoadNotificationConfig(nil, notificationConfigTestAPIKey); err == nil {
		t.Fatal("nil lookup was accepted")
	}
}

// Synthetic defensive coverage: keys that look different but normalize to the
// same HMAC-SHA256 key block must be treated as the same secret.
func TestNotificationHMACKeyMaterialNormalizesBlockKeys(t *testing.T) {
	longKey := []byte(strings.Repeat("synthetic-hmac-key-", sha256.BlockSize))
	digest := sha256.Sum256(longKey)
	if notificationHMACKeyMaterial(longKey) != notificationHMACKeyMaterial(digest[:]) {
		t.Fatal("long key and its synthetic digest did not normalize to the same HMAC key block")
	}

	base := []byte("synthetic-zero-padded-key")
	padded := append(append([]byte(nil), base...), 0)
	if notificationHMACKeyMaterial(base) != notificationHMACKeyMaterial(padded) {
		t.Fatal("zero-padded key did not normalize to the same HMAC key block")
	}

	if notificationHMACKeyMaterial([]byte("synthetic-key-one")) == notificationHMACKeyMaterial([]byte("synthetic-key-two")) {
		t.Fatal("distinct synthetic keys normalized to the same HMAC key block")
	}
}

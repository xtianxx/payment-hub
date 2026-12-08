package app

import (
	"fmt"
	"strings"
	"testing"
)

const (
	refundNotificationConfigTestEnvName = "PAYMENT_HUB_REFUND_NOTIFICATION_DESTINATIONS"
	refundNotificationConfigTestAPIKey  = "FAKE-refund-payment-api-key.7~c+/d=="
	refundNotificationConfigTestKeyA    = "FAKE-refund-notification-key-A"
	refundNotificationConfigTestKeyB    = "FAKE-refund-notification-key-B"
	refundNotificationConfigTestKeyC    = "FAKE-refund-notification-key-C"
	refundNotificationConfigTestCanary  = "FAKE_REFUND_NOTIFICATION_CONFIG_CANARY"
)

type refundNotificationConfigTestEnv struct {
	values map[string]string
	asked  []string
}

func (env *refundNotificationConfigTestEnv) lookup(name string) (string, bool) {
	env.asked = append(env.asked, name)
	value, ok := env.values[name]
	return value, ok
}

func refundNotificationConfigTestLoadPayment(t *testing.T, value string, present bool, apiKey string) notificationConfig {
	t.Helper()
	lookup := func(name string) (string, bool) {
		if !present || name != notificationDestinationsEnvName {
			return "", false
		}
		return value, true
	}
	config, err := LoadNotificationConfig(lookup, apiKey)
	if err != nil {
		t.Fatal("test payment notification configuration was rejected")
	}
	return config
}

func refundNotificationConfigTestLoad(t *testing.T, env *refundNotificationConfigTestEnv, paymentConfig notificationConfig, apiKey string) (refundNotificationConfig, error) {
	t.Helper()
	return LoadRefundNotificationConfig(env.lookup, paymentConfig, apiKey)
}

func refundNotificationConfigTestAssertRedacted(t *testing.T, text string) {
	t.Helper()
	for _, sensitive := range []string{
		refundNotificationConfigTestKeyA,
		refundNotificationConfigTestKeyB,
		refundNotificationConfigTestKeyC,
		refundNotificationConfigTestAPIKey,
		refundNotificationConfigTestCanary,
		"127.0.0.1",
		"127.0.0.2",
		"0.0.0.0",
		"::1",
		"2001:db8",
		"localhost",
		"example.com",
		"user:pass",
	} {
		if strings.Contains(text, sensitive) {
			t.Fatal("refund notification configuration exposed a sensitive value")
		}
	}
}

func TestLoadRefundNotificationConfigDefaultsDisabled(t *testing.T) {
	if refundNotificationDestinationsEnvName != refundNotificationConfigTestEnvName {
		t.Fatal("refund notification environment name changed")
	}

	paymentConfig := refundNotificationConfigTestLoadPayment(t,
		`{"client-a":{"url":"http://127.0.0.1:18080/pay","key":"`+refundNotificationConfigTestKeyA+`"}}`,
		true, refundNotificationConfigTestAPIKey)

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
			env := &refundNotificationConfigTestEnv{values: map[string]string{}}
			if tc.present {
				env.values[refundNotificationConfigTestEnvName] = tc.value
			}
			config, err := refundNotificationConfigTestLoad(t, env, paymentConfig, refundNotificationConfigTestAPIKey)
			if err != nil {
				t.Fatal("disabled refund notification configuration was rejected")
			}
			if config.Enabled() {
				t.Fatal("disabled refund notification configuration reported enabled")
			}
			if config.EnabledForClient("client-a") {
				t.Fatal("disabled refund notification configuration enabled a client")
			}
			if _, ok := config.Lookup("client-a"); ok {
				t.Fatal("disabled refund notification configuration produced a destination")
			}
			if len(env.asked) != 1 || env.asked[0] != refundNotificationConfigTestEnvName {
				t.Fatal("refund notification configuration read names outside the refund environment value")
			}
			refundNotificationConfigTestAssertRedacted(t, fmt.Sprintf("%v %+v %#v", config, config, config))
		})
	}
}

func TestLoadRefundNotificationConfigIndependentExplicitDestinations(t *testing.T) {
	paymentJSON := `{
		"client-a": {"url": "http://127.0.0.1:18080/pay-a", "key": "` + refundNotificationConfigTestKeyA + `"},
		"client-b": {"url": "http://[::1]:18081/pay-b", "key": "` + refundNotificationConfigTestKeyB + `"}
	}`
	paymentConfig := refundNotificationConfigTestLoadPayment(t, paymentJSON, true, refundNotificationConfigTestAPIKey)

	refundJSON := `{
		"client-b": {"url": "http://127.0.0.1:18082/refund-b"},
		"client-c": {"url": "http://[::1]:18083/refund-c", "key": "` + refundNotificationConfigTestKeyC + `"}
	}`
	env := &refundNotificationConfigTestEnv{values: map[string]string{
		refundNotificationConfigTestEnvName: refundJSON,
	}}
	config, err := refundNotificationConfigTestLoad(t, env, paymentConfig, refundNotificationConfigTestAPIKey)
	if err != nil {
		t.Fatal("valid independent refund notification configuration was rejected")
	}
	if !config.Enabled() {
		t.Fatal("valid refund notification configuration reported disabled")
	}

	// The existing payment configuration keeps its original URLs and keys.
	for clientID, want := range map[string]struct {
		url string
		key string
	}{
		"client-a": {url: "http://127.0.0.1:18080/pay-a", key: refundNotificationConfigTestKeyA},
		"client-b": {url: "http://[::1]:18081/pay-b", key: refundNotificationConfigTestKeyB},
	} {
		destination, ok := paymentConfig.Lookup(clientID)
		if !ok {
			t.Fatal("refund loading changed the existing payment destinations")
		}
		if destination.URL != want.url {
			t.Fatal("refund loading changed an existing payment destination URL")
		}
		if string(destination.Key) != want.key {
			t.Fatal("refund loading changed an existing payment notification key")
		}
	}
	if paymentConfig.EnabledForClient("client-c") {
		t.Fatal("refund loading enabled a payment destination")
	}

	// Refund delivery is independently enabled per client and uses only the
	// explicitly configured refund URL.
	if config.EnabledForClient("client-a") {
		t.Fatal("a payment-only client was enabled for refund notification")
	}
	if _, ok := config.Lookup("client-a"); ok {
		t.Fatal("a payment-only client produced a refund destination")
	}
	destinationB, ok := config.Lookup("client-b")
	if !ok {
		t.Fatal("a co-located refund client did not produce a destination")
	}
	if destinationB.URL != "http://127.0.0.1:18082/refund-b" {
		t.Fatal("refund destination did not use the explicitly configured refund URL")
	}
	if string(destinationB.Key) != refundNotificationConfigTestKeyB {
		t.Fatal("refund destination did not safely reuse the same client's notification key")
	}
	destinationC, ok := config.Lookup("client-c")
	if !ok {
		t.Fatal("a refund-only client did not produce a destination")
	}
	if destinationC.URL != "http://[::1]:18083/refund-c" {
		t.Fatal("refund-only destination URL was not preserved")
	}
	if string(destinationC.Key) != refundNotificationConfigTestKeyC {
		t.Fatal("refund-only destination key was not preserved")
	}
	if config.EnabledForClient("client-d") {
		t.Fatal("unknown client was enabled for refund notification")
	}

	// A worker must not be able to mutate the validated key through Lookup.
	destinationC.Key[0] = 'X'
	again, _ := config.Lookup("client-c")
	if string(again.Key) != refundNotificationConfigTestKeyC {
		t.Fatal("refund destination lookup exposed a mutable key alias")
	}

	if len(env.asked) != 1 || env.asked[0] != refundNotificationConfigTestEnvName {
		t.Fatal("refund notification configuration read names outside the refund environment value")
	}
}

func TestLoadRefundNotificationConfigAllowsExplicitCoLocation(t *testing.T) {
	const sharedURL = "http://127.0.0.1:18080/shared"
	paymentConfig := refundNotificationConfigTestLoadPayment(t,
		`{"client-a":{"url":"`+sharedURL+`","key":"`+refundNotificationConfigTestKeyA+`"}}`,
		true, refundNotificationConfigTestAPIKey)

	valid := []struct {
		name       string
		refundJSON string
	}{
		{
			name:       "omitted key reuses the same client's payment key",
			refundJSON: `{"client-a":{"url":"` + sharedURL + `"}}`,
		},
		{
			name:       "explicit matching key",
			refundJSON: `{"client-a":{"url":"` + sharedURL + `","key":"` + refundNotificationConfigTestKeyA + `"}}`,
		},
	}
	for _, tc := range valid {
		t.Run(tc.name, func(t *testing.T) {
			env := &refundNotificationConfigTestEnv{values: map[string]string{
				refundNotificationConfigTestEnvName: tc.refundJSON,
			}}
			config, err := refundNotificationConfigTestLoad(t, env, paymentConfig, refundNotificationConfigTestAPIKey)
			if err != nil {
				t.Fatal("explicitly co-located refund configuration was rejected")
			}
			destination, ok := config.Lookup("client-a")
			if !ok {
				t.Fatal("explicitly co-located refund client was not enabled")
			}
			if destination.URL != sharedURL {
				t.Fatal("explicitly co-located refund URL was not preserved")
			}
			if string(destination.Key) != refundNotificationConfigTestKeyA {
				t.Fatal("explicitly co-located refund client did not use the shared notification key")
			}
		})
	}

	t.Run("different key for the same client is rejected", func(t *testing.T) {
		env := &refundNotificationConfigTestEnv{values: map[string]string{
			refundNotificationConfigTestEnvName: `{"client-a":{"url":"` + sharedURL + `","key":"` + refundNotificationConfigTestKeyB + `"}}`,
		}}
		if _, err := refundNotificationConfigTestLoad(t, env, paymentConfig, refundNotificationConfigTestAPIKey); err == nil {
			t.Fatal("co-location with a different notification key was accepted")
		}
	})
}

func TestLoadRefundNotificationConfigWorksWithCombinedLookup(t *testing.T) {
	paymentJSON := `{"client-a":{"url":"http://127.0.0.1:18080/pay-a","key":"` + refundNotificationConfigTestKeyA + `"}}`
	refundJSON := `{"client-b":{"url":"http://[::1]:18082/refund-b","key":"` + refundNotificationConfigTestKeyB + `"}}`
	env := &refundNotificationConfigTestEnv{values: map[string]string{
		notificationDestinationsEnvName:     paymentJSON,
		refundNotificationConfigTestEnvName: refundJSON,
	}}

	paymentConfig, err := LoadNotificationConfig(env.lookup, refundNotificationConfigTestAPIKey)
	if err != nil {
		t.Fatal("existing payment notification configuration was rejected during combined loading")
	}
	refundConfig, err := LoadRefundNotificationConfig(env.lookup, paymentConfig, refundNotificationConfigTestAPIKey)
	if err != nil {
		t.Fatal("valid refund notification configuration was rejected during combined loading")
	}
	if len(env.asked) != 2 || env.asked[0] != notificationDestinationsEnvName || env.asked[1] != refundNotificationConfigTestEnvName {
		t.Fatal("combined loading did not read the two documented environment values independently")
	}
	paymentDestination, ok := paymentConfig.Lookup("client-a")
	if !ok || paymentDestination.URL != "http://127.0.0.1:18080/pay-a" ||
		string(paymentDestination.Key) != refundNotificationConfigTestKeyA {
		t.Fatal("combined loading changed the existing payment destination")
	}
	refundDestination, ok := refundConfig.Lookup("client-b")
	if !ok || refundDestination.URL != "http://[::1]:18082/refund-b" ||
		string(refundDestination.Key) != refundNotificationConfigTestKeyB {
		t.Fatal("combined loading did not preserve the independent refund destination")
	}
	if refundConfig.EnabledForClient("client-a") {
		t.Fatal("combined loading implicitly enabled a refund destination for a payment-only client")
	}
}

func TestLoadRefundNotificationConfigDoesNotFallBackToPaymentAddress(t *testing.T) {
	paymentJSON := `{"client-a":{"url":"http://127.0.0.1:18080/pay-a","key":"` + refundNotificationConfigTestKeyA + `"}}`
	paymentConfig := refundNotificationConfigTestLoadPayment(t, paymentJSON, true, refundNotificationConfigTestAPIKey)

	t.Run("unset", func(t *testing.T) {
		env := &refundNotificationConfigTestEnv{values: map[string]string{}}
		config, err := refundNotificationConfigTestLoad(t, env, paymentConfig, refundNotificationConfigTestAPIKey)
		if err != nil {
			t.Fatal("missing refund configuration was not treated as disabled")
		}
		if config.Enabled() || config.EnabledForClient("client-a") {
			t.Fatal("missing refund configuration enabled a destination")
		}
		if _, ok := config.Lookup("client-a"); ok {
			t.Fatal("missing refund configuration fell back to the payment address")
		}
		if !paymentConfig.EnabledForClient("client-a") {
			t.Fatal("payment configuration was unexpectedly disabled")
		}
	})

	t.Run("empty object", func(t *testing.T) {
		env := &refundNotificationConfigTestEnv{values: map[string]string{
			refundNotificationConfigTestEnvName: "{}",
		}}
		config, err := refundNotificationConfigTestLoad(t, env, paymentConfig, refundNotificationConfigTestAPIKey)
		if err != nil {
			t.Fatal("empty refund configuration was not treated as disabled")
		}
		if config.EnabledForClient("client-a") {
			t.Fatal("empty refund configuration enabled a payment client")
		}
	})

	t.Run("other client configured", func(t *testing.T) {
		env := &refundNotificationConfigTestEnv{values: map[string]string{
			refundNotificationConfigTestEnvName: `{"client-b":{"url":"http://127.0.0.1:18082/refund-b","key":"` + refundNotificationConfigTestKeyB + `"}}`,
		}}
		config, err := refundNotificationConfigTestLoad(t, env, paymentConfig, refundNotificationConfigTestAPIKey)
		if err != nil {
			t.Fatal("valid refund configuration for another client was rejected")
		}
		if config.EnabledForClient("client-a") {
			t.Fatal("a payment client was implicitly enabled for refund notification")
		}
		if _, ok := config.Lookup("client-a"); ok {
			t.Fatal("a payment client fell back to its payment notification address")
		}
		destination, ok := config.Lookup("client-b")
		if !ok {
			t.Fatal("the explicitly configured refund client was not enabled")
		}
		if destination.URL != "http://127.0.0.1:18082/refund-b" {
			t.Fatal("the explicitly configured refund URL was not preserved")
		}
	})

	t.Run("other client has no key to borrow", func(t *testing.T) {
		env := &refundNotificationConfigTestEnv{values: map[string]string{
			refundNotificationConfigTestEnvName: `{"client-b":{"url":"http://127.0.0.1:18082/refund-b"}}`,
		}}
		if _, err := refundNotificationConfigTestLoad(t, env, paymentConfig, refundNotificationConfigTestAPIKey); err == nil {
			t.Fatal("a refund entry without its own key borrowed another client's payment key")
		}
	})
}

func TestLoadRefundNotificationConfigKeyResolution(t *testing.T) {
	cases := []struct {
		name              string
		paymentJSON       string
		paymentPresent    bool
		refundJSON        string
		wantErr           bool
		wantKey           string
		wantEquivalentKey string
	}{
		{
			name:       "no refund key and no payment destination",
			refundJSON: `{"client-a":{"url":"http://127.0.0.1:18082/refund"}}`,
			wantErr:    true,
		},
		{
			name:           "no refund key and only another client's payment destination",
			paymentJSON:    `{"client-b":{"url":"http://127.0.0.1:18080/pay-b","key":"` + refundNotificationConfigTestKeyB + `"}}`,
			paymentPresent: true,
			refundJSON:     `{"client-a":{"url":"http://127.0.0.1:18082/refund"}}`,
			wantErr:        true,
		},
		{
			name:           "no refund key reuses the same client's payment key",
			paymentJSON:    `{"client-a":{"url":"http://127.0.0.1:18080/pay-a","key":"` + refundNotificationConfigTestKeyA + `"}}`,
			paymentPresent: true,
			refundJSON:     `{"client-a":{"url":"http://127.0.0.1:18082/refund"}}`,
			wantKey:        refundNotificationConfigTestKeyA,
		},
		{
			name:           "explicit matching key",
			paymentJSON:    `{"client-a":{"url":"http://127.0.0.1:18080/pay-a","key":"` + refundNotificationConfigTestKeyA + `"}}`,
			paymentPresent: true,
			refundJSON:     `{"client-a":{"url":"http://127.0.0.1:18082/refund","key":"` + refundNotificationConfigTestKeyA + `"}}`,
			wantKey:        refundNotificationConfigTestKeyA,
		},
		{
			name:              "explicit HMAC-equivalent matching key",
			paymentJSON:       `{"client-a":{"url":"http://127.0.0.1:18080/pay-a","key":"` + refundNotificationConfigTestKeyA + `"}}`,
			paymentPresent:    true,
			refundJSON:        `{"client-a":{"url":"http://127.0.0.1:18082/refund","key":"` + refundNotificationConfigTestKeyA + `\u0000"}}`,
			wantEquivalentKey: refundNotificationConfigTestKeyA,
		},
		{
			name:           "explicit empty key reuses the same client's payment key",
			paymentJSON:    `{"client-a":{"url":"http://127.0.0.1:18080/pay-a","key":"` + refundNotificationConfigTestKeyA + `"}}`,
			paymentPresent: true,
			refundJSON:     `{"client-a":{"url":"http://127.0.0.1:18082/refund","key":""}}`,
			wantKey:        refundNotificationConfigTestKeyA,
		},
		{
			name:           "explicit different key for the same client",
			paymentJSON:    `{"client-a":{"url":"http://127.0.0.1:18080/pay-a","key":"` + refundNotificationConfigTestKeyA + `"}}`,
			paymentPresent: true,
			refundJSON:     `{"client-a":{"url":"http://127.0.0.1:18082/refund","key":"` + refundNotificationConfigTestKeyB + `"}}`,
			wantErr:        true,
		},
		{
			name:       "refund-only explicit key",
			refundJSON: `{"client-a":{"url":"http://127.0.0.1:18082/refund","key":"` + refundNotificationConfigTestKeyA + `"}}`,
			wantKey:    refundNotificationConfigTestKeyA,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			paymentConfig := refundNotificationConfigTestLoadPayment(t, tc.paymentJSON, tc.paymentPresent, refundNotificationConfigTestAPIKey)
			env := &refundNotificationConfigTestEnv{values: map[string]string{
				refundNotificationConfigTestEnvName: tc.refundJSON,
			}}
			config, err := refundNotificationConfigTestLoad(t, env, paymentConfig, refundNotificationConfigTestAPIKey)
			if tc.wantErr {
				if err == nil {
					t.Fatal("invalid refund notification key configuration was accepted")
				}
				refundNotificationConfigTestAssertRedacted(t, err.Error())
				return
			}
			if err != nil {
				t.Fatal("valid refund notification key configuration was rejected")
			}
			destination, ok := config.Lookup("client-a")
			if !ok {
				t.Fatal("valid refund notification key configuration produced no destination")
			}
			if tc.wantKey != "" && string(destination.Key) != tc.wantKey {
				t.Fatal("refund destination did not use the expected notification key")
			}
			if tc.wantEquivalentKey != "" &&
				notificationHMACKeyMaterial(destination.Key) != notificationHMACKeyMaterial([]byte(tc.wantEquivalentKey)) {
				t.Fatal("refund destination did not use an HMAC-equivalent notification key")
			}
			if len(env.asked) != 1 || env.asked[0] != refundNotificationConfigTestEnvName {
				t.Fatal("refund notification configuration read names outside the refund environment value")
			}
		})
	}
}

func TestLoadRefundNotificationConfigRejectsCrossClientAndAPIKeyReuse(t *testing.T) {
	cases := []struct {
		name           string
		paymentJSON    string
		paymentPresent bool
		refundJSON     string
	}{
		{
			name:           "refund key equals another client's payment key",
			paymentJSON:    `{"client-a":{"url":"http://127.0.0.1:18080/pay-a","key":"` + refundNotificationConfigTestKeyA + `"}}`,
			paymentPresent: true,
			refundJSON:     `{"client-b":{"url":"http://127.0.0.1:18082/refund-b","key":"` + refundNotificationConfigTestKeyA + `"}}`,
		},
		{
			name:           "refund key is HMAC-equivalent to another client's payment key",
			paymentJSON:    `{"client-a":{"url":"http://127.0.0.1:18080/pay-a","key":"` + refundNotificationConfigTestKeyA + `"}}`,
			paymentPresent: true,
			refundJSON:     `{"client-b":{"url":"http://127.0.0.1:18082/refund-b","key":"` + refundNotificationConfigTestKeyA + `\u0000"}}`,
		},
		{
			name:       "two refund clients share a key",
			refundJSON: `{"client-a":{"url":"http://127.0.0.1:18082/refund-a","key":"` + refundNotificationConfigTestKeyA + `"},"client-b":{"url":"http://127.0.0.1:18083/refund-b","key":"` + refundNotificationConfigTestKeyA + `"}}`,
		},
		{
			name:       "two refund clients use HMAC-equivalent keys",
			refundJSON: `{"client-a":{"url":"http://127.0.0.1:18082/refund-a","key":"` + refundNotificationConfigTestKeyA + `"},"client-b":{"url":"http://127.0.0.1:18083/refund-b","key":"` + refundNotificationConfigTestKeyA + `\u0000"}}`,
		},
		{
			name:       "refund key reuses the payment API key",
			refundJSON: `{"client-a":{"url":"http://127.0.0.1:18082/refund","key":"` + refundNotificationConfigTestAPIKey + `"}}`,
		},
		{
			name:       "refund key is HMAC-equivalent to the payment API key",
			refundJSON: `{"client-a":{"url":"http://127.0.0.1:18082/refund","key":"` + refundNotificationConfigTestAPIKey + `\u0000"}}`,
		},
		{
			name:           "refund key reuses the payment API key even with payment destinations",
			paymentJSON:    `{"client-b":{"url":"http://127.0.0.1:18080/pay-b","key":"` + refundNotificationConfigTestKeyB + `"}}`,
			paymentPresent: true,
			refundJSON:     `{"client-a":{"url":"http://127.0.0.1:18082/refund","key":"` + refundNotificationConfigTestAPIKey + `"}}`,
		},
		{
			name:           "same client uses two different keys",
			paymentJSON:    `{"client-a":{"url":"http://127.0.0.1:18080/pay-a","key":"` + refundNotificationConfigTestKeyA + `"}}`,
			paymentPresent: true,
			refundJSON:     `{"client-a":{"url":"http://127.0.0.1:18082/refund","key":"` + refundNotificationConfigTestKeyB + `"}}`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			paymentConfig := refundNotificationConfigTestLoadPayment(t, tc.paymentJSON, tc.paymentPresent, refundNotificationConfigTestAPIKey)
			env := &refundNotificationConfigTestEnv{values: map[string]string{
				refundNotificationConfigTestEnvName: tc.refundJSON,
			}}
			if _, err := refundNotificationConfigTestLoad(t, env, paymentConfig, refundNotificationConfigTestAPIKey); err == nil {
				t.Fatal("cross-type notification key reuse was accepted")
			} else {
				refundNotificationConfigTestAssertRedacted(t, err.Error())
			}
			if len(env.asked) != 1 || env.asked[0] != refundNotificationConfigTestEnvName {
				t.Fatal("refund notification configuration read names outside the refund environment value")
			}
		})
	}
}

func TestLoadRefundNotificationConfigRejectsInvalidDestinations(t *testing.T) {
	paymentConfig := refundNotificationConfigTestLoadPayment(t,
		`{"client-a":{"url":"http://127.0.0.1:18080/pay-a","key":"`+refundNotificationConfigTestKeyA+`"}}`,
		true, refundNotificationConfigTestAPIKey)

	validURL := "http://127.0.0.1:18082/refund"
	cases := []struct {
		name  string
		value string
	}{
		{name: "malformed JSON", value: `not-json`},
		{name: "top-level null", value: `null`},
		{name: "top-level array", value: `[]`},
		{name: "top-level string", value: `"refund"`},
		{name: "trailing JSON", value: `{} {}`},
		{name: "invalid client id", value: `{"bad.client":{"url":"` + validURL + `","key":"` + refundNotificationConfigTestKeyA + `"}}`},
		{name: "duplicate client key", value: `{"client-a":{"url":"` + validURL + `","key":"` + refundNotificationConfigTestKeyA + `"},"client-a":{"url":"` + validURL + `2","key":"` + refundNotificationConfigTestKeyB + `"}}`},
		{name: "null entry", value: `{"client-a":null}`},
		{name: "unknown entry field", value: `{"client-a":{"url":"` + validURL + `","key":"` + refundNotificationConfigTestKeyA + `","extra":"x"}}`},
		{name: "duplicate entry field", value: `{"client-a":{"url":"` + validURL + `","url":"http://127.0.0.1:18083/refund","key":"` + refundNotificationConfigTestKeyA + `"}}`},
		{name: "missing url", value: `{"client-a":{"key":"` + refundNotificationConfigTestKeyA + `"}}`},
		{name: "empty url", value: `{"client-a":{"url":"","key":"` + refundNotificationConfigTestKeyA + `"}}`},
		{name: "non-string url", value: `{"client-a":{"url":42,"key":"` + refundNotificationConfigTestKeyA + `"}}`},
		{name: "non-string key", value: `{"client-a":{"url":"` + validURL + `","key":42}}`},
		{name: "missing key without a payment key to reuse", value: `{"client-x":{"url":"` + validURL + `"}}`},
		{name: "empty key without a payment key to reuse", value: `{"client-x":{"url":"` + validURL + `","key":""}}`},
		{name: "external host", value: `{"client-a":{"url":"http://example.com:18082/refund","key":"` + refundNotificationConfigTestKeyA + `"}}`},
		{name: "https", value: `{"client-a":{"url":"https://127.0.0.1:18082/refund","key":"` + refundNotificationConfigTestKeyA + `"}}`},
		{name: "hostname loopback", value: `{"client-a":{"url":"http://localhost:18082/refund","key":"` + refundNotificationConfigTestKeyA + `"}}`},
		{name: "other IPv4 loopback", value: `{"client-a":{"url":"http://127.0.0.2:18082/refund","key":"` + refundNotificationConfigTestKeyA + `"}}`},
		{name: "wildcard IPv4", value: `{"client-a":{"url":"http://0.0.0.0:18082/refund","key":"` + refundNotificationConfigTestKeyA + `"}}`},
		{name: "external IPv6", value: `{"client-a":{"url":"http://[2001:db8::1]:18082/refund","key":"` + refundNotificationConfigTestKeyA + `"}}`},
		{name: "missing port", value: `{"client-a":{"url":"http://127.0.0.1/refund","key":"` + refundNotificationConfigTestKeyA + `"}}`},
		{name: "zero port", value: `{"client-a":{"url":"http://127.0.0.1:0/refund","key":"` + refundNotificationConfigTestKeyA + `"}}`},
		{name: "overflow port", value: `{"client-a":{"url":"http://127.0.0.1:65536/refund","key":"` + refundNotificationConfigTestKeyA + `"}}`},
		{name: "user info", value: `{"client-a":{"url":"http://user:pass@127.0.0.1:18082/refund","key":"` + refundNotificationConfigTestKeyA + `"}}`},
		{name: "query", value: `{"client-a":{"url":"http://127.0.0.1:18082/refund?next=1","key":"` + refundNotificationConfigTestKeyA + `"}}`},
		{name: "fragment", value: `{"client-a":{"url":"http://127.0.0.1:18082/refund#fragment","key":"` + refundNotificationConfigTestKeyA + `"}}`},
		{name: "empty path", value: `{"client-a":{"url":"http://127.0.0.1:18082","key":"` + refundNotificationConfigTestKeyA + `"}}`},
		{name: "IPv6 missing port", value: `{"client-a":{"url":"http://[::1]/refund","key":"` + refundNotificationConfigTestKeyA + `"}}`},
		{name: "IPv6 zone", value: `{"client-a":{"url":"http://[::1%25lo]:18082/refund","key":"` + refundNotificationConfigTestKeyA + `"}}`},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := &refundNotificationConfigTestEnv{values: map[string]string{
				refundNotificationConfigTestEnvName: tc.value,
			}}
			config, err := refundNotificationConfigTestLoad(t, env, paymentConfig, refundNotificationConfigTestAPIKey)
			if err == nil {
				t.Fatal("invalid refund notification configuration was accepted")
			}
			if config.Enabled() {
				t.Fatal("invalid refund notification configuration reported enabled")
			}
			refundNotificationConfigTestAssertRedacted(t, err.Error())
		})
	}
}

func TestLoadRefundNotificationConfigFormattingRedactsValues(t *testing.T) {
	paymentConfig := refundNotificationConfigTestLoadPayment(t,
		`{"client-a":{"url":"http://127.0.0.1:18080/pay-a","key":"`+refundNotificationConfigTestKeyA+`"}}`,
		true, refundNotificationConfigTestAPIKey)
	env := &refundNotificationConfigTestEnv{values: map[string]string{
		refundNotificationConfigTestEnvName: `{"client-a":{"url":"http://127.0.0.1:18080/pay-a"},"client-b":{"url":"http://[::1]:18083/refund-b","key":"` + refundNotificationConfigTestKeyB + `"}}`,
	}}
	config, err := refundNotificationConfigTestLoad(t, env, paymentConfig, refundNotificationConfigTestAPIKey)
	if err != nil {
		t.Fatal("valid co-located refund notification configuration was rejected")
	}
	for _, formatted := range []string{
		fmt.Sprintf("%v", config),
		fmt.Sprintf("%+v", config),
		fmt.Sprintf("%#v", config),
		config.String(),
		config.GoString(),
	} {
		refundNotificationConfigTestAssertRedacted(t, formatted)
	}
}

func TestLoadRefundNotificationConfigNilLookup(t *testing.T) {
	if _, err := LoadRefundNotificationConfig(nil, notificationConfig{}, refundNotificationConfigTestAPIKey); err == nil {
		t.Fatal("nil lookup was accepted")
	}
}

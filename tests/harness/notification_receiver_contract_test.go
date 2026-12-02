//go:build integration

package harness

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"payment-hub/internal/notification"
)

func TestNotificationReceiverContractIntegration(t *testing.T) {
	t.Run("receiver-crash-recovery-before-ack", testNotificationReceiverCrashRecovery)
	fixture := NewNotificationFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	const (
		client = "receiver-a"
		a      = "8b3e19bd-909a-467d-94c7-bf713984f03c"
		b      = "8b3e19bd-909a-467d-94c7-bf713984f03d"
	)
	key := []byte("ephemeral-test-notification-key-a")
	wrongKey := []byte("ephemeral-test-notification-key-b")
	if fixture.BindOrder(ctx, client, "order-a", a) != nil || fixture.BindOrder(ctx, client, "order-b", b) != nil {
		t.Fatal("binding test orders failed")
	}
	good := func(id string) string {
		return fmt.Sprintf(`{"notification_id":%q,"payment_id":%q,"business_order_no":"order-a","result":"SUCCEEDED"}`, id, a)
	}
	sig := func(body string, k []byte) string {
		mac := hmac.New(sha256.New, k)
		_, _ = mac.Write([]byte(body))
		return "v1=" + hex.EncodeToString(mac.Sum(nil))
	}
	send := func(r *NotificationReceiver, body, signature string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body)).WithContext(ctx)
		req.Header.Set("Content-Type", "application/json")
		if signature != "" {
			req.Header.Set("Payment-Hub-Signature", signature)
		}
		r.ServeHTTP(w, req)
		return w
	}
	wantAck := func(w *httptest.ResponseRecorder, id string) bool {
		var body map[string]string
		return w.Code == http.StatusOK && w.Header().Get("Content-Type") == "application/json" &&
			json.Unmarshal(w.Body.Bytes(), &body) == nil && len(body) == 1 && body["notification_id"] == id
	}
	wantCount := func(t *testing.T, id string, want int) {
		t.Helper()
		if n, err := fixture.EffectCount(ctx, client, id); err != nil || n != want {
			t.Fatalf("Mock effect count = %d, want %d (query failed: %t)", n, want, err != nil)
		}
	}
	t.Run("request-body-size-limit", func(t *testing.T) {
		const id, limit = "request-size-boundary", 4096
		r := fixture.Receiver(client, key)
		body := good(id)
		atLimit := body + strings.Repeat(" ", limit-len(body))
		oversized := atLimit + " "
		if send(r, oversized, sig(oversized, key)).Code == http.StatusOK {
			t.Fatal("signed request above the byte limit received an acknowledgement")
		}
		wantCount(t, id, 0)
		if !wantAck(send(r, atLimit, sig(atLimit, key)), id) {
			t.Fatal("signed request exactly at the byte limit was not acknowledged")
		}
		wantCount(t, id, 1)
	})
	for _, tc := range []struct {
		name  string
		input func(string) (string, string)
	}{
		{"missing-signature", func(s string) (string, string) { return s, "" }},
		{"malformed-signature", func(s string) (string, string) { return s, "v1=not-hex" }},
		{"wrong-key", func(s string) (string, string) { return s, sig(s, wrongKey) }},
		{"modified-body", func(s string) (string, string) { return s + " ", sig(s, key) }},
		{"duplicate-field", func(s string) (string, string) {
			body := strings.TrimSuffix(s, "}") + `,"result":"SUCCEEDED"}`
			return body, sig(body, key)
		}},
		{"extra-field", func(s string) (string, string) {
			body := strings.TrimSuffix(s, "}") + `,"extra":"value"}`
			return body, sig(body, key)
		}},
		{"missing-field", func(s string) (string, string) {
			body := strings.Replace(s, `,"result":"SUCCEEDED"`, "", 1)
			return body, sig(body, key)
		}},
		{"wrong-type", func(s string) (string, string) {
			body := strings.Replace(s, `"SUCCEEDED"`, `2`, 1)
			return body, sig(body, key)
		}},
		{"wrong-order-binding", func(s string) (string, string) {
			body := strings.Replace(s, a, b, 1)
			return body, sig(body, key)
		}},
		{"unknown-result", func(s string) (string, string) {
			body := strings.Replace(s, `"SUCCEEDED"`, `"UNKNOWN"`, 1)
			return body, sig(body, key)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := fixture.Receiver(client, key)
			body := good(tc.name)
			invalid, signature := tc.input(body)
			if send(r, invalid, signature).Code == http.StatusOK {
				t.Fatal("invalid input received an acknowledgement")
			}
			wantCount(t, tc.name, 0)
			if !wantAck(send(r, body, sig(body, key)), tc.name) {
				t.Fatal("valid input did not receive a matching acknowledgement")
			}
			wantCount(t, tc.name, 1)
		})
	}
	t.Run("concurrent-replay-and-recreated-receiver", func(t *testing.T) {
		const id = "concurrent"
		r := fixture.Receiver(client, key)
		arrived := make(chan struct{}, 2)
		release := make(chan struct{})
		r.BeforeAccept = func(ctx context.Context, _ notification.Message) bool {
			arrived <- struct{}{}
			select {
			case <-release:
				return true
			case <-ctx.Done():
				return false
			}
		}
		var calls sync.WaitGroup
		replies := make(chan *httptest.ResponseRecorder, 2)
		body := good(id)
		for range 2 {
			calls.Go(func() { replies <- send(r, body, sig(body, key)) })
		}
		for range 2 {
			select {
			case <-arrived:
			case <-ctx.Done():
				t.Fatal("parallel requests did not overlap")
			}
		}
		close(release)
		calls.Wait()
		for range 2 {
			if !wantAck(<-replies, id) {
				t.Fatal("parallel redelivery was not acknowledged")
			}
		}
		wantCount(t, id, 1)
		r = fixture.Receiver(client, key)
		if !wantAck(send(r, body, sig(body, key)), id) {
			t.Fatal("recreated receiver did not acknowledge the persisted receipt")
		}
		conflict := strings.Replace(body, `"SUCCEEDED"`, `"FAILED"`, 1)
		if send(r, conflict, sig(conflict, key)).Code == http.StatusOK {
			t.Fatal("same ID with different valid content was acknowledged")
		}
		if !wantAck(send(r, body, sig(body, key)), id) {
			t.Fatal("conflict displaced the original receipt")
		}
		wantCount(t, id, 1)
	})
}

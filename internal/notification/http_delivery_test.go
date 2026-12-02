package notification

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

var signaturePattern = regexp.MustCompile(`^v1=[0-9a-f]{64}$`)

func TestDeliveryPostsStrictContractAndConfirms(t *testing.T) {
	t.Parallel()

	message := testMessage()
	key := []byte(testKey)
	expectedSignature := signTestBody(mustMessageBody(t, message), key)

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
			t.Errorf("read request body: %v", err)
		}
		mu.Lock()
		got.method = r.Method
		got.path = r.URL.Path
		got.contentType = r.Header.Get("Content-Type")
		got.signature = r.Header.Get("Payment-Hub-Signature")
		got.body = body
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(ackBody(message.NotificationID))
	}))
	defer server.Close()

	attempt := testAttempt(message)
	outcome, cancelled := deliverAttempt(
		context.Background(),
		newTestHTTPClient(),
		Destination{URL: server.URL + "/notify", Key: key},
		attempt,
		time.Now,
	)
	if cancelled {
		t.Fatal("delivery reported cancellation")
	}
	if !outcome.Confirmed {
		t.Fatalf("outcome = %+v, want confirmed", outcome)
	}
	if outcome.Failure != "" {
		t.Fatalf("failure = %q, want empty", outcome.Failure)
	}
	if outcome.FinishedAt.IsZero() {
		t.Fatal("confirmed outcome has zero finish time")
	}
	if !outcome.FinishedAt.Before(attempt.Deadline) {
		t.Fatalf("finish time %v is not before deadline %v", outcome.FinishedAt, attempt.Deadline)
	}

	mu.Lock()
	gotMethod := got.method
	gotPath := got.path
	gotContentType := got.contentType
	gotSignature := got.signature
	gotBody := append([]byte(nil), got.body...)
	mu.Unlock()

	if gotMethod != http.MethodPost {
		t.Fatalf("method = %q, want POST", gotMethod)
	}
	if gotPath != "/notify" {
		t.Fatalf("path = %q, want /notify", gotPath)
	}
	if gotContentType != "application/json" {
		t.Fatalf("Content-Type = %q, want application/json", gotContentType)
	}
	if !signaturePattern.MatchString(gotSignature) {
		t.Fatalf("signature %q does not match v1=<lowercase hex>", gotSignature)
	}
	if gotSignature != expectedSignature {
		t.Fatalf("signature = %q, want HMAC of exact sent bytes %q", gotSignature, expectedSignature)
	}

	// The receiver verifies over the exact raw bytes, so re-check the captured
	// body independently instead of trusting the production signing helper.
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write(gotBody)
	want := "v1=" + hex.EncodeToString(mac.Sum(nil))
	if gotSignature != want {
		t.Fatalf("captured signature = %q, want %q", gotSignature, want)
	}

	var fields map[string]json.RawMessage
	if err := json.Unmarshal(gotBody, &fields); err != nil {
		t.Fatalf("request body is not a JSON object: %v", err)
	}
	if len(fields) != 4 {
		t.Fatalf("request body fields = %d, want exactly 4: %s", len(fields), gotBody)
	}
	for _, name := range []string{"notification_id", "payment_id", "business_order_no", "result"} {
		raw, ok := fields[name]
		if !ok {
			t.Fatalf("request body missing %q", name)
		}
		var value string
		if err := json.Unmarshal(raw, &value); err != nil {
			t.Fatalf("request field %q is not a string: %v", name, err)
		}
	}

	var decoded Message
	if err := json.Unmarshal(gotBody, &decoded); err != nil {
		t.Fatalf("decode sent message: %v", err)
	}
	if decoded != message {
		t.Fatalf("sent message = %+v, want %+v", decoded, message)
	}
}

func TestHTTPClientDisablesProxyAndRedirects(t *testing.T) {
	t.Parallel()

	client := newHTTPClient()
	transport, ok := client.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("transport type = %T, want *http.Transport", client.Transport)
	}
	if transport.Proxy != nil {
		t.Fatal("transport uses a proxy function, want nil")
	}
	if client.CheckRedirect == nil {
		t.Fatal("client has no redirect policy")
	}
}

func TestDeliveryDoesNotFollowRedirects(t *testing.T) {
	t.Parallel()

	var redirectedHits atomic.Int32
	redirected := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		redirectedHits.Add(1)
	}))
	defer redirected.Close()

	var originalHits atomic.Int32
	original := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		originalHits.Add(1)
		http.Redirect(w, r, redirected.URL+"/target", http.StatusFound)
	}))
	defer original.Close()

	message := testMessage()
	outcome, cancelled := deliverAttempt(
		context.Background(),
		newTestHTTPClient(),
		Destination{URL: original.URL + "/notify", Key: []byte(testKey)},
		testAttempt(message),
		time.Now,
	)
	if cancelled {
		t.Fatal("delivery reported cancellation")
	}
	if outcome.Confirmed {
		t.Fatal("redirect response was accepted as a confirmation")
	}
	if outcome.Failure != FailureInvalidAck {
		t.Fatalf("failure = %q, want %q", outcome.Failure, FailureInvalidAck)
	}
	if originalHits.Load() != 1 {
		t.Fatalf("original endpoint hits = %d, want 1", originalHits.Load())
	}
	if redirectedHits.Load() != 0 {
		t.Fatalf("redirect target hits = %d, want 0", redirectedHits.Load())
	}
}

func TestDeliveryIgnoresProxyEnvironment(t *testing.T) {
	var proxyHits atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyHits.Add(1)
	}))
	defer proxy.Close()

	t.Setenv("HTTP_PROXY", proxy.URL)
	t.Setenv("http_proxy", proxy.URL)
	t.Setenv("HTTPS_PROXY", proxy.URL)
	t.Setenv("https_proxy", proxy.URL)

	var targetHits atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(ackBody(testMessage().NotificationID))
	}))
	defer target.Close()

	outcome, cancelled := deliverAttempt(
		context.Background(),
		newTestHTTPClient(),
		Destination{URL: target.URL + "/notify", Key: []byte(testKey)},
		testAttempt(testMessage()),
		time.Now,
	)
	if cancelled || !outcome.Confirmed {
		t.Fatalf("outcome = %+v cancelled=%v, want confirmed", outcome, cancelled)
	}
	if targetHits.Load() != 1 {
		t.Fatalf("target hits = %d, want 1", targetHits.Load())
	}
	if proxyHits.Load() != 0 {
		t.Fatalf("proxy hits = %d, want 0", proxyHits.Load())
	}
}

func TestValidateDestination(t *testing.T) {
	t.Parallel()

	key := []byte(testKey)
	tests := []struct {
		name    string
		dest    Destination
		wantErr bool
	}{
		{name: "ipv4 literal", dest: Destination{URL: "http://127.0.0.1:18080/notify", Key: key}},
		{name: "ipv4 root slash", dest: Destination{URL: "http://127.0.0.1:18080/", Key: key}},
		{name: "ipv6 literal", dest: Destination{URL: "http://[::1]:18081/notify", Key: key}},
		{name: "empty url", dest: Destination{URL: "", Key: key}, wantErr: true},
		{name: "empty key", dest: Destination{URL: "http://127.0.0.1:18080/notify"}, wantErr: true},
		{name: "https", dest: Destination{URL: "https://127.0.0.1:18080/notify", Key: key}, wantErr: true},
		{name: "uppercase scheme normalizes", dest: Destination{URL: "HTTP://127.0.0.1:18080/notify", Key: key}},
		{name: "missing path", dest: Destination{URL: "http://127.0.0.1:18080", Key: key}, wantErr: true},
		{name: "query", dest: Destination{URL: "http://127.0.0.1:18080/notify?target=elsewhere", Key: key}, wantErr: true},
		{name: "fragment", dest: Destination{URL: "http://127.0.0.1:18080/notify#fragment", Key: key}, wantErr: true},
		{name: "localhost name", dest: Destination{URL: "http://localhost:18080/notify", Key: key}, wantErr: true},
		{name: "other loopback", dest: Destination{URL: "http://127.0.0.2:18080/notify", Key: key}, wantErr: true},
		{name: "unspecified address", dest: Destination{URL: "http://0.0.0.0:18080/notify", Key: key}, wantErr: true},
		{name: "external host", dest: Destination{URL: "http://example.com:18080/notify", Key: key}, wantErr: true},
		{name: "missing port", dest: Destination{URL: "http://127.0.0.1/notify", Key: key}, wantErr: true},
		{name: "empty port", dest: Destination{URL: "http://127.0.0.1:/notify", Key: key}, wantErr: true},
		{name: "port zero", dest: Destination{URL: "http://127.0.0.1:0/notify", Key: key}, wantErr: true},
		{name: "port too large", dest: Destination{URL: "http://127.0.0.1:65536/notify", Key: key}, wantErr: true},
		{name: "non numeric port", dest: Destination{URL: "http://127.0.0.1:http/notify", Key: key}, wantErr: true},
		{name: "user info", dest: Destination{URL: "http://user@127.0.0.1:18080/notify", Key: key}, wantErr: true},
		{name: "naked ipv6", dest: Destination{URL: "http://::1:18081/notify", Key: key}, wantErr: true},
	}

	for _, test := range tests {
		test := test
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			err := ValidateDestination(test.dest)
			if test.wantErr && err == nil {
				t.Fatal("ValidateDestination accepted an invalid destination")
			}
			if !test.wantErr && err != nil {
				t.Fatalf("ValidateDestination rejected a valid destination: %v", err)
			}
		})
	}
}

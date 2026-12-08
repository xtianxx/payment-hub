package notification

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// refundWorkerTestFinish records one durable settlement received by the fake
// refund repository.
type refundWorkerTestFinish struct {
	Attempt RefundAttempt
	Outcome Outcome
	CtxErr  error
}

// refundWorkerTestRepository is a minimal RefundRepository used to exercise the
// worker from registration through Finish without a database.
type refundWorkerTestRepository struct {
	mu sync.Mutex

	queue         []RefundAttempt
	registerCalls int
	finishCalls   int
	finished      []refundWorkerTestFinish
}

var _ RefundRepository = (*refundWorkerTestRepository)(nil)

func (r *refundWorkerTestRepository) RegisterNext(context.Context, time.Time) (*RefundAttempt, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.registerCalls++
	if len(r.queue) == 0 {
		return nil, nil
	}
	attempt := r.queue[0]
	r.queue = r.queue[1:]
	return &attempt, nil
}

func (r *refundWorkerTestRepository) Finish(ctx context.Context, attempt RefundAttempt, outcome Outcome) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.finishCalls++
	r.finished = append(r.finished, refundWorkerTestFinish{
		Attempt: attempt,
		Outcome: outcome,
		CtxErr:  ctx.Err(),
	})
	return nil
}

func (r *refundWorkerTestRepository) enqueue(attempts ...RefundAttempt) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.queue = append(r.queue, attempts...)
}

func (r *refundWorkerTestRepository) requireSingleFinish(t *testing.T) refundWorkerTestFinish {
	t.Helper()

	r.mu.Lock()
	defer r.mu.Unlock()
	if r.registerCalls != 1 {
		t.Fatalf("RegisterNext calls = %d, want 1", r.registerCalls)
	}
	if r.finishCalls != 1 || len(r.finished) != 1 {
		t.Fatalf("Finish calls = %d (recorded %d), want 1", r.finishCalls, len(r.finished))
	}
	return r.finished[0]
}

func refundWorkerTestAttempt(message RefundMessage, registeredAt time.Time) RefundAttempt {
	return RefundAttempt{
		ClientID:     "refund-client-a",
		Message:      message,
		Number:       1,
		RegisteredAt: registeredAt,
		Deadline:     registeredAt.Add(2 * time.Second),
	}
}

func newRefundWorkerTestHarness(attempt RefundAttempt, destination Destination) (*refundWorkerTestRepository, *RefundWorker) {
	repo := &refundWorkerTestRepository{}
	repo.enqueue(attempt)
	worker := NewRefundWorker(repo, func(clientID string) (Destination, bool) {
		if clientID != attempt.ClientID {
			return Destination{}, false
		}
		return destination, true
	})
	return repo, worker
}

func finishRefundWorkerTestAttempt(t *testing.T, repo *refundWorkerTestRepository, worker *RefundWorker) refundWorkerTestFinish {
	t.Helper()

	handled, err := worker.processOne(context.Background())
	if err != nil {
		t.Fatalf("processOne: %v", err)
	}
	if !handled {
		t.Fatal("worker did not handle the registered attempt")
	}
	return repo.requireSingleFinish(t)
}

func requireRefundWorkerTestFailure(t *testing.T, call refundWorkerTestFinish, failure Failure) {
	t.Helper()

	if call.Outcome.Confirmed {
		t.Fatalf("outcome = %+v, want unconfirmed %s", call.Outcome, failure)
	}
	if call.Outcome.Failure != failure {
		t.Fatalf("failure = %q, want %q", call.Outcome.Failure, failure)
	}
	if call.Outcome.FinishedAt.IsZero() {
		t.Fatal("failure outcome has no finish time")
	}
	if call.CtxErr != nil {
		t.Fatalf("Finish context error = %v, want nil", call.CtxErr)
	}
}

func TestRefundWorkerDeliversRegisteredRefundOnceAndFinishesConfirmed(t *testing.T) {
	t.Parallel()

	message := testRefundMessage()
	key := []byte(testKey)
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)

		if r.Method != http.MethodPost {
			t.Errorf("method = %q, want POST", r.Method)
		}
		if got := r.Header.Get("Content-Type"); got != "application/json" {
			t.Errorf("Content-Type = %q, want application/json", got)
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read request body: %v", err)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		parsed, err := ParseRefundRequest(body, r.Header.Get(SignatureHeader), key)
		if err != nil {
			t.Errorf("receiver rejected the refund notification: %v", err)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if parsed != message {
			t.Errorf("receiver parsed %+v, want %+v", parsed, message)
		}

		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(ackBody(parsed.NotificationID))
	}))
	defer server.Close()

	base := time.Now().UTC()
	attempt := refundWorkerTestAttempt(message, base)
	repo, worker := newRefundWorkerTestHarness(attempt, Destination{URL: server.URL + "/refund", Key: key})
	worker.now = func() time.Time { return base }

	call := finishRefundWorkerTestAttempt(t, repo, worker)
	if !call.Outcome.Confirmed {
		t.Fatalf("outcome = %+v, want confirmed", call.Outcome)
	}
	if call.Outcome.Failure != "" {
		t.Fatalf("failure = %q, want empty", call.Outcome.Failure)
	}
	if !call.Outcome.FinishedAt.Equal(base) {
		t.Fatalf("finish time = %v, want %v", call.Outcome.FinishedAt, base)
	}
	if call.CtxErr != nil {
		t.Fatalf("Finish context error = %v, want nil", call.CtxErr)
	}
	if call.Attempt != attempt {
		t.Fatalf("finished attempt = %+v, want %+v", call.Attempt, attempt)
	}
	if hits.Load() != 1 {
		t.Fatalf("receiver hits = %d, want exactly 1", hits.Load())
	}
}

func TestRefundWorkerRejectsNonConformingAcknowledgements(t *testing.T) {
	t.Parallel()

	message := testRefundMessage()
	valid := string(ackBody(message.NotificationID))
	tests := []struct {
		name        string
		status      int
		contentType string
		body        string
	}{
		{
			name:        "non 200 status",
			status:      http.StatusCreated,
			contentType: "application/json",
			body:        valid,
		},
		{
			name:        "wrong media type",
			status:      http.StatusOK,
			contentType: "text/plain",
			body:        valid,
		},
		{
			name:        "empty body",
			status:      http.StatusOK,
			contentType: "application/json",
			body:        "",
		},
		{
			name:        "missing notification id",
			status:      http.StatusOK,
			contentType: "application/json",
			body:        `{}`,
		},
		{
			name:        "malformed json",
			status:      http.StatusOK,
			contentType: "application/json",
			body:        `{"notification_id":`,
		},
		{
			name:        "notification id is not a string",
			status:      http.StatusOK,
			contentType: "application/json",
			body:        `{"notification_id":42}`,
		},
		{
			name:        "mismatched notification id",
			status:      http.StatusOK,
			contentType: "application/json",
			body:        string(ackBody(message.NotificationID + "-other")),
		},
		{
			name:        "duplicate notification id",
			status:      http.StatusOK,
			contentType: "application/json",
			body:        fmt.Sprintf(`{"notification_id":%q,"notification_id":%q}`, message.NotificationID, message.NotificationID),
		},
		{
			name:        "duplicate conflicting notification id",
			status:      http.StatusOK,
			contentType: "application/json",
			body:        fmt.Sprintf(`{"notification_id":%q,"notification_id":"other"}`, message.NotificationID),
		},
	}

	for _, test := range tests {
		test := test
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			var hits atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits.Add(1)
				_, _ = io.Copy(io.Discard, r.Body)
				w.Header().Set("Content-Type", test.contentType)
				w.WriteHeader(test.status)
				_, _ = w.Write([]byte(test.body))
			}))
			defer server.Close()

			base := time.Now().UTC()
			attempt := refundWorkerTestAttempt(message, base)
			repo, worker := newRefundWorkerTestHarness(attempt, Destination{URL: server.URL + "/refund", Key: []byte(testKey)})
			worker.now = func() time.Time { return base }

			call := finishRefundWorkerTestAttempt(t, repo, worker)
			requireRefundWorkerTestFailure(t, call, FailureInvalidAck)
			if !call.Outcome.FinishedAt.Equal(base) {
				t.Fatalf("finish time = %v, want %v", call.Outcome.FinishedAt, base)
			}
			if hits.Load() != 1 {
				t.Fatalf("receiver hits = %d, want 1", hits.Load())
			}
		})
	}
}

func TestRefundWorkerRequestSizeBoundary(t *testing.T) {
	t.Parallel()

	key := []byte(testKey)
	message := testRefundMessage()
	baseBody := mustRefundMessageBody(t, message)
	padding := maxMessageBytes - len(baseBody)
	if padding <= 0 {
		t.Fatalf("base refund body is already %d bytes", len(baseBody))
	}
	withSize := func(extra int) RefundMessage {
		padded := message
		padded.NotificationID = message.NotificationID + strings.Repeat("r", extra)
		return padded
	}

	tests := []struct {
		name          string
		extra         int
		wantBodyBytes int
		wantConfirmed bool
		wantFailure   Failure
	}{
		{
			name:          "exactly 4 KiB request",
			extra:         padding,
			wantBodyBytes: maxMessageBytes,
			wantConfirmed: true,
		},
		{
			name:          "one byte over 4 KiB request",
			extra:         padding + 1,
			wantBodyBytes: maxMessageBytes + 1,
			wantFailure:   FailureConfiguration,
		},
	}

	for _, test := range tests {
		test := test
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			message := withSize(test.extra)
			body := mustRefundMessageBody(t, message)
			if len(body) != test.wantBodyBytes {
				t.Fatalf("request body length = %d, want %d", len(body), test.wantBodyBytes)
			}

			var hits atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits.Add(1)
				body, err := io.ReadAll(r.Body)
				if err != nil {
					t.Errorf("read request body: %v", err)
					w.WriteHeader(http.StatusInternalServerError)
					return
				}
				if len(body) != test.wantBodyBytes {
					t.Errorf("receiver saw %d request bytes, want %d", len(body), test.wantBodyBytes)
				}
				parsed, err := ParseRefundRequest(body, r.Header.Get(SignatureHeader), key)
				if err != nil {
					t.Errorf("receiver rejected the refund notification: %v", err)
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write(ackBody(parsed.NotificationID))
			}))
			defer server.Close()

			base := time.Now().UTC()
			attempt := refundWorkerTestAttempt(message, base)
			repo, worker := newRefundWorkerTestHarness(attempt, Destination{URL: server.URL + "/refund", Key: key})
			worker.now = func() time.Time { return base }

			call := finishRefundWorkerTestAttempt(t, repo, worker)
			if test.wantConfirmed {
				if !call.Outcome.Confirmed {
					t.Fatalf("outcome = %+v, want confirmed", call.Outcome)
				}
				if call.Outcome.Failure != "" {
					t.Fatalf("failure = %q, want empty", call.Outcome.Failure)
				}
				if hits.Load() != 1 {
					t.Fatalf("receiver hits = %d, want 1", hits.Load())
				}
				return
			}

			requireRefundWorkerTestFailure(t, call, test.wantFailure)
			if hits.Load() != 0 {
				t.Fatalf("oversized request reached the receiver %d times", hits.Load())
			}
		})
	}
}

func TestRefundWorkerAckSizeBoundary(t *testing.T) {
	t.Parallel()

	message := testRefundMessage()
	ackBase := ackBody(message.NotificationID)
	if len(ackBase) > maxAckBytes {
		t.Fatalf("base acknowledgement is already %d bytes", len(ackBase))
	}
	atLimit := append(append([]byte(nil), ackBase...), bytes.Repeat([]byte(" "), maxAckBytes-len(ackBase))...)
	overLimit := append(append([]byte(nil), atLimit...), ' ')

	tests := []struct {
		name          string
		body          []byte
		wantConfirmed bool
	}{
		{
			name:          "exactly 64 KiB acknowledgement",
			body:          atLimit,
			wantConfirmed: true,
		},
		{
			name: "one byte over 64 KiB acknowledgement",
			body: overLimit,
		},
	}

	for _, test := range tests {
		test := test
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			if len(test.body) != maxAckBytes && len(test.body) != maxAckBytes+1 {
				t.Fatalf("test acknowledgement length = %d, want a 64 KiB boundary", len(test.body))
			}

			var hits atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits.Add(1)
				_, _ = io.Copy(io.Discard, r.Body)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write(test.body)
			}))
			defer server.Close()

			base := time.Now().UTC()
			attempt := refundWorkerTestAttempt(message, base)
			repo, worker := newRefundWorkerTestHarness(attempt, Destination{URL: server.URL + "/refund", Key: []byte(testKey)})
			worker.now = func() time.Time { return base }

			call := finishRefundWorkerTestAttempt(t, repo, worker)
			if test.wantConfirmed {
				if !call.Outcome.Confirmed {
					t.Fatalf("outcome = %+v, want confirmed", call.Outcome)
				}
				if call.Outcome.Failure != "" {
					t.Fatalf("failure = %q, want empty", call.Outcome.Failure)
				}
			} else {
				requireRefundWorkerTestFailure(t, call, FailureInvalidAck)
			}
			if hits.Load() != 1 {
				t.Fatalf("receiver hits = %d, want 1", hits.Load())
			}
		})
	}
}

func TestRefundWorkerRejectsLateAcknowledgement(t *testing.T) {
	t.Parallel()

	message := testRefundMessage()
	started := make(chan struct{})
	release := make(chan struct{})
	var startOnce sync.Once
	var releaseOnce sync.Once
	releaseAll := func() { releaseOnce.Do(func() { close(release) }) }

	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_, _ = io.Copy(io.Discard, r.Body)

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
		startOnce.Do(func() { close(started) })
		<-release
		_, _ = w.Write(ackBody(message.NotificationID))
	}))
	// Defers run LIFO: register Close first so the gate is opened before
	// server.Close waits for the blocked handler.
	defer server.Close()
	defer releaseAll()

	now := time.Now()
	attempt := refundWorkerTestAttempt(message, now)
	attempt.Deadline = now.Add(500 * time.Millisecond)
	repo, worker := newRefundWorkerTestHarness(attempt, Destination{URL: server.URL + "/refund", Key: []byte(testKey)})

	done := make(chan error, 1)
	go func() {
		_, err := worker.processOne(context.Background())
		done <- err
	}()

	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("refund request did not reach the receiver")
	}

	// The response body is released only after the persisted deadline, so the
	// complete acknowledgement is late even though the connection succeeded.
	// The extra wait leaves scheduling room while still proving lateness.
	time.Sleep(time.Until(attempt.Deadline) + 50*time.Millisecond)
	releaseAll()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("processOne: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("worker did not settle the late acknowledgement")
	}

	call := repo.requireSingleFinish(t)
	requireRefundWorkerTestFailure(t, call, FailureTimeout)
	if !call.Outcome.FinishedAt.Equal(attempt.Deadline) {
		t.Fatalf("finish time = %v, want persisted deadline %v", call.Outcome.FinishedAt, attempt.Deadline)
	}
	if hits.Load() != 1 {
		t.Fatalf("receiver hits = %d, want 1", hits.Load())
	}
}

func TestRefundWorkerDoesNotSendAtPersistedDeadline(t *testing.T) {
	t.Parallel()

	message := testRefundMessage()
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(ackBody(message.NotificationID))
	}))
	defer server.Close()

	base := time.Now().UTC()
	tests := []struct {
		name   string
		offset time.Duration
	}{
		{name: "exactly at deadline"},
		{name: "after deadline", offset: -time.Second},
	}

	for _, test := range tests {
		test := test
		t.Run(test.name, func(t *testing.T) {
			deadline := base.Add(test.offset)
			attempt := refundWorkerTestAttempt(message, base.Add(-time.Second))
			attempt.Deadline = deadline
			repo, worker := newRefundWorkerTestHarness(attempt, Destination{URL: server.URL + "/refund", Key: []byte(testKey)})
			worker.now = func() time.Time { return base }

			call := finishRefundWorkerTestAttempt(t, repo, worker)
			requireRefundWorkerTestFailure(t, call, FailureTimeout)
			if !call.Outcome.FinishedAt.Equal(deadline) {
				t.Fatalf("finish time = %v, want persisted deadline %v", call.Outcome.FinishedAt, deadline)
			}
		})
	}

	if hits.Load() != 0 {
		t.Fatalf("expired refund attempts reached the receiver %d times, want 0", hits.Load())
	}
}

func TestRefundWorkerDoesNotUseProxy(t *testing.T) {
	t.Parallel()

	message := testRefundMessage()
	var proxyHits atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyHits.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("proxy positive control"))
	}))
	defer proxy.Close()

	var receiverHits atomic.Int32
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		receiverHits.Add(1)
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read request body: %v", err)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		parsed, err := ParseRefundRequest(body, r.Header.Get(SignatureHeader), []byte(testKey))
		if err != nil {
			t.Errorf("receiver rejected the refund notification: %v", err)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(ackBody(parsed.NotificationID))
	}))
	defer receiver.Close()

	base := time.Now().UTC()
	attempt := refundWorkerTestAttempt(message, base)
	repo, worker := newRefundWorkerTestHarness(attempt, Destination{URL: receiver.URL + "/refund", Key: []byte(testKey)})

	transport, ok := worker.client.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("worker transport type = %T, want *http.Transport", worker.client.Transport)
	}
	if transport.Proxy != nil {
		t.Fatal("worker HTTP transport allows a proxy")
	}
	worker.now = func() time.Time { return base }

	call := finishRefundWorkerTestAttempt(t, repo, worker)
	if !call.Outcome.Confirmed {
		t.Fatalf("outcome = %+v, want confirmed", call.Outcome)
	}
	if receiverHits.Load() != 1 {
		t.Fatalf("receiver hits = %d, want 1", receiverHits.Load())
	}
	if proxyHits.Load() != 0 {
		t.Fatalf("proxy hits = %d, want 0", proxyHits.Load())
	}

	// Positive control: an explicit per-client proxy must reach and increment
	// the same observer. The non-loopback target avoids any loopback bypass
	// rule; the proxy answers without ever resolving the target name.
	proxyURL, err := url.Parse(proxy.URL)
	if err != nil {
		t.Fatalf("parse proxy URL: %v", err)
	}
	proxied := &http.Client{
		Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL)},
		Timeout:   2 * time.Second,
	}
	defer proxied.CloseIdleConnections()

	response, err := proxied.Get("http://refund-proxy-positive-control.invalid/notify")
	if err != nil {
		t.Fatalf("proxy positive control request: %v", err)
	}
	_ = response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("proxy positive control status = %d, want 200", response.StatusCode)
	}
	if proxyHits.Load() != 1 {
		t.Fatalf("proxy positive control hits = %d, want 1", proxyHits.Load())
	}
}

func TestRefundWorkerDoesNotFollowRedirects(t *testing.T) {
	t.Parallel()

	message := testRefundMessage()
	var targetHits atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(ackBody(message.NotificationID))
	}))
	defer target.Close()

	var destinationHits atomic.Int32
	destination := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		destinationHits.Add(1)
		http.Redirect(w, r, target.URL+"/refund", http.StatusFound)
	}))
	defer destination.Close()

	base := time.Now().UTC()
	attempt := refundWorkerTestAttempt(message, base)
	repo, worker := newRefundWorkerTestHarness(attempt, Destination{URL: destination.URL + "/refund", Key: []byte(testKey)})
	worker.now = func() time.Time { return base }

	call := finishRefundWorkerTestAttempt(t, repo, worker)
	requireRefundWorkerTestFailure(t, call, FailureInvalidAck)
	if destinationHits.Load() != 1 {
		t.Fatalf("destination hits = %d, want 1", destinationHits.Load())
	}
	if targetHits.Load() != 0 {
		t.Fatalf("redirect target hits = %d, want 0", targetHits.Load())
	}

	// Positive control: the target is reachable and increments the observed
	// count when requested directly, so the zero above is meaningful.
	direct := &http.Client{
		Transport: &http.Transport{Proxy: nil},
		Timeout:   2 * time.Second,
	}
	defer direct.CloseIdleConnections()
	response, err := direct.Get(target.URL + "/refund")
	if err != nil {
		t.Fatalf("direct redirect target request: %v", err)
	}
	_ = response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("direct redirect target status = %d, want 200", response.StatusCode)
	}
	if targetHits.Load() != 1 {
		t.Fatalf("redirect target positive control hits = %d, want 1", targetHits.Load())
	}
}

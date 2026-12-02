package notification

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestWorkerTimelyConfirmationSettlesWithIndependentContext(t *testing.T) {
	t.Parallel()

	message := testMessage()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(ackBody(message.NotificationID))
	}))
	defer server.Close()

	attempt := testAttempt(message)
	attempt.Deadline = time.Now().Add(300 * time.Millisecond)

	repo := &fakeRepository{}
	repo.finishHook = func(ctx context.Context, _ Attempt, _ Outcome) error {
		// Keep the settlement open past the attempt deadline. The response was
		// received in time, so the durable write must still be allowed to
		// complete under its own bounded context.
		time.Sleep(time.Until(attempt.Deadline.Add(50 * time.Millisecond)))
		if err := ctx.Err(); err != nil {
			t.Errorf("finish context expired after attempt deadline: %v", err)
		}
		return nil
	}

	worker := NewWorker(repo, func(clientID string) (Destination, bool) {
		return Destination{URL: server.URL + "/notify", Key: []byte(testKey)}, clientID == attempt.ClientID
	})
	worker.finishBudget = 2 * time.Second

	if err := worker.processAttempt(context.Background(), attempt); err != nil {
		t.Fatalf("processAttempt: %v", err)
	}

	call := requireFinishOnce(t, repo)
	if !call.Outcome.Confirmed {
		t.Fatalf("outcome = %+v, want confirmed", call.Outcome)
	}
	if !call.Outcome.FinishedAt.Before(attempt.Deadline) {
		t.Fatalf("finish time %v is not before deadline %v", call.Outcome.FinishedAt, attempt.Deadline)
	}
	if call.CtxErrEntry != nil || call.CtxErrExit != nil {
		t.Fatalf("finish context errors = entry %v exit %v, want nil", call.CtxErrEntry, call.CtxErrExit)
	}
	if !call.HasDeadline {
		t.Fatal("finish context has no deadline")
	}
	if !call.CtxDeadline.After(attempt.Deadline) {
		t.Fatalf("finish deadline %v is not independent of attempt deadline %v", call.CtxDeadline, attempt.Deadline)
	}
}

func TestWorkerDoesNotSendAfterDeadline(t *testing.T) {
	t.Parallel()

	message := testMessage()
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(ackBody(message.NotificationID))
	}))
	defer server.Close()

	base := time.Now()
	for _, offset := range []time.Duration{0, -time.Second} {
		offset := offset
		name := "at deadline"
		if offset < 0 {
			name = "after deadline"
		}
		t.Run(name, func(t *testing.T) {
			deadline := base.Add(offset)
			attempt := testAttempt(message)
			attempt.Deadline = deadline

			repo := &fakeRepository{}
			worker := NewWorker(repo, func(clientID string) (Destination, bool) {
				return Destination{URL: server.URL + "/notify", Key: []byte(testKey)}, true
			})
			worker.now = func() time.Time { return deadline }

			if err := worker.processAttempt(context.Background(), attempt); err != nil {
				t.Fatalf("processAttempt: %v", err)
			}
			call := requireFinishOnce(t, repo)
			if call.Outcome.Confirmed {
				t.Fatal("expired attempt was confirmed")
			}
			if call.Outcome.Failure != FailureTimeout {
				t.Fatalf("failure = %q, want %q", call.Outcome.Failure, FailureTimeout)
			}
			if !call.Outcome.FinishedAt.Equal(deadline) {
				t.Fatalf("finish time = %v, want original deadline %v", call.Outcome.FinishedAt, deadline)
			}
		})
	}
	if hits.Load() != 0 {
		t.Fatalf("expired attempts reached the receiver %d times, want 0", hits.Load())
	}
}

func TestWorkerTimeoutSettlesOnce(t *testing.T) {
	t.Parallel()

	message := testMessage()
	started := make(chan struct{})
	release := make(chan struct{})
	var startOnce sync.Once
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		startOnce.Do(func() { close(started) })
		<-release
	}))
	defer server.Close()
	defer close(release)

	attempt := testAttempt(message)
	attempt.Deadline = time.Now().Add(80 * time.Millisecond)

	repo := &fakeRepository{}
	worker := NewWorker(repo, func(clientID string) (Destination, bool) {
		return Destination{URL: server.URL + "/notify", Key: []byte(testKey)}, true
	})

	errCh := make(chan error, 1)
	go func() {
		errCh <- worker.processAttempt(context.Background(), attempt)
	}()

	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("request did not reach the receiver")
	}

	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("processAttempt: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("processAttempt did not return at the attempt deadline")
	}

	call := requireFinishOnce(t, repo)
	if call.Outcome.Confirmed {
		t.Fatal("timed out attempt was confirmed")
	}
	if call.Outcome.Failure != FailureTimeout {
		t.Fatalf("failure = %q, want %q", call.Outcome.Failure, FailureTimeout)
	}
	if !call.Outcome.FinishedAt.Equal(attempt.Deadline) {
		t.Fatalf("finish time = %v, want deadline %v", call.Outcome.FinishedAt, attempt.Deadline)
	}
}

func TestWorkerRejectsLateValidAck(t *testing.T) {
	t.Parallel()

	message := testMessage()
	attempt := testAttempt(message)
	attempt.Deadline = time.Now().Add(40 * time.Millisecond)

	client := &http.Client{
		Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body: &delayedReadCloser{
					delay:  120 * time.Millisecond,
					reader: bytes.NewReader(ackBody(message.NotificationID)),
				},
				Request: request,
			}, nil
		}),
	}

	outcome, cancelled := deliverAttempt(
		context.Background(),
		client,
		Destination{URL: "http://127.0.0.1:18080/notify", Key: []byte(testKey)},
		attempt,
		time.Now,
	)
	if cancelled {
		t.Fatal("delivery reported cancellation")
	}
	if outcome.Confirmed {
		t.Fatal("confirmation completed after the deadline was accepted")
	}
	if outcome.Failure != FailureTimeout {
		t.Fatalf("failure = %q, want %q", outcome.Failure, FailureTimeout)
	}
	if !outcome.FinishedAt.Equal(attempt.Deadline) {
		t.Fatalf("finish time = %v, want deadline %v", outcome.FinishedAt, attempt.Deadline)
	}
}

func TestWorkerRegistersWithUTCTimestamp(t *testing.T) {
	t.Parallel()

	zone := time.FixedZone("UTC+8", 8*60*60)
	instant := time.Date(2026, 12, 2, 10, 30, 0, 0, zone)

	var registeredAt time.Time
	repo := &fakeRepository{}
	repo.registerHook = func(ctx context.Context, now time.Time) (*Attempt, error) {
		registeredAt = now
		return nil, nil
	}
	worker := NewWorker(repo, func(string) (Destination, bool) { return Destination{}, false })
	worker.now = func() time.Time { return instant }

	handled, err := worker.processOne(context.Background())
	if err != nil {
		t.Fatalf("processOne: %v", err)
	}
	if handled {
		t.Fatal("empty repository was reported as handled")
	}
	if registeredAt.IsZero() {
		t.Fatal("repository never received a registration timestamp")
	}
	if _, offset := registeredAt.Zone(); offset != 0 {
		t.Fatalf("registration timestamp zone offset = %d, want 0", offset)
	}
	if registeredAt.Location() != time.UTC {
		t.Fatalf("registration timestamp location = %v, want UTC", registeredAt.Location())
	}
	if !registeredAt.Equal(instant) {
		t.Fatalf("registration timestamp = %v, want instant %v", registeredAt, instant)
	}
}

func TestWorkerPollingIsCancellable(t *testing.T) {
	t.Parallel()

	started := make(chan struct{})
	var startOnce sync.Once
	repo := &fakeRepository{}
	repo.registerHook = func(ctx context.Context, _ time.Time) (*Attempt, error) {
		startOnce.Do(func() { close(started) })
		<-ctx.Done()
		return nil, ctx.Err()
	}

	worker := NewWorker(repo, func(string) (Destination, bool) { return Destination{}, false })
	worker.pollInterval = 5 * time.Millisecond

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		worker.Run(ctx)
		close(done)
	}()

	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("worker never polled the repository")
	}

	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("worker did not stop after cancellation")
	}
}

func TestWorkerCancellationDuringDeliveryDoesNotSettle(t *testing.T) {
	t.Parallel()

	message := testMessage()
	started := make(chan struct{})
	release := make(chan struct{})
	var startOnce sync.Once
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		startOnce.Do(func() { close(started) })
		<-release
	}))
	defer server.Close()
	defer close(release)

	attempt := testAttempt(message)
	attempt.Deadline = time.Now().Add(2 * time.Second)

	repo := &fakeRepository{}
	repo.enqueue(attempt)
	worker := NewWorker(repo, func(clientID string) (Destination, bool) {
		return Destination{URL: server.URL + "/notify", Key: []byte(testKey)}, true
	})
	worker.pollInterval = 5 * time.Millisecond

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		worker.Run(ctx)
		close(done)
	}()

	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("request did not reach the receiver")
	}

	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("worker did not stop after in-flight cancellation")
	}

	_, finishes := repo.calls()
	if finishes != 0 {
		t.Fatalf("Finish calls after cancellation = %d, want 0", finishes)
	}
}

func TestWorkerProcessesFurtherDueNotificationsAfterFailure(t *testing.T) {
	t.Parallel()

	messageA := testMessage()
	messageA.NotificationID = "notice-a"
	messageA.BusinessOrderNo = "order-a"
	messageB := testMessage()
	messageB.NotificationID = "notice-b"
	messageB.BusinessOrderNo = "order-b"

	attemptA := testAttempt(messageA)
	attemptA.ClientID = "client-without-destination"
	attemptB := testAttempt(messageB)
	attemptB.ClientID = "client-a"

	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read request body: %v", err)
		}
		parsed, err := ParseRequest(body, r.Header.Get("Payment-Hub-Signature"), []byte(testKey))
		if err != nil {
			t.Errorf("receiver rejected notification: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(ackBody(parsed.NotificationID))
	}))
	defer server.Close()

	repo := &fakeRepository{}
	repo.enqueue(attemptA, attemptB)
	worker := NewWorker(repo, func(clientID string) (Destination, bool) {
		if clientID != attemptB.ClientID {
			return Destination{}, false
		}
		return Destination{URL: server.URL + "/notify", Key: []byte(testKey)}, true
	})
	worker.pollInterval = 5 * time.Millisecond

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		worker.Run(ctx)
		close(done)
	}()

	waitFor(t, time.Second, func() bool {
		_, finishes := repo.calls()
		return finishes == 2
	})
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("worker did not stop")
	}

	calls := repo.finishedCalls()
	if len(calls) != 2 {
		t.Fatalf("recorded finishes = %d, want 2", len(calls))
	}
	var sawConfiguration, sawConfirmed bool
	for _, call := range calls {
		switch {
		case call.Attempt.Message.NotificationID == attemptA.Message.NotificationID:
			sawConfiguration = call.Outcome.Failure == FailureConfiguration && !call.Outcome.Confirmed
		case call.Attempt.Message.NotificationID == attemptB.Message.NotificationID:
			sawConfirmed = call.Outcome.Confirmed
		}
	}
	if !sawConfiguration {
		t.Fatalf("first attempt was not settled as a configuration failure: %+v", calls)
	}
	if !sawConfirmed {
		t.Fatalf("second attempt was not confirmed: %+v", calls)
	}
	if hits.Load() != 1 {
		t.Fatalf("receiver hits = %d, want 1 (only the configured destination)", hits.Load())
	}
}

func TestWorkerInvalidMessageDoesNotSend(t *testing.T) {
	t.Parallel()

	message := testMessage()
	message.Result = "UNKNOWN"
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
	}))
	defer server.Close()

	repo := &fakeRepository{}
	worker := NewWorker(repo, func(string) (Destination, bool) {
		return Destination{URL: server.URL + "/notify", Key: []byte(testKey)}, true
	})

	if err := worker.processAttempt(context.Background(), testAttempt(message)); err != nil {
		t.Fatalf("processAttempt: %v", err)
	}
	call := requireFinishOnce(t, repo)
	if call.Outcome.Confirmed || call.Outcome.Failure != FailureConfiguration {
		t.Fatalf("outcome = %+v, want unconfirmed configuration failure", call.Outcome)
	}
	if hits.Load() != 0 {
		t.Fatalf("invalid message reached the receiver %d times, want 0", hits.Load())
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(request *http.Request) (*http.Response, error) {
	return f(request)
}

type delayedReadCloser struct {
	delay  time.Duration
	reader *bytes.Reader
	slept  bool
}

func (r *delayedReadCloser) Read(p []byte) (int, error) {
	if !r.slept {
		time.Sleep(r.delay)
		r.slept = true
	}
	return r.reader.Read(p)
}

func (r *delayedReadCloser) Close() error {
	return nil
}

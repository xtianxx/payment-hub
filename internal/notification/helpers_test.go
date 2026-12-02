package notification

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"sync"
	"testing"
	"time"
)

const testKey = "notification-test-key"

func testMessage() Message {
	return Message{
		NotificationID:  "notice-8f2a1c",
		PaymentID:       "8b3e19bd-909a-467d-94c7-bf713984f03c",
		BusinessOrderNo: "demo-order-001",
		Result:          "SUCCEEDED",
	}
}

func mustMessageBody(t *testing.T, message Message) []byte {
	t.Helper()
	body, err := json.Marshal(message)
	if err != nil {
		t.Fatalf("marshal message: %v", err)
	}
	return body
}

func signTestBody(body, key []byte) string {
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write(body)
	return "v1=" + hex.EncodeToString(mac.Sum(nil))
}

func ackBody(notificationID string) []byte {
	body, _ := json.Marshal(map[string]string{"notification_id": notificationID})
	return body
}

func newTestHTTPClient() *http.Client {
	return newHTTPClient()
}

// testAttempt builds a live attempt with a deadline far enough away for local
// loopback tests.
func testAttempt(message Message) Attempt {
	now := time.Now()
	return Attempt{
		ClientID:     "client-a",
		Message:      message,
		Number:       1,
		RegisteredAt: now,
		Deadline:     now.Add(2 * time.Second),
	}
}

type finishCall struct {
	Attempt     Attempt
	Outcome     Outcome
	CtxErrEntry error
	CtxErrExit  error
	CtxDeadline time.Time
	HasDeadline bool
}

type fakeRepository struct {
	mu sync.Mutex

	queue         []*Attempt
	registerHook  func(context.Context, time.Time) (*Attempt, error)
	finishHook    func(context.Context, Attempt, Outcome) error
	registerCalls int
	finishCalls   int
	finished      []finishCall
}

func (r *fakeRepository) RegisterNext(ctx context.Context, now time.Time) (*Attempt, error) {
	r.mu.Lock()
	r.registerCalls++
	hook := r.registerHook
	if hook == nil && len(r.queue) > 0 {
		attempt := r.queue[0]
		r.queue = r.queue[1:]
		r.mu.Unlock()
		return attempt, nil
	}
	r.mu.Unlock()
	if hook != nil {
		return hook(ctx, now)
	}
	return nil, nil
}

func (r *fakeRepository) Finish(ctx context.Context, attempt Attempt, outcome Outcome) error {
	r.mu.Lock()
	r.finishCalls++
	hook := r.finishHook
	r.mu.Unlock()

	call := finishCall{
		Attempt:     attempt,
		Outcome:     outcome,
		CtxErrEntry: ctx.Err(),
	}
	call.CtxDeadline, call.HasDeadline = ctx.Deadline()

	if hook != nil {
		if err := hook(ctx, attempt, outcome); err != nil {
			return err
		}
	}

	call.CtxErrExit = ctx.Err()

	r.mu.Lock()
	r.finished = append(r.finished, call)
	r.mu.Unlock()
	return nil
}

func (r *fakeRepository) enqueue(attempts ...Attempt) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i := range attempts {
		attempt := attempts[i]
		r.queue = append(r.queue, &attempt)
	}
}

func (r *fakeRepository) calls() (registers, finishes int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.registerCalls, r.finishCalls
}

func (r *fakeRepository) finishedCalls() []finishCall {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]finishCall(nil), r.finished...)
}

func waitFor(t *testing.T, timeout time.Duration, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if condition() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	if !condition() {
		t.Fatalf("condition not met within %s", timeout)
	}
}

func requireFinishOnce(t *testing.T, repo *fakeRepository) finishCall {
	t.Helper()
	_, finishes := repo.calls()
	if finishes != 1 {
		t.Fatalf("Finish calls = %d, want 1", finishes)
	}
	calls := repo.finishedCalls()
	if len(calls) != 1 {
		t.Fatalf("recorded finishes = %d, want 1", len(calls))
	}
	return calls[0]
}

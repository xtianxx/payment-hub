package notification

import (
	"context"
	"net/http"
	"time"
)

const (
	defaultPollInterval = 100 * time.Millisecond
	defaultFinishBudget = 2 * time.Second
)

// Worker is the single background delivery loop. RegisterNext is the only
// source of attempts; the worker never constructs or replays one itself.
type Worker struct {
	repo   Repository
	lookup func(string) (Destination, bool)

	client       *http.Client
	now          func() time.Time
	pollInterval time.Duration
	finishBudget time.Duration
}

// NewWorker builds a worker with production defaults. The unexported fields
// are the focused test seams for clock, poll interval, finish budget, and the
// HTTP client; production assembly only uses this constructor.
func NewWorker(repo Repository, lookup func(string) (Destination, bool)) *Worker {
	return &Worker{
		repo:         repo,
		lookup:       lookup,
		client:       newHTTPClient(),
		now:          time.Now,
		pollInterval: defaultPollInterval,
		finishBudget: defaultFinishBudget,
	}
}

// Run polls committed attempts until ctx is cancelled. It processes ready
// attempts one at a time and starts the next without an extra wait, while a
// cancelled poll or in-flight request returns promptly.
func (w *Worker) Run(ctx context.Context) {
	if w == nil || w.repo == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}

	interval := w.pollInterval
	if interval <= 0 {
		interval = defaultPollInterval
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		if ctx.Err() != nil {
			return
		}
		handled, err := w.processOne(ctx)
		if err == nil && handled {
			continue
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (w *Worker) processOne(ctx context.Context) (bool, error) {
	// The shared repository contract requires UTC registration timestamps.
	attempt, err := w.repo.RegisterNext(ctx, w.nowTime().UTC())
	if err != nil {
		return false, err
	}
	if attempt == nil {
		return false, nil
	}
	if err := w.processAttempt(ctx, *attempt); err != nil {
		return true, err
	}
	return true, nil
}

// processAttempt is the small focused entry used by tests. It refuses to send
// an attempt whose persisted deadline has already passed and performs exactly
// one settlement decision for each attempt it handles.
func (w *Worker) processAttempt(ctx context.Context, attempt Attempt) error {
	if w == nil || w.repo == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		return nil
	}

	now := w.nowTime()
	if attempt.Deadline.IsZero() || !now.Before(attempt.Deadline) {
		return w.finish(ctx, attempt, timeoutOutcome(attempt.Deadline, now))
	}

	destination, ok := w.destination(attempt.ClientID)
	if !ok {
		return w.finish(ctx, attempt, Outcome{
			FinishedAt: now.UTC(),
			Failure:    FailureConfiguration,
		})
	}

	outcome, cancelled := deliverAttempt(ctx, w.client, destination, attempt, w.nowTime)
	if cancelled {
		// Shutdown interrupted the network wait. The persisted registration
		// and deadline remain the source of truth for recovery.
		return nil
	}
	return w.finish(ctx, attempt, outcome)
}

func (w *Worker) destination(clientID string) (Destination, bool) {
	if w.lookup == nil {
		return Destination{}, false
	}
	return w.lookup(clientID)
}

// finish persists the single outcome under a bounded context that is detached
// from the attempt deadline. A confirmation received before the deadline may
// therefore still be committed after it without re-losing the settlement to a
// second branch.
func (w *Worker) finish(ctx context.Context, attempt Attempt, outcome Outcome) error {
	budget := w.finishBudget
	if budget <= 0 {
		budget = defaultFinishBudget
	}
	finishContext, cancel := context.WithTimeout(context.WithoutCancel(ctx), budget)
	defer cancel()
	return w.repo.Finish(finishContext, attempt, outcome)
}

func (w *Worker) nowTime() time.Time {
	if w.now == nil {
		return time.Now()
	}
	return w.now()
}

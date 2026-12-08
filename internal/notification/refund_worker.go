package notification

import (
	"context"
	"net/http"
	"time"
)

// RefundAttempt is one committed refund-notification delivery attempt. The
// message is built only from the persisted refund notification identity, never
// from a candidate result that has not been read back.
type RefundAttempt struct {
	ClientID     string
	Message      RefundMessage
	Number       int
	RegisteredAt time.Time
	Deadline     time.Time
}

// RefundRepository is the narrow persistence contract for the refund delivery
// loop. RegisterNext must return only an attempt whose registration was
// verified committed; nil means no ready work.
type RefundRepository interface {
	RegisterNext(ctx context.Context, now time.Time) (*RefundAttempt, error)
	Finish(ctx context.Context, attempt RefundAttempt, outcome Outcome) error
}

// RefundWorker is the independent background loop for refund notifications. It
// reuses the same constrained HTTP client and refund delivery core as payment
// notifications but never handles payment rows. The loop finishes a live
// attempt before polling again, so a timely receipt can be saved even if its
// deadline passes during settlement. Restart recovery is driven by the saved
// registration, not by an in-memory retry timer.
type RefundWorker struct {
	repo   RefundRepository
	lookup func(string) (Destination, bool)

	client       *http.Client
	now          func() time.Time
	pollInterval time.Duration
	finishBudget time.Duration
}

// NewRefundWorker builds the refund loop with production defaults; it does
// not start the loop. Its caller owns the Run lifecycle.
func NewRefundWorker(repo RefundRepository, lookup func(string) (Destination, bool)) *RefundWorker {
	return &RefundWorker{
		repo:         repo,
		lookup:       lookup,
		client:       newHTTPClient(),
		now:          time.Now,
		pollInterval: defaultPollInterval,
		finishBudget: defaultFinishBudget,
	}
}

// Run polls committed refund attempts until ctx is cancelled. It processes one
// ready attempt at a time and starts the next without an extra wait.
func (w *RefundWorker) Run(ctx context.Context) {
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

func (w *RefundWorker) processOne(ctx context.Context) (bool, error) {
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

func (w *RefundWorker) processAttempt(ctx context.Context, attempt RefundAttempt) error {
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

	outcome, cancelled := deliverRefundAttempt(
		ctx, w.client, destination, attempt.Message, attempt.Deadline, w.nowTime,
	)
	if cancelled {
		// Shutdown interrupted the network wait. The persisted registration
		// and deadline remain the source of truth for recovery.
		return nil
	}
	return w.finish(ctx, attempt, outcome)
}

func (w *RefundWorker) destination(clientID string) (Destination, bool) {
	if w.lookup == nil {
		return Destination{}, false
	}
	return w.lookup(clientID)
}

// finish persists one outcome under a bounded context detached from the
// attempt deadline, so a confirmation received before the deadline can still
// be saved after it without being lost to a second branch.
func (w *RefundWorker) finish(ctx context.Context, attempt RefundAttempt, outcome Outcome) error {
	budget := w.finishBudget
	if budget <= 0 {
		budget = defaultFinishBudget
	}
	finishContext, cancel := context.WithTimeout(context.WithoutCancel(ctx), budget)
	defer cancel()
	return w.repo.Finish(finishContext, attempt, outcome)
}

func (w *RefundWorker) nowTime() time.Time {
	if w.now == nil {
		return time.Now()
	}
	return w.now()
}

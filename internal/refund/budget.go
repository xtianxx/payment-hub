package refund

import (
	"context"
	"time"
)

const (
	mainBudget   = 10 * time.Second
	mockBudget   = 3 * time.Second
	finishBudget = 2 * time.Second
)

// useCaseBudget belongs to one use case on one goroutine. There is one main
// window and at most one detached finish window, both bounded by shutdown.
type useCaseBudget struct {
	request, life context.Context
	main, finish  context.Context
	stopMain      func()
	stopFinish    func()
	hardDeadline  time.Time
}

func newUseCaseBudget(request, life context.Context) *useCaseBudget {
	start := time.Now()
	main, cancel := context.WithDeadline(request, start.Add(mainBudget))
	stop := context.AfterFunc(life, cancel)
	return &useCaseBudget{
		request: request, life: life, main: main,
		hardDeadline: start.Add(mainBudget + finishBudget),
		stopMain:     func() { stop(); cancel() },
	}
}

func (b *useCaseBudget) mainActive() bool {
	return b.life.Err() == nil && contextActive(b.main)
}

// contextActive reports whether ctx can still start or finish the bounded work
// it guards. A context's Err can lag its absolute deadline because the runtime
// timer marks cancellation asynchronously. Comparing time.Now with the deadline
// closes that instant. Both readings carry the monotonic clock when available,
// so a wall-clock adjustment cannot revive an expired window. A missing deadline
// is not itself a reason to reject.
func contextActive(ctx context.Context) bool {
	if ctx == nil || ctx.Err() != nil {
		return false
	}
	deadline, ok := ctx.Deadline()
	return !ok || time.Now().Before(deadline)
}

func (b *useCaseBudget) mockContext() (context.Context, context.CancelFunc) {
	return context.WithTimeout(b.main, mockBudget)
}

// verificationProbeContext bounds the test-mode-only observation immediately
// before the one read-only Mock verification. It deliberately does not inherit
// request cancellation: the private v3 gate may be released only after the main
// window has ended, and its control connection must not be truncated by that
// business-window boundary. It is still bounded by the shared 12-second hard
// deadline and by application shutdown, so it cannot extend the use case.
func (b *useCaseBudget) verificationProbeContext() (context.Context, context.CancelFunc) {
	parent := b.request
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithDeadline(context.WithoutCancel(parent), b.hardDeadline)
	var stop func() bool
	if b.life != nil {
		stop = context.AfterFunc(b.life, cancel)
		if b.life.Err() != nil {
			cancel()
		}
	}
	return ctx, func() {
		if stop != nil {
			stop()
		}
		cancel()
	}
}

func (b *useCaseBudget) finishContext() context.Context {
	if b.finish == nil {
		deadline := time.Now().Add(finishBudget)
		if b.hardDeadline.Before(deadline) {
			deadline = b.hardDeadline
		}
		ctx, cancel := context.WithDeadline(context.WithoutCancel(b.request), deadline)
		stop := context.AfterFunc(b.life, cancel)
		if b.life.Err() != nil {
			cancel()
		}
		b.finish, b.stopFinish = ctx, func() { stop(); cancel() }
	}
	return b.finish
}

func (b *useCaseBudget) close() {
	b.stopMain()
	if b.stopFinish != nil {
		b.stopFinish()
	}
}

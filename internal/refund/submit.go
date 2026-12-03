package refund

import (
	"context"
	"errors"
	"time"

	"payment-hub/internal/payment"
)

type Service struct {
	store             Store
	mock              Mock
	life              context.Context
	verificationProbe func(context.Context, RefundOrder) error
}

func NewService(store Store, mock Mock, life context.Context) *Service {
	return &Service{store: store, mock: mock, life: life}
}

// WithVerificationProbe returns an independent service with the test-mode-only
// observation that runs immediately before the one read-only Mock verification.
// Production wiring leaves it nil; it is never selected from business fields or
// a public route. A nil receiver returns nil.
func (s *Service) WithVerificationProbe(probe func(context.Context, RefundOrder) error) *Service {
	if s == nil {
		return nil
	}
	clone := *s
	clone.verificationProbe = probe
	return &clone
}

func (s *Service) ready(ctx context.Context) bool {
	return s != nil && ctx != nil && s.life != nil && s.store != nil && s.mock != nil &&
		ctx.Err() == nil && s.life.Err() == nil
}

func (s *Service) Submit(ctx context.Context, _ payment.RequestID, input SubmitInput) (SubmitResult, error) {
	in := RegisterRefundInput{
		ID: RefundOrderID(payment.NewUUIDv4()), ClientID: input.ClientID,
		RefundOrderNo: input.RefundOrderNo, PaymentOrderID: input.PaymentOrderID,
	}
	if ValidateRegisterRefundInput(in) != nil {
		return SubmitResult{}, ErrInvalidInput
	}
	if !s.ready(ctx) {
		return SubmitResult{}, ErrUnavailable
	}
	b := newUseCaseBudget(ctx, s.life)
	defer b.close()
	decision, err := s.store.RegisterRefund(b.main, in)
	if err != nil || ValidateRegistrationDecision(decision) != nil {
		return SubmitResult{}, ErrUnavailable
	}
	find := QueryInput{ClientID: in.ClientID, RefundOrderNo: in.RefundOrderNo}
	if decision.Outcome == RegistrationIndeterminate {
		if decision.Order == nil {
			finish := b.finishContext()
			if !contextActive(finish) {
				return SubmitResult{}, ErrUnavailable
			}
			order, found, err := s.store.LookupRefund(finish, find)
			if err != nil || !found || !matchesQuery(order, find) {
				return SubmitResult{}, ErrUnavailable
			}
			if order.PaymentOrderID != in.PaymentOrderID {
				return SubmitResult{RegistrationDecision: RegistrationDecision{Outcome: RegistrationOrderNoConflict}}, nil
			}
			decision.Order = &order
		}
		if !matchesQuery(*decision.Order, find) || decision.Order.PaymentOrderID != in.PaymentOrderID {
			return SubmitResult{}, ErrUnavailable
		}
		return SubmitResult{RegistrationDecision: decision, Issues: []Issue{IssueRegistrationIndeterminate}}, nil
	}
	if decision.Order != nil &&
		(!matchesQuery(*decision.Order, find) || decision.Order.PaymentOrderID != in.PaymentOrderID) {
		return SubmitResult{}, ErrUnavailable
	}
	out := SubmitResult{RegistrationDecision: decision}
	if !decision.GrantsMockInitiation() {
		return out, nil
	}
	if decision.Order.ID != in.ID {
		return SubmitResult{}, ErrUnavailable
	}
	order, issue := s.observe(b, *decision.Order, MockRefundSourceInitiation, s.mock.InitiateRefund)
	out.Order = &order
	if issue != "" {
		out.Issues = []Issue{issue}
	}
	return out, nil
}

type mockEvidenceObservation struct {
	evidence MockRefundEvidence
	err      error
	// timely records the context/lifecycle deadline decision. A call error
	// still needs that decision for its existing issue classification, but it
	// is never itself a receipt.
	timely   bool
	received bool
}

// mockEvidenceReceived is the single receipt decision for one Mock call. A
// later observation of DeadlineExceeded does not overturn a receipt recorded
// strictly before the child's known absolute deadline: the timer may have fired
// between sampling the receipt time and reading Err. Explicit cancellation,
// unknown errors, a missing deadline, shutdown, and receipt at or after the
// deadline remain rejected. A non-nil Mock error never becomes a received
// observation, even when the context window itself was timely.
func mockEvidenceReceived(ctx context.Context, ctxErr, lifeErr error, at time.Time) bool {
	if ctx == nil || lifeErr != nil {
		return false
	}
	deadline, hasDeadline := ctx.Deadline()
	if ctxErr != nil {
		if !hasDeadline || ctxErr != context.DeadlineExceeded {
			return false
		}
		// The runtime timer fired after the receipt time was sampled. Only the
		// earlier receipt time, together with the actual deadline, can prove
		// that the evidence was timely; without a deadline this stays closed.
	}
	return !hasDeadline || at.Before(deadline)
}

// receiveMockEvidence performs at most one Mock call and samples its outcome at
// the single receipt point. The child context passed to the Mock is already
// bounded by the main window; the explicit deadline check means evidence
// returned after the actual monotonic deadline is never accepted merely because
// the runtime timer has not marked the context yet. A later main-window end must
// not discard that timely evidence; the confirmation path owns the shared
// finish window. Application shutdown remains fail-closed. A Mock-returned
// error keeps the timing decision for classification but is never a receipt.
func (s *Service) receiveMockEvidence(
	b *useCaseBudget,
	order RefundOrder,
	call func(context.Context, RefundOrder) (MockRefundEvidence, error),
) mockEvidenceObservation {
	if !b.mainActive() {
		return mockEvidenceObservation{}
	}
	ctx, cancel := b.mockContext()
	if !contextActive(ctx) || !b.mainActive() {
		cancel()
		return mockEvidenceObservation{}
	}
	evidence, err := call(ctx, order)
	receivedAt := time.Now()
	var lifeErr error
	if b.life != nil {
		lifeErr = b.life.Err()
	}
	timely := mockEvidenceReceived(ctx, ctx.Err(), lifeErr, receivedAt)
	cancel()
	return mockEvidenceObservation{
		evidence: evidence, err: err,
		timely: timely, received: timely && err == nil,
	}
}

func (s *Service) observe(b *useCaseBudget, order RefundOrder, source MockRefundEvidenceSource, call func(context.Context, RefundOrder) (MockRefundEvidence, error)) (RefundOrder, Issue) {
	observation := s.receiveMockEvidence(b, order, call)
	if !observation.received {
		// A Mock error is never evidence. Inside a timely window its existing
		// validation classification is preserved; late or canceled calls stay
		// unavailable.
		if observation.timely &&
			(errors.Is(observation.err, ErrInvalidMockRefundEvidence) || errors.Is(observation.err, ErrMockRefundMismatch)) {
			return order, IssueMockResultInvalid
		}
		return order, IssueMockUnavailable
	}
	evidence := observation.evidence
	if evidence.Source != source {
		return order, IssueMockResultInvalid
	}
	if evidence.Fact == nil {
		if source == MockRefundSourceVerification {
			return order, "" // An actual read-only miss is not a failed attempt.
		}
		return order, IssueMockUnavailable
	}
	result, err := ConfirmableMockResult(order, evidence)
	if err != nil {
		return order, IssueMockResultInvalid
	}
	return s.confirm(b, order, result)
}

func (s *Service) confirm(b *useCaseBudget, order RefundOrder, result Result) (RefundOrder, Issue) {
	ctx := b.main
	// If the main window closes before we send the write, confirmation can
	// still start in the shared finish window. After the write, only read back.
	if !b.mainActive() || !contextActive(ctx) {
		ctx = b.finishContext()
		if !contextActive(ctx) || b.life.Err() != nil {
			return order, IssueConfirmationUnavailable
		}
	}
	saved, err := s.store.ConfirmRefund(ctx, order, result)
	if err == nil && isDurableTerminalFor(saved, order) {
		return saved, ""
	}
	find := QueryInput{ClientID: order.ClientID, RefundOrderNo: order.RefundOrderNo}
	ctx = b.finishContext()
	if !contextActive(ctx) {
		return order, IssueConfirmationUnavailable
	}
	if saved, found, err := s.store.LookupRefund(ctx, find); err == nil && found && isDurableTerminalFor(saved, order) {
		return saved, ""
	}
	return order, IssueConfirmationUnavailable
}

func isDurableTerminalFor(candidate, original RefundOrder) bool {
	return ValidateRefundOrder(candidate) == nil && candidate.Result != ResultUnknown &&
		candidate.ID == original.ID && candidate.ClientID == original.ClientID &&
		candidate.RefundOrderNo == original.RefundOrderNo && candidate.PaymentOrderID == original.PaymentOrderID &&
		candidate.Amount == original.Amount && candidate.Currency == original.Currency
}

package refund

import (
	"context"

	"payment-hub/internal/payment"
)

func (s *Service) Query(ctx context.Context, _ payment.RequestID, input QueryInput) (QueryResult, error) {
	if payment.ValidateClientID(input.ClientID) != nil || ValidateRefundOrderNo(input.RefundOrderNo) != nil {
		return QueryResult{}, ErrInvalidInput
	}
	if !s.ready(ctx) {
		return QueryResult{}, ErrUnavailable
	}
	b := newUseCaseBudget(ctx, s.life)
	defer b.close()
	order, found, err := s.store.LookupRefund(b.main, input)
	if err != nil {
		return QueryResult{}, ErrUnavailable
	}
	if !found {
		return QueryResult{}, ErrNotFound
	}
	if !matchesQuery(order, input) {
		return QueryResult{}, ErrUnavailable
	}
	if order.Result != ResultUnknown {
		return QueryResult{Order: order}, nil
	}
	if s.verificationProbe != nil {
		if issue := s.observeVerificationProbe(b, order); issue != "" {
			return QueryResult{Order: order, Issues: []Issue{issue}}, nil
		}
	}
	order, issue := s.observe(b, order, MockRefundSourceVerification, s.mock.VerifyRefund)
	if issue != "" {
		return QueryResult{Order: order, Issues: []Issue{issue}}, nil
	}
	return QueryResult{Order: order}, nil
}

// observeVerificationProbe runs the test-mode-only gate immediately before the
// one read-only Mock verification. The gate opens at most one bounded control
// observation. If the main processing window or the application lifecycle ends
// while that observation is held, the business path returns without
// verification and without opening a finish lookup. The gate's control call is
// deadline-bounded by the shared hard window so it can drain after release
// instead of truncating its private generation.
func (s *Service) observeVerificationProbe(b *useCaseBudget, order RefundOrder) Issue {
	if !b.mainActive() {
		return IssueMockUnavailable
	}
	ctx, cancel := b.verificationProbeContext()
	done := make(chan error, 1)
	go func() {
		defer cancel()
		done <- s.verificationProbe(ctx, order)
	}()
	var lifeDone <-chan struct{}
	if b.life != nil {
		lifeDone = b.life.Done()
	}
	select {
	case err := <-done:
		if err != nil {
			return IssueMockUnavailable
		}
		return ""
	case <-b.main.Done():
		return IssueMockUnavailable
	case <-lifeDone:
		return IssueMockUnavailable
	}
}

func matchesQuery(order RefundOrder, input QueryInput) bool {
	return order.ClientID == input.ClientID && order.RefundOrderNo == input.RefundOrderNo &&
		ValidateRefundOrder(order) == nil
}

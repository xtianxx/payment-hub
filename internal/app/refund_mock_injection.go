package app

import (
	"context"

	"payment-hub/internal/refund"
	"payment-hub/internal/testcontrol"
)

// selectedRefundResultKey carries the one per-call result already selected by
// the private test control. It never comes from a business field and is only
// present on the test-mode path.
type selectedRefundResultKey struct{}

func withSelectedRefundResult(ctx context.Context, result refund.Result) context.Context {
	return context.WithValue(ctx, selectedRefundResultKey{}, result)
}

func selectedRefundResult(ctx context.Context) (refund.Result, bool) {
	result, ok := ctx.Value(selectedRefundResultKey{}).(refund.Result)
	return result, ok
}

// chooseTestModeRefundResult is the real Mock channel's result policy when the
// test-mode wrapper is installed. The wrapper performs the single control call
// and places the selected result in the context; an absent value keeps the
// normal default SUCCEEDED behavior.
func chooseTestModeRefundResult(ctx context.Context, _ refund.RefundOrder) (refund.Result, error) {
	if result, ok := selectedRefundResult(ctx); ok {
		return result, nil
	}
	return refund.ResultSucceeded, nil
}

// testModeRefundMock is the minimal opt-in v3 injection around the real Mock
// refund channel. For the closed evidence-mode directives it returns one
// in-memory candidate whose four identity fields are copied from the loaded
// refund order and transformed only inside the refund test seam; the real
// channel is not called, so no Mock row or effect is created. Succeeded/FAILED
// directives and untransformed verifications still pass through the real
// channel exactly once.
type testModeRefundMock struct {
	base    refund.Mock
	control *TestMode
}

var _ refund.Mock = (*testModeRefundMock)(nil)

// testRefundEvidenceMode translates the closed private v3 directive set into
// the domain's closed proof-field mode set. Unknown values are rejected by the
// narrow switch; no free-form string reaches evidence construction.
func testRefundEvidenceMode(directive testcontrol.Directive) (refund.TestEvidenceMode, bool) {
	switch directive {
	case testcontrol.DirectiveUnsealedFailed:
		return refund.TestEvidenceUnsealedFailed, true
	case testcontrol.DirectiveMissingRefundID:
		return refund.TestEvidenceMissingRefundID, true
	case testcontrol.DirectiveMismatchRefundID:
		return refund.TestEvidenceMismatchRefundID, true
	case testcontrol.DirectiveMissingPaymentID:
		return refund.TestEvidenceMissingPaymentID, true
	case testcontrol.DirectiveMismatchPaymentID:
		return refund.TestEvidenceMismatchPaymentID, true
	case testcontrol.DirectiveMissingAmount:
		return refund.TestEvidenceMissingAmount, true
	case testcontrol.DirectiveMismatchAmount:
		return refund.TestEvidenceMismatchAmount, true
	case testcontrol.DirectiveMissingCurrency:
		return refund.TestEvidenceMissingCurrency, true
	case testcontrol.DirectiveMismatchCurrency:
		return refund.TestEvidenceMismatchCurrency, true
	case testcontrol.DirectiveNonTerminalResult:
		return refund.TestEvidenceNonTerminal, true
	case testcontrol.DirectiveMissingMockFact:
		return refund.TestEvidenceMissingFact, true
	case testcontrol.DirectiveIndeterminateMock:
		return refund.TestEvidenceIndeterminate, true
	default:
		return "", false
	}
}

func (m *testModeRefundMock) InitiateRefund(ctx context.Context, order refund.RefundOrder) (refund.MockRefundEvidence, error) {
	if m == nil || m.base == nil || m.control == nil {
		return refund.MockRefundEvidence{}, refund.ErrUnavailable
	}
	directive, present, err := m.control.refundInitiationDirective(ctx, order)
	if err != nil {
		return refund.MockRefundEvidence{}, err
	}
	if present {
		if mode, ok := testRefundEvidenceMode(directive); ok {
			return refund.NewTestMockRefundEvidence(order, refund.MockRefundSourceInitiation, mode)
		}
	}
	result := refund.ResultSucceeded
	if present {
		switch directive {
		case testcontrol.DirectiveSucceeded:
			result = refund.ResultSucceeded
		case testcontrol.DirectiveFailed:
			result = refund.ResultFailed
		default:
			return refund.MockRefundEvidence{}, refund.ErrUnavailable
		}
	}
	return m.base.InitiateRefund(withSelectedRefundResult(ctx, result), order)
}

func (m *testModeRefundMock) VerifyRefund(ctx context.Context, order refund.RefundOrder) (refund.MockRefundEvidence, error) {
	if m == nil || m.base == nil || m.control == nil {
		return refund.MockRefundEvidence{}, refund.ErrUnavailable
	}
	directive, present, err := m.control.refundVerificationDirective(ctx, order)
	if err != nil {
		return refund.MockRefundEvidence{}, refund.ErrUnavailable
	}
	if present {
		mode, ok := testRefundEvidenceMode(directive)
		if !ok {
			return refund.MockRefundEvidence{}, refund.ErrUnavailable
		}
		return refund.NewTestMockRefundEvidence(order, refund.MockRefundSourceVerification, mode)
	}
	return m.base.VerifyRefund(ctx, order)
}

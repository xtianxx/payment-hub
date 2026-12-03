package refund

import (
	"context"
	"time"

	"payment-hub/internal/payment"
)

// TestEvidenceMode is the closed set of proof-field transformations the
// test-mode-only Mock injection may deliver. Every mode is a one-shot,
// in-memory candidate; none writes a Mock row or confirms a refund.
type TestEvidenceMode string

const (
	TestEvidenceUnsealedFailed    TestEvidenceMode = "UNSEALED_FAILED"
	TestEvidenceMissingRefundID   TestEvidenceMode = "MISSING_REFUND_ID"
	TestEvidenceMismatchRefundID  TestEvidenceMode = "MISMATCH_REFUND_ID"
	TestEvidenceMissingPaymentID  TestEvidenceMode = "MISSING_ORIGINAL_PAYMENT_ID"
	TestEvidenceMismatchPaymentID TestEvidenceMode = "MISMATCH_ORIGINAL_PAYMENT_ID"
	TestEvidenceMissingAmount     TestEvidenceMode = "MISSING_AMOUNT"
	TestEvidenceMismatchAmount    TestEvidenceMode = "MISMATCH_AMOUNT"
	TestEvidenceMissingCurrency   TestEvidenceMode = "MISSING_CURRENCY"
	TestEvidenceMismatchCurrency  TestEvidenceMode = "MISMATCH_CURRENCY"
	TestEvidenceNonTerminal       TestEvidenceMode = "NON_TERMINAL_RESULT"
	TestEvidenceMissingFact       TestEvidenceMode = "MISSING_MOCK_FACT"
	TestEvidenceIndeterminate     TestEvidenceMode = "INDETERMINATE_MOCK"
)

// NewTestMockRefundEvidence builds one injected candidate for the opt-in test
// seam. The four identity fields are copied from the already-loaded Hub refund
// order and then transformed by mode inside this file, so no caller can widen
// the mutation set or bypass the confirmation gate.
func NewTestMockRefundEvidence(order RefundOrder, source MockRefundEvidenceSource, mode TestEvidenceMode) (MockRefundEvidence, error) {
	switch mode {
	case TestEvidenceMissingFact:
		return MockRefundEvidence{Source: source}, nil
	case TestEvidenceIndeterminate:
		return MockRefundEvidence{}, context.DeadlineExceeded
	}
	fact, err := NewSealedMockRefundFact(order.ID, order.PaymentOrderID, order.Amount, order.Currency, ResultFailed, time.Now().UTC())
	if err != nil {
		return MockRefundEvidence{}, err
	}
	switch mode {
	case TestEvidenceUnsealedFailed:
		fact.sealed = false
	case TestEvidenceMissingRefundID:
		fact.refundID = ""
	case TestEvidenceMismatchRefundID:
		fact.refundID = RefundOrderID(payment.NewUUIDv4())
	case TestEvidenceMissingPaymentID:
		fact.paymentOrderID = ""
	case TestEvidenceMismatchPaymentID:
		fact.paymentOrderID = payment.PaymentOrderID(payment.NewUUIDv4())
	case TestEvidenceMissingAmount:
		fact.amount = 0
	case TestEvidenceMismatchAmount:
		if order.Amount < 1_000_000 {
			fact.amount = order.Amount + 1
		} else {
			fact.amount = order.Amount - 1
		}
	case TestEvidenceMissingCurrency:
		fact.currency = ""
	case TestEvidenceMismatchCurrency:
		fact.currency = "USD"
	case TestEvidenceNonTerminal:
		fact.result = ResultUnknown
	default:
		return MockRefundEvidence{}, ErrInvalidMockRefundEvidence
	}
	return MockRefundEvidence{Source: source, Fact: &fact}, nil
}

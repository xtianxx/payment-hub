package refund

import (
	"errors"
	"time"

	"payment-hub/internal/payment"
)

// Validation classifications are stable and never carry raw storage or Mock
// payloads. They are exported so the HTTP and orchestration layers can map only
// approved categories.
var (
	ErrInvalidClientID              = errors.New("refund: invalid client_id")
	ErrInvalidRefundOrderNo         = errors.New("refund: invalid refund_order_no")
	ErrInvalidRefundOrderID         = errors.New("refund: invalid refund id")
	ErrInvalidPaymentOrderID        = errors.New("refund: invalid payment_order_id")
	ErrInvalidRefundOrder           = errors.New("refund: invalid refund order")
	ErrInvalidRegistrationDecision  = errors.New("refund: invalid registration decision")
	ErrInvalidMockRefundEvidence    = errors.New("refund: invalid mock refund evidence")
	ErrMockRefundMismatch           = errors.New("refund: mock refund evidence mismatch")
	ErrRefundResultAlreadyConfirmed = errors.New("refund: result already confirmed")
)

// ValidateRefundOrderNo checks the client refund order number using the same
// exact byte rule as business order numbers: 1..64 ASCII letters, digits,
// hyphens, or underscores, without trimming, truncation, or case folding.
func ValidateRefundOrderNo(refundOrderNo string) error {
	if payment.ValidateBusinessOrderNo(refundOrderNo) != nil {
		return ErrInvalidRefundOrderNo
	}
	return nil
}

// ValidateRefundOrderID checks the canonical Hub refund UUIDv4 form.
func ValidateRefundOrderID(refundID RefundOrderID) error {
	if payment.ValidateUUIDv4(string(refundID)) != nil {
		return ErrInvalidRefundOrderID
	}
	return nil
}

// ValidatePaymentOrderID checks the canonical original-payment UUIDv4 form
// used by the repository.
func ValidatePaymentOrderID(paymentOrderID payment.PaymentOrderID) error {
	if payment.ValidateUUIDv4(string(paymentOrderID)) != nil {
		return ErrInvalidPaymentOrderID
	}
	return nil
}

// ValidateRefundOrder checks the full persisted refund-order invariants. It
// changes no value.
func ValidateRefundOrder(order RefundOrder) error {
	if ValidateRefundOrderID(order.ID) != nil {
		return ErrInvalidRefundOrder
	}
	if payment.ValidateClientID(order.ClientID) != nil {
		return ErrInvalidRefundOrder
	}
	if ValidateRefundOrderNo(order.RefundOrderNo) != nil {
		return ErrInvalidRefundOrder
	}
	if ValidatePaymentOrderID(order.PaymentOrderID) != nil {
		return ErrInvalidRefundOrder
	}
	if payment.ValidateAmount(order.Amount) != nil {
		return ErrInvalidRefundOrder
	}
	if payment.ValidateCurrency(order.Currency) != nil {
		return ErrInvalidRefundOrder
	}
	if !validResult(order.Result) || !validResultTime(order.Result, order.ConfirmedAt) {
		return ErrInvalidRefundOrder
	}
	if !hasZeroOffset(order.RegisteredAt) {
		return ErrInvalidRefundOrder
	}
	return nil
}

// ValidateRegisterRefundInput checks the caller-supplied identity fields before
// any storage or Mock access. Amount and currency are intentionally not part of
// the input.
func ValidateRegisterRefundInput(input RegisterRefundInput) error {
	if ValidateRefundOrderID(input.ID) != nil {
		return ErrInvalidRefundOrderID
	}
	if payment.ValidateClientID(input.ClientID) != nil {
		return ErrInvalidClientID
	}
	if ValidateRefundOrderNo(input.RefundOrderNo) != nil {
		return ErrInvalidRefundOrderNo
	}
	if ValidatePaymentOrderID(input.PaymentOrderID) != nil {
		return ErrInvalidPaymentOrderID
	}
	return nil
}

// ValidateRegistrationDecision checks the internal consistency of one
// registration decision. It does not read storage and does not decide policy.
func ValidateRegistrationDecision(decision RegistrationDecision) error {
	switch decision.Outcome {
	case RegistrationCreated:
		if decision.Blocking != nil || decision.Order == nil {
			return ErrInvalidRegistrationDecision
		}
		if ValidateRefundOrder(*decision.Order) != nil {
			return ErrInvalidRegistrationDecision
		}
		if decision.Order.Result != ResultUnknown {
			return ErrInvalidRegistrationDecision
		}
	case RegistrationReused:
		if decision.Blocking != nil || decision.Order == nil {
			return ErrInvalidRegistrationDecision
		}
		if ValidateRefundOrder(*decision.Order) != nil {
			return ErrInvalidRegistrationDecision
		}
	case RegistrationIndeterminate:
		if decision.Blocking != nil {
			return ErrInvalidRegistrationDecision
		}
		if decision.Order != nil && ValidateRefundOrder(*decision.Order) != nil {
			return ErrInvalidRegistrationDecision
		}
	case RegistrationOrderNoConflict, RegistrationPaymentNotFound, RegistrationPaymentNotRefundable:
		if decision.Order != nil || decision.Blocking != nil {
			return ErrInvalidRegistrationDecision
		}
	case RegistrationBlocked:
		if decision.Order != nil || decision.Blocking == nil {
			return ErrInvalidRegistrationDecision
		}
		if ValidateRefundOrderNo(decision.Blocking.RefundOrderNo) != nil {
			return ErrInvalidRegistrationDecision
		}
		switch decision.Blocking.Result {
		case ResultUnknown, ResultSucceeded:
		default:
			return ErrInvalidRegistrationDecision
		}
	default:
		return ErrInvalidRegistrationDecision
	}
	return nil
}

// ValidateMockRefundFact checks that a Mock terminal fact is structurally
// complete, terminal, UTC-dated, and sealed. An unsealed matching FAILED value
// is not proof and is rejected.
func ValidateMockRefundFact(fact MockRefundFact) error {
	if err := validateMockRefundFactFields(fact); err != nil {
		return err
	}
	if !fact.sealed {
		return ErrInvalidMockRefundEvidence
	}
	return nil
}

// ConfirmableMockResult is the one confirmation gate shared by the submit and
// query paths. It accepts only:
//   - a structurally valid refund order whose result is still UNKNOWN,
//   - evidence from a Mock initiation or a read-only verification,
//   - a sealed terminal Mock fact,
//   - exact matches on Hub refund ID, original payment ID, amount, and
//     currency.
//
// A matching sealed FAILED fact is confirmable because the unique, immutable
// Mock row proves that no effect occurred and no later success can replace it
// for the same refund ID. A bare result, an unsealed answer, a not-found
// observation, or any mismatch returns an error and never a candidate result.
// The function writes nothing and does not decide whether to call Mock.
func ConfirmableMockResult(order RefundOrder, evidence MockRefundEvidence) (Result, error) {
	if ValidateRefundOrder(order) != nil {
		return Result(""), ErrInvalidRefundOrder
	}
	if order.Result != ResultUnknown {
		return Result(""), ErrRefundResultAlreadyConfirmed
	}
	switch evidence.Source {
	case MockRefundSourceInitiation, MockRefundSourceVerification:
	default:
		return Result(""), ErrInvalidMockRefundEvidence
	}
	if evidence.Fact == nil {
		return Result(""), ErrInvalidMockRefundEvidence
	}
	fact := *evidence.Fact
	if err := ValidateMockRefundFact(fact); err != nil {
		return Result(""), err
	}

	if fact.refundID != order.ID ||
		fact.paymentOrderID != order.PaymentOrderID ||
		fact.amount != order.Amount ||
		fact.currency != order.Currency {
		return Result(""), ErrMockRefundMismatch
	}
	return fact.result, nil
}

func validateMockRefundFactFields(fact MockRefundFact) error {
	if ValidateRefundOrderID(fact.refundID) != nil {
		return ErrInvalidMockRefundEvidence
	}
	if ValidatePaymentOrderID(fact.paymentOrderID) != nil {
		return ErrInvalidMockRefundEvidence
	}
	if payment.ValidateAmount(fact.amount) != nil {
		return ErrInvalidMockRefundEvidence
	}
	if payment.ValidateCurrency(fact.currency) != nil {
		return ErrInvalidMockRefundEvidence
	}
	if fact.result != ResultSucceeded && fact.result != ResultFailed {
		return ErrInvalidMockRefundEvidence
	}
	if fact.decidedAt.IsZero() || !hasZeroOffset(fact.decidedAt) {
		return ErrInvalidMockRefundEvidence
	}
	return nil
}

func validResult(result Result) bool {
	switch result {
	case ResultUnknown, ResultSucceeded, ResultFailed:
		return true
	default:
		return false
	}
}

func validResultTime(result Result, confirmedAt *time.Time) bool {
	if !validResult(result) {
		return false
	}
	if result == ResultUnknown {
		return confirmedAt == nil
	}
	if confirmedAt == nil {
		return false
	}
	return hasZeroOffset(*confirmedAt)
}

// hasZeroOffset checks UTC zero-offset semantics without comparing Location
// identity. It deliberately accepts the zero time, matching the payment
// package.
func hasZeroOffset(at time.Time) bool {
	_, offset := at.Zone()
	return offset == 0
}

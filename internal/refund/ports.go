package refund

import (
	"context"
	"errors"

	"payment-hub/internal/payment"
)

var (
	ErrInvalidInput              = errors.New("refund: invalid input")
	ErrNotFound                  = errors.New("refund: refund not found")
	ErrUnavailable               = errors.New("refund: no reliable decision")
	ErrConfirmationIndeterminate = errors.New("refund: confirmation commit not confirmed")
	// ErrHideRollbackReceipt is a test-only control signal returned by a
	// pre-commit hook. The store must first perform and confirm the real
	// rollback, then report an indeterminate receipt as if the commit response
	// had been lost. It carries no storage, protocol, or credential details.
	ErrHideRollbackReceipt = errors.New("refund: hide rollback receipt")
)

type SubmitInput struct {
	ClientID       string
	RefundOrderNo  string
	PaymentOrderID payment.PaymentOrderID
}

type QueryInput struct {
	ClientID      string
	RefundOrderNo string
}

type Issue string

const (
	IssueRegistrationIndeterminate Issue = "REFUND_REGISTRATION_INDETERMINATE"
	IssueMockUnavailable           Issue = "MOCK_REFUND_UNAVAILABLE"
	IssueMockResultInvalid         Issue = "MOCK_REFUND_RESULT_INVALID"
	IssueConfirmationUnavailable   Issue = "REFUND_CONFIRMATION_UNAVAILABLE"
)

// SubmitResult carries the store's durable registration classification. When
// a later confirmation is durable, the returned Order includes that result.
type SubmitResult struct {
	RegistrationDecision
	Issues []Issue
}

type QueryResult struct {
	Order  RefundOrder
	Issues []Issue
}

type Store interface {
	RegisterRefund(context.Context, RegisterRefundInput) (RegistrationDecision, error)
	LookupRefund(context.Context, QueryInput) (RefundOrder, bool, error)
	ConfirmRefund(context.Context, RefundOrder, Result) (RefundOrder, error)
}

type Mock interface {
	InitiateRefund(context.Context, RefundOrder) (MockRefundEvidence, error)
	VerifyRefund(context.Context, RefundOrder) (MockRefundEvidence, error)
}

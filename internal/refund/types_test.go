package refund

import (
	"testing"
	"time"

	"payment-hub/internal/payment"
)

const (
	refundDomainTestOrderID   = RefundOrderID("8b3e19bd-909a-467d-94c7-bf713984f03c")
	refundDomainTestPaymentID = payment.PaymentOrderID("1f0a2b3c-4d5e-4f60-8a9b-0c1d2e3f4a5b")
	refundDomainTestOtherID   = RefundOrderID("0f9e8d7c-6b5a-4c3d-9e2f-1a0b9c8d7e6f")
	refundDomainTestClientID  = "client-a"
	refundDomainTestOrderNo   = "refund_001-A"
)

func refundDomainTestTime() time.Time {
	return time.Date(2026, 12, 3, 10, 0, 0, 123456789, time.UTC)
}

func refundDomainTestTimePtr(at time.Time) *time.Time {
	return &at
}

// refundDomainTestOrder returns a structurally valid UNKNOWN refund order.
func refundDomainTestOrder() RefundOrder {
	return RefundOrder{
		ID:             refundDomainTestOrderID,
		ClientID:       refundDomainTestClientID,
		RefundOrderNo:  refundDomainTestOrderNo,
		PaymentOrderID: refundDomainTestPaymentID,
		Amount:         100,
		Currency:       "CNY",
		Result:         ResultUnknown,
		RegisteredAt:   refundDomainTestTime(),
	}
}

// refundDomainTestConfirmedOrder returns a structurally valid terminal refund
// order.
func refundDomainTestConfirmedOrder(result Result) RefundOrder {
	order := refundDomainTestOrder()
	order.Result = result
	order.ConfirmedAt = refundDomainTestTimePtr(refundDomainTestTime())
	return order
}

// refundDomainTestSealedFactFor constructs a distinct, structurally valid
// sealed fact. Mismatch tests use separate facts rather than mutating one.
func refundDomainTestSealedFactFor(
	refundID RefundOrderID,
	paymentID payment.PaymentOrderID,
	amount int64,
	currency string,
	result Result,
) MockRefundFact {
	fact, err := NewSealedMockRefundFact(
		refundID,
		paymentID,
		amount,
		currency,
		result,
		refundDomainTestTime(),
	)
	if err != nil {
		panic("refund domain test: invalid sealed fact: " + err.Error())
	}
	return fact
}

// refundDomainTestSealedFact returns a sealed, matching Mock terminal fact.
func refundDomainTestSealedFact() MockRefundFact {
	return refundDomainTestSealedFactFor(
		refundDomainTestOrderID,
		refundDomainTestPaymentID,
		100,
		"CNY",
		ResultSucceeded,
	)
}

func TestRegistrationDecisionGrantsMockInitiation(t *testing.T) {
	unknown := refundDomainTestOrder()
	succeeded := refundDomainTestConfirmedOrder(ResultSucceeded)
	blocking := &BlockingRefund{RefundOrderNo: "refund-existing", Result: ResultUnknown}

	cases := []struct {
		name     string
		decision RegistrationDecision
		want     bool
	}{
		{
			name:     "created_confirmed_commit",
			decision: RegistrationDecision{Outcome: RegistrationCreated, Order: &unknown},
			want:     true,
		},
		{
			name:     "reused_read_back",
			decision: RegistrationDecision{Outcome: RegistrationReused, Order: &unknown},
			want:     false,
		},
		{
			name:     "reused_terminal_read_back",
			decision: RegistrationDecision{Outcome: RegistrationReused, Order: &succeeded},
			want:     false,
		},
		{
			name:     "indeterminate_without_read_back",
			decision: RegistrationDecision{Outcome: RegistrationIndeterminate},
			want:     false,
		},
		{
			name:     "indeterminate_read_back",
			decision: RegistrationDecision{Outcome: RegistrationIndeterminate, Order: &unknown},
			want:     false,
		},
		{
			name:     "blocked",
			decision: RegistrationDecision{Outcome: RegistrationBlocked, Blocking: blocking},
			want:     false,
		},
		{
			name:     "order_no_conflict",
			decision: RegistrationDecision{Outcome: RegistrationOrderNoConflict},
			want:     false,
		},
		{
			name:     "payment_not_found",
			decision: RegistrationDecision{Outcome: RegistrationPaymentNotFound},
			want:     false,
		},
		{
			name:     "payment_not_refundable",
			decision: RegistrationDecision{Outcome: RegistrationPaymentNotRefundable},
			want:     false,
		},
		{
			name:     "zero_decision",
			decision: RegistrationDecision{},
			want:     false,
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.decision.GrantsMockInitiation(); got != tc.want {
				t.Fatalf("GrantsMockInitiation() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestNewSealedMockRefundFact(t *testing.T) {
	cases := []struct {
		name       string
		refundID   RefundOrderID
		paymentID  payment.PaymentOrderID
		amount     int64
		currency   string
		result     Result
		decidedAt  time.Time
		wantErr    bool
		wantSealed bool
	}{
		{
			name:       "succeeded",
			refundID:   refundDomainTestOrderID,
			paymentID:  refundDomainTestPaymentID,
			amount:     100,
			currency:   "CNY",
			result:     ResultSucceeded,
			decidedAt:  refundDomainTestTime(),
			wantSealed: true,
		},
		{
			name:       "failed",
			refundID:   refundDomainTestOrderID,
			paymentID:  refundDomainTestPaymentID,
			amount:     1,
			currency:   "CNY",
			result:     ResultFailed,
			decidedAt:  refundDomainTestTime(),
			wantSealed: true,
		},
		{
			name:       "unknown_result",
			refundID:   refundDomainTestOrderID,
			paymentID:  refundDomainTestPaymentID,
			amount:     100,
			currency:   "CNY",
			result:     ResultUnknown,
			decidedAt:  refundDomainTestTime(),
			wantErr:    true,
			wantSealed: false,
		},
		{
			name:       "invalid_amount",
			refundID:   refundDomainTestOrderID,
			paymentID:  refundDomainTestPaymentID,
			amount:     0,
			currency:   "CNY",
			result:     ResultFailed,
			decidedAt:  refundDomainTestTime(),
			wantErr:    true,
			wantSealed: false,
		},
		{
			name:       "non_utc_decided_at",
			refundID:   refundDomainTestOrderID,
			paymentID:  refundDomainTestPaymentID,
			amount:     100,
			currency:   "CNY",
			result:     ResultFailed,
			decidedAt:  time.Date(2026, 12, 3, 18, 0, 0, 0, time.FixedZone("CST", 8*60*60)),
			wantErr:    true,
			wantSealed: false,
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			fact, err := NewSealedMockRefundFact(
				tc.refundID,
				tc.paymentID,
				tc.amount,
				tc.currency,
				tc.result,
				tc.decidedAt,
			)
			if tc.wantErr {
				if err == nil {
					t.Fatal("expected error, got nil")
				}
				if fact.Sealed() {
					t.Fatal("failed constructor returned a sealed fact")
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if fact.Sealed() != tc.wantSealed {
				t.Fatalf("Sealed() = %v, want %v", fact.Sealed(), tc.wantSealed)
			}
			if fact.RefundID() != tc.refundID ||
				fact.PaymentOrderID() != tc.paymentID ||
				fact.Amount() != tc.amount ||
				fact.Currency() != tc.currency ||
				fact.Result() != tc.result ||
				!fact.DecidedAt().Equal(tc.decidedAt) {
				t.Fatalf("constructor changed or dropped fact fields: %+v", fact)
			}
		})
	}
}

func TestZeroMockRefundFactIsNotSealed(t *testing.T) {
	var fact MockRefundFact
	if fact.Sealed() {
		t.Fatal("zero fact must not be sealed")
	}
}

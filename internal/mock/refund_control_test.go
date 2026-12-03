package mock

import (
	"context"
	"errors"
	"testing"
	"time"

	"payment-hub/internal/payment"
	"payment-hub/internal/refund"
)

func TestRefundVerificationEntry(t *testing.T) {
	order := refund.RefundOrder{
		ID:             refund.RefundOrderID(payment.NewUUIDv4()),
		ClientID:       "client",
		RefundOrderNo:  "R-VERIFY",
		PaymentOrderID: payment.PaymentOrderID(payment.NewUUIDv4()),
		Amount:         100,
		Currency:       "CNY",
		Result:         refund.ResultUnknown,
		RegisteredAt:   time.Now().UTC(),
	}
	db := newMockUnitDB()
	defaultChannel := NewRefundChannel(db, nil)
	seen := 0
	observed := defaultChannel.WithVerificationEntry(func(ctx context.Context, id refund.RefundOrderID) error {
		if ctx != t.Context() || id != order.ID || db.queryCalls != 0 {
			t.Fatal("verification entry did not precede the lookup with the original context and ID")
		}
		seen++
		return errors.New("control fault")
	})
	if _, err := observed.VerifyRefund(t.Context(), order); !errors.Is(err, refund.ErrUnavailable) || seen != 1 || db.queryCalls != 0 {
		t.Fatal("failed control observation must prevent lookup and sanitize the error")
	}
	evidence, err := defaultChannel.VerifyRefund(t.Context(), order)
	if err != nil || evidence.Source != refund.MockRefundSourceVerification || evidence.Fact != nil ||
		seen != 1 || db.queryCalls != 1 || db.beginCalls != 0 {
		t.Fatal("default channel was changed or the verification miss was not read-only")
	}
}

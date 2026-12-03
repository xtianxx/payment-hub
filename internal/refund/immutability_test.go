package refund_test

import (
	"errors"
	"reflect"
	"testing"
	"time"

	"payment-hub/internal/payment"
	"payment-hub/internal/refund"
)

const (
	immutabilityTestRefundID  = refund.RefundOrderID("8b3e19bd-909a-467d-94c7-bf713984f03c")
	immutabilityTestPaymentID = payment.PaymentOrderID("1f0a2b3c-4d5e-4f60-8a9b-0c1d2e3f4a5b")
)

func immutabilityTestOrder() refund.RefundOrder {
	return refund.RefundOrder{
		ID:             immutabilityTestRefundID,
		ClientID:       "client-a",
		RefundOrderNo:  "refund_001-A",
		PaymentOrderID: immutabilityTestPaymentID,
		Amount:         100,
		Currency:       "CNY",
		Result:         refund.ResultUnknown,
		RegisteredAt:   time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC),
	}
}

func immutabilityTestSealedFact(t *testing.T) refund.MockRefundFact {
	t.Helper()
	fact, err := refund.NewSealedMockRefundFact(
		immutabilityTestRefundID,
		immutabilityTestPaymentID,
		100,
		"CNY",
		refund.ResultSucceeded,
		time.Date(2026, 12, 3, 10, 1, 0, 0, time.UTC),
	)
	if err != nil {
		t.Fatalf("NewSealedMockRefundFact() error = %v", err)
	}
	return fact
}

// TestSealedMockRefundFactHasNoMutableExportedContent is the regression guard
// for the previous design: an external caller could copy a sealed fact, change
// an exported field (even SUCCEEDED to FAILED), and have the copy still
// validate because the private sealed marker came along. The fact's content is
// now held in private fields, so a copy cannot be changed through Go code.
func TestSealedMockRefundFactHasNoMutableExportedContent(t *testing.T) {
	fact := immutabilityTestSealedFact(t)

	typ := reflect.TypeOf(fact)
	for i := 0; i < typ.NumField(); i++ {
		field := typ.Field(i)
		if field.PkgPath == "" {
			t.Fatalf("field %s is exported; a caller could copy a sealed fact and mutate it", field.Name)
		}
	}

	value := reflect.ValueOf(&fact).Elem()
	for i := 0; i < value.NumField(); i++ {
		if value.Field(i).CanSet() {
			t.Fatalf("field %s is settable from another package", typ.Field(i).Name)
		}
	}

	copied := fact
	if !copied.Sealed() {
		t.Fatal("copied sealed fact lost its seal")
	}
	if copied.RefundID() != immutabilityTestRefundID ||
		copied.PaymentOrderID() != immutabilityTestPaymentID ||
		copied.Amount() != 100 ||
		copied.Currency() != "CNY" ||
		copied.Result() != refund.ResultSucceeded ||
		!copied.DecidedAt().Equal(time.Date(2026, 12, 3, 10, 1, 0, 0, time.UTC)) {
		t.Fatalf("copied fact accessors changed content: %+v", copied)
	}
}

func TestSealedMockRefundFactConfirmsThroughPublicAPI(t *testing.T) {
	result, err := refund.ConfirmableMockResult(
		immutabilityTestOrder(),
		refund.MockRefundEvidence{
			Source: refund.MockRefundSourceInitiation,
			Fact:   immutabilityTestFactPtr(immutabilityTestSealedFact(t)),
		},
	)
	if err != nil {
		t.Fatalf("ConfirmableMockResult() error = %v", err)
	}
	if result != refund.ResultSucceeded {
		t.Fatalf("ConfirmableMockResult() = %q, want %q", result, refund.ResultSucceeded)
	}
}

func TestZeroMockRefundFactCannotConfirm(t *testing.T) {
	var zero refund.MockRefundFact
	if err := refund.ValidateMockRefundFact(zero); !errors.Is(err, refund.ErrInvalidMockRefundEvidence) {
		t.Fatalf("ValidateMockRefundFact(zero) error = %v, want %v", err, refund.ErrInvalidMockRefundEvidence)
	}
	result, err := refund.ConfirmableMockResult(
		immutabilityTestOrder(),
		refund.MockRefundEvidence{Source: refund.MockRefundSourceInitiation, Fact: &zero},
	)
	if !errors.Is(err, refund.ErrInvalidMockRefundEvidence) {
		t.Fatalf("ConfirmableMockResult(zero) error = %v, want %v", err, refund.ErrInvalidMockRefundEvidence)
	}
	if result != refund.Result("") {
		t.Fatalf("ConfirmableMockResult(zero) result = %q, want empty", result)
	}
}

func immutabilityTestFactPtr(fact refund.MockRefundFact) *refund.MockRefundFact {
	return &fact
}

package app

import (
	"context"
	"testing"
	"time"

	"payment-hub/internal/payment"
	"payment-hub/internal/refund"
	"payment-hub/internal/testcontrol"
	"payment-hub/tests/harness"
)

type appRefundMockStub struct {
	initiate func(context.Context, refund.RefundOrder) (refund.MockRefundEvidence, error)
	verify   func(context.Context, refund.RefundOrder) (refund.MockRefundEvidence, error)
}

func (m appRefundMockStub) InitiateRefund(ctx context.Context, order refund.RefundOrder) (refund.MockRefundEvidence, error) {
	return m.initiate(ctx, order)
}

func (m appRefundMockStub) VerifyRefund(ctx context.Context, order refund.RefundOrder) (refund.MockRefundEvidence, error) {
	return m.verify(ctx, order)
}

func TestChooseTestModeRefundResult(t *testing.T) {
	if got, err := chooseTestModeRefundResult(context.Background(), refund.RefundOrder{}); err != nil || got != refund.ResultSucceeded {
		t.Fatalf("default result = %s/%v, want SUCCEEDED/nil", got, err)
	}
	ctx := withSelectedRefundResult(context.Background(), refund.ResultFailed)
	if got, err := chooseTestModeRefundResult(ctx, refund.RefundOrder{}); err != nil || got != refund.ResultFailed {
		t.Fatalf("selected result = %s/%v, want FAILED/nil", got, err)
	}
}

func TestRefundMockVerificationInjection(t *testing.T) {
	const generation = 1
	observer, socket := queryAdapterStartObserver(t, testcontrol.Version3, generation)
	tm := queryAdapterOpen(t, socket, testcontrol.Version3, generation)
	hold, err := observer.HoldRefundVerification(generation)
	if err != nil {
		t.Fatal("verification injection hold arm failed")
	}
	baseCalls := 0
	base := appRefundMockStub{
		initiate: func(context.Context, refund.RefundOrder) (refund.MockRefundEvidence, error) {
			t.Fatal("verification injection called base initiation")
			return refund.MockRefundEvidence{}, nil
		},
		verify: func(context.Context, refund.RefundOrder) (refund.MockRefundEvidence, error) {
			baseCalls++
			return refund.MockRefundEvidence{}, nil
		},
	}
	injected := &testModeRefundMock{base: base, control: tm}
	order := refund.RefundOrder{
		ID:             refund.RefundOrderID(payment.NewUUIDv4()),
		ClientID:       "client",
		RefundOrderNo:  "R-VERIFY-INJECT",
		PaymentOrderID: payment.PaymentOrderID(payment.NewUUIDv4()),
		Amount:         100,
		Currency:       "CNY",
		Result:         refund.ResultUnknown,
		RegisteredAt:   time.Now().UTC(),
	}
	ctx, cancel := context.WithTimeout(t.Context(), testmodeTestBudget)
	defer cancel()
	type outcome struct {
		evidence refund.MockRefundEvidence
		err      error
	}
	done := make(chan outcome, 1)
	go func() {
		evidence, err := injected.VerifyRefund(ctx, order)
		done <- outcome{evidence: evidence, err: err}
	}()
	binding, err := hold.Wait(ctx)
	if err != nil {
		t.Fatal("verification injection hold wait failed")
	}
	if binding.RefundID != string(order.ID) || binding.Generation != generation {
		t.Fatal("verification injection hold binding mismatch")
	}
	if err := hold.Release(testcontrol.DirectiveMismatchAmount); err != nil {
		t.Fatal("verification injection directive release failed")
	}
	var got outcome
	select {
	case got = <-done:
	case <-ctx.Done():
		t.Fatal("verification injection did not finish")
	}
	if got.err != nil || got.evidence.Fact == nil || got.evidence.Source != refund.MockRefundSourceVerification {
		t.Fatalf("verification injection evidence = %+v/%v", got.evidence, got.err)
	}
	if got.evidence.Fact.Amount() != order.Amount+1 ||
		got.evidence.Fact.PaymentOrderID() != order.PaymentOrderID ||
		got.evidence.Fact.Currency() != order.Currency {
		t.Fatal("verification injection did not preserve the matching fields and mutate amount")
	}
	if baseCalls != 0 {
		t.Fatalf("verification injection reached the real Mock %d times", baseCalls)
	}
	queryAdapterSeal(t, tm)
	_, counts, ok := observer.SealedGeneration(generation)
	if !ok || counts != (harness.Counts{RefundVerification: 1}) {
		t.Fatalf("verification injection counts = %+v", counts)
	}
}

func TestRefundMockUnsealedFailedInjection(t *testing.T) {
	const generation = 1
	observer, socket := queryAdapterStartObserver(t, testcontrol.Version3, generation)
	tm := queryAdapterOpen(t, socket, testcontrol.Version3, generation)
	hold, err := observer.HoldRefundInitiation(generation)
	if err != nil {
		t.Fatal("unsealed injection hold arm failed")
	}
	baseCalls := 0
	base := appRefundMockStub{
		initiate: func(context.Context, refund.RefundOrder) (refund.MockRefundEvidence, error) {
			baseCalls++
			return refund.MockRefundEvidence{Source: refund.MockRefundSourceInitiation}, nil
		},
		verify: func(context.Context, refund.RefundOrder) (refund.MockRefundEvidence, error) {
			t.Fatal("unsealed injection called base verification")
			return refund.MockRefundEvidence{}, nil
		},
	}
	injected := &testModeRefundMock{base: base, control: tm}
	order := refund.RefundOrder{
		ID:             refund.RefundOrderID(payment.NewUUIDv4()),
		ClientID:       "client",
		RefundOrderNo:  "R-INJECT",
		PaymentOrderID: payment.PaymentOrderID(payment.NewUUIDv4()),
		Amount:         100,
		Currency:       "CNY",
		Result:         refund.ResultUnknown,
		RegisteredAt:   time.Now().UTC(),
	}
	ctx, cancel := context.WithTimeout(t.Context(), testmodeTestBudget)
	defer cancel()
	type outcome struct {
		evidence refund.MockRefundEvidence
		err      error
	}
	done := make(chan outcome, 1)
	go func() {
		evidence, err := injected.InitiateRefund(ctx, order)
		done <- outcome{evidence: evidence, err: err}
	}()
	binding, err := hold.Wait(ctx)
	if err != nil {
		t.Fatal("unsealed injection hold wait failed")
	}
	if binding.RefundID != string(order.ID) || binding.Generation != generation {
		t.Fatal("unsealed injection hold binding mismatch")
	}
	if err := hold.Release(testcontrol.DirectiveUnsealedFailed); err != nil {
		t.Fatal("unsealed injection directive release failed")
	}
	var got outcome
	select {
	case got = <-done:
	case <-ctx.Done():
		t.Fatal("unsealed injection did not finish")
	}
	if got.err != nil || got.evidence.Fact == nil {
		t.Fatalf("unsealed injection evidence = %+v/%v", got.evidence, got.err)
	}
	fact := got.evidence.Fact
	if got.evidence.Source != refund.MockRefundSourceInitiation ||
		fact.Sealed() ||
		fact.RefundID() != order.ID ||
		fact.PaymentOrderID() != order.PaymentOrderID ||
		fact.Amount() != order.Amount ||
		fact.Currency() != order.Currency ||
		fact.Result() != refund.ResultFailed {
		t.Fatal("unsealed injection did not preserve the four matching fields and FAILED result")
	}
	if baseCalls != 0 {
		t.Fatalf("unsealed injection reached the real Mock %d times", baseCalls)
	}
	queryAdapterSeal(t, tm)
	_, counts, ok := observer.SealedGeneration(generation)
	if !ok || counts != (harness.Counts{RefundInitiation: 1}) {
		t.Fatalf("unsealed injection counts = %+v, want one initiation and no effect", counts)
	}
}

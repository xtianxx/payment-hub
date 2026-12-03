package app

import (
	"context"
	"errors"
	"testing"

	"payment-hub/internal/payment"
	"payment-hub/internal/refund"
	"payment-hub/internal/testcontrol"
)

func TestRefundControlAdapter(t *testing.T) {
	const generation = 1
	var disabled *TestMode
	if disabled.refundControlEnabled() || (&TestMode{version: testcontrol.Version3}).refundControlEnabled() {
		t.Fatal("refund control enabled without a negotiated session")
	}
	observer, socket := queryAdapterStartObserver(t, testcontrol.Version3, generation)
	tm := queryAdapterOpen(t, socket, testcontrol.Version3, generation)
	if !tm.refundControlEnabled() {
		t.Fatal("negotiated refund control not enabled")
	}
	ctx, cancel := context.WithTimeout(t.Context(), testmodeTestBudget)
	defer cancel()
	order := refund.RefundOrder{ID: refund.RefundOrderID(payment.NewUUIDv4())}
	got, err := tm.chooseRefundResult(ctx, order)
	if err != nil || got != refund.ResultSucceeded {
		t.Fatal("unheld initiation did not preserve the default decision")
	}
	hold, err := observer.HoldRefundInitiation(generation)
	if err != nil {
		t.Fatal("arm explicit refund failure")
	}
	type outcome struct {
		result refund.Result
		err    error
	}
	done := make(chan outcome, 1)
	order.ID = refund.RefundOrderID(payment.NewUUIDv4())
	go func() {
		result, err := tm.chooseRefundResult(ctx, order)
		done <- outcome{result, err}
	}()
	binding, err := hold.Wait(ctx)
	if err != nil || binding.RefundID != string(order.ID) || binding.Generation != generation {
		t.Fatal("refund hold bound to a different invocation")
	}
	if err := hold.Release(testcontrol.DirectiveFailed); err != nil {
		t.Fatal("release explicit refund failure")
	}
	select {
	case result := <-done:
		if result.err != nil || result.result != refund.ResultFailed {
			t.Fatal("explicit failure was not propagated to the Mock")
		}
	case <-ctx.Done():
		t.Fatal("refund initiation did not finish after release")
	}
	if err := tm.observeRefundVerification(ctx, order.ID); err != nil {
		t.Fatal("refund verification could not be recorded")
	}
	gateBarrier, err := observer.ArmNextCommittedPoint(generation, testcontrol.PointRefundVerifying)
	if err != nil {
		t.Fatal("refund verification gate could not be armed")
	}
	gateDone := make(chan error, 1)
	go func() {
		gateDone <- tm.observeRefundVerificationProbe(ctx, order)
	}()
	if _, err := gateBarrier.Wait(ctx); err != nil {
		t.Fatal("refund verification gate did not arrive")
	}
	if err := gateBarrier.Release(testcontrol.ActionContinue); err != nil {
		t.Fatal("refund verification gate could not be released")
	}
	select {
	case err := <-gateDone:
		if err != nil {
			t.Fatal("refund verification gate failed")
		}
	case <-ctx.Done():
		t.Fatal("refund verification gate did not finish")
	}
	queryAdapterSeal(t, tm)
	_, counts, ok := observer.SealedGeneration(generation)
	if !ok || counts.RefundInitiation != 2 || counts.RefundVerification != 1 ||
		counts.Payment != 0 || counts.Query != 0 {
		t.Fatal("refund control did not keep independent call counts")
	}
}

func TestRefundControlAdapterSeparatesCommitFaults(t *testing.T) {
	const generation = 1
	observer, socket := queryAdapterStartObserver(t, testcontrol.Version3, generation)
	tm := queryAdapterOpen(t, socket, testcontrol.Version3, generation)
	ctx, cancel := context.WithTimeout(t.Context(), testmodeTestBudget)
	defer cancel()
	id := refund.RefundOrderID(payment.NewUUIDv4())
	for _, tc := range []struct {
		point  testcontrol.Point
		action testcontrol.Action
		want   error
	}{
		{testcontrol.PointRefundRegistering, testcontrol.ActionRollbackHidden, refund.ErrHideRollbackReceipt},
		{testcontrol.PointRefundMockCommitted, testcontrol.ActionReplyHidden, testcontrol.ErrReplyHidden},
		{testcontrol.PointRefundConfirmed, testcontrol.ActionContinue, nil},
	} {
		barrier, err := observer.ArmNextCommittedPoint(generation, tc.point)
		if err != nil {
			t.Fatalf("arm refund stage %s: %v", tc.point, err)
		}
		done := make(chan error, 1)
		go func() { done <- tm.refundStage(tc.point)(ctx, id) }()
		if _, err := barrier.Wait(ctx); err != nil {
			t.Fatalf("wait for refund stage %s: %v", tc.point, err)
		}
		binding, ok := barrier.Binding()
		if !ok || binding.OrderID != string(id) || binding.Generation != generation {
			t.Fatalf("unexpected binding for refund stage %s", tc.point)
		}
		if err := barrier.Release(tc.action); err != nil {
			t.Fatalf("release refund stage %s: %v", tc.point, err)
		}
		select {
		case got := <-done:
			if !errors.Is(got, tc.want) {
				t.Fatalf("refund stage %s returned %v, want %v", tc.point, got, tc.want)
			}
		case <-ctx.Done():
			t.Fatalf("refund stage %s did not finish", tc.point)
		}
	}
	queryAdapterSeal(t, tm)
}

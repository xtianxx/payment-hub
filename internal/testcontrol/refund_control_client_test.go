package testcontrol_test

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"payment-hub/internal/testcontrol"
	"payment-hub/tests/harness"
)

type refundClientEntryResult struct {
	token testcontrol.RefundCall
	err   error
}

type refundClientReachResult struct {
	err error
}

func refundClientStartObserverTimeout(t *testing.T, timeout time.Duration, generations ...uint64) (*harness.Observer, string) {
	t.Helper()
	dir := clientTestNewDir(t)
	socket := filepath.Join(dir, "s")
	ctx, cancel := context.WithTimeout(context.Background(), clientTestBudget)
	defer cancel()
	obs, err := harness.StartObserver(ctx, harness.ObserverConfig{
		Socket:         socket,
		RunID:          clientTestRunID,
		Epoch:          clientTestEpoch,
		BarrierTimeout: timeout,
		Version:        testcontrol.Version3,
	})
	if err != nil {
		t.Fatal("start v3 observer for refund reach test failed")
	}
	t.Cleanup(func() {
		closeCtx, closeCancel := context.WithTimeout(context.Background(), clientTestBudget)
		defer closeCancel()
		_ = obs.Close(closeCtx)
	})
	for _, generation := range generations {
		if err := obs.Expect(generation); err != nil {
			t.Fatal("expect refund reach generation failed")
		}
	}
	return obs, socket
}

func refundClientAwaitReach(t *testing.T, ch <-chan refundClientReachResult, ctx context.Context) error {
	t.Helper()
	select {
	case result := <-ch:
		return result.err
	case <-ctx.Done():
		t.Fatal("refund reach did not complete")
		return nil
	}
}

func refundClientAwaitEntry(t *testing.T, ch <-chan refundClientEntryResult, ctx context.Context) refundClientEntryResult {
	t.Helper()
	select {
	case result := <-ch:
		return result
	case <-ctx.Done():
		t.Fatal("refund initiation entry did not complete")
		return refundClientEntryResult{}
	}
}

// refundClientProbeContext builds the context contract the refund use case
// hands to RefundReachUntil: HTTP request cancellation is already detached, the
// application lifetime still cancels it, and one absolute hard deadline bounds
// it.
func refundClientProbeContext(t *testing.T, request, life context.Context, deadline time.Time) context.Context {
	t.Helper()
	probe, cancelProbe := context.WithDeadline(context.WithoutCancel(request), deadline)
	stopLife := context.AfterFunc(life, cancelProbe)
	t.Cleanup(func() {
		stopLife()
		cancelProbe()
	})
	return probe
}

func TestRefundControlClient(t *testing.T) {
	t.Run("v3_hold_failed_directive_and_verification", func(t *testing.T) {
		obs, socket := queryClientStartObserver(t, testcontrol.Version3, 1)
		client := queryClientDial(t, socket, testcontrol.Version3, 1)
		hold, err := obs.HoldRefundInitiation(1)
		if err != nil {
			t.Fatal("hold refund initiation failed")
		}

		ctx, cancel := context.WithTimeout(context.Background(), clientTestBudget)
		defer cancel()
		entry := make(chan refundClientEntryResult, 1)
		go func() {
			token, err := client.RefundInitiation(ctx, clientTestOrderA)
			entry <- refundClientEntryResult{token: token, err: err}
		}()

		binding, err := hold.Wait(ctx)
		if err != nil {
			t.Fatal("refund hold wait failed")
		}
		if binding.RunID != clientTestRunID || binding.Epoch != clientTestEpoch ||
			binding.Generation != 1 || binding.CallSeq != 1 ||
			binding.RefundID != clientTestOrderA {
			t.Fatal("refund binding identity mismatch")
		}
		select {
		case result := <-entry:
			t.Fatalf("refund entry returned before release: err=%v", result.err)
		default:
		}

		if err := hold.Release(testcontrol.DirectiveFailed); err != nil {
			t.Fatal("refund hold release failed")
		}
		result := refundClientAwaitEntry(t, entry, ctx)
		if result.err != nil {
			t.Fatal("refund initiation entry failed")
		}
		directive, ok := result.token.Directive()
		if !ok || directive != testcontrol.DirectiveFailed {
			t.Fatal("refund token did not carry the explicit FAILED directive")
		}
		if directive, ok := (testcontrol.RefundCall{}).Directive(); ok || directive != "" {
			t.Fatal("zero refund call reported a directive")
		}

		if err := client.RefundVerification(ctx, clientTestOrderA); err != nil {
			t.Fatal("refund verification entry failed")
		}
		receipt, err := client.Seal(ctx)
		if err != nil {
			t.Fatal("seal after refund entries failed")
		}
		if receipt.LastSeq != 2 {
			t.Fatal("refund receipt sequence mismatch")
		}
		sealedReceipt, counts, ok := obs.SealedGeneration(1)
		wantCounts := harness.Counts{RefundInitiation: 1, RefundVerification: 1}
		if !ok || sealedReceipt != receipt || counts != wantCounts {
			t.Fatal("sealed refund generation proof mismatch")
		}
	})

	t.Run("v3_succeeded_directive", func(t *testing.T) {
		obs, socket := queryClientStartObserver(t, testcontrol.Version3, 1)
		client := queryClientDial(t, socket, testcontrol.Version3, 1)
		hold, err := obs.HoldRefundInitiation(1)
		if err != nil {
			t.Fatal("hold refund initiation failed")
		}
		ctx, cancel := context.WithTimeout(context.Background(), clientTestBudget)
		defer cancel()
		entry := make(chan refundClientEntryResult, 1)
		go func() {
			token, err := client.RefundInitiation(ctx, clientTestOrderA)
			entry <- refundClientEntryResult{token: token, err: err}
		}()
		if _, err := hold.Wait(ctx); err != nil {
			t.Fatal("refund hold wait failed")
		}
		if err := hold.Release(testcontrol.DirectiveSucceeded); err != nil {
			t.Fatal("refund hold release failed")
		}
		result := refundClientAwaitEntry(t, entry, ctx)
		if result.err != nil {
			t.Fatal("refund initiation entry failed")
		}
		directive, ok := result.token.Directive()
		if !ok || directive != testcontrol.DirectiveSucceeded {
			t.Fatal("refund token did not carry the explicit SUCCEEDED directive")
		}
		if _, err := client.Seal(ctx); err != nil {
			t.Fatal("seal after refund entry failed")
		}
	})

	t.Run("refund_control_requires_v3", func(t *testing.T) {
		for _, version := range []int{testcontrol.Version, testcontrol.Version2} {
			obs, socket := queryClientStartObserver(t, version, 1)
			client := queryClientDial(t, socket, version, 1)
			ctx, cancel := context.WithTimeout(context.Background(), clientTestBudget)
			if _, err := client.RefundInitiation(ctx, clientTestOrderA); !errors.Is(err, testcontrol.ErrControlFault) {
				cancel()
				t.Fatalf("v%d client accepted refund initiation", version)
			}
			if err := client.RefundVerification(ctx, clientTestOrderA); !errors.Is(err, testcontrol.ErrControlFault) {
				cancel()
				t.Fatalf("v%d client accepted refund verification", version)
			}
			cancel()
			if _, _, ok := obs.SealedGeneration(1); ok {
				t.Fatalf("v%d observer sealed a refund generation", version)
			}
		}
	})

	t.Run("v3_preserves_query_control", func(t *testing.T) {
		obs, socket := queryClientStartObserver(t, testcontrol.Version3, 1)
		client := queryClientDial(t, socket, testcontrol.Version3, 1)
		ctx, cancel := context.WithTimeout(context.Background(), clientTestBudget)
		defer cancel()
		token, err := client.QueryEntry(ctx, clientTestOrderA)
		if err != nil {
			t.Fatal("v3 query entry failed")
		}
		if err := client.QueryApplied(ctx, token, testcontrol.QueryOutcomeFound); err != nil {
			t.Fatal("v3 query applied proof failed")
		}
		receipt, err := client.Seal(ctx)
		if err != nil {
			t.Fatal("v3 seal after query proof failed")
		}
		if receipt.LastSeq != 2 {
			t.Fatal("v3 query receipt sequence mismatch")
		}
		_, counts, ok := obs.SealedGeneration(1)
		if !ok || counts != (harness.Counts{Query: 1}) {
			t.Fatal("v3 query generation counts changed")
		}
	})
}

func TestRefundReachClient(t *testing.T) {
	t.Run("v3_phase_actions", func(t *testing.T) {
		obs, socket := queryClientStartObserver(t, testcontrol.Version3, 1)
		client := queryClientDial(t, socket, testcontrol.Version3, 1)
		ctx, cancel := context.WithTimeout(context.Background(), clientTestBudget)
		defer cancel()

		run := func(point testcontrol.Point) (<-chan refundClientReachResult, *harness.Barrier) {
			barrier, err := obs.Arm(1, point, clientTestOrderA)
			if err != nil {
				t.Fatalf("arm refund phase %s failed", point)
			}
			ch := make(chan refundClientReachResult, 1)
			go func() {
				ch <- refundClientReachResult{err: client.RefundReach(ctx, point, clientTestOrderA)}
			}()
			if _, err := barrier.Wait(ctx); err != nil {
				t.Fatalf("refund phase %s did not bind", point)
			}
			return ch, barrier
		}

		preCommit, preBarrier := run(testcontrol.PointRefundRegistering)
		if err := preBarrier.Release(testcontrol.ActionReplyHidden); !errors.Is(err, testcontrol.ErrProtocol) {
			t.Fatal("pre-commit refund point accepted reply_hidden")
		}
		if err := preBarrier.Release(testcontrol.ActionRollbackHidden); err != nil {
			t.Fatal("pre-commit refund point rejected rollback_hidden")
		}
		if err := refundClientAwaitReach(t, preCommit, ctx); !errors.Is(err, testcontrol.ErrRollbackHidden) {
			t.Fatal("pre-commit rollback_hidden did not return ErrRollbackHidden")
		}

		postCommit, postBarrier := run(testcontrol.PointRefundRegistered)
		if err := postBarrier.Release(testcontrol.ActionRollbackHidden); !errors.Is(err, testcontrol.ErrProtocol) {
			t.Fatal("post-commit refund point accepted rollback_hidden")
		}
		if err := postBarrier.Release(testcontrol.ActionReplyHidden); err != nil {
			t.Fatal("post-commit refund point rejected reply_hidden")
		}
		if err := refundClientAwaitReach(t, postCommit, ctx); !errors.Is(err, testcontrol.ErrReplyHidden) {
			t.Fatal("post-commit reply_hidden did not return ErrReplyHidden")
		}

		for _, point := range []testcontrol.Point{
			testcontrol.PointRefundMockSaving,
			testcontrol.PointRefundConfirmed,
		} {
			ch, barrier := run(point)
			if err := barrier.Release(testcontrol.ActionContinue); err != nil {
				t.Fatalf("continue at refund phase %s failed", point)
			}
			if err := refundClientAwaitReach(t, ch, ctx); err != nil {
				t.Fatalf("continue at refund phase %s returned %v", point, err)
			}
		}

		receipt, err := client.Seal(ctx)
		if err != nil {
			t.Fatal("seal after refund phase reaches failed")
		}
		if receipt.LastSeq != 4 {
			t.Fatal("refund phase receipt sequence mismatch")
		}
	})

	t.Run("timeout_is_not_rollback_hidden", func(t *testing.T) {
		obs, socket := refundClientStartObserverTimeout(t, 250*time.Millisecond, 1)
		client := queryClientDial(t, socket, testcontrol.Version3, 1)
		if _, err := obs.Arm(1, testcontrol.PointRefundMockSaving, clientTestOrderA); err != nil {
			t.Fatal("arm refund phase barrier failed")
		}
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		err := client.RefundReach(ctx, testcontrol.PointRefundMockSaving, clientTestOrderA)
		if !errors.Is(err, testcontrol.ErrControlFault) {
			t.Fatalf("barrier timeout returned %v, want ErrControlFault", err)
		}
		if errors.Is(err, testcontrol.ErrRollbackHidden) {
			t.Fatal("barrier timeout was reported as a rollback")
		}
	})

	t.Run("requires_v3_and_refund_points", func(t *testing.T) {
		for _, version := range []int{testcontrol.Version, testcontrol.Version2} {
			obs, socket := queryClientStartObserver(t, version, 1)
			client := queryClientDial(t, socket, version, 1)
			ctx, cancel := context.WithTimeout(context.Background(), clientTestBudget)
			if err := client.RefundReach(ctx, testcontrol.PointRefundRegistered, clientTestOrderA); !errors.Is(err, testcontrol.ErrControlFault) {
				cancel()
				t.Fatalf("v%d client accepted a refund phase reach", version)
			}
			cancel()
			if _, _, ok := obs.SealedGeneration(1); ok {
				t.Fatalf("v%d observer sealed a refund phase generation", version)
			}
		}

		obs, socket := queryClientStartObserver(t, testcontrol.Version3, 1)
		client := queryClientDial(t, socket, testcontrol.Version3, 1)
		ctx, cancel := context.WithTimeout(context.Background(), clientTestBudget)
		defer cancel()
		if err := client.RefundReach(ctx, testcontrol.PointRegistered, clientTestOrderA); !errors.Is(err, testcontrol.ErrControlFault) {
			t.Fatal("v3 client accepted a legacy point as a refund phase")
		}
		if _, _, ok := obs.SealedGeneration(1); ok {
			t.Fatal("legacy refund-point misuse produced a receipt")
		}
	})

	t.Run("verification_gate_drains_after_request_cancel", func(t *testing.T) {
		obs, socket := queryClientStartObserver(t, testcontrol.Version3, 1)
		client := queryClientDial(t, socket, testcontrol.Version3, 1)
		barrier, err := obs.ArmNextCommittedPoint(1, testcontrol.PointRefundVerifying)
		if err != nil {
			t.Fatal("arm verification gate failed")
		}
		request, cancelRequest := context.WithCancel(context.Background())
		life, cancelLife := context.WithCancel(context.Background())
		defer cancelLife()
		probeCtx := refundClientProbeContext(t, request, life, time.Now().Add(clientTestBudget))
		waitCtx, cancelWait := context.WithTimeout(context.Background(), clientTestBudget)
		defer cancelWait()
		done := make(chan error, 1)
		go func() {
			done <- client.RefundReachUntil(probeCtx, testcontrol.PointRefundVerifying, clientTestOrderA)
		}()
		if _, err := barrier.Wait(waitCtx); err != nil {
			t.Fatal("verification gate did not arrive")
		}
		cancelRequest()
		select {
		case err := <-done:
			t.Fatalf("verification gate returned before release after request cancel: %v", err)
		default:
		}
		if err := barrier.Release(testcontrol.ActionContinue); err != nil {
			t.Fatal("verification gate release failed")
		}
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("verification gate did not drain after release: %v", err)
			}
		case <-waitCtx.Done():
			t.Fatal("verification gate did not drain after release")
		}
		receipt, err := client.Seal(waitCtx)
		if err != nil {
			t.Fatal("seal after verification gate failed")
		}
		if receipt.LastSeq != 1 {
			t.Fatal("verification gate receipt sequence mismatch")
		}
		_, counts, ok := obs.SealedGeneration(1)
		if !ok || counts != (harness.Counts{}) {
			t.Fatal("verification gate changed Mock call counts")
		}
	})

	t.Run("verification_gate_stops_on_lifecycle_cancel", func(t *testing.T) {
		obs, socket := queryClientStartObserver(t, testcontrol.Version3, 1)
		client := queryClientDial(t, socket, testcontrol.Version3, 1)
		barrier, err := obs.ArmNextCommittedPoint(1, testcontrol.PointRefundVerifying)
		if err != nil {
			t.Fatal("arm verification gate failed")
		}
		request, cancelRequest := context.WithCancel(context.Background())
		cancelRequest() // The business window may already be over; the probe is detached from it.
		life, cancelLife := context.WithCancel(context.Background())
		defer cancelLife()
		deadline := time.Now().Add(clientTestBudget)
		probeCtx := refundClientProbeContext(t, request, life, deadline)
		waitCtx, cancelWait := context.WithTimeout(context.Background(), clientTestBudget)
		defer cancelWait()
		done := make(chan error, 1)
		go func() {
			done <- client.RefundReachUntil(probeCtx, testcontrol.PointRefundVerifying, clientTestOrderA)
		}()
		if _, err := barrier.Wait(waitCtx); err != nil {
			t.Fatal("verification gate did not arrive")
		}
		cancelLife()
		select {
		case err := <-done:
			if !errors.Is(err, testcontrol.ErrControlFault) {
				t.Fatalf("lifecycle cancel returned %v, want ErrControlFault", err)
			}
			if !time.Now().Before(deadline) {
				t.Fatal("lifecycle cancel waited for the absolute deadline instead of ending the gate")
			}
		case <-time.After(clientTestShort):
			t.Fatal("lifecycle cancel did not end the held verification gate")
		}
		if _, err := client.Seal(waitCtx); !errors.Is(err, testcontrol.ErrControlFault) {
			t.Fatalf("seal after a canceled verification gate = %v, want ErrControlFault", err)
		}
		if _, _, ok := obs.SealedGeneration(1); ok {
			t.Fatal("canceled verification gate produced a sealed generation")
		}
	})
}

package harness

import (
	"context"
	"errors"
	"os"
	"strconv"
	"testing"
	"time"

	"payment-hub/internal/testcontrol"
)

// refundObsStart starts a real v3 observer with the fixed harness identities.
func refundObsStart(t *testing.T, generations ...uint64) *obsTestHarness {
	t.Helper()
	dir := obsTestNewDir(t)
	socket := dir + "/s"
	cfg := obsTestConfigWithSocket(socket)
	cfg.Version = testcontrol.Version3
	ctx, cancel := context.WithTimeout(context.Background(), obsTestBudget)
	defer cancel()
	obs, err := StartObserver(ctx, cfg)
	if err != nil {
		t.Fatal("start v3 observer failed")
	}
	h := &obsTestHarness{t: t, obs: obs, socket: socket, dir: dir}
	t.Cleanup(h.cleanup)
	for _, generation := range generations {
		if err := obs.Expect(generation); err != nil {
			t.Fatal("expect v3 generation failed")
		}
	}
	return h
}

func refundObsBegin(gen uint64, beginID string) testcontrol.Frame {
	return testcontrol.Frame{
		Version:    testcontrol.Version3,
		Type:       testcontrol.TypeBegin,
		RunID:      obsTestRunID,
		Epoch:      obsTestEpoch,
		Generation: gen,
		EventID:    beginID,
		Capability: testcontrol.CapabilityRefundControl,
	}
}

func refundObsCall(gen uint64, beginID string, seq uint64, kind testcontrol.Kind, refundID string) testcontrol.Frame {
	return testcontrol.Frame{
		Version:    testcontrol.Version3,
		Type:       testcontrol.TypeCall,
		RunID:      obsTestRunID,
		Epoch:      obsTestEpoch,
		Generation: gen,
		Seq:        seq,
		EventID:    obsTestEventID(beginID, seq),
		Kind:       kind,
		OrderID:    refundID,
	}
}

func refundObsReach(gen uint64, beginID string, seq uint64, point testcontrol.Point, refundID string) testcontrol.Frame {
	return testcontrol.Frame{
		Version:    testcontrol.Version3,
		Type:       testcontrol.TypeReach,
		RunID:      obsTestRunID,
		Epoch:      obsTestEpoch,
		Generation: gen,
		Seq:        seq,
		EventID:    obsTestEventID(beginID, seq),
		Point:      point,
		OrderID:    refundID,
	}
}

func refundObsSeal(gen uint64, beginID string, expected uint64) testcontrol.Frame {
	frame := obsTestSealFrame(gen, beginID, expected)
	frame.Version = testcontrol.Version3
	return frame
}

func refundObsCheckAck(t *testing.T, req, resp testcontrol.Frame) {
	t.Helper()
	if resp.Version != testcontrol.Version3 || resp.Type != testcontrol.TypeAck {
		t.Fatal("v3 refund response is not a valid ack")
	}
	if resp.RunID != req.RunID || resp.Epoch != req.Epoch ||
		resp.Generation != req.Generation || resp.EventID != req.EventID ||
		resp.For != req.Type {
		t.Fatal("v3 refund ack identity mismatch")
	}
	switch req.Type {
	case testcontrol.TypeBegin:
		if resp.Capability != testcontrol.CapabilityRefundControl {
			t.Fatal("v3 refund begin ack capability mismatch")
		}
	case testcontrol.TypeCall:
		if resp.Seq != req.Seq {
			t.Fatal("v3 refund call ack sequence mismatch")
		}
		if resp.Directive != nil && !observerValidDirective(*resp.Directive) {
			t.Fatal("v3 refund call ack directive is invalid")
		}
	case testcontrol.TypeReach:
		if resp.Seq != req.Seq {
			t.Fatal("v3 refund reach ack sequence mismatch")
		}
		switch resp.Action {
		case testcontrol.ActionContinue, testcontrol.ActionReplyHidden, testcontrol.ActionRollbackHidden:
		default:
			t.Fatal("v3 refund reach ack action is invalid")
		}
	case testcontrol.TypeSeal:
		if req.ExpectedLastSeq == nil || resp.ExpectedLastSeq == nil ||
			*resp.ExpectedLastSeq != *req.ExpectedLastSeq {
			t.Fatal("v3 refund seal ack expected_last_seq mismatch")
		}
	}
}

func refundObsExpectOpen(t *testing.T, h *obsTestHarness, gen uint64, beginID string) {
	t.Helper()
	begin := refundObsBegin(gen, beginID)
	resp := obsTestMustDo(t, h, begin)
	refundObsCheckAck(t, begin, resp)
}

func TestObserverRefundInitiationHold(t *testing.T) {
	h := refundObsStart(t, 1)
	refundObsExpectOpen(t, h, 1, obsTestBegin1)
	hold, err := h.obs.HoldRefundInitiation(1)
	if err != nil {
		t.Fatal("hold refund initiation failed")
	}
	call := refundObsCall(1, obsTestBegin1, 1, testcontrol.KindRefundInitiation, obsTestOrderA)
	ctx, cancel := context.WithTimeout(context.Background(), obsTestBudget)
	defer cancel()
	ch := obsTestSendAsync(ctx, h.socket, call)
	binding, err := hold.Wait(ctx)
	if err != nil {
		t.Fatal("refund hold wait failed")
	}
	if binding.RunID != obsTestRunID || binding.Epoch != obsTestEpoch ||
		binding.Generation != 1 || binding.CallSeq != 1 ||
		binding.EventID != obsTestEventID(obsTestBegin1, 1) ||
		binding.RefundID != obsTestOrderA {
		t.Fatal("refund binding identity mismatch")
	}
	select {
	case res := <-ch:
		t.Fatalf("refund initiation returned before release: err=%v", res.err)
	default:
	}
	retryCh := obsTestSendAsync(ctx, h.socket, call)
	if err := hold.Release(testcontrol.DirectiveFailed); err != nil {
		t.Fatal("refund hold release failed")
	}
	res := obsTestAwait(t, ctx, ch)
	if res.err != nil {
		t.Fatal("refund initiation exchange failed")
	}
	refundObsCheckAck(t, call, res.frame)
	if res.frame.Directive == nil || *res.frame.Directive != testcontrol.DirectiveFailed {
		t.Fatal("refund initiation ack did not carry FAILED")
	}
	retryRes := obsTestAwait(t, ctx, retryCh)
	if retryRes.err != nil {
		t.Fatal("same-sequence refund retransmission failed")
	}
	refundObsCheckAck(t, call, retryRes.frame)
	if retryRes.frame.Directive == nil || *retryRes.frame.Directive != testcontrol.DirectiveFailed {
		t.Fatal("same-sequence retransmission did not reuse the bound ACK")
	}

	duplicate := obsTestMustDo(t, h, call)
	refundObsCheckAck(t, call, duplicate)
	if duplicate.Directive == nil || *duplicate.Directive != testcontrol.DirectiveFailed {
		t.Fatal("duplicate refund initiation did not read back the same directive")
	}

	seal := refundObsSeal(1, obsTestBegin1, 1)
	sealAck := obsTestMustDo(t, h, seal)
	refundObsCheckAck(t, seal, sealAck)
	receipt, counts, ok := h.obs.SealedGeneration(1)
	if !ok || receipt.LastSeq != 1 || counts != (Counts{RefundInitiation: 1}) {
		t.Fatal("sealed refund generation proof mismatch")
	}
}

func TestObserverRefundVerificationHold(t *testing.T) {
	h := refundObsStart(t, 1)
	refundObsExpectOpen(t, h, 1, obsTestBegin1)
	ctx, cancel := context.WithTimeout(context.Background(), obsTestBudget)
	defer cancel()

	for seq, directive := range []testcontrol.Directive{
		testcontrol.DirectiveMissingRefundID,
		testcontrol.DirectiveUnsealedFailed,
	} {
		hold, err := h.obs.HoldRefundVerification(1)
		if err != nil {
			t.Fatalf("hold refund verification %d failed", seq)
		}
		call := refundObsCall(1, obsTestBegin1, uint64(seq+1), testcontrol.KindRefundVerification, obsTestOrderA)
		ch := obsTestSendAsync(ctx, h.socket, call)
		binding, err := hold.Wait(ctx)
		if err != nil {
			t.Fatalf("refund verification hold %d wait failed", seq)
		}
		if binding.Generation != 1 || binding.CallSeq != uint64(seq+1) ||
			binding.RefundID != obsTestOrderA {
			t.Fatalf("refund verification hold %d binding mismatch", seq)
		}
		if err := hold.Release(directive); err != nil {
			t.Fatalf("refund verification hold %d release failed", seq)
		}
		res := obsTestAwait(t, ctx, ch)
		if res.err != nil {
			t.Fatalf("refund verification hold %d exchange failed", seq)
		}
		refundObsCheckAck(t, call, res.frame)
		if res.frame.Directive == nil || *res.frame.Directive != directive {
			t.Fatalf("refund verification hold %d directive mismatch", seq)
		}
	}

	seal := refundObsSeal(1, obsTestBegin1, 2)
	refundObsCheckAck(t, seal, obsTestMustDo(t, h, seal))
	_, counts, ok := h.obs.SealedGeneration(1)
	if !ok || counts != (Counts{RefundVerification: 2}) {
		t.Fatal("refund verification hold counts mismatch")
	}
}

func TestObserverRefundPerGenerationCounts(t *testing.T) {
	h := refundObsStart(t, 1, 2)
	refundObsExpectOpen(t, h, 1, obsTestBegin1)
	refundObsExpectOpen(t, h, 2, obsTestBegin2)

	initiation := refundObsCall(1, obsTestBegin1, 1, testcontrol.KindRefundInitiation, obsTestOrderA)
	refundObsCheckAck(t, initiation, obsTestMustDo(t, h, initiation))
	verification := refundObsCall(1, obsTestBegin1, 2, testcontrol.KindRefundVerification, obsTestOrderA)
	refundObsCheckAck(t, verification, obsTestMustDo(t, h, verification))
	secondInitiation := refundObsCall(2, obsTestBegin2, 1, testcontrol.KindRefundInitiation, obsTestOrderB)
	refundObsCheckAck(t, secondInitiation, obsTestMustDo(t, h, secondInitiation))

	sealOne := refundObsSeal(1, obsTestBegin1, 2)
	refundObsCheckAck(t, sealOne, obsTestMustDo(t, h, sealOne))
	sealTwo := refundObsSeal(2, obsTestBegin2, 1)
	refundObsCheckAck(t, sealTwo, obsTestMustDo(t, h, sealTwo))

	_, countsOne, ok := h.obs.SealedGeneration(1)
	if !ok || countsOne != (Counts{RefundInitiation: 1, RefundVerification: 1}) {
		t.Fatal("generation 1 refund counts are not independent")
	}
	_, countsTwo, ok := h.obs.SealedGeneration(2)
	if !ok || countsTwo != (Counts{RefundInitiation: 1}) {
		t.Fatal("generation 2 refund counts are not independent")
	}
	snapshot, err := h.obs.Snapshot()
	if err != nil {
		t.Fatal("trusted refund snapshot failed")
	}
	if snapshot != (Counts{RefundInitiation: 2, RefundVerification: 1}) {
		t.Fatal("cumulative refund counts mismatch")
	}
}

func TestObserverRefundInitiationRequiresV3(t *testing.T) {
	h := obsTestStart(t, obsTestBarrier)
	if err := h.obs.Expect(1); err != nil {
		t.Fatal("expect v1 generation failed")
	}
	if _, err := h.obs.HoldRefundInitiation(1); !errors.Is(err, testcontrol.ErrProtocol) {
		t.Fatal("v1 observer accepted a refund initiation hold")
	}
}

func TestObserverRefundArmAfterNormalInitiation(t *testing.T) {
	h := refundObsStart(t, 1)
	refundObsExpectOpen(t, h, 1, obsTestBegin1)

	normal := refundObsCall(1, obsTestBegin1, 1, testcontrol.KindRefundInitiation, obsTestOrderA)
	normalAck := obsTestMustDo(t, h, normal)
	refundObsCheckAck(t, normal, normalAck)
	if normalAck.Directive != nil {
		t.Fatal("ordinary refund initiation unexpectedly carried a directive")
	}

	hold, err := h.obs.HoldRefundInitiation(1)
	if err != nil {
		t.Fatal("arm refund hold after an ordinary initiation failed")
	}
	held := refundObsCall(1, obsTestBegin1, 2, testcontrol.KindRefundInitiation, obsTestOrderB)
	ctx, cancel := context.WithTimeout(context.Background(), obsTestBudget)
	defer cancel()
	ch := obsTestSendAsync(ctx, h.socket, held)
	binding, err := hold.Wait(ctx)
	if err != nil {
		t.Fatal("refund hold wait failed")
	}
	if binding.CallSeq != 2 || binding.RefundID != obsTestOrderB {
		t.Fatal("refund hold did not bind the next independent initiation")
	}
	if err := hold.Release(testcontrol.DirectiveFailed); err != nil {
		t.Fatal("refund hold release failed")
	}
	res := obsTestAwait(t, ctx, ch)
	if res.err != nil {
		t.Fatal("held refund initiation exchange failed")
	}
	refundObsCheckAck(t, held, res.frame)
	if res.frame.Directive == nil || *res.frame.Directive != testcontrol.DirectiveFailed {
		t.Fatal("held refund initiation did not carry FAILED")
	}

	seal := refundObsSeal(1, obsTestBegin1, 2)
	refundObsCheckAck(t, seal, obsTestMustDo(t, h, seal))
	_, counts, ok := h.obs.SealedGeneration(1)
	if !ok || counts != (Counts{RefundInitiation: 2}) {
		t.Fatal("normal plus held refund initiation counts mismatch")
	}
}

func TestObserverRefundHoldDoesNotSuppressOtherCalls(t *testing.T) {
	h := refundObsStart(t, 1)
	refundObsExpectOpen(t, h, 1, obsTestBegin1)
	hold, err := h.obs.HoldRefundInitiation(1)
	if err != nil {
		t.Fatal("hold refund initiation failed")
	}

	first := refundObsCall(1, obsTestBegin1, 1, testcontrol.KindRefundInitiation, obsTestOrderA)
	ctx, cancel := context.WithTimeout(context.Background(), obsTestBudget)
	defer cancel()
	firstCh := obsTestSendAsync(ctx, h.socket, first)
	binding, err := hold.Wait(ctx)
	if err != nil {
		t.Fatal("refund hold wait failed")
	}
	if binding.CallSeq != 1 || binding.RefundID != obsTestOrderA {
		t.Fatal("refund hold bound the wrong call")
	}

	// A different sequence on another connection must be an ordinary
	// observation while the first call is still blocked; the hold must not
	// suppress a real second effect.
	second := refundObsCall(1, obsTestBegin1, 2, testcontrol.KindRefundInitiation, obsTestOrderB)
	secondAck := obsTestMustDo(t, h, second)
	refundObsCheckAck(t, second, secondAck)
	if secondAck.Directive != nil {
		t.Fatal("second independent initiation was not a normal ACK")
	}

	if err := hold.Release(testcontrol.DirectiveFailed); err != nil {
		t.Fatal("refund hold release failed")
	}
	firstRes := obsTestAwait(t, ctx, firstCh)
	if firstRes.err != nil {
		t.Fatal("held refund initiation exchange failed")
	}
	refundObsCheckAck(t, first, firstRes.frame)
	if firstRes.frame.Directive == nil || *firstRes.frame.Directive != testcontrol.DirectiveFailed {
		t.Fatal("held refund initiation did not carry FAILED")
	}

	// After release, another independent initiation is again an ordinary
	// default success observation.
	third := refundObsCall(1, obsTestBegin1, 3, testcontrol.KindRefundInitiation, obsTestOrderA)
	thirdAck := obsTestMustDo(t, h, third)
	refundObsCheckAck(t, third, thirdAck)
	if thirdAck.Directive != nil {
		t.Fatal("post-release independent initiation was not a normal ACK")
	}

	seal := refundObsSeal(1, obsTestBegin1, 3)
	refundObsCheckAck(t, seal, obsTestMustDo(t, h, seal))
	_, counts, ok := h.obs.SealedGeneration(1)
	if !ok || counts != (Counts{RefundInitiation: 3}) {
		t.Fatal("other refund calls were not counted normally")
	}
}

func TestObserverRefundPhaseActions(t *testing.T) {
	h := refundObsStart(t, 1)
	refundObsExpectOpen(t, h, 1, obsTestBegin1)
	ctx, cancel := context.WithTimeout(context.Background(), obsTestBudget)
	defer cancel()

	seq := uint64(1)
	heldReach := func(point testcontrol.Point) (<-chan obsTestResult, *Barrier) {
		barrier, err := h.obs.Arm(1, point, obsTestOrderA)
		if err != nil {
			t.Fatalf("arm refund phase %s failed", point)
		}
		reach := refundObsReach(1, obsTestBegin1, seq, point, obsTestOrderA)
		seq++
		ch := obsTestSendAsync(ctx, h.socket, reach)
		if _, err := barrier.Wait(ctx); err != nil {
			t.Fatalf("refund phase %s did not arrive", point)
		}
		return ch, barrier
	}

	for _, point := range []testcontrol.Point{
		testcontrol.PointRefundRegistering,
		testcontrol.PointRefundMockSaving,
		testcontrol.PointRefundConfirming,
	} {
		ch, barrier := heldReach(point)
		if err := barrier.Release(testcontrol.ActionReplyHidden); !errors.Is(err, testcontrol.ErrProtocol) {
			t.Fatalf("pre-commit point %s accepted reply_hidden", point)
		}
		if err := barrier.Release(testcontrol.ActionRollbackHidden); err != nil {
			t.Fatalf("pre-commit point %s rejected rollback_hidden", point)
		}
		res := obsTestAwait(t, ctx, ch)
		if res.err != nil {
			t.Fatalf("pre-commit point %s exchange failed", point)
		}
		if res.frame.Action != testcontrol.ActionRollbackHidden {
			t.Fatalf("pre-commit point %s did not ACK rollback_hidden", point)
		}
	}

	for _, point := range []testcontrol.Point{
		testcontrol.PointRefundRegistered,
		testcontrol.PointRefundMockCommitted,
		testcontrol.PointRefundConfirmed,
	} {
		ch, barrier := heldReach(point)
		if err := barrier.Release(testcontrol.ActionRollbackHidden); !errors.Is(err, testcontrol.ErrProtocol) {
			t.Fatalf("post-commit point %s accepted rollback_hidden", point)
		}
		if err := barrier.Release(testcontrol.ActionReplyHidden); err != nil {
			t.Fatalf("post-commit point %s rejected reply_hidden", point)
		}
		res := obsTestAwait(t, ctx, ch)
		if res.err != nil {
			t.Fatalf("post-commit point %s exchange failed", point)
		}
		if res.frame.Action != testcontrol.ActionReplyHidden {
			t.Fatalf("post-commit point %s did not ACK reply_hidden", point)
		}
	}

	legacy, err := h.obs.Arm(1, testcontrol.PointRegistered, obsTestOrderB)
	if err != nil {
		t.Fatal("arm legacy point barrier failed")
	}
	legacyReach := refundObsReach(1, obsTestBegin1, seq, testcontrol.PointRegistered, obsTestOrderB)
	seq++
	legacyCh := obsTestSendAsync(ctx, h.socket, legacyReach)
	if _, err := legacy.Wait(ctx); err != nil {
		t.Fatal("legacy point barrier did not arrive")
	}
	if err := legacy.Release(testcontrol.ActionRollbackHidden); !errors.Is(err, testcontrol.ErrProtocol) {
		t.Fatal("legacy payment point accepted rollback_hidden")
	}
	if err := legacy.Release(testcontrol.ActionContinue); err != nil {
		t.Fatal("legacy point continue release failed")
	}
	_ = obsTestAwait(t, ctx, legacyCh)

	seal := refundObsSeal(1, obsTestBegin1, seq-1)
	refundObsCheckAck(t, seal, obsTestMustDo(t, h, seal))
	_, counts, ok := h.obs.SealedGeneration(1)
	if !ok || counts != (Counts{}) {
		t.Fatal("refund phase reaches unexpectedly changed call counts")
	}
}

func TestObserverRefundWildcardNext(t *testing.T) {
	h := refundObsStart(t, 1)
	refundObsExpectOpen(t, h, 1, obsTestBegin1)
	barrier, err := h.obs.ArmNextCommittedPoint(1, testcontrol.PointRefundRegistered)
	if err != nil {
		t.Fatal("arm wildcard refund registration point failed")
	}
	ctx, cancel := context.WithTimeout(context.Background(), obsTestBudget)
	defer cancel()

	first := refundObsReach(1, obsTestBegin1, 1, testcontrol.PointRefundRegistered, obsTestOrderA)
	firstCh := obsTestSendAsync(ctx, h.socket, first)
	if _, err := barrier.Wait(ctx); err != nil {
		t.Fatal("wildcard refund registration point did not bind")
	}
	binding, ok := barrier.Binding()
	if !ok || binding.Generation != 1 || binding.Point != testcontrol.PointRefundRegistered ||
		binding.OrderID != obsTestOrderA || binding.Seq != 1 ||
		binding.EventID != obsTestEventID(obsTestBegin1, 1) {
		t.Fatal("wildcard refund binding did not capture the actual refund UUID")
	}

	otherPoint := refundObsReach(1, obsTestBegin1, 2, testcontrol.PointRefundMockSaving, obsTestOrderB)
	otherAck := obsTestMustDo(t, h, otherPoint)
	refundObsCheckAck(t, otherPoint, otherAck)
	if otherAck.Action != testcontrol.ActionContinue {
		t.Fatal("wildcard next blocked another refund point")
	}
	call := refundObsCall(1, obsTestBegin1, 3, testcontrol.KindRefundVerification, obsTestOrderB)
	callAck := obsTestMustDo(t, h, call)
	refundObsCheckAck(t, call, callAck)
	if callAck.Action != "" {
		t.Fatal("wildcard next blocked another refund call")
	}

	if err := barrier.Release(testcontrol.ActionContinue); err != nil {
		t.Fatal("release wildcard refund registration point failed")
	}
	if res := obsTestAwait(t, ctx, firstCh); res.err != nil || res.frame.Action != testcontrol.ActionContinue {
		t.Fatal("wildcard-bound refund registration ACK mismatch")
	}

	second := refundObsReach(1, obsTestBegin1, 4, testcontrol.PointRefundRegistered, obsTestOrderB)
	secondAck := obsTestMustDo(t, h, second)
	refundObsCheckAck(t, second, secondAck)
	if secondAck.Action != testcontrol.ActionContinue {
		t.Fatal("second refund registration point was not a normal ACK")
	}
	again, ok := barrier.Binding()
	if !ok || again.OrderID != obsTestOrderA || again.Seq != 1 {
		t.Fatal("wildcard refund binding changed after the first bind")
	}

	seal := refundObsSeal(1, obsTestBegin1, 4)
	refundObsCheckAck(t, seal, obsTestMustDo(t, h, seal))
	_, counts, ok := h.obs.SealedGeneration(1)
	if !ok || counts != (Counts{RefundVerification: 1}) {
		t.Fatal("wildcard refund generation counts mismatch")
	}
}

func TestObserverRefundVerifyingGateIsObservableWithoutMockCount(t *testing.T) {
	h := refundObsStart(t, 1)
	refundObsExpectOpen(t, h, 1, obsTestBegin1)
	barrier, err := h.obs.ArmNextCommittedPoint(1, testcontrol.PointRefundVerifying)
	if err != nil {
		t.Fatal("arm refund verification gate failed")
	}
	ctx, cancel := context.WithTimeout(context.Background(), obsTestBudget)
	defer cancel()
	reach := refundObsReach(1, obsTestBegin1, 1, testcontrol.PointRefundVerifying, obsTestOrderA)
	ch := obsTestSendAsync(ctx, h.socket, reach)
	if _, err := barrier.Wait(ctx); err != nil {
		t.Fatal("refund verification gate did not arrive")
	}
	binding, ok := barrier.Binding()
	if !ok || binding.Generation != 1 || binding.Point != testcontrol.PointRefundVerifying ||
		binding.OrderID != obsTestOrderA || binding.Seq != 1 {
		t.Fatal("refund verification gate binding mismatch")
	}
	if err := barrier.Release(testcontrol.ActionContinue); err != nil {
		t.Fatal("refund verification gate release failed")
	}
	res := obsTestAwait(t, ctx, ch)
	if res.err != nil || res.frame.Action != testcontrol.ActionContinue {
		t.Fatal("refund verification gate ACK mismatch")
	}
	seal := refundObsSeal(1, obsTestBegin1, 1)
	refundObsCheckAck(t, seal, obsTestMustDo(t, h, seal))
	_, counts, ok := h.obs.SealedGeneration(1)
	if !ok || counts != (Counts{}) {
		t.Fatal("refund verification gate must not count as a Mock verification")
	}
}

func TestObserverRefundPhaseRequiresV3(t *testing.T) {
	h := queryObsStart(t, testcontrol.Version2, obsTestBarrier, 1)
	if _, err := h.obs.ArmNextCommittedPoint(1, testcontrol.PointRefundRegistered); !errors.Is(err, testcontrol.ErrProtocol) {
		t.Fatal("v2 observer accepted a wildcard refund point")
	}
	if _, err := h.obs.Arm(1, testcontrol.PointRefundRegistering, obsTestOrderA); !errors.Is(err, testcontrol.ErrProtocol) {
		t.Fatal("v2 observer accepted an armed refund point")
	}
}

const (
	refundControlledChildMarker = "PAYMENT_HUB_TEST_REFUND_CONTROLLED_CHILD"
	refundControlledChildIDEnv  = "PAYMENT_HUB_TEST_REFUND_CHILD_ID"
	refundControlledChildBegin  = "PAYMENT_HUB_TEST_REFUND_CHILD_BEGIN"
)

// TestRefundControlledTerminationChildHelper is the real v3 child used by the
// controlled termination proof. It blocks on the refund registration
// post-commit reach and never proceeds to a Mock phase.
func TestRefundControlledTerminationChildHelper(t *testing.T) {
	if os.Getenv(refundControlledChildMarker) != "1" {
		return
	}
	socket := os.Getenv("PAYMENT_HUB_TEST_CONTROL_SOCKET")
	runID := os.Getenv("PAYMENT_HUB_TEST_RUN_ID")
	epoch := os.Getenv("PAYMENT_HUB_TEST_OBSERVER_EPOCH")
	generationText := os.Getenv("PAYMENT_HUB_TEST_GENERATION")
	refundID := os.Getenv(refundControlledChildIDEnv)
	beginID := os.Getenv(refundControlledChildBegin)
	generation, err := strconv.ParseUint(generationText, 10, 64)
	if err != nil || generation == 0 || socket == "" || runID == "" ||
		epoch == "" || refundID == "" || beginID == "" {
		os.Exit(2)
	}
	begin := testcontrol.Frame{
		Version:    testcontrol.Version3,
		Type:       testcontrol.TypeBegin,
		RunID:      runID,
		Epoch:      epoch,
		Generation: generation,
		EventID:    beginID,
		Capability: testcontrol.CapabilityRefundControl,
	}
	if _, err := controlledChildExchange(socket, begin); err != nil {
		os.Exit(2)
	}
	reach := testcontrol.Frame{
		Version:    testcontrol.Version3,
		Type:       testcontrol.TypeReach,
		RunID:      runID,
		Epoch:      epoch,
		Generation: generation,
		Seq:        1,
		EventID:    beginID + ":1",
		Point:      testcontrol.PointRefundRegistered,
		OrderID:    refundID,
	}
	if _, err := controlledChildExchange(socket, reach); err == nil {
		os.Exit(2)
	}
	os.Exit(2)
}

func refundControlledChildProcess(t *testing.T, socket string, generation uint64, refundID string) *Process {
	t.Helper()
	source := t020SourceFixture(t)
	artifacts, _ := t020BeginArtifactsAt(t, t020TempDir(t), source, obsTestRunID)
	env := []string{
		refundControlledChildMarker + "=1",
		"PAYMENT_HUB_TEST_CONTROL_SOCKET=" + socket,
		"PAYMENT_HUB_TEST_RUN_ID=" + obsTestRunID,
		"PAYMENT_HUB_TEST_OBSERVER_EPOCH=" + obsTestEpoch,
		"PAYMENT_HUB_TEST_GENERATION=" + strconv.FormatUint(generation, 10),
		refundControlledChildIDEnv + "=" + refundID,
		refundControlledChildBegin + "=" + obsTestBegin1,
		"TMPDIR=/tmp/opencode",
		"TZ=UTC",
		"GORACE=atexit_sleep_ms=0",
	}
	lifetime, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	process, err := StartProcess(lifetime, ProcessConfig{
		Path:       t020HelperPath(t),
		Dir:        t020TempDir(t),
		Args:       []string{"-test.run=^TestRefundControlledTerminationChildHelper$"},
		Env:        env,
		Generation: generation,
		Grace:      time.Second,
		Artifacts:  artifacts,
	})
	if err != nil {
		cancel()
		t.Fatal("start refund controlled termination child failed")
	}
	t.Cleanup(func() {
		cancel()
		stopCtx, stopCancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer stopCancel()
		_, _ = process.Stop(stopCtx)
	})
	return process
}

func TestObserverRefundControlledTerminationAfterRegistration(t *testing.T) {
	h := refundObsStart(t, 1)
	refundObsExpectOpen(t, h, 1, obsTestBegin1)
	registration, err := h.obs.ArmNextCommittedPoint(1, testcontrol.PointRefundRegistered)
	if err != nil {
		t.Fatal("arm wildcard refund registration point failed")
	}
	mockNext, err := h.obs.ArmNextCommittedPoint(1, testcontrol.PointRefundMockSaving)
	if err != nil {
		t.Fatal("arm wildcard refund mock point failed")
	}

	process := refundControlledChildProcess(t, h.socket, 1, obsTestOrderA)
	ctx, cancel := context.WithTimeout(context.Background(), obsTestBudget)
	defer cancel()
	if _, err := registration.Wait(ctx); err != nil {
		t.Fatal("refund registration barrier did not arrive")
	}
	binding, ok := registration.Binding()
	if !ok || binding.Point != testcontrol.PointRefundRegistered ||
		binding.OrderID != obsTestOrderA || binding.Seq != 1 {
		t.Fatal("refund registration binding did not capture the actual refund UUID")
	}
	intent, err := h.obs.PrepareControlledTermination(registration, process)
	if err != nil {
		t.Fatal("prepare refund controlled termination failed")
	}
	stopCtx, stopCancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer stopCancel()
	_, _ = process.Stop(stopCtx)
	proof, err := process.ControlledTerminationProof(stopCtx)
	if err != nil {
		t.Fatal("refund child terminal proof failed")
	}
	result, err := intent.Terminate(proof)
	if err != nil {
		t.Fatal("terminate refund registration-held child failed")
	}
	if !result.ControlledTruncated || !result.NoReceipt || result.ExactCounts {
		t.Fatal("refund controlled truncation claimed a receipt or exact counts")
	}
	if result.Binding.Point != testcontrol.PointRefundRegistered ||
		result.Binding.OrderID != obsTestOrderA || result.Binding.Seq != 1 {
		t.Fatal("refund controlled truncation binding mismatch")
	}
	if result.ObservedPrefix != (Counts{}) {
		t.Fatal("refund controlled truncation counted an unexpected Mock call")
	}
	if _, ok := mockNext.Binding(); ok {
		t.Fatal("refund child reached a Mock phase before controlled termination")
	}
	if _, _, ok := h.obs.SealedGeneration(1); ok {
		t.Fatal("refund-truncated generation reported a receipt")
	}
}

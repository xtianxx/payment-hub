//go:build integration

package tests

import (
	"context"
	"net/http"
	"testing"
	"time"

	"payment-hub/internal/payment"
	"payment-hub/internal/refund"
	"payment-hub/internal/testcontrol"
	"payment-hub/tests/harness"
)

// TestRefundRecovery covers T027 with real v3 Hubs and independent SQL.
//
// The point matrix distinguishes actual rollback from committed-but-hidden
// receipts at registration, Mock terminal, and Hub confirmation. A separate
// controlled-termination table loses A before it can confirm after the
// registration or Mock commit; it is a process-loss scenario, not a PostgreSQL
// commit-receipt fault. The client-response-drop scenario drops the HTTP reply
// only after the Hub has completed and confirmed, so it is also not a database
// commit-receipt fault.
func TestRefundRecovery(t *testing.T) {
	repoRoot := us1RepoRoot(t)
	runID := us1RunID(t)
	binary := us1BuildApplication(t, repoRoot)

	t.Run("point receipt and rollback matrix", func(t *testing.T) {
		cases := []refundRecoveryPointCase{
			{
				name: "registration precommit rollback hidden", point: testcontrol.PointRefundRegistering,
				action: testcontrol.ActionRollbackHidden, aStatus: http.StatusServiceUnavailable,
				aErrorCode: "REFUND_UNAVAILABLE", registered: false,
				bStatus: http.StatusNotFound, effectsBefore: 0, effectsAfter: 0,
				aCounts: harness.Counts{}, bCounts: harness.Counts{},
			},
			{
				name: "registration postcommit reply hidden", point: testcontrol.PointRefundRegistered,
				action: testcontrol.ActionReplyHidden, aStatus: http.StatusOK,
				aResult: refund.ResultUnknown, aIssues: []refund.Issue{refund.IssueRegistrationIndeterminate},
				registered: true, aHubResult: refund.ResultUnknown,
				bStatus: http.StatusOK, bResult: refund.ResultUnknown, effectsBefore: 0, effectsAfter: 0,
				aCounts: harness.Counts{}, bCounts: harness.Counts{RefundVerification: 1},
			},
			{
				name: "mock precommit rollback hidden", point: testcontrol.PointRefundMockSaving,
				action: testcontrol.ActionRollbackHidden, aStatus: http.StatusCreated,
				aResult: refund.ResultUnknown, aIssues: []refund.Issue{refund.IssueMockUnavailable},
				registered: true, aHubResult: refund.ResultUnknown,
				bStatus: http.StatusOK, bResult: refund.ResultUnknown, effectsBefore: 0, effectsAfter: 0,
				aCounts: harness.Counts{RefundInitiation: 1}, bCounts: harness.Counts{RefundVerification: 1},
			},
			{
				name: "mock postcommit reply hidden", point: testcontrol.PointRefundMockCommitted,
				action: testcontrol.ActionReplyHidden, aStatus: http.StatusCreated,
				aResult: refund.ResultSucceeded, registered: true,
				mockResult: refundRecoveryResultPtr(refund.ResultSucceeded), aHubResult: refund.ResultSucceeded,
				bStatus: http.StatusOK, bResult: refund.ResultSucceeded, effectsBefore: 1, effectsAfter: 1,
				aCounts: harness.Counts{RefundInitiation: 1}, bCounts: harness.Counts{},
			},
			{
				name: "hub precommit rollback hidden", point: testcontrol.PointRefundConfirming,
				action: testcontrol.ActionRollbackHidden, aStatus: http.StatusCreated,
				aResult: refund.ResultUnknown, aIssues: []refund.Issue{refund.IssueConfirmationUnavailable},
				registered: true, mockResult: refundRecoveryResultPtr(refund.ResultSucceeded),
				aHubResult: refund.ResultUnknown, bStatus: http.StatusOK, bResult: refund.ResultSucceeded,
				effectsBefore: 1, effectsAfter: 1,
				aCounts: harness.Counts{RefundInitiation: 1}, bCounts: harness.Counts{RefundVerification: 1},
			},
			{
				name: "hub postcommit reply hidden", point: testcontrol.PointRefundConfirmed,
				action: testcontrol.ActionReplyHidden, aStatus: http.StatusCreated,
				aResult: refund.ResultSucceeded, registered: true,
				mockResult: refundRecoveryResultPtr(refund.ResultSucceeded), aHubResult: refund.ResultSucceeded,
				bStatus: http.StatusOK, bResult: refund.ResultSucceeded, effectsBefore: 1, effectsAfter: 1,
				aCounts: harness.Counts{RefundInitiation: 1}, bCounts: harness.Counts{},
			},
		}
		for index := range cases {
			tc := cases[index]
			t.Run(tc.name, func(t *testing.T) {
				testRefundRecoveryPointCase(t, repoRoot, runID, binary, tc, int64(1100+index))
			})
		}
	})

	t.Run("controlled termination before Hub confirmation", func(t *testing.T) {
		cases := []refundRecoveryControlledCase{
			{
				name: "registered without Mock", point: testcontrol.PointRefundRegistered,
				mockResult: nil, bResult: refund.ResultUnknown, effects: 0, prefixInitiation: 0,
			},
			{
				name: "Mock succeeded but Hub not confirmed", point: testcontrol.PointRefundMockCommitted,
				directive: nil, mockResult: refundRecoveryResultPtr(refund.ResultSucceeded),
				bResult: refund.ResultSucceeded, effects: 1, prefixInitiation: 1,
			},
			{
				name: "Mock failed but Hub not confirmed", point: testcontrol.PointRefundMockCommitted,
				directive:  refundRecoveryDirectivePtr(testcontrol.DirectiveFailed),
				mockResult: refundRecoveryResultPtr(refund.ResultFailed),
				bResult:    refund.ResultFailed, effects: 0, prefixInitiation: 1,
			},
		}
		for index := range cases {
			tc := cases[index]
			t.Run(tc.name, func(t *testing.T) {
				testRefundRecoveryControlledCase(t, repoRoot, runID, binary, tc, int64(2100+index))
			})
		}
	})

	t.Run("failed-like result without sealed proof blocks a new order", func(t *testing.T) {
		testRefundRecoveryUnsealedFailure(t, repoRoot, runID, binary)
	})

	t.Run("initiation and query evidence matrix", func(t *testing.T) {
		testRefundRecoveryEvidenceMatrix(t, repoRoot, runID, binary)
	})

	t.Run("verification not started after request cancellation", func(t *testing.T) {
		testRefundRecoveryVerificationCancellation(t, repoRoot, runID, binary)
	})

	t.Run("client response truncated after Hub confirmation", func(t *testing.T) {
		testRefundRecoveryClientResponseDrop(t, repoRoot, runID, binary)
	})
}

type refundRecoveryPointCase struct {
	name          string
	point         testcontrol.Point
	action        testcontrol.Action
	aStatus       int
	aErrorCode    string
	aResult       refund.Result
	aIssues       []refund.Issue
	registered    bool
	mockResult    *refund.Result
	aHubResult    refund.Result
	bStatus       int
	bResult       refund.Result
	effectsBefore int
	effectsAfter  int
	aCounts       harness.Counts
	bCounts       harness.Counts
}

func testRefundRecoveryPointCase(t *testing.T, repoRoot, runID, binary string, tc refundRecoveryPointCase, amount int64) {
	t.Helper()
	pair := refundStartDualV3Pair(t, repoRoot, runID, binary)
	f := pair.fixture
	paymentID := f.seedPayment(t, f.clientA, amount, payment.ResultSucceeded)
	orderNo := refundUniqueOrderNo(t, "R-REC-POINT")

	barrier, err := pair.observerA.ArmNextCommittedPoint(1, tc.point)
	if err != nil {
		t.Fatal("refund recovery: point barrier arm failed")
	}
	postCtx, postCancel := refundRequestContext()
	defer postCancel()
	postCh := refundRecoveryStartPost(postCtx, pair.addrA, us2APIKeyA, paymentID, orderNo)
	waitCtx, waitCancel := refundRequestContext()
	if _, err := barrier.Wait(waitCtx); err != nil {
		waitCancel()
		postCancel()
		t.Fatal("refund recovery: point barrier wait failed")
	}
	waitCancel()
	binding, ok := barrier.Binding()
	if !ok || binding.RunID != runID || binding.Epoch != pair.epochA ||
		binding.Generation != 1 || binding.Point != tc.point ||
		binding.OrderID == "" || payment.ValidateUUIDv4(binding.OrderID) != nil {
		postCancel()
		t.Fatal("refund recovery: point barrier binding mismatch")
	}
	if err := barrier.Release(tc.action); err != nil {
		postCancel()
		t.Fatal("refund recovery: point barrier release failed")
	}
	post := refundRecoveryAwaitPost(t, postCh)
	postCancel()
	if post.err != nil {
		t.Fatal("refund recovery: held-point POST failed")
	}

	if tc.aErrorCode != "" {
		refundRequireError(t, post.response, post.body, tc.aStatus, tc.aErrorCode)
	} else {
		refundRecoveryRequireRefund(t, post.response, post.body, tc.aStatus,
			binding.OrderID, paymentID, orderNo, amount, "CNY", tc.aResult, tc.aIssues)
	}
	refundRecoveryRequireFacts(t, f, binding.OrderID, paymentID, orderNo, amount,
		tc.registered, tc.mockResult, tc.aHubResult, tc.effectsBefore)

	getCtx, getCancel := refundRequestContext()
	response, body, err := refundGet(getCtx, pair.addrB, us2APIKeyA, orderNo)
	getCancel()
	if err != nil {
		t.Fatal("refund recovery: B lookup failed")
	}
	if tc.bStatus == http.StatusNotFound {
		refundRequireError(t, response, body, tc.bStatus, "REFUND_NOT_FOUND")
	} else {
		refundRecoveryRequireRefund(t, response, body, tc.bStatus,
			binding.OrderID, paymentID, orderNo, amount, "CNY", tc.bResult, nil)
	}
	refundRecoveryRequireFacts(t, f, binding.OrderID, paymentID, orderNo, amount,
		tc.registered, tc.mockResult, tc.bResult, tc.effectsAfter)

	pair.stop(t)
	countsA := refundSealedCounts(t, pair.observerA, pair.runID, pair.epochA, 1)
	countsB := refundSealedCounts(t, pair.observerB, pair.runID, pair.epochB, 1)
	if countsA != tc.aCounts || countsB != tc.bCounts {
		t.Fatalf("refund recovery: observer counts A=%+v B=%+v want A=%+v B=%+v",
			countsA, countsB, tc.aCounts, tc.bCounts)
	}
	pair.closeWithCounts(t, countsA, countsB)
	t.Logf("refund recovery point %s: A=%+v B=%+v effects=%d", tc.name, countsA, countsB, tc.effectsAfter)
}

type refundRecoveryControlledCase struct {
	name             string
	point            testcontrol.Point
	directive        *testcontrol.Directive
	mockResult       *refund.Result
	bResult          refund.Result
	effects          int
	prefixInitiation uint64
}

func refundRecoveryDirectivePtr(value testcontrol.Directive) *testcontrol.Directive {
	return &value
}

func testRefundRecoveryControlledCase(t *testing.T, repoRoot, runID, binary string, tc refundRecoveryControlledCase, amount int64) {
	t.Helper()
	pair := refundStartDualV3Pair(t, repoRoot, runID, binary)
	f := pair.fixture
	paymentID := f.seedPayment(t, f.clientA, amount, payment.ResultSucceeded)
	orderNo := refundUniqueOrderNo(t, "R-REC-CTRL")

	var hold *harness.RefundHold
	if tc.directive != nil {
		var err error
		hold, err = pair.observerA.HoldRefundInitiation(1)
		if err != nil {
			t.Fatal("refund recovery: controlled Mock directive hold arm failed")
		}
	}
	barrier, err := pair.observerA.ArmNextCommittedPoint(1, tc.point)
	if err != nil {
		t.Fatal("refund recovery: controlled point barrier arm failed")
	}

	postCtx, postCancel := refundRequestContext()
	defer postCancel()
	postCh := refundRecoveryStartPost(postCtx, pair.addrA, us2APIKeyA, paymentID, orderNo)
	waitCtx, waitCancel := refundRequestContext()
	if hold != nil {
		initiation, err := hold.Wait(waitCtx)
		if err != nil || initiation.Generation != 1 || initiation.RefundID == "" ||
			payment.ValidateUUIDv4(initiation.RefundID) != nil {
			waitCancel()
			postCancel()
			t.Fatal("refund recovery: controlled Mock directive binding mismatch")
		}
		if err := hold.Release(*tc.directive); err != nil {
			waitCancel()
			postCancel()
			t.Fatal("refund recovery: controlled Mock directive release failed")
		}
	}
	if _, err := barrier.Wait(waitCtx); err != nil {
		waitCancel()
		postCancel()
		t.Fatal("refund recovery: controlled point barrier wait failed")
	}
	waitCancel()
	binding, ok := barrier.Binding()
	if !ok || binding.RunID != runID || binding.Epoch != pair.epochA ||
		binding.Generation != 1 || binding.Point != tc.point ||
		binding.OrderID == "" || payment.ValidateUUIDv4(binding.OrderID) != nil {
		postCancel()
		t.Fatal("refund recovery: controlled point barrier binding mismatch")
	}

	refundRecoveryRequireFacts(t, f, binding.OrderID, paymentID, orderNo, amount,
		true, tc.mockResult, refund.ResultUnknown, tc.effects)

	blockedOrder := refundUniqueOrderNo(t, "R-REC-BLOCK")
	blockCtx, blockCancel := refundRequestContext()
	blockedResp, blockedBody, blockedErr := refundPost(blockCtx, pair.addrB, us2APIKeyA, paymentID, blockedOrder)
	blockCancel()
	if blockedErr != nil {
		postCancel()
		t.Fatal("refund recovery: pre-confirmation new order POST failed")
	}
	refundRequireBlocked(t, blockedResp, blockedBody, http.StatusConflict, orderNo, refund.ResultUnknown)
	if fact, found := f.readRefundByOrderNo(t, f.clientA, blockedOrder); found {
		postCancel()
		t.Fatalf("refund recovery: blocked new order was occupied as %s", fact.id)
	}

	intent, err := pair.observerA.PrepareControlledTermination(barrier, pair.processA)
	if err != nil {
		postCancel()
		t.Fatal("refund recovery: prepare controlled termination failed")
	}
	stopCtx, stopCancel := context.WithTimeout(context.Background(), 3*time.Second)
	_, _ = pair.processA.Stop(stopCtx)
	stopCancel()
	proofCtx, proofCancel := context.WithTimeout(context.Background(), us1StopBudget)
	proof, err := pair.processA.ControlledTerminationProof(proofCtx)
	proofCancel()
	if err != nil {
		postCancel()
		t.Fatal("refund recovery: controlled termination proof failed")
	}
	terminated, err := intent.Terminate(proof)
	if err != nil {
		postCancel()
		t.Fatal("refund recovery: terminate held point failed")
	}
	if !terminated.ControlledTruncated || !terminated.NoReceipt || terminated.ExactCounts {
		t.Fatal("refund recovery: controlled termination claimed a receipt or exact counts")
	}
	if terminated.Binding.RunID != runID || terminated.Binding.Epoch != pair.epochA ||
		terminated.Binding.Generation != 1 || terminated.Binding.Point != tc.point ||
		terminated.Binding.OrderID != binding.OrderID || terminated.Binding.Seq != binding.Seq {
		t.Fatal("refund recovery: controlled termination binding mismatch")
	}
	if terminated.ObservedPrefix.RefundInitiation != tc.prefixInitiation ||
		terminated.ObservedPrefix.RefundVerification != 0 ||
		terminated.ObservedPrefix.Payment != 0 || terminated.ObservedPrefix.Query != 0 {
		t.Fatalf("refund recovery: controlled prefix mismatch: %+v", terminated.ObservedPrefix)
	}
	if !terminated.Exit.Reaped || !terminated.Exit.GroupGone || !terminated.Exit.OutputComplete {
		t.Fatal("refund recovery: controlled process terminal proof mismatch")
	}
	if _, _, ok := pair.observerA.SealedGeneration(1); ok {
		postCancel()
		t.Fatal("refund recovery: truncated generation reported a receipt")
	}

	post := refundRecoveryAwaitPost(t, postCh)
	postCancel()
	// The observer-side controlled truncation is asserted above. If the app
	// managed to write an HTTP response during shutdown, it still must not
	// report an unpersisted terminal refund. A transport error or a 5xx error is
	// acceptable; an UNKNOWN refund is not a terminal receipt.
	if post.err == nil && post.response != nil &&
		(post.response.StatusCode == http.StatusOK || post.response.StatusCode == http.StatusCreated) {
		envelope := refundParseEnvelope(t, post.body)
		if envelope.Refund != nil && envelope.Refund.Result != string(refund.ResultUnknown) {
			t.Fatal("refund recovery: controlled termination returned a terminal refund receipt")
		}
	}

	refundRecoveryRequireFacts(t, f, binding.OrderID, paymentID, orderNo, amount,
		true, tc.mockResult, refund.ResultUnknown, tc.effects)

	getCtx, getCancel := refundRequestContext()
	response, body, err := refundGet(getCtx, pair.addrB, us2APIKeyA, orderNo)
	getCancel()
	if err != nil {
		t.Fatal("refund recovery: B lookup after controlled termination failed")
	}
	refundRecoveryRequireRefund(t, response, body, http.StatusOK,
		binding.OrderID, paymentID, orderNo, amount, "CNY", tc.bResult, nil)
	refundRecoveryRequireFacts(t, f, binding.OrderID, paymentID, orderNo, amount,
		true, tc.mockResult, tc.bResult, tc.effects)

	us1StopProcess(t, pair.processB)
	bCounts := refundSealedCounts(t, pair.observerB, pair.runID, pair.epochB, 1)
	if bCounts != (harness.Counts{RefundVerification: 1}) {
		t.Fatalf("refund recovery: B counts after controlled termination = %+v", bCounts)
	}
	us1CloseObserver(t, pair.observerA)
	us1CloseObserver(t, pair.observerB)
	finalA, ok := pair.observerA.FinalSnapshot()
	if !ok || finalA.Trusted {
		t.Fatal("refund recovery: truncated observer final snapshot is unexpectedly trusted")
	}
	for _, receipt := range finalA.Receipts {
		if receipt.Generation == 1 {
			t.Fatal("refund recovery: truncated generation appeared in final receipts")
		}
	}
	refundRequireFinalSnapshot(t, pair.observerB, pair.runID, pair.epochB, bCounts, 1)
	t.Logf("refund recovery controlled %s: prefix=%+v B=%+v effect=%d", tc.name, terminated.ObservedPrefix, bCounts, tc.effects)
}

// testRefundRecoveryUnsealedFailure is the SC-003 control: the private v3
// injection returns a FAILED candidate whose four identity fields match the
// Hub refund order but whose value is not sealed and has no committed Mock row.
// The Hub must classify it as invalid evidence, keep the original refund
// UNKNOWN, and another Hub must reject a new order number against that UNKNOWN
// without occupying it or starting another Mock refund.
func testRefundRecoveryUnsealedFailure(t *testing.T, repoRoot, runID, binary string) {
	t.Helper()
	pair := refundStartDualV3Pair(t, repoRoot, runID, binary)
	f := pair.fixture
	const amount int64 = 1400
	paymentID := f.seedPayment(t, f.clientA, amount, payment.ResultSucceeded)
	orderNo := refundUniqueOrderNo(t, "R-REC-UNSEALED")

	hold, err := pair.observerA.HoldRefundInitiation(1)
	if err != nil {
		t.Fatal("refund recovery: unsealed failure initiation hold arm failed")
	}

	postCtx, postCancel := refundRequestContext()
	defer postCancel()
	postCh := refundRecoveryStartPost(postCtx, pair.addrA, us2APIKeyA, paymentID, orderNo)

	waitCtx, waitCancel := refundRequestContext()
	initiation, err := hold.Wait(waitCtx)
	if err != nil {
		waitCancel()
		postCancel()
		t.Fatal("refund recovery: unsealed failure initiation hold wait failed")
	}
	waitCancel()
	if initiation.RunID != runID || initiation.Epoch != pair.epochA ||
		initiation.Generation != 1 || initiation.RefundID == "" ||
		payment.ValidateUUIDv4(initiation.RefundID) != nil {
		postCancel()
		t.Fatal("refund recovery: unsealed failure initiation binding mismatch")
	}
	// The four matching identity fields and the FAILED-looking result are
	// delivered in memory; no Mock row is inserted or sealed.
	if err := hold.Release(testcontrol.DirectiveUnsealedFailed); err != nil {
		postCancel()
		t.Fatal("refund recovery: unsealed failure directive release failed")
	}

	post := refundRecoveryAwaitPost(t, postCh)
	postCancel()
	if post.err != nil {
		t.Fatal("refund recovery: unsealed failure POST failed")
	}
	refundRecoveryRequireRefund(t, post.response, post.body, http.StatusCreated,
		initiation.RefundID, paymentID, orderNo, amount, "CNY", refund.ResultUnknown,
		[]refund.Issue{refund.IssueMockResultInvalid})
	refundRecoveryRequireFacts(t, f, initiation.RefundID, paymentID, orderNo, amount,
		true, nil, refund.ResultUnknown, 0)

	blockedOrder := refundUniqueOrderNo(t, "R-REC-UNSEALED-BLOCK")
	blockCtx, blockCancel := refundRequestContext()
	blockedResp, blockedBody, blockedErr := refundPost(blockCtx, pair.addrB, us2APIKeyA, paymentID, blockedOrder)
	blockCancel()
	if blockedErr != nil {
		t.Fatal("refund recovery: unsealed failure blocked-order POST failed")
	}
	refundRequireBlocked(t, blockedResp, blockedBody, http.StatusConflict, orderNo, refund.ResultUnknown)
	if fact, found := f.readRefundByOrderNo(t, f.clientA, blockedOrder); found {
		t.Fatalf("refund recovery: unsealed failure blocked order was occupied as %s", fact.id)
	}
	refundRecoveryRequireFacts(t, f, initiation.RefundID, paymentID, orderNo, amount,
		true, nil, refund.ResultUnknown, 0)

	pair.stop(t)
	countsA := refundSealedCounts(t, pair.observerA, pair.runID, pair.epochA, 1)
	countsB := refundSealedCounts(t, pair.observerB, pair.runID, pair.epochB, 1)
	if countsA != (harness.Counts{RefundInitiation: 1}) || countsB != (harness.Counts{}) {
		t.Fatalf("refund recovery: unsealed failure counts A=%+v B=%+v", countsA, countsB)
	}
	pair.closeWithCounts(t, countsA, countsB)
	t.Logf("refund recovery unsealed FAILED: refund=%s A=%+v B=%+v effects=0",
		initiation.RefundID, countsA, countsB)
}

// testRefundRecoveryEvidenceMatrix runs the missing/mismatched/non-terminal
// proof-field matrix through real HTTP on one dual-Hub pair. Initiation cases
// use Hub A and query cases use Hub B; every case binds a unique one-shot
// private v3 directive and a unique payment/refund order number. No Hub is
// restarted between cases.
func testRefundRecoveryEvidenceMatrix(t *testing.T, repoRoot, runID, binary string) {
	t.Helper()
	pair := refundStartDualV3Pair(t, repoRoot, runID, binary)
	unavailable := refund.IssueMockUnavailable
	invalid := refund.IssueMockResultInvalid
	cases := []struct {
		name            string
		directive       testcontrol.Directive
		initiationIssue refund.Issue
		queryIssue      refund.Issue
	}{
		{"missing refund id", testcontrol.DirectiveMissingRefundID, invalid, invalid},
		{"mismatched refund id", testcontrol.DirectiveMismatchRefundID, invalid, invalid},
		{"missing original payment id", testcontrol.DirectiveMissingPaymentID, invalid, invalid},
		{"mismatched original payment id", testcontrol.DirectiveMismatchPaymentID, invalid, invalid},
		{"missing amount", testcontrol.DirectiveMissingAmount, invalid, invalid},
		{"mismatched amount", testcontrol.DirectiveMismatchAmount, invalid, invalid},
		{"missing currency", testcontrol.DirectiveMissingCurrency, invalid, invalid},
		{"mismatched currency", testcontrol.DirectiveMismatchCurrency, invalid, invalid},
		{"non-terminal result", testcontrol.DirectiveNonTerminalResult, invalid, invalid},
		{"missing mock fact", testcontrol.DirectiveMissingMockFact, unavailable, ""},
		{"indeterminate mock", testcontrol.DirectiveIndeterminateMock, unavailable, unavailable},
	}
	for index, tc := range cases {
		tc, index := tc, index
		t.Run("initiation/"+tc.name, func(t *testing.T) {
			testRefundEvidenceInitiationCase(t, pair, tc.directive, tc.initiationIssue, int64(3000+index))
		})
	}
	for index, tc := range cases {
		tc, index := tc, index
		t.Run("query/"+tc.name, func(t *testing.T) {
			testRefundEvidenceQueryCase(t, pair, tc.directive, tc.queryIssue, int64(4000+index))
		})
	}

	pair.stop(t)
	countsA := refundSealedCounts(t, pair.observerA, pair.runID, pair.epochA, 1)
	countsB := refundSealedCounts(t, pair.observerB, pair.runID, pair.epochB, 1)
	wantA := harness.Counts{RefundInitiation: uint64(len(cases))}
	wantB := harness.Counts{RefundVerification: uint64(len(cases))}
	if countsA != wantA || countsB != wantB {
		t.Fatalf("refund recovery: evidence matrix counts A=%+v B=%+v want A=%+v B=%+v",
			countsA, countsB, wantA, wantB)
	}
	pair.closeWithCounts(t, countsA, countsB)
	t.Logf("refund recovery evidence matrix: cases=%d A=%+v B=%+v", len(cases), countsA, countsB)
}

func refundEvidenceIssues(issue refund.Issue) []refund.Issue {
	if issue == "" {
		return nil
	}
	return []refund.Issue{issue}
}

func testRefundEvidenceInitiationCase(t *testing.T, pair *refundV3HubPair, directive testcontrol.Directive, wantIssue refund.Issue, amount int64) {
	t.Helper()
	f := pair.fixture
	paymentID := f.seedPayment(t, f.clientA, amount, payment.ResultSucceeded)
	orderNo := refundUniqueOrderNo(t, "R-MATRIX-INIT")
	hold, err := pair.observerA.HoldRefundInitiation(1)
	if err != nil {
		t.Fatal("refund recovery: initiation matrix hold arm failed")
	}
	released := false
	defer func() {
		if !released {
			_ = hold.Release(directive)
		}
	}()
	postCtx, postCancel := refundRequestContext()
	defer postCancel()
	postCh := refundRecoveryStartPost(postCtx, pair.addrA, us2APIKeyA, paymentID, orderNo)
	waitCtx, waitCancel := refundRequestContext()
	initiation, err := hold.Wait(waitCtx)
	waitCancel()
	if err != nil {
		t.Fatal("refund recovery: initiation matrix hold wait failed")
	}
	if initiation.RunID != pair.runID || initiation.Epoch != pair.epochA ||
		initiation.Generation != 1 || initiation.RefundID == "" ||
		payment.ValidateUUIDv4(initiation.RefundID) != nil {
		t.Fatal("refund recovery: initiation matrix binding mismatch")
	}
	if err := hold.Release(directive); err != nil {
		t.Fatal("refund recovery: initiation matrix directive release failed")
	}
	released = true
	post := refundRecoveryAwaitPost(t, postCh)
	if post.err != nil {
		t.Fatal("refund recovery: initiation matrix POST failed")
	}
	refundRecoveryRequireRefund(t, post.response, post.body, http.StatusCreated,
		initiation.RefundID, paymentID, orderNo, amount, "CNY", refund.ResultUnknown,
		refundEvidenceIssues(wantIssue))
	refundRecoveryRequireFacts(t, f, initiation.RefundID, paymentID, orderNo, amount,
		true, nil, refund.ResultUnknown, 0)
}

func testRefundEvidenceQueryCase(t *testing.T, pair *refundV3HubPair, directive testcontrol.Directive, wantIssue refund.Issue, amount int64) {
	t.Helper()
	f := pair.fixture
	paymentID := f.seedPayment(t, f.clientA, amount, payment.ResultSucceeded)
	orderNo := refundUniqueOrderNo(t, "R-MATRIX-QUERY")
	refundID := f.seedRefundUnknown(t, f.clientA, paymentID, orderNo)
	refundRecoveryRequireFacts(t, f, refundID, paymentID, orderNo, amount,
		true, nil, refund.ResultUnknown, 0)

	hold, err := pair.observerB.HoldRefundVerification(1)
	if err != nil {
		t.Fatal("refund recovery: query matrix hold arm failed")
	}
	released := false
	defer func() {
		if !released {
			_ = hold.Release(directive)
		}
	}()
	getCtx, getCancel := refundRequestContext()
	defer getCancel()
	getCh := refundRecoveryStartGet(getCtx, pair.addrB, us2APIKeyA, orderNo)
	waitCtx, waitCancel := refundRequestContext()
	binding, err := hold.Wait(waitCtx)
	waitCancel()
	if err != nil {
		t.Fatal("refund recovery: query matrix hold wait failed")
	}
	if binding.RunID != pair.runID || binding.Epoch != pair.epochB ||
		binding.Generation != 1 || binding.RefundID != refundID {
		t.Fatal("refund recovery: query matrix binding mismatch")
	}
	if err := hold.Release(directive); err != nil {
		t.Fatal("refund recovery: query matrix directive release failed")
	}
	released = true
	get := refundRecoveryAwaitGet(t, getCh)
	if get.err != nil {
		t.Fatal("refund recovery: query matrix GET failed")
	}
	refundRecoveryRequireRefund(t, get.response, get.body, http.StatusOK,
		refundID, paymentID, orderNo, amount, "CNY", refund.ResultUnknown,
		refundEvidenceIssues(wantIssue))
	refundRecoveryRequireFacts(t, f, refundID, paymentID, orderNo, amount,
		true, nil, refund.ResultUnknown, 0)
}

// testRefundRecoveryVerificationCancellation holds the private v3
// pre-verification gate until the real HTTP request has been canceled and a
// sanitized Hub-side MOCK_REFUND_UNAVAILABLE log has proved the service already
// returned without starting Mock verification. The gate is only then released
// so the control call can drain and the generation can be sealed with exact
// zero verification counts. The client transport error alone is never the
// evidence that releases the gate.
func testRefundRecoveryVerificationCancellation(t *testing.T, repoRoot, runID, binary string) {
	t.Helper()
	pair := refundStartDualV3Pair(t, repoRoot, runID, binary)
	f := pair.fixture
	const amount int64 = 1500
	paymentID := f.seedPayment(t, f.clientA, amount, payment.ResultSucceeded)
	orderNo := refundUniqueOrderNo(t, "R-REC-VERIFY-CANCEL")
	refundID := f.seedRefundUnknown(t, f.clientA, paymentID, orderNo)
	refundRecoveryRequireFacts(t, f, refundID, paymentID, orderNo, amount,
		true, nil, refund.ResultUnknown, 0)

	barrier, err := pair.observerA.ArmNextCommittedPoint(1, testcontrol.PointRefundVerifying)
	if err != nil {
		t.Fatal("refund recovery: verification gate arm failed")
	}
	released := false
	defer func() {
		if !released {
			_ = barrier.Release(testcontrol.ActionContinue)
		}
	}()
	getCtx, getCancel := context.WithCancel(context.Background())
	defer getCancel()
	getCh := refundRecoveryStartGet(getCtx, pair.addrA, us2APIKeyA, orderNo)

	waitCtx, waitCancel := refundRequestContext()
	if _, err := barrier.Wait(waitCtx); err != nil {
		waitCancel()
		t.Fatal("refund recovery: verification gate did not arrive")
	}
	waitCancel()
	binding, ok := barrier.Binding()
	if !ok || binding.RunID != runID || binding.Epoch != pair.epochA ||
		binding.Generation != 1 || binding.Point != testcontrol.PointRefundVerifying ||
		binding.OrderID != refundID {
		t.Fatal("refund recovery: verification gate binding mismatch")
	}

	// The gate binding proves the Hub loaded this UNKNOWN refund and reached
	// the pre-verification observation. Cancel the real HTTP request; the
	// client result is recorded but is not used to order the release.
	getCancel()
	_ = refundRecoveryAwaitGet(t, getCh) // drain the client; never the release signal

	// Reliable Hub-side evidence: this sanitized issue line is emitted only
	// after the service has returned on the canceled main context. The gate is
	// still held here, so Mock verification has not started and the private
	// control call cannot have been released by client transport failure.
	logCtx, logCancel := context.WithTimeout(context.Background(), 3*time.Second)
	logErr := pair.artifactsA.WaitRefundIssue(logCtx, 1, refundID, string(refund.IssueMockUnavailable))
	logCancel()
	if logErr != nil {
		t.Fatalf("refund recovery: Hub cancellation evidence did not arrive before gate release: %v", logErr)
	}
	if err := barrier.Release(testcontrol.ActionContinue); err != nil {
		t.Fatal("refund recovery: verification gate release failed")
	}
	released = true

	us1StopProcess(t, pair.processA)
	countsA := refundSealedCounts(t, pair.observerA, pair.runID, pair.epochA, 1)
	if countsA != (harness.Counts{}) {
		t.Fatalf("refund recovery: canceled verification A started Mock calls: %+v", countsA)
	}
	refundRecoveryRequireFacts(t, f, refundID, paymentID, orderNo, amount,
		true, nil, refund.ResultUnknown, 0)

	blockedOrder := refundUniqueOrderNo(t, "R-REC-VERIFY-BLOCK")
	blockedCtx, blockedCancel := refundRequestContext()
	blockedResp, blockedBody, blockedErr := refundPost(blockedCtx, pair.addrB, us2APIKeyA, paymentID, blockedOrder)
	blockedCancel()
	if blockedErr != nil {
		t.Fatal("refund recovery: canceled verification blocked-order POST failed")
	}
	refundRequireBlocked(t, blockedResp, blockedBody, http.StatusConflict, orderNo, refund.ResultUnknown)
	if fact, found := f.readRefundByOrderNo(t, f.clientA, blockedOrder); found {
		t.Fatalf("refund recovery: canceled verification blocked order was occupied as %s", fact.id)
	}
	refundRecoveryRequireFacts(t, f, refundID, paymentID, orderNo, amount,
		true, nil, refund.ResultUnknown, 0)

	us1StopProcess(t, pair.processB)
	countsB := refundSealedCounts(t, pair.observerB, pair.runID, pair.epochB, 1)
	if countsB != (harness.Counts{}) {
		t.Fatalf("refund recovery: canceled verification B started Mock calls: %+v", countsB)
	}
	pair.closeWithCounts(t, countsA, countsB)
	t.Logf("refund recovery cancellation: refund=%s A=%+v B=%+v effects=0",
		refundID, countsA, countsB)
}

func testRefundRecoveryClientResponseDrop(t *testing.T, repoRoot, runID, binary string) {
	t.Helper()
	pair := refundStartDualV3Pair(t, repoRoot, runID, binary)
	f := pair.fixture
	const amount int64 = 3100
	paymentID := f.seedPayment(t, f.clientA, amount, payment.ResultSucceeded)
	orderNo := refundUniqueOrderNo(t, "R-REC-HTTP")

	proxyAddr, proxyDone := refundRecoveryStartDroppedResponseProxy(t, pair.addrA)
	postCtx, postCancel := refundRequestContext()
	_, _, postErr := refundPost(postCtx, proxyAddr, us2APIKeyA, paymentID, orderNo)
	postCancel()
	if postErr == nil {
		t.Fatal("refund recovery: dropped HTTP response unexpectedly returned a receipt")
	}
	select {
	case err := <-proxyDone:
		if err != nil {
			t.Fatal("refund recovery: response-drop proxy failed upstream")
		}
	case <-time.After(us1RequestBudget):
		t.Fatal("refund recovery: response-drop proxy did not finish")
	}

	// The proxy read a complete Hub response before dropping it, so the refund
	// must be confirmed. Re-read by order number to obtain its actual ID.
	fact, found := f.readRefundByOrderNo(t, f.clientA, orderNo)
	if !found {
		t.Fatal("refund recovery: confirmed HTTP-drop refund is missing")
	}
	refundRecoveryRequireFacts(t, f, fact.id, paymentID, orderNo, amount,
		true, refundRecoveryResultPtr(refund.ResultSucceeded), refund.ResultSucceeded, 1)

	getCtx, getCancel := refundRequestContext()
	response, body, err := refundGet(getCtx, pair.addrB, us2APIKeyA, orderNo)
	getCancel()
	if err != nil {
		t.Fatal("refund recovery: B lookup after HTTP drop failed")
	}
	refundRecoveryRequireRefund(t, response, body, http.StatusOK,
		fact.id, paymentID, orderNo, amount, "CNY", refund.ResultSucceeded, nil)
	refundRecoveryRequireFacts(t, f, fact.id, paymentID, orderNo, amount,
		true, refundRecoveryResultPtr(refund.ResultSucceeded), refund.ResultSucceeded, 1)

	pair.stop(t)
	countsA := refundSealedCounts(t, pair.observerA, pair.runID, pair.epochA, 1)
	countsB := refundSealedCounts(t, pair.observerB, pair.runID, pair.epochB, 1)
	if countsA != (harness.Counts{RefundInitiation: 1}) || countsB != (harness.Counts{}) {
		t.Fatalf("refund recovery: HTTP-drop counts A=%+v B=%+v", countsA, countsB)
	}
	pair.closeWithCounts(t, countsA, countsB)
	t.Logf("refund recovery HTTP response drop: A=%+v B=%+v effect=1", countsA, countsB)
}

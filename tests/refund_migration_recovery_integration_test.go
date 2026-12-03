//go:build integration

package tests

import (
	"net/http"
	"testing"

	"payment-hub/internal/refund"
	"payment-hub/tests/harness"
)

// refundMigrationPhase runs one named phase and stops the parent test if that
// phase fails. A failed verification must never be followed by a Hub start or
// another migration attempt on a state that was not independently accepted.
func refundMigrationPhase(t *testing.T, name string, fn func(t *testing.T)) {
	t.Helper()
	if !t.Run(name, fn) {
		t.FailNow()
	}
}

// TestRefundMigrationRecovery is the real T034/T042 migration acceptance.
//
// It uses the launcher-owned migration database that starts at 00001-00004 and
// never touches the ordinary refund database. The management connection is
// used only for test maintenance; every started Hub receives only the
// restricted runtime DSN. The flow is:
//
//  1. a controlled failure of the real 00005 migration from 1-4 leaves the
//     goose ledger and schema unchanged, and the new version refuses to start;
//  2. the test seeds existing payment data and takes an exact snapshot;
//  3. a real Goose attempt is made unknown by a committed stand-in conflict:
//     its receipt is withheld, the stand-in is removed, and the test
//     independently proves the ledger is still 1-4, no refund schema exists,
//     and every existing payment is unchanged;
//  4. only that verified not-applied state reaches the explicit reviewed
//     forward decision. Real Goose applies 00005, but its receipt is again
//     withheld; the test independently proves ledger 1-5, the complete refund
//     schema, and unchanged existing data before any new version is started;
//  5. a fixed pre-refund baseline binary, verified by its complete revision and
//     digest, refuses to start because it does not know migration 5;
//  6. the new version starts on the same database and serves the original
//     refunds, rejects new order numbers without occupying them, and produces
//     no additional v3 Mock initiation or persistence effect.
//
// No manual goose ledger write, down migration, ordinary refund database, or
// Docker daemon call occurs in this test. The real Goose CLI is supplied by the
// launcher from the already verified migration image; only its path and digest
// reach this process.
func TestRefundMigrationRecovery(t *testing.T) {
	repoRoot := us1RepoRoot(t)
	runID := us1RunID(t)
	currentBinary := us1BuildApplication(t, repoRoot)
	baselineBinary := refundMigrationRequireBaseline(t)
	gooseBinary := refundMigrationRequireGoose(t)
	gooseHome := t.TempDir()

	management := harness.OpenRefundMigrationPostgresPool(t)
	runtimePool := harness.OpenRefundMigrationRuntimePostgresPool(t)
	runtimeDSN, err := us1BuildAppDSN(runtimePool.Config().ConnConfig)
	if err != nil {
		t.Fatal("refund migration: cannot build restricted Hub database URL")
	}
	managementDSN, err := us1BuildAppDSN(management.Config().ConnConfig)
	if err != nil {
		t.Fatal("refund migration: cannot build management database URL")
	}
	role := refundMigrationRole(t)
	clientID := us1UniqueClientID(t)
	migrationSQL := refundMigrationRead00005(t, repoRoot)

	var initialLedger []refundMigrationLedgerRow
	refundMigrationPhase(t, "initial-ledger-and-no-refund-schema", func(t *testing.T) {
		initialLedger = refundMigrationRequireLedger(t, management, 1, 2, 3, 4)
		refundMigrationRequireNoRefundSchema(t, management)
		t.Logf("refund migration initial: ledger=1-4 role=%s no-refund-schema", role)
	})

	refundMigrationPhase(t, "controlled-failure-rolls-back", func(t *testing.T) {
		refundMigrationRequireControlledFailure(t, management, migrationSQL)
		failedLedger := refundMigrationRequireLedger(t, management, 1, 2, 3, 4)
		refundMigrationRequireSameLedger(t, failedLedger, initialLedger)
		refundMigrationRequireNoRefundSchema(t, management)
		t.Logf("refund migration controlled failure: ledger=1-4 no-residue")
	})

	refundMigrationPhase(t, "failed-migration-refuses-new-version", func(t *testing.T) {
		refusedArtifacts := refundBeginArtifacts(t, repoRoot, runID)
		refusedExit := refundMigrationStartupRefusal(
			t, refusedArtifacts, currentBinary, repoRoot, runtimeDSN,
			clientID, us2APIKeyA, us1ObserverSocket(t), runID, us1Epoch(t), 1,
		)
		refundMigrationRequireSameLedger(
			t, refundMigrationRequireLedger(t, management, 1, 2, 3, 4), initialLedger,
		)
		refundMigrationRequireNoRefundSchema(t, management)
		t.Logf("refund migration failed-migration refusal: new-version-exit=%d ledger=1-4", refusedExit.Code)
	})

	var (
		paymentSucceeded, paymentFailed, paymentUnknown string
		orderSucceeded, orderFailed, orderUnknown       string
		paymentSnapshot                                 refundMigrationPaymentSnapshot
	)
	refundMigrationPhase(t, "t042-seed-existing-payments-before-ambiguous-migration", func(t *testing.T) {
		paymentSucceeded = refundMigrationSeedPayment(t, management, clientID, 1234)
		paymentFailed = refundMigrationSeedPayment(t, management, clientID, 2345)
		paymentUnknown = refundMigrationSeedPayment(t, management, clientID, 3456)
		paymentSnapshot = refundMigrationSnapshotPayments(
			t, management,
			[]string{paymentSucceeded, paymentFailed, paymentUnknown},
		)
		t.Logf("refund migration seeded existing payments: count=%d", paymentSnapshot.total)
	})

	refundMigrationPhase(t, "t042-ambiguous-not-applied", func(t *testing.T) {
		refundMigrationCreateGooseConflict(t, management)
		category := refundMigrationGooseUpWithheldReceipt(t, gooseBinary, repoRoot, managementDSN, gooseHome)
		refundMigrationRemoveGooseConflict(t, management)

		// Fixture sanity only: the test injected this conflict, so the real
		// Goose attempt must have reached it. The not-applied decision itself
		// still comes only from the ledger, schema, and data checks below.
		if category != "relation-conflict" {
			t.Fatalf("refund migration: withheld attempt did not reach the controlled conflict (category=%s)", category)
		}
		// The Goose receipt is deliberately not used. The ledger, the absence
		// of every reserved refund object, and the existing payment snapshot
		// are the only evidence that this branch is not applied.
		notAppliedLedger := refundMigrationRequireLedger(t, management, 1, 2, 3, 4)
		refundMigrationRequireSameLedger(t, notAppliedLedger, initialLedger)
		refundMigrationRequireNoRefundSchema(t, management)
		refundMigrationRequireSamePayments(t, management, paymentSnapshot)
		if category != "completed" {
			t.Logf("refund migration ambiguous not-applied: ledger=1-4 no-refund-schema existing-payments-unchanged new-version-not-started redacted-goose-category=%s", category)
		} else {
			t.Logf("refund migration ambiguous not-applied: ledger=1-4 no-refund-schema existing-payments-unchanged new-version-not-started")
		}
	})

	var forwardLedger []refundMigrationLedgerRow
	refundMigrationPhase(t, "t042-reviewed-forward-applied-receipt-withheld", func(t *testing.T) {
		// Only the independently verified not-applied branch can reach this
		// explicit review decision. One real forward migration attempt is made;
		// its receipt is withheld, so the following checks are the only
		// authority on whether 00005 was applied.
		category := refundMigrationGooseUpWithheldReceipt(t, gooseBinary, repoRoot, managementDSN, gooseHome)

		forwardLedger = refundMigrationRequireLedger(t, management, 1, 2, 3, 4, 5)
		refundMigrationRequireSameLedger(t, forwardLedger[:4], initialLedger)
		refundMigrationRequireRefundSchema(t, management)
		refundMigrationRequireSamePayments(t, management, paymentSnapshot)
		// The database is now applied. No second Goose invocation, down step,
		// or manual ledger write happens from this point onward. A non-success
		// receipt class is only a redacted diagnostic after the independent
		// state checks; it never decides whether the state is applied.
		if category != "completed" {
			t.Logf("refund migration reviewed forward applied: redacted-goose-category=%s", category)
		}
		t.Logf("refund migration reviewed forward applied: ledger=1-5 prior-ledger-rows-unchanged complete-refund-schema existing-payments-unchanged new-version-not-started")
	})

	refundMigrationPhase(t, "restricted-runtime-boundary", func(t *testing.T) {
		refundMigrationGrantRefundRuntime(t, management, role)
		refundMigrationRequireRestrictedPrivileges(t, runtimePool, role)
		t.Logf("refund migration restricted role: append-only refund boundary verified")
	})

	var (
		succeededID, failedID, unknownID             string
		succeededFact, failedFact, unknownFact       refundMigrationRefundFact
		succeededCounts, failedCounts, unknownCounts refundMigrationCounts
	)
	refundMigrationPhase(t, "seed-terminal-and-unknown-refunds", func(t *testing.T) {
		orderSucceeded = refundUniqueOrderNo(t, "R-MIG-SUCCEEDED")
		orderFailed = refundUniqueOrderNo(t, "R-MIG-FAILED")
		orderUnknown = refundUniqueOrderNo(t, "R-MIG-UNKNOWN")
		succeededID = refundMigrationSeedRefund(
			t, management, clientID, paymentSucceeded, orderSucceeded,
			refundRecoveryResultPtr(refund.ResultSucceeded),
		)
		failedID = refundMigrationSeedRefund(
			t, management, clientID, paymentFailed, orderFailed,
			refundRecoveryResultPtr(refund.ResultFailed),
		)
		unknownID = refundMigrationSeedRefund(t, management, clientID, paymentUnknown, orderUnknown, nil)

		succeededFact = refundMigrationReadRefund(t, management, succeededID)
		failedFact = refundMigrationReadRefund(t, management, failedID)
		unknownFact = refundMigrationReadRefund(t, management, unknownID)
		if succeededFact.result != string(refund.ResultSucceeded) ||
			failedFact.result != string(refund.ResultFailed) ||
			unknownFact.result != string(refund.ResultUnknown) {
			t.Fatal("refund migration: seeded success/failed/unknown facts mismatch")
		}
		succeededMock, ok := refundMigrationReadMock(t, management, succeededID)
		if !ok || succeededMock.result != string(refund.ResultSucceeded) {
			t.Fatal("refund migration: seeded successful Mock fact mismatch")
		}
		failedMock, ok := refundMigrationReadMock(t, management, failedID)
		if !ok || failedMock.result != string(refund.ResultFailed) {
			t.Fatal("refund migration: seeded failed Mock fact mismatch")
		}
		if _, ok := refundMigrationReadMock(t, management, unknownID); ok {
			t.Fatal("refund migration: seeded UNKNOWN refund unexpectedly has a Mock fact")
		}
		succeededCounts = refundMigrationCountFacts(t, management, paymentSucceeded)
		failedCounts = refundMigrationCountFacts(t, management, paymentFailed)
		unknownCounts = refundMigrationCountFacts(t, management, paymentUnknown)
		if succeededCounts != (refundMigrationCounts{registered: 1, effects: 1, mockFacts: 1, mockSuccesses: 1}) ||
			failedCounts != (refundMigrationCounts{registered: 1, effects: 0, mockFacts: 1, mockSuccesses: 0}) ||
			unknownCounts != (refundMigrationCounts{registered: 1, effects: 0, mockFacts: 0, mockSuccesses: 0}) {
			t.Fatalf("refund migration: seeded counts = %+v/%+v/%+v", succeededCounts, failedCounts, unknownCounts)
		}
		t.Logf("refund migration seeded: succeeded=%s failed=%s unknown=%s effects=1", succeededID, failedID, unknownID)
	})

	refundMigrationPhase(t, "fixed-baseline-refuses-to-start", func(t *testing.T) {
		baselineArtifacts := refundBeginArtifacts(t, repoRoot, runID)
		baselineExit := refundMigrationStartupRefusal(
			t, baselineArtifacts, baselineBinary, repoRoot, runtimeDSN,
			clientID, us2APIKeyA, us1ObserverSocket(t), runID, us1Epoch(t), 1,
		)
		afterBaselineLedger := refundMigrationRequireLedger(t, management, 1, 2, 3, 4, 5)
		refundMigrationRequireSameLedger(t, afterBaselineLedger, forwardLedger)
		refundMigrationRequireRefundFact(t, refundMigrationReadRefund(t, management, succeededID), succeededFact)
		refundMigrationRequireRefundFact(t, refundMigrationReadRefund(t, management, failedID), failedFact)
		refundMigrationRequireRefundFact(t, refundMigrationReadRefund(t, management, unknownID), unknownFact)
		refundMigrationRequireRefundSchema(t, management)
		t.Logf("refund migration fixed baseline refusal: sha=%s exit=%d ledger-and-facts-unchanged",
			refundMigrationBaselineSourceSHA, baselineExit.Code)
	})

	refundMigrationPhase(t, "double-dedup-constraints", func(t *testing.T) {
		refundMigrationRequireDedupConstraints(t, management, clientID, paymentSucceeded, paymentFailed, orderFailed)
		if refundMigrationCountFacts(t, management, paymentSucceeded) != succeededCounts ||
			refundMigrationCountFacts(t, management, paymentFailed) != failedCounts ||
			refundMigrationCountFacts(t, management, paymentUnknown) != unknownCounts {
			t.Fatal("refund migration: rolled-back dedup probes changed persisted counts")
		}
		t.Logf("refund migration double dedup: refund-binding/active-refund/Mock-success constraints enforced")
	})

	refundMigrationPhase(t, "new-version-replay-query-and-block", func(t *testing.T) {
		artifacts := refundBeginArtifacts(t, repoRoot, runID)
		epoch := us1Epoch(t)
		socket := us1ObserverSocket(t)
		observer := refundStartV3Observer(t, runID, epoch, socket)
		if err := observer.Expect(1); err != nil {
			t.Fatal("refund migration: observer generation 1 expect failed")
		}
		process, addr := refundStartV3Hub(
			t, artifacts, currentBinary, repoRoot, runtimeDSN,
			clientID, us2APIKeyA, socket, epoch, runID, 1,
		)
		t.Logf("refund migration new-version ready: addr=%s", addr)

		requestCtx, requestCancel := refundRequestContext()
		resp, body, postErr := refundPost(requestCtx, addr, us2APIKeyA, paymentSucceeded, orderSucceeded)
		requestCancel()
		if postErr != nil {
			t.Fatal("refund migration: succeeded original-order replay failed")
		}
		replayedSucceeded := refundRequireResponse(t, resp, body, http.StatusOK,
			succeededID, paymentSucceeded, orderSucceeded, 1234, "CNY", refund.ResultSucceeded)

		requestCtx, requestCancel = refundRequestContext()
		resp, body, getErr := refundGet(requestCtx, addr, us2APIKeyA, orderSucceeded)
		requestCancel()
		if getErr != nil {
			t.Fatal("refund migration: succeeded refund query failed")
		}
		refundRequireResponse(t, resp, body, http.StatusOK,
			succeededID, paymentSucceeded, orderSucceeded, 1234, "CNY", refund.ResultSucceeded)

		requestCtx, requestCancel = refundRequestContext()
		resp, body, postErr = refundPost(requestCtx, addr, us2APIKeyA, paymentFailed, orderFailed)
		requestCancel()
		if postErr != nil {
			t.Fatal("refund migration: failed original-order replay failed")
		}
		replayedFailed := refundRequireResponse(t, resp, body, http.StatusOK,
			failedID, paymentFailed, orderFailed, 2345, "CNY", refund.ResultFailed)

		requestCtx, requestCancel = refundRequestContext()
		resp, body, getErr = refundGet(requestCtx, addr, us2APIKeyA, orderFailed)
		requestCancel()
		if getErr != nil {
			t.Fatal("refund migration: failed refund query failed")
		}
		refundRequireResponse(t, resp, body, http.StatusOK,
			failedID, paymentFailed, orderFailed, 2345, "CNY", refund.ResultFailed)

		blockedSucceeded := refundUniqueOrderNo(t, "R-MIG-BLOCK-S")
		requestCtx, requestCancel = refundRequestContext()
		resp, body, postErr = refundPost(requestCtx, addr, us2APIKeyA, paymentSucceeded, blockedSucceeded)
		requestCancel()
		if postErr != nil {
			t.Fatal("refund migration: blocked new order for SUCCEEDED payment failed")
		}
		refundRequireBlocked(t, resp, body, http.StatusConflict, orderSucceeded, refund.ResultSucceeded)
		if fact, found := refundMigrationReadRefundByOrderNo(t, management, clientID, blockedSucceeded); found {
			t.Fatalf("refund migration: blocked new order was occupied as %s", fact.id)
		}

		blockedUnknown := refundUniqueOrderNo(t, "R-MIG-BLOCK-U")
		requestCtx, requestCancel = refundRequestContext()
		resp, body, postErr = refundPost(requestCtx, addr, us2APIKeyA, paymentUnknown, blockedUnknown)
		requestCancel()
		if postErr != nil {
			t.Fatal("refund migration: blocked new order for UNKNOWN payment failed")
		}
		refundRequireBlocked(t, resp, body, http.StatusConflict, orderUnknown, refund.ResultUnknown)
		if fact, found := refundMigrationReadRefundByOrderNo(t, management, clientID, blockedUnknown); found {
			t.Fatalf("refund migration: blocked UNKNOWN order was occupied as %s", fact.id)
		}

		refundMigrationRequireRefundFact(t, refundMigrationReadRefund(t, management, succeededID), succeededFact)
		refundMigrationRequireRefundFact(t, refundMigrationReadRefund(t, management, failedID), failedFact)
		refundMigrationRequireRefundFact(t, refundMigrationReadRefund(t, management, unknownID), unknownFact)
		afterOperationsCounts := refundMigrationCountFacts(t, management, paymentSucceeded)
		if afterOperationsCounts != succeededCounts {
			t.Fatalf("refund migration: successful refund effects changed: got %+v want %+v", afterOperationsCounts, succeededCounts)
		}
		if refundMigrationCountFacts(t, management, paymentFailed) != failedCounts ||
			refundMigrationCountFacts(t, management, paymentUnknown) != unknownCounts {
			t.Fatal("refund migration: replay or rejection changed a persisted fact count")
		}
		if replayedSucceeded.RefundID != succeededID || replayedFailed.RefundID != failedID {
			t.Fatal("refund migration: original-order replay changed the refund identity")
		}

		us1StopProcess(t, process)
		counts := refundSealedCounts(t, observer, runID, epoch, 1)
		if counts != (harness.Counts{}) {
			t.Fatalf("refund migration: v3 calls changed after recovery: %+v", counts)
		}
		us1CloseObserver(t, observer)
		refundRequireFinalSnapshot(t, observer, runID, epoch, harness.Counts{}, 1)

		finalLedger := refundMigrationRequireLedger(t, management, 1, 2, 3, 4, 5)
		refundMigrationRequireSameLedger(t, finalLedger, forwardLedger)
		refundMigrationRequireRefundSchema(t, management)
		refundMigrationRequireSamePayments(t, management, paymentSnapshot)
		t.Logf("refund migration recovery: ledger=1-5 v3-counts=0 effects=1 blocked-orders-unoccupied")
	})
}

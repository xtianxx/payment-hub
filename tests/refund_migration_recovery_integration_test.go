//go:build integration

package tests

import (
	"net/http"
	"testing"

	"payment-hub/internal/notification"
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
//     forward decision. One real Goose attempt applies 00005 with its receipt
//     withheld; the test independently proves ledger 1-5 and the exact
//     00005-only refund schema before seeding anything;
//  5. the ordinary helper seeds historical SUCCEEDED, FAILED, and UNKNOWN
//     refunds plus one independent interrupted UNKNOWN whose persisted Mock
//     fact is SUCCEEDED. All refund, Mock, and payment facts are snapshotted at
//     exact 1-5;
//  6. a second real Goose attempt applies only 00006 with its receipt withheld.
//     The test independently proves ledger 1-6, unchanged 1-5 ledger rows,
//     unchanged historical refund/Mock/payment facts, the complete 00006
//     schema, and an empty notification table before any enabled application
//     is started;
//  7. a fixed pre-refund baseline binary, verified by its complete revision and
//     digest, refuses to start because it does not know migrations 5 or 6;
//  8. the new version starts on the same database and serves the original
//     refunds, rejects new order numbers without occupying them, and produces
//     no additional v3 Mock initiation, persistence effect, or notification
//     backfill;
//  9. the real production application is then started against the same
//     restricted migration DSN with refund notifications enabled. Historical
//     SUCCEEDED/FAILED refunds are queried without retroactive notification;
//     the original UNKNOWN still has no Mock fact; the independent interrupted
//     UNKNOWN is reliably queried back to SUCCEEDED and produces exactly one
//     delivered notification. The notification is repeated-query idempotent.
//
// No manual goose ledger write, down migration, ordinary refund database, or
// Docker daemon call occurs in this test. The enabled-notification phase uses
// the real production application in-process on the same restricted migration
// DSN, plus the ordinary notification-receiver fixture's private schema in the
// general test database; it never opens the ordinary refund database. The real
// Goose CLI is supplied by the launcher from the already verified migration
// image; only its path and digest reach this process.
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
	// The maintenance/management DSN and the restricted runtime DSN are
	// separate validated fixtures. Goose receives only the former; every
	// started application receives only the latter.
	if managementDSN == runtimeDSN {
		t.Fatal("refund migration: management and runtime DSN fixtures are not independent")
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
		paymentSucceeded, paymentFailed, paymentUnknown, paymentRecovered string
		orderSucceeded, orderFailed, orderUnknown, orderRecovered         string
		paymentSnapshot                                                   refundMigrationPaymentSnapshot
	)
	refundMigrationPhase(t, "t042-seed-existing-payments-before-ambiguous-migration", func(t *testing.T) {
		paymentSucceeded = refundMigrationSeedPayment(t, management, clientID, 1234)
		paymentFailed = refundMigrationSeedPayment(t, management, clientID, 2345)
		paymentUnknown = refundMigrationSeedPayment(t, management, clientID, 3456)
		paymentRecovered = refundMigrationSeedPayment(t, management, clientID, 4567)
		paymentSnapshot = refundMigrationSnapshotPayments(
			t, management,
			[]string{paymentSucceeded, paymentFailed, paymentUnknown, paymentRecovered},
		)
		t.Logf("refund migration seeded existing payments: count=%d", paymentSnapshot.total)
	})

	refundMigrationPhase(t, "t042-ambiguous-not-applied", func(t *testing.T) {
		refundMigrationCreateGooseConflict(t, management)
		category := refundMigrationGooseUpWithheldReceipt(
			t, gooseBinary, repoRoot, managementDSN, gooseHome,
			refundMigrationHistoricalTargetVersion,
		)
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

	var ledgerAt5 []refundMigrationLedgerRow
	refundMigrationPhase(t, "t042-reviewed-forward-00005-applied-receipt-withheld", func(t *testing.T) {
		// Only the independently verified not-applied branch can reach this
		// explicit review decision. The first real forward attempt applies only
		// 00005; its receipt is withheld, so the following checks are the only
		// authority on whether the refund tables exist.
		category := refundMigrationGooseUpWithheldReceipt(
			t, gooseBinary, repoRoot, managementDSN, gooseHome,
			refundMigrationHistoricalTargetVersion,
		)

		ledgerAt5 = refundMigrationRequireLedger(t, management, 1, 2, 3, 4, 5)
		refundMigrationRequireSameLedger(t, ledgerAt5[:4], initialLedger)
		refundMigrationRequireRefundSchema(t, management, false)
		refundMigrationRequireSamePayments(t, management, paymentSnapshot)
		// The exact 1-5 state is established without a Goose receipt. A
		// non-success receipt class is only a redacted diagnostic after these
		// independent checks; it never decides whether 00005 is applied.
		if category != "completed" {
			t.Logf("refund migration reviewed forward 00005 applied: redacted-goose-category=%s", category)
		}
		t.Logf("refund migration reviewed forward 00005 applied: ledger=1-5 1-4-rows-unchanged exact-00005-refund-schema no-notification-schema existing-payments-unchanged")
	})

	var (
		succeededID, failedID, unknownID, recoveredID string
		succeededFact, failedFact, unknownFact        refundMigrationRefundFact
		recoveredFact                                 refundMigrationRefundFact
		succeededMock, failedMock, recoveredMock      refundMigrationMockFact
		succeededCounts, failedCounts                 refundMigrationCounts
		unknownCounts, recoveredCounts                refundMigrationCounts
	)
	refundMigrationPhase(t, "seed-historical-refunds-at-exact-1-5", func(t *testing.T) {
		// These rows have the same shape and registration path as refunds made
		// before 00006 existed. The original UNKNOWN sample deliberately has no
		// Mock fact, so its pre-existing no-fact assertion stays intact.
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
		var ok bool
		succeededMock, ok = refundMigrationReadMock(t, management, succeededID)
		if !ok || succeededMock.result != string(refund.ResultSucceeded) {
			t.Fatal("refund migration: seeded successful Mock fact mismatch")
		}
		failedMock, ok = refundMigrationReadMock(t, management, failedID)
		if !ok || failedMock.result != string(refund.ResultFailed) {
			t.Fatal("refund migration: seeded failed Mock fact mismatch")
		}
		if _, ok := refundMigrationReadMock(t, management, unknownID); ok {
			t.Fatal("refund migration: seeded UNKNOWN refund unexpectedly has a Mock fact")
		}

		// This independent historical UNKNOWN has a persisted SUCCEEDED Mock
		// decision but no refund confirmation. It is the only sample used to
		// prove post-migration query recovery; it does not weaken the original
		// no-Mock assertion above.
		orderRecovered = refundUniqueOrderNo(t, "R-MIG-RECOVER")
		recoveredID = refundMigrationSeedUnknownWithMockSuccess(
			t, management, clientID, paymentRecovered, orderRecovered,
		)
		recoveredFact = refundMigrationReadRefund(t, management, recoveredID)
		if recoveredFact.result != string(refund.ResultUnknown) || recoveredFact.confirmedAt != nil {
			t.Fatal("refund migration: interrupted sample is not UNKNOWN without confirmation")
		}
		recoveredMock, ok = refundMigrationReadMock(t, management, recoveredID)
		if !ok || recoveredMock.result != string(refund.ResultSucceeded) {
			t.Fatal("refund migration: interrupted sample lacks its persisted successful Mock fact")
		}

		succeededCounts = refundMigrationCountFacts(t, management, paymentSucceeded)
		failedCounts = refundMigrationCountFacts(t, management, paymentFailed)
		unknownCounts = refundMigrationCountFacts(t, management, paymentUnknown)
		recoveredCounts = refundMigrationCountFacts(t, management, paymentRecovered)
		// effects and mockSuccesses are the same persisted Mock-success count
		// in refundMigrationCountFacts. The interrupted sample already has one
		// persisted success even though its refund remains UNKNOWN; the later
		// query recovery must not add another.
		if succeededCounts != (refundMigrationCounts{registered: 1, effects: 1, mockFacts: 1, mockSuccesses: 1}) ||
			failedCounts != (refundMigrationCounts{registered: 1, effects: 0, mockFacts: 1, mockSuccesses: 0}) ||
			unknownCounts != (refundMigrationCounts{registered: 1, effects: 0, mockFacts: 0, mockSuccesses: 0}) ||
			recoveredCounts != (refundMigrationCounts{registered: 1, effects: 1, mockFacts: 1, mockSuccesses: 1}) {
			t.Fatalf("refund migration: seeded counts = %+v/%+v/%+v/%+v",
				succeededCounts, failedCounts, unknownCounts, recoveredCounts)
		}
		t.Logf("refund migration seeded historical facts at 1-5: succeeded=%s failed=%s unknown=%s interrupted=%s old-success-effects=1 interrupted-persisted-mock-success=1",
			succeededID, failedID, unknownID, recoveredID)
	})

	var forwardLedger []refundMigrationLedgerRow
	refundMigrationPhase(t, "t042-reviewed-forward-00006-applied-receipt-withheld", func(t *testing.T) {
		// The second real forward attempt applies only 00006 over the exact
		// 1-5 database that already contains historical refunds. Its receipt is
		// again withheld; the state checks are the only authority.
		category := refundMigrationGooseUpWithheldReceipt(
			t, gooseBinary, repoRoot, managementDSN, gooseHome,
			refundMigrationCurrentTargetVersion,
		)

		forwardLedger = refundMigrationRequireLedger(t, management, 1, 2, 3, 4, 5, 6)
		refundMigrationRequireSameLedger(t, forwardLedger[:5], ledgerAt5)
		refundMigrationRequireRefundSchema(t, management, true)
		refundMigrationRequireRefundNotificationSchema(t, management)
		refundMigrationRequireNoRefundNotificationBackfill(t, management)
		refundMigrationRequireSamePayments(t, management, paymentSnapshot)

		refundMigrationRequireRefundFact(t, refundMigrationReadRefund(t, management, succeededID), succeededFact)
		refundMigrationRequireRefundFact(t, refundMigrationReadRefund(t, management, failedID), failedFact)
		refundMigrationRequireRefundFact(t, refundMigrationReadRefund(t, management, unknownID), unknownFact)
		refundMigrationRequireRefundFact(t, refundMigrationReadRefund(t, management, recoveredID), recoveredFact)
		refundMigrationRequireMockFact(t, mustRefundMigrationMock(t, management, succeededID), succeededMock)
		refundMigrationRequireMockFact(t, mustRefundMigrationMock(t, management, failedID), failedMock)
		refundMigrationRequireMockFact(t, mustRefundMigrationMock(t, management, recoveredID), recoveredMock)
		if _, ok := refundMigrationReadMock(t, management, unknownID); ok {
			t.Fatal("refund migration: 00006 unexpectedly added a Mock fact to the original UNKNOWN")
		}
		if refundMigrationCountFacts(t, management, paymentSucceeded) != succeededCounts ||
			refundMigrationCountFacts(t, management, paymentFailed) != failedCounts ||
			refundMigrationCountFacts(t, management, paymentUnknown) != unknownCounts ||
			refundMigrationCountFacts(t, management, paymentRecovered) != recoveredCounts {
			t.Fatal("refund migration: 00006 changed historical refund/Mock counts")
		}
		// The database is now applied. No further Goose invocation, down step,
		// or manual ledger write happens from this point onward.
		if category != "completed" {
			t.Logf("refund migration reviewed forward 00006 applied: redacted-goose-category=%s", category)
		}
		t.Logf("refund migration reviewed forward 00006 applied: ledger=1-6 1-5-rows-unchanged historical-refunds-and-Mock-facts-unchanged complete-refund-schema refund-notification-schema existing-payments-unchanged no-backfill")
	})

	refundMigrationPhase(t, "restricted-runtime-boundary", func(t *testing.T) {
		refundMigrationGrantRefundRuntime(t, management, role)
		refundMigrationRequireRestrictedPrivileges(t, runtimePool, role)
		t.Logf("refund migration restricted role: append-only refund boundary verified")
	})

	refundMigrationPhase(t, "fixed-baseline-refuses-to-start", func(t *testing.T) {
		baselineArtifacts := refundBeginArtifacts(t, repoRoot, runID)
		baselineExit := refundMigrationStartupRefusal(
			t, baselineArtifacts, baselineBinary, repoRoot, runtimeDSN,
			clientID, us2APIKeyA, us1ObserverSocket(t), runID, us1Epoch(t), 1,
		)
		afterBaselineLedger := refundMigrationRequireLedger(t, management, 1, 2, 3, 4, 5, 6)
		refundMigrationRequireSameLedger(t, afterBaselineLedger, forwardLedger)
		refundMigrationRequireRefundFact(t, refundMigrationReadRefund(t, management, succeededID), succeededFact)
		refundMigrationRequireRefundFact(t, refundMigrationReadRefund(t, management, failedID), failedFact)
		refundMigrationRequireRefundFact(t, refundMigrationReadRefund(t, management, unknownID), unknownFact)
		refundMigrationRequireRefundFact(t, refundMigrationReadRefund(t, management, recoveredID), recoveredFact)
		refundMigrationRequireMockFact(t, mustRefundMigrationMock(t, management, succeededID), succeededMock)
		refundMigrationRequireMockFact(t, mustRefundMigrationMock(t, management, failedID), failedMock)
		refundMigrationRequireMockFact(t, mustRefundMigrationMock(t, management, recoveredID), recoveredMock)
		refundMigrationRequireRefundSchema(t, management, true)
		refundMigrationRequireRefundNotificationSchema(t, management)
		refundMigrationRequireNoRefundNotificationBackfill(t, management)
		refundMigrationRequireSamePayments(t, management, paymentSnapshot)
		t.Logf("refund migration fixed baseline refusal: sha=%s exit=%d ledger-facts-and-payments-unchanged",
			refundMigrationBaselineSourceSHA, baselineExit.Code)
	})

	refundMigrationPhase(t, "double-dedup-constraints", func(t *testing.T) {
		refundMigrationRequireDedupConstraints(t, management, clientID, paymentSucceeded, paymentFailed, orderFailed)
		if refundMigrationCountFacts(t, management, paymentSucceeded) != succeededCounts ||
			refundMigrationCountFacts(t, management, paymentFailed) != failedCounts ||
			refundMigrationCountFacts(t, management, paymentUnknown) != unknownCounts ||
			refundMigrationCountFacts(t, management, paymentRecovered) != recoveredCounts {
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
		refundMigrationRequireRefundFact(t, refundMigrationReadRefund(t, management, recoveredID), recoveredFact)
		refundMigrationRequireMockFact(t, mustRefundMigrationMock(t, management, succeededID), succeededMock)
		refundMigrationRequireMockFact(t, mustRefundMigrationMock(t, management, failedID), failedMock)
		refundMigrationRequireMockFact(t, mustRefundMigrationMock(t, management, recoveredID), recoveredMock)
		afterOperationsCounts := refundMigrationCountFacts(t, management, paymentSucceeded)
		if afterOperationsCounts != succeededCounts {
			t.Fatalf("refund migration: successful refund effects changed: got %+v want %+v", afterOperationsCounts, succeededCounts)
		}
		if refundMigrationCountFacts(t, management, paymentFailed) != failedCounts ||
			refundMigrationCountFacts(t, management, paymentUnknown) != unknownCounts ||
			refundMigrationCountFacts(t, management, paymentRecovered) != recoveredCounts {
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

		finalLedger := refundMigrationRequireLedger(t, management, 1, 2, 3, 4, 5, 6)
		refundMigrationRequireSameLedger(t, finalLedger, forwardLedger)
		refundMigrationRequireRefundSchema(t, management, true)
		refundMigrationRequireRefundNotificationSchema(t, management)
		refundMigrationRequireNoRefundNotificationBackfill(t, management)
		refundMigrationRequireSamePayments(t, management, paymentSnapshot)
		t.Logf("refund migration recovery: ledger=1-6 v3-counts=0 old-success-effects=1 interrupted-persisted-mock-success=1 blocked-orders-unoccupied recovered-sample-still-unknown no-notification-backfill")
	})

	refundMigrationPhase(t, "notifications-enabled-after-migration", func(t *testing.T) {
		key := notificationNewKey(t, "refund-migration-recovery")
		receiverFixture := harness.NewRefundNotificationFixture(t)
		refundNotificationPrepare(t, receiverFixture, clientID, key, orderRecovered, recoveredID, paymentRecovered)
		receiver := refundNotificationStartReceiver(t, receiverFixture)
		subject := refundNotificationStartInProcessApp(t, runtimeDSN, clientID,
			[]string{refundNotificationDestinationsEnvName + "=" +
				refundNotificationDestinationValue(t, clientID, receiver.URL(), key)})
		addr := subject.addr

		// Historical SUCCEEDED/FAILED refunds were terminal before enablement.
		// Querying them through the enabled production path must not create
		// outbox rows or retrofit notifications.
		requestCtx, requestCancel := refundRequestContext()
		resp, body, err := refundGet(requestCtx, addr, us1APIKey, orderSucceeded)
		requestCancel()
		if err != nil {
			t.Fatal("refund migration: enabled query of historical success failed")
		}
		refundRequireResponse(t, resp, body, http.StatusOK,
			succeededID, paymentSucceeded, orderSucceeded, 1234, "CNY", refund.ResultSucceeded)

		requestCtx, requestCancel = refundRequestContext()
		resp, body, err = refundGet(requestCtx, addr, us1APIKey, orderFailed)
		requestCancel()
		if err != nil {
			t.Fatal("refund migration: enabled query of historical failure failed")
		}
		refundRequireResponse(t, resp, body, http.StatusOK,
			failedID, paymentFailed, orderFailed, 2345, "CNY", refund.ResultFailed)

		notificationFixture := refundFixture{pool: management}
		if got := notificationFixture.countRefundNotifications(t, succeededID); got != 0 {
			t.Fatalf("refund migration: historical success was retroactively notified %d time(s)", got)
		}
		if got := notificationFixture.countRefundNotifications(t, failedID); got != 0 {
			t.Fatalf("refund migration: historical failure was notified %d time(s)", got)
		}
		if got := notificationFixture.countRefundNotifications(t, unknownID); got != 0 {
			t.Fatalf("refund migration: original UNKNOWN without Mock fact gained %d notification(s)", got)
		}
		if _, ok := refundMigrationReadMock(t, management, unknownID); ok {
			t.Fatal("refund migration: enabled query added a Mock fact to the original UNKNOWN")
		}

		// The independent interrupted UNKNOWN has a persisted SUCCEEDED Mock
		// fact. The ordinary query must recover it to SUCCEEDED and create one
		// notification only.
		requestCtx, requestCancel = refundRequestContext()
		resp, body, err = refundGet(requestCtx, addr, us1APIKey, orderRecovered)
		requestCancel()
		if err != nil {
			t.Fatal("refund migration: enabled query of interrupted UNKNOWN failed")
		}
		refundRequireResponse(t, resp, body, http.StatusOK,
			recoveredID, paymentRecovered, orderRecovered, 4567, "CNY", refund.ResultSucceeded)

		request := refundNotificationWaitRequests(t, receiver.capture, 1,
			refundNotificationDeliveryBudget, "migration interrupted-refund notification")[0]
		want := notification.RefundMessage{
			NotificationID: request.Parsed.NotificationID,
			PaymentID:      paymentRecovered,
			RefundID:       recoveredID,
			RefundOrderNo:  orderRecovered,
			EventType:      refundNotificationEventType,
			Result:         "SUCCEEDED",
		}
		refundNotificationRequireMessage(t, request, want)
		state := refundNotificationWaitConfirmed(t, notificationFixture, recoveredID,
			refundNotificationDeliveryBudget, "migration interrupted-refund notification")
		if state.id != want.NotificationID || state.client != clientID ||
			state.paymentID != paymentRecovered || state.orderNo != orderRecovered ||
			state.result != "SUCCEEDED" || state.attemptCount != 1 || state.nextAttemptAt != nil {
			t.Fatal("refund migration: interrupted-refund notification state mismatch")
		}
		if effect := refundNotificationEffectCount(t, receiverFixture, clientID, want.NotificationID); effect != 1 {
			t.Fatalf("refund migration: interrupted-refund receiver effects = %d want 1", effect)
		}

		// A repeated read-only query must not add a second notification.
		requestCtx, requestCancel = refundRequestContext()
		resp, body, err = refundGet(requestCtx, addr, us1APIKey, orderRecovered)
		requestCancel()
		if err != nil {
			t.Fatal("refund migration: repeated enabled query of interrupted refund failed")
		}
		refundRequireResponse(t, resp, body, http.StatusOK,
			recoveredID, paymentRecovered, orderRecovered, 4567, "CNY", refund.ResultSucceeded)
		if got := notificationFixture.countRefundNotifications(t, recoveredID); got != 1 {
			t.Fatalf("refund migration: repeated query changed the notification count: %d", got)
		}

		refundNotificationStopInProcessApp(t, subject)
		if got := receiver.capture.count(); got != 1 {
			t.Fatalf("refund migration: interrupted-refund network requests = %d want 1", got)
		}

		// Historical registration, Mock, and payment facts remain untouched.
		refundMigrationRequireRefundFact(t, refundMigrationReadRefund(t, management, succeededID), succeededFact)
		refundMigrationRequireRefundFact(t, refundMigrationReadRefund(t, management, failedID), failedFact)
		refundMigrationRequireRefundFact(t, refundMigrationReadRefund(t, management, unknownID), unknownFact)
		refundMigrationRequireMockFact(t, mustRefundMigrationMock(t, management, succeededID), succeededMock)
		refundMigrationRequireMockFact(t, mustRefundMigrationMock(t, management, failedID), failedMock)
		refundMigrationRequireMockFact(t, mustRefundMigrationMock(t, management, recoveredID), recoveredMock)
		if counts := refundMigrationCountFacts(t, management, paymentSucceeded); counts != succeededCounts {
			t.Fatalf("refund migration: historical success counts changed: got %+v want %+v", counts, succeededCounts)
		}
		if counts := refundMigrationCountFacts(t, management, paymentFailed); counts != failedCounts {
			t.Fatalf("refund migration: historical failure counts changed: got %+v want %+v", counts, failedCounts)
		}
		if counts := refundMigrationCountFacts(t, management, paymentUnknown); counts != unknownCounts {
			t.Fatalf("refund migration: original UNKNOWN counts changed: got %+v want %+v", counts, unknownCounts)
		}
		recoveredAfter := refundMigrationReadRefund(t, management, recoveredID)
		refundMigrationRequireRefundRegistrationUnchanged(t, recoveredAfter, recoveredFact)
		if recoveredAfter.result != string(refund.ResultSucceeded) || recoveredAfter.confirmedAt == nil {
			t.Fatal("refund migration: interrupted refund was not durably confirmed by query")
		}
		if counts := refundMigrationCountFacts(t, management, paymentRecovered); counts != (refundMigrationCounts{registered: 1, effects: 1, mockFacts: 1, mockSuccesses: 1}) {
			t.Fatalf("refund migration: interrupted refund counts after recovery = %+v", counts)
		}
		if got := refundMigrationCountRefundNotifications(t, management); got != 1 {
			t.Fatalf("refund migration: notification table has %d row(s) want exactly the recovered one", got)
		}
		refundMigrationRequireSamePayments(t, management, paymentSnapshot)

		finalLedger := refundMigrationRequireLedger(t, management, 1, 2, 3, 4, 5, 6)
		refundMigrationRequireSameLedger(t, finalLedger, forwardLedger)
		refundMigrationRequireRefundSchema(t, management, true)
		refundMigrationRequireRefundNotificationSchema(t, management)
		t.Logf("refund migration notifications enabled after migration: historical-success-not-notified historical-failure-not-notified original-unknown-no-mock recovered-unknown-exactly-one-notification delivered-and-confirmed")
	})
}

//go:build integration

package tests

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"os"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"payment-hub/internal/payment"
	"payment-hub/internal/refund"
	"payment-hub/internal/testcontrol"
	"payment-hub/tests/harness"
)

const refundOrdinaryMigrationVersion = 6

type refundFixture struct {
	pool             *pgxpool.Pool
	dsn              string
	clientA, clientB string
	paidA, paidB     string
	unknownA         string
}

// Each test owns its payment identities. The launcher retains committed rows
// until it removes the dedicated database; cleanup only retires the fixture's
// pending notification rows so another test's worker cannot select them.
func newRefundFixture(t *testing.T) refundFixture {
	t.Helper()
	pool := harness.OpenRefundPostgresPool(t)
	dsn, err := us1BuildAppDSN(pool.Config().ConnConfig)
	if err != nil {
		t.Fatal("refund integration: cannot construct restricted Hub database URL")
	}
	ctx, cancel := context.WithTimeout(context.Background(), us1RequestBudget)
	var version int64
	err = pool.QueryRow(ctx, `
		SELECT coalesce(max(version_id), 0) FROM goose_db_version WHERE is_applied
	`).Scan(&version)
	cancel()
	if err != nil {
		t.Fatalf("refund integration: ordinary migration version read failed (%s)", us1SQLState(err))
	}
	if version != refundOrdinaryMigrationVersion {
		t.Fatalf("refund integration: ordinary refund database is at migration %d want %d",
			version, refundOrdinaryMigrationVersion)
	}

	// The fixture's restricted login is the same runtime boundary used by the
	// Hub. Refuse to run refund scenarios if the notification outbox grants are
	// absent or broader than the delivered progress columns.
	ctx, cancel = context.WithTimeout(context.Background(), us1RequestBudget)
	var notificationSelect, notificationInsert, notificationProgressUpdate bool
	var notificationIdentityUpdate, notificationDelete bool
	err = pool.QueryRow(ctx, `
		SELECT has_table_privilege(current_user, 'refund_notifications', 'SELECT'),
		       has_table_privilege(current_user, 'refund_notifications', 'INSERT'),
		       has_column_privilege(current_user, 'refund_notifications', 'updated_at', 'UPDATE'),
		       has_column_privilege(current_user, 'refund_notifications', 'refund_id', 'UPDATE'),
		       has_table_privilege(current_user, 'refund_notifications', 'DELETE')
	`).Scan(&notificationSelect, &notificationInsert, &notificationProgressUpdate,
		&notificationIdentityUpdate, &notificationDelete)
	cancel()
	if err != nil {
		t.Fatalf("refund integration: notification privilege read failed (%s)", us1SQLState(err))
	}
	if !notificationSelect || !notificationInsert || !notificationProgressUpdate ||
		notificationIdentityUpdate || notificationDelete {
		t.Fatal("refund integration: restricted runtime notification privileges are not the approved boundary")
	}

	f := refundFixture{
		pool:    pool,
		dsn:     dsn,
		clientA: us1UniqueClientID(t),
		clientB: us1UniqueClientID(t),
	}
	harness.RetirePendingRefundNotificationFixtures(t, pool, f.clientA, f.clientB)
	f.paidA = f.seedPayment(t, f.clientA, 100, payment.ResultSucceeded)
	f.paidB = f.seedPayment(t, f.clientB, 100, payment.ResultSucceeded)
	f.unknownA = f.seedPayment(t, f.clientA, 100, payment.ResultUnknown)
	return f
}

func (f refundFixture) seedPayment(t *testing.T, client string, amount int64, result payment.Result) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), us1RequestBudget)
	defer cancel()
	id := payment.NewUUIDv4()
	if _, err := f.pool.Exec(ctx, `
		INSERT INTO payment_orders
			(id, client_id, business_order_no, amount, currency, result, registered_at, confirmed_at)
		VALUES ($1, $2, $3, $4, 'CNY', $5, clock_timestamp(),
			CASE WHEN $5 = 'UNKNOWN' THEN NULL ELSE clock_timestamp() END)
	`, id, client, us1UniqueBusinessOrderNo(t), amount, result); err != nil {
		t.Fatalf("refund integration: seed payment failed (%s)", us1SQLState(err))
	}
	return id
}

func (f refundFixture) startHub(t *testing.T, artifacts *harness.Artifacts, binary, client, key, socket, epoch string, generation uint64) (*harness.Process, string) {
	t.Helper()
	return us2StartGeneration(t, artifacts, binary, us1RepoRoot(t), f.dsn, client, key, socket, us1RunID(t), epoch, generation)
}

type refundDBFact struct {
	id, client, paymentID, orderNo, currency, result string
	amount                                           int64
	registeredAt                                     time.Time
	confirmedAt                                      *time.Time
}

const refundOrderSelectSQL = `
	SELECT id::text, client_id, payment_order_id::text, refund_order_no, amount, currency,
	       result, registered_at, confirmed_at
	FROM refund_orders
`

func (f refundFixture) readRefund(t *testing.T, id string) (refundDBFact, bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), us1RequestBudget)
	defer cancel()
	var fact refundDBFact
	err := f.pool.QueryRow(ctx, refundOrderSelectSQL+` WHERE id = $1`, id).Scan(
		&fact.id, &fact.client, &fact.paymentID, &fact.orderNo, &fact.amount,
		&fact.currency, &fact.result, &fact.registeredAt, &fact.confirmedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return refundDBFact{}, false
	}
	if err != nil {
		t.Fatalf("refund integration: read persisted refund failed (%s)", us1SQLState(err))
	}
	return fact, true
}

func (f refundFixture) readRefundByOrderNo(t *testing.T, client, orderNo string) (refundDBFact, bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), us1RequestBudget)
	defer cancel()
	var fact refundDBFact
	err := f.pool.QueryRow(ctx, refundOrderSelectSQL+` WHERE client_id = $1 AND refund_order_no = $2`, client, orderNo).Scan(
		&fact.id, &fact.client, &fact.paymentID, &fact.orderNo, &fact.amount,
		&fact.currency, &fact.result, &fact.registeredAt, &fact.confirmedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return refundDBFact{}, false
	}
	if err != nil {
		t.Fatalf("refund integration: read refund by order number failed (%s)", us1SQLState(err))
	}
	return fact, true
}

type mockRefundDBFact struct {
	refundID, paymentID, currency, result string
	amount                                int64
	decidedAt                             time.Time
}

func (f refundFixture) readMockRefundFact(t *testing.T, refundID string) (mockRefundDBFact, bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), us1RequestBudget)
	defer cancel()
	var fact mockRefundDBFact
	err := f.pool.QueryRow(ctx, `
		SELECT refund_id::text, payment_order_id::text, amount, currency, result, decided_at
		FROM mock_refund_transactions WHERE refund_id = $1
	`, refundID).Scan(
		&fact.refundID, &fact.paymentID, &fact.amount, &fact.currency, &fact.result, &fact.decidedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return mockRefundDBFact{}, false
	}
	if err != nil {
		t.Fatalf("refund integration: read persisted Mock refund fact failed (%s)", us1SQLState(err))
	}
	return fact, true
}

// refundNotificationDBFact is the persisted delivery state read by the
// notification scenarios. It deliberately excludes credentials, signatures and
// message bodies; scenarios compare the event payload over HTTP separately.
type refundNotificationDBFact struct {
	id, refundID, paymentID, client, orderNo, result, status string
	attemptCount                                             int16
	nextAttemptAt                                            *time.Time
	currentAttemptFinishedAt                                 *time.Time
	currentAttemptConfirmed                                  *bool
	lastFailure                                              *string
	confirmedAt                                              *time.Time
}

const refundNotificationSelectSQL = `
	SELECT id::text, refund_id::text, payment_order_id::text, client_id,
	       refund_order_no, result, status, attempt_count, next_attempt_at,
	       current_attempt_finished_at, current_attempt_confirmed, last_failure,
	       confirmed_at
	FROM refund_notifications
`

func (f refundFixture) readRefundNotification(t *testing.T, refundID string) (refundNotificationDBFact, bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), us1RequestBudget)
	defer cancel()
	var fact refundNotificationDBFact
	err := f.pool.QueryRow(ctx, refundNotificationSelectSQL+` WHERE refund_id = $1`, refundID).Scan(
		&fact.id, &fact.refundID, &fact.paymentID, &fact.client, &fact.orderNo,
		&fact.result, &fact.status, &fact.attemptCount, &fact.nextAttemptAt,
		&fact.currentAttemptFinishedAt, &fact.currentAttemptConfirmed,
		&fact.lastFailure, &fact.confirmedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return refundNotificationDBFact{}, false
	}
	if err != nil {
		t.Fatalf("refund integration: read persisted refund notification failed (%s)", us1SQLState(err))
	}
	return fact, true
}

func (f refundFixture) countRefundNotifications(t *testing.T, refundID string) int {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), us1RequestBudget)
	defer cancel()
	var count int
	if err := f.pool.QueryRow(ctx,
		`SELECT count(*) FROM refund_notifications WHERE refund_id = $1`, refundID,
	).Scan(&count); err != nil {
		t.Fatalf("refund integration: count persisted refund notifications failed (%s)", us1SQLState(err))
	}
	return count
}

func (f refundFixture) countRefundFacts(t *testing.T, paymentID string) (registered, effects int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), us1RequestBudget)
	defer cancel()
	err := f.pool.QueryRow(ctx, `
		SELECT (SELECT count(*) FROM refund_orders WHERE payment_order_id = $1),
		       (SELECT count(*) FROM mock_refund_transactions WHERE payment_order_id = $1 AND result = 'SUCCEEDED')
	`, paymentID).Scan(&registered, &effects)
	if err != nil {
		t.Fatalf("refund integration: count persisted facts failed (%s)", us1SQLState(err))
	}
	return registered, effects
}

func (f refundFixture) countMockRefundFacts(t *testing.T, paymentID string) (total, succeeded int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), us1RequestBudget)
	defer cancel()
	err := f.pool.QueryRow(ctx, `
		SELECT count(*), count(*) FILTER (WHERE result = 'SUCCEEDED')
		FROM mock_refund_transactions WHERE payment_order_id = $1
	`, paymentID).Scan(&total, &succeeded)
	if err != nil {
		t.Fatalf("refund integration: count persisted Mock refund facts failed (%s)", us1SQLState(err))
	}
	return total, succeeded
}

// seedRefundWithMockFact prepares one already-registered UNKNOWN refund and
// its immutable Mock terminal fact without confirming the Hub order. It is a
// database-only precondition for the query verification path; it must not be
// used to claim that a Hub initiated the Mock call.
func (f refundFixture) seedRefundWithMockFact(t *testing.T, client, paymentID, orderNo string, result refund.Result) string {
	t.Helper()
	if result != refund.ResultFailed && result != refund.ResultSucceeded {
		t.Fatal("refund integration: seeded Mock refund result must be terminal")
	}
	ctx, cancel := context.WithTimeout(context.Background(), us1RequestBudget)
	defer cancel()
	tx, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatalf("refund integration: seed refund transaction failed (%s)", us1SQLState(err))
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var amount int64
	var currency string
	if err := tx.QueryRow(ctx, `
		SELECT amount, currency FROM payment_orders
		WHERE id = $1 AND client_id = $2 AND result = 'SUCCEEDED'
	`, paymentID, client).Scan(&amount, &currency); err != nil {
		t.Fatalf("refund integration: seed payment snapshot read failed (%s)", us1SQLState(err))
	}
	refundID := payment.NewUUIDv4()
	if _, err := tx.Exec(ctx, `
		INSERT INTO refund_orders
			(id, client_id, refund_order_no, payment_order_id, amount, currency, result, registered_at, confirmed_at)
		VALUES ($1, $2, $3, $4, $5, $6, 'UNKNOWN', clock_timestamp(), NULL)
	`, refundID, client, orderNo, paymentID, amount, currency); err != nil {
		t.Fatalf("refund integration: seed refund registration failed (%s)", us1SQLState(err))
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO mock_refund_transactions
			(refund_id, payment_order_id, amount, currency, result, decided_at)
		VALUES ($1, $2, $3, $4, $5, clock_timestamp())
	`, refundID, paymentID, amount, currency, string(result)); err != nil {
		t.Fatalf("refund integration: seed Mock refund fact failed (%s)", us1SQLState(err))
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("refund integration: seed refund commit failed (%s)", us1SQLState(err))
	}
	return refundID
}

// seedRefundUnknown prepares one already-registered UNKNOWN refund with no
// Mock terminal fact. It is a database-only precondition for query paths that
// must not treat the absence or presence of a Mock row as a new initiation.
func (f refundFixture) seedRefundUnknown(t *testing.T, client, paymentID, orderNo string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), us1RequestBudget)
	defer cancel()
	tx, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatalf("refund integration: seed unknown refund transaction failed (%s)", us1SQLState(err))
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var amount int64
	var currency string
	if err := tx.QueryRow(ctx, `
		SELECT amount, currency FROM payment_orders
		WHERE id = $1 AND client_id = $2 AND result = 'SUCCEEDED'
	`, paymentID, client).Scan(&amount, &currency); err != nil {
		t.Fatalf("refund integration: seed unknown payment snapshot read failed (%s)", us1SQLState(err))
	}
	refundID := payment.NewUUIDv4()
	if _, err := tx.Exec(ctx, `
		INSERT INTO refund_orders
			(id, client_id, refund_order_no, payment_order_id, amount, currency, result, registered_at, confirmed_at)
		VALUES ($1, $2, $3, $4, $5, $6, 'UNKNOWN', clock_timestamp(), NULL)
	`, refundID, client, orderNo, paymentID, amount, currency); err != nil {
		t.Fatalf("refund integration: seed unknown refund registration failed (%s)", us1SQLState(err))
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("refund integration: seed unknown refund commit failed (%s)", us1SQLState(err))
	}
	return refundID
}

// refundBeginArtifacts gives the two plain Hub processes a test-owned artifact
// root. It deliberately does not enroll this basic test in the US1/US2 report
// schemas; the harness lifecycle and process checks are still reused.
func refundBeginArtifacts(t *testing.T, repoRoot, runID string) *harness.Artifacts {
	t.Helper()
	root, err := os.MkdirTemp(us1IsolatedTempDir(t), "payment-hub-refund-artifacts-")
	if err != nil {
		t.Fatal("refund integration: artifact root creation failed")
	}
	if err := os.Chmod(root, 0o700); err != nil {
		_ = os.RemoveAll(root)
		t.Fatal("refund integration: artifact root permissions failed")
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	artifacts, err := harness.BeginArtifacts(harness.ArtifactConfig{
		Root:       root,
		SourceRoot: repoRoot,
		RunID:      runID,
	})
	if err != nil {
		t.Fatal("refund integration: artifacts begin failed")
	}
	return artifacts
}

// refundStartV3Observer starts the explicit v3 observer used by refund control.
// The caller must Expect each generation before starting the corresponding Hub.
func refundStartV3Observer(t *testing.T, runID, epoch, socket string) *harness.Observer {
	t.Helper()
	return refundStartV3ObserverWithBarrier(t, runID, epoch, socket, us1BarrierBudget)
}

// refundStartV3ObserverWithBarrier is the same private v3 observer with an
// explicit held-barrier timeout. It is only used when a test intentionally
// holds a control point for the real refund budget.
func refundStartV3ObserverWithBarrier(t *testing.T, runID, epoch, socket string, barrierTimeout time.Duration) *harness.Observer {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), us1BarrierBudget)
	defer cancel()
	observer, err := harness.StartObserver(ctx, harness.ObserverConfig{
		Socket:         socket,
		RunID:          runID,
		Epoch:          epoch,
		BarrierTimeout: barrierTimeout,
		Version:        testcontrol.Version3,
	})
	if err != nil || observer == nil {
		t.Fatal("refund v3 observer start failed")
	}
	t.Cleanup(func() { us1CloseObserver(t, observer) })
	return observer
}

// refundStartV3Hub starts one real test-mode Hub with the v3 control opt-in.
// Refund initiation/verification observations are generation-scoped and must
// not be inferred from persisted Mock rows.
func refundStartV3Hub(t *testing.T, artifacts *harness.Artifacts, binary, repoRoot, dsn, client, apiKey, socket, epoch, runID string, generation uint64) (*harness.Process, string) {
	t.Helper()
	addr := us1FreeLoopbackAddr(t)
	env := us2AppEnv(t, dsn, addr, client, apiKey, socket, runID, epoch, generation)
	env = append(env, "PAYMENT_HUB_TEST_CONTROL_VERSION=3")
	process := us1StartApplication(t, artifacts, binary, repoRoot, generation, env, 10*time.Second, 60*time.Second)
	us1WaitReady(t, addr)
	return process, addr
}

func refundSealedCounts(t *testing.T, observer *harness.Observer, runID, epoch string, generation uint64) harness.Counts {
	t.Helper()
	receipt, counts, ok := observer.SealedGeneration(generation)
	if !ok {
		t.Fatalf("refund observer generation %d was not sealed", generation)
	}
	if receipt.RunID != runID || receipt.Epoch != epoch || receipt.Generation != generation {
		t.Fatalf("refund observer generation %d receipt identity mismatch", generation)
	}
	return counts
}

type refundV3HubPair struct {
	fixture    refundFixture
	runID      string
	epochA     string
	epochB     string
	artifactsA *harness.Artifacts
	artifactsB *harness.Artifacts
	observerA  *harness.Observer
	observerB  *harness.Observer
	processA   *harness.Process
	processB   *harness.Process
	addrA      string
	addrB      string
}

// refundStartDualV3Pair starts two real v3 Hubs with the same configured client
// identity. This is the refund HA layout needed for real registration races.
func refundStartDualV3Pair(t *testing.T, repoRoot, runID, binary string) *refundV3HubPair {
	t.Helper()
	return refundStartDualV3PairWithBarrier(t, repoRoot, runID, binary, us1BarrierBudget)
}

// refundStartDualV3PairWithBarrier starts the same pair with an explicit
// observer barrier timeout; the default wrapper uses us1BarrierBudget.
func refundStartDualV3PairWithBarrier(t *testing.T, repoRoot, runID, binary string, barrierTimeout time.Duration) *refundV3HubPair {
	t.Helper()
	fixture := newRefundFixture(t)
	artifactsA := refundBeginArtifacts(t, repoRoot, runID)
	artifactsB := refundBeginArtifacts(t, repoRoot, runID)
	epochA := us1Epoch(t)
	epochB := us1Epoch(t)
	socketA := us1ObserverSocket(t)
	socketB := us1ObserverSocket(t)
	observerA := refundStartV3ObserverWithBarrier(t, runID, epochA, socketA, barrierTimeout)
	observerB := refundStartV3ObserverWithBarrier(t, runID, epochB, socketB, barrierTimeout)
	if err := observerA.Expect(1); err != nil {
		t.Fatal("refund dual Hub observer A generation 1 expect failed")
	}
	if err := observerB.Expect(1); err != nil {
		t.Fatal("refund dual Hub observer B generation 1 expect failed")
	}
	processA, addrA := refundStartV3Hub(t, artifactsA, binary, repoRoot, fixture.dsn, fixture.clientA, us2APIKeyA, socketA, epochA, runID, 1)
	processB, addrB := refundStartV3Hub(t, artifactsB, binary, repoRoot, fixture.dsn, fixture.clientA, us2APIKeyA, socketB, epochB, runID, 1)
	if addrA == addrB {
		t.Fatal("refund dual Hub instances share an HTTP address")
	}
	return &refundV3HubPair{
		fixture:    fixture,
		runID:      runID,
		epochA:     epochA,
		epochB:     epochB,
		artifactsA: artifactsA,
		artifactsB: artifactsB,
		observerA:  observerA,
		observerB:  observerB,
		processA:   processA,
		processB:   processB,
		addrA:      addrA,
		addrB:      addrB,
	}
}

func (p *refundV3HubPair) stop(t *testing.T) {
	t.Helper()
	us1StopProcess(t, p.processA)
	us1StopProcess(t, p.processB)
}

func (p *refundV3HubPair) closeWithCounts(t *testing.T, countsA, countsB harness.Counts) {
	t.Helper()
	us1CloseObserver(t, p.observerA)
	us1CloseObserver(t, p.observerB)
	refundRequireFinalSnapshot(t, p.observerA, p.runID, p.epochA, countsA, 1)
	refundRequireFinalSnapshot(t, p.observerB, p.runID, p.epochB, countsB, 1)
}

func refundRequireSealedCounts(t *testing.T, observer *harness.Observer, runID, epoch string, generation uint64, want harness.Counts) {
	t.Helper()
	counts := refundSealedCounts(t, observer, runID, epoch, generation)
	if counts != want {
		t.Fatalf("refund observer generation %d counts mismatch: got %+v want %+v", generation, counts, want)
	}
}

func refundRequireFinalSnapshot(t *testing.T, observer *harness.Observer, runID, epoch string, want harness.Counts, wantReceipts int) {
	t.Helper()
	final, ok := observer.FinalSnapshot()
	if !ok || !final.Trusted {
		t.Fatal("refund observer final snapshot is not trusted")
	}
	if final.RunID != runID || final.Epoch != epoch {
		t.Fatal("refund observer final snapshot identity mismatch")
	}
	if final.Counts != want {
		t.Fatalf("refund observer final counts mismatch: got %+v want %+v", final.Counts, want)
	}
	if len(final.Receipts) != wantReceipts {
		t.Fatalf("refund observer final receipt count mismatch: got %d want %d", len(final.Receipts), wantReceipts)
	}
	for index, receipt := range final.Receipts {
		wantGeneration := uint64(index + 1)
		if receipt.RunID != runID || receipt.Epoch != epoch || receipt.Generation != wantGeneration {
			t.Fatalf("refund observer final receipt %d mismatch", index)
		}
	}
}

// refundRequireAllowedResponse accepts a reused refund result from the closed
// allowed set, then runs the normal full contract assertions for that result.
func refundRequireAllowedResponse(t *testing.T, response *http.Response, body []byte, wantStatus int, wantID, wantPaymentID, wantOrderNo string, wantAmount int64, wantCurrency string, allowed ...refund.Result) refundHTTPRefund {
	t.Helper()
	if response == nil {
		t.Fatal("refund integration: refund response is nil")
	}
	if response.StatusCode != wantStatus {
		t.Fatalf("refund integration: refund response status mismatch: got %d want %d", response.StatusCode, wantStatus)
	}
	envelope := refundParseEnvelope(t, body)
	if envelope.Refund == nil {
		t.Fatal("refund integration: refund response lacks refund object")
	}
	result := refund.Result(envelope.Refund.Result)
	for _, candidate := range allowed {
		if result == candidate {
			return refundRequireResponse(t, response, body, wantStatus, wantID, wantPaymentID, wantOrderNo, wantAmount, wantCurrency, result)
		}
	}
	t.Fatalf("refund integration: refund result %s is outside the allowed set", result)
	return refundHTTPRefund{}
}

// refundRequireBlocked validates the only response shape allowed to disclose
// a same-client blocking refund order and its adjudicated result.
func refundRequireBlocked(t *testing.T, response *http.Response, body []byte, wantStatus int, wantOrderNo string, allowed ...refund.Result) refundHTTPError {
	t.Helper()
	if response == nil {
		t.Fatal("refund integration: blocked response is nil")
	}
	if response.StatusCode != wantStatus {
		t.Fatalf("refund integration: blocked response status mismatch: got %d want %d", response.StatusCode, wantStatus)
	}
	if !strings.HasPrefix(response.Header.Get("Content-Type"), "application/json") {
		t.Fatal("refund integration: blocked response content type mismatch")
	}
	if !strings.Contains(response.Header.Get("Cache-Control"), "no-store") {
		t.Fatal("refund integration: blocked response cache policy mismatch")
	}
	if response.Header.Get("Location") != "" {
		t.Fatal("refund integration: blocked response unexpectedly carried Location")
	}
	envelope := refundParseEnvelope(t, body)
	if envelope.RequestID == "" || payment.ValidateUUIDv4(envelope.RequestID) != nil {
		t.Fatal("refund integration: blocked response request_id mismatch")
	}
	if envelope.Refund != nil || envelope.Error == nil || len(envelope.Issues) != 0 {
		t.Fatal("refund integration: blocked response envelope mismatch")
	}
	if envelope.Error.Code != "REFUND_BLOCKED" || envelope.Error.Message == "" {
		t.Fatal("refund integration: blocked response code or message mismatch")
	}
	if envelope.Error.ExistingRefundOrderNo == nil || *envelope.Error.ExistingRefundOrderNo != wantOrderNo {
		t.Fatal("refund integration: blocked response existing_refund_order_no mismatch")
	}
	if envelope.Error.ExistingRefundResult == nil {
		t.Fatal("refund integration: blocked response lacks existing_refund_result")
	}
	result := refund.Result(*envelope.Error.ExistingRefundResult)
	if result != refund.ResultUnknown && result != refund.ResultSucceeded {
		t.Fatal("refund integration: blocked response existing_refund_result is invalid")
	}
	for _, candidate := range allowed {
		if result == candidate {
			return *envelope.Error
		}
	}
	t.Fatalf("refund integration: blocked result %s is outside the allowed set", result)
	return refundHTTPError{}
}

// refundLockPaymentRow holds one committed payment row under FOR UPDATE from a
// test-owned transaction. Hubs attempting refund registration for that payment
// block before their registration verdict, giving a real overlap barrier that
// needs no fixed sleep.
func refundLockPaymentRow(t *testing.T, pool *pgxpool.Pool, paymentID string) (func(), int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*us1RequestBudget)
	tx, err := pool.Begin(ctx)
	if err != nil {
		cancel()
		t.Fatalf("refund payment lock transaction failed (%s)", us1SQLState(err))
	}
	var blockerPID int
	if err := tx.QueryRow(ctx, "SELECT pg_backend_pid()").Scan(&blockerPID); err != nil {
		us2RequireRollback(t, tx.Rollback(ctx), "refund payment lock pid")
		cancel()
		t.Fatalf("refund payment lock blocker pid failed (%s)", us1SQLState(err))
	}
	var lockedID string
	if err := tx.QueryRow(ctx, `
		SELECT id::text FROM payment_orders WHERE id = $1 FOR UPDATE
	`, paymentID).Scan(&lockedID); err != nil {
		us2RequireRollback(t, tx.Rollback(ctx), "refund payment lock setup")
		cancel()
		t.Fatalf("refund payment lock failed (%s)", us1SQLState(err))
	}
	if lockedID != paymentID {
		us2RequireRollback(t, tx.Rollback(ctx), "refund payment lock identity")
		cancel()
		t.Fatal("refund payment lock selected a different payment")
	}
	var once sync.Once
	release := func() {
		once.Do(func() {
			rollbackCtx, rollbackCancel := context.WithTimeout(context.Background(), us1CleanupBudget)
			defer rollbackCancel()
			us2RequireRollback(t, tx.Rollback(rollbackCtx), "refund payment lock")
			cancel()
		})
	}
	t.Cleanup(release)
	return release, blockerPID
}

// refundWaitBlockingChain counts distinct waiter PIDs in the current test
// database whose immediate or recursive blocking chain terminates at
// blockerPID. us2WaitLockWaiters only counts waiters whose direct blocker is
// blockerPID and whose wait is a transactionid lock. That is insufficient for
// two requests waiting on the same payment row: PostgreSQL may queue the
// second waiter behind the first waiter's tuple lock, so the second waiter's
// direct blocker is the first waiter, not the original transaction holder.
//
// The recursive walk starts at the current blocker PID, stays in the current
// database, excludes this polling backend and the blocker itself, and carries a
// visited path to avoid cycles. It never falls back to accepting fewer than the
// requested independent PIDs and uses runtime.Gosched rather than a fixed
// sleep.
func refundWaitBlockingChain(t *testing.T, pool *pgxpool.Pool, want, blockerPID int) (int, int, time.Duration) {
	t.Helper()
	if blockerPID <= 1 {
		t.Fatalf("refund blocking-chain blocker pid is invalid: %d", blockerPID)
	}
	start := time.Now()
	deadline := start.Add(us1BarrierBudget)
	for {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		var count, maxDepth int
		err := pool.QueryRow(ctx, `
			WITH RECURSIVE blocked(pid, depth, path) AS (
				SELECT a.pid, 1, ARRAY[a.pid]::int[]
				FROM pg_stat_activity a
				WHERE a.datname = current_database()
				  AND a.pid <> pg_backend_pid()
				  AND a.pid <> $1
				  AND $1 = ANY(pg_blocking_pids(a.pid))
				UNION ALL
				SELECT child.pid, blocked.depth + 1, blocked.path || child.pid
				FROM blocked
				JOIN pg_stat_activity child
				  ON child.datname = current_database()
				WHERE child.pid <> pg_backend_pid()
				  AND child.pid <> $1
				  AND blocked.pid = ANY(pg_blocking_pids(child.pid))
				  AND NOT child.pid = ANY(blocked.path)
				  AND blocked.depth < 16
			)
			SELECT count(DISTINCT pid), COALESCE(max(depth), 0)
			FROM blocked
		`, blockerPID).Scan(&count, &maxDepth)
		cancel()
		if err != nil {
			t.Fatalf("refund blocking-chain poll failed (%s)", us1SQLState(err))
		}
		switch {
		case count == want:
			return count, maxDepth, time.Since(start)
		case count > want:
			t.Fatalf("refund blocking-chain count = %d, want exactly %d independent waiters", count, want)
		case time.Now().After(deadline):
			t.Fatalf("refund blocking-chain poll timed out: got %d want %d independent waiters", count, want)
		}
		runtime.Gosched()
	}
}

// refundBeginUncommittedCandidate inserts one uncommitted refund binding for
// the same (client_id, refund_order_no). Concurrent registrations cannot see
// it under READ COMMITTED, but their inserts block on its unique-index entry.
// Rolling it back releases both waiters to a real conflict race.
func refundBeginUncommittedCandidate(t *testing.T, pool *pgxpool.Pool, client, orderNo, paymentID string) (func(), int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*us1RequestBudget)
	tx, err := pool.Begin(ctx)
	if err != nil {
		cancel()
		t.Fatalf("refund candidate transaction failed (%s)", us1SQLState(err))
	}
	var blockerPID int
	if err := tx.QueryRow(ctx, "SELECT pg_backend_pid()").Scan(&blockerPID); err != nil {
		us2RequireRollback(t, tx.Rollback(ctx), "refund candidate pid")
		cancel()
		t.Fatalf("refund candidate blocker pid failed (%s)", us1SQLState(err))
	}
	candidateID := payment.NewUUIDv4()
	tag, err := tx.Exec(ctx, `
		INSERT INTO refund_orders
			(id, client_id, refund_order_no, payment_order_id, amount, currency, result, registered_at, confirmed_at)
		SELECT $1, $2, $3, id, amount, currency, 'UNKNOWN', clock_timestamp(), NULL
		FROM payment_orders
		WHERE id = $4 AND client_id = $2 AND result = 'SUCCEEDED'
	`, candidateID, client, orderNo, paymentID)
	if err != nil {
		us2RequireRollback(t, tx.Rollback(ctx), "refund candidate insert")
		cancel()
		t.Fatalf("refund candidate insert failed (%s)", us1SQLState(err))
	}
	if tag.RowsAffected() != 1 {
		us2RequireRollback(t, tx.Rollback(ctx), "refund candidate row")
		cancel()
		t.Fatal("refund candidate insert did not select the expected payment")
	}
	var once sync.Once
	release := func() {
		once.Do(func() {
			rollbackCtx, rollbackCancel := context.WithTimeout(context.Background(), us1CleanupBudget)
			defer rollbackCancel()
			us2RequireRollback(t, tx.Rollback(rollbackCtx), "refund candidate")
			cancel()
		})
	}
	t.Cleanup(release)
	return release, blockerPID
}

func refundUniqueOrderNo(t *testing.T, prefix string) string {
	t.Helper()
	value := prefix + strings.ReplaceAll(payment.NewUUIDv4(), "-", "")
	if err := refund.ValidateRefundOrderNo(value); err != nil {
		t.Fatal("refund integration: refund order number fixture is invalid")
	}
	return value
}

type refundHTTPEnvelope struct {
	RequestID string            `json:"request_id"`
	Refund    *refundHTTPRefund `json:"refund"`
	Error     *refundHTTPError  `json:"error"`
	Issues    []us1Issue        `json:"issues"`
}

type refundHTTPRefund struct {
	RefundID      string  `json:"refund_id"`
	PaymentID     string  `json:"payment_id"`
	RefundOrderNo string  `json:"refund_order_no"`
	Amount        int64   `json:"amount"`
	Currency      string  `json:"currency"`
	Result        string  `json:"result"`
	RegisteredAt  string  `json:"registered_at"`
	ConfirmedAt   *string `json:"confirmed_at"`
}

type refundHTTPError struct {
	Code                  string  `json:"code"`
	Message               string  `json:"message"`
	ExistingRefundOrderNo *string `json:"existing_refund_order_no"`
	ExistingRefundResult  *string `json:"existing_refund_result"`
}

func refundPost(ctx context.Context, addr, apiKey, paymentID, orderNo string) (*http.Response, []byte, error) {
	payload, err := json.Marshal(struct {
		PaymentID     string `json:"payment_id"`
		RefundOrderNo string `json:"refund_order_no"`
	}{
		PaymentID:     paymentID,
		RefundOrderNo: orderNo,
	})
	if err != nil {
		return nil, nil, err
	}
	return refundPostRaw(ctx, addr, apiKey, payload)
}

func refundPostRaw(ctx context.Context, addr, apiKey string, payload []byte) (*http.Response, []byte, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+addr+"/api/v1/refunds", bytes.NewReader(payload))
	if err != nil {
		return nil, nil, err
	}
	request.Header.Set("Content-Type", "application/json")
	if apiKey != "" {
		request.Header.Set("Authorization", "Bearer "+apiKey)
	}
	return us1Do(request)
}

func refundGet(ctx context.Context, addr, apiKey, orderNo string) (*http.Response, []byte, error) {
	target := "http://" + addr + "/api/v1/refunds/by-order-no/" + url.PathEscape(orderNo)
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil, nil, err
	}
	if apiKey != "" {
		request.Header.Set("Authorization", "Bearer "+apiKey)
	}
	return us1Do(request)
}

func refundRequestContext() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), us1RequestBudget)
}

func refundParseEnvelope(t *testing.T, body []byte) refundHTTPEnvelope {
	t.Helper()
	var envelope refundHTTPEnvelope
	if err := json.Unmarshal(body, &envelope); err != nil {
		t.Fatal("refund integration: response JSON parse failed")
	}
	return envelope
}

func refundRequireResponse(t *testing.T, response *http.Response, body []byte, wantStatus int, wantID, wantPaymentID, wantOrderNo string, wantAmount int64, wantCurrency string, wantResult refund.Result) refundHTTPRefund {
	t.Helper()
	if response == nil {
		t.Fatal("refund integration: refund response is nil")
	}
	if response.StatusCode != wantStatus {
		t.Fatalf("refund integration: refund response status mismatch: got %d want %d", response.StatusCode, wantStatus)
	}
	if !strings.HasPrefix(response.Header.Get("Content-Type"), "application/json") {
		t.Fatal("refund integration: refund response content type mismatch")
	}
	if !strings.Contains(response.Header.Get("Cache-Control"), "no-store") {
		t.Fatal("refund integration: refund response cache policy mismatch")
	}
	envelope := refundParseEnvelope(t, body)
	if envelope.RequestID == "" {
		t.Fatal("refund integration: refund response lacks request_id")
	}
	if err := payment.ValidateUUIDv4(envelope.RequestID); err != nil {
		t.Fatal("refund integration: refund response request_id is not UUIDv4")
	}
	if envelope.Refund == nil || envelope.Error != nil {
		t.Fatal("refund integration: refund response envelope mismatch")
	}
	if len(envelope.Issues) != 0 {
		t.Fatal("refund integration: basic refund response unexpectedly carried issues")
	}
	got := *envelope.Refund
	if err := payment.ValidateUUIDv4(got.RefundID); err != nil {
		t.Fatal("refund integration: refund_id is not UUIDv4")
	}
	if err := payment.ValidateUUIDv4(got.PaymentID); err != nil {
		t.Fatal("refund integration: refund payment_id is not UUIDv4")
	}
	if wantID != "" && got.RefundID != wantID {
		t.Fatal("refund integration: refund_id mismatch")
	}
	if got.PaymentID != wantPaymentID || got.RefundOrderNo != wantOrderNo {
		t.Fatal("refund integration: refund identity mismatch")
	}
	if got.Amount != wantAmount || got.Currency != wantCurrency {
		t.Fatal("refund integration: refund amount or currency mismatch")
	}
	if got.Result != string(wantResult) {
		t.Fatalf("refund integration: refund result mismatch: got %s want %s", got.Result, wantResult)
	}
	us1RequireRFC3339Z(t, got.RegisteredAt)
	switch refund.Result(got.Result) {
	case refund.ResultUnknown:
		if got.ConfirmedAt != nil {
			t.Fatal("refund integration: unknown refund unexpectedly carried confirmed_at")
		}
	case refund.ResultSucceeded, refund.ResultFailed:
		if got.ConfirmedAt == nil {
			t.Fatal("refund integration: confirmed refund lacks confirmed_at")
		}
		us1RequireRFC3339Z(t, *got.ConfirmedAt)
	default:
		t.Fatal("refund integration: refund result is not a contract value")
	}
	if wantStatus == http.StatusCreated {
		wantLocation := "/api/v1/refunds/by-order-no/" + url.PathEscape(wantOrderNo)
		if response.Header.Get("Location") != wantLocation {
			t.Fatal("refund integration: created refund Location mismatch")
		}
	} else if response.Header.Get("Location") != "" {
		t.Fatal("refund integration: non-created refund response unexpectedly carried Location")
	}
	return got
}

func refundRequireError(t *testing.T, response *http.Response, body []byte, wantStatus int, wantCode string) (string, refundHTTPError) {
	t.Helper()
	if response == nil {
		t.Fatal("refund integration: refund error response is nil")
	}
	if response.StatusCode != wantStatus {
		t.Fatalf("refund integration: refund error status mismatch: got %d want %d", response.StatusCode, wantStatus)
	}
	if !strings.HasPrefix(response.Header.Get("Content-Type"), "application/json") {
		t.Fatal("refund integration: refund error content type mismatch")
	}
	if !strings.Contains(response.Header.Get("Cache-Control"), "no-store") {
		t.Fatal("refund integration: refund error cache policy mismatch")
	}
	if response.Header.Get("Location") != "" {
		t.Fatal("refund integration: refund error unexpectedly carried Location")
	}
	envelope := refundParseEnvelope(t, body)
	if envelope.RequestID == "" {
		t.Fatal("refund integration: refund error response lacks request_id")
	}
	if err := payment.ValidateUUIDv4(envelope.RequestID); err != nil {
		t.Fatal("refund integration: refund error response request_id is not UUIDv4")
	}
	if envelope.Refund != nil || envelope.Error == nil {
		t.Fatal("refund integration: refund error envelope mismatch")
	}
	if len(envelope.Issues) != 0 {
		t.Fatal("refund integration: refund error unexpectedly carried issues")
	}
	if envelope.Error.Code != wantCode || envelope.Error.Message == "" {
		t.Fatalf("refund integration: refund error mismatch: got %s want %s", envelope.Error.Code, wantCode)
	}
	if envelope.Error.ExistingRefundOrderNo != nil || envelope.Error.ExistingRefundResult != nil {
		t.Fatal("refund integration: refund error unexpectedly carried blocking details")
	}
	return envelope.RequestID, *envelope.Error
}

func refundRequireSame(t *testing.T, got, want refundHTTPRefund) {
	t.Helper()
	if got.RefundID != want.RefundID ||
		got.PaymentID != want.PaymentID ||
		got.RefundOrderNo != want.RefundOrderNo ||
		got.Amount != want.Amount ||
		got.Currency != want.Currency ||
		got.Result != want.Result ||
		got.RegisteredAt != want.RegisteredAt {
		t.Fatal("refund integration: refund identity or result changed")
	}
	switch {
	case got.ConfirmedAt == nil && want.ConfirmedAt == nil:
	case got.ConfirmedAt != nil && want.ConfirmedAt != nil && *got.ConfirmedAt == *want.ConfirmedAt:
	default:
		t.Fatal("refund integration: refund confirmed_at changed")
	}
}

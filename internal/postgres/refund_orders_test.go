//go:build integration

package postgres_test

// Focused real-PostgreSQL contract for the refund registration repository.
// These tests are written before the implementation. They use only the
// launcher-provided refund database and restricted runtime role, and they
// leave committed facts for the launcher-owned database to remove. No table
// truncation, transaction rollback wrapper, or management connection is used
// to decide a result.

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"payment-hub/internal/payment"
	"payment-hub/internal/postgres"
	"payment-hub/internal/refund"
	"payment-hub/tests/harness"
)

var (
	_ postgres.DB = (*refundStoreFaultDB)(nil)
	_ postgres.DB = (*refundStoreGateDB)(nil)
	_ pgx.Tx      = (*refundStoreFaultTx)(nil)
	_ pgx.Tx      = (*refundStoreGateTx)(nil)
)

var (
	errRefundStoreCommitUnknown  = errors.New("refund store test: commit reply unknown")
	errRefundStoreCommitRollback = errors.New("refund store test: commit rollback")
	errRefundStoreRollbackFault  = errors.New("refund store test: rollback cleanup fault")
)

func refundStoreNewInput(clientID, orderNo string, paymentID payment.PaymentOrderID) refund.RegisterRefundInput {
	return refund.RegisterRefundInput{
		ID:             refund.RefundOrderID(payment.NewUUIDv4()),
		ClientID:       clientID,
		RefundOrderNo:  orderNo,
		PaymentOrderID: paymentID,
	}
}

type refundStoreRegisterOutcome struct {
	decision refund.RegistrationDecision
	err      error
}

func refundStoreScanRow(row pgx.Row) (refund.RefundOrder, error) {
	var order refund.RefundOrder
	var (
		idText        string
		paymentIDText string
		resultText    string
		confirmedAt   *time.Time
	)
	if err := row.Scan(
		&idText,
		&order.ClientID,
		&order.RefundOrderNo,
		&paymentIDText,
		&order.Amount,
		&order.Currency,
		&resultText,
		&order.RegisteredAt,
		&confirmedAt,
	); err != nil {
		return refund.RefundOrder{}, err
	}
	order.ID = refund.RefundOrderID(idText)
	order.PaymentOrderID = payment.PaymentOrderID(paymentIDText)
	order.Result = refund.Result(resultText)
	order.RegisteredAt = order.RegisteredAt.UTC()
	if confirmedAt != nil {
		at := confirmedAt.UTC()
		order.ConfirmedAt = &at
	}
	if err := refund.ValidateRefundOrder(order); err != nil {
		return refund.RefundOrder{}, err
	}
	return order, nil
}

func refundStoreReadRefund(t *testing.T, pool *pgxpool.Pool, clientID, orderNo string) (refund.RefundOrder, bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	order, err := refundStoreScanRow(pool.QueryRow(ctx, `
		SELECT id::text, client_id, refund_order_no, payment_order_id::text,
		       amount, currency, result, registered_at, confirmed_at
		FROM refund_orders
		WHERE client_id = $1 AND refund_order_no = $2
	`, clientID, orderNo))
	if errors.Is(err, pgx.ErrNoRows) {
		return refund.RefundOrder{}, false
	}
	if err != nil {
		t.Fatalf("refund store read failed (SQLSTATE %s)", refundTestSQLState(err))
	}
	return order, true
}

func refundStoreReadRefundByID(t *testing.T, pool *pgxpool.Pool, id refund.RefundOrderID) (refund.RefundOrder, bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	order, err := refundStoreScanRow(pool.QueryRow(ctx, `
		SELECT id::text, client_id, refund_order_no, payment_order_id::text,
		       amount, currency, result, registered_at, confirmed_at
		FROM refund_orders
		WHERE id = $1
	`, string(id)))
	if errors.Is(err, pgx.ErrNoRows) {
		return refund.RefundOrder{}, false
	}
	if err != nil {
		t.Fatalf("refund store read by id failed (SQLSTATE %s)", refundTestSQLState(err))
	}
	return order, true
}

func refundStoreSeedUnknown(t *testing.T, pool *pgxpool.Pool, id refund.RefundOrderID, clientID, orderNo string, paymentID payment.PaymentOrderID, amount int64) refund.RefundOrder {
	t.Helper()
	refundTestMustExec(t, pool, "seed refund order", `
		INSERT INTO refund_orders
			(id, client_id, refund_order_no, payment_order_id, amount, currency, result, registered_at, confirmed_at)
		VALUES ($1, $2, $3, $4, $5, 'CNY', 'UNKNOWN', $6, NULL)
	`, string(id), clientID, orderNo, string(paymentID), amount, time.Now().UTC())
	order, found := refundStoreReadRefund(t, pool, clientID, orderNo)
	if !found || order.ID != id {
		t.Fatal("refund store test: seeded refund is not readable")
	}
	return order
}

func refundStoreSeedMock(t *testing.T, pool *pgxpool.Pool, order refund.RefundOrder, result refund.Result) {
	t.Helper()
	if result != refund.ResultSucceeded && result != refund.ResultFailed {
		t.Fatalf("refund store test: invalid seeded mock result")
	}
	refundTestMustExec(t, pool, "seed mock refund fact", `
		INSERT INTO mock_refund_transactions
			(refund_id, payment_order_id, amount, currency, result, decided_at)
		VALUES ($1, $2, $3, $4, $5, $6)
	`, string(order.ID), string(order.PaymentOrderID), order.Amount, order.Currency, string(result), time.Now().UTC())
}

func refundStoreCountByOrderNo(t *testing.T, pool *pgxpool.Pool, clientID, orderNo string) int {
	t.Helper()
	var count int
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := pool.QueryRow(ctx, `
		SELECT count(*) FROM refund_orders
		WHERE client_id = $1 AND refund_order_no = $2
	`, clientID, orderNo).Scan(&count); err != nil {
		t.Fatalf("refund store count failed (SQLSTATE %s)", refundTestSQLState(err))
	}
	return count
}

func refundStoreCountByPayment(t *testing.T, pool *pgxpool.Pool, paymentID payment.PaymentOrderID) int {
	t.Helper()
	var count int
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := pool.QueryRow(ctx, `
		SELECT count(*) FROM refund_orders WHERE payment_order_id = $1
	`, string(paymentID)).Scan(&count); err != nil {
		t.Fatalf("refund store payment count failed (SQLSTATE %s)", refundTestSQLState(err))
	}
	return count
}

func refundStoreRequireSafeError(t *testing.T, err error, label string) {
	t.Helper()
	if err == nil {
		t.Fatalf("%s: expected an error", label)
	}
	message := strings.ToLower(err.Error())
	for _, forbidden := range []string{
		"sqlstate", "pgconn", "pgx", "duplicate key", "constraint",
		"dsn", "password", "refund_orders", "mock_refund_transactions",
	} {
		if strings.Contains(message, forbidden) {
			t.Fatalf("%s: error leaked storage details", label)
		}
	}
}

func TestRefundStoreRegisterAndLookup(t *testing.T) {
	observer := harness.OpenRefundPostgresPool(t)
	writer := harness.OpenRefundPostgresPool(t)

	clientA := refundTestNewClientID()
	clientB := refundTestNewClientID()
	paymentA := refundTestNewPayment(t, observer, clientA, 4321, payment.ResultSucceeded)
	paymentB := refundTestNewPayment(t, observer, clientB, 999, payment.ResultSucceeded)
	orderNo := refundTestNewOrderNo()
	store := postgres.NewRefundStore(writer)
	ctx := refundTestContext(t)

	input := refundStoreNewInput(clientA, orderNo, paymentA)
	decision, err := store.RegisterRefund(ctx, input)
	if err != nil {
		t.Fatalf("new registration failed: %s", refundTestSQLState(err))
	}
	if decision.Outcome != refund.RegistrationCreated || !decision.GrantsMockInitiation() {
		t.Fatalf("new registration outcome = %s, want CREATED with initiation", decision.Outcome)
	}
	if decision.Order == nil {
		t.Fatal("new registration returned no refund order")
	}
	created := *decision.Order
	if created.ID != input.ID || created.ClientID != clientA ||
		created.RefundOrderNo != orderNo || created.PaymentOrderID != paymentA {
		t.Fatal("new registration changed the refund identity")
	}
	if created.Amount != 4321 || created.Currency != "CNY" {
		t.Fatal("new registration did not copy the locked payment snapshot")
	}
	if created.Result != refund.ResultUnknown || created.ConfirmedAt != nil {
		t.Fatal("new registration did not start as explicit UNKNOWN")
	}
	if created.RegisteredAt.IsZero() || created.RegisteredAt.Location() != time.UTC {
		t.Fatal("new registration did not record a UTC registration time")
	}

	row, found := refundStoreReadRefund(t, observer, clientA, orderNo)
	if !found {
		t.Fatal("committed refund is not visible through the independent pool")
	}
	if row.ID != created.ID || row.PaymentOrderID != paymentA || row.Amount != 4321 ||
		row.Currency != "CNY" || row.Result != refund.ResultUnknown || row.ConfirmedAt != nil {
		t.Fatal("committed refund differs from the returned registration")
	}
	if !row.RegisteredAt.Equal(created.RegisteredAt) {
		t.Fatal("committed refund changed the registration time")
	}

	lookedUp, found, err := store.LookupRefund(ctx, refund.QueryInput{ClientID: clientA, RefundOrderNo: orderNo})
	if err != nil || !found {
		t.Fatalf("lookup of own refund failed: found=%t err=%v", found, err)
	}
	if lookedUp.ID != created.ID || lookedUp.Amount != created.Amount ||
		lookedUp.Currency != created.Currency || lookedUp.Result != refund.ResultUnknown {
		t.Fatal("lookup returned different committed facts")
	}

	if _, found, err := store.LookupRefund(ctx, refund.QueryInput{ClientID: clientB, RefundOrderNo: orderNo}); err != nil || found {
		t.Fatalf("cross-client lookup exposed another client's refund: found=%t err=%v", found, err)
	}

	retry := input
	retry.ID = refund.RefundOrderID(payment.NewUUIDv4())
	reused, err := store.RegisterRefund(ctx, retry)
	if err != nil {
		t.Fatalf("same-order retry failed: %s", refundTestSQLState(err))
	}
	if reused.Outcome != refund.RegistrationReused || reused.Order == nil {
		t.Fatalf("same-order retry outcome = %s, want REUSED with order", reused.Outcome)
	}
	if reused.Order.ID != created.ID || reused.Order.Amount != 4321 {
		t.Fatal("same-order retry did not return the original refund")
	}
	if reused.GrantsMockInitiation() {
		t.Fatal("same-order retry granted a new Mock initiation right")
	}
	if got := refundStoreCountByOrderNo(t, observer, clientA, orderNo); got != 1 {
		t.Fatalf("same-order retry produced %d rows, want 1", got)
	}

	otherPayment := refundTestNewPayment(t, observer, clientA, 777, payment.ResultSucceeded)
	conflictInput := refundStoreNewInput(clientA, orderNo, otherPayment)
	conflict, err := store.RegisterRefund(ctx, conflictInput)
	if err != nil {
		t.Fatalf("same-order different-payment registration returned an error: %s", refundTestSQLState(err))
	}
	if conflict.Outcome != refund.RegistrationOrderNoConflict || conflict.Order != nil || conflict.Blocking != nil {
		t.Fatalf("same-order different-payment outcome = %s, want ORDER_NO_CONFLICT without facts", conflict.Outcome)
	}
	if conflict.GrantsMockInitiation() {
		t.Fatal("order-number conflict granted a Mock initiation right")
	}
	if got := refundStoreCountByPayment(t, observer, otherPayment); got != 0 {
		t.Fatalf("order-number conflict registered %d refunds for the other payment", got)
	}

	otherClient, err := store.RegisterRefund(ctx, refundStoreNewInput(clientB, orderNo, paymentB))
	if err != nil {
		t.Fatalf("different-client same-order registration failed: %s", refundTestSQLState(err))
	}
	if otherClient.Outcome != refund.RegistrationCreated || otherClient.Order == nil || otherClient.Order.ID == created.ID {
		t.Fatal("different-client same-order registration did not create an independent refund")
	}
}

func TestRefundStoreRegisterRejections(t *testing.T) {
	observer := harness.OpenRefundPostgresPool(t)
	writer := harness.OpenRefundPostgresPool(t)
	store := postgres.NewRefundStore(writer)
	ctx := refundTestContext(t)

	t.Run("absent or other-client payment is not found and does not occupy the number", func(t *testing.T) {
		clientA := refundTestNewClientID()
		clientB := refundTestNewClientID()
		orderNo := refundTestNewOrderNo()
		paymentB := refundTestNewPayment(t, observer, clientB, 1000, payment.ResultSucceeded)

		for _, paymentID := range []payment.PaymentOrderID{
			payment.PaymentOrderID(payment.NewUUIDv4()),
			paymentB,
		} {
			decision, err := store.RegisterRefund(ctx, refundStoreNewInput(clientA, orderNo, paymentID))
			if err != nil {
				t.Fatalf("absent/foreign payment returned an error: %s", refundTestSQLState(err))
			}
			if decision.Outcome != refund.RegistrationPaymentNotFound || decision.Order != nil || decision.Blocking != nil {
				t.Fatalf("absent/foreign payment outcome = %s, want PAYMENT_NOT_FOUND", decision.Outcome)
			}
			if decision.GrantsMockInitiation() {
				t.Fatal("payment-not-found granted a Mock initiation right")
			}
		}
		if got := refundStoreCountByOrderNo(t, observer, clientA, orderNo); got != 0 {
			t.Fatalf("payment-not-found occupied the refund number (%d rows)", got)
		}

		ownPayment := refundTestNewPayment(t, observer, clientA, 1000, payment.ResultSucceeded)
		decision, err := store.RegisterRefund(ctx, refundStoreNewInput(clientA, orderNo, ownPayment))
		if err != nil || decision.Outcome != refund.RegistrationCreated {
			t.Fatalf("reusing an unoccupied refund number failed: outcome=%s err=%v", decision.Outcome, err)
		}
	})

	t.Run("non-succeeded payment is not refundable", func(t *testing.T) {
		client := refundTestNewClientID()
		unknownPayment := refundTestNewPayment(t, observer, client, 1000, payment.ResultUnknown)
		failedPayment := refundTestNewPayment(t, observer, client, 1000, payment.ResultFailed)
		for _, paymentID := range []payment.PaymentOrderID{unknownPayment, failedPayment} {
			orderNo := refundTestNewOrderNo()
			decision, err := store.RegisterRefund(ctx, refundStoreNewInput(client, orderNo, paymentID))
			if err != nil {
				t.Fatalf("non-succeeded payment returned an error: %s", refundTestSQLState(err))
			}
			if decision.Outcome != refund.RegistrationPaymentNotRefundable || decision.Order != nil || decision.Blocking != nil {
				t.Fatalf("non-succeeded payment outcome = %s, want PAYMENT_NOT_REFUNDABLE", decision.Outcome)
			}
			if got := refundStoreCountByOrderNo(t, observer, client, orderNo); got != 0 {
				t.Fatalf("non-succeeded payment occupied the refund number")
			}
		}
	})

	t.Run("existing binding is adjudicated before the newly supplied payment", func(t *testing.T) {
		clientA := refundTestNewClientID()
		clientB := refundTestNewClientID()
		orderNo := refundTestNewOrderNo()
		paymentA := refundTestNewPayment(t, observer, clientA, 1200, payment.ResultSucceeded)
		paymentB := refundTestNewPayment(t, observer, clientB, 1200, payment.ResultSucceeded)

		created, err := store.RegisterRefund(ctx, refundStoreNewInput(clientA, orderNo, paymentA))
		if err != nil || created.Outcome != refund.RegistrationCreated {
			t.Fatalf("setup registration failed: outcome=%s err=%v", created.Outcome, err)
		}

		for _, target := range []payment.PaymentOrderID{
			payment.PaymentOrderID(payment.NewUUIDv4()),
			paymentB,
		} {
			decision, err := store.RegisterRefund(ctx, refundStoreNewInput(clientA, orderNo, target))
			if err != nil {
				t.Fatalf("bound-order conflict returned an error: %s", refundTestSQLState(err))
			}
			if decision.Outcome != refund.RegistrationOrderNoConflict || decision.Order != nil || decision.Blocking != nil {
				t.Fatalf("bound-order conflict outcome = %s, want ORDER_NO_CONFLICT", decision.Outcome)
			}
		}
		if got := refundStoreCountByOrderNo(t, observer, clientA, orderNo); got != 1 {
			t.Fatalf("bound-order conflict produced %d rows, want 1", got)
		}
	})

	t.Run("active UNKNOWN blocks a new number until a committed FAILED result", func(t *testing.T) {
		client := refundTestNewClientID()
		paymentID := refundTestNewPayment(t, observer, client, 1500, payment.ResultSucceeded)
		first := refundStoreNewInput(client, refundTestNewOrderNo(), paymentID)

		created, err := store.RegisterRefund(ctx, first)
		if err != nil || created.Outcome != refund.RegistrationCreated {
			t.Fatalf("setup registration failed: outcome=%s err=%v", created.Outcome, err)
		}

		blockedNumber := refundTestNewOrderNo()
		blockedInput := refundStoreNewInput(client, blockedNumber, paymentID)
		blocked, err := store.RegisterRefund(ctx, blockedInput)
		if err != nil {
			t.Fatalf("active-refund block returned an error: %s", refundTestSQLState(err))
		}
		if blocked.Outcome != refund.RegistrationBlocked || blocked.Order != nil || blocked.Blocking == nil {
			t.Fatalf("active-refund outcome = %s, want BLOCKED with one blocking fact", blocked.Outcome)
		}
		if blocked.Blocking.RefundOrderNo != first.RefundOrderNo || blocked.Blocking.Result != refund.ResultUnknown {
			t.Fatal("active-refund block returned facts from a different adjudication")
		}
		if got := refundStoreCountByOrderNo(t, observer, client, blockedNumber); got != 0 {
			t.Fatalf("blocked refund occupied the new number (%d rows)", got)
		}

		refundStoreSeedMock(t, observer, *created.Order, refund.ResultFailed)
		saved, err := store.ConfirmRefund(ctx, *created.Order, refund.ResultFailed)
		if err != nil || saved.Result != refund.ResultFailed {
			t.Fatalf("failed confirmation did not persist: result=%s err=%v", saved.Result, err)
		}

		unblocked, err := store.RegisterRefund(ctx, blockedInput)
		if err != nil {
			t.Fatalf("new registration after committed FAILED failed: %s", refundTestSQLState(err))
		}
		if unblocked.Outcome != refund.RegistrationCreated || unblocked.Order == nil ||
			unblocked.Order.RefundOrderNo != blockedNumber {
			t.Fatalf("new registration after committed FAILED outcome = %s, want CREATED", unblocked.Outcome)
		}

		nextNumber := refundTestNewOrderNo()
		againBlocked, err := store.RegisterRefund(ctx, refundStoreNewInput(client, nextNumber, paymentID))
		if err != nil {
			t.Fatalf("second active-refund block returned an error: %s", refundTestSQLState(err))
		}
		if againBlocked.Outcome != refund.RegistrationBlocked || againBlocked.Blocking == nil ||
			againBlocked.Blocking.RefundOrderNo != blockedNumber || againBlocked.Blocking.Result != refund.ResultUnknown {
			t.Fatal("second active refund did not block with its own facts")
		}
	})
}

func TestRefundStoreMissingPaymentRechecksVisibleBinding(t *testing.T) {
	observer := harness.OpenRefundPostgresPool(t)
	writer := harness.OpenRefundPostgresPool(t)
	client := refundTestNewClientID()
	orderNo := refundTestNewOrderNo()
	ownPayment := refundTestNewPayment(t, observer, client, 1450, payment.ResultSucceeded)
	missingPayment := payment.PaymentOrderID(payment.NewUUIDv4())

	gated := &refundStorePhaseDB{
		pool:            writer,
		gatePaymentLock: true,
		lockEntered:     make(chan struct{}),
		releaseLock:     make(chan struct{}),
		rollbackFault:   true,
	}
	loser := make(chan refundStoreRegisterOutcome, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		decision, err := postgres.NewRefundStore(gated).RegisterRefund(
			ctx, refundStoreNewInput(client, orderNo, missingPayment),
		)
		loser <- refundStoreRegisterOutcome{decision: decision, err: err}
	}()

	select {
	case <-gated.lockEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("gated registration never reached the payment-lock statement")
	}

	ctx := refundTestContext(t)
	winner, err := postgres.NewRefundStore(writer).RegisterRefund(
		ctx, refundStoreNewInput(client, orderNo, ownPayment),
	)
	if err != nil || winner.Outcome != refund.RegistrationCreated {
		t.Fatalf("binding winner registration failed: outcome=%s err=%v", winner.Outcome, err)
	}
	close(gated.releaseLock)

	select {
	case got := <-loser:
		if got.err != nil {
			t.Fatalf("missing-payment registration returned an error: %s", refundTestSQLState(got.err))
		}
		if got.decision.Outcome != refund.RegistrationOrderNoConflict {
			t.Fatalf("missing-payment decision = %s, want ORDER_NO_CONFLICT from the visible binding", got.decision.Outcome)
		}
		if got.decision.Order != nil || got.decision.Blocking != nil || got.decision.GrantsMockInitiation() {
			t.Fatal("missing-payment conflict carried facts or initiation")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("missing-payment registration did not classify the visible binding")
	}
	if gated.rollbackFaults.Load() == 0 {
		t.Fatal("rollback cleanup fault was not injected")
	}

	if got := refundStoreCountByOrderNo(t, observer, client, orderNo); got != 1 {
		t.Fatalf("visible binding produced %d rows, want 1", got)
	}
}

func TestRefundStoreReliableReadSurvivesRollbackFault(t *testing.T) {
	observer := harness.OpenRefundPostgresPool(t)
	writer := harness.OpenRefundPostgresPool(t)

	t.Run("recheck reuse", func(t *testing.T) {
		client := refundTestNewClientID()
		orderNo := refundTestNewOrderNo()
		paymentID := refundTestNewPayment(t, observer, client, 1475, payment.ResultSucceeded)
		faultDB := &refundStorePhaseDB{
			pool:            writer,
			gatePaymentLock: true,
			lockEntered:     make(chan struct{}),
			releaseLock:     make(chan struct{}),
			rollbackFault:   true,
		}
		loser := make(chan refundStoreRegisterOutcome, 1)
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			decision, err := postgres.NewRefundStore(faultDB).RegisterRefund(
				ctx, refundStoreNewInput(client, orderNo, paymentID),
			)
			loser <- refundStoreRegisterOutcome{decision: decision, err: err}
		}()
		select {
		case <-faultDB.lockEntered:
		case <-time.After(5 * time.Second):
			t.Fatal("gated registration never reached the payment-lock statement")
		}

		ctx := refundTestContext(t)
		winner, err := postgres.NewRefundStore(writer).RegisterRefund(
			ctx, refundStoreNewInput(client, orderNo, paymentID),
		)
		if err != nil || winner.Outcome != refund.RegistrationCreated {
			t.Fatalf("binding winner registration failed: outcome=%s err=%v", winner.Outcome, err)
		}
		close(faultDB.releaseLock)

		select {
		case got := <-loser:
			if got.err != nil {
				t.Fatalf("reuse decision was lost to a rollback cleanup error: %s", refundTestSQLState(got.err))
			}
			if got.decision.Outcome != refund.RegistrationReused || got.decision.Order == nil ||
				got.decision.Order.ID != winner.Order.ID {
				t.Fatalf("reuse decision = %s, want the original committed order", got.decision.Outcome)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("reuse registration did not finish")
		}
		if faultDB.rollbackFaults.Load() == 0 {
			t.Fatal("rollback cleanup fault was not injected")
		}
		if got := refundStoreCountByOrderNo(t, observer, client, orderNo); got != 1 {
			t.Fatalf("reuse with rollback fault produced %d rows, want 1", got)
		}
	})

	t.Run("recheck conflict", func(t *testing.T) {
		client := refundTestNewClientID()
		orderNo := refundTestNewOrderNo()
		winnerPayment := refundTestNewPayment(t, observer, client, 1480, payment.ResultSucceeded)
		loserPayment := refundTestNewPayment(t, observer, client, 1490, payment.ResultSucceeded)
		faultDB := &refundStorePhaseDB{
			pool:            writer,
			gatePaymentLock: true,
			lockEntered:     make(chan struct{}),
			releaseLock:     make(chan struct{}),
			rollbackFault:   true,
		}
		loser := make(chan refundStoreRegisterOutcome, 1)
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			decision, err := postgres.NewRefundStore(faultDB).RegisterRefund(
				ctx, refundStoreNewInput(client, orderNo, loserPayment),
			)
			loser <- refundStoreRegisterOutcome{decision: decision, err: err}
		}()
		select {
		case <-faultDB.lockEntered:
		case <-time.After(5 * time.Second):
			t.Fatal("gated registration never reached the payment-lock statement")
		}

		ctx := refundTestContext(t)
		winner, err := postgres.NewRefundStore(writer).RegisterRefund(
			ctx, refundStoreNewInput(client, orderNo, winnerPayment),
		)
		if err != nil || winner.Outcome != refund.RegistrationCreated {
			t.Fatalf("binding winner registration failed: outcome=%s err=%v", winner.Outcome, err)
		}
		close(faultDB.releaseLock)

		select {
		case got := <-loser:
			if got.err != nil {
				t.Fatalf("conflict decision was lost to a rollback cleanup error: %s", refundTestSQLState(got.err))
			}
			if got.decision.Outcome != refund.RegistrationOrderNoConflict ||
				got.decision.Order != nil || got.decision.Blocking != nil {
				t.Fatalf("conflict decision = %s, want ORDER_NO_CONFLICT", got.decision.Outcome)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("conflict registration did not finish")
		}
		if faultDB.rollbackFaults.Load() == 0 {
			t.Fatal("rollback cleanup fault was not injected")
		}
	})

	t.Run("payment not refundable", func(t *testing.T) {
		client := refundTestNewClientID()
		paymentID := refundTestNewPayment(t, observer, client, 1495, payment.ResultUnknown)
		orderNo := refundTestNewOrderNo()
		faultDB := &refundStorePhaseDB{pool: writer, rollbackFault: true}
		decision, err := postgres.NewRefundStore(faultDB).RegisterRefund(
			refundTestContext(t), refundStoreNewInput(client, orderNo, paymentID),
		)
		if err != nil {
			t.Fatalf("non-refundable decision was lost to a rollback cleanup error: %s", refundTestSQLState(err))
		}
		if decision.Outcome != refund.RegistrationPaymentNotRefundable ||
			decision.Order != nil || decision.Blocking != nil {
			t.Fatalf("non-refundable decision = %s, want PAYMENT_NOT_REFUNDABLE", decision.Outcome)
		}
		if faultDB.rollbackFaults.Load() == 0 {
			t.Fatal("rollback cleanup fault was not injected")
		}
		if got := refundStoreCountByOrderNo(t, observer, client, orderNo); got != 0 {
			t.Fatalf("non-refundable attempt occupied the number (%d rows)", got)
		}
	})

	t.Run("blocked", func(t *testing.T) {
		client := refundTestNewClientID()
		paymentID := refundTestNewPayment(t, observer, client, 1496, payment.ResultSucceeded)
		first, err := postgres.NewRefundStore(writer).RegisterRefund(
			refundTestContext(t), refundStoreNewInput(client, refundTestNewOrderNo(), paymentID),
		)
		if err != nil || first.Outcome != refund.RegistrationCreated {
			t.Fatalf("setup active refund failed: outcome=%s err=%v", first.Outcome, err)
		}
		blockedNumber := refundTestNewOrderNo()
		faultDB := &refundStorePhaseDB{pool: writer, rollbackFault: true}
		decision, err := postgres.NewRefundStore(faultDB).RegisterRefund(
			refundTestContext(t), refundStoreNewInput(client, blockedNumber, paymentID),
		)
		if err != nil {
			t.Fatalf("blocking decision was lost to a rollback cleanup error: %s", refundTestSQLState(err))
		}
		if decision.Outcome != refund.RegistrationBlocked || decision.Blocking == nil ||
			decision.Blocking.RefundOrderNo != first.Order.RefundOrderNo ||
			decision.Blocking.Result != refund.ResultUnknown {
			t.Fatalf("blocking decision = %s, want BLOCKED with the active refund", decision.Outcome)
		}
		if faultDB.rollbackFaults.Load() == 0 {
			t.Fatal("rollback cleanup fault was not injected")
		}
		if got := refundStoreCountByOrderNo(t, observer, client, blockedNumber); got != 0 {
			t.Fatalf("blocked attempt occupied the number (%d rows)", got)
		}
	})

	t.Run("payment not found", func(t *testing.T) {
		client := refundTestNewClientID()
		orderNo := refundTestNewOrderNo()
		faultDB := &refundStorePhaseDB{pool: writer, rollbackFault: true}
		decision, err := postgres.NewRefundStore(faultDB).RegisterRefund(
			refundTestContext(t),
			refundStoreNewInput(client, orderNo, payment.PaymentOrderID(payment.NewUUIDv4())),
		)
		if err != nil {
			t.Fatalf("payment-not-found decision was lost to a rollback cleanup error: %s", refundTestSQLState(err))
		}
		if decision.Outcome != refund.RegistrationPaymentNotFound ||
			decision.Order != nil || decision.Blocking != nil {
			t.Fatalf("payment-not-found decision = %s, want PAYMENT_NOT_FOUND", decision.Outcome)
		}
		if faultDB.rollbackFaults.Load() == 0 {
			t.Fatal("rollback cleanup fault was not injected")
		}
		if got := refundStoreCountByOrderNo(t, observer, client, orderNo); got != 0 {
			t.Fatalf("payment-not-found attempt occupied the number (%d rows)", got)
		}
	})
}

func TestRefundStoreRegisterConcurrentOrderNo(t *testing.T) {
	observer := harness.OpenRefundPostgresPool(t)
	writer := harness.OpenRefundPostgresPool(t)
	client := refundTestNewClientID()
	orderNo := refundTestNewOrderNo()
	paymentOne := refundTestNewPayment(t, observer, client, 1100, payment.ResultSucceeded)
	paymentTwo := refundTestNewPayment(t, observer, client, 2200, payment.ResultSucceeded)
	store := postgres.NewRefundStore(writer)

	type outcome struct {
		decision refund.RegistrationDecision
		err      error
	}
	inputs := []refund.RegisterRefundInput{
		refundStoreNewInput(client, orderNo, paymentOne),
		refundStoreNewInput(client, orderNo, paymentTwo),
	}
	results := make([]outcome, len(inputs))
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range inputs {
		wg.Add(1)
		go func(index int) {
			defer wg.Done()
			<-start
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			decision, err := store.RegisterRefund(ctx, inputs[index])
			results[index] = outcome{decision: decision, err: err}
		}(i)
	}
	close(start)
	wg.Wait()

	created := 0
	conflicts := 0
	var winner refund.RefundOrder
	for i, result := range results {
		if result.err != nil {
			t.Fatalf("concurrent order-number registration %d returned an error: %s", i, refundTestSQLState(result.err))
		}
		switch result.decision.Outcome {
		case refund.RegistrationCreated:
			created++
			if result.decision.Order == nil {
				t.Fatal("concurrent winner returned no order")
			}
			winner = *result.decision.Order
			if winner.PaymentOrderID != inputs[i].PaymentOrderID {
				t.Fatal("concurrent winner reported a different payment")
			}
		case refund.RegistrationOrderNoConflict:
			conflicts++
			if result.decision.Order != nil || result.decision.Blocking != nil ||
				result.decision.GrantsMockInitiation() {
				t.Fatal("concurrent loser carried facts or initiation")
			}
		default:
			t.Fatalf("concurrent order-number outcome = %s, want CREATED or ORDER_NO_CONFLICT", result.decision.Outcome)
		}
	}
	if created != 1 || conflicts != 1 {
		t.Fatalf("concurrent order-number outcomes created=%d conflicts=%d, want 1/1", created, conflicts)
	}
	if got := refundStoreCountByOrderNo(t, observer, client, orderNo); got != 1 {
		t.Fatalf("concurrent order-number registration produced %d rows, want 1", got)
	}
	if got := refundStoreCountByPayment(t, observer, winner.PaymentOrderID); got != 1 {
		t.Fatalf("winning payment has %d refunds, want 1", got)
	}
}

func TestRefundStoreRegisterConcurrentSamePayment(t *testing.T) {
	observer := harness.OpenRefundPostgresPool(t)
	writer := harness.OpenRefundPostgresPool(t)
	client := refundTestNewClientID()
	orderNo := refundTestNewOrderNo()
	paymentID := refundTestNewPayment(t, observer, client, 1800, payment.ResultSucceeded)
	store := postgres.NewRefundStore(writer)

	type outcome struct {
		decision refund.RegistrationDecision
		err      error
	}
	inputs := []refund.RegisterRefundInput{
		refundStoreNewInput(client, orderNo, paymentID),
		refundStoreNewInput(client, orderNo, paymentID),
	}
	results := make([]outcome, len(inputs))
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range inputs {
		wg.Add(1)
		go func(index int) {
			defer wg.Done()
			<-start
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			decision, err := store.RegisterRefund(ctx, inputs[index])
			results[index] = outcome{decision: decision, err: err}
		}(i)
	}
	close(start)
	wg.Wait()

	created := 0
	reused := 0
	var createdOrder refund.RefundOrder
	var reusedOrder refund.RefundOrder
	for i, result := range results {
		if result.err != nil {
			t.Fatalf("concurrent same-payment registration %d returned an error: %s", i, refundTestSQLState(result.err))
		}
		if result.decision.Order == nil {
			t.Fatalf("concurrent same-payment result %d returned no order", i)
		}
		switch result.decision.Outcome {
		case refund.RegistrationCreated:
			created++
			createdOrder = *result.decision.Order
		case refund.RegistrationReused:
			reused++
			reusedOrder = *result.decision.Order
			if result.decision.GrantsMockInitiation() {
				t.Fatal("concurrent reuse granted initiation")
			}
		default:
			t.Fatalf("concurrent same-payment outcome = %s, want CREATED or REUSED", result.decision.Outcome)
		}
	}
	if created != 1 || reused != 1 {
		t.Fatalf("concurrent same-payment outcomes created=%d reused=%d, want 1/1", created, reused)
	}
	if createdOrder.ID != reusedOrder.ID {
		t.Fatal("concurrent reuse returned a different refund")
	}
	if got := refundStoreCountByOrderNo(t, observer, client, orderNo); got != 1 {
		t.Fatalf("concurrent same-payment registration produced %d rows, want 1", got)
	}
}

// TestRefundStoreConflictReadDoesNotLockWinnerPayment forces the unique-key
// loser to reach its insert after a competing payment has already committed
// the same (client_id, refund_order_no) binding. The winning payment row is
// held under FOR UPDATE while the loser finishes, so a loser that tried to
// lock the other payment would block instead of returning the conflict.
func TestRefundStoreConflictReadDoesNotLockWinnerPayment(t *testing.T) {
	observer := harness.OpenRefundPostgresPool(t)
	writer := harness.OpenRefundPostgresPool(t)
	client := refundTestNewClientID()
	orderNo := refundTestNewOrderNo()
	winnerPayment := refundTestNewPayment(t, observer, client, 1300, payment.ResultSucceeded)
	loserPayment := refundTestNewPayment(t, observer, client, 2400, payment.ResultSucceeded)

	gate := newRefundStoreGateDB(writer)
	loserInput := refundStoreNewInput(client, orderNo, loserPayment)
	type outcome struct {
		decision refund.RegistrationDecision
		err      error
	}
	loser := make(chan outcome, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		decision, err := postgres.NewRefundStore(gate).RegisterRefund(ctx, loserInput)
		loser <- outcome{decision: decision, err: err}
	}()

	select {
	case <-gate.insertEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("gated loser never reached the refund insert")
	}

	ctx := refundTestContext(t)
	winner, err := postgres.NewRefundStore(writer).RegisterRefund(ctx, refundStoreNewInput(client, orderNo, winnerPayment))
	if err != nil || winner.Outcome != refund.RegistrationCreated {
		t.Fatalf("winner registration failed: outcome=%s err=%v", winner.Outcome, err)
	}

	lockCtx, lockCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer lockCancel()
	conn, err := observer.Acquire(lockCtx)
	if err != nil {
		t.Fatal("failed to acquire winner-payment lock connection")
	}
	defer conn.Release()
	tx, err := conn.Begin(lockCtx)
	if err != nil {
		t.Fatal("failed to begin winner-payment lock transaction")
	}
	defer func() { _ = tx.Rollback(lockCtx) }()
	var lockedID string
	if err := tx.QueryRow(lockCtx,
		`SELECT id::text FROM payment_orders WHERE id = $1 FOR UPDATE`,
		string(winnerPayment),
	).Scan(&lockedID); err != nil {
		t.Fatalf("failed to lock the winning payment (SQLSTATE %s)", refundTestSQLState(err))
	}

	close(gate.releaseInsert)

	select {
	case got := <-loser:
		if got.err != nil {
			t.Fatalf("conflict loser returned an error: %s", refundTestSQLState(got.err))
		}
		if got.decision.Outcome != refund.RegistrationOrderNoConflict {
			t.Fatalf("conflict loser outcome = %s, want ORDER_NO_CONFLICT", got.decision.Outcome)
		}
		if got.decision.Order != nil || got.decision.Blocking != nil || got.decision.GrantsMockInitiation() {
			t.Fatal("conflict loser carried order facts or initiation")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("conflict loser blocked on the winning payment lock")
	}
}

func TestRefundStoreRegisterCommitFaults(t *testing.T) {
	observer := harness.OpenRefundPostgresPool(t)
	writer := harness.OpenRefundPostgresPool(t)

	t.Run("unknown commit returns indeterminate without initiation", func(t *testing.T) {
		client := refundTestNewClientID()
		paymentID := refundTestNewPayment(t, observer, client, 1600, payment.ResultSucceeded)
		orderNo := refundTestNewOrderNo()
		store := postgres.NewRefundStore(&refundStoreFaultDB{pool: writer, commitUnknown: true})
		ctx := refundTestContext(t)

		decision, err := store.RegisterRefund(ctx, refundStoreNewInput(client, orderNo, paymentID))
		if err != nil {
			t.Fatalf("unknown commit returned an error instead of an indeterminate decision: %s", refundTestSQLState(err))
		}
		if decision.Outcome != refund.RegistrationIndeterminate || decision.Order != nil || decision.Blocking != nil {
			t.Fatalf("unknown commit outcome = %s, want INDETERMINATE without facts", decision.Outcome)
		}
		if decision.GrantsMockInitiation() {
			t.Fatal("unknown commit granted a Mock initiation right")
		}
		row, found := refundStoreReadRefund(t, observer, client, orderNo)
		if !found {
			t.Fatal("unknown commit did not leave the actually committed refund visible")
		}
		if row.Result != refund.ResultUnknown || row.PaymentOrderID != paymentID {
			t.Fatal("unknown commit left unexpected refund facts")
		}
	})

	t.Run("definite commit rollback returns unavailable and creates nothing", func(t *testing.T) {
		client := refundTestNewClientID()
		paymentID := refundTestNewPayment(t, observer, client, 1700, payment.ResultSucceeded)
		orderNo := refundTestNewOrderNo()
		store := postgres.NewRefundStore(&refundStoreFaultDB{pool: writer, commitRollback: true})
		ctx := refundTestContext(t)

		decision, err := store.RegisterRefund(ctx, refundStoreNewInput(client, orderNo, paymentID))
		if !errors.Is(err, refund.ErrUnavailable) {
			t.Fatalf("definite rollback returned %v, want unavailable", err)
		}
		refundStoreRequireSafeError(t, err, "definite rollback")
		if decision.Outcome == refund.RegistrationCreated || decision.GrantsMockInitiation() {
			t.Fatal("definite rollback granted a registration decision")
		}
		if _, found := refundStoreReadRefund(t, observer, client, orderNo); found {
			t.Fatal("definite rollback left a refund row")
		}
	})

	t.Run("precommit hook failure creates nothing", func(t *testing.T) {
		client := refundTestNewClientID()
		paymentID := refundTestNewPayment(t, observer, client, 1750, payment.ResultSucceeded)
		orderNo := refundTestNewOrderNo()
		store := postgres.NewRefundStore(writer).WithHooks(postgres.RefundHooks{
			BeforeRegistrationCommit: func(context.Context, refund.RefundOrderID) error {
				return errors.New("refund store test: precommit fault")
			},
		})
		ctx := refundTestContext(t)

		if _, err := store.RegisterRefund(ctx, refundStoreNewInput(client, orderNo, paymentID)); !errors.Is(err, refund.ErrUnavailable) {
			t.Fatalf("precommit hook failure returned %v, want unavailable", err)
		}
		if _, found := refundStoreReadRefund(t, observer, client, orderNo); found {
			t.Fatal("precommit hook failure left a refund row")
		}
	})

	t.Run("postcommit hook failure never grants initiation", func(t *testing.T) {
		client := refundTestNewClientID()
		paymentID := refundTestNewPayment(t, observer, client, 1760, payment.ResultSucceeded)
		orderNo := refundTestNewOrderNo()
		store := postgres.NewRefundStore(writer).WithHooks(postgres.RefundHooks{
			AfterRegistrationCommit: func(context.Context, refund.RefundOrderID) error {
				return errors.New("refund store test: postcommit reply fault")
			},
		})
		ctx := refundTestContext(t)

		decision, err := store.RegisterRefund(ctx, refundStoreNewInput(client, orderNo, paymentID))
		if err != nil {
			t.Fatalf("postcommit hook failure returned an error: %s", refundTestSQLState(err))
		}
		if decision.Outcome != refund.RegistrationIndeterminate || decision.GrantsMockInitiation() {
			t.Fatalf("postcommit hook failure outcome = %s, want INDETERMINATE", decision.Outcome)
		}
		if _, found := refundStoreReadRefund(t, observer, client, orderNo); !found {
			t.Fatal("postcommit hook failure hid the actually committed refund")
		}
	})
}

// refundStoreFaultDB lets a test make the real commit succeed or roll back
// while returning a precise receipt error. It observes real SQL and never
// fabricates a database error.
type refundStoreFaultDB struct {
	pool           *pgxpool.Pool
	commitUnknown  bool
	commitRollback bool
}

func (db *refundStoreFaultDB) BeginTx(ctx context.Context, opts pgx.TxOptions) (pgx.Tx, error) {
	tx, err := db.pool.BeginTx(ctx, opts)
	if err != nil {
		return nil, err
	}
	return &refundStoreFaultTx{Tx: tx, db: db}, nil
}

func (db *refundStoreFaultDB) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	return db.pool.QueryRow(ctx, sql, args...)
}

type refundStoreFaultTx struct {
	pgx.Tx
	db *refundStoreFaultDB
}

func (tx *refundStoreFaultTx) Commit(ctx context.Context) error {
	switch {
	case tx.db.commitUnknown:
		if err := tx.Tx.Commit(ctx); err != nil {
			return err
		}
		return errRefundStoreCommitUnknown
	case tx.db.commitRollback:
		if err := tx.Tx.Rollback(ctx); err != nil && !errors.Is(err, pgx.ErrTxClosed) {
			return err
		}
		return pgx.ErrTxCommitRollback
	default:
		return tx.Tx.Commit(ctx)
	}
}

// refundStoreGateDB pauses one refund insert after the transaction has already
// locked its own payment and re-read the binding. The test can then commit a
// competing registration and hold the winning payment lock before releasing
// the insert.
type refundStoreGateDB struct {
	pool          *pgxpool.Pool
	insertEntered chan struct{}
	releaseInsert chan struct{}
	once          sync.Once
}

func newRefundStoreGateDB(pool *pgxpool.Pool) *refundStoreGateDB {
	return &refundStoreGateDB{
		pool:          pool,
		insertEntered: make(chan struct{}),
		releaseInsert: make(chan struct{}),
	}
}

func (db *refundStoreGateDB) BeginTx(ctx context.Context, opts pgx.TxOptions) (pgx.Tx, error) {
	tx, err := db.pool.BeginTx(ctx, opts)
	if err != nil {
		return nil, err
	}
	return &refundStoreGateTx{Tx: tx, db: db}, nil
}

func (db *refundStoreGateDB) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	return db.pool.QueryRow(ctx, sql, args...)
}

type refundStoreGateTx struct {
	pgx.Tx
	db *refundStoreGateDB
}

func (tx *refundStoreGateTx) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	if strings.Contains(strings.ToLower(sql), "insert into refund_orders") {
		tx.db.once.Do(func() { close(tx.db.insertEntered) })
		select {
		case <-tx.db.releaseInsert:
		case <-ctx.Done():
			return refundStoreErrorRow{err: ctx.Err()}
		}
	}
	return tx.Tx.QueryRow(ctx, sql, args...)
}

// refundStorePhaseDB combines two test-only injections:
//   - it can pause the scoped payment-lock statement so a competing binding
//     becomes committed before the recheck, and
//   - its first Rollback can perform the real rollback and then return a
//     cleanup error, proving that a reliable read-only classification survives
//     a failed cleanup without being used to excuse an aborted write path.
type refundStorePhaseDB struct {
	pool *pgxpool.Pool

	gatePaymentLock bool
	lockEntered     chan struct{}
	releaseLock     chan struct{}
	gateOnce        sync.Once

	rollbackFault  bool
	rollbackFaults atomic.Int32
}

func (db *refundStorePhaseDB) BeginTx(ctx context.Context, opts pgx.TxOptions) (pgx.Tx, error) {
	tx, err := db.pool.BeginTx(ctx, opts)
	if err != nil {
		return nil, err
	}
	return &refundStorePhaseTx{Tx: tx, db: db}, nil
}

func (db *refundStorePhaseDB) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	return db.pool.QueryRow(ctx, sql, args...)
}

type refundStorePhaseTx struct {
	pgx.Tx
	db *refundStorePhaseDB
}

func (tx *refundStorePhaseTx) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	normalized := strings.ToLower(sql)
	if tx.db.gatePaymentLock &&
		strings.Contains(normalized, "from payment_orders") &&
		strings.Contains(normalized, "for update") {
		tx.db.gateOnce.Do(func() { close(tx.db.lockEntered) })
		select {
		case <-tx.db.releaseLock:
		case <-ctx.Done():
			return refundStoreErrorRow{err: ctx.Err()}
		}
	}
	return tx.Tx.QueryRow(ctx, sql, args...)
}

func (tx *refundStorePhaseTx) Rollback(ctx context.Context) error {
	if tx.db.rollbackFault && tx.db.rollbackFaults.CompareAndSwap(0, 1) {
		if err := tx.Tx.Rollback(ctx); err != nil && !errors.Is(err, pgx.ErrTxClosed) {
			return err
		}
		return errRefundStoreRollbackFault
	}
	return tx.Tx.Rollback(ctx)
}

type refundStoreErrorRow struct {
	err error
}

func (row refundStoreErrorRow) Scan(...any) error {
	return row.err
}

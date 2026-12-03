//go:build integration

package postgres_test

// Focused real-PostgreSQL contract for conditional refund confirmation. The
// tests use the launcher-provided refund database and restricted runtime role,
// rely on the migration trigger for the same-ID/same-result Mock fact, and
// read committed facts through an independent pool. They never overwrite a
// terminal result to make a case pass.

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"payment-hub/internal/payment"
	"payment-hub/internal/postgres"
	"payment-hub/internal/refund"
	"payment-hub/tests/harness"
)

func refundStoreCountMockFacts(t *testing.T, pool *pgxpool.Pool, id refund.RefundOrderID) int {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var count int
	if err := pool.QueryRow(ctx, `
		SELECT count(*) FROM mock_refund_transactions WHERE refund_id = $1
	`, string(id)).Scan(&count); err != nil {
		t.Fatalf("refund store mock count failed (SQLSTATE %s)", refundTestSQLState(err))
	}
	return count
}

func TestRefundStoreConfirm(t *testing.T) {
	observer := harness.OpenRefundPostgresPool(t)
	writer := harness.OpenRefundPostgresPool(t)
	client := refundTestNewClientID()
	paymentID := refundTestNewPayment(t, observer, client, 5000, payment.ResultSucceeded)
	orderNo := refundTestNewOrderNo()
	store := postgres.NewRefundStore(writer)
	ctx := refundTestContext(t)

	registered, err := store.RegisterRefund(ctx, refundStoreNewInput(client, orderNo, paymentID))
	if err != nil || registered.Outcome != refund.RegistrationCreated || registered.Order == nil {
		t.Fatalf("setup registration failed: outcome=%s err=%v", registered.Outcome, err)
	}
	order := *registered.Order
	refundStoreSeedMock(t, observer, order, refund.ResultSucceeded)

	saved, err := store.ConfirmRefund(ctx, order, refund.ResultSucceeded)
	if err != nil {
		t.Fatalf("confirmation failed: %s", refundTestSQLState(err))
	}
	if saved.ID != order.ID || saved.ClientID != order.ClientID ||
		saved.RefundOrderNo != order.RefundOrderNo || saved.PaymentOrderID != order.PaymentOrderID ||
		saved.Amount != order.Amount || saved.Currency != order.Currency {
		t.Fatal("confirmation changed the refund identity or payment snapshot")
	}
	if saved.Result != refund.ResultSucceeded || saved.ConfirmedAt == nil {
		t.Fatal("confirmation did not return the committed terminal result")
	}
	if saved.ConfirmedAt.Location() != time.UTC {
		t.Fatal("confirmation did not return a UTC confirmation time")
	}
	if !saved.RegisteredAt.Equal(order.RegisteredAt) {
		t.Fatal("confirmation changed the registration time")
	}

	row, found := refundStoreReadRefundByID(t, observer, order.ID)
	if !found {
		t.Fatal("confirmed refund is not visible through the independent pool")
	}
	if row.Result != refund.ResultSucceeded || row.ConfirmedAt == nil || !row.ConfirmedAt.Equal(*saved.ConfirmedAt) {
		t.Fatal("committed confirmation differs from the returned order")
	}
	if got := refundStoreCountMockFacts(t, observer, order.ID); got != 1 {
		t.Fatalf("confirmation produced %d Mock facts, want the seeded one", got)
	}
	if got := refundStoreCountByPayment(t, observer, paymentID); got != 1 {
		t.Fatalf("confirmation changed the refund row count to %d, want 1", got)
	}

	var paymentResult string
	var paymentAmount int64
	if err := observer.QueryRow(ctx, `
		SELECT result, amount FROM payment_orders WHERE id = $1
	`, string(paymentID)).Scan(&paymentResult, &paymentAmount); err != nil {
		t.Fatalf("payment readback failed (SQLSTATE %s)", refundTestSQLState(err))
	}
	if paymentResult != string(payment.ResultSucceeded) || paymentAmount != 5000 {
		t.Fatal("confirmation modified the original payment")
	}

	again, err := store.ConfirmRefund(ctx, order, refund.ResultFailed)
	if err != nil {
		t.Fatalf("already-confirmed readback returned an error: %s", refundTestSQLState(err))
	}
	if again.Result != refund.ResultSucceeded || again.ConfirmedAt == nil || !again.ConfirmedAt.Equal(*saved.ConfirmedAt) {
		t.Fatal("already-confirmed readback rewrote the terminal result or confirmation time")
	}
	againWithTerminal, err := store.ConfirmRefund(ctx, saved, refund.ResultFailed)
	if err != nil {
		t.Fatalf("terminal-order readback returned an error: %s", refundTestSQLState(err))
	}
	if againWithTerminal.Result != refund.ResultSucceeded || againWithTerminal.ConfirmedAt == nil ||
		!againWithTerminal.ConfirmedAt.Equal(*saved.ConfirmedAt) {
		t.Fatal("terminal-order readback rewrote the committed result")
	}

	row, found = refundStoreReadRefundByID(t, observer, order.ID)
	if !found || row.Result != refund.ResultSucceeded || row.ConfirmedAt == nil || !row.ConfirmedAt.Equal(*saved.ConfirmedAt) {
		t.Fatal("readback calls changed the committed terminal fact")
	}
}

func TestRefundStoreConfirmRequiresMatchingCommittedFact(t *testing.T) {
	observer := harness.OpenRefundPostgresPool(t)
	writer := harness.OpenRefundPostgresPool(t)
	client := refundTestNewClientID()
	paymentID := refundTestNewPayment(t, observer, client, 2100, payment.ResultSucceeded)
	orderNo := refundTestNewOrderNo()
	order := refundStoreSeedUnknown(t, observer, refund.RefundOrderID(payment.NewUUIDv4()), client, orderNo, paymentID, 2100)
	store := postgres.NewRefundStore(writer)
	ctx := refundTestContext(t)

	saved, err := store.ConfirmRefund(ctx, order, refund.ResultSucceeded)
	if !errors.Is(err, refund.ErrUnavailable) {
		t.Fatalf("confirmation without a Mock fact returned %v, want unavailable", err)
	}
	refundStoreRequireSafeError(t, err, "missing Mock fact")
	if saved.Result == refund.ResultSucceeded || saved.Result == refund.ResultFailed {
		t.Fatal("missing Mock fact returned a candidate terminal result as saved")
	}
	if row, found := refundStoreReadRefundByID(t, observer, order.ID); !found ||
		row.Result != refund.ResultUnknown || row.ConfirmedAt != nil {
		t.Fatal("confirmation without a Mock fact changed the refund row")
	}

	refundStoreSeedMock(t, observer, order, refund.ResultFailed)
	if _, err := store.ConfirmRefund(ctx, order, refund.ResultSucceeded); !errors.Is(err, refund.ErrUnavailable) {
		t.Fatalf("same-ID different-result Mock fact returned %v, want unavailable", err)
	}
	if row, found := refundStoreReadRefundByID(t, observer, order.ID); !found ||
		row.Result != refund.ResultUnknown || row.ConfirmedAt != nil {
		t.Fatal("mismatched Mock result changed the refund row")
	}

	saved, err = store.ConfirmRefund(ctx, order, refund.ResultFailed)
	if err != nil {
		t.Fatalf("matching FAILED fact did not confirm: %s", refundTestSQLState(err))
	}
	if saved.Result != refund.ResultFailed || saved.ConfirmedAt == nil {
		t.Fatal("matching FAILED fact did not return the committed terminal result")
	}
	if row, found := refundStoreReadRefundByID(t, observer, order.ID); !found ||
		row.Result != refund.ResultFailed || row.ConfirmedAt == nil {
		t.Fatal("matching FAILED fact did not persist the terminal result")
	}
}

func TestRefundStoreConfirmIsScoped(t *testing.T) {
	observer := harness.OpenRefundPostgresPool(t)
	writer := harness.OpenRefundPostgresPool(t)
	clientA := refundTestNewClientID()
	clientB := refundTestNewClientID()
	paymentA := refundTestNewPayment(t, observer, clientA, 2600, payment.ResultSucceeded)
	paymentB := refundTestNewPayment(t, observer, clientA, 2700, payment.ResultSucceeded)
	orderNo := refundTestNewOrderNo()
	order := refundStoreSeedUnknown(t, observer, refund.RefundOrderID(payment.NewUUIDv4()), clientA, orderNo, paymentA, 2600)
	refundStoreSeedMock(t, observer, order, refund.ResultSucceeded)
	store := postgres.NewRefundStore(writer)
	ctx := refundTestContext(t)

	otherClient := order
	otherClient.ClientID = clientB
	if _, err := store.ConfirmRefund(ctx, otherClient, refund.ResultSucceeded); !errors.Is(err, refund.ErrNotFound) {
		t.Fatalf("other-client confirmation returned %v, want not found", err)
	}

	otherPayment := order
	otherPayment.PaymentOrderID = paymentB
	if _, err := store.ConfirmRefund(ctx, otherPayment, refund.ResultSucceeded); !errors.Is(err, refund.ErrNotFound) {
		t.Fatalf("other-payment confirmation returned %v, want not found", err)
	}

	otherRefund := order
	otherRefund.ID = refund.RefundOrderID(payment.NewUUIDv4())
	if _, err := store.ConfirmRefund(ctx, otherRefund, refund.ResultSucceeded); !errors.Is(err, refund.ErrNotFound) {
		t.Fatalf("other-refund confirmation returned %v, want not found", err)
	}

	if row, found := refundStoreReadRefundByID(t, observer, order.ID); !found ||
		row.Result != refund.ResultUnknown || row.ConfirmedAt != nil {
		t.Fatal("out-of-scope confirmation changed the refund row")
	}
	if got := refundStoreCountByPayment(t, observer, paymentA); got != 1 {
		t.Fatalf("out-of-scope confirmation changed the refund count to %d", got)
	}
	if got := refundStoreCountByPayment(t, observer, paymentB); got != 0 {
		t.Fatalf("out-of-scope confirmation created %d refunds for the other payment", got)
	}
}

func TestRefundStoreConfirmConcurrent(t *testing.T) {
	observer := harness.OpenRefundPostgresPool(t)
	writer := harness.OpenRefundPostgresPool(t)
	client := refundTestNewClientID()
	paymentID := refundTestNewPayment(t, observer, client, 3200, payment.ResultSucceeded)
	orderNo := refundTestNewOrderNo()
	order := refundStoreSeedUnknown(t, observer, refund.RefundOrderID(payment.NewUUIDv4()), client, orderNo, paymentID, 3200)
	refundStoreSeedMock(t, observer, order, refund.ResultSucceeded)
	store := postgres.NewRefundStore(writer)

	type outcome struct {
		order refund.RefundOrder
		err   error
	}
	results := make([]outcome, 2)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range results {
		wg.Add(1)
		go func(index int) {
			defer wg.Done()
			<-start
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			saved, err := store.ConfirmRefund(ctx, order, refund.ResultSucceeded)
			results[index] = outcome{order: saved, err: err}
		}(i)
	}
	close(start)
	wg.Wait()

	for i, result := range results {
		if result.err != nil {
			t.Fatalf("concurrent confirmation %d returned an error: %s", i, refundTestSQLState(result.err))
		}
		if result.order.Result != refund.ResultSucceeded || result.order.ConfirmedAt == nil {
			t.Fatalf("concurrent confirmation %d did not return the terminal fact", i)
		}
	}
	if results[0].order.ConfirmedAt == nil || results[1].order.ConfirmedAt == nil ||
		!results[0].order.ConfirmedAt.Equal(*results[1].order.ConfirmedAt) {
		t.Fatal("concurrent confirmations returned different committed times")
	}
	if got := refundStoreCountMockFacts(t, observer, order.ID); got != 1 {
		t.Fatalf("concurrent confirmation changed the Mock fact count to %d", got)
	}
	if row, found := refundStoreReadRefundByID(t, observer, order.ID); !found ||
		row.Result != refund.ResultSucceeded || row.ConfirmedAt == nil {
		t.Fatal("concurrent confirmation did not persist exactly one terminal result")
	}
}

func TestRefundStoreFailedConfirmationReleasesNewRegistration(t *testing.T) {
	observer := harness.OpenRefundPostgresPool(t)
	writer := harness.OpenRefundPostgresPool(t)
	client := refundTestNewClientID()
	paymentID := refundTestNewPayment(t, observer, client, 4100, payment.ResultSucceeded)
	store := postgres.NewRefundStore(writer)
	ctx := refundTestContext(t)

	first, err := store.RegisterRefund(ctx, refundStoreNewInput(client, refundTestNewOrderNo(), paymentID))
	if err != nil || first.Outcome != refund.RegistrationCreated || first.Order == nil {
		t.Fatalf("setup registration failed: outcome=%s err=%v", first.Outcome, err)
	}
	refundStoreSeedMock(t, observer, *first.Order, refund.ResultFailed)
	confirmed, err := store.ConfirmRefund(ctx, *first.Order, refund.ResultFailed)
	if err != nil || confirmed.Result != refund.ResultFailed {
		t.Fatalf("failed confirmation did not persist: result=%s err=%v", confirmed.Result, err)
	}

	second, err := store.RegisterRefund(ctx, refundStoreNewInput(client, refundTestNewOrderNo(), paymentID))
	if err != nil || second.Outcome != refund.RegistrationCreated || second.Order == nil {
		t.Fatalf("new registration after committed FAILED failed: outcome=%s err=%v", second.Outcome, err)
	}
	if second.Order.ID == first.Order.ID {
		t.Fatal("new registration after FAILED reused the old refund ID")
	}

	third, err := store.RegisterRefund(ctx, refundStoreNewInput(client, refundTestNewOrderNo(), paymentID))
	if err != nil {
		t.Fatalf("registration behind the new UNKNOWN returned an error: %s", refundTestSQLState(err))
	}
	if third.Outcome != refund.RegistrationBlocked || third.Blocking == nil ||
		third.Blocking.RefundOrderNo != second.Order.RefundOrderNo ||
		third.Blocking.Result != refund.ResultUnknown {
		t.Fatal("new UNKNOWN refund did not block the following number")
	}
	if got := refundStoreCountByPayment(t, observer, paymentID); got != 2 {
		t.Fatalf("failed-then-new registration produced %d refunds, want 2", got)
	}
}

func TestRefundStoreSucceededConfirmationKeepsBlocking(t *testing.T) {
	observer := harness.OpenRefundPostgresPool(t)
	writer := harness.OpenRefundPostgresPool(t)
	client := refundTestNewClientID()
	paymentID := refundTestNewPayment(t, observer, client, 4300, payment.ResultSucceeded)
	store := postgres.NewRefundStore(writer)
	ctx := refundTestContext(t)

	first, err := store.RegisterRefund(ctx, refundStoreNewInput(client, refundTestNewOrderNo(), paymentID))
	if err != nil || first.Outcome != refund.RegistrationCreated || first.Order == nil {
		t.Fatalf("setup registration failed: outcome=%s err=%v", first.Outcome, err)
	}
	refundStoreSeedMock(t, observer, *first.Order, refund.ResultSucceeded)
	confirmed, err := store.ConfirmRefund(ctx, *first.Order, refund.ResultSucceeded)
	if err != nil || confirmed.Result != refund.ResultSucceeded {
		t.Fatalf("succeeded confirmation did not persist: result=%s err=%v", confirmed.Result, err)
	}

	nextNumber := refundTestNewOrderNo()
	blocked, err := store.RegisterRefund(ctx, refundStoreNewInput(client, nextNumber, paymentID))
	if err != nil {
		t.Fatalf("registration behind SUCCEEDED returned an error: %s", refundTestSQLState(err))
	}
	if blocked.Outcome != refund.RegistrationBlocked || blocked.Blocking == nil ||
		blocked.Blocking.RefundOrderNo != first.Order.RefundOrderNo ||
		blocked.Blocking.Result != refund.ResultSucceeded {
		t.Fatal("SUCCEEDED refund did not block the new number with its committed fact")
	}
	if got := refundStoreCountByOrderNo(t, observer, client, nextNumber); got != 0 {
		t.Fatal("SUCCEEDED block occupied the new number")
	}
}

func TestRefundStoreConfirmedReadbackSurvivesRollbackFault(t *testing.T) {
	observer := harness.OpenRefundPostgresPool(t)
	writer := harness.OpenRefundPostgresPool(t)
	client := refundTestNewClientID()
	paymentID := refundTestNewPayment(t, observer, client, 5500, payment.ResultSucceeded)
	orderNo := refundTestNewOrderNo()
	ctx := refundTestContext(t)

	registered, err := postgres.NewRefundStore(writer).RegisterRefund(
		ctx, refundStoreNewInput(client, orderNo, paymentID),
	)
	if err != nil || registered.Outcome != refund.RegistrationCreated || registered.Order == nil {
		t.Fatalf("setup registration failed: outcome=%s err=%v", registered.Outcome, err)
	}
	refundStoreSeedMock(t, observer, *registered.Order, refund.ResultSucceeded)
	saved, err := postgres.NewRefundStore(writer).ConfirmRefund(ctx, *registered.Order, refund.ResultSucceeded)
	if err != nil || saved.Result != refund.ResultSucceeded || saved.ConfirmedAt == nil {
		t.Fatalf("setup confirmation failed: result=%s err=%v", saved.Result, err)
	}

	faultDB := &refundStorePhaseDB{pool: writer, rollbackFault: true}
	again, err := postgres.NewRefundStore(faultDB).ConfirmRefund(
		ctx, *registered.Order, refund.ResultFailed,
	)
	if err != nil {
		t.Fatalf("confirmed readback was lost to a rollback cleanup error: %s", refundTestSQLState(err))
	}
	if again.Result != refund.ResultSucceeded || again.ConfirmedAt == nil ||
		!again.ConfirmedAt.Equal(*saved.ConfirmedAt) {
		t.Fatal("confirmed readback changed the reliable terminal state")
	}
	if faultDB.rollbackFaults.Load() == 0 {
		t.Fatal("rollback cleanup fault was not injected")
	}
	if row, found := refundStoreReadRefundByID(t, observer, registered.Order.ID); !found ||
		row.Result != refund.ResultSucceeded || row.ConfirmedAt == nil ||
		!row.ConfirmedAt.Equal(*saved.ConfirmedAt) {
		t.Fatal("rollback cleanup fault changed the committed terminal state")
	}
}

func TestRefundStoreConfirmCommitFaults(t *testing.T) {
	observer := harness.OpenRefundPostgresPool(t)
	writer := harness.OpenRefundPostgresPool(t)

	t.Run("unknown commit returns the confirmation-indeterminate sentinel", func(t *testing.T) {
		client := refundTestNewClientID()
		paymentID := refundTestNewPayment(t, observer, client, 5100, payment.ResultSucceeded)
		order := refundStoreSeedUnknown(t, observer, refund.RefundOrderID(payment.NewUUIDv4()), client, refundTestNewOrderNo(), paymentID, 5100)
		refundStoreSeedMock(t, observer, order, refund.ResultSucceeded)
		store := postgres.NewRefundStore(&refundStoreFaultDB{pool: writer, commitUnknown: true})
		ctx := refundTestContext(t)

		saved, err := store.ConfirmRefund(ctx, order, refund.ResultSucceeded)
		if !errors.Is(err, refund.ErrConfirmationIndeterminate) {
			t.Fatalf("unknown confirmation commit returned %v, want confirmation indeterminate", err)
		}
		refundStoreRequireSafeError(t, err, "unknown confirmation commit")
		if saved.Result == refund.ResultSucceeded || saved.Result == refund.ResultFailed {
			t.Fatal("unknown confirmation commit returned the candidate terminal as saved")
		}
		row, found := refundStoreReadRefundByID(t, observer, order.ID)
		if !found {
			t.Fatal("actually committed confirmation is not readable")
		}
		if row.Result != refund.ResultSucceeded || row.ConfirmedAt == nil {
			t.Fatal("actually committed confirmation does not have the terminal fact")
		}
	})

	t.Run("definite commit rollback leaves unknown", func(t *testing.T) {
		client := refundTestNewClientID()
		paymentID := refundTestNewPayment(t, observer, client, 5200, payment.ResultSucceeded)
		order := refundStoreSeedUnknown(t, observer, refund.RefundOrderID(payment.NewUUIDv4()), client, refundTestNewOrderNo(), paymentID, 5200)
		refundStoreSeedMock(t, observer, order, refund.ResultSucceeded)
		store := postgres.NewRefundStore(&refundStoreFaultDB{pool: writer, commitRollback: true})
		ctx := refundTestContext(t)

		saved, err := store.ConfirmRefund(ctx, order, refund.ResultSucceeded)
		if !errors.Is(err, refund.ErrUnavailable) {
			t.Fatalf("definite confirmation rollback returned %v, want unavailable", err)
		}
		if saved.Result == refund.ResultSucceeded || saved.Result == refund.ResultFailed {
			t.Fatal("definite confirmation rollback returned a terminal candidate")
		}
		if row, found := refundStoreReadRefundByID(t, observer, order.ID); !found ||
			row.Result != refund.ResultUnknown || row.ConfirmedAt != nil {
			t.Fatal("definite confirmation rollback changed the refund row")
		}
	})

	t.Run("precommit hook failure leaves unknown", func(t *testing.T) {
		client := refundTestNewClientID()
		paymentID := refundTestNewPayment(t, observer, client, 5300, payment.ResultSucceeded)
		order := refundStoreSeedUnknown(t, observer, refund.RefundOrderID(payment.NewUUIDv4()), client, refundTestNewOrderNo(), paymentID, 5300)
		refundStoreSeedMock(t, observer, order, refund.ResultSucceeded)
		store := postgres.NewRefundStore(writer).WithHooks(postgres.RefundHooks{
			BeforeConfirmationCommit: func(context.Context, refund.RefundOrderID) error {
				return errors.New("refund store test: precommit confirmation fault")
			},
		})
		ctx := refundTestContext(t)

		if _, err := store.ConfirmRefund(ctx, order, refund.ResultSucceeded); !errors.Is(err, refund.ErrUnavailable) {
			t.Fatalf("precommit confirmation hook failure returned %v, want unavailable", err)
		}
		if row, found := refundStoreReadRefundByID(t, observer, order.ID); !found ||
			row.Result != refund.ResultUnknown || row.ConfirmedAt != nil {
			t.Fatal("precommit confirmation hook failure changed the refund row")
		}
	})

	t.Run("postcommit hook failure returns confirmation indeterminate", func(t *testing.T) {
		client := refundTestNewClientID()
		paymentID := refundTestNewPayment(t, observer, client, 5400, payment.ResultSucceeded)
		order := refundStoreSeedUnknown(t, observer, refund.RefundOrderID(payment.NewUUIDv4()), client, refundTestNewOrderNo(), paymentID, 5400)
		refundStoreSeedMock(t, observer, order, refund.ResultSucceeded)
		store := postgres.NewRefundStore(writer).WithHooks(postgres.RefundHooks{
			AfterConfirmationCommit: func(context.Context, refund.RefundOrderID) error {
				return errors.New("refund store test: postcommit confirmation reply fault")
			},
		})
		ctx := refundTestContext(t)

		saved, err := store.ConfirmRefund(ctx, order, refund.ResultSucceeded)
		if !errors.Is(err, refund.ErrConfirmationIndeterminate) {
			t.Fatalf("postcommit confirmation hook failure returned %v, want confirmation indeterminate", err)
		}
		if saved.Result == refund.ResultSucceeded || saved.Result == refund.ResultFailed {
			t.Fatal("postcommit confirmation hook failure returned the candidate terminal")
		}
		if row, found := refundStoreReadRefundByID(t, observer, order.ID); !found ||
			row.Result != refund.ResultSucceeded || row.ConfirmedAt == nil {
			t.Fatal("postcommit confirmation hook failure did not leave the committed fact readable")
		}
	})
}

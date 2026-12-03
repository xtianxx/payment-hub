package postgres

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"payment-hub/internal/payment"
	"payment-hub/internal/refund"
)

// refundStoreUnitDB is never executed by the validation tests. It makes the
// store non-nil so input rejection is proven to happen before any database
// access, while a panic still catches an accidental query.
type refundStoreUnitDB struct{}

func (refundStoreUnitDB) BeginTx(context.Context, pgx.TxOptions) (pgx.Tx, error) {
	panic("refund store unit test: unexpected transaction")
}

func (refundStoreUnitDB) QueryRow(context.Context, string, ...any) pgx.Row {
	panic("refund store unit test: unexpected query")
}

var _ refund.Store = (*RefundStore)(nil)

func TestRefundStoreRejectsInvalidCallsBeforeStorage(t *testing.T) {
	store := NewRefundStore(refundStoreUnitDB{})
	ctx := context.Background()

	lookupCases := []refund.QueryInput{
		{ClientID: "", RefundOrderNo: "R-1"},
		{ClientID: "client", RefundOrderNo: ""},
		{ClientID: "client", RefundOrderNo: "bad number"},
	}
	for _, input := range lookupCases {
		if _, _, err := store.LookupRefund(ctx, input); !errors.Is(err, refund.ErrInvalidInput) {
			t.Fatalf("LookupRefund invalid input returned %v, want invalid input", err)
		}
	}

	registerCases := []refund.RegisterRefundInput{
		{},
		{
			ID:             refund.RefundOrderID("not-a-uuid"),
			ClientID:       "client",
			RefundOrderNo:  "R-1",
			PaymentOrderID: payment.PaymentOrderID(payment.NewUUIDv4()),
		},
		{
			ID:             refund.RefundOrderID(payment.NewUUIDv4()),
			ClientID:       "",
			RefundOrderNo:  "R-1",
			PaymentOrderID: payment.PaymentOrderID(payment.NewUUIDv4()),
		},
		{
			ID:             refund.RefundOrderID(payment.NewUUIDv4()),
			ClientID:       "client",
			RefundOrderNo:  "bad number",
			PaymentOrderID: payment.PaymentOrderID(payment.NewUUIDv4()),
		},
		{
			ID:             refund.RefundOrderID(payment.NewUUIDv4()),
			ClientID:       "client",
			RefundOrderNo:  "R-1",
			PaymentOrderID: payment.PaymentOrderID("not-a-uuid"),
		},
	}
	for _, input := range registerCases {
		if _, err := store.RegisterRefund(ctx, input); !errors.Is(err, refund.ErrInvalidInput) {
			t.Fatalf("RegisterRefund invalid input returned %v, want invalid input", err)
		}
	}

	validOrder := refund.RefundOrder{
		ID:             refund.RefundOrderID(payment.NewUUIDv4()),
		ClientID:       "client",
		RefundOrderNo:  "R-1",
		PaymentOrderID: payment.PaymentOrderID(payment.NewUUIDv4()),
		Amount:         100,
		Currency:       "CNY",
		Result:         refund.ResultUnknown,
	}
	if _, err := store.ConfirmRefund(ctx, refund.RefundOrder{}, refund.ResultSucceeded); !errors.Is(err, refund.ErrInvalidInput) {
		t.Fatalf("ConfirmRefund invalid order returned %v, want invalid input", err)
	}
	if _, err := store.ConfirmRefund(ctx, validOrder, refund.ResultUnknown); !errors.Is(err, refund.ErrInvalidInput) {
		t.Fatalf("ConfirmRefund non-terminal result returned %v, want invalid input", err)
	}
	if _, err := store.ConfirmRefund(ctx, validOrder, refund.Result("MAYBE")); !errors.Is(err, refund.ErrInvalidInput) {
		t.Fatalf("ConfirmRefund unknown result returned %v, want invalid input", err)
	}
}

func TestRefundStoreUnavailableWithoutDatabase(t *testing.T) {
	ctx := context.Background()
	for _, store := range []*RefundStore{nil, NewRefundStore(nil)} {
		if _, _, err := store.LookupRefund(ctx, refund.QueryInput{ClientID: "client", RefundOrderNo: "R-1"}); !errors.Is(err, refund.ErrUnavailable) {
			t.Fatalf("LookupRefund without database returned %v, want unavailable", err)
		}
		if _, err := store.RegisterRefund(ctx, refund.RegisterRefundInput{}); !errors.Is(err, refund.ErrUnavailable) {
			t.Fatalf("RegisterRefund without database returned %v, want unavailable", err)
		}
		if _, err := store.ConfirmRefund(ctx, refund.RefundOrder{}, refund.ResultSucceeded); !errors.Is(err, refund.ErrUnavailable) {
			t.Fatalf("ConfirmRefund without database returned %v, want unavailable", err)
		}
	}
}

type refundStoreRollbackErrorTx struct {
	pgx.Tx
}

func (refundStoreRollbackErrorTx) Rollback(context.Context) error {
	return errors.New("refund store unit test: cleanup fault")
}

func TestRefundStoreConflictRecoveryRequiresTransactionExit(t *testing.T) {
	store := NewRefundStore(refundStoreUnitDB{})
	decision, err := store.recoverRegistrationConflict(
		context.Background(),
		refund.RegisterRefundInput{},
		refundStoreRollbackErrorTx{},
		pgx.ErrNoRows,
	)
	if !errors.Is(err, refund.ErrUnavailable) {
		t.Fatalf("conflict recovery with an unconfirmed rollback returned %v, want unavailable", err)
	}
	if decision.Outcome != "" {
		t.Fatal("conflict recovery with an unconfirmed rollback returned a business decision")
	}
}

type refundStoreCleanupContextTx struct {
	pgx.Tx
	received context.Context
}

func (tx *refundStoreCleanupContextTx) Rollback(ctx context.Context) error {
	tx.received = ctx
	return errors.New("refund store unit test: rollback fault")
}

func TestRollbackAfterReliableReadUsesRemainingOperationTime(t *testing.T) {
	parentDeadline := time.Now().Add(200 * time.Millisecond)
	ctx, cancel := context.WithDeadline(context.Background(), parentDeadline)
	defer cancel()

	tx := &refundStoreCleanupContextTx{}
	rollbackAfterReliableRead(ctx, tx)
	if tx.received == nil {
		t.Fatal("reliable-read cleanup did not attempt a rollback")
	}
	deadline, ok := tx.received.Deadline()
	if !ok {
		t.Fatal("reliable-read cleanup detached from the operation deadline")
	}
	if deadline.After(parentDeadline) {
		t.Fatal("reliable-read cleanup extended the operation deadline")
	}

	canceled, cancelCanceled := context.WithCancel(context.Background())
	cancelCanceled()
	canceledTx := &refundStoreCleanupContextTx{}
	rollbackAfterReliableRead(canceled, canceledTx)
	if canceledTx.received == nil {
		t.Fatal("reliable-read cleanup did not attempt a rollback after cancellation")
	}
	if !errors.Is(canceledTx.received.Err(), context.Canceled) {
		t.Fatal("reliable-read cleanup did not inherit operation cancellation")
	}
}

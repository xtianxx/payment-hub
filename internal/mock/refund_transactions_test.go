//go:build integration

package mock

// T021 target evidence for the Mock refund channel's immutable terminal facts.
// These tests use only the restricted runtime role from
// harness.OpenRefundPostgresPool, exactly like both Hub processes. Each case
// creates its own payment and refund identities; no table is truncated and no
// committed terminal fact is deleted. The launcher removes the whole dedicated
// refund database at the end of the run.

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"payment-hub/internal/payment"
	"payment-hub/internal/refund"
	"payment-hub/tests/harness"
)

const refundMockTestBudget = 5 * time.Second

func TestRefundMockTerminalEvidence(t *testing.T) {
	pool := harness.OpenRefundPostgresPool(t)

	t.Run("committed_failed_fact_is_not_reversed_by_late_success", func(t *testing.T) {
		order := refundMockSeedOrder(t, pool, 1234)
		ctx, cancel := context.WithTimeout(context.Background(), refundMockTestBudget)
		defer cancel()

		failed := NewRefundChannel(pool, func(context.Context, refund.RefundOrder) (refund.Result, error) {
			return refund.ResultFailed, nil
		})
		evidence, err := failed.InitiateRefund(ctx, order)
		if err != nil {
			t.Fatalf("first FAILED initiation error = %v, want nil", err)
		}
		requireRefundMockFact(t, evidence, refund.MockRefundSourceInitiation, order, refund.ResultFailed)

		before := refundMockStoredFact(t, pool, order)
		if before.found != true || before.result != refund.ResultFailed {
			t.Fatalf("stored fact = %+v, want one committed FAILED row", before)
		}

		// A later request for the same refund ID tries to decide SUCCEEDED. Its
		// unique-key arbitration must read the committed FAILED row and leave
		// the persistent effect at zero.
		lateSuccess := NewRefundChannel(pool, func(context.Context, refund.RefundOrder) (refund.Result, error) {
			return refund.ResultSucceeded, nil
		})
		evidence, err = lateSuccess.InitiateRefund(ctx, order)
		if err != nil {
			t.Fatalf("late successful initiation error = %v, want nil read-back", err)
		}
		requireRefundMockFact(t, evidence, refund.MockRefundSourceInitiation, order, refund.ResultFailed)

		after := refundMockStoredFact(t, pool, order)
		if after.found != true || after.result != refund.ResultFailed {
			t.Fatalf("late success rewrote the committed fact: %+v", after)
		}
		if after.count != 1 {
			t.Fatalf("late success produced %d facts for one refund ID, want 1", after.count)
		}
		if !after.decidedAt.Equal(before.decidedAt) {
			t.Fatalf("late success changed decided_at: got %s want %s", after.decidedAt, before.decidedAt)
		}
		if effects := refundMockSucceededEffects(t, pool, order.PaymentOrderID); effects != 0 {
			t.Fatalf("late success produced %d persistent refund effects, want 0", effects)
		}

		// Read-only verification sees the same sealed FAILED fact. It never
		// inserts a competing success row.
		evidence, err = lateSuccess.VerifyRefund(ctx, order)
		if err != nil {
			t.Fatalf("verification error = %v, want nil", err)
		}
		requireRefundMockFact(t, evidence, refund.MockRefundSourceVerification, order, refund.ResultFailed)

		final := refundMockStoredFact(t, pool, order)
		if final.count != 1 || final.result != refund.ResultFailed || !final.decidedAt.Equal(before.decidedAt) {
			t.Fatalf("verification changed the committed fact: %+v", final)
		}
	})

	t.Run("field_mismatch_does_not_create_an_effect", func(t *testing.T) {
		order := refundMockSeedOrder(t, pool, 987)
		ctx, cancel := context.WithTimeout(context.Background(), refundMockTestBudget)
		defer cancel()

		// The nil policy is the fixed production default: SUCCEEDED, without
		// consulting amount, currency, or any other business field.
		channel := NewRefundChannel(pool, nil)
		evidence, err := channel.InitiateRefund(ctx, order)
		if err != nil {
			t.Fatalf("default initiation error = %v, want nil", err)
		}
		requireRefundMockFact(t, evidence, refund.MockRefundSourceInitiation, order, refund.ResultSucceeded)

		before := refundMockStoredFact(t, pool, order)
		if before.count != 1 || before.result != refund.ResultSucceeded {
			t.Fatalf("stored fact = %+v, want one committed SUCCEEDED row", before)
		}
		if effects := refundMockSucceededEffects(t, pool, order.PaymentOrderID); effects != 1 {
			t.Fatalf("initial persistent refund effects = %d, want 1", effects)
		}

		cases := []struct {
			name    string
			mutate  func(*refund.RefundOrder)
			wantErr error
		}{
			{
				name: "payment_order_id",
				mutate: func(candidate *refund.RefundOrder) {
					candidate.PaymentOrderID = payment.PaymentOrderID(payment.NewUUIDv4())
				},
				wantErr: refund.ErrMockRefundMismatch,
			},
			{
				name:    "amount",
				mutate:  func(candidate *refund.RefundOrder) { candidate.Amount++ },
				wantErr: refund.ErrMockRefundMismatch,
			},
			{
				name:    "currency",
				mutate:  func(candidate *refund.RefundOrder) { candidate.Currency = "USD" },
				wantErr: refund.ErrInvalidMockRefundEvidence,
			},
		}
		for _, tc := range cases {
			tc := tc
			t.Run("verify_"+tc.name, func(t *testing.T) {
				mismatched := order
				tc.mutate(&mismatched)
				evidence, err := channel.VerifyRefund(ctx, mismatched)
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("VerifyRefund() error = %v, want %v", err, tc.wantErr)
				}
				if evidence.Fact != nil {
					t.Fatalf("VerifyRefund() returned evidence for a mismatched order")
				}
				refundMockRequireUnchanged(t, pool, order, before)
			})
		}

		// A mismatched refund ID cannot borrow the original row either. The
		// read-only path reports a legitimate absence, never a second effect.
		differentID := order
		differentID.ID = refund.RefundOrderID(payment.NewUUIDv4())
		evidence, err = channel.VerifyRefund(ctx, differentID)
		if err != nil {
			t.Fatalf("different refund ID verification error = %v, want nil absence", err)
		}
		if evidence.Fact != nil {
			t.Fatalf("different refund ID returned evidence, want a nil fact")
		}
		refundMockRequireUnchanged(t, pool, order, before)

		// A late initiation with a different amount must not add a fact and
		// must not be recorded as a FAILED outcome for this refund ID.
		lateMismatch := order
		lateMismatch.Amount++
		lateFailed := NewRefundChannel(pool, func(context.Context, refund.RefundOrder) (refund.Result, error) {
			return refund.ResultFailed, nil
		})
		evidence, err = lateFailed.InitiateRefund(ctx, lateMismatch)
		if !errors.Is(err, refund.ErrMockRefundMismatch) {
			t.Fatalf("mismatched late initiation error = %v, want %v", err, refund.ErrMockRefundMismatch)
		}
		if evidence.Fact != nil {
			t.Fatalf("mismatched late initiation returned evidence, want none")
		}
		refundMockRequireUnchanged(t, pool, order, before)
		if effects := refundMockSucceededEffects(t, pool, order.PaymentOrderID); effects != 1 {
			t.Fatalf("persistent refund effects after mismatches = %d, want 1", effects)
		}
	})
}

func requireRefundMockFact(
	t *testing.T,
	evidence refund.MockRefundEvidence,
	wantSource refund.MockRefundEvidenceSource,
	order refund.RefundOrder,
	wantResult refund.Result,
) {
	t.Helper()
	if evidence.Source != wantSource {
		t.Fatalf("evidence source = %q, want %q", evidence.Source, wantSource)
	}
	if evidence.Fact == nil {
		t.Fatalf("evidence fact is nil, want a sealed %s fact", wantResult)
	}
	fact := *evidence.Fact
	if !fact.Sealed() {
		t.Fatal("evidence fact is not sealed")
	}
	if fact.RefundID() != order.ID ||
		fact.PaymentOrderID() != order.PaymentOrderID ||
		fact.Amount() != order.Amount ||
		fact.Currency() != order.Currency {
		t.Fatalf("evidence fact identity does not match the refund order")
	}
	if fact.Result() != wantResult {
		t.Fatalf("evidence result = %q, want %q", fact.Result(), wantResult)
	}
}

type refundMockStored struct {
	found     bool
	count     int
	result    refund.Result
	amount    int64
	currency  string
	paymentID payment.PaymentOrderID
	decidedAt time.Time
}

func refundMockStoredFact(t *testing.T, pool *pgxpool.Pool, order refund.RefundOrder) refundMockStored {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), refundMockTestBudget)
	defer cancel()

	var (
		result, currency, paymentID string
		amount                      int64
		decidedAt                   time.Time
	)
	err := pool.QueryRow(ctx, `
		SELECT result, amount, currency, payment_order_id::text, decided_at
		FROM mock_refund_transactions
		WHERE refund_id = $1
	`, string(order.ID)).Scan(&result, &amount, &currency, &paymentID, &decidedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return refundMockStored{}
	}
	if err != nil {
		t.Fatalf("read stored Mock refund fact failed (%T)", err)
	}
	return refundMockStored{
		found:     true,
		count:     1,
		result:    refund.Result(result),
		amount:    amount,
		currency:  currency,
		paymentID: payment.PaymentOrderID(paymentID),
		decidedAt: decidedAt.UTC(),
	}
}

func refundMockRequireUnchanged(t *testing.T, pool *pgxpool.Pool, order refund.RefundOrder, before refundMockStored) {
	t.Helper()
	after := refundMockStoredFact(t, pool, order)
	if after != (refundMockStored{
		found:     true,
		count:     1,
		result:    before.result,
		amount:    before.amount,
		currency:  before.currency,
		paymentID: before.paymentID,
		decidedAt: before.decidedAt,
	}) {
		t.Fatalf("mismatched request changed the committed fact: got %+v want %+v", after, before)
	}
}

func refundMockSucceededEffects(t *testing.T, pool *pgxpool.Pool, paymentID payment.PaymentOrderID) int {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), refundMockTestBudget)
	defer cancel()

	var count int
	if err := pool.QueryRow(ctx, `
		SELECT count(*)
		FROM mock_refund_transactions
		WHERE payment_order_id = $1 AND result = 'SUCCEEDED'
	`, string(paymentID)).Scan(&count); err != nil {
		t.Fatalf("count persistent Mock refund effects failed (%T)", err)
	}
	return count
}

// refundMockSeedOrder creates one successful payment row and one UNKNOWN refund
// order for it. The restricted runtime role is allowed to insert both. Each
// call uses fresh identities so committed facts from other tests never affect
// this case.
func refundMockSeedOrder(t *testing.T, pool *pgxpool.Pool, amount int64) refund.RefundOrder {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), refundMockTestBudget)
	defer cancel()

	const clientID = "refundmock-client"
	paymentID := payment.PaymentOrderID(payment.NewUUIDv4())
	refundID := refund.RefundOrderID(payment.NewUUIDv4())
	businessOrderNo := "pay-" + payment.NewUUIDv4()
	refundOrderNo := "refund-" + payment.NewUUIDv4()

	if _, err := pool.Exec(ctx, `
		INSERT INTO payment_orders
			(id, client_id, business_order_no, amount, currency, result, registered_at, confirmed_at)
		VALUES ($1, $2, $3, $4, 'CNY', 'SUCCEEDED', clock_timestamp(), clock_timestamp())
	`, string(paymentID), clientID, businessOrderNo, amount); err != nil {
		t.Fatalf("seed Mock refund payment failed (%T)", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO refund_orders
			(id, client_id, refund_order_no, payment_order_id, amount, currency, registered_at)
		VALUES ($1, $2, $3, $4, $5, 'CNY', clock_timestamp())
	`, string(refundID), clientID, refundOrderNo, string(paymentID), amount); err != nil {
		t.Fatalf("seed Mock refund order failed (%T)", err)
	}

	return refund.RefundOrder{
		ID:             refundID,
		ClientID:       clientID,
		RefundOrderNo:  refundOrderNo,
		PaymentOrderID: paymentID,
		Amount:         amount,
		Currency:       "CNY",
		Result:         refund.ResultUnknown,
		RegisteredAt:   time.Now().UTC(),
	}
}

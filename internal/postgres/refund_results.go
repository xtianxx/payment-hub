package postgres

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"payment-hub/internal/payment"
	"payment-hub/internal/refund"
)

const (
	selectRefundForUpdateSQL = `SELECT id::text, client_id, refund_order_no, payment_order_id::text,
		amount, currency, result, registered_at, confirmed_at
		FROM refund_orders
		WHERE id = $1 AND client_id = $2 AND payment_order_id = $3
		FOR UPDATE`

	selectRefundByIDScopedSQL = `SELECT id::text, client_id, refund_order_no, payment_order_id::text,
		amount, currency, result, registered_at, confirmed_at
		FROM refund_orders
		WHERE id = $1 AND client_id = $2 AND payment_order_id = $3`

	confirmRefundSQL = `UPDATE refund_orders
		SET result = $4, confirmed_at = $5
		WHERE id = $1 AND client_id = $2 AND payment_order_id = $3
		  AND result = $6`
)

// ConfirmRefund conditionally advances one refund inside a short transaction.
// The lock order is fixed: the scoped original payment first, then the scoped
// refund row. This matches registration, so a new registration and a result
// confirmation for the same payment serialize instead of deadlocking.
//
// The UPDATE only matches UNKNOWN and carries the immutable identity in its
// WHERE clause. The migration trigger independently requires a committed
// same-ID/same-result Mock fact. An already confirmed row is read back without
// any UPDATE. On the single first-success update path, and only for an enabled
// client, one refund notification outbox row is inserted into this same
// transaction before the test-observation hook and COMMIT. An insert failure
// rolls the candidate result back with it. A SQL failure or an uncertain commit
// never returns the candidate terminal result as saved; an uncertain commit
// returns refund.ErrConfirmationIndeterminate and leaves resolution to the
// caller's bounded read-back.
func (s *RefundStore) ConfirmRefund(ctx context.Context, order refund.RefundOrder, result refund.Result) (refund.RefundOrder, error) {
	if s == nil || isNilDB(s.db) {
		return refund.RefundOrder{}, refund.ErrUnavailable
	}
	if ctx == nil {
		return refund.RefundOrder{}, refund.ErrUnavailable
	}
	if refund.ValidateRefundOrder(order) != nil {
		return refund.RefundOrder{}, refund.ErrInvalidInput
	}
	switch result {
	case refund.ResultSucceeded, refund.ResultFailed:
	default:
		return refund.RefundOrder{}, refund.ErrInvalidInput
	}
	if ctx.Err() != nil {
		return refund.RefundOrder{}, refund.ErrUnavailable
	}

	opCtx, cancel := context.WithTimeout(ctx, RefundConfirmationBudget)
	defer cancel()

	tx, err := s.db.BeginTx(opCtx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return refund.RefundOrder{}, refund.ErrUnavailable
	}
	if tx == nil {
		return refund.RefundOrder{}, refund.ErrUnavailable
	}
	defer func() { _ = rollbackRefundTx(opCtx, tx) }()

	// 1. Lock the original payment through the same client scope used by
	// registration. An absent or other-client payment is indistinguishable.
	lockedPayment, err := scanPaymentOrder(tx.QueryRow(opCtx, selectPaymentForRefundUpdateSQL,
		string(order.PaymentOrderID), order.ClientID))
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return refund.RefundOrder{}, refund.ErrNotFound
		}
		return refund.RefundOrder{}, refund.ErrUnavailable
	}
	if lockedPayment.ID != order.PaymentOrderID || lockedPayment.ClientID != order.ClientID {
		return refund.RefundOrder{}, refund.ErrUnavailable
	}

	// 2. Lock the exact refund row, scoped by client and original payment.
	current, err := scanRefundOrder(tx.QueryRow(opCtx, selectRefundForUpdateSQL,
		string(order.ID), order.ClientID, string(order.PaymentOrderID)))
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return refund.RefundOrder{}, refund.ErrNotFound
		}
		return refund.RefundOrder{}, refund.ErrUnavailable
	}
	if !refundStoreIdentityMatches(current, order) || refund.ValidateRefundOrder(current) != nil {
		return refund.RefundOrder{}, refund.ErrUnavailable
	}

	// An already committed terminal result is the only answer. Read it back
	// without an UPDATE so neither the result nor confirmed_at can be rewritten.
	// This decision came entirely from committed rows and issued no write, so a
	// cleanup failure cannot revoke it.
	if current.Result != refund.ResultUnknown {
		rollbackAfterReliableRead(opCtx, tx)
		return current, nil
	}
	if order.Result != refund.ResultUnknown {
		// The caller presented a terminal order while the locked row is still
		// UNKNOWN. That stale/forged candidate must not reach the UPDATE.
		return refund.RefundOrder{}, refund.ErrUnavailable
	}

	confirmedAt := time.Now().UTC().Truncate(time.Microsecond)
	tag, err := tx.Exec(opCtx, confirmRefundSQL,
		string(order.ID),
		order.ClientID,
		string(order.PaymentOrderID),
		string(result),
		confirmedAt,
		string(refund.ResultUnknown),
	)
	if err != nil {
		// This includes the migration trigger rejecting a missing or
		// mismatched Mock fact. The candidate remains unsaved.
		return refund.RefundOrder{}, refund.ErrUnavailable
	}
	if tag.RowsAffected() != 1 {
		// The row was locked and read UNKNOWN, so this is an unexpected
		// conditional miss. Read the current row without using the candidate.
		updated, readErr := scanRefundOrder(tx.QueryRow(opCtx, selectRefundByIDScopedSQL,
			string(order.ID), order.ClientID, string(order.PaymentOrderID)))
		if readErr != nil || refund.ValidateRefundOrder(updated) != nil {
			return refund.RefundOrder{}, refund.ErrUnavailable
		}
		if updated.Result == refund.ResultUnknown {
			return refund.RefundOrder{}, refund.ErrUnavailable
		}
		// The conditional update matched nothing and the locked row already
		// holds a terminal fact. Preserve that reliable state even if cleanup
		// itself reports an error.
		rollbackAfterReliableRead(opCtx, tx)
		return updated, nil
	}

	updated, err := scanRefundOrder(tx.QueryRow(opCtx, selectRefundByIDScopedSQL,
		string(order.ID), order.ClientID, string(order.PaymentOrderID)))
	if err != nil {
		return refund.RefundOrder{}, refund.ErrUnavailable
	}
	if refund.ValidateRefundOrder(updated) != nil ||
		updated.Result != result || updated.ConfirmedAt == nil {
		return refund.RefundOrder{}, refund.ErrUnavailable
	}

	// Only this actual UNKNOWN -> SUCCEEDED update path may create the durable
	// notification fact. The row is inserted inside the confirmation
	// transaction from the verified updated row; an insert failure must roll
	// the candidate refund result back with it. The notification ID stays
	// internal to this attempt and is not part of the API response.
	if updated.Result == refund.ResultSucceeded &&
		s.refundNotificationsEnabledFor(updated.ClientID) {
		if err := insertRefundNotificationOutbox(
			opCtx, tx, payment.NewUUIDv4(), updated, *updated.ConfirmedAt,
		); err != nil {
			return refund.RefundOrder{}, refund.ErrUnavailable
		}
	}

	// The pre-commit observation runs only after the candidate UPDATE, its
	// in-transaction re-read, and the optional outbox insert, immediately
	// before COMMIT. An explicit rollback
	// request can therefore actually undo the candidate; an ordinary error is
	// still a definite precommit failure.
	if s.hooks.BeforeConfirmationCommit != nil {
		if err := s.hooks.BeforeConfirmationCommit(opCtx, order.ID); err != nil {
			if errors.Is(err, refund.ErrHideRollbackReceipt) {
				if rollbackErr := rollbackHiddenReceiptTx(opCtx, tx); rollbackErr != nil {
					// Only a nil Rollback proves this invocation actually undid
					// the candidate. A closed transaction is not that proof.
					return refund.RefundOrder{}, rollbackErr
				}
				// The candidate was actually rolled back. Report exactly the
				// same indeterminate receipt a lost commit reply would produce.
				return refund.RefundOrder{}, refund.ErrConfirmationIndeterminate
			}
			if rollbackErr := rollbackRefundTx(opCtx, tx); rollbackErr != nil {
				// Failure or timeout of an ordinary rollback is not a hidden
				// receipt and must not be presented as one.
				return refund.RefundOrder{}, rollbackErr
			}
			return refund.RefundOrder{}, refund.ErrUnavailable
		}
	}

	if err := tx.Commit(opCtx); err != nil {
		if errors.Is(err, pgx.ErrTxCommitRollback) {
			// A definite rollback did not save the candidate.
			return refund.RefundOrder{}, refund.ErrUnavailable
		}
		// The commit outcome is unknown. Never return the candidate as saved;
		// the use case performs a bounded committed read-back.
		return refund.RefundOrder{}, refund.ErrConfirmationIndeterminate
	}

	if s.hooks.AfterConfirmationCommit != nil {
		if err := s.hooks.AfterConfirmationCommit(opCtx, order.ID); err != nil {
			// The commit may be durable, but this invocation cannot claim it.
			// The caller must resolve the result through a bounded read-back.
			return refund.RefundOrder{}, refund.ErrConfirmationIndeterminate
		}
	}

	return updated, nil
}

func refundStoreIdentityMatches(current, expected refund.RefundOrder) bool {
	return current.ID == expected.ID &&
		current.ClientID == expected.ClientID &&
		current.RefundOrderNo == expected.RefundOrderNo &&
		current.PaymentOrderID == expected.PaymentOrderID &&
		current.Amount == expected.Amount &&
		current.Currency == expected.Currency
}

package postgres

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"payment-hub/internal/payment"
	"payment-hub/internal/refund"
)

// Refund persistence uses the same narrow DB surface as the payment store. A
// *pgxpool.Pool satisfies it directly. Every refund decision is made in a
// short transaction; no transaction is held across a Mock call.
const (
	// RefundRegistrationBudget is the complete budget for one RegisterRefund
	// call: the committed binding precheck, connection acquisition, BEGIN,
	// payment lock, binding recheck, eligibility/blocking reads, INSERT,
	// optional test observation, COMMIT, and rollback. It is exported so
	// integration tests can hold a request inside the same limit.
	RefundRegistrationBudget = 2 * time.Second
	// RefundConfirmationBudget is the complete budget for one ConfirmRefund
	// call: BEGIN, the original-payment lock, the refund-row lock, the
	// conditional UPDATE, COMMIT, and the optional test observation.
	RefundConfirmationBudget = 2 * time.Second
	// RefundLookupBudget is the complete budget for one committed scoped read.
	RefundLookupBudget = 2 * time.Second
)

const (
	selectRefundByOrderNoSQL = `SELECT id::text, client_id, refund_order_no, payment_order_id::text,
		amount, currency, result, registered_at, confirmed_at
		FROM refund_orders
		WHERE client_id = $1 AND refund_order_no = $2`

	selectPaymentForRefundUpdateSQL = `SELECT id::text, client_id, business_order_no, amount, currency, result,
		mock_transaction_id::text, registered_at, confirmed_at
		FROM payment_orders
		WHERE id = $1 AND client_id = $2
		FOR UPDATE`

	selectActiveRefundForPaymentSQL = `SELECT id::text, client_id, refund_order_no, payment_order_id::text,
		amount, currency, result, registered_at, confirmed_at
		FROM refund_orders
		WHERE client_id = $1 AND payment_order_id = $2
		  AND result IN ('UNKNOWN', 'SUCCEEDED')
		LIMIT 1`

	insertRefundSQL = `INSERT INTO refund_orders
		(id, client_id, refund_order_no, payment_order_id, amount, currency, result, registered_at, confirmed_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
		ON CONFLICT (client_id, refund_order_no) DO NOTHING
		RETURNING id::text, client_id, refund_order_no, payment_order_id::text,
		          amount, currency, result, registered_at, confirmed_at`
)

// RefundHooks is the optional observation seam for refund persistence. The
// production constructor installs no hooks. Only tests (and a later test-mode
// adapter) may supply callbacks; nil callbacks are no-ops. A callback must not
// expose SQL, DSNs, raw driver errors, or transaction handles.
//
// The hooks model the commit boundaries needed to exercise recovery:
//   - Before* runs inside the short transaction immediately before COMMIT,
//     after every candidate write and in-transaction read. An ordinary error
//     is a definite precommit failure and rolls the transaction back. The
//     explicit refund.ErrHideRollbackReceipt control signal additionally asks
//     the store to perform that real rollback and then report an unknown commit
//     receipt; only a nil Rollback result may be reported that way, not an
//     already-closed transaction.
//   - After* runs only after COMMIT returned success. An error hides the
//     receipt without fabricating or resurrecting a database result.
type RefundHooks struct {
	BeforeRegistrationCommit func(context.Context, refund.RefundOrderID) error
	AfterRegistrationCommit  func(context.Context, refund.RefundOrderID) error
	BeforeConfirmationCommit func(context.Context, refund.RefundOrderID) error
	AfterConfirmationCommit  func(context.Context, refund.RefundOrderID) error
}

// RefundStore is the PostgreSQL persistence implementation of refund.Store.
// Its zero value is unusable; construct it with NewRefundStore.
type RefundStore struct {
	db    DB
	hooks RefundHooks
	// refundNotificationsEnabled is fixed when the refund store is assembled.
	// It is read-only afterwards and is never consulted to backfill an already
	// committed confirmation.
	refundNotificationsEnabled func(string) bool
}

// NewRefundStore returns a refund repository on the given database. A nil
// database makes every port method report refund.ErrUnavailable; nil hooks are
// normalized to no-ops.
func NewRefundStore(db DB) *RefundStore {
	if isNilDB(db) {
		db = nil
	}
	return &RefundStore{db: db}
}

// WithHooks returns an independent store configured with the optional
// observation seam. It never mutates the receiver. A nil receiver returns nil.
func (s *RefundStore) WithHooks(hooks RefundHooks) *RefundStore {
	if s == nil {
		return nil
	}
	clone := *s
	clone.hooks = hooks
	return &clone
}

var _ refund.Store = (*RefundStore)(nil)

// LookupRefund performs one ordinary committed read scoped to the
// authenticated client. It does not begin a transaction, lock a row, write
// records, or grant any Mock initiation right.
func (s *RefundStore) LookupRefund(ctx context.Context, input refund.QueryInput) (refund.RefundOrder, bool, error) {
	if s == nil || isNilDB(s.db) {
		return refund.RefundOrder{}, false, refund.ErrUnavailable
	}
	if ctx == nil {
		return refund.RefundOrder{}, false, refund.ErrUnavailable
	}
	if payment.ValidateClientID(input.ClientID) != nil || refund.ValidateRefundOrderNo(input.RefundOrderNo) != nil {
		return refund.RefundOrder{}, false, refund.ErrInvalidInput
	}
	if ctx.Err() != nil {
		return refund.RefundOrder{}, false, refund.ErrUnavailable
	}

	opCtx, cancel := context.WithTimeout(ctx, RefundLookupBudget)
	defer cancel()
	return queryRefundByOrderNo(opCtx, s.db, input.ClientID, input.RefundOrderNo)
}

// RegisterRefund implements the registration ordering fixed by the data model:
//
//  1. read the current client's binding by refund order number first;
//  2. only on a miss, lock the current client's original payment row;
//  3. re-read the binding in a new statement after the lock;
//  4. check the locked payment is SUCCEEDED;
//  5. read the same-payment UNKNOWN/SUCCEEDED blocking refund;
//  6. insert the new UNKNOWN row with the locked amount and currency.
//
// A winner is reported CREATED only after COMMIT returned success. A unique
// conflict ends the short transaction first and then reads the committed
// winner through a fresh statement, without locking the winner's other
// payment. An uncertain commit returns INDETERMINATE and never grants the
// initiation right; the use case performs a bounded read-back.
func (s *RefundStore) RegisterRefund(ctx context.Context, input refund.RegisterRefundInput) (refund.RegistrationDecision, error) {
	if s == nil || isNilDB(s.db) {
		return refund.RegistrationDecision{}, refund.ErrUnavailable
	}
	if ctx == nil {
		return refund.RegistrationDecision{}, refund.ErrUnavailable
	}
	if refund.ValidateRegisterRefundInput(input) != nil {
		return refund.RegistrationDecision{}, refund.ErrInvalidInput
	}
	if ctx.Err() != nil {
		return refund.RegistrationDecision{}, refund.ErrUnavailable
	}

	opCtx, cancel := context.WithTimeout(ctx, RefundRegistrationBudget)
	defer cancel()

	existing, found, err := queryRefundByOrderNo(opCtx, s.db, input.ClientID, input.RefundOrderNo)
	if err != nil {
		return refund.RegistrationDecision{}, err
	}
	if found {
		return registrationDecisionForExisting(existing, input)
	}

	tx, err := s.db.BeginTx(opCtx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return refund.RegistrationDecision{}, refund.ErrUnavailable
	}
	if tx == nil {
		return refund.RegistrationDecision{}, refund.ErrUnavailable
	}
	defer func() { _ = rollbackRefundTx(opCtx, tx) }()

	lockedPayment, err := scanPaymentOrder(tx.QueryRow(opCtx, selectPaymentForRefundUpdateSQL,
		string(input.PaymentOrderID), input.ClientID))
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			// The payment is absent or belongs to another client. Before
			// turning that into a reliable PAYMENT_NOT_FOUND, re-check the
			// client's refund-order binding in a fresh statement. A concurrent
			// binding may have committed after the initial precheck; binding
			// adjudication still comes first and must not be hidden by the
			// target payment check.
			existing, found, lookupErr := queryRefundByOrderNo(opCtx, tx, input.ClientID, input.RefundOrderNo)
			if lookupErr != nil {
				return refund.RegistrationDecision{}, refund.ErrUnavailable
			}
			if found {
				decision, decisionErr := registrationDecisionForExisting(existing, input)
				if decisionErr != nil {
					return refund.RegistrationDecision{}, decisionErr
				}
				rollbackAfterReliableRead(opCtx, tx)
				return decision, nil
			}
			rollbackAfterReliableRead(opCtx, tx)
			return registrationOnlyDecision(refund.RegistrationPaymentNotFound), nil
		}
		return refund.RegistrationDecision{}, refund.ErrUnavailable
	}
	if lockedPayment.ID != input.PaymentOrderID || lockedPayment.ClientID != input.ClientID {
		return refund.RegistrationDecision{}, refund.ErrUnavailable
	}

	// This is a new statement after the payment lock. It closes the
	// wait-then-insert race and never trusts the prelock snapshot.
	existing, found, err = queryRefundByOrderNo(opCtx, tx, input.ClientID, input.RefundOrderNo)
	if err != nil {
		return refund.RegistrationDecision{}, refund.ErrUnavailable
	}
	if found {
		decision, decisionErr := registrationDecisionForExisting(existing, input)
		if decisionErr != nil {
			return refund.RegistrationDecision{}, decisionErr
		}
		rollbackAfterReliableRead(opCtx, tx)
		return decision, nil
	}

	if lockedPayment.Result != payment.ResultSucceeded {
		rollbackAfterReliableRead(opCtx, tx)
		return registrationOnlyDecision(refund.RegistrationPaymentNotRefundable), nil
	}

	blocking, found, err := queryActiveRefundForPayment(opCtx, tx, input.ClientID, input.PaymentOrderID)
	if err != nil {
		return refund.RegistrationDecision{}, refund.ErrUnavailable
	}
	if found {
		decision, decisionErr := blockingRefundDecision(blocking)
		if decisionErr != nil {
			return refund.RegistrationDecision{}, decisionErr
		}
		rollbackAfterReliableRead(opCtx, tx)
		return decision, nil
	}

	registeredAt := time.Now().UTC().Truncate(time.Microsecond)
	order, err := scanRefundOrder(tx.QueryRow(opCtx, insertRefundSQL,
		string(input.ID),
		input.ClientID,
		input.RefundOrderNo,
		string(input.PaymentOrderID),
		lockedPayment.Amount,
		lockedPayment.Currency,
		string(refund.ResultUnknown),
		registeredAt,
		nil,
	))
	if err != nil {
		return s.recoverRegistrationConflict(opCtx, input, tx, err)
	}
	if order.ID != input.ID || order.ClientID != input.ClientID ||
		order.RefundOrderNo != input.RefundOrderNo || order.PaymentOrderID != input.PaymentOrderID ||
		order.Amount != lockedPayment.Amount || order.Currency != lockedPayment.Currency ||
		order.Result != refund.ResultUnknown || order.ConfirmedAt != nil {
		return refund.RegistrationDecision{}, refund.ErrUnavailable
	}
	if refund.ValidateRefundOrder(order) != nil {
		return refund.RegistrationDecision{}, refund.ErrUnavailable
	}

	if s.hooks.BeforeRegistrationCommit != nil {
		if err := s.hooks.BeforeRegistrationCommit(opCtx, input.ID); err != nil {
			if errors.Is(err, refund.ErrHideRollbackReceipt) {
				if rollbackErr := rollbackHiddenReceiptTx(opCtx, tx); rollbackErr != nil {
					// Only a nil Rollback proves this invocation actually undid
					// the candidate. A closed transaction is not that proof.
					return refund.RegistrationDecision{}, rollbackErr
				}
				// The candidate was actually rolled back. Report the same
				// uncertain receipt a lost commit reply would produce.
				return refund.RegistrationDecision{Outcome: refund.RegistrationIndeterminate}, nil
			}
			if rollbackErr := rollbackRefundTx(opCtx, tx); rollbackErr != nil {
				// A failed or timed-out ordinary rollback cannot be reported
				// as a completed one, and it cannot grant initiation.
				return refund.RegistrationDecision{}, rollbackErr
			}
			return refund.RegistrationDecision{}, refund.ErrUnavailable
		}
	}

	if err := tx.Commit(opCtx); err != nil {
		if errors.Is(err, pgx.ErrTxCommitRollback) {
			// A definite rollback is not a committed registration and grants
			// nothing. It is not an uncertain commit.
			return refund.RegistrationDecision{}, refund.ErrUnavailable
		}
		// Any other commit error leaves the receipt unknown. This call must
		// not initiate Mock even if a later read-back finds the row.
		return refund.RegistrationDecision{Outcome: refund.RegistrationIndeterminate}, nil
	}

	if s.hooks.AfterRegistrationCommit != nil {
		if err := s.hooks.AfterRegistrationCommit(opCtx, input.ID); err != nil {
			// The row may be committed, but the receipt is hidden. The only
			// safe classification is indeterminate without initiation.
			return refund.RegistrationDecision{Outcome: refund.RegistrationIndeterminate}, nil
		}
	}

	decision := refund.RegistrationDecision{
		Outcome: refund.RegistrationCreated,
		Order:   &order,
	}
	if refund.ValidateRegistrationDecision(decision) != nil {
		return refund.RegistrationDecision{}, refund.ErrUnavailable
	}
	return decision, nil
}

// recoverRegistrationConflict ends a failed insert transaction first, then
// reads the committed winner through a fresh statement. No query in this
// function locks the winner's other payment row.
func (s *RefundStore) recoverRegistrationConflict(ctx context.Context, input refund.RegisterRefundInput, tx pgx.Tx, insertErr error) (refund.RegistrationDecision, error) {
	var pgErr *pgconn.PgError
	unique := errors.As(insertErr, &pgErr) && pgErr.Code == "23505"
	orderNoConflict := unique && pgErr.ConstraintName == "refund_orders_client_refund_order_no_key"
	activeConflict := unique && pgErr.ConstraintName == "refund_orders_payment_active_key"
	noReturnedRow := errors.Is(insertErr, pgx.ErrNoRows)

	// The insert transaction has produced its verdict. Always leave it before
	// reading the committed winner; an aborted transaction cannot classify the
	// conflict and must not be used for the read-back.
	if err := rollbackRefundTx(ctx, tx); err != nil {
		return refund.RegistrationDecision{}, err
	}

	switch {
	case noReturnedRow || orderNoConflict:
		existing, found, err := queryRefundByOrderNo(ctx, s.db, input.ClientID, input.RefundOrderNo)
		if err != nil {
			return refund.RegistrationDecision{}, err
		}
		if !found {
			return refund.RegistrationDecision{}, refund.ErrUnavailable
		}
		return registrationDecisionForExisting(existing, input)

	case activeConflict:
		blocking, found, err := queryActiveRefundForPayment(ctx, s.db, input.ClientID, input.PaymentOrderID)
		if err != nil {
			return refund.RegistrationDecision{}, err
		}
		if !found {
			return refund.RegistrationDecision{}, refund.ErrUnavailable
		}
		return blockingRefundDecision(blocking)

	default:
		return refund.RegistrationDecision{}, refund.ErrUnavailable
	}
}

func registrationDecisionForExisting(existing refund.RefundOrder, input refund.RegisterRefundInput) (refund.RegistrationDecision, error) {
	if refund.ValidateRefundOrder(existing) != nil {
		return refund.RegistrationDecision{}, refund.ErrUnavailable
	}
	if existing.ClientID != input.ClientID || existing.RefundOrderNo != input.RefundOrderNo {
		return refund.RegistrationDecision{}, refund.ErrUnavailable
	}
	if existing.PaymentOrderID != input.PaymentOrderID {
		return registrationOnlyDecision(refund.RegistrationOrderNoConflict), nil
	}
	decision := refund.RegistrationDecision{
		Outcome: refund.RegistrationReused,
		Order:   &existing,
	}
	if refund.ValidateRegistrationDecision(decision) != nil {
		return refund.RegistrationDecision{}, refund.ErrUnavailable
	}
	return decision, nil
}

func blockingRefundDecision(blocking refund.RefundOrder) (refund.RegistrationDecision, error) {
	if refund.ValidateRefundOrder(blocking) != nil {
		return refund.RegistrationDecision{}, refund.ErrUnavailable
	}
	if blocking.Result != refund.ResultUnknown && blocking.Result != refund.ResultSucceeded {
		return refund.RegistrationDecision{}, refund.ErrUnavailable
	}
	decision := refund.RegistrationDecision{
		Outcome: refund.RegistrationBlocked,
		Blocking: &refund.BlockingRefund{
			RefundOrderNo: blocking.RefundOrderNo,
			Result:        blocking.Result,
		},
	}
	if refund.ValidateRegistrationDecision(decision) != nil {
		return refund.RegistrationDecision{}, refund.ErrUnavailable
	}
	return decision, nil
}

func registrationOnlyDecision(outcome refund.RegistrationOutcome) refund.RegistrationDecision {
	return refund.RegistrationDecision{Outcome: outcome}
}

func queryRefundByOrderNo(ctx context.Context, q queryRower, clientID, orderNo string) (refund.RefundOrder, bool, error) {
	order, err := scanRefundOrder(q.QueryRow(ctx, selectRefundByOrderNoSQL, clientID, orderNo))
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return refund.RefundOrder{}, false, nil
		}
		return refund.RefundOrder{}, false, refund.ErrUnavailable
	}
	if refund.ValidateRefundOrder(order) != nil {
		return refund.RefundOrder{}, false, refund.ErrUnavailable
	}
	return order, true, nil
}

func queryActiveRefundForPayment(ctx context.Context, q queryRower, clientID string, paymentID payment.PaymentOrderID) (refund.RefundOrder, bool, error) {
	order, err := scanRefundOrder(q.QueryRow(ctx, selectActiveRefundForPaymentSQL, clientID, string(paymentID)))
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return refund.RefundOrder{}, false, nil
		}
		return refund.RefundOrder{}, false, refund.ErrUnavailable
	}
	if refund.ValidateRefundOrder(order) != nil {
		return refund.RefundOrder{}, false, refund.ErrUnavailable
	}
	if order.Result != refund.ResultUnknown && order.Result != refund.ResultSucceeded {
		return refund.RefundOrder{}, false, refund.ErrUnavailable
	}
	return order, true, nil
}

func scanRefundOrder(row pgx.Row) (refund.RefundOrder, error) {
	var (
		idText        string
		clientID      string
		orderNo       string
		paymentIDText string
		amount        int64
		currency      string
		resultText    string
		registeredAt  time.Time
		confirmedAt   *time.Time
	)
	if err := row.Scan(
		&idText,
		&clientID,
		&orderNo,
		&paymentIDText,
		&amount,
		&currency,
		&resultText,
		&registeredAt,
		&confirmedAt,
	); err != nil {
		return refund.RefundOrder{}, err
	}

	var confirmed *time.Time
	if confirmedAt != nil {
		at := confirmedAt.UTC()
		confirmed = &at
	}
	return refund.RefundOrder{
		ID:             refund.RefundOrderID(idText),
		ClientID:       clientID,
		RefundOrderNo:  orderNo,
		PaymentOrderID: payment.PaymentOrderID(paymentIDText),
		Amount:         amount,
		Currency:       currency,
		Result:         refund.Result(resultText),
		RegisteredAt:   registeredAt.UTC(),
		ConfirmedAt:    confirmed,
	}, nil
}

// rollbackAfterReliableRead releases a transaction after a decision was
// derived only from already-committed rows and this attempt issued no write.
// Cleanup uses only the operation context's remaining time, never a new or
// extended budget; its failure must not revoke that reliable 200/404/409 fact.
// The deferred rollback retries and any remaining cleanup error is ignored.
// pgx still owns connection release even when a canceled Rollback fails. This
// helper must never be used after a write attempt, a failed insert, or an
// uncertain commit.
func rollbackAfterReliableRead(ctx context.Context, tx pgx.Tx) {
	_ = rollbackRefundTx(ctx, tx)
}

func rollbackRefundTx(ctx context.Context, tx pgx.Tx) error {
	if tx == nil {
		return nil
	}
	if err := tx.Rollback(ctx); err != nil && !errors.Is(err, pgx.ErrTxClosed) {
		return refund.ErrUnavailable
	}
	return nil
}

// rollbackHiddenReceiptTx is the strict rollback required by the explicit
// refund.ErrHideRollbackReceipt control seam. Only a nil Rollback result proves
// that this invocation actually undid the candidate. pgx.ErrTxClosed is not
// evidence of this call's rollback, so it is rejected here even though
// best-effort cleanup treats a closed transaction as already released.
func rollbackHiddenReceiptTx(ctx context.Context, tx pgx.Tx) error {
	if tx == nil {
		return refund.ErrUnavailable
	}
	if err := tx.Rollback(ctx); err != nil {
		return refund.ErrUnavailable
	}
	return nil
}

package mock

// Mock refund persistence. An initiation happens only after the Hub
// registration transaction has committed and outside that transaction. Each
// possible refund ID has exactly one immutable terminal row in
// mock_refund_transactions; the primary key is the atomic adjudication point
// for concurrent, retried, or late requests. The table is append-only: there
// is no update, delete, retry, or repair path here.
//
// A returned fact is evidence only after its transaction is known to have
// committed, or after one bounded read-only read-back of the same refund ID.
// No returned value is ever inferred from an uncommitted response. A committed
// FAILED row seals the ID; a later successful request for that ID reads the
// original failure and cannot create the Mock effect. A conflict on the
// per-payment SUCCEEDED index is never converted into a FAILED fact for the
// current refund.

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"payment-hub/internal/payment"
	"payment-hub/internal/refund"
)

const (
	// refundMockDatabaseBudget bounds one complete Mock refund database
	// operation: pool acquisition, SQL, commit, rollback, and the single
	// permitted commit-outcome read-back all share this window. It is always
	// clamped by the caller's context (the use-case Mock sub-budget).
	refundMockDatabaseBudget = 2 * time.Second
)

const (
	selectMockRefundFactSQL = `
		SELECT refund_id::text, payment_order_id::text, amount, currency, result, decided_at
		FROM mock_refund_transactions
		WHERE refund_id = $1
	`
	// The refund ID primary key is the arbitration point. ON CONFLICT DO
	// NOTHING turns a duplicate into a read-back of the already committed
	// winner. The per-payment SUCCEEDED partial unique index is deliberately
	// not an arbiter: a conflict there is a separate anomaly and must never
	// produce a FAILED row for the current refund.
	insertMockRefundFactSQL = `
		INSERT INTO mock_refund_transactions
			(refund_id, payment_order_id, amount, currency, result, decided_at)
		VALUES ($1, $2, $3, $4, $5, $6)
		ON CONFLICT (refund_id) DO NOTHING
		RETURNING refund_id::text, payment_order_id::text, amount, currency, result, decided_at
	`
)

// RefundChannel is the in-process Mock refund channel. It owns only its own
// terminal facts and never reads or mutates Hub refund orders. choose is the
// explicit per-channel result policy; nil means the channel always decides
// SUCCEEDED. The result is never selected from the amount, currency, order
// number, or any other business field.
type RefundChannel struct {
	db           DB
	choose       func(context.Context, refund.RefundOrder) (refund.Result, error)
	verifyEntry  func(context.Context, refund.RefundOrderID) error
	beforeCommit func(context.Context, refund.RefundOrderID) error
	afterCommit  func(context.Context, refund.RefundOrderID) error
}

var _ refund.Mock = (*RefundChannel)(nil)

// NewRefundChannel returns a Mock refund channel storing terminal facts in db.
// A nil choose uses the fixed default SUCCEEDED decision. The choose hook is an
// explicit test seam and must not infer a result from public request fields.
func NewRefundChannel(db DB, choose func(context.Context, refund.RefundOrder) (refund.Result, error)) *RefundChannel {
	if choose == nil {
		choose = defaultRefundResult
	}
	return &RefundChannel{db: db, choose: choose}
}

// WithVerificationEntry returns an independent channel with an optional test
// observer for verification entry. It cannot select a result or write a fact.
func (c *RefundChannel) WithVerificationEntry(entry func(context.Context, refund.RefundOrderID) error) *RefundChannel {
	if c == nil {
		return nil
	}
	configured := *c
	configured.verifyEntry = entry
	return &configured
}

// WithCommitHooks returns an independent channel with optional test observers
// around the commit of the one insert that actually produced the candidate row.
// before runs after that INSERT returned but before COMMIT; after runs only
// after COMMIT returned success. Neither hook can select a result or write a
// fact. A nil receiver returns nil.
//
// An ordinary before error aborts the candidate. The explicit
// refund.ErrHideRollbackReceipt signal requests a real rollback followed by the
// same single bounded read-back of the same refund ID; only a nil Rollback
// result counts as that rollback, and finding no committed row is unavailable,
// never a fabricated FAILED result. An after error leaves the committed row in
// place and uses that same one bounded read-back to recover its receipt. Hooks
// are value-copied by this method and nil hooks change no behavior.
func (c *RefundChannel) WithCommitHooks(before, after func(context.Context, refund.RefundOrderID) error) *RefundChannel {
	if c == nil {
		return nil
	}
	configured := *c
	configured.beforeCommit = before
	configured.afterCommit = after
	return &configured
}

func defaultRefundResult(context.Context, refund.RefundOrder) (refund.Result, error) {
	return refund.ResultSucceeded, nil
}

// InitiateRefund makes at most one independent insert attempt for one refund
// ID. It returns a sealed fact only when that fact is known to be committed:
// either the insert transaction committed, or a single bounded read-only read
// of the same refund ID found the original committed row. It never retries the
// insert and never connects to another refund ID to decide this one.
func (c *RefundChannel) InitiateRefund(ctx context.Context, order refund.RefundOrder) (refund.MockRefundEvidence, error) {
	if c == nil || c.db == nil || c.choose == nil || ctx == nil || ctx.Err() != nil {
		return refund.MockRefundEvidence{}, refund.ErrUnavailable
	}
	if refund.ValidateRefundOrder(order) != nil {
		return refund.MockRefundEvidence{}, refund.ErrInvalidMockRefundEvidence
	}

	result, err := c.choose(ctx, order)
	if err != nil || !terminalRefundResult(result) {
		return refund.MockRefundEvidence{}, refund.ErrUnavailable
	}
	if ctx.Err() != nil {
		return refund.MockRefundEvidence{}, refund.ErrUnavailable
	}

	databaseCtx, cancelDatabase := context.WithTimeout(ctx, refundMockDatabaseBudget)
	defer cancelDatabase()

	decidedAt := time.Now().UTC().Truncate(time.Microsecond)
	source := refund.MockRefundSourceInitiation

	tx, err := c.db.BeginTx(databaseCtx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil || tx == nil {
		return refund.MockRefundEvidence{}, refund.ErrUnavailable
	}
	txClosed := false
	defer func() {
		if !txClosed {
			// Rollback shares the same complete database window. It never
			// changes or deletes an existing Mock fact.
			_ = tx.Rollback(databaseCtx)
		}
	}()

	row := tx.QueryRow(databaseCtx, insertMockRefundFactSQL,
		string(order.ID),
		string(order.PaymentOrderID),
		order.Amount,
		order.Currency,
		string(result),
		decidedAt,
	)
	fact, inserted, err := scanMockRefundFact(row)
	if err != nil {
		_ = tx.Rollback(databaseCtx)
		txClosed = true
		// The insert did not confirm a new fact. Do not retry the effect and
		// do not turn the failure into a terminal result: perform the same
		// single bounded read-only read-back by refund ID. If a concurrent
		// request committed the winning fact, return it; otherwise the
		// initiation is unavailable. A conflict on the per-payment SUCCEEDED
		// index therefore can never mutate this refund into FAILED.
		return c.readRefundFact(databaseCtx, order, source, refund.ErrUnavailable)
	}
	if !inserted {
		// A concurrent or earlier request already committed a fact for this
		// refund ID (ON CONFLICT DO NOTHING). Leave the winning row untouched
		// and read it back outside the failed transaction.
		_ = tx.Rollback(databaseCtx)
		txClosed = true
		return c.readRefundFact(databaseCtx, order, source, refund.ErrUnavailable)
	}

	if c.beforeCommit != nil {
		if err := c.beforeCommit(databaseCtx, order.ID); err != nil {
			if errors.Is(err, refund.ErrHideRollbackReceipt) {
				if rollbackErr := tx.Rollback(databaseCtx); rollbackErr != nil {
					txClosed = true
					// Only a nil Rollback proves this invocation actually undid
					// the inserted candidate. An already-closed transaction is
					// not evidence of this call's rollback, so it cannot become
					// a hidden receipt or a read-back.
					return refund.MockRefundEvidence{}, refund.ErrUnavailable
				}
				txClosed = true
				// The inserted candidate was actually rolled back. Recover a
				// concurrently committed fact, if any, with the same single
				// bounded read-back used for an unknown commit. Finding none is
				// unavailable and never a fabricated terminal failure.
				return c.readRefundFact(databaseCtx, order, source, refund.ErrUnavailable)
			}
			// An ordinary precommit error fails normally with best-effort
			// rollback. It does not perform a read-back that could be mistaken
			// for a settled fact and it never retries the effect.
			_ = tx.Rollback(databaseCtx)
			txClosed = true
			return refund.MockRefundEvidence{}, refund.ErrUnavailable
		}
	}

	if err := tx.Commit(databaseCtx); err != nil {
		// The commit outcome is unknown. Rollback is unsafe/unnecessary after
		// a commit attempt; the transaction is already closed. Perform exactly
		// one bounded, read-only recovery by the same refund ID. A missing
		// row leaves the Hub result UNKNOWN; it is never reported as FAILED.
		txClosed = true
		return c.readRefundFact(databaseCtx, order, source, refund.ErrUnavailable)
	}
	txClosed = true

	if c.afterCommit != nil {
		if err := c.afterCommit(databaseCtx, order.ID); err != nil {
			// The row is committed, but this call cannot use the direct commit
			// receipt. Use the same one bounded read-back of the same refund ID
			// as the unknown-commit path; absence stays unavailable and never
			// becomes a fabricated FAILED result.
			return c.readRefundFact(databaseCtx, order, source, refund.ErrUnavailable)
		}
	}

	if err := matchingRefundFact(fact, order); err != nil {
		// The returned row came from this insert, so this is a defensive check
		// only. A mismatch still must not invent a terminal result.
		return refund.MockRefundEvidence{}, err
	}
	return refund.MockRefundEvidence{Source: source, Fact: &fact}, nil
}

// VerifyRefund reads the original committed Mock fact for the same Hub refund
// ID. It is strictly read-only: it never inserts, updates, deletes, repairs, or
// retries. A normal absence is a nil fact with nil error; an identity, stored
// value, or infrastructure anomaly is returned as a sanitized error and never
// as a candidate result.
func (c *RefundChannel) VerifyRefund(ctx context.Context, order refund.RefundOrder) (refund.MockRefundEvidence, error) {
	if c == nil || c.db == nil || ctx == nil || ctx.Err() != nil {
		return refund.MockRefundEvidence{}, refund.ErrUnavailable
	}
	if refund.ValidateRefundOrder(order) != nil {
		return refund.MockRefundEvidence{}, refund.ErrInvalidMockRefundEvidence
	}
	if c.verifyEntry != nil {
		if err := c.verifyEntry(ctx, order.ID); err != nil || ctx.Err() != nil {
			return refund.MockRefundEvidence{}, refund.ErrUnavailable
		}
	}

	databaseCtx, cancelDatabase := context.WithTimeout(ctx, refundMockDatabaseBudget)
	defer cancelDatabase()

	return c.readRefundFact(databaseCtx, order, refund.MockRefundSourceVerification, nil)
}

// readRefundFact performs the one bounded read-back used by both duplicate
// initiation and read-only verification. A committed row for the same refund
// ID is authoritative; it must match all four identity fields of the Hub
// refund order before it can become evidence. missingErr is nil only for the
// read-only verification path, where a normal absence is a legitimate nil
// fact. An initiation read-back that finds nothing is a sanitized failure: an
// attempted initiation that cannot produce committed evidence must never look
// like a valid non-fact answer.
func (c *RefundChannel) readRefundFact(
	ctx context.Context,
	order refund.RefundOrder,
	source refund.MockRefundEvidenceSource,
	missingErr error,
) (refund.MockRefundEvidence, error) {
	fact, found, err := findMockRefundFact(ctx, c.db, order.ID)
	if err != nil {
		if errors.Is(err, refund.ErrInvalidMockRefundEvidence) {
			return refund.MockRefundEvidence{}, err
		}
		return refund.MockRefundEvidence{}, refund.ErrUnavailable
	}
	if !found {
		if missingErr != nil {
			return refund.MockRefundEvidence{}, missingErr
		}
		// A normal not-found is a legitimate no-fact observation. It is not
		// proof of failure and never grants a new Mock attempt.
		return refund.MockRefundEvidence{Source: source}, nil
	}
	if err := matchingRefundFact(fact, order); err != nil {
		return refund.MockRefundEvidence{}, err
	}
	return refund.MockRefundEvidence{Source: source, Fact: &fact}, nil
}

func findMockRefundFact(ctx context.Context, db DB, refundID refund.RefundOrderID) (refund.MockRefundFact, bool, error) {
	return scanMockRefundFact(db.QueryRow(ctx, selectMockRefundFactSQL, string(refundID)))
}

func scanMockRefundFact(row pgx.Row) (refund.MockRefundFact, bool, error) {
	var (
		refundID, paymentOrderID, currency, result string
		amount                                     int64
		decidedAt                                  time.Time
	)
	err := row.Scan(&refundID, &paymentOrderID, &amount, &currency, &result, &decidedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return refund.MockRefundFact{}, false, nil
	}
	if err != nil {
		return refund.MockRefundFact{}, false, err
	}
	fact, err := refund.NewSealedMockRefundFact(
		refund.RefundOrderID(refundID),
		payment.PaymentOrderID(paymentOrderID),
		amount,
		currency,
		refund.Result(result),
		decidedAt.UTC(),
	)
	if err != nil {
		return refund.MockRefundFact{}, false, err
	}
	return fact, true, nil
}

// matchingRefundFact checks the four identity fields shared by the Hub refund
// order and the Mock terminal row: Hub refund ID, original payment ID, amount,
// and currency. Result and decision time come from the committed Mock fact and
// are not replaced by request values.
func matchingRefundFact(fact refund.MockRefundFact, order refund.RefundOrder) error {
	if !fact.Sealed() {
		return refund.ErrInvalidMockRefundEvidence
	}
	if fact.RefundID() != order.ID ||
		fact.PaymentOrderID() != order.PaymentOrderID ||
		fact.Amount() != order.Amount ||
		fact.Currency() != order.Currency {
		return refund.ErrMockRefundMismatch
	}
	return nil
}

func terminalRefundResult(result refund.Result) bool {
	return result == refund.ResultSucceeded || result == refund.ResultFailed
}

package postgres

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"payment-hub/internal/notification"
	"payment-hub/internal/payment"
)

const (
	refundNotificationEventType = "refund.succeeded"

	// refundNotificationCommitVerifyBudget is reserved from the shared
	// two-second notification transaction budget. A lost COMMIT reply may
	// consume the whole transaction window, so the exact read-back gets this
	// separate window inside the same caller-bounded budget instead of reusing
	// an already expired transaction context. The transaction itself uses only
	// the remainder, keeping one registration or finish, including its
	// read-back, inside the caller's cancellation and deadline.
	refundNotificationCommitVerifyBudget = 500 * time.Millisecond
	refundNotificationTransactionWindow  = notificationTransactionBudget - refundNotificationCommitVerifyBudget

	settleExpiredRefundNotificationAttemptsSQL = `UPDATE refund_notifications
		SET current_attempt_finished_at = current_attempt_deadline,
		    current_attempt_confirmed = FALSE,
		    next_attempt_at = CASE current_attempt_number
		        WHEN 1 THEN current_attempt_deadline + interval '5 seconds'
		        WHEN 2 THEN current_attempt_deadline + interval '30 seconds'
		        ELSE NULL
		    END,
		    status = CASE
		        WHEN current_attempt_number = 3 THEN 'EXHAUSTED'
		        ELSE status
		    END,
		    updated_at = $1
		WHERE status = 'PENDING'
		  AND current_attempt_finished_at IS NULL
		  AND current_attempt_deadline <= $1`

	selectReadyRefundNotificationSQL = `SELECT id::text, refund_id::text, payment_order_id::text,
		       client_id, refund_order_no, result, attempt_count
		FROM refund_notifications
		WHERE status = 'PENDING'
		  AND attempt_count < 3
		  AND (
		      attempt_count = 0
		      OR (
		          current_attempt_finished_at IS NOT NULL
		          AND next_attempt_at <= $1
		      )
		  )
		ORDER BY COALESCE(next_attempt_at, created_at), created_at, id
		FOR UPDATE SKIP LOCKED
		LIMIT 1`

	registerRefundNotificationAttemptSQL = `UPDATE refund_notifications
		SET attempt_count = attempt_count + 1,
		    current_attempt_number = attempt_count + 1,
		    current_attempt_registered_at = $2,
		    current_attempt_deadline = $3,
		    current_attempt_finished_at = NULL,
		    current_attempt_confirmed = NULL,
		    next_attempt_at = NULL,
		    updated_at = $2
		WHERE id = $1
		  AND status = 'PENDING'
		  AND attempt_count = $4`

	selectRegisteredRefundNotificationAttemptSQL = `SELECT status, attempt_count,
		       refund_id::text, payment_order_id::text, client_id, refund_order_no, result,
		       current_attempt_number, current_attempt_registered_at,
		       current_attempt_deadline, current_attempt_finished_at
		FROM refund_notifications
		WHERE id = $1`

	selectRefundNotificationAttemptForFinishSQL = `SELECT status, attempt_count,
		       refund_id::text, payment_order_id::text, client_id, refund_order_no, result,
		       current_attempt_number, current_attempt_registered_at,
		       current_attempt_deadline, current_attempt_finished_at,
		       current_attempt_confirmed, last_failure
		FROM refund_notifications
		WHERE id = $1 AND client_id = $2
		FOR UPDATE`

	finishRefundNotificationAttemptSQL = `UPDATE refund_notifications
		SET status = $4,
		    current_attempt_finished_at = $3,
		    current_attempt_confirmed = $5,
		    last_failure = COALESCE($6, last_failure),
		    next_attempt_at = $7,
		    confirmed_at = $8,
		    updated_at = $3
		WHERE id = $1
		  AND status = 'PENDING'
		  AND attempt_count = $2
		  AND current_attempt_number = $2
		  AND current_attempt_finished_at IS NULL
		  AND current_attempt_registered_at = $9
		  AND current_attempt_deadline = $10`

	selectFinishedRefundNotificationAttemptSQL = `SELECT status, attempt_count,
		       current_attempt_number, current_attempt_finished_at,
		       current_attempt_confirmed, last_failure, next_attempt_at, confirmed_at
		FROM refund_notifications
		WHERE id = $1 AND client_id = $2`
)

var _ notification.RefundRepository = (*RefundStore)(nil)

// RegisterNext settles refund registrations whose saved deadline has elapsed
// and registers at most one ready refund-notification attempt. The attempt row
// and its incremented counter are committed before the returned attempt may be
// sent. If the commit reply is lost, only the same notification and attempt
// number may be read back in the reserved verification window of the same
// caller-bounded budget; an unverified registration returns an error and must
// not be sent.
func (s *RefundStore) RegisterNext(ctx context.Context, now time.Time) (*notification.RefundAttempt, error) {
	if s == nil || isNilDB(s.db) {
		return nil, errNotificationUnavailable
	}
	if ctx == nil || now.IsZero() {
		return nil, errNotificationInvalidInput
	}
	now = now.UTC().Truncate(time.Microsecond)
	if ctx.Err() != nil {
		return nil, errNotificationUnavailable
	}

	budgetCtx, budgetCancel := context.WithTimeout(ctx, notificationTransactionBudget)
	defer budgetCancel()

	opCtx, cancel := context.WithTimeout(budgetCtx, refundNotificationTransactionWindow)
	defer cancel()

	tx, err := s.db.BeginTx(opCtx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil || tx == nil {
		return nil, errNotificationUnavailable
	}
	defer func() { _ = tx.Rollback(opCtx) }()

	// Abandoned refund registrations end at their saved deadline, not when a
	// later poll notices them. No failure category is invented here.
	if _, err := tx.Exec(opCtx, settleExpiredRefundNotificationAttemptsSQL, now); err != nil {
		_ = tx.Rollback(opCtx)
		return nil, errNotificationUnavailable
	}

	var (
		notificationID string
		refundID       string
		paymentOrderID string
		clientID       string
		refundOrderNo  string
		result         string
		attemptCount   int16
	)
	err = tx.QueryRow(opCtx, selectReadyRefundNotificationSQL, now).Scan(
		&notificationID,
		&refundID,
		&paymentOrderID,
		&clientID,
		&refundOrderNo,
		&result,
		&attemptCount,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		if err := tx.Commit(opCtx); err != nil {
			return nil, errNotificationUnavailable
		}
		return nil, nil
	}
	if err != nil {
		_ = tx.Rollback(opCtx)
		return nil, errNotificationUnavailable
	}

	number := int(attemptCount) + 1
	deadline := now.Add(notification.AttemptBudget)
	tag, err := tx.Exec(opCtx, registerRefundNotificationAttemptSQL,
		notificationID,
		now,
		deadline,
		attemptCount,
	)
	if err != nil {
		_ = tx.Rollback(opCtx)
		return nil, errNotificationUnavailable
	}
	if tag.RowsAffected() != 1 {
		_ = tx.Rollback(opCtx)
		return nil, errNotificationUnavailable
	}

	attempt := &notification.RefundAttempt{
		ClientID: clientID,
		Message: notification.RefundMessage{
			EventType:      refundNotificationEventType,
			NotificationID: notificationID,
			PaymentID:      paymentOrderID,
			RefundID:       refundID,
			RefundOrderNo:  refundOrderNo,
			Result:         result,
		},
		Number:       number,
		RegisteredAt: now,
		Deadline:     deadline,
	}
	if !validRefundNotificationAttempt(*attempt) {
		_ = tx.Rollback(opCtx)
		return nil, errNotificationUnavailable
	}

	if err := tx.Commit(opCtx); err != nil {
		if errors.Is(err, pgx.ErrTxCommitRollback) {
			return nil, errNotificationUnavailable
		}
		// The commit reply is unknown. Only a read-back of this exact
		// notification and attempt number may authorize the send. The lost
		// reply may already have exhausted the transaction window, so use the
		// reserved verification window inside the same caller-bounded budget
		// rather than the expired transaction context.
		_ = tx.Rollback(opCtx)
		verifyCtx, verifyCancel := context.WithTimeout(budgetCtx, refundNotificationCommitVerifyBudget)
		defer verifyCancel()
		if verifyErr := s.verifyRegisteredRefundNotificationAttempt(verifyCtx, attempt); verifyErr != nil {
			return nil, errNotificationIndeterminate
		}
		return attempt, nil
	}
	return attempt, nil
}

func (s *RefundStore) verifyRegisteredRefundNotificationAttempt(ctx context.Context, attempt *notification.RefundAttempt) error {
	if s == nil || isNilDB(s.db) || attempt == nil {
		return errNotificationUnavailable
	}
	var (
		status        string
		attemptCount  int16
		refundID      string
		paymentID     string
		clientID      string
		refundOrderNo string
		result        string
		number        *int16
		registeredAt  *time.Time
		deadline      *time.Time
		finishedAt    *time.Time
	)
	err := s.db.QueryRow(ctx, selectRegisteredRefundNotificationAttemptSQL,
		attempt.Message.NotificationID,
	).Scan(
		&status,
		&attemptCount,
		&refundID,
		&paymentID,
		&clientID,
		&refundOrderNo,
		&result,
		&number,
		&registeredAt,
		&deadline,
		&finishedAt,
	)
	if err != nil {
		return errNotificationIndeterminate
	}
	if status != notificationStatusPending ||
		int(attemptCount) != attempt.Number ||
		refundID != attempt.Message.RefundID ||
		paymentID != attempt.Message.PaymentID ||
		clientID != attempt.ClientID ||
		refundOrderNo != attempt.Message.RefundOrderNo ||
		result != attempt.Message.Result ||
		attempt.Message.EventType != refundNotificationEventType ||
		number == nil || int(*number) != attempt.Number ||
		registeredAt == nil || !registeredAt.Equal(attempt.RegisteredAt) ||
		deadline == nil || !deadline.Equal(attempt.Deadline) ||
		finishedAt != nil {
		return errNotificationIndeterminate
	}
	return nil
}

// Finish records the end of one current refund attempt and, in the same
// transaction, either confirms the notification, schedules the next earliest
// attempt, or exhausts it. Terminal notifications and old attempt numbers are
// never rewritten. A confirmation received at or after the persisted deadline
// is rejected rather than saved as valid. If the commit reply is lost, the
// persisted outcome is read back in the reserved verification window of the
// same caller-bounded budget; only an exact read-back may report success.
func (s *RefundStore) Finish(ctx context.Context, attempt notification.RefundAttempt, outcome notification.Outcome) error {
	if s == nil || isNilDB(s.db) {
		return errNotificationUnavailable
	}
	if ctx == nil || !validRefundNotificationAttempt(attempt) || !validNotificationOutcome(outcome) {
		return errNotificationInvalidInput
	}
	// The shared outcome type has an unobserved marker. In refund inspection
	// an unobserved reason is absent, not a new failure category.
	if outcome.Failure == notification.FailureUnobserved {
		outcome.Failure = ""
	}
	registeredAt := attempt.RegisteredAt.UTC().Truncate(time.Microsecond)
	deadline := attempt.Deadline.UTC().Truncate(time.Microsecond)
	finishedAt := outcome.FinishedAt.UTC().Truncate(time.Microsecond)
	if finishedAt.Before(registeredAt) {
		return errNotificationInvalidInput
	}
	if outcome.Confirmed && !finishedAt.Before(deadline) {
		return errNotificationLateConfirmation
	}
	if ctx.Err() != nil {
		return errNotificationUnavailable
	}

	budgetCtx, budgetCancel := context.WithTimeout(ctx, notificationTransactionBudget)
	defer budgetCancel()

	opCtx, cancel := context.WithTimeout(budgetCtx, refundNotificationTransactionWindow)
	defer cancel()

	tx, err := s.db.BeginTx(opCtx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil || tx == nil {
		return errNotificationUnavailable
	}
	defer func() { _ = tx.Rollback(opCtx) }()

	var (
		status            string
		attemptCount      int16
		refundID          string
		paymentOrderID    string
		clientID          string
		refundOrderNo     string
		result            string
		currentNumber     *int16
		currentRegistered *time.Time
		currentDeadline   *time.Time
		currentFinishedAt *time.Time
		currentConfirmed  *bool
		lastFailure       *string
	)
	err = tx.QueryRow(opCtx, selectRefundNotificationAttemptForFinishSQL,
		attempt.Message.NotificationID,
		attempt.ClientID,
	).Scan(
		&status,
		&attemptCount,
		&refundID,
		&paymentOrderID,
		&clientID,
		&refundOrderNo,
		&result,
		&currentNumber,
		&currentRegistered,
		&currentDeadline,
		&currentFinishedAt,
		&currentConfirmed,
		&lastFailure,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		_ = tx.Rollback(opCtx)
		return errNotificationAttemptStale
	}
	if err != nil {
		_ = tx.Rollback(opCtx)
		return errNotificationUnavailable
	}

	if !refundNotificationAttemptIdentityMatches(attempt, refundID, paymentOrderID, clientID, refundOrderNo, result) {
		_ = tx.Rollback(opCtx)
		return errNotificationAttemptStale
	}
	if status != notificationStatusPending {
		return nil
	}
	if currentNumber == nil || int(*currentNumber) != attempt.Number || int(attemptCount) != attempt.Number {
		return nil
	}
	if currentFinishedAt != nil {
		if notificationOutcomeMatches(outcome, currentFinishedAt, currentConfirmed, lastFailure, finishedAt) {
			return nil
		}
		return errNotificationAttemptStale
	}
	if currentRegistered == nil || !currentRegistered.Equal(registeredAt) ||
		currentDeadline == nil || !currentDeadline.Equal(deadline) {
		return errNotificationAttemptStale
	}

	newStatus := notificationStatusPending
	var confirmedAt *time.Time
	var nextAttemptAt *time.Time
	if outcome.Confirmed {
		newStatus = notificationStatusConfirmed
		at := finishedAt
		confirmedAt = &at
	} else if attempt.Number == notification.MaxAttempts {
		newStatus = notificationStatusExhausted
	} else {
		next := finishedAt.Add(retryDelay(attempt.Number))
		nextAttemptAt = &next
	}

	var failure *string
	if !outcome.Confirmed && outcome.Failure != "" {
		value := string(outcome.Failure)
		failure = &value
	}

	tag, err := tx.Exec(opCtx, finishRefundNotificationAttemptSQL,
		attempt.Message.NotificationID,
		attempt.Number,
		finishedAt,
		newStatus,
		outcome.Confirmed,
		failure,
		nextAttemptAt,
		confirmedAt,
		registeredAt,
		deadline,
	)
	if err != nil {
		_ = tx.Rollback(opCtx)
		return errNotificationUnavailable
	}
	if tag.RowsAffected() != 1 {
		_ = tx.Rollback(opCtx)
		return errNotificationAttemptStale
	}

	if err := tx.Commit(opCtx); err != nil {
		if errors.Is(err, pgx.ErrTxCommitRollback) {
			return errNotificationUnavailable
		}
		// The commit reply is unknown. The lost reply may already have
		// exhausted the transaction window; read the persisted outcome back
		// with the reserved verification window inside the same caller-bounded
		// budget. The Finish caller is already detached from the HTTP wait, so
		// this read-back is not limited by the original attempt deadline. Only
		// an exact read-back may report success.
		_ = tx.Rollback(opCtx)
		verifyCtx, verifyCancel := context.WithTimeout(budgetCtx, refundNotificationCommitVerifyBudget)
		defer verifyCancel()
		if verifyErr := s.verifyFinishedRefundNotificationAttempt(verifyCtx, attempt, outcome, finishedAt); verifyErr != nil {
			return errNotificationIndeterminate
		}
		return nil
	}
	return nil
}

func (s *RefundStore) verifyFinishedRefundNotificationAttempt(
	ctx context.Context,
	attempt notification.RefundAttempt,
	outcome notification.Outcome,
	finishedAt time.Time,
) error {
	if s == nil || isNilDB(s.db) {
		return errNotificationUnavailable
	}
	var (
		status            string
		attemptCount      int16
		currentNumber     *int16
		currentFinishedAt *time.Time
		currentConfirmed  *bool
		lastFailure       *string
		nextAttemptAt     *time.Time
		confirmedAt       *time.Time
	)
	err := s.db.QueryRow(ctx, selectFinishedRefundNotificationAttemptSQL,
		attempt.Message.NotificationID,
		attempt.ClientID,
	).Scan(
		&status,
		&attemptCount,
		&currentNumber,
		&currentFinishedAt,
		&currentConfirmed,
		&lastFailure,
		&nextAttemptAt,
		&confirmedAt,
	)
	if err != nil {
		return errNotificationIndeterminate
	}
	if int(attemptCount) != attempt.Number ||
		currentNumber == nil || int(*currentNumber) != attempt.Number ||
		currentFinishedAt == nil || !currentFinishedAt.Equal(finishedAt) ||
		currentConfirmed == nil || *currentConfirmed != outcome.Confirmed {
		return errNotificationIndeterminate
	}
	if outcome.Confirmed {
		if status != notificationStatusConfirmed ||
			confirmedAt == nil || !confirmedAt.Equal(finishedAt) ||
			nextAttemptAt != nil {
			return errNotificationIndeterminate
		}
		return nil
	}
	if attempt.Number == notification.MaxAttempts {
		if status != notificationStatusExhausted || nextAttemptAt != nil {
			return errNotificationIndeterminate
		}
	} else if status != notificationStatusPending ||
		nextAttemptAt == nil || !nextAttemptAt.Equal(finishedAt.Add(retryDelay(attempt.Number))) ||
		confirmedAt != nil {
		return errNotificationIndeterminate
	}
	if outcome.Failure != "" {
		if lastFailure == nil || *lastFailure != string(outcome.Failure) {
			return errNotificationIndeterminate
		}
	}
	return nil
}

func refundNotificationAttemptIdentityMatches(
	attempt notification.RefundAttempt,
	refundID, paymentOrderID, clientID, refundOrderNo, result string,
) bool {
	return attempt.Message.NotificationID != "" &&
		attempt.ClientID == clientID &&
		attempt.Message.EventType == refundNotificationEventType &&
		attempt.Message.RefundID == refundID &&
		attempt.Message.PaymentID == paymentOrderID &&
		attempt.Message.RefundOrderNo == refundOrderNo &&
		attempt.Message.Result == result
}

func validRefundNotificationAttempt(attempt notification.RefundAttempt) bool {
	if attempt.Number < 1 || attempt.Number > notification.MaxAttempts {
		return false
	}
	if attempt.RegisteredAt.IsZero() ||
		attempt.Deadline.IsZero() ||
		!attempt.Deadline.After(attempt.RegisteredAt) {
		return false
	}
	if attempt.ClientID == "" ||
		attempt.Message.EventType != refundNotificationEventType ||
		attempt.Message.NotificationID == "" ||
		payment.ValidateUUIDv4(attempt.Message.NotificationID) != nil ||
		payment.ValidateUUIDv4(attempt.Message.PaymentID) != nil ||
		payment.ValidateUUIDv4(attempt.Message.RefundID) != nil ||
		payment.ValidateClientID(attempt.ClientID) != nil ||
		payment.ValidateBusinessOrderNo(attempt.Message.RefundOrderNo) != nil ||
		attempt.Message.Result != string(payment.ResultSucceeded) {
		return false
	}
	return true
}

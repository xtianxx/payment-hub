package postgres

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"payment-hub/internal/notification"
	"payment-hub/internal/payment"
)

// notificationTransactionBudget bounds one attempt-registration or
// attempt-finish short transaction, including its bounded read-back.
const notificationTransactionBudget = 2 * time.Second

const (
	notificationStatusPending   = "PENDING"
	notificationStatusConfirmed = "CONFIRMED"
	notificationStatusExhausted = "EXHAUSTED"
)

var _ notification.Repository = (*Store)(nil)

var errNotificationLateConfirmation = errors.New("postgres: notification confirmation is not before the persisted deadline")

const (
	settleExpiredNotificationAttemptsSQL = `UPDATE payment_notifications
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

	selectReadyNotificationSQL = `SELECT id::text, payment_order_id::text, client_id,
		       business_order_no, result, attempt_count
		FROM payment_notifications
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

	registerNotificationAttemptSQL = `UPDATE payment_notifications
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

	selectRegisteredNotificationAttemptSQL = `SELECT status, attempt_count,
		       current_attempt_number, current_attempt_registered_at,
		       current_attempt_deadline, current_attempt_finished_at
		FROM payment_notifications
		WHERE id = $1`

	selectNotificationAttemptForFinishSQL = `SELECT status, attempt_count,
		       payment_order_id::text, business_order_no, result,
		       current_attempt_number, current_attempt_registered_at,
		       current_attempt_deadline, current_attempt_finished_at,
		       current_attempt_confirmed, last_failure
		FROM payment_notifications
		WHERE id = $1 AND client_id = $2
		FOR UPDATE`

	finishNotificationAttemptSQL = `UPDATE payment_notifications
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

	selectFinishedNotificationAttemptSQL = `SELECT status, attempt_count,
		       current_attempt_number, current_attempt_finished_at,
		       current_attempt_confirmed, last_failure, next_attempt_at, confirmed_at
		FROM payment_notifications
		WHERE id = $1 AND client_id = $2`
)

// RegisterNext settles registrations whose saved deadline has elapsed and then
// registers at most one ready notification attempt. The attempt row and its
// incremented counter are committed before the returned Attempt may be sent. If
// that commit reply is lost, only the same notification and number are read
// back; an unverified registration returns an error and must not be sent.
func (s *Store) RegisterNext(ctx context.Context, now time.Time) (*notification.Attempt, error) {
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

	opCtx, cancel := context.WithTimeout(ctx, notificationTransactionBudget)
	defer cancel()

	tx, err := s.db.BeginTx(opCtx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil || tx == nil {
		return nil, errNotificationUnavailable
	}
	defer func() { _ = tx.Rollback(opCtx) }()

	// Abandoned registrations end at their saved deadline, not at the moment
	// recovery noticed them. That keeps the 5s/30s retry bases stable across
	// restarts. No failure category is invented here: last_failure keeps the
	// most recently known sanitized value, or stays NULL when none is known.
	if _, err := tx.Exec(opCtx, settleExpiredNotificationAttemptsSQL, now); err != nil {
		_ = tx.Rollback(opCtx)
		return nil, errNotificationUnavailable
	}

	var (
		notificationID  string
		paymentOrderID  string
		clientID        string
		businessOrderNo string
		result          string
		attemptCount    int16
	)
	err = tx.QueryRow(opCtx, selectReadyNotificationSQL, now).Scan(
		&notificationID,
		&paymentOrderID,
		&clientID,
		&businessOrderNo,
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
	tag, err := tx.Exec(opCtx, registerNotificationAttemptSQL,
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

	attempt := &notification.Attempt{
		ClientID: clientID,
		Message: notification.Message{
			NotificationID:  notificationID,
			PaymentID:       paymentOrderID,
			BusinessOrderNo: businessOrderNo,
			Result:          result,
		},
		Number:       number,
		RegisteredAt: now,
		Deadline:     deadline,
	}

	if err := tx.Commit(opCtx); err != nil {
		if errors.Is(err, pgx.ErrTxCommitRollback) {
			return nil, errNotificationUnavailable
		}
		// The commit reply is unknown. Only a read-back of this exact
		// notification and attempt number may authorize the send.
		_ = tx.Rollback(opCtx)
		if verifyErr := s.verifyRegisteredNotificationAttempt(opCtx, attempt); verifyErr != nil {
			return nil, errNotificationIndeterminate
		}
		return attempt, nil
	}
	return attempt, nil
}

func (s *Store) verifyRegisteredNotificationAttempt(ctx context.Context, attempt *notification.Attempt) error {
	if s == nil || isNilDB(s.db) || attempt == nil {
		return errNotificationUnavailable
	}
	var (
		status       string
		attemptCount int16
		number       *int16
		registeredAt *time.Time
		deadline     *time.Time
		finishedAt   *time.Time
	)
	err := s.db.QueryRow(ctx, selectRegisteredNotificationAttemptSQL, attempt.Message.NotificationID).Scan(
		&status,
		&attemptCount,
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
		number == nil || int(*number) != attempt.Number ||
		registeredAt == nil || !registeredAt.Equal(attempt.RegisteredAt) ||
		deadline == nil || !deadline.Equal(attempt.Deadline) ||
		finishedAt != nil {
		return errNotificationIndeterminate
	}
	return nil
}

// Finish records the end of one current attempt and, in the same transaction,
// either confirms the notification, schedules the next earliest attempt, or
// exhausts it. Terminal notifications and old attempt numbers are never
// rewritten. An unconfirmed outcome without a new sanitized failure keeps the
// most recently known failure instead of clearing or replacing it. An unknown
// commit is verified by notification ID and attempt number before this call
// reports success.
func (s *Store) Finish(ctx context.Context, attempt notification.Attempt, outcome notification.Outcome) error {
	if s == nil || isNilDB(s.db) {
		return errNotificationUnavailable
	}
	if ctx == nil || !validNotificationAttempt(attempt) || !validNotificationOutcome(outcome) {
		return errNotificationInvalidInput
	}
	registeredAt := attempt.RegisteredAt.UTC().Truncate(time.Microsecond)
	deadline := attempt.Deadline.UTC().Truncate(time.Microsecond)
	finishedAt := outcome.FinishedAt.UTC().Truncate(time.Microsecond)
	if finishedAt.Before(registeredAt) {
		return errNotificationInvalidInput
	}
	// The deadline limits complete receipt, not the later database commit.
	// Confirmed outcomes are therefore accepted only when their persisted
	// microsecond receipt time is strictly before the persisted deadline, even
	// if this call runs after that deadline in wall-clock terms.
	if outcome.Confirmed && !finishedAt.Before(deadline) {
		return errNotificationLateConfirmation
	}
	if ctx.Err() != nil {
		return errNotificationUnavailable
	}

	opCtx, cancel := context.WithTimeout(ctx, notificationTransactionBudget)
	defer cancel()

	tx, err := s.db.BeginTx(opCtx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil || tx == nil {
		return errNotificationUnavailable
	}
	defer func() { _ = tx.Rollback(opCtx) }()

	var (
		status            string
		attemptCount      int16
		paymentOrderID    string
		businessOrderNo   string
		result            string
		currentNumber     *int16
		currentRegistered *time.Time
		currentDeadline   *time.Time
		currentFinishedAt *time.Time
		currentConfirmed  *bool
		lastFailure       *string
	)
	err = tx.QueryRow(opCtx, selectNotificationAttemptForFinishSQL,
		attempt.Message.NotificationID,
		attempt.ClientID,
	).Scan(
		&status,
		&attemptCount,
		&paymentOrderID,
		&businessOrderNo,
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

	if !notificationAttemptIdentityMatches(attempt, paymentOrderID, businessOrderNo, result) {
		_ = tx.Rollback(opCtx)
		return errNotificationAttemptStale
	}
	// A terminal notification never changes. This also makes a duplicate
	// finish of the attempt that confirmed or exhausted it a no-op.
	if status != notificationStatusPending {
		return nil
	}
	if currentNumber == nil || int(*currentNumber) != attempt.Number || int(attemptCount) != attempt.Number {
		// An older attempt, or a newer current attempt, must not be rewritten.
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

	tag, err := tx.Exec(opCtx, finishNotificationAttemptSQL,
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
		_ = tx.Rollback(opCtx)
		if verifyErr := s.verifyFinishedNotificationAttempt(opCtx, attempt, outcome, finishedAt); verifyErr != nil {
			return errNotificationIndeterminate
		}
		return nil
	}
	return nil
}

func (s *Store) verifyFinishedNotificationAttempt(ctx context.Context, attempt notification.Attempt, outcome notification.Outcome, finishedAt time.Time) error {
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
	err := s.db.QueryRow(ctx, selectFinishedNotificationAttemptSQL,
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
		// A new sanitized reason must be visible. When this attempt contributed
		// no reason, a retained older value or NULL are both valid read-backs.
		if lastFailure == nil || *lastFailure != string(outcome.Failure) {
			return errNotificationIndeterminate
		}
	}
	return nil
}

func notificationAttemptIdentityMatches(attempt notification.Attempt, paymentOrderID, businessOrderNo, result string) bool {
	return attempt.Message.NotificationID != "" &&
		attempt.ClientID != "" &&
		attempt.Message.PaymentID == paymentOrderID &&
		attempt.Message.BusinessOrderNo == businessOrderNo &&
		attempt.Message.Result == result
}

func notificationOutcomeMatches(outcome notification.Outcome, storedFinishedAt *time.Time, storedConfirmed *bool, storedFailure *string, finishedAt time.Time) bool {
	if storedFinishedAt == nil || !storedFinishedAt.Equal(finishedAt) {
		return false
	}
	if storedConfirmed == nil || *storedConfirmed != outcome.Confirmed {
		return false
	}
	if outcome.Confirmed {
		return true
	}
	if outcome.Failure == "" {
		// This attempt contributed no new reason. A retained, older known
		// failure is still a valid persisted state for the same outcome.
		return true
	}
	return storedFailure != nil && *storedFailure == string(outcome.Failure)
}

func retryDelay(attemptNumber int) time.Duration {
	if attemptNumber == 1 {
		return 5 * time.Second
	}
	return 30 * time.Second
}

func validNotificationAttempt(attempt notification.Attempt) bool {
	if attempt.Number < 1 || attempt.Number > notification.MaxAttempts {
		return false
	}
	if attempt.RegisteredAt.IsZero() ||
		attempt.Deadline.IsZero() ||
		!attempt.Deadline.After(attempt.RegisteredAt) {
		return false
	}
	if attempt.ClientID == "" ||
		attempt.Message.NotificationID == "" ||
		attempt.Message.PaymentID == "" ||
		attempt.Message.BusinessOrderNo == "" ||
		(attempt.Message.Result != string(payment.ResultSucceeded) &&
			attempt.Message.Result != string(payment.ResultFailed)) {
		return false
	}
	return true
}

func validNotificationOutcome(outcome notification.Outcome) bool {
	if outcome.FinishedAt.IsZero() {
		return false
	}
	if outcome.Confirmed {
		return true
	}
	switch outcome.Failure {
	case "", notification.FailureTimeout, notification.FailureTransport,
		notification.FailureInvalidAck, notification.FailureUnobserved,
		notification.FailureConfiguration:
		return true
	default:
		return false
	}
}

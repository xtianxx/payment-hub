package postgres

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"

	"payment-hub/internal/payment"
)

const selectRefundNotificationInspectionSQL = `SELECT id::text, attempt_count, status, last_failure
	FROM refund_notifications
	WHERE refund_id = $1`

// InspectRefundNotification reads the maintainer-only, sanitized facts of the
// refund notification associated with one Hub refund ID. It reuses the
// four-fact NotificationInspection projection: notification ID, registered
// attempt count, delivery state, and the last reliably observed sanitized
// failure category. A missing row is reported as absent and never created or
// backfilled; an unknown failure reason stays nil instead of being guessed.
func (s *RefundStore) InspectRefundNotification(ctx context.Context, refundID string) (NotificationInspection, bool, error) {
	if s == nil || isNilDB(s.db) {
		return NotificationInspection{}, false, errNotificationUnavailable
	}
	if ctx == nil || payment.ValidateUUIDv4(refundID) != nil {
		return NotificationInspection{}, false, errNotificationInvalidInput
	}
	if ctx.Err() != nil {
		return NotificationInspection{}, false, errNotificationUnavailable
	}

	opCtx, cancel := context.WithTimeout(ctx, notificationInspectBudget)
	defer cancel()

	var (
		notificationID string
		attemptCount   int16
		status         string
		lastFailure    *string
	)
	err := s.db.QueryRow(opCtx, selectRefundNotificationInspectionSQL, refundID).Scan(
		&notificationID,
		&attemptCount,
		&status,
		&lastFailure,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return NotificationInspection{}, false, nil
	}
	if err != nil {
		return NotificationInspection{}, false, errNotificationUnavailable
	}
	return NotificationInspection{
		NotificationID: notificationID,
		AttemptCount:   int(attemptCount),
		Status:         status,
		LastFailure:    lastFailure,
	}, true, nil
}

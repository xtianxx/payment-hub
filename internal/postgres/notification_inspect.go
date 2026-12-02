package postgres

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"payment-hub/internal/payment"
)

const notificationInspectBudget = 2 * time.Second

const selectNotificationInspectionSQL = `SELECT id::text, attempt_count, status, last_failure
	FROM payment_notifications
	WHERE payment_order_id = $1`

// NotificationInspection is the sanitized, maintainer-only view of one
// notification. It intentionally has only the four facts approved for
// troubleshooting: the stable notification ID, the number of registered
// attempts, the delivery state, and the most recent known sanitized failure
// category. No key, signature, full payload, or raw error is included.
type NotificationInspection struct {
	NotificationID string
	AttemptCount   int
	Status         string
	// LastFailure is nil when no reliable sanitized category is known. An
	// empty value is never invented to fill the gap.
	LastFailure *string
}

// InspectNotification reads the maintainer-only notification facts by platform
// payment ID. It is read-only and never creates or changes a notification.
func (s *Store) InspectNotification(ctx context.Context, paymentID string) (NotificationInspection, bool, error) {
	if s == nil || isNilDB(s.db) {
		return NotificationInspection{}, false, errNotificationUnavailable
	}
	if ctx == nil || payment.ValidateUUIDv4(paymentID) != nil {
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
	err := s.db.QueryRow(opCtx, selectNotificationInspectionSQL, paymentID).Scan(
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

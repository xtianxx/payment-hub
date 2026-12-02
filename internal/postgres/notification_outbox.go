package postgres

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"payment-hub/internal/payment"
)

var (
	errNotificationInvalidInput  = errors.New("postgres: notification input is invalid")
	errNotificationUnavailable   = errors.New("postgres: notification storage is unavailable")
	errNotificationIndeterminate = errors.New("postgres: notification transaction outcome is indeterminate")
	errNotificationAttemptStale  = errors.New("postgres: notification attempt is not current")
)

const (
	appendNotificationOutboxSQL = `INSERT INTO payment_notifications
		(id, payment_order_id, client_id, business_order_no, result, status,
		 attempt_count, next_attempt_at, created_at, updated_at)
		VALUES ($1, $2, $3, $4, $5, 'PENDING', 0, NULL, $6, $6)`

	selectNotificationIdentitySQL = `SELECT payment_order_id::text, client_id, business_order_no, result
		FROM payment_notifications
		WHERE id = $1`
)

// WithNotificationsEnabled returns an independent Store configured with a
// fixed per-client enablement predicate. The receiver keeps its previous
// configuration; the predicate is assembled once and is not consulted to
// backfill confirmations that were already committed.
func (s *Store) WithNotificationsEnabled(enabled func(string) bool) *Store {
	if s == nil {
		return nil
	}
	configured := *s
	configured.notificationsEnabled = enabled
	return &configured
}

func (s *Store) notificationsEnabledFor(clientID string) bool {
	if s == nil || s.notificationsEnabled == nil {
		return false
	}
	return s.notificationsEnabled(clientID)
}

// insertNotificationOutbox persists the pending notification inside the same
// transaction that accepts the first reliable order result. The caller supplies
// the predetermined notification ID so an unknown commit can be verified by
// exactly that ID without creating a replacement.
func insertNotificationOutbox(ctx context.Context, tx pgx.Tx, notificationID string, order payment.PaymentOrder, createdAt time.Time) error {
	if notificationID == "" ||
		payment.ValidateUUIDv4(notificationID) != nil ||
		(order.Result != payment.ResultSucceeded && order.Result != payment.ResultFailed) ||
		payment.ValidateUUIDv4(string(order.ID)) != nil ||
		payment.ValidateClientID(order.ClientID) != nil ||
		payment.ValidateBusinessOrderNo(order.BusinessOrderNo) != nil ||
		createdAt.IsZero() ||
		payment.ValidateUTC(createdAt) != nil {
		return errNotificationInvalidInput
	}
	_, err := tx.Exec(ctx, appendNotificationOutboxSQL,
		notificationID,
		string(order.ID),
		order.ClientID,
		order.BusinessOrderNo,
		string(order.Result),
		createdAt.UTC(),
	)
	return err
}

// verifyCommittedNotification reads back the predetermined outbox ID after an
// unknown commit. Only the immutable identity and business content are
// compared: the background loop may already have registered or even finished
// an attempt on the committed row. A missing row is never treated as proof of
// commitment and is never backfilled here.
func (s *Store) verifyCommittedNotification(ctx context.Context, notificationID string, observation payment.Observation, committed payment.SaveObservationResult) error {
	if s == nil || isNilDB(s.db) {
		return errNotificationUnavailable
	}
	if notificationID == "" ||
		committed.Record.Decision != payment.DecisionAcceptConfirmation ||
		committed.Order.ID != observation.PaymentOrderID ||
		committed.Order.ClientID != observation.ClientID ||
		committed.Order.Result != committed.Record.ResultAfter ||
		(committed.Order.Result != payment.ResultSucceeded && committed.Order.Result != payment.ResultFailed) {
		return errNotificationIndeterminate
	}

	var (
		paymentOrderID  string
		clientID        string
		businessOrderNo string
		result          string
	)
	err := s.db.QueryRow(ctx, selectNotificationIdentitySQL, notificationID).Scan(
		&paymentOrderID,
		&clientID,
		&businessOrderNo,
		&result,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return errNotificationIndeterminate
	}
	if err != nil {
		return errNotificationIndeterminate
	}
	if paymentOrderID != string(observation.PaymentOrderID) ||
		clientID != observation.ClientID ||
		businessOrderNo != committed.Order.BusinessOrderNo ||
		result != string(committed.Order.Result) {
		return errNotificationIndeterminate
	}
	return nil
}

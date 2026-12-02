//go:build integration

package harness

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"sync/atomic"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"payment-hub/internal/notification"
)

// NotificationReceiver is the isolated Mock merchant. Recreating the handler
// never truncates its source of truth; orders, receipts and effects are
// scoped by the fixture schema and the configured client.
type NotificationReceiver struct {
	db       *pgxpool.Pool
	orders   string
	receipts string
	effects  string
	clientID string
	key      []byte
	requests atomic.Int64

	// Interceptors are installed before starting the server and are for
	// controlled test windows only. False suppresses success.
	BeforeAccept func(context.Context, notification.Message) bool
	AfterCommit  func(context.Context, notification.Message) bool
}

func (r *NotificationReceiver) Requests() int64 { return r.requests.Load() }

func (r *NotificationReceiver) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	r.requests.Add(1)
	media, _, mediaErr := mime.ParseMediaType(req.Header.Get("Content-Type"))
	if req.Method != http.MethodPost || mediaErr != nil || media != "application/json" {
		http.Error(w, "invalid notification", http.StatusBadRequest)
		return
	}
	signatures := req.Header.Values("Payment-Hub-Signature")
	if len(signatures) != 1 {
		http.Error(w, "invalid notification", http.StatusBadRequest)
		return
	}
	req.Body = http.MaxBytesReader(w, req.Body, 4096)
	raw, err := io.ReadAll(req.Body)
	if err != nil {
		http.Error(w, "invalid notification", http.StatusBadRequest)
		return
	}
	msg, err := notification.ParseRequest(raw, signatures[0], r.key)
	if err != nil {
		http.Error(w, "invalid notification", http.StatusBadRequest)
		return
	}
	if r.BeforeAccept != nil && !r.BeforeAccept(req.Context(), msg) {
		http.Error(w, "notification unavailable", http.StatusServiceUnavailable)
		return
	}
	accepted, err := r.accept(req.Context(), msg)
	if err != nil {
		http.Error(w, "notification unavailable", http.StatusServiceUnavailable)
		return
	}
	if !accepted {
		http.Error(w, "invalid notification", http.StatusBadRequest)
		return
	}
	if r.AfterCommit != nil && !r.AfterCommit(req.Context(), msg) {
		panic(http.ErrAbortHandler)
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(struct {
		NotificationID string `json:"notification_id"`
	}{msg.NotificationID})
}

func (r *NotificationReceiver) accept(ctx context.Context, msg notification.Message) (bool, error) {
	tx, err := r.db.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var paymentID string
	err = tx.QueryRow(ctx, `SELECT payment_id FROM `+r.orders+`
		WHERE client_id=$1 AND business_order_no=$2`, r.clientID, msg.BusinessOrderNo).Scan(&paymentID)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && paymentID != msg.PaymentID) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	canonical, err := json.Marshal(msg)
	if err != nil {
		return false, err
	}
	tag, err := tx.Exec(ctx, `INSERT INTO `+r.receipts+` (client_id, notification_id, body)
		VALUES ($1,$2,$3) ON CONFLICT DO NOTHING`, r.clientID, msg.NotificationID, canonical)
	if err != nil {
		return false, err
	}
	if tag.RowsAffected() == 0 {
		var original []byte
		if err := tx.QueryRow(ctx, `SELECT body FROM `+r.receipts+`
			WHERE client_id=$1 AND notification_id=$2`, r.clientID, msg.NotificationID).Scan(&original); err != nil {
			return false, err
		}
		if !bytes.Equal(original, canonical) {
			return false, nil
		}
	} else if _, err := tx.Exec(ctx, `INSERT INTO `+r.effects+` (client_id, notification_id)
		VALUES ($1,$2)`, r.clientID, msg.NotificationID); err != nil {
		return false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return false, err
	}
	return true, nil
}

//go:build integration

package harness

// Refund notification receiver fixture. Correlations, receipts and Mock
// effects live in a private schema on the ordinary test database opened through
// OpenCommittedPostgresPool. The restricted refund runtime database is never
// used for DDL: the running Hub role has no CREATE privilege there and receives
// no Mock-side objects.
//
// The receiver never learns an order association from a pending message. It
// verifies the signature against the preconfigured per-client keys, then checks
// that the message's refund id, refund order number and original payment id all
// belong to exactly one independently prepared correlation. A shared endpoint
// may therefore serve multiple clients; if the signature cannot select exactly
// one client, the request is rejected instead of trusting a body field.

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"payment-hub/internal/notification"
	"payment-hub/internal/payment"
	"payment-hub/internal/refund"
)

const (
	refundNotificationMaxBodyBytes = 4096
	refundNotificationSchemaPrefix = "refund_notice_"
)

var (
	errRefundNotificationFixtureInput = errors.New("refund notification fixture: invalid input")
	errRefundNotificationKeyChange    = errors.New("refund notification fixture: client key cannot change")
)

// RefundNotificationFixture stores only independently supplied refund
// associations, durable receipts and Mock processing effects. It never creates
// or changes Hub-side refund or payment rows.
type RefundNotificationFixture struct {
	db     *pgxpool.Pool
	schema string
}

// NewRefundNotificationFixture creates one private schema in the ordinary
// isolated test database and returns a fixture that owns its lifecycle.
func NewRefundNotificationFixture(t testing.TB) *RefundNotificationFixture {
	t.Helper()
	db := OpenCommittedPostgresPool(t)
	var suffix [12]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		t.Fatal("refund notification fixture identity unavailable")
	}
	f := &RefundNotificationFixture{
		db:     db,
		schema: refundNotificationSchemaPrefix + hex.EncodeToString(suffix[:]),
	}

	ctx, cancel := context.WithTimeout(context.Background(), verifyBudget)
	defer cancel()
	tx, err := db.Begin(ctx)
	if err != nil {
		t.Fatal("refund notification fixture setup failed")
	}
	defer func() { _ = tx.Rollback(ctx) }()
	schema := pgx.Identifier{f.schema}.Sanitize()
	for _, statement := range []string{
		`CREATE SCHEMA ` + schema,
		`CREATE TABLE ` + f.table("clients") + ` (
			client_id text PRIMARY KEY,
			key bytea NOT NULL)`,
		`CREATE TABLE ` + f.table("correlations") + ` (
			refund_id text PRIMARY KEY,
			client_id text NOT NULL REFERENCES ` + f.table("clients") + `(client_id),
			refund_order_no text NOT NULL,
			payment_id text NOT NULL,
			UNIQUE (client_id, refund_order_no))`,
		`CREATE TABLE ` + f.table("receipts") + ` (
			client_id text NOT NULL,
			notification_id text NOT NULL,
			event_type text NOT NULL,
			payment_id text NOT NULL,
			refund_id text NOT NULL,
			refund_order_no text NOT NULL,
			result text NOT NULL,
			PRIMARY KEY (client_id, notification_id))`,
		`CREATE TABLE ` + f.table("effects") + ` (
			client_id text NOT NULL,
			notification_id text NOT NULL,
			PRIMARY KEY (client_id, notification_id),
			FOREIGN KEY (client_id, notification_id)
				REFERENCES ` + f.table("receipts") + `(client_id, notification_id))`,
	} {
		if _, err := tx.Exec(ctx, statement); err != nil {
			t.Fatal("refund notification fixture schema setup failed")
		}
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal("refund notification fixture schema commit failed")
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), cleanupBudget)
		defer cancel()
		if _, err := db.Exec(ctx, `DROP SCHEMA `+schema+` CASCADE`); err != nil {
			t.Error("refund notification fixture cleanup failed")
		}
	})
	return f
}

// NewRefundNotificationFixtureForSchema attaches to an existing fixture schema
// without taking ownership of it. It is the small restart seam for tests that
// recreate the receiver process while preserving receipts and effects. The
// original fixture that created the schema remains responsible for dropping it.
func NewRefundNotificationFixtureForSchema(t testing.TB, schema string) *RefundNotificationFixture {
	t.Helper()
	if schema == "" {
		t.Fatal("refund notification fixture schema is required")
	}
	db := OpenCommittedPostgresPool(t)
	f := &RefundNotificationFixture{db: db, schema: schema}
	ctx, cancel := context.WithTimeout(context.Background(), verifyBudget)
	defer cancel()
	var exists bool
	if err := db.QueryRow(ctx, `SELECT EXISTS (
		SELECT 1 FROM pg_class c
		JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = $1 AND c.relname = 'receipts'
	)`, schema).Scan(&exists); err != nil {
		t.Fatal("refund notification fixture schema lookup failed")
	}
	if !exists {
		t.Fatal("refund notification fixture schema is unavailable")
	}
	return f
}

// Schema exposes the isolated schema owned by this fixture for a same-database
// restart helper. Only the fixture that created the schema drops it.
func (f *RefundNotificationFixture) Schema() string {
	if f == nil {
		return ""
	}
	return f.schema
}

func (f *RefundNotificationFixture) table(name string) string {
	return pgx.Identifier{f.schema, name}.Sanitize()
}

// PrepareRefund records one independently prepared client/refund association
// and the notification key of that client. The receiver later uses the key to
// select a client and then all four identity fields to find this row; neither
// step is learned from the message under test.
func (f *RefundNotificationFixture) PrepareRefund(
	ctx context.Context,
	clientID string,
	key []byte,
	refundOrderNo, refundID, paymentID string,
) error {
	if f == nil || f.db == nil || f.schema == "" || ctx == nil {
		return errRefundNotificationFixtureInput
	}
	if payment.ValidateClientID(clientID) != nil || len(key) == 0 ||
		refund.ValidateRefundOrderNo(refundOrderNo) != nil ||
		payment.ValidateUUIDv4(refundID) != nil ||
		refundID != strings.ToLower(refundID) ||
		payment.ValidateUUIDv4(paymentID) != nil ||
		paymentID != strings.ToLower(paymentID) {
		return errRefundNotificationFixtureInput
	}

	tx, err := f.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if _, err := tx.Exec(ctx, `INSERT INTO `+f.table("clients")+`
		(client_id, key) VALUES ($1, $2) ON CONFLICT (client_id) DO NOTHING`,
		clientID, key); err != nil {
		return err
	}
	var stored []byte
	if err := tx.QueryRow(ctx, `SELECT key FROM `+f.table("clients")+`
		WHERE client_id = $1`, clientID).Scan(&stored); err != nil {
		return err
	}
	if !bytes.Equal(stored, key) {
		return errRefundNotificationKeyChange
	}
	if _, err := tx.Exec(ctx, `INSERT INTO `+f.table("correlations")+`
		(refund_id, client_id, refund_order_no, payment_id)
		VALUES ($1, $2, $3, $4)`,
		refundID, clientID, refundOrderNo, paymentID); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// Receiver returns the stateless handler over this fixture's durable schema.
// Recreating the handler, or attaching another fixture to the same schema,
// preserves the prepared correlations, receipts and effects.
func (f *RefundNotificationFixture) Receiver() *RefundNotificationReceiver {
	if f == nil || f.db == nil {
		return nil
	}
	return &RefundNotificationReceiver{db: f.db, schema: f.schema}
}

// EffectCount returns the number of committed Mock processing effects for one
// client and notification id.
func (f *RefundNotificationFixture) EffectCount(ctx context.Context, clientID, notificationID string) (int, error) {
	if f == nil || f.db == nil {
		return 0, errRefundNotificationFixtureInput
	}
	var count int
	err := f.db.QueryRow(ctx, `SELECT count(*) FROM `+f.table("effects")+`
		WHERE client_id = $1 AND notification_id = $2`, clientID, notificationID).Scan(&count)
	return count, err
}

// RefundNotificationReceiver verifies and durably accepts refund-success
// notifications. It implements http.Handler so a test can put a raw-request
// capture in front without duplicating verification or persistence.
type RefundNotificationReceiver struct {
	db              *pgxpool.Pool
	schema          string
	paymentFallback http.Handler
	requests        atomic.Int64
}

// Requests reports how many requests reached this receiver. It is a test
// observation only and is not part of the notification contract.
func (r *RefundNotificationReceiver) Requests() int64 {
	if r == nil {
		return 0
	}
	return r.requests.Load()
}

// WithPaymentFallback returns an independent receiver that delegates only
// four-field payment notifications to the provided existing payment handler.
// Requests that carry any refund-discriminating field never reach the fallback;
// unknown or malformed refund types are rejected here and cannot be accepted by
// the stricter payment parser. The fallback keeps its own signature and order
// correlation rules.
func (r *RefundNotificationReceiver) WithPaymentFallback(handler http.Handler) *RefundNotificationReceiver {
	if r == nil {
		return nil
	}
	return &RefundNotificationReceiver{
		db:              r.db,
		schema:          r.schema,
		paymentFallback: handler,
	}
}

func (r *RefundNotificationReceiver) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	if r == nil || r.db == nil || r.schema == "" || req == nil {
		http.Error(w, "notification unavailable", http.StatusServiceUnavailable)
		return
	}
	r.requests.Add(1)

	media, _, mediaErr := mime.ParseMediaType(req.Header.Get("Content-Type"))
	if req.Method != http.MethodPost || mediaErr != nil || media != "application/json" {
		http.Error(w, "invalid notification", http.StatusBadRequest)
		return
	}
	signatures := req.Header.Values(notification.SignatureHeader)
	if len(signatures) != 1 {
		http.Error(w, "invalid notification", http.StatusBadRequest)
		return
	}
	raw, err := readRefundNotificationBody(req.Body)
	if err != nil {
		http.Error(w, "invalid notification", http.StatusBadRequest)
		return
	}

	refundShaped, wellFormed := refundNotificationShape(raw)
	if !wellFormed {
		http.Error(w, "invalid notification", http.StatusBadRequest)
		return
	}
	if !refundShaped {
		if r.paymentFallback == nil {
			http.Error(w, "invalid notification", http.StatusBadRequest)
			return
		}
		clone := req.Clone(req.Context())
		clone.Body = io.NopCloser(bytes.NewReader(raw))
		clone.ContentLength = int64(len(raw))
		r.paymentFallback.ServeHTTP(w, clone)
		return
	}

	clientID, message, accepted, err := r.identifyRefund(req.Context(), raw, signatures[0])
	if err != nil {
		http.Error(w, "notification unavailable", http.StatusServiceUnavailable)
		return
	}
	if !accepted {
		http.Error(w, "invalid notification", http.StatusBadRequest)
		return
	}
	accepted, err = r.persistRefund(req.Context(), clientID, message)
	if err != nil {
		http.Error(w, "notification unavailable", http.StatusServiceUnavailable)
		return
	}
	if !accepted {
		http.Error(w, "invalid notification", http.StatusBadRequest)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(struct {
		NotificationID string `json:"notification_id"`
	}{message.NotificationID})
}

func readRefundNotificationBody(body io.Reader) ([]byte, error) {
	if body == nil {
		return nil, io.ErrUnexpectedEOF
	}
	raw, err := io.ReadAll(io.LimitReader(body, refundNotificationMaxBodyBytes+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > refundNotificationMaxBodyBytes {
		return nil, errors.New("refund notification body too large")
	}
	return raw, nil
}

// refundNotificationShape classifies only the top-level shape. It never
// establishes ownership. A well-formed JSON object with any refund-only field
// is a refund attempt and must not fall back to the old payment parser. A
// malformed object is rejected before either parser is involved.
func refundNotificationShape(body []byte) (refundShaped, wellFormed bool) {
	decoder := json.NewDecoder(bytes.NewReader(body))
	token, err := decoder.Token()
	if err != nil {
		return false, false
	}
	delim, ok := token.(json.Delim)
	if !ok || delim != '{' {
		return false, false
	}
	for decoder.More() {
		token, err = decoder.Token()
		if err != nil {
			return false, false
		}
		name, ok := token.(string)
		if !ok {
			return false, false
		}
		if name == "event_type" || name == "refund_id" || name == "refund_order_no" {
			return true, true
		}
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return false, false
		}
	}
	token, err = decoder.Token()
	if err != nil {
		return false, false
	}
	if delim, ok := token.(json.Delim); !ok || delim != '}' {
		return false, false
	}
	if _, err := decoder.Token(); err != io.EOF {
		return false, false
	}
	return false, true
}

type refundNotificationClientKey struct {
	clientID string
	key      []byte
}

// identifyRefund selects exactly one preconfigured client by signature, then
// verifies that all three body identity fields belong to one prepared
// correlation of that client. A body field is never used to choose the client.
func (r *RefundNotificationReceiver) identifyRefund(
	ctx context.Context,
	raw []byte,
	signature string,
) (string, notification.RefundMessage, bool, error) {
	clients, err := r.clientKeys(ctx)
	if err != nil {
		return "", notification.RefundMessage{}, false, err
	}

	matches := make([]struct {
		clientID string
		message  notification.RefundMessage
	}, 0, 1)
	for _, candidate := range clients {
		message, parseErr := notification.ParseRefundRequest(raw, signature, candidate.key)
		if parseErr == nil {
			matches = append(matches, struct {
				clientID string
				message  notification.RefundMessage
			}{clientID: candidate.clientID, message: message})
			continue
		}
		if errors.Is(parseErr, notification.ErrInvalidSignature) {
			continue
		}
		// The signature matched this configured key, but the refund body is
		// invalid. It must not fall back to the payment parser or be assigned
		// to another client.
		return "", notification.RefundMessage{}, false, nil
	}
	if len(matches) != 1 {
		// No configured client or more than one client matched. Neither case
		// identifies a unique owner.
		return "", notification.RefundMessage{}, false, nil
	}

	match := matches[0]
	var count int
	err = r.db.QueryRow(ctx, `SELECT count(*) FROM `+r.table("correlations")+`
		WHERE client_id = $1 AND refund_id = $2 AND refund_order_no = $3 AND payment_id = $4`,
		match.clientID, match.message.RefundID, match.message.RefundOrderNo, match.message.PaymentID,
	).Scan(&count)
	if err != nil {
		return "", notification.RefundMessage{}, false, err
	}
	if count != 1 {
		return "", notification.RefundMessage{}, false, nil
	}
	return match.clientID, match.message, true, nil
}

func (r *RefundNotificationReceiver) clientKeys(ctx context.Context) ([]refundNotificationClientKey, error) {
	rows, err := r.db.Query(ctx, `SELECT client_id, key FROM `+r.table("clients")+`
		ORDER BY client_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var clients []refundNotificationClientKey
	for rows.Next() {
		var client refundNotificationClientKey
		if err := rows.Scan(&client.clientID, &client.key); err != nil {
			return nil, err
		}
		client.key = append([]byte(nil), client.key...)
		clients = append(clients, client)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return clients, nil
}

// persistRefund stores the receipt and the Mock effect in one transaction. A
// duplicate notification id with the same six-field message is acknowledged
// without another effect. A duplicate id with different content is rejected
// and never overwrites the original receipt.
func (r *RefundNotificationReceiver) persistRefund(
	ctx context.Context,
	clientID string,
	message notification.RefundMessage,
) (bool, error) {
	tx, err := r.db.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	tag, err := tx.Exec(ctx, `INSERT INTO `+r.table("receipts")+`
		(client_id, notification_id, event_type, payment_id, refund_id, refund_order_no, result)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
		ON CONFLICT (client_id, notification_id) DO NOTHING`,
		clientID, message.NotificationID, message.EventType, message.PaymentID,
		message.RefundID, message.RefundOrderNo, message.Result)
	if err != nil {
		return false, err
	}
	if tag.RowsAffected() == 0 {
		var stored notification.RefundMessage
		if err := tx.QueryRow(ctx, `SELECT event_type, notification_id, payment_id,
			refund_id, refund_order_no, result
			FROM `+r.table("receipts")+`
			WHERE client_id = $1 AND notification_id = $2`,
			clientID, message.NotificationID,
		).Scan(&stored.EventType, &stored.NotificationID, &stored.PaymentID,
			&stored.RefundID, &stored.RefundOrderNo, &stored.Result); err != nil {
			return false, err
		}
		if stored != message {
			return false, nil
		}
		if err := tx.Commit(ctx); err != nil {
			return false, err
		}
		return true, nil
	}

	if _, err := tx.Exec(ctx, `INSERT INTO `+r.table("effects")+`
		(client_id, notification_id) VALUES ($1, $2)`,
		clientID, message.NotificationID); err != nil {
		return false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return false, err
	}
	return true, nil
}

func (r *RefundNotificationReceiver) table(name string) string {
	return pgx.Identifier{r.schema, name}.Sanitize()
}

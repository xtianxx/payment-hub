//go:build integration

package harness

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// NotificationFixture stores only independently supplied order bindings and
// durable Mock facts. It does not create or modify Hub-side payment orders.
type NotificationFixture struct {
	db     *pgxpool.Pool
	schema string
}

func NewNotificationFixture(t testing.TB) *NotificationFixture {
	t.Helper()
	db := OpenCommittedPostgresPool(t)
	var suffix [12]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		t.Fatal("notification fixture identity unavailable")
	}
	f := &NotificationFixture{db: db, schema: "notice_" + hex.EncodeToString(suffix[:])}
	ctx, cancel := context.WithTimeout(context.Background(), verifyBudget)
	defer cancel()
	schema := pgx.Identifier{f.schema}.Sanitize()
	tx, err := db.Begin(ctx)
	if err != nil {
		t.Fatal("notification fixture setup failed")
	}
	defer func() { _ = tx.Rollback(ctx) }()
	for _, sql := range []string{
		`CREATE SCHEMA ` + schema,
		`CREATE TABLE ` + f.table("orders") + ` (
			client_id text NOT NULL, business_order_no text NOT NULL, payment_id text NOT NULL,
			PRIMARY KEY (client_id,business_order_no), UNIQUE (client_id,payment_id))`,
		`CREATE TABLE ` + f.table("receipts") + ` (
			client_id text NOT NULL, notification_id text NOT NULL, body bytea NOT NULL,
			PRIMARY KEY (client_id,notification_id))`,
		`CREATE TABLE ` + f.table("effects") + ` (
			client_id text NOT NULL, notification_id text NOT NULL,
			PRIMARY KEY (client_id,notification_id),
			FOREIGN KEY (client_id, notification_id) REFERENCES ` + f.table("receipts") + `)`,
	} {
		if _, err := tx.Exec(ctx, sql); err != nil {
			t.Fatal("notification fixture schema setup failed")
		}
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal("notification fixture schema commit failed")
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), cleanupBudget)
		defer cancel()
		if _, err := db.Exec(ctx, `DROP SCHEMA `+schema+` CASCADE`); err != nil {
			t.Error("notification fixture cleanup failed")
		}
	})
	return f
}

func (f *NotificationFixture) table(name string) string {
	return pgx.Identifier{f.schema, name}.Sanitize()
}

func (f *NotificationFixture) BindOrder(ctx context.Context, clientID, orderNo, paymentID string) error {
	_, err := f.db.Exec(ctx, `INSERT INTO `+f.table("orders")+` VALUES ($1,$2,$3)`, clientID, orderNo, paymentID)
	return err
}

func (f *NotificationFixture) Receiver(clientID string, key []byte) *NotificationReceiver {
	return &NotificationReceiver{
		db: f.db, orders: f.table("orders"), receipts: f.table("receipts"), effects: f.table("effects"),
		clientID: clientID, key: append([]byte(nil), key...),
	}
}

func (f *NotificationFixture) EffectCount(ctx context.Context, clientID, notificationID string) (int, error) {
	var count int
	err := f.db.QueryRow(ctx, `SELECT count(*) FROM `+f.table("effects")+`
		WHERE client_id=$1 AND notification_id=$2`, clientID, notificationID).Scan(&count)
	return count, err
}

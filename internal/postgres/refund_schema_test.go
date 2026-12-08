//go:build integration

package postgres_test

// Real-PostgreSQL contract for the refund foundation. The test deliberately
// runs only through harness.OpenRefundPostgresPool: the same restricted runtime
// role used by both Hub processes, never the launcher's maintenance role.

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"payment-hub/internal/payment"
	"payment-hub/tests/harness"
)

const (
	refundTestStateNotNull     = "23502"
	refundTestStateForeignKey  = "23503"
	refundTestStateUnique      = "23505"
	refundTestStateCheck       = "23514"
	refundTestStateInvalidText = "22P02"
	refundTestStatePrivilege   = "42501"

	refundOrdersClientRefundKey        = "refund_orders_client_refund_order_no_key"
	refundOrdersPaymentSnapshotFK      = "refund_orders_payment_snapshot_fk"
	refundOrdersPaymentActiveKey       = "refund_orders_payment_active_key"
	refundOrdersInitialUnknown         = "refund_orders_initial_unknown_check"
	refundOrdersTerminalImmutable      = "refund_orders_terminal_immutable"
	refundOrdersConfirmationTransition = "refund_orders_confirmation_transition"
	refundOrdersConfirmationFact       = "refund_orders_confirmation_fact_required"
	mockRefundRefundFK                 = "mock_refund_transactions_refund_fk"
	mockRefundPaymentSucceededKey      = "mock_refund_transactions_payment_succeeded_key"
)

const (
	refundTestInsertRefundSQL = `INSERT INTO refund_orders
		(id, client_id, refund_order_no, payment_order_id, amount, currency, result, registered_at, confirmed_at)
		VALUES ($1, $2, $3, $4, $5, 'CNY', $6, $7, $8)`

	refundTestInsertRefundDefaultResultSQL = `INSERT INTO refund_orders
		(id, client_id, refund_order_no, payment_order_id, amount, currency, registered_at)
		VALUES ($1, $2, $3, $4, $5, 'CNY', $6)`

	refundTestInsertRefundWithCurrencySQL = `INSERT INTO refund_orders
		(id, client_id, refund_order_no, payment_order_id, amount, currency, result, registered_at, confirmed_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`

	refundTestInsertRefundInvalidUUIDSQL = `INSERT INTO refund_orders
		(id, client_id, refund_order_no, payment_order_id, amount, currency, result, registered_at, confirmed_at)
		VALUES ($1, $2, $3, ($4::text)::uuid, $5, 'CNY', 'UNKNOWN', $6, NULL)`

	refundTestInsertRefundInvalidAmountSQL = `INSERT INTO refund_orders
		(id, client_id, refund_order_no, payment_order_id, amount, currency, result, registered_at, confirmed_at)
		VALUES ($1, $2, $3, $4, ($5::text)::bigint, 'CNY', 'UNKNOWN', $6, NULL)`

	refundTestInsertMockSQL = `INSERT INTO mock_refund_transactions
		(refund_id, payment_order_id, amount, currency, result, decided_at)
		VALUES ($1, $2, $3, 'CNY', $4, $5)`

	refundTestConfirmSQL = `UPDATE refund_orders
		SET result = $2, confirmed_at = $3
		WHERE id = $1`

	refundTestInsertPaymentSQL = `INSERT INTO payment_orders
		(id, client_id, business_order_no, amount, currency, result, registered_at, confirmed_at)
		VALUES ($1, $2, $3, $4, 'CNY', $5, clock_timestamp(),
			CASE WHEN $5 = 'UNKNOWN' THEN NULL ELSE clock_timestamp() END)`
)

type refundTestColumn struct {
	name        string
	dataType    string
	udtName     string
	defaultExpr string
	nullable    bool
}

type refundTestIndex struct {
	name      string
	unique    bool
	primary   bool
	columns   []string
	predicate string
}

type refundTestForeignKey struct {
	name       string
	columns    []string
	refColumns []string
	onDelete   string
}

func refundTestPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	pool := harness.OpenRefundPostgresPool(t)
	if pool == nil {
		t.Fatal("refund schema: restricted runtime pool is nil")
	}
	return pool
}

func refundTestContext(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func refundTestSQLState(err error) string {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return pgErr.Code
	}
	return "none"
}

func refundTestSQLStateAndConstraint(err error) (string, string) {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return pgErr.Code, pgErr.ConstraintName
	}
	return "none", ""
}

func refundTestMustExec(t *testing.T, pool *pgxpool.Pool, label, query string, args ...any) {
	t.Helper()
	if _, err := pool.Exec(refundTestContext(t), query, args...); err != nil {
		state, constraint := refundTestSQLStateAndConstraint(err)
		t.Fatalf("%s: expected acceptance, got SQLSTATE %s constraint %q", label, state, constraint)
	}
}

func refundTestExpectReject(t *testing.T, pool *pgxpool.Pool, label, wantState, wantConstraint, query string, args ...any) {
	t.Helper()
	_, err := pool.Exec(refundTestContext(t), query, args...)
	if err == nil {
		t.Fatalf("%s: expected SQLSTATE %s rejection, statement succeeded", label, wantState)
	}
	state, constraint := refundTestSQLStateAndConstraint(err)
	if state != wantState {
		t.Fatalf("%s: expected SQLSTATE %s, got SQLSTATE %s constraint %q (%v)", label, wantState, state, constraint, err)
	}
	if constraint != wantConstraint {
		t.Fatalf("%s: expected constraint %q, got %q (SQLSTATE %s) (%v)", label, wantConstraint, constraint, state, err)
	}
}

func refundTestNewClientID() string {
	return "rf-" + strings.ReplaceAll(payment.NewUUIDv4(), "-", "")
}

func refundTestNewOrderNo() string {
	return "R" + strings.ReplaceAll(payment.NewUUIDv4(), "-", "")
}

func refundTestNewPayment(t *testing.T, pool *pgxpool.Pool, clientID string, amount int64, result payment.Result) payment.PaymentOrderID {
	t.Helper()
	id := payment.PaymentOrderID(payment.NewUUIDv4())
	businessOrderNo := "B" + strings.ReplaceAll(payment.NewUUIDv4(), "-", "")
	refundTestMustExec(t, pool, "payment sample", refundTestInsertPaymentSQL,
		string(id), clientID, businessOrderNo, amount, string(result))
	return id
}

func refundTestInsertRefund(ctx context.Context, pool *pgxpool.Pool, id, clientID, orderNo string, paymentID payment.PaymentOrderID, amount int64, result string, registeredAt time.Time, confirmedAt *time.Time) error {
	_, err := pool.Exec(ctx, refundTestInsertRefundSQL,
		id, clientID, orderNo, string(paymentID), amount, result, registeredAt, confirmedAt)
	return err
}

func refundTestMustRegisterUnknown(t *testing.T, pool *pgxpool.Pool, paymentID payment.PaymentOrderID, clientID string, amount int64) (string, string) {
	t.Helper()
	id := payment.NewUUIDv4()
	orderNo := refundTestNewOrderNo()
	refundTestMustExec(t, pool, "refund UNKNOWN registration", refundTestInsertRefundSQL,
		id, clientID, orderNo, string(paymentID), amount, "UNKNOWN", time.Now().UTC(), nil)
	return id, orderNo
}

func refundTestInsertMock(ctx context.Context, pool *pgxpool.Pool, refundID string, paymentID payment.PaymentOrderID, amount int64, result string, decidedAt time.Time) error {
	_, err := pool.Exec(ctx, refundTestInsertMockSQL,
		refundID, string(paymentID), amount, result, decidedAt)
	return err
}

func refundTestReadRefundResult(t *testing.T, pool *pgxpool.Pool, id string) (string, *time.Time) {
	t.Helper()
	var result string
	var confirmedAt *time.Time
	if err := pool.QueryRow(refundTestContext(t), `
		SELECT result, confirmed_at FROM refund_orders WHERE id = $1
	`, id).Scan(&result, &confirmedAt); err != nil {
		t.Fatalf("refund readback failed: SQLSTATE %s", refundTestSQLState(err))
	}
	return result, confirmedAt
}

func refundTestRequireRowCount(t *testing.T, pool *pgxpool.Pool, label, query string, args ...any) int {
	t.Helper()
	var count int
	if err := pool.QueryRow(refundTestContext(t), query, args...).Scan(&count); err != nil {
		t.Fatalf("%s: count query failed: SQLSTATE %s", label, refundTestSQLState(err))
	}
	return count
}

func refundTestLoadColumns(t *testing.T, pool *pgxpool.Pool, table string) []refundTestColumn {
	t.Helper()
	rows, err := pool.Query(refundTestContext(t), `
		SELECT column_name, data_type, udt_name, coalesce(column_default, ''), is_nullable
		FROM information_schema.columns
		WHERE table_schema = current_schema() AND table_name = $1
		ORDER BY ordinal_position
	`, table)
	if err != nil {
		t.Fatalf("%s column metadata query failed: SQLSTATE %s", table, refundTestSQLState(err))
	}
	defer rows.Close()

	var columns []refundTestColumn
	for rows.Next() {
		var column refundTestColumn
		var nullable string
		if err := rows.Scan(&column.name, &column.dataType, &column.udtName, &column.defaultExpr, &nullable); err != nil {
			t.Fatalf("%s column metadata scan failed", table)
		}
		column.nullable = nullable == "YES"
		columns = append(columns, column)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("%s column metadata iteration failed: SQLSTATE %s", table, refundTestSQLState(err))
	}
	return columns
}

func refundTestLoadIndexes(t *testing.T, pool *pgxpool.Pool, table string) map[string]refundTestIndex {
	t.Helper()
	rows, err := pool.Query(refundTestContext(t), `
		SELECT i.relname, ix.indisunique, ix.indisprimary,
		       ARRAY(
		           SELECT a.attname::text
		           FROM unnest(ix.indkey::smallint[]) WITH ORDINALITY AS k(attnum, ord)
		           JOIN pg_attribute a ON a.attrelid = ix.indrelid AND a.attnum = k.attnum
		           WHERE k.ord <= ix.indnkeyatts
		           ORDER BY k.ord
		       ),
		       coalesce(pg_get_expr(ix.indpred, ix.indrelid), '')
		FROM pg_index ix
		JOIN pg_class i ON i.oid = ix.indexrelid
		JOIN pg_class t ON t.oid = ix.indrelid
		JOIN pg_namespace n ON n.oid = t.relnamespace
		WHERE n.nspname = current_schema() AND t.relname = $1
		ORDER BY i.relname
	`, table)
	if err != nil {
		t.Fatalf("%s index metadata query failed: SQLSTATE %s", table, refundTestSQLState(err))
	}
	defer rows.Close()

	indexes := make(map[string]refundTestIndex)
	for rows.Next() {
		var index refundTestIndex
		if err := rows.Scan(&index.name, &index.unique, &index.primary, &index.columns, &index.predicate); err != nil {
			t.Fatalf("%s index metadata scan failed", table)
		}
		indexes[index.name] = index
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("%s index metadata iteration failed: SQLSTATE %s", table, refundTestSQLState(err))
	}
	return indexes
}

func refundTestRequireIndex(t *testing.T, indexes map[string]refundTestIndex, name string, unique, primary bool, columns []string) refundTestIndex {
	t.Helper()
	index, ok := indexes[name]
	if !ok {
		t.Fatalf("missing index %q", name)
	}
	if index.unique != unique || index.primary != primary {
		t.Fatalf("index %q: expected unique=%t primary=%t, got unique=%t primary=%t", name, unique, primary, index.unique, index.primary)
	}
	if !slices.Equal(index.columns, columns) {
		t.Fatalf("index %q: expected columns %v, got %v", name, columns, index.columns)
	}
	return index
}

func refundTestLoadForeignKeys(t *testing.T, pool *pgxpool.Pool, table string) []refundTestForeignKey {
	t.Helper()
	rows, err := pool.Query(refundTestContext(t), `
		SELECT c.conname,
		       ARRAY(
		           SELECT a.attname::text
		           FROM unnest(c.conkey) WITH ORDINALITY AS k(attnum, ord)
		           JOIN pg_attribute a ON a.attrelid = c.conrelid AND a.attnum = k.attnum
		           ORDER BY k.ord
		       ),
		       ARRAY(
		           SELECT a.attname::text
		           FROM unnest(c.confkey) WITH ORDINALITY AS k(attnum, ord)
		           JOIN pg_attribute a ON a.attrelid = c.confrelid AND a.attnum = k.attnum
		           ORDER BY k.ord
		       ),
		       c.confdeltype::text
		FROM pg_constraint c
		JOIN pg_class t ON t.oid = c.conrelid
		JOIN pg_namespace n ON n.oid = t.relnamespace
		WHERE n.nspname = current_schema() AND t.relname = $1 AND c.contype = 'f'
		ORDER BY c.conname
	`, table)
	if err != nil {
		t.Fatalf("%s foreign key metadata query failed: SQLSTATE %s", table, refundTestSQLState(err))
	}
	defer rows.Close()

	var foreignKeys []refundTestForeignKey
	for rows.Next() {
		var foreignKey refundTestForeignKey
		if err := rows.Scan(&foreignKey.name, &foreignKey.columns, &foreignKey.refColumns, &foreignKey.onDelete); err != nil {
			t.Fatalf("%s foreign key metadata scan failed", table)
		}
		foreignKeys = append(foreignKeys, foreignKey)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("%s foreign key metadata iteration failed: SQLSTATE %s", table, refundTestSQLState(err))
	}
	return foreignKeys
}

func refundTestLoadTriggers(t *testing.T, pool *pgxpool.Pool, table string) []string {
	t.Helper()
	rows, err := pool.Query(refundTestContext(t), `
		SELECT tgname
		FROM pg_trigger
		WHERE tgrelid = $1::regclass AND NOT tgisinternal
		ORDER BY tgname
	`, "public."+table)
	if err != nil {
		t.Fatalf("%s trigger metadata query failed: SQLSTATE %s", table, refundTestSQLState(err))
	}
	defer rows.Close()

	var triggers []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatalf("%s trigger metadata scan failed", table)
		}
		triggers = append(triggers, name)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("%s trigger metadata iteration failed: SQLSTATE %s", table, refundTestSQLState(err))
	}
	return triggers
}

func refundTestConcurrent(t *testing.T, count int, attempt func(ctx context.Context, index int) error) []error {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	start := make(chan struct{})
	results := make([]error, count)
	var wg sync.WaitGroup
	for i := 0; i < count; i++ {
		wg.Add(1)
		go func(index int) {
			defer wg.Done()
			<-start
			results[index] = attempt(ctx, index)
		}(i)
	}
	close(start)
	wg.Wait()
	return results
}

func refundTestRequireOneWinner(t *testing.T, label string, results []error, wantState, wantConstraint string) {
	t.Helper()
	winners := 0
	failures := 0
	for _, err := range results {
		if err == nil {
			winners++
			continue
		}
		failures++
		state, constraint := refundTestSQLStateAndConstraint(err)
		if state != wantState || constraint != wantConstraint {
			t.Fatalf("%s: expected loser SQLSTATE %s constraint %q, got SQLSTATE %s constraint %q", label, wantState, wantConstraint, state, constraint)
		}
	}
	if winners != 1 || failures != len(results)-1 {
		t.Fatalf("%s: expected exactly one winner and %d losers, got winners=%d failures=%d", label, len(results)-1, winners, failures)
	}
}

func TestRefundSchema(t *testing.T) {
	pool := refundTestPool(t)

	t.Run("restricted runtime role is not the maintenance owner", func(t *testing.T) {
		var currentUser string
		var superuser, createRole, createDB bool
		var refundOwner, mockOwner string
		err := pool.QueryRow(refundTestContext(t), `
			SELECT current_user,
			       (SELECT rolsuper FROM pg_roles WHERE rolname = current_user),
			       (SELECT rolcreaterole FROM pg_roles WHERE rolname = current_user),
			       (SELECT rolcreatedb FROM pg_roles WHERE rolname = current_user),
			       (SELECT pg_get_userbyid(relowner) FROM pg_class WHERE oid = 'refund_orders'::regclass),
			       (SELECT pg_get_userbyid(relowner) FROM pg_class WHERE oid = 'mock_refund_transactions'::regclass)
		`).Scan(&currentUser, &superuser, &createRole, &createDB, &refundOwner, &mockOwner)
		if err != nil {
			t.Fatalf("runtime role metadata query failed: SQLSTATE %s", refundTestSQLState(err))
		}
		if currentUser == "" {
			t.Fatal("runtime role name is empty")
		}
		if superuser || createRole || createDB {
			t.Fatalf("runtime role %q is not restricted (superuser=%t createrole=%t createdb=%t)", currentUser, superuser, createRole, createDB)
		}
		if refundOwner == currentUser || mockOwner == currentUser {
			t.Fatalf("runtime role %q owns refund tables; maintenance role was used instead", currentUser)
		}
	})

	t.Run("columns and defaults", func(t *testing.T) {
		wantRefund := []refundTestColumn{
			{name: "id", dataType: "uuid", udtName: "uuid"},
			{name: "client_id", dataType: "text", udtName: "text"},
			{name: "refund_order_no", dataType: "text", udtName: "text"},
			{name: "payment_order_id", dataType: "uuid", udtName: "uuid"},
			{name: "amount", dataType: "bigint", udtName: "int8"},
			{name: "currency", dataType: "text", udtName: "text"},
			{name: "result", dataType: "text", udtName: "text"},
			{name: "registered_at", dataType: "timestamp with time zone", udtName: "timestamptz"},
			{name: "confirmed_at", dataType: "timestamp with time zone", udtName: "timestamptz", nullable: true},
		}
		gotRefund := refundTestLoadColumns(t, pool, "refund_orders")
		if len(gotRefund) != len(wantRefund) {
			t.Fatalf("refund_orders: expected %d columns, got %d", len(wantRefund), len(gotRefund))
		}
		for i := range wantRefund {
			if gotRefund[i].name != wantRefund[i].name ||
				gotRefund[i].dataType != wantRefund[i].dataType ||
				gotRefund[i].udtName != wantRefund[i].udtName ||
				gotRefund[i].nullable != wantRefund[i].nullable {
				t.Fatalf("refund_orders column %d mismatch: got %+v want %+v", i+1, gotRefund[i], wantRefund[i])
			}
		}
		if !strings.Contains(gotRefund[6].defaultExpr, "UNKNOWN") {
			t.Fatalf("refund_orders.result default: expected UNKNOWN, got %q", gotRefund[6].defaultExpr)
		}

		wantMock := []refundTestColumn{
			{name: "refund_id", dataType: "uuid", udtName: "uuid"},
			{name: "payment_order_id", dataType: "uuid", udtName: "uuid"},
			{name: "amount", dataType: "bigint", udtName: "int8"},
			{name: "currency", dataType: "text", udtName: "text"},
			{name: "result", dataType: "text", udtName: "text"},
			{name: "decided_at", dataType: "timestamp with time zone", udtName: "timestamptz"},
		}
		gotMock := refundTestLoadColumns(t, pool, "mock_refund_transactions")
		if len(gotMock) != len(wantMock) {
			t.Fatalf("mock_refund_transactions: expected %d columns, got %d", len(wantMock), len(gotMock))
		}
		for i := range wantMock {
			if gotMock[i].name != wantMock[i].name ||
				gotMock[i].dataType != wantMock[i].dataType ||
				gotMock[i].udtName != wantMock[i].udtName ||
				gotMock[i].nullable != wantMock[i].nullable {
				t.Fatalf("mock_refund_transactions column %d mismatch: got %+v want %+v", i+1, gotMock[i], wantMock[i])
			}
		}
	})

	t.Run("indexes and trigger presence", func(t *testing.T) {
		refundIndexes := refundTestLoadIndexes(t, pool, "refund_orders")
		if len(refundIndexes) != 5 {
			t.Fatalf("refund_orders: expected 5 indexes, got %d", len(refundIndexes))
		}
		refundTestRequireIndex(t, refundIndexes, "refund_orders_pkey", true, true, []string{"id"})
		refundTestRequireIndex(t, refundIndexes, refundOrdersClientRefundKey, true, false, []string{"client_id", "refund_order_no"})
		refundTestRequireIndex(t, refundIndexes, "refund_orders_identity_snapshot_key", true, false, []string{"id", "payment_order_id", "amount", "currency"})
		refundTestRequireIndex(t, refundIndexes, "refund_orders_notification_identity_key", true, false, []string{"id", "client_id", "refund_order_no", "payment_order_id", "result"})
		active := refundTestRequireIndex(t, refundIndexes, refundOrdersPaymentActiveKey, true, false, []string{"payment_order_id"})
		if active.predicate == "" || !strings.Contains(active.predicate, "UNKNOWN") || !strings.Contains(active.predicate, "SUCCEEDED") {
			t.Fatalf("refund active unique index predicate must cover UNKNOWN and SUCCEEDED, got %q", active.predicate)
		}

		mockIndexes := refundTestLoadIndexes(t, pool, "mock_refund_transactions")
		if len(mockIndexes) != 2 {
			t.Fatalf("mock_refund_transactions: expected 2 indexes, got %d", len(mockIndexes))
		}
		refundTestRequireIndex(t, mockIndexes, "mock_refund_transactions_pkey", true, true, []string{"refund_id"})
		succeeded := refundTestRequireIndex(t, mockIndexes, mockRefundPaymentSucceededKey, true, false, []string{"payment_order_id"})
		if succeeded.predicate == "" || !strings.Contains(succeeded.predicate, "SUCCEEDED") {
			t.Fatalf("mock success unique index predicate must cover SUCCEEDED, got %q", succeeded.predicate)
		}

		refundTriggers := refundTestLoadTriggers(t, pool, "refund_orders")
		for _, name := range []string{"refund_orders_initial_unknown", "refund_orders_enforce_transition", "refund_orders_reject_delete"} {
			if !slices.Contains(refundTriggers, name) {
				t.Fatalf("refund_orders: missing trigger %q, got %v", name, refundTriggers)
			}
		}
		mockTriggers := refundTestLoadTriggers(t, pool, "mock_refund_transactions")
		if !slices.Contains(mockTriggers, "mock_refund_transactions_reject_mutation") {
			t.Fatalf("mock_refund_transactions: missing immutable trigger, got %v", mockTriggers)
		}
	})

	t.Run("composite foreign keys", func(t *testing.T) {
		refundFKs := refundTestLoadForeignKeys(t, pool, "refund_orders")
		if len(refundFKs) != 1 {
			t.Fatalf("refund_orders: expected one foreign key, got %d", len(refundFKs))
		}
		refundFK := refundFKs[0]
		if refundFK.name != refundOrdersPaymentSnapshotFK ||
			!slices.Equal(refundFK.columns, []string{"client_id", "payment_order_id", "amount", "currency"}) ||
			!slices.Equal(refundFK.refColumns, []string{"client_id", "id", "amount", "currency"}) ||
			refundFK.onDelete != "r" {
			t.Fatalf("refund_orders foreign key mismatch: %+v", refundFK)
		}

		mockFKs := refundTestLoadForeignKeys(t, pool, "mock_refund_transactions")
		if len(mockFKs) != 1 {
			t.Fatalf("mock_refund_transactions: expected one foreign key, got %d", len(mockFKs))
		}
		mockFK := mockFKs[0]
		if mockFK.name != mockRefundRefundFK ||
			!slices.Equal(mockFK.columns, []string{"refund_id", "payment_order_id", "amount", "currency"}) ||
			!slices.Equal(mockFK.refColumns, []string{"id", "payment_order_id", "amount", "currency"}) ||
			mockFK.onDelete != "r" {
			t.Fatalf("mock_refund_transactions foreign key mismatch: %+v", mockFK)
		}
	})

	t.Run("runtime privileges match the application boundary", func(t *testing.T) {
		var updateResult, updateConfirmed, updateAmount, updateRegistered bool
		var refundInsert, refundSelect, refundDelete bool
		var mockInsert, mockSelect, mockUpdate, mockDelete bool
		err := pool.QueryRow(refundTestContext(t), `
			SELECT has_column_privilege(current_user, 'refund_orders', 'result', 'UPDATE'),
			       has_column_privilege(current_user, 'refund_orders', 'confirmed_at', 'UPDATE'),
			       has_column_privilege(current_user, 'refund_orders', 'amount', 'UPDATE'),
			       has_column_privilege(current_user, 'refund_orders', 'registered_at', 'UPDATE'),
			       has_table_privilege(current_user, 'refund_orders', 'INSERT'),
			       has_table_privilege(current_user, 'refund_orders', 'SELECT'),
			       has_table_privilege(current_user, 'refund_orders', 'DELETE'),
			       has_table_privilege(current_user, 'mock_refund_transactions', 'INSERT'),
			       has_table_privilege(current_user, 'mock_refund_transactions', 'SELECT'),
			       has_table_privilege(current_user, 'mock_refund_transactions', 'UPDATE'),
			       has_table_privilege(current_user, 'mock_refund_transactions', 'DELETE')
		`).Scan(&updateResult, &updateConfirmed, &updateAmount, &updateRegistered,
			&refundInsert, &refundSelect, &refundDelete,
			&mockInsert, &mockSelect, &mockUpdate, &mockDelete)
		if err != nil {
			t.Fatalf("runtime privilege metadata query failed: SQLSTATE %s", refundTestSQLState(err))
		}
		if !updateResult || !updateConfirmed {
			t.Fatalf("runtime role must be able to update only result/confirmed_at; got result=%t confirmed=%t", updateResult, updateConfirmed)
		}
		if updateAmount || updateRegistered {
			t.Fatalf("runtime role must not update registration facts; amount=%t registered_at=%t", updateAmount, updateRegistered)
		}
		if !refundInsert || !refundSelect || refundDelete {
			t.Fatalf("refund_orders privileges mismatch: insert=%t select=%t delete=%t", refundInsert, refundSelect, refundDelete)
		}
		if !mockInsert || !mockSelect || mockUpdate || mockDelete {
			t.Fatalf("mock_refund_transactions privileges mismatch: insert=%t select=%t update=%t delete=%t", mockInsert, mockSelect, mockUpdate, mockDelete)
		}
	})

	t.Run("registration identity scope and validation", func(t *testing.T) {
		clientA := refundTestNewClientID()
		clientB := refundTestNewClientID()
		paymentA := refundTestNewPayment(t, pool, clientA, 1000, payment.ResultSucceeded)
		paymentB := refundTestNewPayment(t, pool, clientB, 1000, payment.ResultSucceeded)
		paymentC := refundTestNewPayment(t, pool, clientA, 1000, payment.ResultSucceeded)

		sharedOrderNo := refundTestNewOrderNo()
		refundTestMustExec(t, pool, "first client order number", refundTestInsertRefundSQL,
			payment.NewUUIDv4(), clientA, sharedOrderNo, string(paymentA), int64(1000), "UNKNOWN", time.Now().UTC(), nil)
		refundTestMustExec(t, pool, "same order number other client", refundTestInsertRefundSQL,
			payment.NewUUIDv4(), clientB, sharedOrderNo, string(paymentB), int64(1000), "UNKNOWN", time.Now().UTC(), nil)
		refundTestMustExec(t, pool, "same client different order number", refundTestInsertRefundSQL,
			payment.NewUUIDv4(), clientA, refundTestNewOrderNo(), string(paymentC), int64(1000), "UNKNOWN", time.Now().UTC(), nil)
		refundTestExpectReject(t, pool, "same client duplicate order number", refundTestStateUnique, refundOrdersClientRefundKey,
			refundTestInsertRefundSQL,
			payment.NewUUIDv4(), clientA, sharedOrderNo, string(paymentC), int64(1000), "UNKNOWN", time.Now().UTC(), nil)

		paymentD := refundTestNewPayment(t, pool, clientA, 1000, payment.ResultSucceeded)
		refundTestMustExec(t, pool, "case-sensitive order number", refundTestInsertRefundSQL,
			payment.NewUUIDv4(), clientA, "Case-Refund_1", string(paymentD), int64(1000), "UNKNOWN", time.Now().UTC(), nil)
		refundTestExpectReject(t, pool, "case-sensitive duplicate", refundTestStateUnique, refundOrdersClientRefundKey,
			refundTestInsertRefundSQL,
			payment.NewUUIDv4(), clientA, "Case-Refund_1", string(paymentD), int64(1000), "UNKNOWN", time.Now().UTC(), nil)

		for _, tc := range []struct {
			name       string
			clientID   string
			orderNo    string
			constraint string
		}{
			{name: "client empty", clientID: "", orderNo: refundTestNewOrderNo(), constraint: "refund_orders_client_id_check"},
			{name: "client too long", clientID: strings.Repeat("a", 65), orderNo: refundTestNewOrderNo(), constraint: "refund_orders_client_id_check"},
			{name: "client space", clientID: "bad id", orderNo: refundTestNewOrderNo(), constraint: "refund_orders_client_id_check"},
			{name: "client non ascii", clientID: "中文", orderNo: refundTestNewOrderNo(), constraint: "refund_orders_client_id_check"},
			{name: "order empty", clientID: clientA, orderNo: "", constraint: "refund_orders_refund_order_no_check"},
			{name: "order too long", clientID: clientA, orderNo: strings.Repeat("a", 65), constraint: "refund_orders_refund_order_no_check"},
			{name: "order slash", clientID: clientA, orderNo: "bad/order", constraint: "refund_orders_refund_order_no_check"},
		} {
			tc := tc
			t.Run(tc.name, func(t *testing.T) {
				paymentID := refundTestNewPayment(t, pool, clientA, 1000, payment.ResultSucceeded)
				refundTestExpectReject(t, pool, tc.name, refundTestStateCheck, tc.constraint,
					refundTestInsertRefundSQL,
					payment.NewUUIDv4(), tc.clientID, tc.orderNo, string(paymentID), int64(1000), "UNKNOWN", time.Now().UTC(), nil)
			})
		}

		refundTestExpectReject(t, pool, "null client id", refundTestStateNotNull, "",
			refundTestInsertRefundSQL, payment.NewUUIDv4(), nil, refundTestNewOrderNo(), string(paymentA), int64(1000), "UNKNOWN", time.Now().UTC(), nil)
		refundTestExpectReject(t, pool, "null order number", refundTestStateNotNull, "",
			refundTestInsertRefundSQL, payment.NewUUIDv4(), clientA, nil, string(paymentA), int64(1000), "UNKNOWN", time.Now().UTC(), nil)
		refundTestExpectReject(t, pool, "null registered at", refundTestStateNotNull, "",
			refundTestInsertRefundSQL, payment.NewUUIDv4(), clientA, refundTestNewOrderNo(), string(paymentA), int64(1000), "UNKNOWN", nil, nil)
	})

	t.Run("amount and currency snapshot", func(t *testing.T) {
		clientID := refundTestNewClientID()
		paymentID := refundTestNewPayment(t, pool, clientID, 1000, payment.ResultSucceeded)
		minimumPayment := refundTestNewPayment(t, pool, clientID, 1, payment.ResultSucceeded)
		maximumPayment := refundTestNewPayment(t, pool, clientID, 1_000_000, payment.ResultSucceeded)

		refundTestMustExec(t, pool, "minimum amount", refundTestInsertRefundSQL,
			payment.NewUUIDv4(), clientID, refundTestNewOrderNo(), string(minimumPayment), int64(1), "UNKNOWN", time.Now().UTC(), nil)
		refundTestMustExec(t, pool, "maximum amount", refundTestInsertRefundSQL,
			payment.NewUUIDv4(), clientID, refundTestNewOrderNo(), string(maximumPayment), int64(1_000_000), "UNKNOWN", time.Now().UTC(), nil)

		for _, tc := range []struct {
			name       string
			amount     any
			currency   any
			wantState  string
			constraint string
		}{
			{name: "zero amount", amount: int64(0), currency: "CNY", wantState: refundTestStateCheck, constraint: "refund_orders_amount_check"},
			{name: "negative amount", amount: int64(-1), currency: "CNY", wantState: refundTestStateCheck, constraint: "refund_orders_amount_check"},
			{name: "amount above maximum", amount: int64(1_000_001), currency: "CNY", wantState: refundTestStateCheck, constraint: "refund_orders_amount_check"},
			{name: "USD", amount: int64(1000), currency: "USD", wantState: refundTestStateCheck, constraint: "refund_orders_currency_check"},
			{name: "lowercase currency", amount: int64(1000), currency: "cny", wantState: refundTestStateCheck, constraint: "refund_orders_currency_check"},
			{name: "empty currency", amount: int64(1000), currency: "", wantState: refundTestStateCheck, constraint: "refund_orders_currency_check"},
			{name: "null amount", amount: nil, currency: "CNY", wantState: refundTestStateNotNull, constraint: ""},
			{name: "null currency", amount: int64(1000), currency: nil, wantState: refundTestStateNotNull, constraint: ""},
			{name: "amount does not match payment snapshot", amount: int64(999), currency: "CNY", wantState: refundTestStateForeignKey, constraint: refundOrdersPaymentSnapshotFK},
		} {
			tc := tc
			t.Run(tc.name, func(t *testing.T) {
				refundTestExpectReject(t, pool, tc.name, tc.wantState, tc.constraint,
					refundTestInsertRefundWithCurrencySQL,
					payment.NewUUIDv4(), clientID, refundTestNewOrderNo(), string(paymentID), tc.amount, tc.currency, "UNKNOWN", time.Now().UTC(), nil)
			})
		}
		refundTestExpectReject(t, pool, "invalid amount type", refundTestStateInvalidText, "",
			refundTestInsertRefundInvalidAmountSQL,
			payment.NewUUIDv4(), clientID, refundTestNewOrderNo(), string(paymentID), "not-a-number", time.Now().UTC())
	})

	t.Run("primary key, ownership and unknown payment", func(t *testing.T) {
		clientA := refundTestNewClientID()
		clientB := refundTestNewClientID()
		paymentA := refundTestNewPayment(t, pool, clientA, 1000, payment.ResultSucceeded)
		paymentB := refundTestNewPayment(t, pool, clientB, 1000, payment.ResultSucceeded)

		refundID := payment.NewUUIDv4()
		refundTestMustExec(t, pool, "first refund id", refundTestInsertRefundSQL,
			refundID, clientA, refundTestNewOrderNo(), string(paymentA), int64(1000), "UNKNOWN", time.Now().UTC(), nil)
		refundTestExpectReject(t, pool, "duplicate primary key", refundTestStateUnique, "refund_orders_pkey",
			refundTestInsertRefundSQL,
			refundID, clientA, refundTestNewOrderNo(), string(paymentA), int64(1000), "UNKNOWN", time.Now().UTC(), nil)

		refundTestExpectReject(t, pool, "unknown payment", refundTestStateForeignKey, refundOrdersPaymentSnapshotFK,
			refundTestInsertRefundSQL,
			payment.NewUUIDv4(), clientA, refundTestNewOrderNo(), payment.NewUUIDv4(), int64(1000), "UNKNOWN", time.Now().UTC(), nil)
		refundTestExpectReject(t, pool, "payment owned by another client", refundTestStateForeignKey, refundOrdersPaymentSnapshotFK,
			refundTestInsertRefundSQL,
			payment.NewUUIDv4(), clientA, refundTestNewOrderNo(), string(paymentB), int64(1000), "UNKNOWN", time.Now().UTC(), nil)

		refundTestExpectReject(t, pool, "invalid payment uuid", refundTestStateInvalidText, "",
			refundTestInsertRefundInvalidUUIDSQL,
			payment.NewUUIDv4(), clientA, refundTestNewOrderNo(), "not-a-uuid", int64(1000), time.Now().UTC())
	})

	t.Run("initial UNKNOWN and confirmation time constraints", func(t *testing.T) {
		clientID := refundTestNewClientID()
		paymentID := refundTestNewPayment(t, pool, clientID, 1000, payment.ResultSucceeded)
		now := time.Now().UTC()

		id := payment.NewUUIDv4()
		refundTestMustExec(t, pool, "default result", refundTestInsertRefundDefaultResultSQL,
			id, clientID, refundTestNewOrderNo(), string(paymentID), int64(1000), now)
		result, confirmedAt := refundTestReadRefundResult(t, pool, id)
		if result != "UNKNOWN" || confirmedAt != nil {
			t.Fatalf("default registration: expected UNKNOWN/nil, got %s/%v", result, confirmedAt)
		}

		for _, tc := range []struct {
			name        string
			result      any
			confirmedAt any
		}{
			{name: "SUCCEEDED at insert", result: "SUCCEEDED", confirmedAt: nil},
			{name: "FAILED at insert", result: "FAILED", confirmedAt: nil},
			{name: "UNKNOWN with confirmation time", result: "UNKNOWN", confirmedAt: now},
			{name: "SUCCEEDED with confirmation time at insert", result: "SUCCEEDED", confirmedAt: now},
		} {
			tc := tc
			t.Run(tc.name, func(t *testing.T) {
				otherPayment := refundTestNewPayment(t, pool, clientID, 1000, payment.ResultSucceeded)
				refundTestExpectReject(t, pool, tc.name, refundTestStateCheck, refundOrdersInitialUnknown,
					refundTestInsertRefundSQL,
					payment.NewUUIDv4(), clientID, refundTestNewOrderNo(), string(otherPayment), int64(1000), tc.result, now, tc.confirmedAt)
			})
		}
		refundTestExpectReject(t, pool, "null result", refundTestStateNotNull, "",
			refundTestInsertRefundSQL,
			payment.NewUUIDv4(), clientID, refundTestNewOrderNo(), string(paymentID), int64(1000), nil, now, nil)
	})

	t.Run("active and successful refund uniqueness", func(t *testing.T) {
		clientID := refundTestNewClientID()
		paymentID := refundTestNewPayment(t, pool, clientID, 1000, payment.ResultSucceeded)
		firstID, _ := refundTestMustRegisterUnknown(t, pool, paymentID, clientID, 1000)

		refundTestExpectReject(t, pool, "second UNKNOWN for same payment", refundTestStateUnique, refundOrdersPaymentActiveKey,
			refundTestInsertRefundSQL,
			payment.NewUUIDv4(), clientID, refundTestNewOrderNo(), string(paymentID), int64(1000), "UNKNOWN", time.Now().UTC(), nil)

		// A matching SUCCEEDED fact is required before the Hub can confirm.
		refundTestMustExec(t, pool, "matching success fact", refundTestInsertMockSQL,
			firstID, string(paymentID), int64(1000), "SUCCEEDED", time.Now().UTC())
		refundTestMustExec(t, pool, "confirm refund SUCCEEDED", refundTestConfirmSQL, firstID, "SUCCEEDED", time.Now().UTC())
		refundTestExpectReject(t, pool, "new refund after SUCCEEDED", refundTestStateUnique, refundOrdersPaymentActiveKey,
			refundTestInsertRefundSQL,
			payment.NewUUIDv4(), clientID, refundTestNewOrderNo(), string(paymentID), int64(1000), "UNKNOWN", time.Now().UTC(), nil)

		// FAILED is terminal for its own ID but releases the payment for one new
		// active refund; historical FAILED rows do not block later registration.
		secondPayment := refundTestNewPayment(t, pool, clientID, 1000, payment.ResultSucceeded)
		failedID, _ := refundTestMustRegisterUnknown(t, pool, secondPayment, clientID, 1000)
		refundTestMustExec(t, pool, "matching failed fact", refundTestInsertMockSQL,
			failedID, string(secondPayment), int64(1000), "FAILED", time.Now().UTC())
		refundTestMustExec(t, pool, "confirm refund FAILED", refundTestConfirmSQL, failedID, "FAILED", time.Now().UTC())
		thirdID, _ := refundTestMustRegisterUnknown(t, pool, secondPayment, clientID, 1000)
		refundTestMustExec(t, pool, "matching failed fact for third", refundTestInsertMockSQL,
			thirdID, string(secondPayment), int64(1000), "FAILED", time.Now().UTC())
		refundTestMustExec(t, pool, "confirm third FAILED", refundTestConfirmSQL, thirdID, "FAILED", time.Now().UTC())

		var failedCount int
		if err := pool.QueryRow(refundTestContext(t), `
			SELECT count(*) FROM refund_orders WHERE payment_order_id = $1 AND result = 'FAILED'
		`, string(secondPayment)).Scan(&failedCount); err != nil {
			t.Fatalf("historical FAILED count failed: SQLSTATE %s", refundTestSQLState(err))
		}
		if failedCount != 2 {
			t.Fatalf("expected two historical FAILED rows, got %d", failedCount)
		}
		refundTestMustRegisterUnknown(t, pool, secondPayment, clientID, 1000)
	})

	t.Run("confirmation requires matching same-id result fact", func(t *testing.T) {
		clientID := refundTestNewClientID()
		paymentID := refundTestNewPayment(t, pool, clientID, 1000, payment.ResultSucceeded)
		refundID, _ := refundTestMustRegisterUnknown(t, pool, paymentID, clientID, 1000)

		refundTestExpectReject(t, pool, "confirm without confirmation time", refundTestStateCheck, refundOrdersConfirmationTransition,
			`UPDATE refund_orders SET result = $2 WHERE id = $1`, refundID, "SUCCEEDED")
		refundTestExpectReject(t, pool, "confirm success without fact", refundTestStateCheck, refundOrdersConfirmationFact,
			refundTestConfirmSQL, refundID, "SUCCEEDED", time.Now().UTC())
		refundTestExpectReject(t, pool, "confirm failure without fact", refundTestStateCheck, refundOrdersConfirmationFact,
			refundTestConfirmSQL, refundID, "FAILED", time.Now().UTC())
		result, confirmedAt := refundTestReadRefundResult(t, pool, refundID)
		if result != "UNKNOWN" || confirmedAt != nil {
			t.Fatalf("failed direct confirmation changed refund: got %s/%v", result, confirmedAt)
		}
		refundTestExpectReject(t, pool, "new refund remains blocked", refundTestStateUnique, refundOrdersPaymentActiveKey,
			refundTestInsertRefundSQL,
			payment.NewUUIDv4(), clientID, refundTestNewOrderNo(), string(paymentID), int64(1000), "UNKNOWN", time.Now().UTC(), nil)

		refundTestMustExec(t, pool, "persist failed mock fact", refundTestInsertMockSQL,
			refundID, string(paymentID), int64(1000), "FAILED", time.Now().UTC())
		refundTestExpectReject(t, pool, "confirm success with failed fact", refundTestStateCheck, refundOrdersConfirmationFact,
			refundTestConfirmSQL, refundID, "SUCCEEDED", time.Now().UTC())
		refundTestMustExec(t, pool, "confirm failed with failed fact", refundTestConfirmSQL, refundID, "FAILED", time.Now().UTC())
		refundTestExpectReject(t, pool, "failed confirmation cannot be overwritten", refundTestStateCheck, refundOrdersTerminalImmutable,
			refundTestConfirmSQL, refundID, "SUCCEEDED", time.Now().UTC())

		successPayment := refundTestNewPayment(t, pool, clientID, 1000, payment.ResultSucceeded)
		successID, _ := refundTestMustRegisterUnknown(t, pool, successPayment, clientID, 1000)
		refundTestMustExec(t, pool, "persist success mock fact", refundTestInsertMockSQL,
			successID, string(successPayment), int64(1000), "SUCCEEDED", time.Now().UTC())
		refundTestExpectReject(t, pool, "confirm failed with success fact", refundTestStateCheck, refundOrdersConfirmationFact,
			refundTestConfirmSQL, successID, "FAILED", time.Now().UTC())
		refundTestMustExec(t, pool, "confirm success with success fact", refundTestConfirmSQL, successID, "SUCCEEDED", time.Now().UTC())
		refundTestExpectReject(t, pool, "confirmed success cannot be overwritten", refundTestStateCheck, refundOrdersTerminalImmutable,
			refundTestConfirmSQL, successID, "FAILED", time.Now().UTC())
	})

	t.Run("mock refund facts are unique and match the registration tuple", func(t *testing.T) {
		clientID := refundTestNewClientID()
		paymentID := refundTestNewPayment(t, pool, clientID, 1000, payment.ResultSucceeded)
		refundID, _ := refundTestMustRegisterUnknown(t, pool, paymentID, clientID, 1000)
		now := time.Now().UTC()

		refundTestMustExec(t, pool, "failed mock fact", refundTestInsertMockSQL,
			refundID, string(paymentID), int64(1000), "FAILED", now)
		refundTestExpectReject(t, pool, "duplicate refund id fact", refundTestStateUnique, "mock_refund_transactions_pkey",
			refundTestInsertMockSQL, refundID, string(paymentID), int64(1000), "SUCCEEDED", now)

		wrongAmountPayment := refundTestNewPayment(t, pool, clientID, 1000, payment.ResultSucceeded)
		wrongAmountRefund, _ := refundTestMustRegisterUnknown(t, pool, wrongAmountPayment, clientID, 1000)
		invalidResultPayment := refundTestNewPayment(t, pool, clientID, 1000, payment.ResultSucceeded)
		invalidResultRefund, _ := refundTestMustRegisterUnknown(t, pool, invalidResultPayment, clientID, 1000)
		wrongPaymentPayment := refundTestNewPayment(t, pool, clientID, 1000, payment.ResultSucceeded)
		wrongPaymentRefund, _ := refundTestMustRegisterUnknown(t, pool, wrongPaymentPayment, clientID, 1000)
		for _, tc := range []struct {
			name       string
			refundID   string
			paymentID  string
			amount     int64
			constraint string
		}{
			{name: "wrong payment", refundID: wrongPaymentRefund, paymentID: payment.NewUUIDv4(), amount: 1000, constraint: mockRefundRefundFK},
			{name: "wrong amount", refundID: wrongAmountRefund, paymentID: string(wrongAmountPayment), amount: 999, constraint: mockRefundRefundFK},
			{name: "wrong currency", refundID: wrongAmountRefund, paymentID: string(wrongAmountPayment), amount: 1000, constraint: mockRefundRefundFK},
			{name: "unknown refund id", refundID: payment.NewUUIDv4(), paymentID: string(paymentID), amount: 1000, constraint: mockRefundRefundFK},
		} {
			tc := tc
			t.Run(tc.name, func(t *testing.T) {
				currency := "CNY"
				if tc.name == "wrong currency" {
					currency = "USD"
				}
				refundTestExpectReject(t, pool, tc.name, refundTestStateForeignKey, tc.constraint,
					`INSERT INTO mock_refund_transactions
						(refund_id, payment_order_id, amount, currency, result, decided_at)
						VALUES ($1, $2, $3, $4, 'FAILED', $5)`,
					tc.refundID, tc.paymentID, tc.amount, currency, now)
			})
		}

		for _, result := range []string{"PENDING", "unknown", ""} {
			result := result
			t.Run("result "+result, func(t *testing.T) {
				refundTestExpectReject(t, pool, "mock result "+result, refundTestStateCheck, "mock_refund_transactions_result_check",
					refundTestInsertMockSQL, invalidResultRefund, string(invalidResultPayment), int64(1000), result, now)
			})
		}
		refundTestExpectReject(t, pool, "null mock result", refundTestStateNotNull, "",
			refundTestInsertMockSQL, invalidResultRefund, string(invalidResultPayment), int64(1000), nil, now)
		refundTestExpectReject(t, pool, "null decided at", refundTestStateNotNull, "",
			refundTestInsertMockSQL, invalidResultRefund, string(invalidResultPayment), int64(1000), "FAILED", nil)

		// Multiple FAILED facts for one payment are allowed; the one-SUCCEEDED
		// ceiling is a partial unique index and is asserted in the index metadata
		// subtest. A second successful refund row for the same payment cannot be
		// constructed through the legal registration/confirmation chain.
		failedPayment := refundTestNewPayment(t, pool, clientID, 1000, payment.ResultSucceeded)
		failedOne, _ := refundTestMustRegisterUnknown(t, pool, failedPayment, clientID, 1000)
		refundTestMustExec(t, pool, "failed fact one", refundTestInsertMockSQL, failedOne, string(failedPayment), int64(1000), "FAILED", now)
		refundTestMustExec(t, pool, "fail refund one", refundTestConfirmSQL, failedOne, "FAILED", now)
		failedTwo, _ := refundTestMustRegisterUnknown(t, pool, failedPayment, clientID, 1000)
		refundTestMustExec(t, pool, "failed fact two", refundTestInsertMockSQL, failedTwo, string(failedPayment), int64(1000), "FAILED", now)
		refundTestMustExec(t, pool, "fail refund two", refundTestConfirmSQL, failedTwo, "FAILED", now)
		if got := refundTestRequireRowCount(t, pool, "multiple failed facts",
			`SELECT count(*) FROM mock_refund_transactions WHERE payment_order_id = $1 AND result = 'FAILED'`, string(failedPayment)); got != 2 {
			t.Fatalf("expected two failed mock facts, got %d", got)
		}
	})

	t.Run("runtime role cannot rewrite or delete persisted facts", func(t *testing.T) {
		clientID := refundTestNewClientID()
		paymentID := refundTestNewPayment(t, pool, clientID, 1000, payment.ResultSucceeded)
		refundID, _ := refundTestMustRegisterUnknown(t, pool, paymentID, clientID, 1000)
		refundTestMustExec(t, pool, "fact for immutable refund", refundTestInsertMockSQL,
			refundID, string(paymentID), int64(1000), "SUCCEEDED", time.Now().UTC())
		refundTestMustExec(t, pool, "confirm for immutable refund", refundTestConfirmSQL, refundID, "SUCCEEDED", time.Now().UTC())

		refundTestExpectReject(t, pool, "rewrite confirmed result", refundTestStateCheck, refundOrdersTerminalImmutable,
			refundTestConfirmSQL, refundID, "FAILED", time.Now().UTC())
		refundTestExpectReject(t, pool, "rewrite confirmed time", refundTestStateCheck, refundOrdersTerminalImmutable,
			`UPDATE refund_orders SET confirmed_at = clock_timestamp() WHERE id = $1`, refundID)
		refundTestExpectReject(t, pool, "rewrite immutable amount", refundTestStatePrivilege, "",
			`UPDATE refund_orders SET amount = amount + 1 WHERE id = $1`, refundID)
		refundTestExpectReject(t, pool, "delete refund registration", refundTestStatePrivilege, "",
			`DELETE FROM refund_orders WHERE id = $1`, refundID)
		if got := refundTestRequireRowCount(t, pool, "refund row after rejected delete",
			`SELECT count(*) FROM refund_orders WHERE id = $1`, refundID); got != 1 {
			t.Fatalf("refund row disappeared after rejected delete: got %d", got)
		}

		refundTestExpectReject(t, pool, "rewrite mock fact", refundTestStatePrivilege, "",
			`UPDATE mock_refund_transactions SET result = 'FAILED' WHERE refund_id = $1`, refundID)
		refundTestExpectReject(t, pool, "delete mock fact", refundTestStatePrivilege, "",
			`DELETE FROM mock_refund_transactions WHERE refund_id = $1`, refundID)
		if got := refundTestRequireRowCount(t, pool, "mock row after rejected delete",
			`SELECT count(*) FROM mock_refund_transactions WHERE refund_id = $1`, refundID); got != 1 {
			t.Fatalf("mock fact disappeared after rejected delete: got %d", got)
		}
	})

	t.Run("concurrent registration conflicts", func(t *testing.T) {
		clientID := refundTestNewClientID()
		paymentA := refundTestNewPayment(t, pool, clientID, 1000, payment.ResultSucceeded)
		paymentB := refundTestNewPayment(t, pool, clientID, 1000, payment.ResultSucceeded)
		sharedOrderNo := refundTestNewOrderNo()

		results := refundTestConcurrent(t, 2, func(ctx context.Context, index int) error {
			paymentID := string(paymentA)
			if index == 1 {
				paymentID = string(paymentB)
			}
			return refundTestInsertRefund(ctx, pool,
				payment.NewUUIDv4(), clientID, sharedOrderNo, payment.PaymentOrderID(paymentID), int64(1000), "UNKNOWN", time.Now().UTC(), nil)
		})
		refundTestRequireOneWinner(t, "same order number across payments", results, refundTestStateUnique, refundOrdersClientRefundKey)
		if got := refundTestRequireRowCount(t, pool, "one committed binding",
			`SELECT count(*) FROM refund_orders WHERE client_id = $1 AND refund_order_no = $2`, clientID, sharedOrderNo); got != 1 {
			t.Fatalf("same order number concurrency left %d bindings, want 1", got)
		}

		paymentC := refundTestNewPayment(t, pool, clientID, 1000, payment.ResultSucceeded)
		results = refundTestConcurrent(t, 2, func(ctx context.Context, _ int) error {
			return refundTestInsertRefund(ctx, pool,
				payment.NewUUIDv4(), clientID, refundTestNewOrderNo(), paymentC, int64(1000), "UNKNOWN", time.Now().UTC(), nil)
		})
		refundTestRequireOneWinner(t, "different order numbers on one payment", results, refundTestStateUnique, refundOrdersPaymentActiveKey)
		if got := refundTestRequireRowCount(t, pool, "one active refund",
			`SELECT count(*) FROM refund_orders WHERE payment_order_id = $1 AND result IN ('UNKNOWN', 'SUCCEEDED')`, string(paymentC)); got != 1 {
			t.Fatalf("same payment concurrency left %d active refunds, want 1", got)
		}
	})

	t.Run("concurrent mock terminal conflicts", func(t *testing.T) {
		clientID := refundTestNewClientID()
		paymentID := refundTestNewPayment(t, pool, clientID, 1000, payment.ResultSucceeded)
		refundID, _ := refundTestMustRegisterUnknown(t, pool, paymentID, clientID, 1000)

		results := refundTestConcurrent(t, 2, func(ctx context.Context, index int) error {
			result := "SUCCEEDED"
			if index == 1 {
				result = "FAILED"
			}
			return refundTestInsertMock(ctx, pool, refundID, paymentID, 1000, result, time.Now().UTC())
		})
		refundTestRequireOneWinner(t, "same refund id mock arbitration", results, refundTestStateUnique, "mock_refund_transactions_pkey")
		if got := refundTestRequireRowCount(t, pool, "one mock fact",
			`SELECT count(*) FROM mock_refund_transactions WHERE refund_id = $1`, refundID); got != 1 {
			t.Fatalf("same refund id concurrency left %d mock facts, want 1", got)
		}

		failedPayment := refundTestNewPayment(t, pool, clientID, 1000, payment.ResultSucceeded)
		failedOne, _ := refundTestMustRegisterUnknown(t, pool, failedPayment, clientID, 1000)
		refundTestMustExec(t, pool, "failed fact one for concurrency", refundTestInsertMockSQL, failedOne, string(failedPayment), int64(1000), "FAILED", time.Now().UTC())
		refundTestMustExec(t, pool, "fail one for concurrency", refundTestConfirmSQL, failedOne, "FAILED", time.Now().UTC())
		failedTwo, _ := refundTestMustRegisterUnknown(t, pool, failedPayment, clientID, 1000)
		refundTestMustExec(t, pool, "failed fact two for concurrency", refundTestInsertMockSQL, failedTwo, string(failedPayment), int64(1000), "FAILED", time.Now().UTC())
		refundTestMustExec(t, pool, "fail two for concurrency", refundTestConfirmSQL, failedTwo, "FAILED", time.Now().UTC())

		successRefund, _ := refundTestMustRegisterUnknown(t, pool, failedPayment, clientID, 1000)
		refundTestMustExec(t, pool, "single success effect", refundTestInsertMockSQL, successRefund, string(failedPayment), int64(1000), "SUCCEEDED", time.Now().UTC())
		if got := refundTestRequireRowCount(t, pool, "one mock success effect",
			`SELECT count(*) FROM mock_refund_transactions WHERE payment_order_id = $1 AND result = 'SUCCEEDED'`, string(failedPayment)); got != 1 {
			t.Fatalf("success effect count mismatch: got %d, want 1", got)
		}
	})

	t.Run("normal registration, mock fact and confirmation chain", func(t *testing.T) {
		clientID := refundTestNewClientID()
		paymentID := refundTestNewPayment(t, pool, clientID, 4321, payment.ResultSucceeded)
		refundID, orderNo := refundTestMustRegisterUnknown(t, pool, paymentID, clientID, 4321)
		now := time.Now().UTC()
		refundTestMustExec(t, pool, "normal mock fact", refundTestInsertMockSQL, refundID, string(paymentID), int64(4321), "SUCCEEDED", now)
		refundTestMustExec(t, pool, "normal confirmation", refundTestConfirmSQL, refundID, "SUCCEEDED", now)

		var gotClient, gotOrderNo, gotPaymentID, gotResult string
		var gotAmount int64
		var gotConfirmed *time.Time
		if err := pool.QueryRow(refundTestContext(t), `
			SELECT client_id, refund_order_no, payment_order_id::text, amount, result, confirmed_at
			FROM refund_orders WHERE id = $1
		`, refundID).Scan(&gotClient, &gotOrderNo, &gotPaymentID, &gotAmount, &gotResult, &gotConfirmed); err != nil {
			t.Fatalf("normal refund readback failed: SQLSTATE %s", refundTestSQLState(err))
		}
		if gotClient != clientID || gotOrderNo != orderNo || gotPaymentID != string(paymentID) ||
			gotAmount != 4321 || gotResult != "SUCCEEDED" || gotConfirmed == nil {
			t.Fatalf("normal refund readback mismatch: client=%q order=%q payment=%q amount=%d result=%q confirmed=%v",
				gotClient, gotOrderNo, gotPaymentID, gotAmount, gotResult, gotConfirmed)
		}
		if got := refundTestRequireRowCount(t, pool, "normal success effect",
			`SELECT count(*) FROM mock_refund_transactions WHERE refund_id = $1 AND result = 'SUCCEEDED'`, refundID); got != 1 {
			t.Fatalf("normal chain persisted %d success facts, want 1", got)
		}
	})
}

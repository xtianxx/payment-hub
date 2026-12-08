//go:build integration

package postgres_test

// Real-PostgreSQL contract for the refund notification outbox added by 00006.
// The test runs only through the restricted runtime login supplied by the
// launcher, never the maintenance/owner role. It checks the migration shape,
// the one-refund/one-notification identity, the notification-only success
// result, the attempt state machine, and that the old payment notification and
// refund facts are not rewritten.

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"payment-hub/internal/payment"
	"payment-hub/tests/harness"
)

const (
	refundNotificationsRefundKey              = "refund_notifications_refund_id_key"
	refundNotificationsRefundFK               = "refund_notifications_refund_fk"
	refundNotificationsClientCheck            = "refund_notifications_client_id_check"
	refundNotificationsOrderNoCheck           = "refund_notifications_refund_order_no_check"
	refundNotificationsResultCheck            = "refund_notifications_result_check"
	refundNotificationsStatusCheck            = "refund_notifications_status_check"
	refundNotificationsAttemptCountCheck      = "refund_notifications_attempt_count_check"
	refundNotificationsLastFailureCheck       = "refund_notifications_last_failure_check"
	refundNotificationsCurrentAttemptCheck    = "refund_notifications_current_attempt_check"
	refundNotificationsCurrentAttemptFinish   = "refund_notifications_current_attempt_finish_check"
	refundNotificationsConfirmedCheck         = "refund_notifications_confirmed_check"
	refundNotificationsConfirmedAtOnlyCheck   = "refund_notifications_confirmed_at_only_check"
	refundNotificationsConfirmedAttemptStatus = "refund_notifications_confirmed_attempt_status_check"
	refundNotificationsConfirmedTimeCheck     = "refund_notifications_confirmed_time_check"
	refundNotificationsExhaustedCheck         = "refund_notifications_exhausted_check"
	refundNotificationsPendingProgressCheck   = "refund_notifications_pending_progress_check"
	refundNotificationsTerminalNextCheck      = "refund_notifications_terminal_next_check"
	refundOrdersNotificationIdentityKey       = "refund_orders_notification_identity_key"
	refundNotificationInsertPendingSQL        = `INSERT INTO refund_notifications
		(id, refund_id, payment_order_id, client_id, refund_order_no, result, status, created_at, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`
	refundNotificationSelectSQL = `SELECT id::text, refund_id::text, payment_order_id::text,
		client_id, refund_order_no, result, status, attempt_count,
		next_attempt_at, current_attempt_number, current_attempt_registered_at,
		current_attempt_deadline, current_attempt_finished_at, current_attempt_confirmed,
		last_failure, created_at, updated_at, confirmed_at
		FROM refund_notifications WHERE id = $1`
)

type refundNotificationSeed struct {
	clientID  string
	refundID  string
	orderNo   string
	paymentID payment.PaymentOrderID
	amount    int64
}

func refundNotificationSeedTerminal(t *testing.T, pool *pgxpool.Pool, amount int64, result string) refundNotificationSeed {
	t.Helper()
	if result != "SUCCEEDED" && result != "FAILED" {
		t.Fatal("refund notification fixture result must be terminal")
	}
	clientID := refundTestNewClientID()
	// Retire this root's still-PENDING fixture before the pool closes so a
	// later global RegisterNext cannot claim it.
	harness.RetirePendingRefundNotificationFixtures(t, pool, clientID)
	paymentID := refundTestNewPayment(t, pool, clientID, amount, payment.ResultSucceeded)
	refundID, orderNo := refundTestMustRegisterUnknown(t, pool, paymentID, clientID, amount)
	now := time.Now().UTC().Truncate(time.Microsecond)
	refundTestMustExec(t, pool, "refund notification fixture Mock fact",
		refundTestInsertMockSQL, refundID, string(paymentID), amount, result, now)
	refundTestMustExec(t, pool, "refund notification fixture confirmation",
		refundTestConfirmSQL, refundID, result, now)
	return refundNotificationSeed{
		clientID:  clientID,
		refundID:  refundID,
		orderNo:   orderNo,
		paymentID: paymentID,
		amount:    amount,
	}
}

func refundNotificationSeedUnknown(t *testing.T, pool *pgxpool.Pool, amount int64) refundNotificationSeed {
	t.Helper()
	clientID := refundTestNewClientID()
	// Retire this root's still-PENDING fixture before the pool closes so a
	// later global RegisterNext cannot claim it.
	harness.RetirePendingRefundNotificationFixtures(t, pool, clientID)
	paymentID := refundTestNewPayment(t, pool, clientID, amount, payment.ResultSucceeded)
	refundID, orderNo := refundTestMustRegisterUnknown(t, pool, paymentID, clientID, amount)
	return refundNotificationSeed{
		clientID:  clientID,
		refundID:  refundID,
		orderNo:   orderNo,
		paymentID: paymentID,
		amount:    amount,
	}
}

func refundNotificationInsertPending(t *testing.T, pool *pgxpool.Pool, seed refundNotificationSeed) string {
	t.Helper()
	id := payment.NewUUIDv4()
	now := time.Now().UTC().Truncate(time.Microsecond)
	refundTestMustExec(t, pool, "refund notification pending insert", refundNotificationInsertPendingSQL,
		id, seed.refundID, string(seed.paymentID), seed.clientID, seed.orderNo, "SUCCEEDED", "PENDING", now, now)
	return id
}

func refundNotificationRegisterAttempt(t *testing.T, pool *pgxpool.Pool, id string, number int16) (time.Time, time.Time) {
	t.Helper()
	registered := time.Now().UTC().Truncate(time.Microsecond).Add(time.Duration(number) * time.Minute)
	deadline := registered.Add(3 * time.Second)
	refundTestMustExec(t, pool, "refund notification attempt registration", `
		UPDATE refund_notifications
		SET attempt_count = $2,
		    current_attempt_number = $2,
		    current_attempt_registered_at = $3,
		    current_attempt_deadline = $4,
		    current_attempt_finished_at = NULL,
		    current_attempt_confirmed = NULL,
		    next_attempt_at = NULL,
		    updated_at = $3
		WHERE id = $1
	`, id, number, registered, deadline)
	return registered, deadline
}

func refundNotificationRead(t *testing.T, pool *pgxpool.Pool, id string) refundNotificationFact {
	t.Helper()
	var fact refundNotificationFact
	if err := pool.QueryRow(refundTestContext(t), refundNotificationSelectSQL, id).Scan(
		&fact.id, &fact.refundID, &fact.paymentID, &fact.client, &fact.orderNo,
		&fact.result, &fact.status, &fact.attemptCount, &fact.nextAttemptAt,
		&fact.currentAttemptNumber, &fact.currentAttemptRegisteredAt,
		&fact.currentAttemptDeadline, &fact.currentAttemptFinishedAt,
		&fact.currentAttemptConfirmed, &fact.lastFailure, &fact.createdAt,
		&fact.updatedAt, &fact.confirmedAt,
	); err != nil {
		t.Fatalf("refund notification readback failed: SQLSTATE %s", refundTestSQLState(err))
	}
	return fact
}

type refundNotificationFact struct {
	id, refundID, paymentID, client, orderNo, result, status string
	attemptCount                                             int16
	nextAttemptAt                                            *time.Time
	currentAttemptNumber                                     *int16
	currentAttemptRegisteredAt                               *time.Time
	currentAttemptDeadline                                   *time.Time
	currentAttemptFinishedAt                                 *time.Time
	currentAttemptConfirmed                                  *bool
	lastFailure                                              *string
	createdAt, updatedAt                                     time.Time
	confirmedAt                                              *time.Time
}

type refundNotificationColumn struct {
	name, dataType, udtName, collation, defaultExpr string
	nullable                                        bool
}

func refundNotificationLoadColumns(t *testing.T, pool *pgxpool.Pool, table string) []refundNotificationColumn {
	t.Helper()
	rows, err := pool.Query(refundTestContext(t), `
		SELECT a.attname, format_type(a.atttypid, a.atttypmod), t.typname,
		       coalesce(c.collname, ''), coalesce(pg_get_expr(d.adbin, d.adrelid), ''),
		       NOT a.attnotnull
		FROM pg_attribute a
		JOIN pg_type t ON t.oid = a.atttypid
		LEFT JOIN pg_attrdef d ON d.adrelid = a.attrelid AND d.adnum = a.attnum
		LEFT JOIN pg_collation c ON c.oid = a.attcollation
		WHERE a.attrelid = $1::regclass AND a.attnum > 0 AND NOT a.attisdropped
		ORDER BY a.attnum
	`, "public."+table)
	if err != nil {
		t.Fatalf("%s column metadata failed: SQLSTATE %s", table, refundTestSQLState(err))
	}
	defer rows.Close()
	var columns []refundNotificationColumn
	for rows.Next() {
		var column refundNotificationColumn
		if err := rows.Scan(&column.name, &column.dataType, &column.udtName,
			&column.collation, &column.defaultExpr, &column.nullable); err != nil {
			t.Fatalf("%s column metadata scan failed", table)
		}
		columns = append(columns, column)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("%s column metadata iteration failed: SQLSTATE %s", table, refundTestSQLState(err))
	}
	return columns
}

func refundNotificationRequireColumns(t *testing.T, table string, got, want []refundNotificationColumn) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("%s has %d columns want %d", table, len(got), len(want))
	}
	for index := range want {
		actual, expected := got[index], want[index]
		if actual.name != expected.name || actual.dataType != expected.dataType ||
			actual.udtName != expected.udtName || actual.nullable != expected.nullable {
			t.Fatalf("%s column %d = %+v want %+v", table, index+1, actual, expected)
		}
		if expected.collation != "" && actual.collation != expected.collation {
			t.Fatalf("%s column %s collation = %q want %q", table, actual.name, actual.collation, expected.collation)
		}
		if expected.defaultExpr != "" {
			if !strings.Contains(actual.defaultExpr, expected.defaultExpr) {
				t.Fatalf("%s column %s default %q does not contain %q", table, actual.name, actual.defaultExpr, expected.defaultExpr)
			}
		} else if actual.defaultExpr != "" {
			t.Fatalf("%s column %s has unexpected default %q", table, actual.name, actual.defaultExpr)
		}
	}
}

type refundNotificationConstraint struct {
	name, kind, definition string
}

func refundNotificationLoadConstraints(t *testing.T, pool *pgxpool.Pool) map[string]refundNotificationConstraint {
	t.Helper()
	rows, err := pool.Query(refundTestContext(t), `
		SELECT c.conname, c.contype::text, pg_get_constraintdef(c.oid)
		FROM pg_constraint c
		WHERE c.conrelid = 'refund_notifications'::regclass AND c.contype <> 'n'
		ORDER BY c.conname
	`)
	if err != nil {
		t.Fatalf("refund notification constraint metadata failed: SQLSTATE %s", refundTestSQLState(err))
	}
	defer rows.Close()
	constraints := make(map[string]refundNotificationConstraint)
	for rows.Next() {
		var constraint refundNotificationConstraint
		if err := rows.Scan(&constraint.name, &constraint.kind, &constraint.definition); err != nil {
			t.Fatalf("refund notification constraint scan failed")
		}
		constraints[constraint.name] = constraint
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("refund notification constraint iteration failed: SQLSTATE %s", refundTestSQLState(err))
	}
	return constraints
}

func refundNotificationRequireConstraint(t *testing.T, constraints map[string]refundNotificationConstraint, name, kind, token string) refundNotificationConstraint {
	t.Helper()
	constraint, ok := constraints[name]
	if !ok {
		t.Fatalf("missing refund notification constraint %s", name)
	}
	if constraint.kind != kind {
		t.Fatalf("constraint %s kind = %q want %q", name, constraint.kind, kind)
	}
	if token != "" && !strings.Contains(constraint.definition, token) {
		t.Fatalf("constraint %s definition is missing %q: %s", name, token, constraint.definition)
	}
	return constraint
}

func TestRefundNotificationSchema(t *testing.T) {
	pool := refundTestPool(t)

	t.Run("runtime role is restricted and does not own the outbox", func(t *testing.T) {
		var currentUser, notificationOwner, refundOwner string
		var superuser, createRole, createDB bool
		err := pool.QueryRow(refundTestContext(t), `
			SELECT current_user,
			       (SELECT rolsuper FROM pg_roles WHERE rolname = current_user),
			       (SELECT rolcreaterole FROM pg_roles WHERE rolname = current_user),
			       (SELECT rolcreatedb FROM pg_roles WHERE rolname = current_user),
			       (SELECT pg_get_userbyid(relowner) FROM pg_class WHERE oid = 'refund_notifications'::regclass),
			       (SELECT pg_get_userbyid(relowner) FROM pg_class WHERE oid = 'refund_orders'::regclass)
		`).Scan(&currentUser, &superuser, &createRole, &createDB, &notificationOwner, &refundOwner)
		if err != nil {
			t.Fatalf("runtime role metadata query failed: SQLSTATE %s", refundTestSQLState(err))
		}
		if currentUser == "" {
			t.Fatal("runtime role name is empty")
		}
		if superuser || createRole || createDB {
			t.Fatalf("runtime role %q is not restricted (superuser=%t createrole=%t createdb=%t)",
				currentUser, superuser, createRole, createDB)
		}
		if notificationOwner == currentUser || refundOwner == currentUser {
			t.Fatalf("runtime role %q owns refund notification tables; maintenance role was used", currentUser)
		}
	})

	t.Run("columns defaults and collation", func(t *testing.T) {
		refundNotificationRequireColumns(t, "refund_notifications",
			refundNotificationLoadColumns(t, pool, "refund_notifications"),
			[]refundNotificationColumn{
				{name: "id", dataType: "uuid", udtName: "uuid"},
				{name: "refund_id", dataType: "uuid", udtName: "uuid"},
				{name: "payment_order_id", dataType: "uuid", udtName: "uuid"},
				{name: "client_id", dataType: "text", udtName: "text", collation: "C"},
				{name: "refund_order_no", dataType: "text", udtName: "text", collation: "C"},
				{name: "result", dataType: "text", udtName: "text"},
				{name: "status", dataType: "text", udtName: "text"},
				{name: "attempt_count", dataType: "smallint", udtName: "int2", defaultExpr: "0"},
				{name: "next_attempt_at", dataType: "timestamp with time zone", udtName: "timestamptz", nullable: true},
				{name: "current_attempt_number", dataType: "smallint", udtName: "int2", nullable: true},
				{name: "current_attempt_registered_at", dataType: "timestamp with time zone", udtName: "timestamptz", nullable: true},
				{name: "current_attempt_deadline", dataType: "timestamp with time zone", udtName: "timestamptz", nullable: true},
				{name: "current_attempt_finished_at", dataType: "timestamp with time zone", udtName: "timestamptz", nullable: true},
				{name: "current_attempt_confirmed", dataType: "boolean", udtName: "bool", nullable: true},
				{name: "last_failure", dataType: "text", udtName: "text", nullable: true},
				{name: "created_at", dataType: "timestamp with time zone", udtName: "timestamptz"},
				{name: "updated_at", dataType: "timestamp with time zone", udtName: "timestamptz"},
				{name: "confirmed_at", dataType: "timestamp with time zone", udtName: "timestamptz", nullable: true},
			})
	})

	t.Run("indexes and referenced identity key", func(t *testing.T) {
		indexes := refundTestLoadIndexes(t, pool, "refund_notifications")
		if len(indexes) != 4 {
			t.Fatalf("refund_notifications has %d indexes want 4", len(indexes))
		}
		refundTestRequireIndex(t, indexes, "refund_notifications_pkey", true, true, []string{"id"})
		refundTestRequireIndex(t, indexes, refundNotificationsRefundKey, true, false, []string{"refund_id"})
		ready := refundTestRequireIndex(t, indexes, "refund_notifications_pending_ready_idx", false, false,
			[]string{"next_attempt_at", "created_at", "id"})
		if !strings.Contains(ready.predicate, "PENDING") {
			t.Fatalf("ready index predicate = %q", ready.predicate)
		}
		deadline := refundTestRequireIndex(t, indexes, "refund_notifications_pending_deadline_idx", false, false,
			[]string{"current_attempt_deadline"})
		if !strings.Contains(deadline.predicate, "PENDING") || !strings.Contains(deadline.predicate, "current_attempt_finished_at IS NULL") {
			t.Fatalf("deadline index predicate = %q", deadline.predicate)
		}

		var name, kind string
		var columns []string
		err := pool.QueryRow(refundTestContext(t), `
			SELECT c.conname, c.contype::text,
			       ARRAY(
			           SELECT a.attname::text
			           FROM unnest(c.conkey) WITH ORDINALITY AS k(attnum, ord)
			           JOIN pg_attribute a ON a.attrelid = c.conrelid AND a.attnum = k.attnum
			           ORDER BY k.ord
			       )
			FROM pg_constraint c
			WHERE c.conrelid = 'refund_orders'::regclass
			  AND c.conname = $1
		`, refundOrdersNotificationIdentityKey).Scan(&name, &kind, &columns)
		if err != nil {
			t.Fatalf("referenced identity key lookup failed: SQLSTATE %s", refundTestSQLState(err))
		}
		if kind != "u" || !slices.Equal(columns,
			[]string{"id", "client_id", "refund_order_no", "payment_order_id", "result"}) {
			t.Fatalf("referenced identity key %s = kind %q columns %v", name, kind, columns)
		}
	})

	t.Run("constraints cover only success and the approved states", func(t *testing.T) {
		constraints := refundNotificationLoadConstraints(t, pool)
		if len(constraints) != 18 {
			t.Fatalf("refund_notifications has %d constraints want 18", len(constraints))
		}
		for _, name := range []string{
			"refund_notifications_pkey", refundNotificationsRefundKey, refundNotificationsRefundFK,
			refundNotificationsClientCheck, refundNotificationsOrderNoCheck,
			refundNotificationsResultCheck, refundNotificationsStatusCheck,
			refundNotificationsAttemptCountCheck, refundNotificationsLastFailureCheck,
			refundNotificationsCurrentAttemptCheck, refundNotificationsCurrentAttemptFinish,
			refundNotificationsConfirmedCheck, refundNotificationsConfirmedAtOnlyCheck,
			refundNotificationsConfirmedAttemptStatus, refundNotificationsConfirmedTimeCheck,
			refundNotificationsExhaustedCheck, refundNotificationsPendingProgressCheck,
			refundNotificationsTerminalNextCheck,
		} {
			if _, ok := constraints[name]; !ok {
				t.Fatalf("missing constraint %s", name)
			}
		}
		resultCheck := refundNotificationRequireConstraint(t, constraints, refundNotificationsResultCheck, "c", "SUCCEEDED")
		if strings.Contains(resultCheck.definition, "FAILED") || strings.Contains(resultCheck.definition, "UNKNOWN") {
			t.Fatalf("result check must not allow non-success results: %s", resultCheck.definition)
		}
		statusCheck := refundNotificationRequireConstraint(t, constraints, refundNotificationsStatusCheck, "c", "PENDING")
		for _, token := range []string{"CONFIRMED", "EXHAUSTED"} {
			if !strings.Contains(statusCheck.definition, token) {
				t.Fatalf("status check is missing %q: %s", token, statusCheck.definition)
			}
		}
		if strings.Contains(statusCheck.definition, "SENT") {
			t.Fatalf("status check contains an unapproved state: %s", statusCheck.definition)
		}
		attemptCheck := refundNotificationRequireConstraint(t, constraints, refundNotificationsAttemptCountCheck, "c", "3")
		if !strings.Contains(attemptCheck.definition, "0") {
			t.Fatalf("attempt count check is missing the lower bound: %s", attemptCheck.definition)
		}
		failureCheck := refundNotificationRequireConstraint(t, constraints, refundNotificationsLastFailureCheck, "c", "TIMEOUT")
		for _, token := range []string{"TRANSPORT", "INVALID_ACK", "UNOBSERVED", "CONFIGURATION"} {
			if !strings.Contains(failureCheck.definition, token) {
				t.Fatalf("last_failure check is missing %q: %s", token, failureCheck.definition)
			}
		}
	})

	t.Run("composite foreign key pins owner order payment and result", func(t *testing.T) {
		foreignKeys := refundTestLoadForeignKeys(t, pool, "refund_notifications")
		if len(foreignKeys) != 1 {
			t.Fatalf("refund_notifications has %d foreign keys want 1", len(foreignKeys))
		}
		foreignKey := foreignKeys[0]
		if foreignKey.name != refundNotificationsRefundFK ||
			!slices.Equal(foreignKey.columns,
				[]string{"refund_id", "client_id", "refund_order_no", "payment_order_id", "result"}) ||
			!slices.Equal(foreignKey.refColumns,
				[]string{"id", "client_id", "refund_order_no", "payment_order_id", "result"}) ||
			foreignKey.onDelete != "r" {
			t.Fatalf("refund notification foreign key mismatch: %+v", foreignKey)
		}
	})

	t.Run("one pending notification and one confirmed notification are valid", func(t *testing.T) {
		seed := refundNotificationSeedTerminal(t, pool, 2100, "SUCCEEDED")

		pendingID := refundNotificationInsertPending(t, pool, seed)
		pending := refundNotificationRead(t, pool, pendingID)
		if pending.refundID != seed.refundID || pending.client != seed.clientID ||
			pending.orderNo != seed.orderNo || pending.paymentID != string(seed.paymentID) ||
			pending.result != "SUCCEEDED" || pending.status != "PENDING" || pending.attemptCount != 0 {
			t.Fatalf("pending notification identity mismatch: %+v", pending)
		}

		confirmedSeed := refundNotificationSeedTerminal(t, pool, 2101, "SUCCEEDED")
		confirmedID := refundNotificationInsertPending(t, pool, confirmedSeed)
		registered, _ := refundNotificationRegisterAttempt(t, pool, confirmedID, 1)
		finished := registered.Add(time.Second)
		refundTestMustExec(t, pool, "refund notification confirmation", `
			UPDATE refund_notifications
			SET status = 'CONFIRMED',
			    current_attempt_finished_at = $2,
			    current_attempt_confirmed = TRUE,
			    confirmed_at = $2,
			    last_failure = 'TIMEOUT',
			    updated_at = $2
			WHERE id = $1
		`, confirmedID, finished)
		confirmed := refundNotificationRead(t, pool, confirmedID)
		if confirmed.status != "CONFIRMED" || confirmed.attemptCount != 1 ||
			confirmed.currentAttemptNumber == nil || *confirmed.currentAttemptNumber != 1 ||
			confirmed.currentAttemptConfirmed == nil || !*confirmed.currentAttemptConfirmed ||
			confirmed.confirmedAt == nil || !confirmed.confirmedAt.Equal(finished) ||
			confirmed.lastFailure == nil || *confirmed.lastFailure != "TIMEOUT" {
			t.Fatalf("confirmed notification mismatch: %+v", confirmed)
		}
	})

	t.Run("attempt budget exhausts at the third finish", func(t *testing.T) {
		seed := refundNotificationSeedTerminal(t, pool, 2200, "SUCCEEDED")
		id := refundNotificationInsertPending(t, pool, seed)

		registered1, _ := refundNotificationRegisterAttempt(t, pool, id, 1)
		finished1 := registered1.Add(time.Second)
		refundTestMustExec(t, pool, "first attempt timeout", `
			UPDATE refund_notifications
			SET current_attempt_finished_at = $2,
			    current_attempt_confirmed = FALSE,
			    next_attempt_at = $3,
			    updated_at = $2
			WHERE id = $1
		`, id, finished1, finished1.Add(5*time.Second))

		registered2, _ := refundNotificationRegisterAttempt(t, pool, id, 2)
		finished2 := registered2.Add(time.Second)
		refundTestMustExec(t, pool, "second attempt timeout", `
			UPDATE refund_notifications
			SET current_attempt_finished_at = $2,
			    current_attempt_confirmed = FALSE,
			    next_attempt_at = $3,
			    updated_at = $2
			WHERE id = $1
		`, id, finished2, finished2.Add(30*time.Second))

		registered3, _ := refundNotificationRegisterAttempt(t, pool, id, 3)
		finished3 := registered3.Add(time.Second)
		refundTestMustExec(t, pool, "third attempt exhausted", `
			UPDATE refund_notifications
			SET status = 'EXHAUSTED',
			    current_attempt_finished_at = $2,
			    current_attempt_confirmed = FALSE,
			    next_attempt_at = NULL,
			    updated_at = $2
			WHERE id = $1
		`, id, finished3)

		fact := refundNotificationRead(t, pool, id)
		if fact.status != "EXHAUSTED" || fact.attemptCount != 3 ||
			fact.currentAttemptNumber == nil || *fact.currentAttemptNumber != 3 ||
			fact.currentAttemptConfirmed == nil || *fact.currentAttemptConfirmed ||
			fact.confirmedAt != nil || fact.nextAttemptAt != nil {
			t.Fatalf("exhausted notification mismatch: %+v", fact)
		}
	})

	t.Run("third failed finish can only exhaust without a next attempt", func(t *testing.T) {
		seed := refundNotificationSeedTerminal(t, pool, 2250, "SUCCEEDED")
		id := refundNotificationInsertPending(t, pool, seed)

		registered, _ := refundNotificationRegisterAttempt(t, pool, id, 3)
		unsettled := refundNotificationRead(t, pool, id)
		if unsettled.status != "PENDING" || unsettled.attemptCount != 3 ||
			unsettled.currentAttemptNumber == nil || *unsettled.currentAttemptNumber != 3 ||
			unsettled.currentAttemptFinishedAt != nil || unsettled.currentAttemptConfirmed != nil ||
			unsettled.nextAttemptAt != nil {
			t.Fatalf("unsettled third attempt is not pending: %+v", unsettled)
		}

		finished := registered.Add(time.Second)
		refundTestExpectReject(t, pool, "pending third attempt scheduled for a fourth",
			refundTestStateCheck, refundNotificationsPendingProgressCheck, `
				UPDATE refund_notifications
				SET current_attempt_finished_at = $2,
				    current_attempt_confirmed = FALSE,
				    next_attempt_at = $3,
				    updated_at = $2
				WHERE id = $1
			`, id, finished, finished.Add(30*time.Second))

		stillOpen := refundNotificationRead(t, pool, id)
		if stillOpen.status != "PENDING" || stillOpen.attemptCount != 3 ||
			stillOpen.currentAttemptFinishedAt != nil || stillOpen.currentAttemptConfirmed != nil ||
			stillOpen.nextAttemptAt != nil {
			t.Fatalf("rejected fourth-attempt schedule changed the open third attempt: %+v", stillOpen)
		}

		refundTestMustExec(t, pool, "third failed finish exhausted", `
			UPDATE refund_notifications
			SET status = 'EXHAUSTED',
			    current_attempt_finished_at = $2,
			    current_attempt_confirmed = FALSE,
			    next_attempt_at = NULL,
			    updated_at = $2
			WHERE id = $1
		`, id, finished)
		exhausted := refundNotificationRead(t, pool, id)
		if exhausted.status != "EXHAUSTED" || exhausted.attemptCount != 3 ||
			exhausted.currentAttemptNumber == nil || *exhausted.currentAttemptNumber != 3 ||
			exhausted.currentAttemptFinishedAt == nil || !exhausted.currentAttemptFinishedAt.Equal(finished) ||
			exhausted.currentAttemptConfirmed == nil || *exhausted.currentAttemptConfirmed ||
			exhausted.nextAttemptAt != nil || exhausted.confirmedAt != nil {
			t.Fatalf("third failed finish did not exhaust without a next attempt: %+v", exhausted)
		}
	})

	t.Run("refund id is unique and result is only succeeded", func(t *testing.T) {
		seed := refundNotificationSeedTerminal(t, pool, 2300, "SUCCEEDED")
		id := refundNotificationInsertPending(t, pool, seed)
		now := time.Now().UTC().Truncate(time.Microsecond)
		refundTestExpectReject(t, pool, "duplicate refund id", refundTestStateUnique,
			refundNotificationsRefundKey, refundNotificationInsertPendingSQL,
			payment.NewUUIDv4(), seed.refundID, string(seed.paymentID), seed.clientID,
			seed.orderNo, "SUCCEEDED", "PENDING", now, now)
		if got := refundNotificationRead(t, pool, id); got.refundID != seed.refundID {
			t.Fatalf("duplicate attempt changed the first notification: %+v", got)
		}

		for _, result := range []string{"FAILED", "UNKNOWN"} {
			result := result
			t.Run("result "+result, func(t *testing.T) {
				seed := refundNotificationSeedTerminal(t, pool, 2301, "FAILED")
				if result == "UNKNOWN" {
					seed = refundNotificationSeedUnknown(t, pool, 2302)
				}
				now := time.Now().UTC().Truncate(time.Microsecond)
				refundTestExpectReject(t, pool, "non-success result", refundTestStateCheck,
					refundNotificationsResultCheck, refundNotificationInsertPendingSQL,
					payment.NewUUIDv4(), seed.refundID, string(seed.paymentID), seed.clientID,
					seed.orderNo, result, "PENDING", now, now)
			})
		}
	})

	t.Run("status is limited to the three delivery states", func(t *testing.T) {
		seed := refundNotificationSeedTerminal(t, pool, 2400, "SUCCEEDED")
		now := time.Now().UTC().Truncate(time.Microsecond)
		for _, status := range []string{"SENT", "pending", "", "CONFIRMED "} {
			status := status
			t.Run("status "+status, func(t *testing.T) {
				refundTestExpectReject(t, pool, "invalid notification status", refundTestStateCheck,
					refundNotificationsStatusCheck, refundNotificationInsertPendingSQL,
					payment.NewUUIDv4(), seed.refundID, string(seed.paymentID), seed.clientID,
					seed.orderNo, "SUCCEEDED", status, now, now)
			})
		}
	})

	t.Run("owner order payment and result must match one refund", func(t *testing.T) {
		seed := refundNotificationSeedTerminal(t, pool, 2500, "SUCCEEDED")
		otherPayment := refundTestNewPayment(t, pool, seed.clientID, 2501, payment.ResultSucceeded)
		now := time.Now().UTC().Truncate(time.Microsecond)
		cases := []struct {
			name      string
			refundID  string
			client    string
			orderNo   string
			paymentID string
			result    string
		}{
			{name: "unknown refund", refundID: payment.NewUUIDv4(), client: seed.clientID,
				orderNo: seed.orderNo, paymentID: string(seed.paymentID), result: "SUCCEEDED"},
			{name: "wrong client", refundID: seed.refundID, client: refundTestNewClientID(),
				orderNo: seed.orderNo, paymentID: string(seed.paymentID), result: "SUCCEEDED"},
			{name: "wrong order number", refundID: seed.refundID, client: seed.clientID,
				orderNo: refundTestNewOrderNo(), paymentID: string(seed.paymentID), result: "SUCCEEDED"},
			{name: "wrong payment", refundID: seed.refundID, client: seed.clientID,
				orderNo: seed.orderNo, paymentID: string(otherPayment), result: "SUCCEEDED"},
		}
		for _, tc := range cases {
			tc := tc
			t.Run(tc.name, func(t *testing.T) {
				refundTestExpectReject(t, pool, "refund notification identity mismatch", refundTestStateForeignKey,
					refundNotificationsRefundFK, refundNotificationInsertPendingSQL,
					payment.NewUUIDv4(), tc.refundID, tc.paymentID, tc.client, tc.orderNo,
					tc.result, "PENDING", now, now)
			})
		}

		failedSeed := refundNotificationSeedTerminal(t, pool, 2502, "FAILED")
		refundTestExpectReject(t, pool, "success notification for a failed refund", refundTestStateForeignKey,
			refundNotificationsRefundFK, refundNotificationInsertPendingSQL,
			payment.NewUUIDv4(), failedSeed.refundID, string(failedSeed.paymentID),
			failedSeed.clientID, failedSeed.orderNo, "SUCCEEDED", "PENDING", now, now)
	})

	t.Run("attempt count range", func(t *testing.T) {
		seed := refundNotificationSeedTerminal(t, pool, 2600, "SUCCEEDED")
		id := refundNotificationInsertPending(t, pool, seed)
		registered := time.Now().UTC().Truncate(time.Microsecond)
		deadline := registered.Add(3 * time.Second)
		refundTestExpectReject(t, pool, "four attempts", refundTestStateCheck,
			refundNotificationsAttemptCountCheck, `
				UPDATE refund_notifications
				SET attempt_count = 4,
				    current_attempt_number = 4,
				    current_attempt_registered_at = $2,
				    current_attempt_deadline = $3
				WHERE id = $1
			`, id, registered, deadline)
		refundTestExpectRejectAny(t, pool, "negative attempt count",
			refundTestStateCheck, []string{refundNotificationsAttemptCountCheck, refundNotificationsCurrentAttemptCheck}, `
				UPDATE refund_notifications
				SET attempt_count = -1,
				    current_attempt_number = NULL,
				    current_attempt_registered_at = NULL,
				    current_attempt_deadline = NULL
				WHERE id = $1
			`, id)
	})

	t.Run("invalid failure category", func(t *testing.T) {
		seed := refundNotificationSeedTerminal(t, pool, 2650, "SUCCEEDED")
		id := refundNotificationInsertPending(t, pool, seed)
		refundTestExpectReject(t, pool, "raw failure text", refundTestStateCheck,
			refundNotificationsLastFailureCheck, `
				UPDATE refund_notifications SET last_failure = 'raw error text' WHERE id = $1
			`, id)
	})

	t.Run("current attempt structure", func(t *testing.T) {
		newPending := func(amount int64) (refundNotificationSeed, string) {
			seed := refundNotificationSeedTerminal(t, pool, amount, "SUCCEEDED")
			return seed, refundNotificationInsertPending(t, pool, seed)
		}

		_, id := newPending(2700)
		refundTestExpectReject(t, pool, "count without attempt", refundTestStateCheck,
			refundNotificationsCurrentAttemptCheck, `
				UPDATE refund_notifications SET attempt_count = 1 WHERE id = $1
			`, id)

		registered := time.Now().UTC().Truncate(time.Microsecond)
		_, id = newPending(2701)
		refundTestExpectReject(t, pool, "deadline not after registration", refundTestStateCheck,
			refundNotificationsCurrentAttemptCheck, `
				UPDATE refund_notifications
				SET attempt_count = 1,
				    current_attempt_number = 1,
				    current_attempt_registered_at = $2,
				    current_attempt_deadline = $2
				WHERE id = $1
			`, id, registered)
		_, id = newPending(2702)
		refundTestExpectReject(t, pool, "attempt number does not match count", refundTestStateCheck,
			refundNotificationsCurrentAttemptCheck, `
				UPDATE refund_notifications
				SET attempt_count = 1,
				    current_attempt_number = 2,
				    current_attempt_registered_at = $2,
				    current_attempt_deadline = $3
				WHERE id = $1
			`, id, registered, registered.Add(3*time.Second))

		_, id = newPending(2703)
		registered, deadline := refundNotificationRegisterAttempt(t, pool, id, 1)
		refundTestExpectReject(t, pool, "finish without confirmation verdict", refundTestStateCheck,
			refundNotificationsCurrentAttemptFinish, `
				UPDATE refund_notifications
				SET current_attempt_finished_at = $2,
				    next_attempt_at = $3
				WHERE id = $1
			`, id, registered.Add(time.Second), deadline.Add(5*time.Second))

		_, id = newPending(2704)
		registered, _ = refundNotificationRegisterAttempt(t, pool, id, 1)
		refundTestExpectReject(t, pool, "pending request without spacing", refundTestStateCheck,
			refundNotificationsPendingProgressCheck, `
				UPDATE refund_notifications
				SET current_attempt_finished_at = $2,
				    current_attempt_confirmed = FALSE,
				    next_attempt_at = NULL
				WHERE id = $1
			`, id, registered.Add(time.Second))

		_, id = newPending(2705)
		refundTestExpectReject(t, pool, "spacing without a finished attempt", refundTestStateCheck,
			refundNotificationsPendingProgressCheck, `
				UPDATE refund_notifications SET next_attempt_at = clock_timestamp() WHERE id = $1
			`, id)

		_, id = newPending(2706)
		registered, _ = refundNotificationRegisterAttempt(t, pool, id, 1)
		finished := registered.Add(time.Second)
		refundTestMustExec(t, pool, "finish attempt before status check", `
			UPDATE refund_notifications
			SET current_attempt_finished_at = $2,
			    current_attempt_confirmed = FALSE,
			    next_attempt_at = $3,
			    updated_at = $2
			WHERE id = $1
		`, id, finished, finished.Add(5*time.Second))
		refundTestExpectReject(t, pool, "confirmed status without confirmed verdict", refundTestStateCheck,
			refundNotificationsConfirmedCheck, `
				UPDATE refund_notifications
				SET status = 'CONFIRMED',
				    confirmed_at = $2,
				    next_attempt_at = NULL
				WHERE id = $1
			`, id, finished)

		_, id = newPending(2707)
		registered, _ = refundNotificationRegisterAttempt(t, pool, id, 1)
		finished = registered.Add(time.Second)
		refundTestMustExec(t, pool, "second attempt timeout for exhaustion check", `
			UPDATE refund_notifications
			SET current_attempt_finished_at = $2,
			    current_attempt_confirmed = FALSE,
			    next_attempt_at = $3,
			    updated_at = $2
			WHERE id = $1
		`, id, finished, finished.Add(5*time.Second))
		registered, _ = refundNotificationRegisterAttempt(t, pool, id, 2)
		finished = registered.Add(time.Second)
		refundTestMustExec(t, pool, "second attempt finish before exhaustion check", `
			UPDATE refund_notifications
			SET current_attempt_finished_at = $2,
			    current_attempt_confirmed = FALSE,
			    next_attempt_at = $3,
			    updated_at = $2
			WHERE id = $1
		`, id, finished, finished.Add(30*time.Second))
		refundTestExpectReject(t, pool, "exhausted before the third attempt", refundTestStateCheck,
			refundNotificationsExhaustedCheck, `
				UPDATE refund_notifications
				SET status = 'EXHAUSTED', next_attempt_at = NULL
				WHERE id = $1
			`, id)

		_, id = newPending(2708)
		registered, _ = refundNotificationRegisterAttempt(t, pool, id, 1)
		finished = registered.Add(time.Second)
		refundTestMustExec(t, pool, "confirmed row setup", `
			UPDATE refund_notifications
			SET current_attempt_finished_at = $2,
			    current_attempt_confirmed = TRUE,
			    confirmed_at = $2,
			    status = 'CONFIRMED',
			    updated_at = $2
			WHERE id = $1
		`, id, finished)
		refundTestExpectReject(t, pool, "terminal row with pending retry time", refundTestStateCheck,
			refundNotificationsTerminalNextCheck, `
				UPDATE refund_notifications SET next_attempt_at = clock_timestamp() WHERE id = $1
			`, id)
	})

	t.Run("runtime role can only update delivery progress", func(t *testing.T) {
		var currentUser, owner string
		if err := pool.QueryRow(refundTestContext(t), `
			SELECT current_user, pg_get_userbyid(relowner)
			FROM pg_class WHERE oid = 'refund_notifications'::regclass
		`).Scan(&currentUser, &owner); err != nil {
			t.Fatalf("notification owner query failed: SQLSTATE %s", refundTestSQLState(err))
		}
		if owner == currentUser {
			t.Fatalf("runtime role %q owns refund_notifications", currentUser)
		}

		for _, tc := range []struct {
			privilege string
			want      bool
		}{
			{"SELECT", true},
			{"INSERT", true},
			{"UPDATE", false},
			{"DELETE", false},
			{"TRUNCATE", false},
		} {
			var got bool
			if err := pool.QueryRow(refundTestContext(t), `
				SELECT has_table_privilege(current_user, 'refund_notifications', $1)
			`, tc.privilege).Scan(&got); err != nil {
				t.Fatalf("notification table privilege %s query failed: SQLSTATE %s", tc.privilege, refundTestSQLState(err))
			}
			if got != tc.want {
				t.Fatalf("notification table privilege %s = %t want %t", tc.privilege, got, tc.want)
			}
		}

		for _, column := range []string{
			"status", "attempt_count", "next_attempt_at", "current_attempt_number",
			"current_attempt_registered_at", "current_attempt_deadline",
			"current_attempt_finished_at", "current_attempt_confirmed", "last_failure",
			"updated_at", "confirmed_at",
		} {
			var got bool
			if err := pool.QueryRow(refundTestContext(t), `
				SELECT has_column_privilege(current_user, 'refund_notifications', $1, 'UPDATE')
			`, column).Scan(&got); err != nil {
				t.Fatalf("notification column privilege %s query failed: SQLSTATE %s", column, refundTestSQLState(err))
			}
			if !got {
				t.Fatalf("runtime role lacks UPDATE on delivery column %s", column)
			}
		}
		for _, column := range []string{
			"id", "refund_id", "payment_order_id", "client_id", "refund_order_no",
			"result", "created_at",
		} {
			var got bool
			if err := pool.QueryRow(refundTestContext(t), `
				SELECT has_column_privilege(current_user, 'refund_notifications', $1, 'UPDATE')
			`, column).Scan(&got); err != nil {
				t.Fatalf("notification identity column privilege %s query failed: SQLSTATE %s", column, refundTestSQLState(err))
			}
			if got {
				t.Fatalf("runtime role can rewrite identity column %s", column)
			}
		}

		seed := refundNotificationSeedTerminal(t, pool, 2800, "SUCCEEDED")
		id := refundNotificationInsertPending(t, pool, seed)
		for _, tc := range []struct {
			name string
			sql  string
		}{
			{name: "refund id", sql: `UPDATE refund_notifications SET refund_id = refund_id WHERE id = $1`},
			{name: "payment id", sql: `UPDATE refund_notifications SET payment_order_id = payment_order_id WHERE id = $1`},
			{name: "client id", sql: `UPDATE refund_notifications SET client_id = client_id WHERE id = $1`},
			{name: "order number", sql: `UPDATE refund_notifications SET refund_order_no = refund_order_no WHERE id = $1`},
			{name: "result", sql: `UPDATE refund_notifications SET result = result WHERE id = $1`},
			{name: "created at", sql: `UPDATE refund_notifications SET created_at = created_at WHERE id = $1`},
		} {
			tc := tc
			t.Run("rewrite "+tc.name, func(t *testing.T) {
				refundTestExpectReject(t, pool, "runtime identity rewrite", refundTestStatePrivilege, "", tc.sql, id)
			})
		}
		refundTestExpectReject(t, pool, "runtime notification delete", refundTestStatePrivilege, "",
			`DELETE FROM refund_notifications WHERE id = $1`, id)
		refundTestExpectReject(t, pool, "runtime notification truncate", refundTestStatePrivilege, "",
			`TRUNCATE refund_notifications`)
		refundTestMustExec(t, pool, "runtime delivery progress update",
			`UPDATE refund_notifications SET updated_at = clock_timestamp() WHERE id = $1`, id)
	})

	t.Run("existing payment notification and refund facts remain unchanged", func(t *testing.T) {
		seed := refundNotificationSeedTerminal(t, pool, 2900, "SUCCEEDED")
		refundBefore := refundNotificationReadRefund(t, pool, seed.refundID)

		var paymentNotificationsBefore, refundsBefore, mockFactsBefore int
		if err := pool.QueryRow(refundTestContext(t), `
			SELECT (SELECT count(*) FROM payment_notifications),
			       (SELECT count(*) FROM refund_orders),
			       (SELECT count(*) FROM mock_refund_transactions)
		`).Scan(&paymentNotificationsBefore, &refundsBefore, &mockFactsBefore); err != nil {
			t.Fatalf("legacy fact counts failed: SQLSTATE %s", refundTestSQLState(err))
		}

		id := refundNotificationInsertPending(t, pool, seed)
		refundTestMustExec(t, pool, "notification progress for legacy snapshot",
			`UPDATE refund_notifications SET updated_at = clock_timestamp() WHERE id = $1`, id)

		var paymentNotificationsAfter, refundsAfter, mockFactsAfter int
		if err := pool.QueryRow(refundTestContext(t), `
			SELECT (SELECT count(*) FROM payment_notifications),
			       (SELECT count(*) FROM refund_orders),
			       (SELECT count(*) FROM mock_refund_transactions)
		`).Scan(&paymentNotificationsAfter, &refundsAfter, &mockFactsAfter); err != nil {
			t.Fatalf("legacy fact re-count failed: SQLSTATE %s", refundTestSQLState(err))
		}
		if paymentNotificationsBefore != paymentNotificationsAfter ||
			refundsBefore != refundsAfter || mockFactsBefore != mockFactsAfter {
			t.Fatalf("notification insert changed legacy counts: payments %d->%d refunds %d->%d mock %d->%d",
				paymentNotificationsBefore, paymentNotificationsAfter,
				refundsBefore, refundsAfter, mockFactsBefore, mockFactsAfter)
		}

		refundAfter := refundNotificationReadRefund(t, pool, seed.refundID)
		refundNotificationRequireSameRefund(t, refundAfter, refundBefore)

		paymentColumns := refundNotificationLoadColumns(t, pool, "payment_notifications")
		wantPaymentColumns := []string{
			"id", "payment_order_id", "client_id", "business_order_no", "result",
			"status", "attempt_count", "next_attempt_at", "current_attempt_number",
			"current_attempt_registered_at", "current_attempt_deadline",
			"current_attempt_finished_at", "current_attempt_confirmed", "last_failure",
			"created_at", "updated_at", "confirmed_at",
		}
		if len(paymentColumns) != len(wantPaymentColumns) {
			t.Fatalf("payment_notifications has %d columns want %d", len(paymentColumns), len(wantPaymentColumns))
		}
		for index, name := range wantPaymentColumns {
			if paymentColumns[index].name != name {
				t.Fatalf("payment_notifications column %d = %q want %q", index+1, paymentColumns[index].name, name)
			}
		}
		var legacyResultCheck string
		if err := pool.QueryRow(refundTestContext(t), `
			SELECT pg_get_constraintdef(c.oid)
			FROM pg_constraint c
			WHERE c.conrelid = 'payment_notifications'::regclass
			  AND c.conname = 'payment_notifications_result_check'
		`).Scan(&legacyResultCheck); err != nil {
			t.Fatalf("legacy payment result check query failed: SQLSTATE %s", refundTestSQLState(err))
		}
		for _, token := range []string{"SUCCEEDED", "FAILED"} {
			if !strings.Contains(legacyResultCheck, token) {
				t.Fatalf("legacy payment result check no longer allows %q: %s", token, legacyResultCheck)
			}
		}
	})
}

// refundTestExpectRejectAny is used only where two aligned CHECK constraints
// can legitimately be reported for the same invalid scalar value.
func refundTestExpectRejectAny(t *testing.T, pool *pgxpool.Pool, label, wantState string, wantConstraints []string, query string, args ...any) {
	t.Helper()
	_, err := pool.Exec(refundTestContext(t), query, args...)
	if err == nil {
		t.Fatalf("%s: expected SQLSTATE %s rejection, statement succeeded", label, wantState)
	}
	state, constraint := refundTestSQLStateAndConstraint(err)
	if state != wantState {
		t.Fatalf("%s: expected SQLSTATE %s, got SQLSTATE %s constraint %q", label, wantState, state, constraint)
	}
	if !slices.Contains(wantConstraints, constraint) {
		t.Fatalf("%s: got constraint %q want one of %v", label, constraint, wantConstraints)
	}
}

type refundNotificationRefundFact struct {
	id, client, paymentID, orderNo, currency, result string
	amount                                           int64
	registeredAt                                     time.Time
	confirmedAt                                      *time.Time
}

func refundNotificationRequireSameRefund(t *testing.T, got, want refundNotificationRefundFact) {
	t.Helper()
	if got.id != want.id || got.client != want.client || got.paymentID != want.paymentID ||
		got.orderNo != want.orderNo || got.currency != want.currency ||
		got.result != want.result || got.amount != want.amount ||
		!got.registeredAt.Equal(want.registeredAt) {
		t.Fatalf("refund facts changed: got %+v want %+v", got, want)
	}
	switch {
	case got.confirmedAt == nil && want.confirmedAt == nil:
	case got.confirmedAt != nil && want.confirmedAt != nil && got.confirmedAt.Equal(*want.confirmedAt):
	default:
		t.Fatalf("refund confirmation time changed: got %+v want %+v", got, want)
	}
}

func refundNotificationReadRefund(t *testing.T, pool *pgxpool.Pool, id string) refundNotificationRefundFact {
	t.Helper()
	var fact refundNotificationRefundFact
	if err := pool.QueryRow(refundTestContext(t), `
		SELECT id::text, client_id, payment_order_id::text, refund_order_no,
		       amount, currency, result, registered_at, confirmed_at
		FROM refund_orders WHERE id = $1
	`, id).Scan(&fact.id, &fact.client, &fact.paymentID, &fact.orderNo,
		&fact.amount, &fact.currency, &fact.result, &fact.registeredAt,
		&fact.confirmedAt); err != nil {
		t.Fatalf("refund fact readback failed: SQLSTATE %s", refundTestSQLState(err))
	}
	return fact
}

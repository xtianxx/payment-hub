//go:build integration

package tests

import (
	"bytes"
	"context"
	"crypto/sha256"
	"debug/buildinfo"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"payment-hub/internal/payment"
	"payment-hub/internal/refund"
	"payment-hub/tests/harness"
)

// The fixed pre-refund application is supplied by the launcher/workflow, never
// rebuilt from the current worktree and never fetched from inside a test. The
// launcher verifies this complete revision before exporting the artifact.
const (
	refundMigrationBaselineSourceSHA = "74fc63f9b8110bb363e39cf0a081ea7669a7b662"
	refundMigrationBaselineBinaryEnv = "PAYMENT_HUB_REFUND_BASELINE_BINARY"
	refundMigrationBaselineSHAEnv    = "PAYMENT_HUB_REFUND_BASELINE_SOURCE_SHA"
	refundMigrationBaselineDigestEnv = "PAYMENT_HUB_REFUND_BASELINE_BINARY_SHA256"
	refundMigrationRoleEnv           = "PAYMENT_HUB_REFUND_TEST_ROLE"

	// The launcher copies the already verified migration image's real Goose CLI
	// into a private run directory. The test receives only this artifact and
	// its declared digest; it never talks to the Docker daemon and never relies
	// on the image entrypoint's fixed event lines as a migration receipt.
	refundMigrationGooseBinaryEnv = "PAYMENT_HUB_REFUND_GOOSE_BINARY"
	refundMigrationGooseDigestEnv = "PAYMENT_HUB_REFUND_GOOSE_BINARY_SHA256"
	refundMigrationGooseVersion   = "goose version: v3.29.0"
	refundMigrationGooseBudget    = 30 * time.Second

	// The ambiguous not-applied attempt and the first reviewed forward step
	// both target 00005. The second reviewed forward step applies only 00006,
	// after historical refunds have been seeded at exact 1-5. This keeps the
	// original failure/withheld-receipt semantics while proving the real
	// 5-to-6 upgrade over existing refund data.
	refundMigrationHistoricalTargetVersion = "5"
	refundMigrationCurrentTargetVersion    = "6"
)

func refundMigrationRequireBaseline(t *testing.T) string {
	t.Helper()

	binary := os.Getenv(refundMigrationBaselineBinaryEnv)
	if binary == "" || !filepath.IsAbs(binary) {
		t.Fatalf("refund migration: %s must be an absolute supplied artifact", refundMigrationBaselineBinaryEnv)
	}
	info, err := os.Stat(binary)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0o111 == 0 {
		t.Fatal("refund migration: supplied baseline artifact is not executable")
	}
	if got := os.Getenv(refundMigrationBaselineSHAEnv); got != refundMigrationBaselineSourceSHA {
		t.Fatalf("refund migration: supplied baseline source SHA = %q want fixed complete revision", got)
	}
	wantDigest := os.Getenv(refundMigrationBaselineDigestEnv)
	if len(wantDigest) != 64 || strings.Trim(wantDigest, "0123456789abcdef") != "" {
		t.Fatal("refund migration: supplied baseline binary digest is invalid")
	}
	data, err := os.ReadFile(binary)
	if err != nil {
		t.Fatal("refund migration: supplied baseline artifact cannot be read")
	}
	sum := sha256.Sum256(data)
	if hex.EncodeToString(sum[:]) != wantDigest {
		t.Fatal("refund migration: supplied baseline binary digest mismatch")
	}

	build, err := buildinfo.ReadFile(binary)
	if err != nil {
		t.Fatal("refund migration: supplied baseline artifact lacks Go build information")
	}
	settings := make(map[string]string, len(build.Settings))
	for _, setting := range build.Settings {
		settings[setting.Key] = setting.Value
	}
	if settings["vcs.revision"] != refundMigrationBaselineSourceSHA {
		t.Fatalf("refund migration: baseline embedded revision = %q want fixed complete revision", settings["vcs.revision"])
	}
	if settings["vcs.modified"] != "false" {
		t.Fatal("refund migration: baseline artifact was not built from a clean fixed checkout")
	}
	if build.Path != "payment-hub/cmd/payment-hub" {
		t.Fatal("refund migration: baseline artifact main package mismatch")
	}
	return binary
}

// refundMigrationRequireGoose verifies the launcher-supplied real Goose CLI.
// The binary is copied from the already verified migration image; its declared
// digest is checked here before any process is started. Only the fixed version
// line is inspected, and no environment or database value is printed.
func refundMigrationRequireGoose(t *testing.T) string {
	t.Helper()

	binary := os.Getenv(refundMigrationGooseBinaryEnv)
	if binary == "" || !filepath.IsAbs(binary) {
		t.Fatalf("refund migration: %s must be an absolute supplied artifact", refundMigrationGooseBinaryEnv)
	}
	if filepath.Base(binary) != "goose" {
		t.Fatal("refund migration: supplied Goose artifact has an unexpected file name")
	}
	info, err := os.Stat(binary)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0o111 == 0 {
		t.Fatal("refund migration: supplied Goose artifact is not executable")
	}
	if info.Mode().Perm()&0o022 != 0 {
		t.Fatal("refund migration: supplied Goose artifact is writable by group or others")
	}
	wantDigest := os.Getenv(refundMigrationGooseDigestEnv)
	if len(wantDigest) != 64 || strings.Trim(wantDigest, "0123456789abcdef") != "" {
		t.Fatal("refund migration: supplied Goose digest is invalid")
	}
	data, err := os.ReadFile(binary)
	if err != nil {
		t.Fatal("refund migration: supplied Goose artifact cannot be read")
	}
	sum := sha256.Sum256(data)
	if hex.EncodeToString(sum[:]) != wantDigest {
		t.Fatal("refund migration: supplied Goose artifact digest mismatch")
	}

	ctx, cancel := context.WithTimeout(context.Background(), us1RequestBudget)
	defer cancel()
	cmd := exec.CommandContext(ctx, binary, "-version")
	cmd.Env = refundMigrationGooseProcessEnv(t.TempDir())
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("refund migration: Goose version probe failed (%s)", refundMigrationGooseCategory(ctx, err, nil))
	}
	if strings.TrimSpace(string(out)) != refundMigrationGooseVersion {
		t.Fatal("refund migration: Goose version does not match the fixed migration image")
	}
	return binary
}

// refundMigrationGooseProcessEnv is the complete, minimal environment for a
// host Goose child. It deliberately excludes the test process environment, so
// only explicitly listed values reach Goose.
func refundMigrationGooseProcessEnv(home string) []string {
	return []string{
		"PATH=/usr/local/bin:/usr/bin:/bin",
		"HOME=" + home,
		"TMPDIR=" + home,
		"TZ=UTC",
	}
}

// refundMigrationGooseUpWithheldReceipt starts the real Goose CLI against the
// harness-verified management database with an explicit target version. The
// ambiguous phase and the first reviewed forward step target 00005; the second
// reviewed forward step targets the current 00006. The management DSN is
// passed only through the child environment; it is never placed in argv, logs,
// reports, or a Hub process. The process is waited for, but its exit status and
// output are
// deliberately not returned as a decision: callers must establish the state
// from the ledger, schema, and existing data snapshot. The fixed category is
// diagnostic only and never contains raw Goose output.
func refundMigrationGooseUpWithheldReceipt(
	t *testing.T, gooseBinary, repoRoot, managementDSN, home, targetVersion string,
) string {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), refundMigrationGooseBudget)
	defer cancel()
	cmd := exec.CommandContext(
		ctx,
		gooseBinary,
		"-env=none",
		"-no-color",
		"-timeout=20s",
		"-dir="+filepath.Join(repoRoot, "migrations"),
		"up-to",
		targetVersion,
	)
	cmd.Dir = repoRoot
	env := refundMigrationGooseProcessEnv(home)
	env = append(env,
		"GOOSE_DRIVER=postgres",
		"GOOSE_DBSTRING="+managementDSN,
	)
	cmd.Env = env

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal("refund migration: Goose process could not start")
	}
	err := cmd.Wait()
	return refundMigrationGooseCategory(ctx, err, append(stdout.Bytes(), stderr.Bytes()...))
}

// refundMigrationGooseCategory reduces a child failure to one fixed token. It
// never returns or logs the raw output because Goose can include the database
// string in its fatal error text.
func refundMigrationGooseCategory(ctx context.Context, err error, output []byte) string {
	if err == nil {
		return "completed"
	}
	if ctx.Err() != nil {
		return "timeout"
	}
	text := strings.ToLower(string(output))
	switch {
	case strings.Contains(text, "42p07"), strings.Contains(text, "already exists"):
		return "relation-conflict"
	case strings.Contains(text, "28p01"), strings.Contains(text, "password authentication failed"):
		return "authentication"
	case strings.Contains(text, "connection refused"), strings.Contains(text, "dial tcp"):
		return "connection"
	case strings.Contains(text, "deadline exceeded"), strings.Contains(text, "timed out"):
		return "timeout"
	default:
		return "process"
	}
}

// refundMigrationCreateGooseConflict installs one committed stand-in relation
// that the real 00005 migration must encounter. The rollback of the real Goose
// migration transaction is what leaves the database at its prior state; this
// scaffolding is removed before the test inspects that state.
func refundMigrationCreateGooseConflict(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), us1RequestBudget)
	defer cancel()
	if _, err := pool.Exec(ctx, "CREATE TABLE public.refund_orders (id integer)"); err != nil {
		t.Fatalf("refund migration: Goose conflict stand-in failed (%s)", us1SQLState(err))
	}
}

// refundMigrationRemoveGooseConflict removes only the one-column stand-in. If
// the relation is no longer that stand-in, the test refuses to drop it and
// reports the unexpected state instead of hiding a real schema.
func refundMigrationRemoveGooseConflict(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()

	if !refundMigrationRelationExists(t, pool, "refund_orders") {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), us1RequestBudget)
	defer cancel()
	if refundMigrationRelationExists(t, pool, "mock_refund_transactions") {
		t.Fatal("refund migration: Goose conflict unexpectedly produced the second refund relation")
	}
	rows, err := pool.Query(ctx, `
		SELECT a.attname, format_type(a.atttypid, a.atttypmod), NOT a.attnotnull
		FROM pg_attribute a
		WHERE a.attrelid = 'public.refund_orders'::regclass
		  AND a.attnum > 0 AND NOT a.attisdropped
		ORDER BY a.attnum
	`)
	if err != nil {
		t.Fatalf("refund migration: Goose conflict inspection failed (%s)", us1SQLState(err))
	}
	var names, types []string
	var nullables []bool
	for rows.Next() {
		var name, dataType string
		var nullable bool
		if err := rows.Scan(&name, &dataType, &nullable); err != nil {
			rows.Close()
			t.Fatal("refund migration: Goose conflict inspection scan failed")
		}
		names = append(names, name)
		types = append(types, dataType)
		nullables = append(nullables, nullable)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		t.Fatalf("refund migration: Goose conflict inspection iteration failed (%s)", us1SQLState(err))
	}
	rows.Close()
	if !slices.Equal(names, []string{"id"}) || !slices.Equal(types, []string{"integer"}) || !slices.Equal(nullables, []bool{true}) {
		t.Fatal("refund migration: refusing to drop a relation that is not the Goose conflict stand-in")
	}
	if _, err := pool.Exec(ctx, "DROP TABLE public.refund_orders"); err != nil {
		t.Fatalf("refund migration: Goose conflict removal failed (%s)", us1SQLState(err))
	}
	if refundMigrationRelationExists(t, pool, "refund_orders") {
		t.Fatal("refund migration: Goose conflict stand-in remains after removal")
	}
}

type refundMigrationLedgerRow struct {
	version int64
	applied bool
	tstamp  time.Time
}

func refundMigrationReadLedger(t *testing.T, pool *pgxpool.Pool) []refundMigrationLedgerRow {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), us1RequestBudget)
	defer cancel()
	rows, err := pool.Query(ctx, `
		SELECT version_id, is_applied, tstamp
		FROM goose_db_version
		WHERE version_id > 0
		ORDER BY version_id
	`)
	if err != nil {
		t.Fatalf("refund migration: goose ledger query failed (%s)", us1SQLState(err))
	}
	defer rows.Close()
	var ledger []refundMigrationLedgerRow
	for rows.Next() {
		var row refundMigrationLedgerRow
		if err := rows.Scan(&row.version, &row.applied, &row.tstamp); err != nil {
			t.Fatalf("refund migration: goose ledger scan failed (%s)", us1SQLState(err))
		}
		ledger = append(ledger, row)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("refund migration: goose ledger iteration failed (%s)", us1SQLState(err))
	}
	return ledger
}

func refundMigrationRequireLedger(t *testing.T, pool *pgxpool.Pool, wantVersions ...int64) []refundMigrationLedgerRow {
	t.Helper()

	ledger := refundMigrationReadLedger(t, pool)
	if len(ledger) != len(wantVersions) {
		t.Fatalf("refund migration: goose ledger has %d rows want %d", len(ledger), len(wantVersions))
	}
	for index, want := range wantVersions {
		if ledger[index].version != want || !ledger[index].applied {
			t.Fatalf("refund migration: goose ledger row %d = %+v want applied version %d", index, ledger[index], want)
		}
	}
	return ledger
}

func refundMigrationRequireSameLedger(t *testing.T, got, want []refundMigrationLedgerRow) {
	t.Helper()

	if len(got) != len(want) {
		t.Fatalf("refund migration: goose ledger changed length: got %d want %d", len(got), len(want))
	}
	for index := range want {
		if got[index].version != want[index].version ||
			got[index].applied != want[index].applied ||
			!got[index].tstamp.Equal(want[index].tstamp) {
			t.Fatalf("refund migration: goose ledger row %d changed: got %+v want %+v", index, got[index], want[index])
		}
	}
}

var refundMigrationReservedConstraintNames = []string{
	"payment_orders_client_snapshot_key",
	"refund_orders_client_id_check",
	"refund_orders_refund_order_no_check",
	"refund_orders_amount_check",
	"refund_orders_currency_check",
	"refund_orders_result_check",
	"refund_orders_result_confirmed_at_check",
	"refund_orders_client_refund_order_no_key",
	"refund_orders_payment_snapshot_fk",
	"refund_orders_identity_snapshot_key",
	"refund_orders_pkey",
	"refund_orders_notification_identity_key",
	"refund_notifications_pkey",
	"refund_notifications_refund_id_key",
	"refund_notifications_refund_fk",
	"refund_notifications_client_id_check",
	"refund_notifications_refund_order_no_check",
	"refund_notifications_result_check",
	"refund_notifications_status_check",
	"refund_notifications_attempt_count_check",
	"refund_notifications_last_failure_check",
	"refund_notifications_current_attempt_check",
	"refund_notifications_current_attempt_finish_check",
	"refund_notifications_confirmed_check",
	"refund_notifications_confirmed_at_only_check",
	"refund_notifications_confirmed_attempt_status_check",
	"refund_notifications_confirmed_time_check",
	"refund_notifications_exhausted_check",
	"refund_notifications_pending_progress_check",
	"refund_notifications_terminal_next_check",
	"mock_refund_transactions_pkey",
	"mock_refund_transactions_result_check",
	"mock_refund_transactions_refund_fk",
}

var refundMigrationReservedFunctionNames = []string{
	"refund_orders_require_initial_unknown",
	"refund_orders_enforce_transition",
	"refund_orders_reject_delete",
	"mock_refund_transactions_reject_mutation",
}

var refundMigrationReservedIndexNames = []string{
	"payment_orders_client_snapshot_key",
	"refund_orders_pkey",
	"refund_orders_client_refund_order_no_key",
	"refund_orders_identity_snapshot_key",
	"refund_orders_payment_active_key",
	"refund_orders_notification_identity_key",
	"refund_notifications_pkey",
	"refund_notifications_refund_id_key",
	"refund_notifications_pending_ready_idx",
	"refund_notifications_pending_deadline_idx",
	"mock_refund_transactions_pkey",
	"mock_refund_transactions_payment_succeeded_key",
}

var refundMigrationReservedTriggerNames = []string{
	"refund_orders_initial_unknown",
	"refund_orders_enforce_transition",
	"refund_orders_reject_delete",
	"mock_refund_transactions_reject_mutation",
}

// refundMigrationRequireNoRefundSchema proves the migration left none of the
// refund tables, the notification outbox, or any reserved object behind. It is
// used after a known controlled failure and after the ambiguous not-applied
// branch before any forward recovery is considered.
func refundMigrationRequireNoRefundSchema(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()

	for _, name := range []string{"refund_orders", "mock_refund_transactions", "refund_notifications"} {
		if refundMigrationRelationExists(t, pool, name) {
			t.Fatalf("refund migration: prior migration left relation %s", name)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), us1RequestBudget)
	defer cancel()
	var constraints, functions, indexes, triggers int
	if err := pool.QueryRow(ctx, `
		SELECT
			(SELECT count(*) FROM pg_constraint WHERE conname::text = ANY($1)),
			(SELECT count(*) FROM pg_proc p
			 JOIN pg_namespace n ON n.oid = p.pronamespace
			 WHERE n.nspname = 'public' AND p.proname::text = ANY($2)),
			(SELECT count(*) FROM pg_class
			 WHERE relkind = 'i' AND relname::text = ANY($3)),
			(SELECT count(*) FROM pg_trigger WHERE tgname::text = ANY($4))
	`, refundMigrationReservedConstraintNames, refundMigrationReservedFunctionNames,
		refundMigrationReservedIndexNames, refundMigrationReservedTriggerNames,
	).Scan(&constraints, &functions, &indexes, &triggers); err != nil {
		t.Fatalf("refund migration: no-refund-schema query failed (%s)", us1SQLState(err))
	}
	if constraints != 0 || functions != 0 || indexes != 0 || triggers != 0 {
		t.Fatalf(
			"refund migration: prior migration left reserved refund objects (constraints=%d functions=%d indexes=%d triggers=%d)",
			constraints, functions, indexes, triggers,
		)
	}
}

func refundMigrationRelationExists(t *testing.T, pool *pgxpool.Pool, name string) bool {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), us1RequestBudget)
	defer cancel()
	var count int
	if err := pool.QueryRow(ctx, `
		SELECT count(*)
		FROM pg_class c
		JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = 'public' AND c.relname = $1 AND c.relkind = 'r'
	`, name).Scan(&count); err != nil {
		t.Fatalf("refund migration: relation lookup failed (%s)", us1SQLState(err))
	}
	return count == 1
}

type refundMigrationColumn struct {
	name, dataType, udtName, collation, defaultExpr, defaultContains string
	nullable                                                         bool
}

type refundMigrationConstraint struct {
	name, kind                                string
	columns, referencedColumns                []string
	referencedTable, deleteAction, definition string
}

type refundMigrationIndex struct {
	name, predicate string
	unique, primary bool
	valid, ready    bool
	columns         []string
}

type refundMigrationTrigger struct {
	name, timing, function, enabled string
	events                          []string
}

func refundMigrationColumns(t *testing.T, pool *pgxpool.Pool, table string) []refundMigrationColumn {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), us1RequestBudget)
	defer cancel()
	rows, err := pool.Query(ctx, `
		SELECT a.attname, format_type(a.atttypid, a.atttypmod), t.typname,
		       coalesce(c.collname, ''),
		       coalesce(pg_get_expr(d.adbin, d.adrelid), ''),
		       NOT a.attnotnull
		FROM pg_attribute a
		JOIN pg_type t ON t.oid = a.atttypid
		LEFT JOIN pg_attrdef d ON d.adrelid = a.attrelid AND d.adnum = a.attnum
		LEFT JOIN pg_collation c ON c.oid = a.attcollation
		WHERE a.attrelid = $1::regclass AND a.attnum > 0 AND NOT a.attisdropped
		ORDER BY a.attnum
	`, "public."+table)
	if err != nil {
		t.Fatalf("refund migration: %s column metadata failed (%s)", table, us1SQLState(err))
	}
	defer rows.Close()
	var columns []refundMigrationColumn
	for rows.Next() {
		var column refundMigrationColumn
		if err := rows.Scan(
			&column.name, &column.dataType, &column.udtName,
			&column.collation, &column.defaultExpr, &column.nullable,
		); err != nil {
			t.Fatalf("refund migration: %s column metadata scan failed", table)
		}
		columns = append(columns, column)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("refund migration: %s column metadata iteration failed (%s)", table, us1SQLState(err))
	}
	return columns
}

func refundMigrationRequireColumns(t *testing.T, table string, got, want []refundMigrationColumn) {
	t.Helper()

	if len(got) != len(want) {
		t.Fatalf("refund migration: %s has %d columns want %d", table, len(got), len(want))
	}
	for index := range want {
		actual, expected := got[index], want[index]
		if actual.name != expected.name || actual.dataType != expected.dataType ||
			actual.udtName != expected.udtName || actual.nullable != expected.nullable {
			t.Fatalf("refund migration: %s column %d = %+v want %+v", table, index+1, actual, expected)
		}
		if expected.collation != "" && actual.collation != expected.collation {
			t.Fatalf("refund migration: %s column %s collation = %q want %q", table, actual.name, actual.collation, expected.collation)
		}
		if expected.defaultContains != "" {
			if !strings.Contains(actual.defaultExpr, expected.defaultContains) {
				t.Fatalf("refund migration: %s column %s default does not contain %q", table, actual.name, expected.defaultContains)
			}
		} else if actual.defaultExpr != "" {
			t.Fatalf("refund migration: %s column %s has unexpected default %q", table, actual.name, actual.defaultExpr)
		}
	}
}

func refundMigrationConstraints(t *testing.T, pool *pgxpool.Pool, table string) map[string]refundMigrationConstraint {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), us1RequestBudget)
	defer cancel()
	rows, err := pool.Query(ctx, `
		SELECT c.conname, c.contype::text,
		       ARRAY(
		           SELECT a.attname::text
		           FROM unnest(c.conkey) WITH ORDINALITY AS k(attnum, ord)
		           JOIN pg_attribute a ON a.attrelid = c.conrelid AND a.attnum = k.attnum
		           ORDER BY k.ord
		       ),
		       CASE WHEN c.confrelid <> 0 THEN c.confrelid::regclass::text ELSE '' END,
		       ARRAY(
		           SELECT a.attname::text
		           FROM unnest(c.confkey) WITH ORDINALITY AS k(attnum, ord)
		           JOIN pg_attribute a ON a.attrelid = c.confrelid AND a.attnum = k.attnum
		           ORDER BY k.ord
		       ),
		       c.confdeltype::text,
		       pg_get_constraintdef(c.oid)
		FROM pg_constraint c
		WHERE c.conrelid = $1::regclass AND c.contype <> 'n'
		ORDER BY c.conname
	`, "public."+table)
	if err != nil {
		t.Fatalf("refund migration: %s constraint metadata failed (%s)", table, us1SQLState(err))
	}
	defer rows.Close()
	constraints := make(map[string]refundMigrationConstraint)
	for rows.Next() {
		var constraint refundMigrationConstraint
		if err := rows.Scan(
			&constraint.name, &constraint.kind, &constraint.columns,
			&constraint.referencedTable, &constraint.referencedColumns,
			&constraint.deleteAction, &constraint.definition,
		); err != nil {
			t.Fatalf("refund migration: %s constraint metadata scan failed", table)
		}
		constraints[constraint.name] = constraint
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("refund migration: %s constraint metadata iteration failed (%s)", table, us1SQLState(err))
	}
	return constraints
}

func refundMigrationRequireConstraint(
	t *testing.T,
	constraints map[string]refundMigrationConstraint,
	name, kind string,
	columns []string,
) refundMigrationConstraint {
	t.Helper()

	constraint, ok := constraints[name]
	if !ok {
		t.Fatalf("refund migration: missing constraint %s", name)
	}
	if constraint.kind != kind {
		t.Fatalf("refund migration: constraint %s kind = %q want %q", name, constraint.kind, kind)
	}
	if len(columns) > 0 && !slices.Equal(constraint.columns, columns) {
		t.Fatalf("refund migration: constraint %s columns = %v want %v", name, constraint.columns, columns)
	}
	return constraint
}

func refundMigrationIndexes(t *testing.T, pool *pgxpool.Pool, table string) map[string]refundMigrationIndex {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), us1RequestBudget)
	defer cancel()
	rows, err := pool.Query(ctx, `
		SELECT i.relname, ix.indisunique, ix.indisprimary, ix.indisvalid, ix.indisready,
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
		WHERE n.nspname = 'public' AND t.relname = $1
		ORDER BY i.relname
	`, table)
	if err != nil {
		t.Fatalf("refund migration: %s index metadata failed (%s)", table, us1SQLState(err))
	}
	defer rows.Close()
	indexes := make(map[string]refundMigrationIndex)
	for rows.Next() {
		var index refundMigrationIndex
		if err := rows.Scan(
			&index.name, &index.unique, &index.primary, &index.valid,
			&index.ready, &index.columns, &index.predicate,
		); err != nil {
			t.Fatalf("refund migration: %s index metadata scan failed", table)
		}
		indexes[index.name] = index
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("refund migration: %s index metadata iteration failed (%s)", table, us1SQLState(err))
	}
	return indexes
}

func refundMigrationRequireIndex(
	t *testing.T,
	indexes map[string]refundMigrationIndex,
	name string,
	unique, primary bool,
	columns []string,
) refundMigrationIndex {
	t.Helper()

	index, ok := indexes[name]
	if !ok {
		t.Fatalf("refund migration: missing index %s", name)
	}
	if index.unique != unique || index.primary != primary || !index.valid || !index.ready {
		t.Fatalf(
			"refund migration: index %s flags = unique:%t primary:%t valid:%t ready:%t",
			name, index.unique, index.primary, index.valid, index.ready,
		)
	}
	if !slices.Equal(index.columns, columns) {
		t.Fatalf("refund migration: index %s columns = %v want %v", name, index.columns, columns)
	}
	return index
}

func refundMigrationTriggers(t *testing.T, pool *pgxpool.Pool, table string) map[string]refundMigrationTrigger {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), us1RequestBudget)
	defer cancel()
	rows, err := pool.Query(ctx, `
		SELECT t.tgname, t.tgtype::integer, t.tgenabled::text, p.proname
		FROM pg_trigger t
		JOIN pg_proc p ON p.oid = t.tgfoid
		WHERE t.tgrelid = $1::regclass AND NOT t.tgisinternal
		ORDER BY t.tgname
	`, "public."+table)
	if err != nil {
		t.Fatalf("refund migration: %s trigger metadata failed (%s)", table, us1SQLState(err))
	}
	defer rows.Close()
	triggers := make(map[string]refundMigrationTrigger)
	for rows.Next() {
		var trigger refundMigrationTrigger
		var typeMask int
		if err := rows.Scan(&trigger.name, &typeMask, &trigger.enabled, &trigger.function); err != nil {
			t.Fatalf("refund migration: %s trigger metadata scan failed", table)
		}
		if typeMask&1 == 0 {
			t.Fatalf("refund migration: trigger %s is not FOR EACH ROW", trigger.name)
		}
		switch {
		case typeMask&64 != 0:
			trigger.timing = "INSTEAD OF"
		case typeMask&2 != 0:
			trigger.timing = "BEFORE"
		default:
			trigger.timing = "AFTER"
		}
		for _, event := range []struct {
			bit  int
			name string
		}{
			{4, "INSERT"},
			{8, "DELETE"},
			{16, "UPDATE"},
			{32, "TRUNCATE"},
		} {
			if typeMask&event.bit != 0 {
				trigger.events = append(trigger.events, event.name)
			}
		}
		slices.Sort(trigger.events)
		triggers[trigger.name] = trigger
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("refund migration: %s trigger metadata iteration failed (%s)", table, us1SQLState(err))
	}
	return triggers
}

func refundMigrationRequireTrigger(
	t *testing.T,
	triggers map[string]refundMigrationTrigger,
	name, timing, function string,
	events ...string,
) {
	t.Helper()

	trigger, ok := triggers[name]
	if !ok {
		t.Fatalf("refund migration: missing trigger %s", name)
	}
	slices.Sort(events)
	if trigger.timing != timing || trigger.function != function ||
		trigger.enabled != "O" || !slices.Equal(trigger.events, events) {
		t.Fatalf(
			"refund migration: trigger %s = %s %v via %s enabled=%s want %s %v via %s enabled=O",
			name, trigger.timing, trigger.events, trigger.function, trigger.enabled,
			timing, events, function,
		)
	}
}

func refundMigrationRequireTriggerFunctions(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), us1RequestBudget)
	defer cancel()
	rows, err := pool.Query(ctx, `
		SELECT p.proname, p.prorettype = 'trigger'::regtype, l.lanname, p.prosecdef, p.pronargs::integer
		FROM pg_proc p
		JOIN pg_namespace n ON n.oid = p.pronamespace
		JOIN pg_language l ON l.oid = p.prolang
		WHERE n.nspname = 'public' AND p.proname::text = ANY($1)
		ORDER BY p.proname
	`, refundMigrationReservedFunctionNames)
	if err != nil {
		t.Fatalf("refund migration: trigger function metadata failed (%s)", us1SQLState(err))
	}
	defer rows.Close()
	seen := make(map[string]bool)
	for rows.Next() {
		var name, language string
		var returnsTrigger, securityDefiner bool
		var arguments int
		if err := rows.Scan(&name, &returnsTrigger, &language, &securityDefiner, &arguments); err != nil {
			t.Fatalf("refund migration: trigger function metadata scan failed")
		}
		if !returnsTrigger || language != "plpgsql" || securityDefiner || arguments != 0 {
			t.Fatalf("refund migration: trigger function %s has an unexpected definition", name)
		}
		seen[name] = true
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("refund migration: trigger function metadata iteration failed (%s)", us1SQLState(err))
	}
	if len(seen) != len(refundMigrationReservedFunctionNames) {
		t.Fatalf("refund migration: found %d trigger functions want %d", len(seen), len(refundMigrationReservedFunctionNames))
	}
}

// refundMigrationRequireRefundSchema checks the complete observable refund
// schema: tables, columns, defaults, constraints, foreign-key actions, indexes,
// partial predicates, trigger timing/events/functions, and trigger functions.
// It never modifies the schema. After exactly 00005, withRefundNotifications is
// false: the 00006-only identity constraint/index and the notification outbox
// must still be absent. After 00006 it is true and the delta must exist. The
// notification table itself is checked separately.
func refundMigrationRequireRefundSchema(t *testing.T, pool *pgxpool.Pool, withRefundNotifications bool) {
	t.Helper()

	for _, name := range []string{"refund_orders", "mock_refund_transactions"} {
		if !refundMigrationRelationExists(t, pool, name) {
			t.Fatalf("refund migration: relation %s is missing after 00005", name)
		}
	}
	if !withRefundNotifications && refundMigrationRelationExists(t, pool, "refund_notifications") {
		t.Fatal("refund migration: refund_notifications exists before 00006")
	}

	refundMigrationRequireColumns(t, "refund_orders", refundMigrationColumns(t, pool, "refund_orders"), []refundMigrationColumn{
		{name: "id", dataType: "uuid", udtName: "uuid"},
		{name: "client_id", dataType: "text", udtName: "text", collation: "C"},
		{name: "refund_order_no", dataType: "text", udtName: "text", collation: "C"},
		{name: "payment_order_id", dataType: "uuid", udtName: "uuid"},
		{name: "amount", dataType: "bigint", udtName: "int8"},
		{name: "currency", dataType: "text", udtName: "text"},
		{name: "result", dataType: "text", udtName: "text", defaultContains: "UNKNOWN"},
		{name: "registered_at", dataType: "timestamp with time zone", udtName: "timestamptz"},
		{name: "confirmed_at", dataType: "timestamp with time zone", udtName: "timestamptz", nullable: true},
	})
	refundMigrationRequireColumns(t, "mock_refund_transactions", refundMigrationColumns(t, pool, "mock_refund_transactions"), []refundMigrationColumn{
		{name: "refund_id", dataType: "uuid", udtName: "uuid"},
		{name: "payment_order_id", dataType: "uuid", udtName: "uuid"},
		{name: "amount", dataType: "bigint", udtName: "int8"},
		{name: "currency", dataType: "text", udtName: "text"},
		{name: "result", dataType: "text", udtName: "text"},
		{name: "decided_at", dataType: "timestamp with time zone", udtName: "timestamptz"},
	})

	refundConstraints := refundMigrationConstraints(t, pool, "refund_orders")
	// Exact 00005 has 10 constraints and 4 indexes. 00006 adds only the
	// five-column notification identity key/index on this table before the
	// separate outbox table.
	wantRefundConstraints := 10
	if withRefundNotifications {
		wantRefundConstraints = 11
	}
	if len(refundConstraints) != wantRefundConstraints {
		t.Fatalf("refund migration: refund_orders has %d constraints want %d", len(refundConstraints), wantRefundConstraints)
	}
	refundMigrationRequireConstraint(t, refundConstraints, "refund_orders_pkey", "p", []string{"id"})
	clientCheck := refundMigrationRequireConstraint(t, refundConstraints, "refund_orders_client_id_check", "c", nil)
	orderCheck := refundMigrationRequireConstraint(t, refundConstraints, "refund_orders_refund_order_no_check", "c", nil)
	amountCheck := refundMigrationRequireConstraint(t, refundConstraints, "refund_orders_amount_check", "c", nil)
	currencyCheck := refundMigrationRequireConstraint(t, refundConstraints, "refund_orders_currency_check", "c", nil)
	resultCheck := refundMigrationRequireConstraint(t, refundConstraints, "refund_orders_result_check", "c", nil)
	confirmationCheck := refundMigrationRequireConstraint(t, refundConstraints, "refund_orders_result_confirmed_at_check", "c", nil)
	refundMigrationRequireConstraint(t, refundConstraints, "refund_orders_client_refund_order_no_key", "u", []string{"client_id", "refund_order_no"})
	refundMigrationRequireConstraint(t, refundConstraints, "refund_orders_identity_snapshot_key", "u", []string{"id", "payment_order_id", "amount", "currency"})
	if withRefundNotifications {
		refundMigrationRequireConstraint(t, refundConstraints, "refund_orders_notification_identity_key", "u", []string{"id", "client_id", "refund_order_no", "payment_order_id", "result"})
	} else if _, ok := refundConstraints["refund_orders_notification_identity_key"]; ok {
		t.Fatal("refund migration: 00006 refund notification identity constraint exists before 00006")
	}
	snapshotFK := refundMigrationRequireConstraint(t, refundConstraints, "refund_orders_payment_snapshot_fk", "f", []string{"client_id", "payment_order_id", "amount", "currency"})
	if snapshotFK.referencedTable != "payment_orders" ||
		!slices.Equal(snapshotFK.referencedColumns, []string{"client_id", "id", "amount", "currency"}) ||
		snapshotFK.deleteAction != "r" {
		t.Fatalf("refund migration: payment snapshot foreign key mismatch: %+v", snapshotFK)
	}
	for _, check := range []struct {
		name, token string
		constraint  refundMigrationConstraint
	}{
		{"refund_orders_client_id_check", "char_length(client_id)", clientCheck},
		{"refund_orders_refund_order_no_check", "char_length(refund_order_no)", orderCheck},
		{"refund_orders_amount_check", "amount >=", amountCheck},
		{"refund_orders_amount_check", "1000000", amountCheck},
		{"refund_orders_currency_check", "CNY", currencyCheck},
		{"refund_orders_result_check", "UNKNOWN", resultCheck},
		{"refund_orders_result_check", "SUCCEEDED", resultCheck},
		{"refund_orders_result_check", "FAILED", resultCheck},
		{"refund_orders_result_confirmed_at_check", "confirmed_at IS NULL", confirmationCheck},
		{"refund_orders_result_confirmed_at_check", "confirmed_at IS NOT NULL", confirmationCheck},
	} {
		if !strings.Contains(check.constraint.definition, check.token) {
			t.Fatalf("refund migration: constraint %s definition is missing %q", check.name, check.token)
		}
	}

	mockConstraints := refundMigrationConstraints(t, pool, "mock_refund_transactions")
	if len(mockConstraints) != 3 {
		t.Fatalf("refund migration: mock_refund_transactions has %d constraints want 3", len(mockConstraints))
	}
	refundMigrationRequireConstraint(t, mockConstraints, "mock_refund_transactions_pkey", "p", []string{"refund_id"})
	mockResultCheck := refundMigrationRequireConstraint(t, mockConstraints, "mock_refund_transactions_result_check", "c", nil)
	mockFK := refundMigrationRequireConstraint(t, mockConstraints, "mock_refund_transactions_refund_fk", "f", []string{"refund_id", "payment_order_id", "amount", "currency"})
	if mockFK.referencedTable != "refund_orders" ||
		!slices.Equal(mockFK.referencedColumns, []string{"id", "payment_order_id", "amount", "currency"}) ||
		mockFK.deleteAction != "r" {
		t.Fatalf("refund migration: Mock refund foreign key mismatch: %+v", mockFK)
	}
	for _, token := range []string{"SUCCEEDED", "FAILED"} {
		if !strings.Contains(mockResultCheck.definition, token) {
			t.Fatalf("refund migration: mock result check is missing %q", token)
		}
	}

	paymentConstraints := refundMigrationConstraints(t, pool, "payment_orders")
	refundMigrationRequireConstraint(
		t, paymentConstraints, "payment_orders_client_snapshot_key", "u",
		[]string{"client_id", "id", "amount", "currency"},
	)

	refundIndexes := refundMigrationIndexes(t, pool, "refund_orders")
	wantRefundIndexes := 4
	if withRefundNotifications {
		wantRefundIndexes = 5
	}
	if len(refundIndexes) != wantRefundIndexes {
		t.Fatalf("refund migration: refund_orders has %d indexes want %d", len(refundIndexes), wantRefundIndexes)
	}
	refundMigrationRequireIndex(t, refundIndexes, "refund_orders_pkey", true, true, []string{"id"})
	refundMigrationRequireIndex(t, refundIndexes, "refund_orders_client_refund_order_no_key", true, false, []string{"client_id", "refund_order_no"})
	refundMigrationRequireIndex(t, refundIndexes, "refund_orders_identity_snapshot_key", true, false, []string{"id", "payment_order_id", "amount", "currency"})
	if withRefundNotifications {
		refundMigrationRequireIndex(t, refundIndexes, "refund_orders_notification_identity_key", true, false, []string{"id", "client_id", "refund_order_no", "payment_order_id", "result"})
	} else if _, ok := refundIndexes["refund_orders_notification_identity_key"]; ok {
		t.Fatal("refund migration: 00006 refund notification identity index exists before 00006")
	}
	active := refundMigrationRequireIndex(t, refundIndexes, "refund_orders_payment_active_key", true, false, []string{"payment_order_id"})
	if !strings.Contains(active.predicate, "UNKNOWN") || !strings.Contains(active.predicate, "SUCCEEDED") {
		t.Fatalf("refund migration: active-refund predicate = %q", active.predicate)
	}

	mockIndexes := refundMigrationIndexes(t, pool, "mock_refund_transactions")
	if len(mockIndexes) != 2 {
		t.Fatalf("refund migration: mock_refund_transactions has %d indexes want 2", len(mockIndexes))
	}
	refundMigrationRequireIndex(t, mockIndexes, "mock_refund_transactions_pkey", true, true, []string{"refund_id"})
	mockSuccess := refundMigrationRequireIndex(t, mockIndexes, "mock_refund_transactions_payment_succeeded_key", true, false, []string{"payment_order_id"})
	if !strings.Contains(mockSuccess.predicate, "SUCCEEDED") {
		t.Fatalf("refund migration: Mock success predicate = %q", mockSuccess.predicate)
	}

	refundTriggers := refundMigrationTriggers(t, pool, "refund_orders")
	if len(refundTriggers) != 3 {
		t.Fatalf("refund migration: refund_orders has %d triggers want 3", len(refundTriggers))
	}
	refundMigrationRequireTrigger(t, refundTriggers, "refund_orders_initial_unknown", "BEFORE", "refund_orders_require_initial_unknown", "INSERT")
	refundMigrationRequireTrigger(t, refundTriggers, "refund_orders_enforce_transition", "BEFORE", "refund_orders_enforce_transition", "UPDATE")
	refundMigrationRequireTrigger(t, refundTriggers, "refund_orders_reject_delete", "BEFORE", "refund_orders_reject_delete", "DELETE")
	mockTriggers := refundMigrationTriggers(t, pool, "mock_refund_transactions")
	if len(mockTriggers) != 1 {
		t.Fatalf("refund migration: mock_refund_transactions has %d triggers want 1", len(mockTriggers))
	}
	refundMigrationRequireTrigger(t, mockTriggers, "mock_refund_transactions_reject_mutation", "BEFORE", "mock_refund_transactions_reject_mutation", "DELETE", "UPDATE")

	refundMigrationRequireTriggerFunctions(t, pool)
}

// refundMigrationRequireRefundNotificationSchema checks the minimal 00006
// shape needed by this recovery lane: the outbox exists, its refund identity is
// unique, and its client/order/payment/result association is the same refund
// row. Detailed constraint and privilege matrices live in the ordinary-lane
// schema test.
func refundMigrationRequireRefundNotificationSchema(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()

	if !refundMigrationRelationExists(t, pool, "refund_notifications") {
		t.Fatal("refund migration: refund_notifications is missing after 00006")
	}
	constraints := refundMigrationConstraints(t, pool, "refund_notifications")
	if len(constraints) != 18 {
		t.Fatalf("refund migration: refund_notifications has %d constraints want 18", len(constraints))
	}
	refundMigrationRequireConstraint(t, constraints, "refund_notifications_pkey", "p", []string{"id"})
	refundMigrationRequireConstraint(t, constraints, "refund_notifications_refund_id_key", "u", []string{"refund_id"})
	fk := refundMigrationRequireConstraint(t, constraints, "refund_notifications_refund_fk", "f",
		[]string{"refund_id", "client_id", "refund_order_no", "payment_order_id", "result"})
	if fk.referencedTable != "refund_orders" ||
		!slices.Equal(fk.referencedColumns, []string{"id", "client_id", "refund_order_no", "payment_order_id", "result"}) ||
		fk.deleteAction != "r" {
		t.Fatalf("refund migration: refund notification foreign key mismatch: %+v", fk)
	}
	resultCheck := refundMigrationRequireConstraint(t, constraints, "refund_notifications_result_check", "c", nil)
	if !strings.Contains(resultCheck.definition, "SUCCEEDED") ||
		strings.Contains(resultCheck.definition, "FAILED") ||
		strings.Contains(resultCheck.definition, "UNKNOWN") {
		t.Fatalf("refund migration: notification result check is not success-only: %s", resultCheck.definition)
	}
	statusCheck := refundMigrationRequireConstraint(t, constraints, "refund_notifications_status_check", "c", nil)
	for _, token := range []string{"PENDING", "CONFIRMED", "EXHAUSTED"} {
		if !strings.Contains(statusCheck.definition, token) {
			t.Fatalf("refund migration: notification status check is missing %q: %s", token, statusCheck.definition)
		}
	}

	indexes := refundMigrationIndexes(t, pool, "refund_notifications")
	if len(indexes) != 4 {
		t.Fatalf("refund migration: refund_notifications has %d indexes want 4", len(indexes))
	}
	refundMigrationRequireIndex(t, indexes, "refund_notifications_pkey", true, true, []string{"id"})
	refundMigrationRequireIndex(t, indexes, "refund_notifications_refund_id_key", true, false, []string{"refund_id"})
	ready := refundMigrationRequireIndex(t, indexes, "refund_notifications_pending_ready_idx", false, false,
		[]string{"next_attempt_at", "created_at", "id"})
	if !strings.Contains(ready.predicate, "PENDING") {
		t.Fatalf("refund migration: notification ready predicate = %q", ready.predicate)
	}
	deadline := refundMigrationRequireIndex(t, indexes, "refund_notifications_pending_deadline_idx", false, false,
		[]string{"current_attempt_deadline"})
	if !strings.Contains(deadline.predicate, "PENDING") ||
		!strings.Contains(deadline.predicate, "current_attempt_finished_at IS NULL") {
		t.Fatalf("refund migration: notification deadline predicate = %q", deadline.predicate)
	}
}

func refundMigrationCountRefundNotifications(t *testing.T, pool *pgxpool.Pool) int {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), us1RequestBudget)
	defer cancel()
	var count int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM refund_notifications`).Scan(&count); err != nil {
		t.Fatalf("refund migration: notification count query failed (%s)", us1SQLState(err))
	}
	return count
}

// refundMigrationRequireNoRefundNotificationBackfill proves that advancing an
// older database to 00006 does not synthesize records for refunds that were
// confirmed before refund notifications were enabled.
func refundMigrationRequireNoRefundNotificationBackfill(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()

	if !refundMigrationRelationExists(t, pool, "refund_notifications") {
		t.Fatal("refund migration: refund_notifications is missing")
	}
	if count := refundMigrationCountRefundNotifications(t, pool); count != 0 {
		t.Fatalf("refund migration: older confirmations were backfilled into %d notifications", count)
	}
}

func refundMigrationRead00005(t *testing.T, repoRoot string) string {
	t.Helper()

	data, err := os.ReadFile(filepath.Join(repoRoot, "migrations", "00005_create_refunds.sql"))
	if err != nil {
		t.Fatal("refund migration: migration 00005 cannot be read")
	}
	if len(data) == 0 {
		t.Fatal("refund migration: migration 00005 is empty")
	}
	return string(data)
}

// refundMigrationRequireControlledFailure runs the real 00005 SQL inside one
// transaction after creating a conflicting stand-in relation. The migration
// fails at its first CREATE TABLE and PostgreSQL aborts the transaction; the
// rollback must remove that stand-in, every earlier 00005 object, and leave the
// goose ledger on 1-4. This is a controlled migration failure, not a down step.
func refundMigrationRequireControlledFailure(t *testing.T, pool *pgxpool.Pool, migrationSQL string) {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), 2*us1RequestBudget)
	defer cancel()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("refund migration: controlled failure transaction failed (%s)", us1SQLState(err))
	}
	defer func() {
		rollbackCtx, rollbackCancel := context.WithTimeout(context.Background(), us1CleanupBudget)
		defer rollbackCancel()
		us2RequireRollback(t, tx.Rollback(rollbackCtx), "refund controlled migration failure")
	}()
	if _, err := tx.Exec(ctx, "CREATE TABLE refund_orders (id integer)"); err != nil {
		t.Fatalf("refund migration: controlled failure stand-in failed (%s)", us1SQLState(err))
	}
	if _, err := tx.Exec(ctx, migrationSQL); err == nil {
		t.Fatal("refund migration: controlled migration failure unexpectedly succeeded")
	} else if got := us1SQLState(err); got != "42P07" {
		t.Fatalf("refund migration: controlled failure SQLSTATE = %s want 42P07", got)
	}
	if err := tx.Rollback(ctx); err != nil && !errors.Is(err, pgx.ErrTxClosed) {
		t.Fatalf("refund migration: controlled failure rollback failed (%s)", us1SQLState(err))
	}
	refundMigrationRequireNoRefundSchema(t, pool)
}

func refundMigrationRole(t *testing.T) string {
	t.Helper()

	role := strings.TrimSpace(os.Getenv(refundMigrationRoleEnv))
	if role == "" || !strings.HasPrefix(role, "payment_hub_refund_run_") {
		t.Fatalf("refund migration: %s is not the restricted run role", refundMigrationRoleEnv)
	}
	for _, value := range role {
		if (value < 'a' || value > 'z') && (value < '0' || value > '9') && value != '_' {
			t.Fatalf("refund migration: %s contains an invalid role character", refundMigrationRoleEnv)
		}
	}
	return role
}

func refundMigrationGrantRefundRuntime(t *testing.T, pool *pgxpool.Pool, role string) {
	t.Helper()

	quoted := pgx.Identifier{role}.Sanitize()
	ctx, cancel := context.WithTimeout(context.Background(), us1RequestBudget)
	defer cancel()
	if _, err := pool.Exec(ctx, fmt.Sprintf(`
		GRANT SELECT, INSERT ON refund_orders TO %[1]s;
		GRANT UPDATE (result, confirmed_at) ON refund_orders TO %[1]s;
		GRANT SELECT, INSERT ON refund_notifications TO %[1]s;
		GRANT UPDATE (status, attempt_count, next_attempt_at,
		              current_attempt_number, current_attempt_registered_at,
		              current_attempt_deadline, current_attempt_finished_at,
		              current_attempt_confirmed, last_failure, updated_at,
		              confirmed_at) ON refund_notifications TO %[1]s;
		GRANT SELECT, INSERT ON mock_refund_transactions TO %[1]s;
	`, quoted)); err != nil {
		t.Fatalf("refund migration: restricted refund grants failed (%s)", us1SQLState(err))
	}
}

func refundMigrationRequireRestrictedPrivileges(t *testing.T, pool *pgxpool.Pool, role string) {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), us1RequestBudget)
	defer cancel()
	var currentUser string
	var ledgerInsert, ledgerUpdate, ledgerDelete bool
	var refundSelect, refundInsert, refundResultUpdate, refundConfirmedUpdate bool
	var refundOtherUpdate, refundDelete bool
	var notificationSelect, notificationInsert bool
	var notificationStatusUpdate, notificationConfirmedUpdate bool
	var notificationIdentityUpdate, notificationDelete, notificationTruncate bool
	var mockSelect, mockInsert, mockUpdate, mockDelete bool
	if err := pool.QueryRow(ctx, `
		SELECT current_user,
		       has_table_privilege(current_user, 'goose_db_version', 'INSERT'),
		       has_table_privilege(current_user, 'goose_db_version', 'UPDATE'),
		       has_table_privilege(current_user, 'goose_db_version', 'DELETE'),
		       has_table_privilege(current_user, 'refund_orders', 'SELECT'),
		       has_table_privilege(current_user, 'refund_orders', 'INSERT'),
		       has_column_privilege(current_user, 'refund_orders', 'result', 'UPDATE'),
		       has_column_privilege(current_user, 'refund_orders', 'confirmed_at', 'UPDATE'),
		       has_column_privilege(current_user, 'refund_orders', 'client_id', 'UPDATE'),
		       has_table_privilege(current_user, 'refund_orders', 'DELETE'),
		       has_table_privilege(current_user, 'refund_notifications', 'SELECT'),
		       has_table_privilege(current_user, 'refund_notifications', 'INSERT'),
		       has_column_privilege(current_user, 'refund_notifications', 'status', 'UPDATE'),
		       has_column_privilege(current_user, 'refund_notifications', 'confirmed_at', 'UPDATE'),
		       has_column_privilege(current_user, 'refund_notifications', 'client_id', 'UPDATE'),
		       has_table_privilege(current_user, 'refund_notifications', 'DELETE'),
		       has_table_privilege(current_user, 'refund_notifications', 'TRUNCATE'),
		       has_table_privilege(current_user, 'mock_refund_transactions', 'SELECT'),
		       has_table_privilege(current_user, 'mock_refund_transactions', 'INSERT'),
		       has_table_privilege(current_user, 'mock_refund_transactions', 'UPDATE'),
		       has_table_privilege(current_user, 'mock_refund_transactions', 'DELETE')
	`).Scan(
		&currentUser,
		&ledgerInsert, &ledgerUpdate, &ledgerDelete,
		&refundSelect, &refundInsert, &refundResultUpdate, &refundConfirmedUpdate,
		&refundOtherUpdate, &refundDelete,
		&notificationSelect, &notificationInsert,
		&notificationStatusUpdate, &notificationConfirmedUpdate,
		&notificationIdentityUpdate, &notificationDelete, &notificationTruncate,
		&mockSelect, &mockInsert, &mockUpdate, &mockDelete,
	); err != nil {
		t.Fatalf("refund migration: restricted privilege query failed (%s)", us1SQLState(err))
	}
	if currentUser != role {
		t.Fatalf("refund migration: runtime user = %q want restricted run role", currentUser)
	}
	if ledgerInsert || ledgerUpdate || ledgerDelete {
		t.Fatal("refund migration: restricted run role can change the goose ledger")
	}
	if !refundSelect || !refundInsert || !refundResultUpdate || !refundConfirmedUpdate {
		t.Fatal("refund migration: restricted run role lacks approved refund privileges")
	}
	if refundOtherUpdate || refundDelete {
		t.Fatal("refund migration: restricted run role has excess refund privileges")
	}
	if !notificationSelect || !notificationInsert ||
		!notificationStatusUpdate || !notificationConfirmedUpdate {
		t.Fatal("refund migration: restricted run role lacks approved notification privileges")
	}
	if notificationIdentityUpdate || notificationDelete || notificationTruncate {
		t.Fatal("refund migration: restricted run role has excess notification privileges")
	}
	if !mockSelect || !mockInsert || mockUpdate || mockDelete {
		t.Fatal("refund migration: restricted run role has non-append-only Mock refund privileges")
	}
}

func refundMigrationSeedPayment(t *testing.T, pool *pgxpool.Pool, client string, amount int64) string {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), us1RequestBudget)
	defer cancel()
	id := payment.NewUUIDv4()
	if _, err := pool.Exec(ctx, `
		INSERT INTO payment_orders
			(id, client_id, business_order_no, amount, currency, result, registered_at, confirmed_at)
		VALUES ($1, $2, $3, $4, 'CNY', 'SUCCEEDED', clock_timestamp(), clock_timestamp())
	`, id, client, us1UniqueBusinessOrderNo(t), amount); err != nil {
		t.Fatalf("refund migration: sample payment seed failed (%s)", us1SQLState(err))
	}
	return id
}

type refundMigrationPaymentFact struct {
	id, client, businessOrderNo, currency, result string
	amount                                        int64
	mockTransactionID                             *string
	registeredAt                                  time.Time
	confirmedAt                                   *time.Time
}

type refundMigrationPaymentSnapshot struct {
	total int
	facts map[string]refundMigrationPaymentFact
}

func refundMigrationReadPayment(t *testing.T, pool *pgxpool.Pool, id string) refundMigrationPaymentFact {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), us1RequestBudget)
	defer cancel()
	var fact refundMigrationPaymentFact
	if err := pool.QueryRow(ctx, `
		SELECT id::text, client_id, business_order_no, amount, currency, result,
		       mock_transaction_id::text, registered_at, confirmed_at
		FROM payment_orders WHERE id = $1
	`, id).Scan(
		&fact.id, &fact.client, &fact.businessOrderNo, &fact.amount,
		&fact.currency, &fact.result, &fact.mockTransactionID,
		&fact.registeredAt, &fact.confirmedAt,
	); err != nil {
		t.Fatalf("refund migration: sampled payment read failed (%s)", us1SQLState(err))
	}
	return fact
}

func refundMigrationSnapshotPayments(t *testing.T, pool *pgxpool.Pool, ids []string) refundMigrationPaymentSnapshot {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), us1RequestBudget)
	defer cancel()
	snapshot := refundMigrationPaymentSnapshot{
		facts: make(map[string]refundMigrationPaymentFact, len(ids)),
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM payment_orders`).Scan(&snapshot.total); err != nil {
		t.Fatalf("refund migration: sampled payment count failed (%s)", us1SQLState(err))
	}
	if snapshot.total != len(ids) {
		t.Fatalf("refund migration: sampled payment count = %d want %d", snapshot.total, len(ids))
	}
	for _, id := range ids {
		snapshot.facts[id] = refundMigrationReadPayment(t, pool, id)
	}
	return snapshot
}

func refundMigrationRequireSamePayments(t *testing.T, pool *pgxpool.Pool, want refundMigrationPaymentSnapshot) {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), us1RequestBudget)
	defer cancel()
	var total int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM payment_orders`).Scan(&total); err != nil {
		t.Fatalf("refund migration: payment count re-read failed (%s)", us1SQLState(err))
	}
	if total != want.total {
		t.Fatalf("refund migration: existing payment count changed: got %d want %d", total, want.total)
	}
	for id, expected := range want.facts {
		got := refundMigrationReadPayment(t, pool, id)
		if got.id != expected.id || got.client != expected.client ||
			got.businessOrderNo != expected.businessOrderNo || got.amount != expected.amount ||
			got.currency != expected.currency || got.result != expected.result ||
			!got.registeredAt.Equal(expected.registeredAt) {
			t.Fatalf("refund migration: existing payment %s changed: got %+v want %+v", id, got, expected)
		}
		switch {
		case got.mockTransactionID == nil && expected.mockTransactionID == nil:
		case got.mockTransactionID != nil && expected.mockTransactionID != nil &&
			*got.mockTransactionID == *expected.mockTransactionID:
		default:
			t.Fatalf("refund migration: existing payment %s Mock binding changed", id)
		}
		switch {
		case got.confirmedAt == nil && expected.confirmedAt == nil:
		case got.confirmedAt != nil && expected.confirmedAt != nil && got.confirmedAt.Equal(*expected.confirmedAt):
		default:
			t.Fatalf("refund migration: existing payment %s confirmation time changed", id)
		}
	}
}

func refundMigrationSeedRefund(t *testing.T, pool *pgxpool.Pool, client, paymentID, orderNo string, result *refund.Result) string {
	t.Helper()

	if result != nil && *result != refund.ResultSucceeded && *result != refund.ResultFailed {
		t.Fatal("refund migration: seeded refund result must be terminal or unknown")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*us1RequestBudget)
	defer cancel()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("refund migration: sample refund transaction failed (%s)", us1SQLState(err))
	}
	defer func() {
		rollbackCtx, rollbackCancel := context.WithTimeout(context.Background(), us1CleanupBudget)
		defer rollbackCancel()
		us2RequireRollback(t, tx.Rollback(rollbackCtx), "refund migration sample seed")
	}()

	var amount int64
	var currency string
	if err := tx.QueryRow(ctx, `
		SELECT amount, currency FROM payment_orders
		WHERE id = $1 AND client_id = $2 AND result = 'SUCCEEDED'
	`, paymentID, client).Scan(&amount, &currency); err != nil {
		t.Fatalf("refund migration: sample payment snapshot read failed (%s)", us1SQLState(err))
	}
	refundID := payment.NewUUIDv4()
	if _, err := tx.Exec(ctx, `
		INSERT INTO refund_orders
			(id, client_id, refund_order_no, payment_order_id, amount, currency, result, registered_at, confirmed_at)
		VALUES ($1, $2, $3, $4, $5, $6, 'UNKNOWN', clock_timestamp(), NULL)
	`, refundID, client, orderNo, paymentID, amount, currency); err != nil {
		t.Fatalf("refund migration: sample refund registration failed (%s)", us1SQLState(err))
	}
	if result != nil {
		if _, err := tx.Exec(ctx, `
			INSERT INTO mock_refund_transactions
				(refund_id, payment_order_id, amount, currency, result, decided_at)
			VALUES ($1, $2, $3, $4, $5, clock_timestamp())
		`, refundID, paymentID, amount, currency, string(*result)); err != nil {
			t.Fatalf("refund migration: sample Mock fact seed failed (%s)", us1SQLState(err))
		}
		if _, err := tx.Exec(ctx, `
			UPDATE refund_orders
			SET result = $2, confirmed_at = clock_timestamp()
			WHERE id = $1
		`, refundID, string(*result)); err != nil {
			t.Fatalf("refund migration: sample refund confirmation seed failed (%s)", us1SQLState(err))
		}
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("refund migration: sample refund seed commit failed (%s)", us1SQLState(err))
	}
	return refundID
}

// refundMigrationSeedUnknownWithMockSuccess seeds the exact interrupted state
// left when the Mock side persisted a SUCCEEDED decision but the refund row was
// not yet confirmed. The refund stays UNKNOWN; only VerifyRefund later supplies
// the existing fact. This is deliberately separate from the original UNKNOWN
// sample, whose no-Mock-fact assertion remains unchanged.
func refundMigrationSeedUnknownWithMockSuccess(
	t *testing.T, pool *pgxpool.Pool, client, paymentID, orderNo string,
) string {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), 2*us1RequestBudget)
	defer cancel()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("refund migration: interrupted refund transaction failed (%s)", us1SQLState(err))
	}
	defer func() {
		rollbackCtx, rollbackCancel := context.WithTimeout(context.Background(), us1CleanupBudget)
		defer rollbackCancel()
		us2RequireRollback(t, tx.Rollback(rollbackCtx), "refund migration interrupted sample seed")
	}()

	var amount int64
	var currency string
	if err := tx.QueryRow(ctx, `
		SELECT amount, currency FROM payment_orders
		WHERE id = $1 AND client_id = $2 AND result = 'SUCCEEDED'
	`, paymentID, client).Scan(&amount, &currency); err != nil {
		t.Fatalf("refund migration: interrupted sample payment snapshot read failed (%s)", us1SQLState(err))
	}
	refundID := payment.NewUUIDv4()
	if _, err := tx.Exec(ctx, `
		INSERT INTO refund_orders
			(id, client_id, refund_order_no, payment_order_id, amount, currency, result, registered_at, confirmed_at)
		VALUES ($1, $2, $3, $4, $5, $6, 'UNKNOWN', clock_timestamp(), NULL)
	`, refundID, client, orderNo, paymentID, amount, currency); err != nil {
		t.Fatalf("refund migration: interrupted refund registration failed (%s)", us1SQLState(err))
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO mock_refund_transactions
			(refund_id, payment_order_id, amount, currency, result, decided_at)
		VALUES ($1, $2, $3, $4, 'SUCCEEDED', clock_timestamp())
	`, refundID, paymentID, amount, currency); err != nil {
		t.Fatalf("refund migration: interrupted Mock success seed failed (%s)", us1SQLState(err))
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("refund migration: interrupted refund seed commit failed (%s)", us1SQLState(err))
	}
	return refundID
}

type refundMigrationRefundFact struct {
	id, client, paymentID, orderNo, currency, result string
	amount                                           int64
	registeredAt                                     time.Time
	confirmedAt                                      *time.Time
}

type refundMigrationMockFact struct {
	refundID, paymentID, currency, result string
	amount                                int64
	decidedAt                             time.Time
}

func refundMigrationReadRefund(t *testing.T, pool *pgxpool.Pool, id string) refundMigrationRefundFact {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), us1RequestBudget)
	defer cancel()
	var fact refundMigrationRefundFact
	if err := pool.QueryRow(ctx, `
		SELECT id::text, client_id, payment_order_id::text, refund_order_no, amount, currency,
		       result, registered_at, confirmed_at
		FROM refund_orders WHERE id = $1
	`, id).Scan(
		&fact.id, &fact.client, &fact.paymentID, &fact.orderNo, &fact.amount,
		&fact.currency, &fact.result, &fact.registeredAt, &fact.confirmedAt,
	); err != nil {
		t.Fatalf("refund migration: persisted refund read failed (%s)", us1SQLState(err))
	}
	return fact
}

func refundMigrationReadRefundByOrderNo(t *testing.T, pool *pgxpool.Pool, client, orderNo string) (refundMigrationRefundFact, bool) {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), us1RequestBudget)
	defer cancel()
	var fact refundMigrationRefundFact
	err := pool.QueryRow(ctx, `
		SELECT id::text, client_id, payment_order_id::text, refund_order_no, amount, currency,
		       result, registered_at, confirmed_at
		FROM refund_orders WHERE client_id = $1 AND refund_order_no = $2
	`, client, orderNo).Scan(
		&fact.id, &fact.client, &fact.paymentID, &fact.orderNo, &fact.amount,
		&fact.currency, &fact.result, &fact.registeredAt, &fact.confirmedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return refundMigrationRefundFact{}, false
	}
	if err != nil {
		t.Fatalf("refund migration: persisted refund binding read failed (%s)", us1SQLState(err))
	}
	return fact, true
}

func refundMigrationReadMock(t *testing.T, pool *pgxpool.Pool, refundID string) (refundMigrationMockFact, bool) {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), us1RequestBudget)
	defer cancel()
	var fact refundMigrationMockFact
	err := pool.QueryRow(ctx, `
		SELECT refund_id::text, payment_order_id::text, amount, currency, result, decided_at
		FROM mock_refund_transactions WHERE refund_id = $1
	`, refundID).Scan(
		&fact.refundID, &fact.paymentID, &fact.amount, &fact.currency,
		&fact.result, &fact.decidedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return refundMigrationMockFact{}, false
	}
	if err != nil {
		t.Fatalf("refund migration: persisted Mock fact read failed (%s)", us1SQLState(err))
	}
	return fact, true
}

func mustRefundMigrationMock(t *testing.T, pool *pgxpool.Pool, refundID string) refundMigrationMockFact {
	t.Helper()

	fact, ok := refundMigrationReadMock(t, pool, refundID)
	if !ok {
		t.Fatalf("refund migration: persisted Mock fact for %s is missing", refundID)
	}
	return fact
}

func refundMigrationRequireRefundFact(t *testing.T, got refundMigrationRefundFact, want refundMigrationRefundFact) {
	t.Helper()

	if got.id != want.id || got.client != want.client || got.paymentID != want.paymentID ||
		got.orderNo != want.orderNo || got.amount != want.amount ||
		got.currency != want.currency || got.result != want.result ||
		!got.registeredAt.Equal(want.registeredAt) {
		t.Fatalf("refund migration: refund fact changed: got %+v want %+v", got, want)
	}
	switch {
	case got.confirmedAt == nil && want.confirmedAt == nil:
	case got.confirmedAt != nil && want.confirmedAt != nil && got.confirmedAt.Equal(*want.confirmedAt):
	default:
		t.Fatal("refund migration: refund confirmation time changed")
	}
}

// refundMigrationRequireRefundRegistrationUnchanged compares only the
// immutable registration fields. It is used for the interrupted UNKNOWN sample
// after the new version legitimately changes its result to SUCCEEDED and fills
// confirmed_at through the ordinary query recovery path.
func refundMigrationRequireRefundRegistrationUnchanged(t *testing.T, got, want refundMigrationRefundFact) {
	t.Helper()

	if got.id != want.id || got.client != want.client || got.paymentID != want.paymentID ||
		got.orderNo != want.orderNo || got.amount != want.amount ||
		got.currency != want.currency || !got.registeredAt.Equal(want.registeredAt) {
		t.Fatalf("refund migration: refund registration changed: got %+v want %+v", got, want)
	}
}

func refundMigrationRequireMockFact(t *testing.T, got refundMigrationMockFact, want refundMigrationMockFact) {
	t.Helper()

	if got.refundID != want.refundID || got.paymentID != want.paymentID ||
		got.amount != want.amount || got.currency != want.currency ||
		got.result != want.result || !got.decidedAt.Equal(want.decidedAt) {
		t.Fatalf("refund migration: Mock fact changed: got %+v want %+v", got, want)
	}
}

// refundMigrationCounts is read from persisted rows, not from a store receipt.
// effects and mockSuccesses are intentionally the same SUCCEEDED Mock-fact
// count: a persisted successful Mock decision is the Mock-side effect. They
// remain separate fields for readability and must always be expected to match.
type refundMigrationCounts struct {
	registered, effects, mockFacts, mockSuccesses int
}

func refundMigrationCountFacts(t *testing.T, pool *pgxpool.Pool, paymentID string) refundMigrationCounts {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), us1RequestBudget)
	defer cancel()
	var counts refundMigrationCounts
	if err := pool.QueryRow(ctx, `
		SELECT
			(SELECT count(*) FROM refund_orders WHERE payment_order_id = $1),
			(SELECT count(*) FROM mock_refund_transactions WHERE payment_order_id = $1 AND result = 'SUCCEEDED'),
			(SELECT count(*) FROM mock_refund_transactions WHERE payment_order_id = $1),
			(SELECT count(*) FROM mock_refund_transactions WHERE payment_order_id = $1 AND result = 'SUCCEEDED')
	`, paymentID).Scan(&counts.registered, &counts.effects, &counts.mockFacts, &counts.mockSuccesses); err != nil {
		t.Fatalf("refund migration: persisted fact counts failed (%s)", us1SQLState(err))
	}
	return counts
}

// refundMigrationRequireDedupConstraints proves both refund layers still reject
// duplicate facts. Every probe runs in its own rolled-back transaction, so no
// sample row can escape into the recovered database.
func refundMigrationRequireDedupConstraints(t *testing.T, pool *pgxpool.Pool, client, succeededPaymentID, failedPaymentID, failedOrderNo string) {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), 2*us1RequestBudget)
	defer cancel()

	newProbe := func() pgx.Tx {
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatalf("refund migration: dedup probe transaction failed (%s)", us1SQLState(err))
		}
		return tx
	}
	rollback := func(tx pgx.Tx, label string) {
		rollbackCtx, rollbackCancel := context.WithTimeout(context.Background(), us1CleanupBudget)
		defer rollbackCancel()
		us2RequireRollback(t, tx.Rollback(rollbackCtx), label)
	}

	tx := newProbe()
	_, err := tx.Exec(ctx, `
		INSERT INTO refund_orders
			(id, client_id, refund_order_no, payment_order_id, amount, currency, result, registered_at, confirmed_at)
		SELECT $1, $2, $3, id, amount, currency, 'UNKNOWN', clock_timestamp(), NULL
		FROM payment_orders WHERE id = $4 AND client_id = $2 AND result = 'SUCCEEDED'
	`, payment.NewUUIDv4(), client, failedOrderNo, failedPaymentID)
	if us1SQLState(err) != "23505" {
		rollback(tx, "refund duplicate order no probe")
		t.Fatalf("refund migration: duplicate refund order number SQLSTATE = %s want 23505", us1SQLState(err))
	}
	rollback(tx, "refund duplicate order no probe")

	tx = newProbe()
	_, err = tx.Exec(ctx, `
		INSERT INTO refund_orders
			(id, client_id, refund_order_no, payment_order_id, amount, currency, result, registered_at, confirmed_at)
		SELECT $1, $2, $3, id, amount, currency, 'UNKNOWN', clock_timestamp(), NULL
		FROM payment_orders WHERE id = $4 AND client_id = $2 AND result = 'SUCCEEDED'
	`, payment.NewUUIDv4(), client, refundUniqueOrderNo(t, "R-MIG-DUP"), succeededPaymentID)
	if us1SQLState(err) != "23505" {
		rollback(tx, "refund duplicate active probe")
		t.Fatalf("refund migration: second active refund SQLSTATE = %s want 23505", us1SQLState(err))
	}
	rollback(tx, "refund duplicate active probe")

	tx = newProbe()
	probePayment := payment.NewUUIDv4()
	if _, err := tx.Exec(ctx, `
		INSERT INTO payment_orders
			(id, client_id, business_order_no, amount, currency, result, registered_at, confirmed_at)
		VALUES ($1, $2, $3, 100, 'CNY', 'SUCCEEDED', clock_timestamp(), clock_timestamp())
	`, probePayment, client, us1UniqueBusinessOrderNo(t)); err != nil {
		rollback(tx, "refund Mock uniqueness payment")
		t.Fatalf("refund migration: Mock uniqueness payment probe failed (%s)", us1SQLState(err))
	}
	firstRefund := payment.NewUUIDv4()
	if _, err := tx.Exec(ctx, `
		INSERT INTO refund_orders
			(id, client_id, refund_order_no, payment_order_id, amount, currency, result, registered_at, confirmed_at)
		VALUES ($1, $2, $3, $4, 100, 'CNY', 'UNKNOWN', clock_timestamp(), NULL)
	`, firstRefund, client, refundUniqueOrderNo(t, "R-MIG-MOCK-A"), probePayment); err != nil {
		rollback(tx, "refund Mock uniqueness first refund")
		t.Fatalf("refund migration: Mock uniqueness first refund probe failed (%s)", us1SQLState(err))
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO mock_refund_transactions
			(refund_id, payment_order_id, amount, currency, result, decided_at)
		VALUES ($1, $2, 100, 'CNY', 'FAILED', clock_timestamp())
	`, firstRefund, probePayment); err != nil {
		rollback(tx, "refund Mock uniqueness failed fact")
		t.Fatalf("refund migration: Mock uniqueness failed-fact probe failed (%s)", us1SQLState(err))
	}
	if _, err := tx.Exec(ctx, `
		UPDATE refund_orders SET result = 'FAILED', confirmed_at = clock_timestamp() WHERE id = $1
	`, firstRefund); err != nil {
		rollback(tx, "refund Mock uniqueness failed confirmation")
		t.Fatalf("refund migration: Mock uniqueness failed confirmation probe failed (%s)", us1SQLState(err))
	}
	secondRefund := payment.NewUUIDv4()
	if _, err := tx.Exec(ctx, `
		INSERT INTO refund_orders
			(id, client_id, refund_order_no, payment_order_id, amount, currency, result, registered_at, confirmed_at)
		VALUES ($1, $2, $3, $4, 100, 'CNY', 'UNKNOWN', clock_timestamp(), NULL)
	`, secondRefund, client, refundUniqueOrderNo(t, "R-MIG-MOCK-B"), probePayment); err != nil {
		rollback(tx, "refund Mock uniqueness second refund")
		t.Fatalf("refund migration: Mock uniqueness second refund probe failed (%s)", us1SQLState(err))
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO mock_refund_transactions
			(refund_id, payment_order_id, amount, currency, result, decided_at)
		VALUES ($1, $2, 100, 'CNY', 'SUCCEEDED', clock_timestamp())
	`, secondRefund, probePayment); err != nil {
		rollback(tx, "refund Mock uniqueness success fact")
		t.Fatalf("refund migration: Mock uniqueness success-fact probe failed (%s)", us1SQLState(err))
	}
	if _, err := tx.Exec(ctx, `
		UPDATE refund_orders SET result = 'SUCCEEDED', confirmed_at = clock_timestamp() WHERE id = $1
	`, secondRefund); err != nil {
		rollback(tx, "refund Mock uniqueness success confirmation")
		t.Fatalf("refund migration: Mock uniqueness success confirmation probe failed (%s)", us1SQLState(err))
	}
	_, err = tx.Exec(ctx, `
		INSERT INTO mock_refund_transactions
			(refund_id, payment_order_id, amount, currency, result, decided_at)
		VALUES ($1, $2, 100, 'CNY', 'SUCCEEDED', clock_timestamp())
	`, firstRefund, probePayment)
	if us1SQLState(err) != "23505" {
		rollback(tx, "refund Mock second success probe")
		t.Fatalf("refund migration: second successful Mock fact SQLSTATE = %s want 23505", us1SQLState(err))
	}
	rollback(tx, "refund Mock second success probe")
}

// refundMigrationStartupRefusal starts one real application binary against a
// database that does not satisfy its migration requirement. The process must
// exit non-zero without ever listening, and the parent must not have canceled
// or killed it. This is a refusal, not a willingness-to-serve probe.
func refundMigrationStartupRefusal(
	t *testing.T,
	artifacts *harness.Artifacts,
	binary, repoRoot, dsn, client, apiKey, socket, runID, epoch string,
	generation uint64,
) harness.Exit {
	t.Helper()

	addr := us1FreeLoopbackAddr(t)
	env := us2AppEnv(t, dsn, addr, client, apiKey, socket, runID, epoch, generation)
	process := us1StartApplication(t, artifacts, binary, repoRoot, generation, env, 2*time.Second, 60*time.Second)
	waitCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	exit, err := process.Wait(waitCtx)
	if err != nil && !errors.Is(err, harness.ErrProcess) {
		t.Fatalf("refund migration: refusal wait returned an unexpected error: %v", err)
	}
	if exit.Code != 1 {
		t.Fatalf("refund migration: startup refusal exit = %d want the application's controlled exit 1", exit.Code)
	}
	if exit.Canceled || exit.TimedOut || exit.Forced {
		t.Fatal("refund migration: startup refusal was not a natural process exit")
	}
	if !exit.Reaped || !exit.GroupGone || !exit.OutputComplete {
		t.Fatal("refund migration: startup refusal did not produce a complete terminal proof")
	}
	if conn, dialErr := net.DialTimeout("tcp", addr, 300*time.Millisecond); dialErr == nil {
		_ = conn.Close()
		t.Fatal("refund migration: refused candidate still accepted HTTP connections")
	}
	return exit
}

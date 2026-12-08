//go:build integration

package harness

// Refund-lane PostgreSQL fixtures. The launcher creates two run-owned
// databases in the same isolated container:
//
//   - the ordinary refund database is migrated through 00006 and is reached by
//     two Hub processes through a restricted login;
//   - the migration scenario database stays at 00004-1.4 and has its own
//     restricted login plus a management DSN used only by test maintenance.
//
// This file never starts containers, creates databases, or runs migrations. It
// validates the launcher-provided DSN target, run identity, restricted role,
// and granted privileges before a test derives a Hub runtime DSN from the
// returned pool config. A missing or mismatched value fails closed; there is no
// fallback to PAYMENT_HUB_TEST_DATABASE_URL or the management DSN.

import (
	"context"
	"errors"
	"net"
	"net/url"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"payment-hub/internal/payment"
)

const (
	refundDatabaseURLVariable = "PAYMENT_HUB_REFUND_TEST_DATABASE_URL"
	refundRoleVariable        = "PAYMENT_HUB_REFUND_TEST_ROLE"

	refundMigrationDatabaseURLVariable = "PAYMENT_HUB_REFUND_MIGRATION_TEST_DATABASE_URL"
	refundMigrationRuntimeURLVariable  = "PAYMENT_HUB_REFUND_MIGRATION_TEST_RUNTIME_DATABASE_URL"

	refundDatabasePrefix          = "payment_hub_refund_"
	refundMigrationDatabasePrefix = "payment_hub_refund_migration_"
	refundRolePrefix              = "payment_hub_refund_run_"

	refundPoolMaxConns = 4
)

var (
	errRefundRunID          = errors.New("refund test run id is invalid")
	errRefundDatabaseURL    = errors.New("refund database URL is required")
	errRefundRole           = errors.New("refund runtime role does not match the run")
	errRefundDatabaseTarget = errors.New("refund database URL must target the run database")
	errRefundRoleTarget     = errors.New("refund database URL must use the restricted run role")
	errRefundMigrationRole  = errors.New("migration management URL must not use the restricted run role")
)

const retirePendingRefundNotificationFixturesSQL = `UPDATE refund_notifications
	SET status = 'EXHAUSTED',
	    attempt_count = 3,
	    next_attempt_at = NULL,
	    current_attempt_number = 3,
	    current_attempt_registered_at = COALESCE(current_attempt_registered_at, created_at),
	    current_attempt_deadline = COALESCE(
	        current_attempt_deadline,
	        COALESCE(current_attempt_registered_at, created_at) + interval '3 seconds'
	    ),
	    current_attempt_finished_at = COALESCE(
	        current_attempt_deadline,
	        COALESCE(current_attempt_registered_at, created_at) + interval '3 seconds'
	    ),
	    current_attempt_confirmed = FALSE,
	    confirmed_at = NULL,
	    updated_at = GREATEST(
	        updated_at,
	        COALESCE(
	            current_attempt_deadline,
	            COALESCE(current_attempt_registered_at, created_at) + interval '3 seconds'
	        )
	    )
	WHERE client_id = ANY($1::text[])
	  AND status = 'PENDING'`

// RetirePendingRefundNotificationFixtures is test-fixture isolation only. It
// runs during cleanup on a harness-validated, isolated refund pool and turns
// still-PENDING notifications belonging to the supplied fixture client IDs into
// a synthetic EXHAUSTED terminal state. This keeps a later global
// RegisterNext call from claiming a previous root's fixture; it is never
// verification evidence for a real attempt sequence. Identity columns and
// already-terminal rows are left untouched, identity is not guessed, no row is
// deleted, and no failure category is invented (the existing last_failure is
// preserved). The cleanup is registered after the earlier pool-close cleanup,
// so its bounded work runs first.
func RetirePendingRefundNotificationFixtures(t testing.TB, pool *pgxpool.Pool, clientIDs ...string) {
	t.Helper()
	if pool == nil {
		t.Fatalf("refund notification fixture retirement requires a validated refund pool")
	}
	if len(clientIDs) == 0 {
		t.Fatalf("refund notification fixture retirement requires at least one client ID")
	}

	unique := make([]string, 0, len(clientIDs))
	seen := make(map[string]struct{}, len(clientIDs))
	for _, clientID := range clientIDs {
		if clientID == "" || payment.ValidateClientID(clientID) != nil {
			t.Fatalf("refund notification fixture retirement client ID is invalid")
		}
		if _, exists := seen[clientID]; exists {
			continue
		}
		seen[clientID] = struct{}{}
		unique = append(unique, clientID)
	}

	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), cleanupBudget)
		defer cancel()
		if _, err := pool.Exec(ctx, retirePendingRefundNotificationFixturesSQL, unique); err != nil {
			t.Errorf("refund notification fixture retirement failed (%s)", postgresErrorCategory(err))
		}
	})
}

// OpenRefundPostgresPool validates and opens the ordinary refund database with
// the launcher-provided restricted runtime role. Tests should derive the Hub
// PAYMENT_HUB_DATABASE_URL from pool.Config().ConnConfig, exactly like the
// existing committed-postgres helper; the management DSN is never returned.
func OpenRefundPostgresPool(t testing.TB) *pgxpool.Pool {
	t.Helper()

	config, expectedDatabase, expectedRole := openRefundPostgresConfig(t)
	pool := newRefundPostgresPool(t, config)
	verifyRefundPostgresPool(t, pool, expectedDatabase, func(ctx context.Context, conn *pgx.Conn) error {
		return verifyRefundRuntimeRole(ctx, conn, expectedRole)
	})
	return pool
}

// OpenRefundMigrationRuntimePostgresPool opens the migration scenario database
// with the restricted runtime login. The database starts at migrations 1-4;
// T034 may add the 00005 refund-table grants from its maintenance connection
// before it starts a Hub against this DSN. It never accepts the management DSN.
func OpenRefundMigrationRuntimePostgresPool(t testing.TB) *pgxpool.Pool {
	t.Helper()

	config, expectedDatabase, expectedRole := openRefundMigrationRuntimeConfig(t)
	pool := newRefundPostgresPool(t, config)
	verifyRefundPostgresPool(t, pool, expectedDatabase, func(ctx context.Context, conn *pgx.Conn) error {
		return verifyRefundMigrationRuntimeRole(ctx, conn, expectedRole)
	})
	return pool
}

// OpenRefundMigrationPostgresPool opens the management connection that owns the
// migration scenario database. It exists only for T034 test maintenance and
// must never be passed to a Hub process.
func OpenRefundMigrationPostgresPool(t testing.TB) *pgxpool.Pool {
	t.Helper()

	config := openRefundMigrationManagementConfig(t)
	pool := newRefundPostgresPool(t, config)
	verifyCtx, cancel := context.WithTimeout(context.Background(), verifyBudget)
	conn, err := pool.Acquire(verifyCtx)
	if err != nil {
		cancel()
		t.Fatalf("refund migration management connection failed (%s)", postgresErrorCategory(err))
	}
	check, err := verifyPostgres(conn.Conn(), verifyCtx, config.Database)
	var roleErr error
	if err == nil && check == "" {
		roleErr = verifyRefundMigrationManagementRole(verifyCtx, conn.Conn())
	}
	conn.Release()
	cancel()
	if err != nil {
		t.Fatalf("refund migration management verification failed: %s (%s)", check, postgresErrorCategory(err))
	}
	if check != "" {
		t.Fatalf("refund migration management verification failed: %s", check)
	}
	if roleErr != nil {
		t.Fatalf("refund migration management role verification failed: %v", roleErr)
	}
	return pool
}

func openRefundPostgresConfig(t testing.TB) (*pgx.ConnConfig, string, string) {
	t.Helper()

	dsn := os.Getenv(refundDatabaseURLVariable)
	if dsn == "" {
		t.Fatalf("refund test database configuration: %s is required", refundDatabaseURLVariable)
	}
	runID := os.Getenv(testRunIDVariable)
	declaredRole := os.Getenv(refundRoleVariable)
	config, expectedDatabase, expectedRole, err := validateRefundPostgresDSN(dsn, runID, declaredRole)
	if err != nil {
		t.Fatalf("refund test database configuration: %s", err)
	}
	return config, expectedDatabase, expectedRole
}

func openRefundMigrationRuntimeConfig(t testing.TB) (*pgx.ConnConfig, string, string) {
	t.Helper()

	dsn := os.Getenv(refundMigrationRuntimeURLVariable)
	if dsn == "" {
		t.Fatalf("refund migration runtime configuration: %s is required", refundMigrationRuntimeURLVariable)
	}
	runID := os.Getenv(testRunIDVariable)
	config, expectedDatabase, expectedRole, err := validateRefundMigrationRuntimeDSN(dsn, runID)
	if err != nil {
		t.Fatalf("refund migration runtime configuration: %s", err)
	}
	return config, expectedDatabase, expectedRole
}

func openRefundMigrationManagementConfig(t testing.TB) *pgx.ConnConfig {
	t.Helper()

	dsn := os.Getenv(refundMigrationDatabaseURLVariable)
	if dsn == "" {
		t.Fatalf("refund migration management configuration: %s is required", refundMigrationDatabaseURLVariable)
	}
	runID := os.Getenv(testRunIDVariable)
	config, _, err := validateRefundMigrationManagementDSN(dsn, runID)
	if err != nil {
		t.Fatalf("refund migration management configuration: %s", err)
	}
	return config
}

func validateRefundPostgresDSN(dsn, runID, declaredRole string) (*pgx.ConnConfig, string, string, error) {
	if !isLowerHex32(runID) {
		return nil, "", "", errRefundRunID
	}
	expectedDatabase := refundDatabasePrefix + runID
	expectedRole := refundRolePrefix + runID
	if declaredRole != expectedRole {
		return nil, "", "", errRefundRole
	}
	config, user, err := validatedPostgresConfig(dsn, expectedDatabase)
	if err != nil {
		return nil, "", "", err
	}
	if user != expectedRole {
		return nil, "", "", errRefundRoleTarget
	}
	return config, expectedDatabase, expectedRole, nil
}

func validateRefundMigrationRuntimeDSN(dsn, runID string) (*pgx.ConnConfig, string, string, error) {
	if !isLowerHex32(runID) {
		return nil, "", "", errRefundRunID
	}
	expectedDatabase := refundMigrationDatabasePrefix + runID
	expectedRole := refundRolePrefix + runID
	config, user, err := validatedPostgresConfig(dsn, expectedDatabase)
	if err != nil {
		return nil, "", "", err
	}
	if user != expectedRole {
		return nil, "", "", errRefundRoleTarget
	}
	return config, expectedDatabase, expectedRole, nil
}

func validateRefundMigrationManagementDSN(dsn, runID string) (*pgx.ConnConfig, string, error) {
	if !isLowerHex32(runID) {
		return nil, "", errRefundRunID
	}
	expectedDatabase := refundMigrationDatabasePrefix + runID
	config, user, err := validatedPostgresConfig(dsn, expectedDatabase)
	if err != nil {
		return nil, "", err
	}
	if user == refundRolePrefix+runID {
		return nil, "", errRefundMigrationRole
	}
	return config, expectedDatabase, nil
}

// validatedPostgresConfig parses a launcher-provided loopback DSN and rebuilds
// a minimal config. Query parameters cannot choose another target; the runtime
// settings match the committed pool helper so verifyPostgres can reuse its
// timezone, encoding, search path, and statement-timeout checks.
func validatedPostgresConfig(dsn, expectedDatabase string) (*pgx.ConnConfig, string, error) {
	if dsn == "" {
		return nil, "", errRefundDatabaseURL
	}
	parsed, err := url.Parse(dsn)
	if err != nil || (parsed.Scheme != "postgres" && parsed.Scheme != "postgresql") ||
		parsed.Opaque != "" || parsed.Fragment != "" {
		return nil, "", errors.New("database URL is invalid")
	}

	host := parsed.Hostname()
	switch {
	case host == "127.0.0.1" || host == "::1":
	case strings.EqualFold(host, "localhost"):
		host = "127.0.0.1"
	default:
		return nil, "", errors.New("database URL must use a loopback host")
	}
	portText := parsed.Port()
	if portText == "" {
		return nil, "", errors.New("database URL must include an explicit port")
	}
	port, err := strconv.ParseUint(portText, 10, 16)
	if err != nil || port == 0 {
		return nil, "", errors.New("database URL port is invalid")
	}
	if parsed.User == nil {
		return nil, "", errors.New("database URL must include explicit credentials")
	}
	user := parsed.User.Username()
	password, hasPassword := parsed.User.Password()
	if user == "" || !hasPassword || password == "" {
		return nil, "", errors.New("database URL must include explicit credentials")
	}
	if parsed.Path != "/"+expectedDatabase {
		return nil, "", errRefundDatabaseTarget
	}

	sanitized := url.URL{
		Scheme: "postgres",
		User:   url.UserPassword(user, password),
		Host:   net.JoinHostPort(host, portText),
		Path:   "/" + expectedDatabase,
	}
	config, err := pgx.ParseConfig(sanitized.String())
	if err != nil {
		return nil, "", errors.New("database URL is invalid")
	}

	config.Host = host
	config.Port = uint16(port)
	config.Database = expectedDatabase
	config.User = user
	config.Password = password
	config.TLSConfig = nil
	config.Fallbacks = nil
	config.ValidateConnect = nil
	config.ConnectTimeout = connectBudget
	config.RequireAuth = ""
	config.ChannelBinding = "prefer"
	config.SSLNegotiation = ""
	config.MinProtocolVersion = "3.0"
	config.MaxProtocolVersion = "3.0"
	config.RuntimeParams = map[string]string{
		"timezone":          "UTC",
		"search_path":       "public",
		"statement_timeout": "2000",
	}
	config.Tracer = nil
	return config, user, nil
}

func newRefundPostgresPool(t testing.TB, config *pgx.ConnConfig) *pgxpool.Pool {
	t.Helper()

	poolConfig, err := pgxpool.ParseConfig(config.ConnString())
	if err != nil {
		t.Fatalf("refund test database pool configuration failed")
	}
	poolConfig.ConnConfig = config
	poolConfig.MaxConns = refundPoolMaxConns
	poolConfig.MinConns = 0
	poolConfig.AfterConnect = func(_ context.Context, conn *pgx.Conn) error {
		return configureCommittedUTCTimestamps(conn)
	}

	connectCtx, cancelConnect := context.WithTimeout(context.Background(), connectBudget)
	pool, err := pgxpool.NewWithConfig(connectCtx, poolConfig)
	cancelConnect()
	if err != nil {
		t.Fatalf("refund test database pool creation failed (%s)", postgresErrorCategory(err))
	}
	t.Cleanup(func() { cleanupCommittedPostgresPool(t, pool) })
	return pool
}

func verifyRefundPostgresPool(
	t testing.TB,
	pool *pgxpool.Pool,
	expectedDatabase string,
	checkRole func(context.Context, *pgx.Conn) error,
) {
	t.Helper()

	verifyCtx, cancelVerify := context.WithTimeout(context.Background(), verifyBudget)
	conn, err := pool.Acquire(verifyCtx)
	if err != nil {
		cancelVerify()
		t.Fatalf("refund test database pool connection failed (%s)", postgresErrorCategory(err))
	}
	check, verifyErr := verifyPostgres(conn.Conn(), verifyCtx, expectedDatabase)
	var roleErr error
	if verifyErr == nil && check == "" {
		roleErr = checkRole(verifyCtx, conn.Conn())
	}
	conn.Release()
	cancelVerify()
	if verifyErr != nil {
		t.Fatalf("refund test database pool verification failed: %s (%s)", check, postgresErrorCategory(verifyErr))
	}
	if check != "" {
		t.Fatalf("refund test database pool verification failed: %s", check)
	}
	if roleErr != nil {
		t.Fatalf("refund test database role verification failed: %v", roleErr)
	}
}

func verifyRefundRuntimeRole(ctx context.Context, conn *pgx.Conn, expectedRole string) error {
	var currentUser, sessionUser, databaseOwner string
	var super, createDB, createRole, bypass, ownsObjects bool
	var paymentSelect, paymentInsert, paymentUpdate bool
	var notificationSelect, notificationInsert, notificationUpdate bool
	var mockSelect, mockInsert bool
	var handlingSelect, handlingInsert bool
	var gooseSelect bool
	var refundSelect, refundInsert bool
	var refundResultUpdate, refundConfirmedUpdate, refundOtherUpdate bool
	var refundDelete, refundTruncate bool
	var refundMockSelect, refundMockInsert bool
	var refundMockUpdate, refundMockDelete, refundMockTruncate bool

	err := conn.QueryRow(ctx, `
		SELECT current_user,
		       session_user,
		       pg_get_userbyid(d.datdba),
		       r.rolsuper,
		       r.rolcreatedb,
		       r.rolcreaterole,
		       r.rolbypassrls,
		       EXISTS (
		           SELECT 1 FROM pg_class c
		           JOIN pg_roles owner ON owner.oid = c.relowner
		           WHERE owner.rolname = current_user
		       ),
		       has_table_privilege(current_user, 'payment_orders', 'SELECT'),
		       has_table_privilege(current_user, 'payment_orders', 'INSERT'),
		       has_table_privilege(current_user, 'payment_orders', 'UPDATE'),
		       has_table_privilege(current_user, 'payment_notifications', 'SELECT'),
		       has_table_privilege(current_user, 'payment_notifications', 'INSERT'),
		       has_table_privilege(current_user, 'payment_notifications', 'UPDATE'),
		       has_table_privilege(current_user, 'mock_transactions', 'SELECT'),
		       has_table_privilege(current_user, 'mock_transactions', 'INSERT'),
		       has_table_privilege(current_user, 'result_handling_records', 'SELECT'),
		       has_table_privilege(current_user, 'result_handling_records', 'INSERT'),
		       has_table_privilege(current_user, 'goose_db_version', 'SELECT'),
		       has_table_privilege(current_user, 'refund_orders', 'SELECT'),
		       has_table_privilege(current_user, 'refund_orders', 'INSERT'),
		       has_column_privilege(current_user, 'refund_orders', 'result', 'UPDATE'),
		       has_column_privilege(current_user, 'refund_orders', 'confirmed_at', 'UPDATE'),
		       has_column_privilege(current_user, 'refund_orders', 'client_id', 'UPDATE'),
		       has_table_privilege(current_user, 'refund_orders', 'DELETE'),
		       has_table_privilege(current_user, 'refund_orders', 'TRUNCATE'),
		       has_table_privilege(current_user, 'mock_refund_transactions', 'SELECT'),
		       has_table_privilege(current_user, 'mock_refund_transactions', 'INSERT'),
		       has_table_privilege(current_user, 'mock_refund_transactions', 'UPDATE'),
		       has_table_privilege(current_user, 'mock_refund_transactions', 'DELETE'),
		       has_table_privilege(current_user, 'mock_refund_transactions', 'TRUNCATE')
		FROM pg_roles r, pg_database d
		WHERE r.rolname = current_user AND d.datname = current_database()
	`).Scan(
		&currentUser, &sessionUser, &databaseOwner,
		&super, &createDB, &createRole, &bypass, &ownsObjects,
		&paymentSelect, &paymentInsert, &paymentUpdate,
		&notificationSelect, &notificationInsert, &notificationUpdate,
		&mockSelect, &mockInsert,
		&handlingSelect, &handlingInsert,
		&gooseSelect,
		&refundSelect, &refundInsert,
		&refundResultUpdate, &refundConfirmedUpdate, &refundOtherUpdate,
		&refundDelete, &refundTruncate,
		&refundMockSelect, &refundMockInsert,
		&refundMockUpdate, &refundMockDelete, &refundMockTruncate,
	)
	if err != nil {
		return errors.New("query")
	}
	switch {
	case currentUser != expectedRole || sessionUser != expectedRole:
		return errors.New("role identity")
	case databaseOwner == expectedRole:
		return errors.New("database owner")
	case super || createDB || createRole || bypass:
		return errors.New("role attributes")
	case ownsObjects:
		return errors.New("object owner")
	case !paymentSelect || !paymentInsert || !paymentUpdate:
		return errors.New("payment privileges")
	case !notificationSelect || !notificationInsert || !notificationUpdate:
		return errors.New("notification privileges")
	case !mockSelect || !mockInsert:
		return errors.New("mock privileges")
	case !handlingSelect || !handlingInsert:
		return errors.New("handling privileges")
	case !gooseSelect:
		return errors.New("migration privileges")
	case !refundSelect || !refundInsert:
		return errors.New("refund privileges")
	case !refundResultUpdate || !refundConfirmedUpdate:
		return errors.New("refund terminal column privileges")
	case refundOtherUpdate || refundDelete || refundTruncate:
		return errors.New("excess refund privileges")
	case !refundMockSelect || !refundMockInsert:
		return errors.New("mock refund privileges")
	case refundMockUpdate || refundMockDelete || refundMockTruncate:
		return errors.New("excess mock refund privileges")
	}
	return nil
}

func verifyRefundMigrationRuntimeRole(ctx context.Context, conn *pgx.Conn, expectedRole string) error {
	var currentUser, sessionUser, databaseOwner string
	var super, createDB, createRole, bypass, ownsObjects bool
	var paymentSelect, paymentInsert, paymentUpdate bool
	var notificationSelect, notificationInsert, notificationUpdate bool
	var mockSelect, mockInsert bool
	var handlingSelect, handlingInsert bool
	var gooseSelect bool

	err := conn.QueryRow(ctx, `
		SELECT current_user,
		       session_user,
		       pg_get_userbyid(d.datdba),
		       r.rolsuper,
		       r.rolcreatedb,
		       r.rolcreaterole,
		       r.rolbypassrls,
		       EXISTS (
		           SELECT 1 FROM pg_class c
		           JOIN pg_roles owner ON owner.oid = c.relowner
		           WHERE owner.rolname = current_user
		       ),
		       has_table_privilege(current_user, 'payment_orders', 'SELECT'),
		       has_table_privilege(current_user, 'payment_orders', 'INSERT'),
		       has_table_privilege(current_user, 'payment_orders', 'UPDATE'),
		       has_table_privilege(current_user, 'payment_notifications', 'SELECT'),
		       has_table_privilege(current_user, 'payment_notifications', 'INSERT'),
		       has_table_privilege(current_user, 'payment_notifications', 'UPDATE'),
		       has_table_privilege(current_user, 'mock_transactions', 'SELECT'),
		       has_table_privilege(current_user, 'mock_transactions', 'INSERT'),
		       has_table_privilege(current_user, 'result_handling_records', 'SELECT'),
		       has_table_privilege(current_user, 'result_handling_records', 'INSERT'),
		       has_table_privilege(current_user, 'goose_db_version', 'SELECT')
		FROM pg_roles r, pg_database d
		WHERE r.rolname = current_user AND d.datname = current_database()
	`).Scan(
		&currentUser, &sessionUser, &databaseOwner,
		&super, &createDB, &createRole, &bypass, &ownsObjects,
		&paymentSelect, &paymentInsert, &paymentUpdate,
		&notificationSelect, &notificationInsert, &notificationUpdate,
		&mockSelect, &mockInsert,
		&handlingSelect, &handlingInsert,
		&gooseSelect,
	)
	if err != nil {
		return errors.New("query")
	}
	switch {
	case currentUser != expectedRole || sessionUser != expectedRole:
		return errors.New("role identity")
	case databaseOwner == expectedRole:
		return errors.New("database owner")
	case super || createDB || createRole || bypass:
		return errors.New("role attributes")
	case ownsObjects:
		return errors.New("object owner")
	case !paymentSelect || !paymentInsert || !paymentUpdate:
		return errors.New("payment privileges")
	case !notificationSelect || !notificationInsert || !notificationUpdate:
		return errors.New("notification privileges")
	case !mockSelect || !mockInsert:
		return errors.New("mock privileges")
	case !handlingSelect || !handlingInsert:
		return errors.New("handling privileges")
	case !gooseSelect:
		return errors.New("migration privileges")
	}
	return nil
}

func verifyRefundMigrationManagementRole(ctx context.Context, conn *pgx.Conn) error {
	var currentUser string
	var super bool
	err := conn.QueryRow(ctx, `
		SELECT current_user, r.rolsuper
		FROM pg_roles r
		WHERE r.rolname = current_user
	`).Scan(&currentUser, &super)
	if err != nil {
		return errors.New("query")
	}
	if currentUser == "" || !super {
		return errors.New("management role")
	}
	return nil
}

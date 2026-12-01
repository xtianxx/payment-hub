package app

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"payment-hub/internal/metrics"
)

const dbMetricsTestDatabaseURL = "postgres://metrics:metrics@127.0.0.1:1/metrics?sslmode=disable"

func TestOpenRuntimeDatabaseInstallsTracerOnlyWhenDiagnosticsMarked(t *testing.T) {
	disabled, err := openRuntimeDatabase(context.Background(), dbMetricsTestDatabaseURL)
	if err != nil {
		t.Fatalf("open diagnostics-disabled database: %v", err)
	}
	disabledDatabase, ok := disabled.(*pgxpoolRuntimeDatabase)
	if !ok {
		t.Fatalf("database type = %T, want *pgxpoolRuntimeDatabase", disabled)
	}
	if disabledDatabase.DatabaseMetrics() != nil {
		t.Fatal("diagnostics-disabled runtime created database metrics")
	}
	if disabledDatabase.pool.Config().ConnConfig.Tracer != nil {
		t.Fatal("diagnostics-disabled runtime installed a pool tracer")
	}
	disabled.Close()

	enabled, err := openRuntimeDatabase(
		withDatabaseInstrumentation(context.Background()),
		dbMetricsTestDatabaseURL,
	)
	if err != nil {
		t.Fatalf("open diagnostics-enabled database: %v", err)
	}
	enabledDatabase, ok := enabled.(*pgxpoolRuntimeDatabase)
	if !ok {
		t.Fatalf("database type = %T, want *pgxpoolRuntimeDatabase", enabled)
	}
	defer enabled.Close()
	if enabledDatabase.DatabaseMetrics() == nil {
		t.Fatal("diagnostics-enabled runtime did not create database metrics")
	}
	tracer, ok := enabledDatabase.pool.Config().ConnConfig.Tracer.(*metrics.DBMetrics)
	if !ok || tracer != enabledDatabase.DatabaseMetrics() {
		t.Fatalf("pool tracer = %T, want the same DBMetrics", enabledDatabase.pool.Config().ConnConfig.Tracer)
	}
	if enabledDatabase.BusinessPoolStats() == nil {
		t.Fatal("diagnostics-enabled runtime did not keep the single business pool")
	}
}

func TestMetricsRuntimeDoesNotRegisterTimingHistogramsWithoutDiagnostics(t *testing.T) {
	opened, err := openRuntimeDatabase(context.Background(), dbMetricsTestDatabaseURL)
	if err != nil {
		t.Fatalf("open diagnostics-disabled database: %v", err)
	}
	defer opened.Close()
	database, ok := opened.(*pgxpoolRuntimeDatabase)
	if !ok {
		t.Fatalf("database type = %T, want *pgxpoolRuntimeDatabase", opened)
	}
	runtime, err := realRuntimeDeps().newMetricsRuntime(context.Background(), database)
	if err != nil {
		t.Fatalf("new metrics runtime: %v", err)
	}
	families, err := runtime.Registry.Gather()
	if err != nil {
		t.Fatalf("gather registry: %v", err)
	}
	unexpected := map[string]bool{
		"payment_hub_db_pool_acquire_duration_seconds": true,
		"payment_hub_db_pool_hold_duration_seconds":    true,
		"payment_hub_db_transaction_duration_seconds":  true,
		"payment_hub_db_commit_duration_seconds":       true,
	}
	for _, family := range families {
		if unexpected[family.GetName()] {
			t.Fatalf("normal metrics runtime registered diagnostics histogram %s", family.GetName())
		}
	}
}

type dbMetricsRuntimeDB struct {
	stats     metrics.PoolStats
	dbMetrics *metrics.DBMetrics
}

func (*dbMetricsRuntimeDB) Ping(context.Context) error            { return nil }
func (*dbMetricsRuntimeDB) CheckMigrations(context.Context) error { return nil }
func (*dbMetricsRuntimeDB) Close()                                {}
func (db *dbMetricsRuntimeDB) BusinessPoolStats() metrics.PoolStats {
	return db.stats
}
func (db *dbMetricsRuntimeDB) DatabaseMetrics() *metrics.DBMetrics {
	return db.dbMetrics
}

func TestMetricsRuntimeRegistersDatabaseMetricsProvider(t *testing.T) {
	dbMetrics := metrics.NewDBMetrics()
	db := &dbMetricsRuntimeDB{
		stats:     metricsPoolStats{maxConns: 3},
		dbMetrics: dbMetrics,
	}
	runtime, err := realRuntimeDeps().newMetricsRuntime(context.Background(), db)
	if err != nil {
		t.Fatalf("new metrics runtime: %v", err)
	}

	ctx := dbMetrics.TraceAcquireStart(context.Background(), nil, pgxpool.TraceAcquireStartData{})
	dbMetrics.TraceAcquireEnd(ctx, nil, pgxpool.TraceAcquireEndData{Err: context.Canceled})

	families, err := runtime.Registry.Gather()
	if err != nil {
		t.Fatalf("gather registry: %v", err)
	}
	found := map[string]bool{}
	for _, family := range families {
		found[family.GetName()] = true
	}
	for _, name := range []string{
		"payment_hub_db_pool_acquire_duration_seconds",
		"payment_hub_db_pool_hold_duration_seconds",
	} {
		if !found[name] {
			t.Fatalf("metrics runtime did not register %s", name)
		}
	}
}

func TestMetricsRuntimeSkipsNilDatabaseMetrics(t *testing.T) {
	db := &dbMetricsRuntimeDB{stats: metricsPoolStats{maxConns: 2}}
	runtime, err := realRuntimeDeps().newMetricsRuntime(context.Background(), db)
	if err != nil {
		t.Fatalf("new metrics runtime: %v", err)
	}
	families, err := runtime.Registry.Gather()
	if err != nil {
		t.Fatalf("gather registry: %v", err)
	}
	unexpected := map[string]bool{
		"payment_hub_db_pool_acquire_duration_seconds": true,
		"payment_hub_db_pool_hold_duration_seconds":    true,
		"payment_hub_db_transaction_duration_seconds":  true,
		"payment_hub_db_commit_duration_seconds":       true,
	}
	for _, family := range families {
		if unexpected[family.GetName()] {
			t.Fatalf("nil database metrics registered unexpected family %s", family.GetName())
		}
	}
}

package app

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
)

const dbTimingTestInvalidCanary = "FAKE_DB_TIMING_DIAGNOSTICS_CANARY"

func TestResolveDBTimingDiagnostics(t *testing.T) {
	tests := []struct {
		name    string
		values  map[string]string
		want    bool
		wantErr bool
	}{
		{name: "absent is off", values: map[string]string{}},
		{name: "empty is off", values: map[string]string{dbTimingDiagnosticsEnvName: ""}},
		{name: "zero is off", values: map[string]string{dbTimingDiagnosticsEnvName: "0"}},
		{name: "one is on", values: map[string]string{dbTimingDiagnosticsEnvName: "1"}, want: true},
		{name: "true is invalid", values: map[string]string{dbTimingDiagnosticsEnvName: "true"}, wantErr: true},
		{name: "two is invalid", values: map[string]string{dbTimingDiagnosticsEnvName: "2"}, wantErr: true},
		{name: "padded one is invalid", values: map[string]string{dbTimingDiagnosticsEnvName: " 1"}, wantErr: true},
		{name: "trailing space is invalid", values: map[string]string{dbTimingDiagnosticsEnvName: "1 "}, wantErr: true},
		{name: "zero padded is invalid", values: map[string]string{dbTimingDiagnosticsEnvName: "00"}, wantErr: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			enabled, err := resolveDBTimingDiagnostics(lifecycleTestLookup(test.values))
			if test.wantErr {
				if !errors.Is(err, ErrRuntimeConfig) {
					t.Fatalf("err = %v, want ErrRuntimeConfig", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if enabled != test.want {
				t.Fatalf("enabled = %v, want %v", enabled, test.want)
			}
		})
	}
}

func TestResolveDBTimingDiagnosticsInvalidValueDoesNotEchoInput(t *testing.T) {
	_, err := resolveDBTimingDiagnostics(lifecycleTestLookup(map[string]string{
		dbTimingDiagnosticsEnvName: dbTimingTestInvalidCanary,
	}))
	if !errors.Is(err, ErrRuntimeConfig) {
		t.Fatalf("err = %v, want ErrRuntimeConfig", err)
	}
	if strings.Contains(err.Error(), dbTimingTestInvalidCanary) {
		t.Fatal("invalid diagnostics value was echoed in the configuration error")
	}
}

func TestResolveDBTimingDiagnosticsNilLookup(t *testing.T) {
	if _, err := resolveDBTimingDiagnostics(nil); !errors.Is(err, ErrRuntimeConfig) {
		t.Fatalf("err = %v, want ErrRuntimeConfig", err)
	}
}

func TestRunWithDefaultDoesNotInstrumentDatabase(t *testing.T) {
	lifecycleTestClearPGEnv(t)
	values := lifecycleTestBaseValues()
	opened := false
	instrumented := true
	deps := dbTimingTestDeps(&opened)
	deps.openDatabase = func(ctx context.Context, _ string) (runtimeDatabase, error) {
		opened = true
		instrumented = databaseInstrumentationEnabled(ctx)
		return nil, errors.New("synthetic database open failure")
	}

	err := runWith(context.Background(), lifecycleTestLookup(values), io.Discard, deps, lifecycleTestLimits())
	if !errors.Is(err, ErrStartup) {
		t.Fatalf("err = %v, want ErrStartup", err)
	}
	if !opened {
		t.Fatal("database open was not attempted")
	}
	if instrumented {
		t.Fatal("default runtime installed database timing instrumentation")
	}
	dbTimingAssertNoLeak(t, err, lifecycleTestAPIKey, "fake-password", lifecycleTestDatabase)
}

func TestRunWithDBTimingDiagnosticsRequiresMetricsAddr(t *testing.T) {
	tests := []struct {
		name   string
		values map[string]string
	}{
		{name: "metrics addr unset", values: map[string]string{}},
		{name: "metrics addr empty", values: map[string]string{metricsAddrEnvName: ""}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			lifecycleTestClearPGEnv(t)
			values := lifecycleTestBaseValues()
			for name, value := range test.values {
				values[name] = value
			}
			values[dbTimingDiagnosticsEnvName] = "1"
			opened := false
			deps := dbTimingTestDeps(&opened)

			err := runWith(context.Background(), lifecycleTestLookup(values), io.Discard, deps, lifecycleTestLimits())
			if !errors.Is(err, ErrRuntimeConfig) {
				t.Fatalf("err = %v, want ErrRuntimeConfig", err)
			}
			if opened {
				t.Fatal("database was opened before diagnostics/metrics configuration validation")
			}
			for _, want := range []string{dbTimingDiagnosticsEnvName, metricsAddrEnvName} {
				if !strings.Contains(err.Error(), want) {
					t.Fatalf("configuration error %q does not mention %s", err, want)
				}
			}
			dbTimingAssertNoLeak(t, err, lifecycleTestAPIKey, "fake-password", lifecycleTestDatabase)
		})
	}
}

func TestRunWithInvalidDBTimingDiagnosticsFailsBeforeDatabase(t *testing.T) {
	for _, value := range []string{"true", "2", " 1", "1 ", "00", "-1", dbTimingTestInvalidCanary} {
		t.Run(value, func(t *testing.T) {
			lifecycleTestClearPGEnv(t)
			values := lifecycleTestBaseValues()
			values[dbTimingDiagnosticsEnvName] = value
			opened := false
			deps := dbTimingTestDeps(&opened)

			err := runWith(context.Background(), lifecycleTestLookup(values), io.Discard, deps, lifecycleTestLimits())
			if !errors.Is(err, ErrRuntimeConfig) {
				t.Fatalf("err = %v, want ErrRuntimeConfig", err)
			}
			if opened {
				t.Fatal("database was opened before diagnostics validation")
			}
			if strings.Contains(err.Error(), dbTimingTestInvalidCanary) {
				t.Fatal("invalid diagnostics value was echoed in the configuration error")
			}
			dbTimingAssertNoLeak(t, err, lifecycleTestAPIKey, "fake-password", lifecycleTestDatabase)
		})
	}
}

func dbTimingTestDeps(opened *bool) runtimeDeps {
	return runtimeDeps{
		openDatabase: func(context.Context, string) (runtimeDatabase, error) {
			if opened != nil {
				*opened = true
			}
			return nil, errors.New("synthetic database open failure")
		},
		listen: func(context.Context, string) (net.Listener, error) {
			return nil, errors.New("listen must not be called")
		},
		newServer: func(*http.Server) runtimeServer {
			return nil
		},
	}
}

func dbTimingAssertNoLeak(t *testing.T, err error, forbidden ...string) {
	t.Helper()
	if err == nil {
		return
	}
	for _, value := range forbidden {
		if value == "" {
			continue
		}
		if strings.Contains(err.Error(), value) {
			t.Fatalf("configuration error leaked a credential or database URL")
		}
	}
}

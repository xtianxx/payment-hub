//go:build integration

package harness

import (
	"net/url"
	"strings"
	"testing"
)

const (
	refundTestRunID  = "0123456789abcdef0123456789abcdef"
	refundTestRole   = refundRolePrefix + refundTestRunID
	refundTestDBName = refundDatabasePrefix + refundTestRunID
)

func refundTestDSN(t *testing.T, user, password, host, port, database string) string {
	t.Helper()
	values := url.Values{}
	values.Set("sslmode", "disable")
	value := url.URL{
		Scheme:   "postgresql",
		User:     url.UserPassword(user, password),
		Host:     host + ":" + port,
		Path:     "/" + database,
		RawQuery: values.Encode(),
	}
	return value.String()
}

func TestRefundPostgresDSNValidation(t *testing.T) {
	valid := refundTestDSN(
		t,
		refundTestRole,
		"not-a-real-password",
		"127.0.0.1",
		"5432",
		refundTestDBName,
	)

	config, database, role, err := validateRefundPostgresDSN(
		valid, refundTestRunID, refundTestRole,
	)
	if err != nil {
		t.Fatalf("valid refund DSN was rejected: %v", err)
	}
	if database != refundTestDBName || role != refundTestRole {
		t.Fatal("valid refund DSN identity mismatch")
	}
	if config == nil || config.Database != refundTestDBName ||
		config.User != refundTestRole || config.Password != "not-a-real-password" {
		t.Fatal("valid refund DSN config mismatch")
	}
	if config.RuntimeParams["timezone"] != "UTC" ||
		config.RuntimeParams["search_path"] != "public" ||
		config.RuntimeParams["statement_timeout"] != "2000" {
		t.Fatal("valid refund DSN runtime settings mismatch")
	}

	cases := []struct {
		name string
		dsn  string
		run  string
		role string
	}{
		{
			name: "missing url",
			dsn:  "",
			run:  refundTestRunID,
			role: refundTestRole,
		},
		{
			name: "missing run id",
			dsn:  valid,
			run:  "",
			role: refundTestRole,
		},
		{
			name: "wrong declared role",
			dsn:  valid,
			run:  refundTestRunID,
			role: refundRolePrefix + strings.Repeat("f", 32),
		},
		{
			name: "wrong dsn role",
			dsn: refundTestDSN(
				t,
				"payment_hub_test_user",
				"not-a-real-password",
				"127.0.0.1",
				"5432",
				refundTestDBName,
			),
			run:  refundTestRunID,
			role: refundTestRole,
		},
		{
			name: "wrong database",
			dsn: refundTestDSN(
				t,
				refundTestRole,
				"not-a-real-password",
				"127.0.0.1",
				"5432",
				refundDatabasePrefix+strings.Repeat("f", 32),
			),
			run:  refundTestRunID,
			role: refundTestRole,
		},
		{
			name: "remote host",
			dsn: refundTestDSN(
				t,
				refundTestRole,
				"not-a-real-password",
				"10.0.0.1",
				"5432",
				refundTestDBName,
			),
			run:  refundTestRunID,
			role: refundTestRole,
		},
		{
			name: "missing password",
			dsn: refundTestDSN(
				t,
				refundTestRole,
				"",
				"127.0.0.1",
				"5432",
				refundTestDBName,
			),
			run:  refundTestRunID,
			role: refundTestRole,
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			_, _, _, err := validateRefundPostgresDSN(
				testCase.dsn, testCase.run, testCase.role,
			)
			if err == nil {
				t.Fatal("invalid refund DSN was accepted")
			}
			message := err.Error()
			for _, forbidden := range []string{
				"not-a-real-password",
				"postgresql://",
				"postgres://",
			} {
				if strings.Contains(message, forbidden) {
					t.Fatal("refund DSN error leaked connection material")
				}
			}
		})
	}
}

func TestRefundMigrationDSNValidation(t *testing.T) {
	database := refundMigrationDatabasePrefix + refundTestRunID
	runtimeDSN := refundTestDSN(
		t,
		refundTestRole,
		"not-a-real-password",
		"127.0.0.1",
		"5432",
		database,
	)
	config, expectedDatabase, role, err := validateRefundMigrationRuntimeDSN(
		runtimeDSN, refundTestRunID,
	)
	if err != nil {
		t.Fatalf("valid migration runtime DSN was rejected: %v", err)
	}
	if config == nil || config.Database != database ||
		config.User != refundTestRole ||
		expectedDatabase != database || role != refundTestRole {
		t.Fatal("valid migration runtime DSN identity mismatch")
	}

	managementDSN := refundTestDSN(
		t,
		"payment_hub_test_user",
		"not-a-real-password",
		"127.0.0.1",
		"5432",
		database,
	)
	config, expectedDatabase, err = validateRefundMigrationManagementDSN(
		managementDSN, refundTestRunID,
	)
	if err != nil {
		t.Fatalf("valid migration management DSN was rejected: %v", err)
	}
	if config == nil || config.User != "payment_hub_test_user" ||
		expectedDatabase != database {
		t.Fatal("valid migration management DSN identity mismatch")
	}

	if _, _, err := validateRefundMigrationManagementDSN(
		runtimeDSN, refundTestRunID,
	); err == nil {
		t.Fatal("restricted role was accepted as migration management")
	}

	if _, _, _, err := validateRefundMigrationRuntimeDSN(
		managementDSN, refundTestRunID,
	); err == nil {
		t.Fatal("management role was accepted as migration runtime")
	}
}

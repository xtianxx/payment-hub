package app

import (
	"fmt"
	"net"
	"strconv"
)

const (
	metricsAddrEnvName         = "PAYMENT_HUB_METRICS_ADDR"
	dbTimingDiagnosticsEnvName = "PAYMENT_HUB_DB_TIMING_DIAGNOSTICS"
)

// resolveDBTimingDiagnostics reads the explicit database timing diagnostics
// switch. Unset, empty and "0" keep the new tracer and histograms off; "1"
// enables them for a diagnostic run. Any other value is an invalid runtime
// configuration. Enabling diagnostics still requires an explicitly configured
// metrics listener, checked by the caller; this function never opens one.
func resolveDBTimingDiagnostics(lookup func(string) (string, bool)) (bool, error) {
	if lookup == nil {
		return false, ErrRuntimeConfig
	}
	value, ok := lookup(dbTimingDiagnosticsEnvName)
	if !ok || value == "" || value == "0" {
		return false, nil
	}
	if value == "1" {
		return true, nil
	}
	return false, fmt.Errorf("%w: %s must be 0 or 1", ErrRuntimeConfig, dbTimingDiagnosticsEnvName)
}

// resolveMetricsAddr reads the optional metrics listener address. Missing or
// empty means disabled. Any non-empty value must be a literal loopback IP and
// an explicit non-zero port; hostnames and wildcard addresses are rejected.
func resolveMetricsAddr(lookup func(string) (string, bool)) (string, bool, error) {
	if lookup == nil {
		return "", false, ErrRuntimeConfig
	}
	value, ok := lookup(metricsAddrEnvName)
	if !ok || value == "" {
		return "", false, nil
	}
	if !validMetricsAddr(value) {
		return "", false, ErrRuntimeConfig
	}
	return value, true, nil
}

func validMetricsAddr(address string) bool {
	host, port, err := net.SplitHostPort(address)
	if err != nil || host == "" || port == "" {
		return false
	}
	ip := net.ParseIP(host)
	if ip == nil || !ip.IsLoopback() {
		return false
	}
	parsed, err := strconv.ParseUint(port, 10, 16)
	return err == nil && parsed > 0
}

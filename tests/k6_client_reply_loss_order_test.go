//go:build integration && k6correctness

package tests

import "testing"

func TestK6ClientReplyLossK6OrderMillisecondBoundary(t *testing.T) {
	submit := k6RecoveryRecord{StartedAtMS: 1796012926826, FinishedAtMS: 1796012926847}
	retry := k6RecoveryRecord{StartedAtMS: 1796012926847, FinishedAtMS: 1796012926854}
	query := k6RecoveryRecord{StartedAtMS: 1796012926854, FinishedAtMS: 1796012926856}
	if err := k6ClientReplyLossK6OrderError(submit, retry, query); err != nil {
		t.Fatalf("same-millisecond k6 order was rejected: %v", err)
	}

	earlyRetry := retry
	earlyRetry.StartedAtMS = submit.FinishedAtMS - 1
	if err := k6ClientReplyLossK6OrderError(submit, earlyRetry, query); err == nil {
		t.Fatal("k6 order accepted retry start before submit finish")
	}
	earlyQuery := query
	earlyQuery.StartedAtMS = retry.FinishedAtMS - 1
	if err := k6ClientReplyLossK6OrderError(submit, retry, earlyQuery); err == nil {
		t.Fatal("k6 order accepted query start before retry finish")
	}
	invalid := submit
	invalid.FinishedAtMS = invalid.StartedAtMS - 1
	if err := k6ClientReplyLossK6OrderError(invalid, retry, query); err == nil {
		t.Fatal("k6 order accepted invalid millisecond timestamps")
	}
}

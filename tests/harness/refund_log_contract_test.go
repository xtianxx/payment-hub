package harness

import (
	"encoding/json"
	"testing"
)

const (
	refundLogContractTime      = "2026-12-03T00:00:00Z"
	refundLogContractRequestID = "3f0c1a2b-4d5e-4f60-8a9b-0c1d2e3f4a5b"
	refundLogContractRefundID  = "1b2c3d4e-5f60-4a7b-8c9d-0e1f2a3b4c5d"
	refundLogContractV1ID      = "1b2c3d4e-5f60-1a7b-8c9d-0e1f2a3b4c5d"
	refundLogContractPaymentID = "9a7b6c5d-4e3f-4a2b-8c1d-0e2f3a4b5c6d"
)

func refundLogContractLine(t *testing.T, fields map[string]string) []byte {
	t.Helper()

	data, err := json.Marshal(fields)
	if err != nil {
		t.Fatalf("marshal refund log fixture: %v", err)
	}
	return append(data, '\n')
}

func refundLogContractBase(stage string) map[string]string {
	return map[string]string{
		"time":       refundLogContractTime,
		"level":      "error",
		"event":      "request",
		"stage":      stage,
		"request_id": refundLogContractRequestID,
	}
}

func refundLogContractRefundBase() map[string]string {
	fields := refundLogContractBase("refund_mock")
	fields["refund_id"] = refundLogContractRefundID
	fields["refund_issue"] = "MOCK_REFUND_UNAVAILABLE"
	return fields
}

func TestParseLogLineAcceptsRefundFailures(t *testing.T) {
	testCases := []struct {
		name   string
		stage  string
		issue  string
		reason string
	}{
		{name: "registration indeterminate", stage: "refund_registration", issue: "REFUND_REGISTRATION_INDETERMINATE"},
		{name: "mock unavailable", stage: "refund_mock", issue: "MOCK_REFUND_UNAVAILABLE"},
		{name: "mock result invalid", stage: "refund_mock", issue: "MOCK_REFUND_RESULT_INVALID"},
		{name: "confirmation unavailable", stage: "refund_confirmation", issue: "REFUND_CONFIRMATION_UNAVAILABLE"},
		{name: "query fallback", stage: "refund_query", reason: "dependency"},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			fields := refundLogContractBase(testCase.stage)
			fields["refund_id"] = refundLogContractRefundID
			if testCase.issue != "" {
				fields["refund_issue"] = testCase.issue
			}
			if testCase.reason != "" {
				fields["reason"] = testCase.reason
			}

			parsed, err := parseLogLine(refundLogContractLine(t, fields))
			if err != nil {
				t.Fatalf("valid refund log rejected: %v", err)
			}
			if parsed.Stage != testCase.stage ||
				parsed.RefundID != refundLogContractRefundID ||
				parsed.RefundIssue != testCase.issue ||
				parsed.Reason != testCase.reason {
				t.Fatal("parsed refund log fields do not match the fixture")
			}

			data, err := json.Marshal(parsed)
			if err != nil {
				t.Fatalf("marshal parsed refund log: %v", err)
			}
			var exported map[string]json.RawMessage
			if err := json.Unmarshal(data, &exported); err != nil {
				t.Fatalf("decode exported refund log: %v", err)
			}
			for _, forbidden := range []string{
				"client_id", "business_order_no", "payment_order_id",
				"result_before", "result_after",
			} {
				if _, present := exported[forbidden]; present {
					t.Fatalf("exported refund log retained forbidden field %q", forbidden)
				}
			}
			if _, present := exported["refund_id"]; !present {
				t.Fatal("exported refund log is missing refund_id")
			}
			if testCase.issue != "" {
				if _, present := exported["refund_issue"]; !present {
					t.Fatal("exported refund log is missing refund_issue")
				}
			}
		})
	}
}

func TestParseLogLineKeepsPaymentLogsWithoutRefundFields(t *testing.T) {
	fields := map[string]string{
		"time":              refundLogContractTime,
		"level":             "info",
		"event":             "request",
		"stage":             "response",
		"request_id":        refundLogContractRequestID,
		"client_id":         "client-0001",
		"business_order_no": "biz-order-0001",
		"payment_order_id":  refundLogContractPaymentID,
		"result_before":     "UNKNOWN",
		"result_after":      "SUCCEEDED",
	}
	parsed, err := parseLogLine(refundLogContractLine(t, fields))
	if err != nil {
		t.Fatalf("valid payment log rejected: %v", err)
	}
	if parsed.RefundID != "" || parsed.RefundIssue != "" {
		t.Fatal("payment log acquired refund fields")
	}

	data, err := json.Marshal(parsed)
	if err != nil {
		t.Fatalf("marshal parsed payment log: %v", err)
	}
	var exported map[string]json.RawMessage
	if err := json.Unmarshal(data, &exported); err != nil {
		t.Fatalf("decode exported payment log: %v", err)
	}
	for _, forbidden := range []string{"refund_id", "refund_issue", "client_id", "business_order_no"} {
		if _, present := exported[forbidden]; present {
			t.Fatalf("exported payment log retained field %q", forbidden)
		}
	}
}

func TestParseLogLineRejectsInvalidRefundLogs(t *testing.T) {
	assertRejected := func(t *testing.T, fields map[string]string) {
		t.Helper()
		if _, err := parseLogLine(refundLogContractLine(t, fields)); err == nil {
			t.Fatal("invalid refund log was accepted")
		}
	}

	t.Run("invalid refund id", func(t *testing.T) {
		for _, value := range []string{"not-a-uuid", refundLogContractV1ID, ""} {
			fields := refundLogContractRefundBase()
			fields["refund_id"] = value
			assertRejected(t, fields)
		}
	})

	t.Run("invalid refund issue", func(t *testing.T) {
		for _, value := range []string{"MOCK_REFUND_UNKNOWN", ""} {
			fields := refundLogContractRefundBase()
			fields["refund_issue"] = value
			assertRejected(t, fields)
		}
	})

	t.Run("refund stage with forbidden field", func(t *testing.T) {
		for _, field := range []string{
			"client_id", "business_order_no", "payment_order_id",
			"result_before", "result_after",
		} {
			fields := refundLogContractRefundBase()
			fields[field] = ""
			assertRejected(t, fields)
		}
	})

	t.Run("old stage with refund field", func(t *testing.T) {
		testCases := []struct {
			stage string
			field string
			value string
		}{
			{stage: "payment", field: "refund_id", value: refundLogContractRefundID},
			{stage: "payment", field: "refund_id", value: ""},
			{stage: "unknown", field: "refund_issue", value: "MOCK_REFUND_UNAVAILABLE"},
		}
		for _, testCase := range testCases {
			fields := refundLogContractRefundBase()
			fields["stage"] = testCase.stage
			delete(fields, "refund_id")
			delete(fields, "refund_issue")
			fields[testCase.field] = testCase.value
			assertRejected(t, fields)
		}
	})
}

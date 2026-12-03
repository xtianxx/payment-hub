package httpapi_test

// TestRefundConflictHTTPContract covers the User Story 2 refusal projection at
// the HTTP boundary. US1 (refunds_contract_test.go) already covers status/code
// mapping, exact envelopes and authenticated identity; this file keeps only the
// evidence that is specific to conflicts:
//   - an ORDER_NO_CONFLICT response ignores the bound refund details and is
//     identical for two different attempted payments;
//   - a BLOCKED response exposes exactly the one adjudication pair for both
//     UNKNOWN and SUCCEEDED and never an attached foreign order;
//   - invalid blocking facts are refused instead of serialized.
//
// Binding precedence and tenant ownership belong to the repository/service
// (T019/T022); the HTTP layer only projects the decision it is given. The fakes
// still assert the authenticated client ID reaches the business port.

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"payment-hub/internal/payment"
	"payment-hub/internal/refund"
)

const (
	refundConflictOrderNo         = "R-CONFLICT_NEW_01"
	refundConflictExistingOrderNo = "R-CONFLICT_EXISTING_01"
	refundConflictForeignOrderNo  = "R-CONFLICT_FOREIGN_01"
	refundConflictMalformedNo     = "R-CONFLICT/BAD"

	// The bound order number points at refundConflictTargetPaymentID; the
	// attempts below use different original payments.
	refundConflictTargetPaymentID  = "9f8e7d6c-5b4a-4938-8271-6a5b4c3d2e1f"
	refundConflictAttemptPaymentID = "1a2b3c4d-5e6f-4a7b-8c9d-0e1f2a3b4c5d"
	refundConflictBoundRefundID    = "0a1b2c3d-4e5f-4a6b-8c7d-9e0f1a2b3c4d"

	refundConflictForeignClientID  = "refund-conflict-foreign-client"
	refundConflictForeignPaymentID = "7d6c5b4a-3928-4170-8f2e-1d0c9b8a7f6e"
	refundConflictForeignRefundID  = "6e5d4c3b-2a19-4081-9f7e-6d5c4b3a2f1e"
)

func refundConflictOrder(clientID, orderNo, paymentID, refundID string) refund.RefundOrder {
	order := refundHTTPOrder(refund.ResultSucceeded)
	order.ID = refund.RefundOrderID(refundID)
	order.ClientID = clientID
	order.RefundOrderNo = orderNo
	order.PaymentOrderID = payment.PaymentOrderID(paymentID)
	return order
}

func refundConflictDo(t *testing.T, paymentID string, result refund.SubmitResult) *httptest.ResponseRecorder {
	t.Helper()
	router := refundHTTPNewRouter(t, &refundHTTPSubmitFake{t: t, result: result}, &refundHTTPQueryFake{})
	return refundHTTPDo(router, refundHTTPRequest(http.MethodPost, refundHTTPPostPath,
		refundHTTPPostBody(paymentID, refundConflictOrderNo)))
}

func refundConflictErrorJSON(t *testing.T, recorder *httptest.ResponseRecorder) string {
	t.Helper()
	top := contractDecodeObject(t, recorder)
	raw, ok := top["error"]
	if !ok {
		contractFail(t, "refund_conflict_error", "response is missing error")
	}
	return string(raw)
}

func refundConflictAssertOmits(t *testing.T, recorder *httptest.ResponseRecorder, values ...string) {
	t.Helper()
	for _, value := range values {
		if bytes.Contains(recorder.Body.Bytes(), []byte(value)) {
			contractFail(t, "refund_conflict_leak", "response body leaked %q", value)
		}
	}
}

func refundConflictAssertBlocked(t *testing.T, recorder *httptest.ResponseRecorder, wantNo string, wantResult refund.Result) {
	t.Helper()
	errorObject := refundHTTPAssertError(t, recorder, http.StatusConflict, "REFUND_BLOCKED",
		"existing_refund_order_no", "existing_refund_result")
	var orderNo, result string
	if json.Unmarshal(errorObject["existing_refund_order_no"], &orderNo) != nil ||
		json.Unmarshal(errorObject["existing_refund_result"], &result) != nil {
		contractFail(t, "refund_blocked", "blocking fields are not strings")
	}
	if orderNo != wantNo || result != string(wantResult) {
		contractFail(t, "refund_blocked", "pair = %q/%q, want %q/%q", orderNo, result, wantNo, wantResult)
	}
}

func TestRefundConflictHTTPContract(t *testing.T) {
	t.Run("conflict ignores bound details and is target-independent", func(t *testing.T) {
		bound := refundConflictOrder(refundHTTPClientID, refundConflictOrderNo,
			refundConflictTargetPaymentID, refundConflictBoundRefundID)
		decision := refund.SubmitResult{RegistrationDecision: refund.RegistrationDecision{
			Outcome: refund.RegistrationOrderNoConflict,
			Order:   &bound,
		}}
		var wantError string
		for _, paymentID := range []string{refundConflictAttemptPaymentID, refundHTTPPaymentID} {
			recorder := refundConflictDo(t, paymentID, decision)
			// Exact keys are request_id + error{code,message}: no bound refund,
			// payment, result or time can be serialized.
			refundHTTPAssertError(t, recorder, http.StatusConflict, "REFUND_ORDER_NO_CONFLICT")
			refundConflictAssertOmits(t, recorder, string(bound.ID), string(bound.PaymentOrderID))
			wireError := refundConflictErrorJSON(t, recorder)
			if wantError == "" {
				wantError = wireError
			} else if wireError != wantError {
				contractFail(t, "refund_conflict_indistinguishable",
					"errors differ by attempted payment: %s vs %s", wantError, wireError)
			}
		}
	})

	t.Run("blocked exposes only the pair and no attached foreign order", func(t *testing.T) {
		foreign := refundConflictOrder(refundConflictForeignClientID, refundConflictForeignOrderNo,
			refundConflictForeignPaymentID, refundConflictForeignRefundID)
		for _, result := range []refund.Result{refund.ResultUnknown, refund.ResultSucceeded} {
			result := result
			t.Run(string(result), func(t *testing.T) {
				decision := refund.SubmitResult{RegistrationDecision: refund.RegistrationDecision{
					Outcome: refund.RegistrationBlocked,
					Order:   &foreign,
					Blocking: &refund.BlockingRefund{
						RefundOrderNo: refundConflictExistingOrderNo,
						Result:        result,
					},
				}}
				recorder := refundConflictDo(t, refundHTTPPaymentID, decision)
				// Exactly four error keys, both blocking values taken from the
				// same BlockingRefund rather than the attached SUCCEEDED order.
				refundConflictAssertBlocked(t, recorder, refundConflictExistingOrderNo, result)
				refundConflictAssertOmits(t, recorder,
					string(foreign.ID), string(foreign.PaymentOrderID), foreign.RefundOrderNo, foreign.ClientID)
			})
		}
	})

	t.Run("invalid blocking facts are refused, not serialized", func(t *testing.T) {
		cases := []struct {
			name     string
			blocking *refund.BlockingRefund
			canary   string
		}{
			{"FAILED", &refund.BlockingRefund{RefundOrderNo: refundConflictExistingOrderNo, Result: refund.ResultFailed}, refundConflictExistingOrderNo},
			{"malformed order number", &refund.BlockingRefund{RefundOrderNo: refundConflictMalformedNo, Result: refund.ResultUnknown}, refundConflictMalformedNo},
		}
		for _, tc := range cases {
			tc := tc
			t.Run(tc.name, func(t *testing.T) {
				decision := refund.SubmitResult{RegistrationDecision: refund.RegistrationDecision{
					Outcome:  refund.RegistrationBlocked,
					Blocking: tc.blocking,
				}}
				recorder := refundConflictDo(t, refundHTTPPaymentID, decision)
				refundHTTPAssertError(t, recorder, http.StatusInternalServerError, "PROCESSING_ERROR")
				refundConflictAssertOmits(t, recorder, tc.canary)
			})
		}
	})
}

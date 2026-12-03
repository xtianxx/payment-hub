package httpapi_test

// TestRefundRecoveryHTTPContract covers only the User Story 3 projection at the
// HTTP boundary. US1 (refunds_contract_test.go) already fixes the exact
// envelopes, authentication, Location and generic status/code/call mappings;
// this file reuses the same fixtures but asserts only the recovery-specific
// facts:
//   - an UNKNOWN fact stays a 200 refund whether verification was not started
//     or the Mock has no transaction, and the client keeps the original
//     refund_order_no;
//   - each of the four issue codes is attached to a reliably returned refund;
//   - reliable 404/409 are not converted to 503 and a 503 carries no refund;
//   - recovery uses only the original refund order number. In particular, a
//     real refund UUID in the by-order-no path still reaches the port as
//     refund_order_no and never as a refund-ID lookup.

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"payment-hub/internal/refund"
)

// refundRecoveryEnvelope reuses the US1 wire structs; only the recovery fields
// are projected and no exact-key/request_id envelope checks are repeated here.
type refundRecoveryEnvelope struct {
	Refund *refundHTTPRefundWire `json:"refund"`
	Issues []refundHTTPIssueWire `json:"issues"`
	Error  *struct {
		Code string `json:"code"`
	} `json:"error"`
}

func refundRecoveryDecode(t *testing.T, recorder *httptest.ResponseRecorder, wantStatus int) refundRecoveryEnvelope {
	t.Helper()
	if recorder.Code != wantStatus {
		contractFail(t, "refund_recovery_http", "status = %d, want %d; body = %s", recorder.Code, wantStatus, recorder.Body.String())
	}
	var envelope refundRecoveryEnvelope
	if err := json.Unmarshal(recorder.Body.Bytes(), &envelope); err != nil {
		contractFail(t, "refund_recovery_http", "response is not JSON: %v", err)
	}
	return envelope
}

func refundRecoveryAssertIssues(t *testing.T, envelope refundRecoveryEnvelope, want ...string) {
	t.Helper()
	if len(envelope.Issues) != len(want) {
		contractFail(t, "refund_recovery_http", "issue count = %d, want %d", len(envelope.Issues), len(want))
	}
	for i, issue := range envelope.Issues {
		if issue.Code != want[i] {
			contractFail(t, "refund_recovery_http", "issue %d = %q, want %q", i, issue.Code, want[i])
		}
	}
}

func refundRecoveryAssertError(t *testing.T, envelope refundRecoveryEnvelope, wantCode string) {
	t.Helper()
	if envelope.Error == nil || envelope.Error.Code != wantCode {
		contractFail(t, "refund_recovery_http", "error = %+v, want code %q", envelope.Error, wantCode)
	}
	if envelope.Refund != nil || len(envelope.Issues) != 0 {
		contractFail(t, "refund_recovery_http", "error response carried refund or issues")
	}
}

func TestRefundRecoveryHTTPContract(t *testing.T) {
	t.Run("unverified and missing mock facts stay unknown", func(t *testing.T) {
		cases := []struct {
			name   string
			issues []refund.Issue
			want   []string
		}{
			{"verification not started", refundHTTPIssues(refund.IssueMockUnavailable), []string{"MOCK_REFUND_UNAVAILABLE"}},
			{"mock has no transaction", nil, nil},
		}
		for _, tc := range cases {
			tc := tc
			t.Run(tc.name, func(t *testing.T) {
				query := &refundHTTPQueryFake{result: refund.QueryResult{
					Order:  refundHTTPOrder(refund.ResultUnknown),
					Issues: tc.issues,
				}}
				router := refundHTTPNewRouter(t, &refundHTTPSubmitFake{}, query)
				envelope := refundRecoveryDecode(t, refundHTTPDo(router, refundHTTPRequest(http.MethodGet,
					refundHTTPByNoPath+refundHTTPOrderNo, nil)), http.StatusOK)
				if envelope.Refund == nil || envelope.Refund.Result != "UNKNOWN" ||
					envelope.Refund.ConfirmedAt != nil || envelope.Refund.RefundOrderNo != refundHTTPOrderNo {
					contractFail(t, "refund_recovery_http", "recovery did not keep the original UNKNOWN refund: %+v", envelope.Refund)
				}
				refundRecoveryAssertIssues(t, envelope, tc.want...)
			})
		}
	})

	t.Run("each recovery issue is attached to a returned refund", func(t *testing.T) {
		cases := []struct {
			name   string
			issue  refund.Issue
			submit bool
		}{
			{"registration indeterminate", refund.IssueRegistrationIndeterminate, true},
			{"mock unavailable", refund.IssueMockUnavailable, false},
			{"mock result invalid", refund.IssueMockResultInvalid, false},
			{"confirmation unavailable", refund.IssueConfirmationUnavailable, false},
		}
		for _, tc := range cases {
			tc := tc
			t.Run(tc.name, func(t *testing.T) {
				submit := &refundHTTPSubmitFake{}
				query := &refundHTTPQueryFake{}
				router := refundHTTPNewRouter(t, submit, query)
				var recorder *httptest.ResponseRecorder
				if tc.submit {
					order := refundHTTPOrder(refund.ResultUnknown)
					submit.result = refund.SubmitResult{RegistrationDecision: refund.RegistrationDecision{
						Outcome: refund.RegistrationIndeterminate,
						Order:   &order,
					}}
					recorder = refundHTTPDo(router, refundHTTPRequest(http.MethodPost, refundHTTPPostPath,
						refundHTTPPostBody(refundHTTPPaymentID, refundHTTPOrderNo)))
				} else {
					query.result = refund.QueryResult{
						Order:  refundHTTPOrder(refund.ResultUnknown),
						Issues: refundHTTPIssues(tc.issue),
					}
					recorder = refundHTTPDo(router, refundHTTPRequest(http.MethodGet,
						refundHTTPByNoPath+refundHTTPOrderNo, nil))
				}
				envelope := refundRecoveryDecode(t, recorder, http.StatusOK)
				if envelope.Refund == nil || envelope.Refund.Result != "UNKNOWN" || envelope.Refund.ConfirmedAt != nil {
					contractFail(t, "refund_recovery_http", "issue was not attached to an UNKNOWN refund: %+v", envelope.Refund)
				}
				refundRecoveryAssertIssues(t, envelope, string(tc.issue))
			})
		}
	})

	t.Run("reliable 404 and 409 are not 503; 503 carries no refund", func(t *testing.T) {
		cases := []struct {
			name       string
			submit     *refundHTTPSubmitFake
			query      *refundHTTPQueryFake
			method     string
			target     string
			wantStatus int
			wantCode   string
		}{
			{
				name:       "query without a record",
				submit:     &refundHTTPSubmitFake{},
				query:      &refundHTTPQueryFake{err: refund.ErrNotFound},
				method:     http.MethodGet,
				target:     refundHTTPByNoPath + refundHTTPOrderNo,
				wantStatus: http.StatusNotFound,
				wantCode:   "REFUND_NOT_FOUND",
			},
			{
				name: "bound order number points at another payment",
				submit: &refundHTTPSubmitFake{result: refund.SubmitResult{
					RegistrationDecision: refund.RegistrationDecision{Outcome: refund.RegistrationOrderNoConflict},
				}},
				query:      &refundHTTPQueryFake{},
				method:     http.MethodPost,
				target:     refundHTTPPostPath,
				wantStatus: http.StatusConflict,
				wantCode:   "REFUND_ORDER_NO_CONFLICT",
			},
			{
				name: "indeterminate registration without a fact",
				submit: &refundHTTPSubmitFake{result: refund.SubmitResult{
					RegistrationDecision: refund.RegistrationDecision{Outcome: refund.RegistrationIndeterminate},
				}},
				query:      &refundHTTPQueryFake{},
				method:     http.MethodPost,
				target:     refundHTTPPostPath,
				wantStatus: http.StatusServiceUnavailable,
				wantCode:   "REFUND_UNAVAILABLE",
			},
			{
				name:       "query without a reliable decision",
				submit:     &refundHTTPSubmitFake{},
				query:      &refundHTTPQueryFake{err: refund.ErrUnavailable},
				method:     http.MethodGet,
				target:     refundHTTPByNoPath + refundHTTPOrderNo,
				wantStatus: http.StatusServiceUnavailable,
				wantCode:   "REFUND_UNAVAILABLE",
			},
		}
		for _, tc := range cases {
			tc := tc
			t.Run(tc.name, func(t *testing.T) {
				router := refundHTTPNewRouter(t, tc.submit, tc.query)
				var body []byte
				if tc.method == http.MethodPost {
					body = refundHTTPPostBody(refundHTTPPaymentID, refundHTTPOrderNo)
				}
				envelope := refundRecoveryDecode(t, refundHTTPDo(router,
					refundHTTPRequest(tc.method, tc.target, body)), tc.wantStatus)
				refundRecoveryAssertError(t, envelope, tc.wantCode)
			})
		}
	})

	t.Run("only the original order number recovers the refund", func(t *testing.T) {
		submit := &refundHTTPSubmitFake{result: refundHTTPReused(refund.ResultUnknown)}
		query := &refundHTTPQueryFake{result: refund.QueryResult{Order: refundHTTPOrder(refund.ResultUnknown)}}
		router := refundHTTPNewRouter(t, submit, query)

		retry := refundRecoveryDecode(t, refundHTTPDo(router, refundHTTPRequest(http.MethodPost, refundHTTPPostPath,
			refundHTTPPostBody(refundHTTPPaymentID, refundHTTPOrderNo))), http.StatusOK)
		if retry.Refund == nil || retry.Refund.RefundID != refundHTTPRefundID ||
			retry.Refund.RefundOrderNo != refundHTTPOrderNo || retry.Refund.Result != "UNKNOWN" {
			contractFail(t, "refund_recovery_http", "retry did not return the original refund: %+v", retry.Refund)
		}
		if submit.input.RefundOrderNo != refundHTTPOrderNo ||
			string(submit.input.PaymentOrderID) != refundHTTPPaymentID {
			contractFail(t, "refund_recovery_http", "retry did not resubmit the same payment/order number: %+v", submit.input)
		}

		recovered := refundRecoveryDecode(t, refundHTTPDo(router, refundHTTPRequest(http.MethodGet,
			refundHTTPByNoPath+refundHTTPOrderNo, nil)), http.StatusOK)
		if recovered.Refund == nil || recovered.Refund.RefundID != retry.Refund.RefundID ||
			recovered.Refund.RefundOrderNo != refundHTTPOrderNo {
			contractFail(t, "refund_recovery_http", "recovery returned a different refund: %+v vs %+v", recovered.Refund, retry.Refund)
		}
		if query.input.ClientID != refundHTTPClientID || query.input.RefundOrderNo != refundHTTPOrderNo {
			contractFail(t, "refund_recovery_http", "query did not use the original order number: %+v", query.input)
		}
	})

	t.Run("a refund UUID in the path is still only a refund order number", func(t *testing.T) {
		query := &refundHTTPQueryFake{err: refund.ErrNotFound}
		router := refundHTTPNewRouter(t, &refundHTTPSubmitFake{}, query)
		// The fake answers ErrNotFound for the path value; the HTTP layer must
		// pass the UUID to the port as refund_order_no and map that answer to a
		// business 404. Repository isolation would not prove this boundary.
		envelope := refundRecoveryDecode(t, refundHTTPDo(router, refundHTTPRequest(http.MethodGet,
			refundHTTPByNoPath+refundHTTPRefundID, nil)), http.StatusNotFound)
		refundRecoveryAssertError(t, envelope, "REFUND_NOT_FOUND")
		if query.calls != 1 || query.input.ClientID != refundHTTPClientID || query.input.RefundOrderNo != refundHTTPRefundID {
			contractFail(t, "refund_recovery_http", "path UUID was not passed once as refund_order_no: calls=%d input=%+v", query.calls, query.input)
		}
	})
}

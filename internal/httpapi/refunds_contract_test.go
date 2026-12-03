package httpapi_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"payment-hub/internal/httpapi"
	"payment-hub/internal/payment"
	"payment-hub/internal/refund"
)

const (
	refundHTTPClientID    = "refund-client"
	refundHTTPAPIKey      = "FAKE-refund_key.9~a+/b=="
	refundHTTPWrongAPIKey = "FAKE-refund_key.9~a+/c=="
	refundHTTPLeakCanary  = "REFUND_LEAK_CANARY"

	refundHTTPPaymentID = "8b3e19bd-909a-467d-94c7-bf713984f03c"
	refundHTTPRefundID  = "3f8a1b2c-4d5e-4f60-8a7b-9c0d1e2f3a4b"
	refundHTTPOrderNo   = "R-ORDER_01"

	refundHTTPPostPath = "/api/v1/refunds"
	refundHTTPByNoPath = "/api/v1/refunds/by-order-no/"
	refundHTTPRoute    = refundHTTPByNoPath + ":refund_order_no"
)

var (
	refundHTTPRegisteredAt = time.Date(2026, 12, 3, 4, 5, 6, 0, time.UTC)
	refundHTTPConfirmedAt  = time.Date(2026, 12, 3, 4, 5, 7, 123456789, time.UTC)
)

type refundHTTPSubmitFake struct {
	t         *testing.T
	calls     int
	requestID payment.RequestID
	input     refund.SubmitInput
	result    refund.SubmitResult
	err       error
}

func (f *refundHTTPSubmitFake) Submit(ctx context.Context, requestID payment.RequestID, input refund.SubmitInput) (refund.SubmitResult, error) {
	f.calls++
	f.requestID = requestID
	f.input = input
	if f.t != nil {
		if ctx == nil {
			contractFail(f.t, "refund_submit_context", "Submit received a nil context")
		}
		if payment.ValidateUUIDv4(string(requestID)) != nil {
			contractFail(f.t, "refund_submit_request_id", "Submit received an invalid request ID")
		}
		if input.ClientID != refundHTTPClientID {
			contractFail(f.t, "refund_submit_client_id", "Submit did not receive the authenticated client ID")
		}
	}
	return f.result, f.err
}

type refundHTTPQueryFake struct {
	t         *testing.T
	calls     int
	requestID payment.RequestID
	input     refund.QueryInput
	result    refund.QueryResult
	err       error
}

func (f *refundHTTPQueryFake) Query(ctx context.Context, requestID payment.RequestID, input refund.QueryInput) (refund.QueryResult, error) {
	f.calls++
	f.requestID = requestID
	f.input = input
	if f.t != nil {
		if ctx == nil {
			contractFail(f.t, "refund_query_context", "Query received a nil context")
		}
		if payment.ValidateUUIDv4(string(requestID)) != nil {
			contractFail(f.t, "refund_query_request_id", "Query received an invalid request ID")
		}
		if input.ClientID != refundHTTPClientID {
			contractFail(f.t, "refund_query_client_id", "Query did not receive the authenticated client ID")
		}
	}
	return f.result, f.err
}

func refundHTTPOrder(result refund.Result) refund.RefundOrder {
	order := refund.RefundOrder{
		ID:             refund.RefundOrderID(refundHTTPRefundID),
		ClientID:       refundHTTPClientID,
		RefundOrderNo:  refundHTTPOrderNo,
		PaymentOrderID: payment.PaymentOrderID(refundHTTPPaymentID),
		Amount:         12345,
		Currency:       "CNY",
		Result:         result,
		RegisteredAt:   refundHTTPRegisteredAt,
	}
	if result != refund.ResultUnknown {
		at := refundHTTPConfirmedAt
		order.ConfirmedAt = &at
	}
	return order
}

func refundHTTPCreated() refund.SubmitResult {
	order := refundHTTPOrder(refund.ResultUnknown)
	return refund.SubmitResult{
		RegistrationDecision: refund.RegistrationDecision{
			Outcome: refund.RegistrationCreated,
			Order:   &order,
		},
	}
}

func refundHTTPReused(result refund.Result) refund.SubmitResult {
	order := refundHTTPOrder(result)
	return refund.SubmitResult{
		RegistrationDecision: refund.RegistrationDecision{
			Outcome: refund.RegistrationReused,
			Order:   &order,
		},
	}
}

func refundHTTPIssues(codes ...refund.Issue) []refund.Issue {
	if len(codes) == 0 {
		return nil
	}
	return append([]refund.Issue(nil), codes...)
}

func refundHTTPPostBody(paymentID, orderNo string) []byte {
	return []byte(`{"payment_id":` + contractJSONString(paymentID) +
		`,"refund_order_no":` + contractJSONString(orderNo) + `}`)
}

func refundHTTPNewRouter(t *testing.T, submit httpapi.RefundSubmitter, query httpapi.RefundQuerier) *gin.Engine {
	t.Helper()
	router := gin.New()
	if err := httpapi.RegisterRefundRoutes(
		router,
		httpapi.AuthConfig{ClientID: refundHTTPClientID, APIKey: refundHTTPAPIKey},
		submit,
		query,
	); err != nil {
		contractFail(t, "refund_fixture_route_registration", "RegisterRefundRoutes rejected valid fakes: %v", err)
	}
	return router
}

func refundHTTPRequest(method, target string, body []byte) *http.Request {
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	request := httptest.NewRequest(method, target, reader)
	request.Header.Set("Authorization", "Bearer "+refundHTTPAPIKey)
	if method == http.MethodPost {
		request.Header.Set("Content-Type", "application/json")
	}
	return request
}

func refundHTTPDo(router http.Handler, request *http.Request) *httptest.ResponseRecorder {
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, request)
	return recorder
}

func refundHTTPAssertNoRefundOrIssues(t *testing.T, top map[string]json.RawMessage) {
	t.Helper()
	if _, ok := top["refund"]; ok {
		contractFail(t, "refund_envelope_exclusive", "error response must not contain refund")
	}
	if _, ok := top["issues"]; ok {
		contractFail(t, "refund_envelope_exclusive", "error response must not contain issues")
	}
}

func refundHTTPAssertError(t *testing.T, recorder *httptest.ResponseRecorder, wantStatus int, wantCode string, extraKeys ...string) map[string]json.RawMessage {
	t.Helper()
	contractAssertStatus(t, recorder, wantStatus)
	contractAssertJSONNoStore(t, recorder)
	if wantStatus == http.StatusUnauthorized {
		contractAssertUnauthorizedChallenge(t, recorder)
	}
	top := contractDecodeObject(t, recorder)
	contractAssertExactKeys(t, "refund_envelope_keys", top, "request_id", "error")
	refundHTTPAssertNoRefundOrIssues(t, top)
	contractAssertRequestID(t, top["request_id"])
	if bytes.Contains(recorder.Body.Bytes(), []byte(refundHTTPLeakCanary)) {
		contractFail(t, "refund_message_leak", "error response leaked the canary")
	}

	var errorObject map[string]json.RawMessage
	if err := json.Unmarshal(top["error"], &errorObject); err != nil {
		contractFail(t, "refund_error_object", "error is not a JSON object")
	}
	contractAssertExactKeys(t, "refund_error_fields", errorObject, append([]string{"code", "message"}, extraKeys...)...)
	var code, message string
	if err := json.Unmarshal(errorObject["code"], &code); err != nil {
		contractFail(t, "refund_error_code", "error.code is not a string")
	}
	if err := json.Unmarshal(errorObject["message"], &message); err != nil {
		contractFail(t, "refund_error_message", "error.message is not a string")
	}
	if code != wantCode {
		contractFail(t, "refund_error_code", "error.code = %q, want %q", code, wantCode)
	}
	if message == "" {
		contractFail(t, "refund_error_message", "error.message is empty")
	}
	return errorObject
}

type refundHTTPRefundWire struct {
	RefundID      string  `json:"refund_id"`
	PaymentID     string  `json:"payment_id"`
	RefundOrderNo string  `json:"refund_order_no"`
	Amount        int64   `json:"amount"`
	Currency      string  `json:"currency"`
	Result        string  `json:"result"`
	RegisteredAt  string  `json:"registered_at"`
	ConfirmedAt   *string `json:"confirmed_at"`
}

type refundHTTPIssueWire struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func refundHTTPAssertSuccess(t *testing.T, recorder *httptest.ResponseRecorder, wantStatus int, wantIssues ...string) (refundHTTPRefundWire, map[string]json.RawMessage) {
	t.Helper()
	contractAssertStatus(t, recorder, wantStatus)
	contractAssertJSONNoStore(t, recorder)
	top := contractDecodeObject(t, recorder)
	if _, ok := top["error"]; ok {
		contractFail(t, "refund_envelope_exclusive", "success response must not contain error")
	}
	if _, ok := top["request_id"]; !ok {
		contractFail(t, "refund_envelope_keys", "success response is missing request_id")
	}
	contractAssertRequestID(t, top["request_id"])
	rawRefund, ok := top["refund"]
	if !ok {
		contractFail(t, "refund_envelope_keys", "success response is missing refund")
	}

	issueKeys := []string{"request_id", "refund"}
	if len(wantIssues) > 0 {
		issueKeys = append(issueKeys, "issues")
	}
	contractAssertExactKeys(t, "refund_envelope_keys", top, issueKeys...)

	var refundObject map[string]json.RawMessage
	if err := json.Unmarshal(rawRefund, &refundObject); err != nil {
		contractFail(t, "refund_object", "refund is not a JSON object")
	}
	contractAssertExactKeys(t, "refund_object_fields", refundObject,
		"refund_id", "payment_id", "refund_order_no", "amount", "currency",
		"result", "registered_at", "confirmed_at")

	var wire refundHTTPRefundWire
	if err := json.Unmarshal(rawRefund, &wire); err != nil {
		contractFail(t, "refund_object_fields", "refund fields do not have the contract types")
	}
	if wire.RefundID == "" || wire.PaymentID == "" || wire.RefundOrderNo == "" ||
		wire.Amount == 0 || wire.Currency == "" || wire.Result == "" || wire.RegisteredAt == "" {
		contractFail(t, "refund_object_fields", "refund fields must be complete")
	}

	if len(wantIssues) == 0 {
		if _, ok := top["issues"]; ok {
			contractFail(t, "refund_issues", "issues must be omitted when empty")
		}
		return wire, top
	}
	var issues []refundHTTPIssueWire
	if err := json.Unmarshal(top["issues"], &issues); err != nil {
		contractFail(t, "refund_issues", "issues is not an array")
	}
	if len(issues) != len(wantIssues) {
		contractFail(t, "refund_issues", "issue count = %d, want %d", len(issues), len(wantIssues))
	}
	for i, issue := range issues {
		if issue.Code != wantIssues[i] || issue.Message == "" {
			contractFail(t, "refund_issues", "issue %d = %+v, want code %q with a message", i, issue, wantIssues[i])
		}
	}
	return wire, top
}

func refundHTTPAssertNoCanary(t *testing.T, recorder *httptest.ResponseRecorder) {
	t.Helper()
	if bytes.Contains(recorder.Body.Bytes(), []byte(refundHTTPLeakCanary)) {
		contractFail(t, "refund_message_leak", "response leaked the canary")
	}
}

func refundHTTPResponseRequestID(t *testing.T, top map[string]json.RawMessage) string {
	t.Helper()
	var requestID string
	if err := json.Unmarshal(top["request_id"], &requestID); err != nil {
		contractFail(t, "refund_request_id", "request_id is not a string")
	}
	return requestID
}

func TestRefundHTTPContract(t *testing.T) {
	t.Run("route surface and fail-closed registration", func(t *testing.T) {
		submit := &refundHTTPSubmitFake{result: refundHTTPCreated()}
		query := &refundHTTPQueryFake{result: refund.QueryResult{Order: refundHTTPOrder(refund.ResultSucceeded)}}
		router := refundHTTPNewRouter(t, submit, query)

		want := map[string]bool{
			http.MethodPost + " " + refundHTTPPostPath: false,
			http.MethodGet + " " + refundHTTPRoute:     false,
		}
		routes := router.Routes()
		if len(routes) != len(want) {
			contractFail(t, "refund_route_surface", "route count = %d, want %d", len(routes), len(want))
		}
		for _, route := range routes {
			key := route.Method + " " + route.Path
			if _, ok := want[key]; !ok {
				contractFail(t, "refund_route_surface", "unexpected route registered: %s", key)
			}
			want[key] = true
		}
		for key, seen := range want {
			if !seen {
				contractFail(t, "refund_route_surface", "expected route is missing: %s", key)
			}
		}

		validConfig := httpapi.AuthConfig{ClientID: refundHTTPClientID, APIKey: refundHTTPAPIKey}
		cases := []struct {
			name   string
			router *gin.Engine
			config httpapi.AuthConfig
			submit httpapi.RefundSubmitter
			query  httpapi.RefundQuerier
		}{
			{"nil_router", nil, validConfig, submit, query},
			{"invalid_client_id", gin.New(), httpapi.AuthConfig{ClientID: "", APIKey: refundHTTPAPIKey}, submit, query},
			{"invalid_api_key", gin.New(), httpapi.AuthConfig{ClientID: refundHTTPClientID, APIKey: ""}, submit, query},
			{"nil_submitter", gin.New(), validConfig, nil, query},
			{"nil_querier", gin.New(), validConfig, submit, nil},
			{"nil_dependencies", gin.New(), validConfig, nil, nil},
		}
		for _, tc := range cases {
			tc := tc
			t.Run(tc.name, func(t *testing.T) {
				var err error
				contractNoPanic(t, "refund_route_registration_panic", func() {
					err = httpapi.RegisterRefundRoutes(tc.router, tc.config, tc.submit, tc.query)
				})
				if err == nil {
					contractFail(t, "refund_route_registration_error", "RegisterRefundRoutes accepted invalid input")
				}
				if tc.router != nil && len(tc.router.Routes()) != 0 {
					contractFail(t, "refund_route_registration_leak", "invalid registration left routes behind")
				}
			})
		}
	})

	t.Run("payment routes remain available beside refunds", func(t *testing.T) {
		paymentOrder := contractOrder(payment.ResultUnknown)
		paymentOrder.ClientID = refundHTTPClientID
		paymentSubmit := &contractSubmitFake{result: payment.SubmitResult{Order: paymentOrder, Created: true}}
		paymentQuery := &contractQueryFake{result: contractQueryFound(payment.ResultSucceeded)}
		refundSubmit := &refundHTTPSubmitFake{t: t, result: refundHTTPCreated()}
		refundQuery := &refundHTTPQueryFake{t: t, result: refund.QueryResult{Order: refundHTTPOrder(refund.ResultSucceeded)}}
		config := httpapi.AuthConfig{ClientID: refundHTTPClientID, APIKey: refundHTTPAPIKey}
		router := gin.New()
		if err := httpapi.RegisterPaymentRoutes(router, config, paymentSubmit, paymentQuery); err != nil {
			contractFail(t, "refund_fixture_route_registration", "RegisterPaymentRoutes rejected valid fakes: %v", err)
		}
		if err := httpapi.RegisterRefundRoutes(router, config, refundSubmit, refundQuery); err != nil {
			contractFail(t, "refund_fixture_route_registration", "RegisterRefundRoutes rejected valid fakes: %v", err)
		}

		paymentRecorder := refundHTTPDo(router, refundHTTPRequest(http.MethodPost, contractPostPath, contractValidBody()))
		if paymentRecorder.Code != http.StatusCreated || paymentSubmit.calls != 1 {
			contractFail(t, "refund_payment_regression", "payment route changed: status=%d calls=%d", paymentRecorder.Code, paymentSubmit.calls)
		}
		refundRecorder := refundHTTPDo(router, refundHTTPRequest(http.MethodPost, refundHTTPPostPath,
			refundHTTPPostBody(refundHTTPPaymentID, refundHTTPOrderNo)))
		if refundRecorder.Code != http.StatusCreated || refundSubmit.calls != 1 {
			contractFail(t, "refund_route_regression", "refund route did not use its own port: status=%d calls=%d", refundRecorder.Code, refundSubmit.calls)
		}
		unauthorized := refundHTTPRequest(http.MethodPost, refundHTTPPostPath,
			refundHTTPPostBody(refundHTTPPaymentID, refundHTTPOrderNo))
		unauthorized.Header.Del("Authorization")
		refundHTTPAssertError(t, refundHTTPDo(router, unauthorized), http.StatusUnauthorized, "UNAUTHORIZED")
		if refundSubmit.calls != 1 {
			contractFail(t, "refund_route_regression", "unauthorized refund request reached the refund port")
		}
		if paymentQuery.calls != 0 || refundQuery.calls != 0 {
			contractFail(t, "refund_route_regression", "unexpected query calls")
		}
	})

	t.Run("authentication precedes parsing", func(t *testing.T) {
		cases := []struct {
			name   string
			method string
			target string
			body   []byte
			mutate func(*http.Request)
		}{
			{"post_missing_authorization", http.MethodPost, refundHTTPPostPath, refundHTTPPostBody(refundHTTPPaymentID, refundHTTPOrderNo), func(req *http.Request) {
				req.Header.Del("Authorization")
			}},
			{"post_wrong_key_with_invalid_body", http.MethodPost, refundHTTPPostPath, []byte("{"), func(req *http.Request) {
				req.Header.Set("Authorization", "Bearer "+refundHTTPWrongAPIKey)
			}},
			{"get_missing_authorization", http.MethodGet, refundHTTPByNoPath + refundHTTPOrderNo, nil, func(req *http.Request) {
				req.Header.Del("Authorization")
			}},
			{"get_wrong_key_with_invalid_order_no", http.MethodGet, refundHTTPByNoPath + "bad%20order", nil, func(req *http.Request) {
				req.Header.Set("Authorization", "Bearer "+refundHTTPWrongAPIKey)
			}},
		}
		for _, tc := range cases {
			tc := tc
			t.Run(tc.name, func(t *testing.T) {
				submit := &refundHTTPSubmitFake{result: refundHTTPCreated()}
				query := &refundHTTPQueryFake{result: refund.QueryResult{Order: refundHTTPOrder(refund.ResultSucceeded)}}
				router := refundHTTPNewRouter(t, submit, query)
				req := refundHTTPRequest(tc.method, tc.target, tc.body)
				tc.mutate(req)
				recorder := refundHTTPDo(router, req)
				refundHTTPAssertError(t, recorder, http.StatusUnauthorized, "UNAUTHORIZED")
				if submit.calls != 0 || query.calls != 0 {
					contractFail(t, "refund_auth_priority", "unauthenticated request reached a business port")
				}
			})
		}
	})

	t.Run("submit strict fields and bounded parsing", func(t *testing.T) {
		validBody := refundHTTPPostBody(refundHTTPPaymentID, refundHTTPOrderNo)
		exactLimit := append(append([]byte{}, validBody...), bytes.Repeat([]byte(" "), 4096-len(validBody))...)
		overLimit := append(append([]byte{}, validBody...), bytes.Repeat([]byte(" "), 4097-len(validBody))...)
		cases := []struct {
			name       string
			target     string
			body       []byte
			prepare    func(*http.Request)
			wantStatus int
			wantCode   string
			wantSubmit int
		}{
			{name: "missing_payment_id", target: refundHTTPPostPath, body: []byte(`{"refund_order_no":"R-ORDER_01"}`), wantStatus: http.StatusBadRequest, wantCode: "INVALID_REQUEST"},
			{name: "missing_refund_order_no", target: refundHTTPPostPath, body: []byte(`{"payment_id":"` + refundHTTPPaymentID + `"}`), wantStatus: http.StatusBadRequest, wantCode: "INVALID_REQUEST"},
			{name: "null_payment_id", target: refundHTTPPostPath, body: []byte(`{"payment_id":null,"refund_order_no":"R-ORDER_01"}`), wantStatus: http.StatusBadRequest, wantCode: "INVALID_REQUEST"},
			{name: "null_refund_order_no", target: refundHTTPPostPath, body: []byte(`{"payment_id":"` + refundHTTPPaymentID + `","refund_order_no":null}`), wantStatus: http.StatusBadRequest, wantCode: "INVALID_REQUEST"},
			{name: "payment_id_number", target: refundHTTPPostPath, body: []byte(`{"payment_id":100,"refund_order_no":"R-ORDER_01"}`), wantStatus: http.StatusBadRequest, wantCode: "INVALID_REQUEST"},
			{name: "refund_order_no_number", target: refundHTTPPostPath, body: []byte(`{"payment_id":"` + refundHTTPPaymentID + `","refund_order_no":100}`), wantStatus: http.StatusBadRequest, wantCode: "INVALID_REQUEST"},
			{name: "duplicate_payment_id", target: refundHTTPPostPath, body: []byte(`{"payment_id":"` + refundHTTPPaymentID + `","payment_id":"` + refundHTTPPaymentID + `","refund_order_no":"R-ORDER_01"}`), wantStatus: http.StatusBadRequest, wantCode: "INVALID_REQUEST"},
			{name: "duplicate_refund_order_no", target: refundHTTPPostPath, body: []byte(`{"payment_id":"` + refundHTTPPaymentID + `","refund_order_no":"R-ORDER_01","refund_order_no":"R-ORDER_01"}`), wantStatus: http.StatusBadRequest, wantCode: "INVALID_REQUEST"},
			{name: "duplicate_escaped_key", target: refundHTTPPostPath, body: []byte(`{"payment_id":"` + refundHTTPPaymentID + `","payment_\u0069d":"` + refundHTTPPaymentID + `","refund_order_no":"R-ORDER_01"}`), wantStatus: http.StatusBadRequest, wantCode: "INVALID_REQUEST"},
			{name: "unknown_amount", target: refundHTTPPostPath, body: []byte(`{"payment_id":"` + refundHTTPPaymentID + `","refund_order_no":"R-ORDER_01","amount":12345}`), wantStatus: http.StatusBadRequest, wantCode: "INVALID_REQUEST"},
			{name: "unknown_currency", target: refundHTTPPostPath, body: []byte(`{"payment_id":"` + refundHTTPPaymentID + `","refund_order_no":"R-ORDER_01","currency":"CNY"}`), wantStatus: http.StatusBadRequest, wantCode: "INVALID_REQUEST"},
			{name: "unknown_client_id", target: refundHTTPPostPath, body: []byte(`{"payment_id":"` + refundHTTPPaymentID + `","refund_order_no":"R-ORDER_01","client_id":"other"}`), wantStatus: http.StatusBadRequest, wantCode: "INVALID_REQUEST"},
			{name: "unknown_refund_id", target: refundHTTPPostPath, body: []byte(`{"payment_id":"` + refundHTTPPaymentID + `","refund_order_no":"R-ORDER_01","refund_id":"` + refundHTTPRefundID + `"}`), wantStatus: http.StatusBadRequest, wantCode: "INVALID_REQUEST"},
			{name: "invalid_payment_uuid_version", target: refundHTTPPostPath, body: refundHTTPPostBody("123e4567-e89b-12d3-a456-426614174000", refundHTTPOrderNo), wantStatus: http.StatusBadRequest, wantCode: "INVALID_REQUEST"},
			{name: "invalid_payment_uuid_text", target: refundHTTPPostPath, body: refundHTTPPostBody("payment-1", refundHTTPOrderNo), wantStatus: http.StatusBadRequest, wantCode: "INVALID_REQUEST"},
			{name: "empty_refund_order_no", target: refundHTTPPostPath, body: refundHTTPPostBody(refundHTTPPaymentID, ""), wantStatus: http.StatusBadRequest, wantCode: "INVALID_REQUEST"},
			{name: "refund_order_no_65", target: refundHTTPPostPath, body: refundHTTPPostBody(refundHTTPPaymentID, strings.Repeat("A", 65)), wantStatus: http.StatusBadRequest, wantCode: "INVALID_REQUEST"},
			{name: "refund_order_no_space", target: refundHTTPPostPath, body: refundHTTPPostBody(refundHTTPPaymentID, "R 001"), wantStatus: http.StatusBadRequest, wantCode: "INVALID_REQUEST"},
			{name: "refund_order_no_slash", target: refundHTTPPostPath, body: refundHTTPPostBody(refundHTTPPaymentID, "R/001"), wantStatus: http.StatusBadRequest, wantCode: "INVALID_REQUEST"},
			{name: "refund_order_no_non_ascii", target: refundHTTPPostPath, body: refundHTTPPostBody(refundHTTPPaymentID, "退款001"), wantStatus: http.StatusBadRequest, wantCode: "INVALID_REQUEST"},
			{name: "top_level_array", target: refundHTTPPostPath, body: []byte(`[]`), wantStatus: http.StatusBadRequest, wantCode: "INVALID_REQUEST"},
			{name: "empty_body", target: refundHTTPPostPath, body: []byte{}, wantStatus: http.StatusBadRequest, wantCode: "INVALID_REQUEST"},
			{name: "trailing_object", target: refundHTTPPostPath, body: append(append([]byte{}, validBody...), []byte(`{}`)...), wantStatus: http.StatusBadRequest, wantCode: "INVALID_REQUEST"},
			{name: "query_parameter", target: refundHTTPPostPath + "?client_id=other", body: validBody, wantStatus: http.StatusBadRequest, wantCode: "INVALID_REQUEST"},
			{name: "missing_content_type", target: refundHTTPPostPath, body: validBody, prepare: func(req *http.Request) {
				req.Header.Del("Content-Type")
			}, wantStatus: http.StatusUnsupportedMediaType, wantCode: "INVALID_REQUEST"},
			{name: "wrong_content_type", target: refundHTTPPostPath, body: validBody, prepare: func(req *http.Request) {
				req.Header.Set("Content-Type", "text/plain")
			}, wantStatus: http.StatusUnsupportedMediaType, wantCode: "INVALID_REQUEST"},
			{name: "content_encoding_gzip", target: refundHTTPPostPath, body: validBody, prepare: func(req *http.Request) {
				req.Header.Set("Content-Encoding", "gzip")
			}, wantStatus: http.StatusUnsupportedMediaType, wantCode: "INVALID_REQUEST"},
			{name: "body_over_4096", target: refundHTTPPostPath, body: overLimit, wantStatus: http.StatusRequestEntityTooLarge, wantCode: "INVALID_REQUEST"},
			{name: "body_exact_4096", target: refundHTTPPostPath, body: exactLimit, wantStatus: http.StatusCreated, wantSubmit: 1},
			{name: "charset_utf8", target: refundHTTPPostPath, body: validBody, prepare: func(req *http.Request) {
				req.Header.Set("Content-Type", "application/json; charset=utf-8")
			}, wantStatus: http.StatusCreated, wantSubmit: 1},
		}
		for _, tc := range cases {
			tc := tc
			t.Run(tc.name, func(t *testing.T) {
				submit := &refundHTTPSubmitFake{t: t, result: refundHTTPCreated()}
				query := &refundHTTPQueryFake{result: refund.QueryResult{Order: refundHTTPOrder(refund.ResultSucceeded)}}
				router := refundHTTPNewRouter(t, submit, query)
				req := refundHTTPRequest(http.MethodPost, tc.target, tc.body)
				if tc.prepare != nil {
					tc.prepare(req)
				}
				recorder := refundHTTPDo(router, req)
				if tc.wantCode == "" {
					refundHTTPAssertSuccess(t, recorder, tc.wantStatus)
				} else {
					refundHTTPAssertError(t, recorder, tc.wantStatus, tc.wantCode)
				}
				if submit.calls != tc.wantSubmit {
					contractFail(t, "refund_calls", "Submit calls = %d, want %d", submit.calls, tc.wantSubmit)
				}
				if query.calls != 0 {
					contractFail(t, "refund_calls", "invalid request reached Query %d times", query.calls)
				}
			})
		}
	})

	t.Run("created submit returns 201 location and exact refund envelope", func(t *testing.T) {
		submit := &refundHTTPSubmitFake{t: t, result: refundHTTPCreated()}
		query := &refundHTTPQueryFake{}
		router := refundHTTPNewRouter(t, submit, query)

		recorder := refundHTTPDo(router, refundHTTPRequest(http.MethodPost, refundHTTPPostPath,
			refundHTTPPostBody(refundHTTPPaymentID, refundHTTPOrderNo)))
		wire, top := refundHTTPAssertSuccess(t, recorder, http.StatusCreated)

		if got, want := recorder.Header().Get("Location"), refundHTTPByNoPath+refundHTTPOrderNo; got != want {
			contractFail(t, "refund_location", "Location = %q, want %q", got, want)
		}
		if len(recorder.Header().Values("Location")) != 1 {
			contractFail(t, "refund_location", "response must carry exactly one Location header")
		}
		if submit.calls != 1 || query.calls != 0 {
			contractFail(t, "refund_calls", "Submit/Query calls = %d/%d, want 1/0", submit.calls, query.calls)
		}
		if submit.input.ClientID != refundHTTPClientID ||
			submit.input.RefundOrderNo != refundHTTPOrderNo ||
			string(submit.input.PaymentOrderID) != refundHTTPPaymentID {
			contractFail(t, "refund_submit_input", "Submit received unexpected input: %+v", submit.input)
		}
		if submit.requestID == "" || string(submit.requestID) != refundHTTPResponseRequestID(t, top) {
			contractFail(t, "refund_request_id", "response request_id does not match the business request ID")
		}

		if wire.RefundID != refundHTTPRefundID ||
			wire.PaymentID != refundHTTPPaymentID ||
			wire.RefundOrderNo != refundHTTPOrderNo ||
			wire.Amount != 12345 ||
			wire.Currency != "CNY" ||
			wire.Result != "UNKNOWN" ||
			wire.RegisteredAt != "2026-12-03T04:05:06Z" ||
			wire.ConfirmedAt != nil {
			contractFail(t, "refund_object", "unexpected refund projection: %+v", wire)
		}
	})

	t.Run("reused submit returns 200 without location", func(t *testing.T) {
		submit := &refundHTTPSubmitFake{t: t, result: refundHTTPReused(refund.ResultSucceeded)}
		router := refundHTTPNewRouter(t, submit, &refundHTTPQueryFake{})

		recorder := refundHTTPDo(router, refundHTTPRequest(http.MethodPost, refundHTTPPostPath,
			refundHTTPPostBody(strings.ToUpper(refundHTTPPaymentID), refundHTTPOrderNo)))
		wire, _ := refundHTTPAssertSuccess(t, recorder, http.StatusOK)
		if values := recorder.Header().Values("Location"); len(values) != 0 {
			contractFail(t, "refund_location", "200 response must not carry Location, got %q", values)
		}
		if wire.Result != "SUCCEEDED" || wire.ConfirmedAt == nil || *wire.ConfirmedAt != "2026-12-03T04:05:07.123456789Z" {
			contractFail(t, "refund_object", "unexpected confirmed refund projection: %+v", wire)
		}
		if submit.calls != 1 || string(submit.input.PaymentOrderID) != refundHTTPPaymentID {
			contractFail(t, "refund_submit_input", "payment ID was not normalized to the canonical UUID")
		}
	})

	t.Run("submit rejections use reliable classification", func(t *testing.T) {
		cases := []struct {
			name       string
			result     refund.SubmitResult
			wantStatus int
			wantCode   string
			wantNo     string
			wantResult string
		}{
			{
				name:       "same order no bound to another payment",
				result:     refund.SubmitResult{RegistrationDecision: refund.RegistrationDecision{Outcome: refund.RegistrationOrderNoConflict}},
				wantStatus: http.StatusConflict,
				wantCode:   "REFUND_ORDER_NO_CONFLICT",
			},
			{
				name:       "payment absent or not owned",
				result:     refund.SubmitResult{RegistrationDecision: refund.RegistrationDecision{Outcome: refund.RegistrationPaymentNotFound}},
				wantStatus: http.StatusNotFound,
				wantCode:   "PAYMENT_NOT_FOUND",
			},
			{
				name:       "payment not refundable",
				result:     refund.SubmitResult{RegistrationDecision: refund.RegistrationDecision{Outcome: refund.RegistrationPaymentNotRefundable}},
				wantStatus: http.StatusConflict,
				wantCode:   "PAYMENT_NOT_REFUNDABLE",
			},
			{
				name: "unknown or succeeded refund blocks new order",
				result: refund.SubmitResult{RegistrationDecision: refund.RegistrationDecision{
					Outcome: refund.RegistrationBlocked,
					Blocking: &refund.BlockingRefund{
						RefundOrderNo: "R-EXISTING_1",
						Result:        refund.ResultUnknown,
					},
				}},
				wantStatus: http.StatusConflict,
				wantCode:   "REFUND_BLOCKED",
				wantNo:     "R-EXISTING_1",
				wantResult: "UNKNOWN",
			},
		}
		for _, tc := range cases {
			tc := tc
			t.Run(tc.name, func(t *testing.T) {
				submit := &refundHTTPSubmitFake{t: t, result: tc.result}
				router := refundHTTPNewRouter(t, submit, &refundHTTPQueryFake{})
				recorder := refundHTTPDo(router, refundHTTPRequest(http.MethodPost, refundHTTPPostPath,
					refundHTTPPostBody(refundHTTPPaymentID, refundHTTPOrderNo)))
				extra := []string(nil)
				if tc.wantNo != "" {
					extra = []string{"existing_refund_order_no", "existing_refund_result"}
				}
				errorObject := refundHTTPAssertError(t, recorder, tc.wantStatus, tc.wantCode, extra...)
				if tc.wantNo != "" {
					var orderNo, result string
					if err := json.Unmarshal(errorObject["existing_refund_order_no"], &orderNo); err != nil || orderNo != tc.wantNo {
						contractFail(t, "refund_blocked", "existing_refund_order_no mismatch: %q %v", orderNo, err)
					}
					if err := json.Unmarshal(errorObject["existing_refund_result"], &result); err != nil || result != tc.wantResult {
						contractFail(t, "refund_blocked", "existing_refund_result mismatch: %q %v", result, err)
					}
				}
				if submit.calls != 1 {
					contractFail(t, "refund_calls", "Submit calls = %d, want 1", submit.calls)
				}
			})
		}
	})

	t.Run("indeterminate registration never grants 201", func(t *testing.T) {
		t.Run("without reliable read-back is 503", func(t *testing.T) {
			submit := &refundHTTPSubmitFake{t: t, result: refund.SubmitResult{
				RegistrationDecision: refund.RegistrationDecision{Outcome: refund.RegistrationIndeterminate},
				Issues:               refundHTTPIssues(refund.IssueRegistrationIndeterminate),
			}}
			router := refundHTTPNewRouter(t, submit, &refundHTTPQueryFake{})
			recorder := refundHTTPDo(router, refundHTTPRequest(http.MethodPost, refundHTTPPostPath,
				refundHTTPPostBody(refundHTTPPaymentID, refundHTTPOrderNo)))
			refundHTTPAssertError(t, recorder, http.StatusServiceUnavailable, "REFUND_UNAVAILABLE")
			if submit.calls != 1 {
				contractFail(t, "refund_calls", "Submit calls = %d, want 1", submit.calls)
			}
		})

		t.Run("with reliable read-back is 200 and flags indeterminate", func(t *testing.T) {
			order := refundHTTPOrder(refund.ResultUnknown)
			submit := &refundHTTPSubmitFake{t: t, result: refund.SubmitResult{
				RegistrationDecision: refund.RegistrationDecision{
					Outcome: refund.RegistrationIndeterminate,
					Order:   &order,
				},
			}}
			router := refundHTTPNewRouter(t, submit, &refundHTTPQueryFake{})
			recorder := refundHTTPDo(router, refundHTTPRequest(http.MethodPost, refundHTTPPostPath,
				refundHTTPPostBody(refundHTTPPaymentID, refundHTTPOrderNo)))
			refundHTTPAssertSuccess(t, recorder, http.StatusOK, "REFUND_REGISTRATION_INDETERMINATE")
			if values := recorder.Header().Values("Location"); len(values) != 0 {
				contractFail(t, "refund_location", "200 response must not carry Location, got %q", values)
			}
		})
	})

	t.Run("submit port errors map safely", func(t *testing.T) {
		cases := []struct {
			name       string
			err        error
			wantStatus int
			wantCode   string
		}{
			{"invalid input", refund.ErrInvalidInput, http.StatusBadRequest, "INVALID_REQUEST"},
			{"unavailable", refund.ErrUnavailable, http.StatusServiceUnavailable, "REFUND_UNAVAILABLE"},
			{"confirmation indeterminate", refund.ErrConfirmationIndeterminate, http.StatusServiceUnavailable, "REFUND_UNAVAILABLE"},
			{"deadline", context.DeadlineExceeded, http.StatusServiceUnavailable, "REFUND_UNAVAILABLE"},
			{"unexpected", io.ErrUnexpectedEOF, http.StatusInternalServerError, "PROCESSING_ERROR"},
		}
		for _, tc := range cases {
			tc := tc
			t.Run(tc.name, func(t *testing.T) {
				submit := &refundHTTPSubmitFake{t: t, err: tc.err}
				router := refundHTTPNewRouter(t, submit, &refundHTTPQueryFake{})
				recorder := refundHTTPDo(router, refundHTTPRequest(http.MethodPost, refundHTTPPostPath,
					refundHTTPPostBody(refundHTTPPaymentID, refundHTTPOrderNo)))
				refundHTTPAssertError(t, recorder, tc.wantStatus, tc.wantCode)
			})
		}
	})

	t.Run("query returns 200 and uses authenticated identity", func(t *testing.T) {
		submit := &refundHTTPSubmitFake{}
		query := &refundHTTPQueryFake{
			t:      t,
			result: refund.QueryResult{Order: refundHTTPOrder(refund.ResultSucceeded)},
		}
		router := refundHTTPNewRouter(t, submit, query)

		recorder := refundHTTPDo(router, refundHTTPRequest(http.MethodGet,
			refundHTTPByNoPath+refundHTTPOrderNo, nil))
		wire, top := refundHTTPAssertSuccess(t, recorder, http.StatusOK)
		if values := recorder.Header().Values("Location"); len(values) != 0 {
			contractFail(t, "refund_location", "query response must not carry Location, got %q", values)
		}
		if submit.calls != 0 || query.calls != 1 {
			contractFail(t, "refund_calls", "Submit/Query calls = %d/%d, want 0/1", submit.calls, query.calls)
		}
		if query.input.ClientID != refundHTTPClientID || query.input.RefundOrderNo != refundHTTPOrderNo {
			contractFail(t, "refund_query_input", "Query received unexpected input: %+v", query.input)
		}
		if query.requestID == "" || string(query.requestID) != refundHTTPResponseRequestID(t, top) {
			contractFail(t, "refund_request_id", "response request_id does not match the business request ID")
		}
		if wire.Result != "SUCCEEDED" || wire.ConfirmedAt == nil {
			contractFail(t, "refund_object", "unexpected query projection: %+v", wire)
		}
	})

	t.Run("query decodes a path segment exactly once", func(t *testing.T) {
		query := &refundHTTPQueryFake{
			t:      t,
			result: refund.QueryResult{Order: refundHTTPOrder(refund.ResultUnknown)},
		}
		router := refundHTTPNewRouter(t, &refundHTTPSubmitFake{}, query)

		recorder := refundHTTPDo(router, refundHTTPRequest(http.MethodGet,
			refundHTTPByNoPath+"R%2DORDER_01", nil))
		refundHTTPAssertSuccess(t, recorder, http.StatusOK)
		if query.calls != 1 || query.input.RefundOrderNo != refundHTTPOrderNo {
			contractFail(t, "refund_path_decode", "encoded path was not decoded exactly once: calls=%d input=%q", query.calls, query.input.RefundOrderNo)
		}
	})

	t.Run("query rejects invalid path without calling business", func(t *testing.T) {
		cases := []struct {
			name       string
			target     string
			wantStatus int
			wantCode   string
		}{
			{"double_encoded_hyphen", refundHTTPByNoPath + "R%252DORDER_01", http.StatusBadRequest, "INVALID_REQUEST"},
			{"encoded_space", refundHTTPByNoPath + "R%20ORDER_01", http.StatusBadRequest, "INVALID_REQUEST"},
			{"empty_segment", refundHTTPByNoPath, http.StatusNotFound, ""},
			{"over_64_chars", refundHTTPByNoPath + strings.Repeat("A", 65), http.StatusBadRequest, "INVALID_REQUEST"},
			{"query_parameter", refundHTTPByNoPath + refundHTTPOrderNo + "?client_id=other", http.StatusBadRequest, "INVALID_REQUEST"},
			{"unknown_query_marker", refundHTTPByNoPath + refundHTTPOrderNo + "?foo=", http.StatusBadRequest, "INVALID_REQUEST"},
		}
		for _, tc := range cases {
			tc := tc
			t.Run(tc.name, func(t *testing.T) {
				query := &refundHTTPQueryFake{result: refund.QueryResult{Order: refundHTTPOrder(refund.ResultUnknown)}}
				router := refundHTTPNewRouter(t, &refundHTTPSubmitFake{}, query)
				recorder := refundHTTPDo(router, refundHTTPRequest(http.MethodGet, tc.target, nil))
				if tc.wantCode == "" {
					contractAssertStatus(t, recorder, tc.wantStatus)
				} else {
					refundHTTPAssertError(t, recorder, tc.wantStatus, tc.wantCode)
				}
				if query.calls != 0 {
					contractFail(t, "refund_calls", "invalid path reached Query %d times", query.calls)
				}
			})
		}
	})

	t.Run("encoded slash does not enter the route and leaks nothing", func(t *testing.T) {
		query := &refundHTTPQueryFake{result: refund.QueryResult{Order: refundHTTPOrder(refund.ResultSucceeded)}}
		router := refundHTTPNewRouter(t, &refundHTTPSubmitFake{}, query)
		recorder := refundHTTPDo(router, refundHTTPRequest(http.MethodGet,
			refundHTTPByNoPath+"R-ORDER"+refundHTTPLeakCanary+"%2Fextra", nil))
		if recorder.Code != http.StatusNotFound {
			contractFail(t, "refund_path_decode", "encoded slash status = %d, want 404", recorder.Code)
		}
		if query.calls != 0 {
			contractFail(t, "refund_path_decode", "encoded slash reached Query %d times", query.calls)
		}
		refundHTTPAssertNoCanary(t, recorder)
	})

	t.Run("query rejects a non-empty body", func(t *testing.T) {
		query := &refundHTTPQueryFake{result: refund.QueryResult{Order: refundHTTPOrder(refund.ResultUnknown)}}
		router := refundHTTPNewRouter(t, &refundHTTPSubmitFake{}, query)
		recorder := refundHTTPDo(router, refundHTTPRequest(http.MethodGet,
			refundHTTPByNoPath+refundHTTPOrderNo, []byte("x")))
		refundHTTPAssertError(t, recorder, http.StatusBadRequest, "INVALID_REQUEST")
		if query.calls != 0 {
			contractFail(t, "refund_calls", "non-empty body reached Query %d times", query.calls)
		}
	})

	t.Run("query not found is a business 404", func(t *testing.T) {
		query := &refundHTTPQueryFake{t: t, err: refund.ErrNotFound}
		router := refundHTTPNewRouter(t, &refundHTTPSubmitFake{}, query)
		recorder := refundHTTPDo(router, refundHTTPRequest(http.MethodGet,
			refundHTTPByNoPath+refundHTTPOrderNo, nil))
		refundHTTPAssertError(t, recorder, http.StatusNotFound, "REFUND_NOT_FOUND")
		if query.calls != 1 {
			contractFail(t, "refund_calls", "Query calls = %d, want 1", query.calls)
		}
	})

	t.Run("query issues accompany a reliably returned refund", func(t *testing.T) {
		query := &refundHTTPQueryFake{t: t, result: refund.QueryResult{
			Order:  refundHTTPOrder(refund.ResultUnknown),
			Issues: refundHTTPIssues(refund.IssueMockUnavailable),
		}}
		router := refundHTTPNewRouter(t, &refundHTTPSubmitFake{}, query)
		recorder := refundHTTPDo(router, refundHTTPRequest(http.MethodGet,
			refundHTTPByNoPath+refundHTTPOrderNo, nil))
		refundHTTPAssertSuccess(t, recorder, http.StatusOK, "MOCK_REFUND_UNAVAILABLE")
	})

	t.Run("query port errors map safely", func(t *testing.T) {
		cases := []struct {
			name       string
			err        error
			wantStatus int
			wantCode   string
		}{
			{"invalid input", refund.ErrInvalidInput, http.StatusBadRequest, "INVALID_REQUEST"},
			{"unavailable", refund.ErrUnavailable, http.StatusServiceUnavailable, "REFUND_UNAVAILABLE"},
			{"deadline", context.DeadlineExceeded, http.StatusServiceUnavailable, "REFUND_UNAVAILABLE"},
			{"unexpected", io.ErrUnexpectedEOF, http.StatusInternalServerError, "PROCESSING_ERROR"},
		}
		for _, tc := range cases {
			tc := tc
			t.Run(tc.name, func(t *testing.T) {
				query := &refundHTTPQueryFake{t: t, err: tc.err}
				router := refundHTTPNewRouter(t, &refundHTTPSubmitFake{}, query)
				recorder := refundHTTPDo(router, refundHTTPRequest(http.MethodGet,
					refundHTTPByNoPath+refundHTTPOrderNo, nil))
				refundHTTPAssertError(t, recorder, tc.wantStatus, tc.wantCode)
			})
		}
	})

	t.Run("a foreign refund order is never serialized", func(t *testing.T) {
		foreign := refundHTTPOrder(refund.ResultSucceeded)
		foreign.ClientID = "another-client"
		query := &refundHTTPQueryFake{t: t, result: refund.QueryResult{Order: foreign}}
		router := refundHTTPNewRouter(t, &refundHTTPSubmitFake{}, query)
		recorder := refundHTTPDo(router, refundHTTPRequest(http.MethodGet,
			refundHTTPByNoPath+refundHTTPOrderNo, nil))
		refundHTTPAssertError(t, recorder, http.StatusInternalServerError, "PROCESSING_ERROR")
	})

	t.Run("invalid or foreign created order is not 201", func(t *testing.T) {
		cases := []struct {
			name  string
			order *refund.RefundOrder
		}{
			{"missing_order", nil},
			{"foreign_order", func() *refund.RefundOrder {
				order := refundHTTPOrder(refund.ResultUnknown)
				order.ClientID = "another-client"
				return &order
			}()},
			{"invalid_amount", func() *refund.RefundOrder {
				order := refundHTTPOrder(refund.ResultUnknown)
				order.Amount = 0
				return &order
			}()},
		}
		for _, tc := range cases {
			tc := tc
			t.Run(tc.name, func(t *testing.T) {
				submit := &refundHTTPSubmitFake{t: t, result: refund.SubmitResult{
					RegistrationDecision: refund.RegistrationDecision{
						Outcome: refund.RegistrationCreated,
						Order:   tc.order,
					},
				}}
				router := refundHTTPNewRouter(t, submit, &refundHTTPQueryFake{})
				recorder := refundHTTPDo(router, refundHTTPRequest(http.MethodPost, refundHTTPPostPath,
					refundHTTPPostBody(refundHTTPPaymentID, refundHTTPOrderNo)))
				refundHTTPAssertError(t, recorder, http.StatusInternalServerError, "PROCESSING_ERROR")
				if values := recorder.Header().Values("Location"); len(values) != 0 {
					contractFail(t, "refund_location", "failed response must not carry Location")
				}
			})
		}
	})
}

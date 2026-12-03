package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gin-gonic/gin"

	"payment-hub/internal/payment"
	"payment-hub/internal/refund"
)

// RefundSubmitter is the narrow business port used by POST /api/v1/refunds.
// The HTTP layer must not depend on a concrete refund implementation.
type RefundSubmitter interface {
	Submit(context.Context, payment.RequestID, refund.SubmitInput) (refund.SubmitResult, error)
}

// RefundQuerier is the narrow business port used by
// GET /api/v1/refunds/by-order-no/{refund_order_no}. The HTTP layer must not
// depend on a concrete query implementation.
type RefundQuerier interface {
	Query(context.Context, payment.RequestID, refund.QueryInput) (refund.QueryResult, error)
}

var (
	errRefundRoutesNilRouter    = errors.New("httpapi: nil router")
	errRefundRoutesNilSubmitter = errors.New("httpapi: nil refund submitter")
	errRefundRoutesNilQuerier   = errors.New("httpapi: nil refund querier")
)

const (
	refundErrorCodeInvalidRequest    = "INVALID_REQUEST"
	refundErrorCodeRefundNotFound    = "REFUND_NOT_FOUND"
	refundErrorCodePaymentNotFound   = "PAYMENT_NOT_FOUND"
	refundErrorCodeOrderNoConflict   = "REFUND_ORDER_NO_CONFLICT"
	refundErrorCodeNotRefundable     = "PAYMENT_NOT_REFUNDABLE"
	refundErrorCodeRefundBlocked     = "REFUND_BLOCKED"
	refundErrorCodeRefundUnavailable = "REFUND_UNAVAILABLE"
	refundErrorCodeProcessingError   = "PROCESSING_ERROR"
	refundLocationPathPrefix         = "/api/v1/refunds/by-order-no/"
	refundSubmitPath                 = "/refunds"
	refundQueryByOrderNoPath         = "/refunds/by-order-no/:refund_order_no"
)

var refundErrorMessages = map[string]string{
	refundErrorCodeInvalidRequest:    "invalid request",
	refundErrorCodeRefundNotFound:    "refund not found",
	refundErrorCodePaymentNotFound:   "payment not found",
	refundErrorCodeOrderNoConflict:   "refund order number conflict",
	refundErrorCodeNotRefundable:     "payment not refundable",
	refundErrorCodeRefundBlocked:     "refund blocked",
	refundErrorCodeRefundUnavailable: "refund unavailable",
	refundErrorCodeProcessingError:   "processing error",
}

var refundIssueMessages = map[refund.Issue]string{
	refund.IssueRegistrationIndeterminate: "refund registration indeterminate",
	refund.IssueMockUnavailable:           "mock refund unavailable",
	refund.IssueMockResultInvalid:         "mock refund result invalid",
	refund.IssueConfirmationUnavailable:   "refund confirmation unavailable",
}

type refundHandlers struct {
	submit RefundSubmitter
	query  RefundQuerier
}

type refundSubmitRequest struct {
	paymentOrderID payment.PaymentOrderID
	refundOrderNo  string
}

type refundEnvelope struct {
	RequestID string                `json:"request_id"`
	Refund    *refundOrderResponse  `json:"refund,omitempty"`
	Issues    []refundIssueResponse `json:"issues,omitempty"`
	Error     *refundErrorResponse  `json:"error,omitempty"`
}

type refundOrderResponse struct {
	RefundID      string  `json:"refund_id"`
	PaymentID     string  `json:"payment_id"`
	RefundOrderNo string  `json:"refund_order_no"`
	Amount        int64   `json:"amount"`
	Currency      string  `json:"currency"`
	Result        string  `json:"result"`
	RegisteredAt  string  `json:"registered_at"`
	ConfirmedAt   *string `json:"confirmed_at"`
}

type refundIssueResponse struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

type refundErrorResponse struct {
	Code                  string  `json:"code"`
	Message               string  `json:"message"`
	ExistingRefundOrderNo *string `json:"existing_refund_order_no,omitempty"`
	ExistingRefundResult  *string `json:"existing_refund_result,omitempty"`
}

// RegisterRefundRoutes mounts exactly the two refund contract business
// endpoints. It fails closed on a nil router, invalid authentication
// configuration, or a nil business dependency. Parsing, authentication, and
// response projection reuse the payment boundary implementations; the handlers
// call only the supplied business interfaces and never access storage or the
// Mock channel directly.
func RegisterRefundRoutes(router *gin.Engine, cfg AuthConfig, submit RefundSubmitter, query RefundQuerier) error {
	if router == nil {
		return errRefundRoutesNilRouter
	}
	if submit == nil {
		return errRefundRoutesNilSubmitter
	}
	if query == nil {
		return errRefundRoutesNilQuerier
	}
	middleware, err := NewAuthMiddleware(cfg)
	if err != nil {
		return err
	}

	handlers := refundHandlers{submit: submit, query: query}
	group := router.Group("/api/v1")
	group.Use(middleware)
	group.POST(refundSubmitPath, handlers.submitRefund)
	group.GET(refundQueryByOrderNoPath, handlers.queryRefundByOrderNo)
	return nil
}

func (h refundHandlers) submitRefund(c *gin.Context) {
	clientID, ok := ClientID(c)
	if !ok {
		authAbortUnauthorized(c)
		return
	}
	input, status := parseRefundSubmitRequest(c)
	if status != 0 {
		refundWriteError(c, status, refundErrorCodeInvalidRequest)
		return
	}
	requestID := RequestID(c)
	result, err := h.submit.Submit(c.Request.Context(), requestID, refund.SubmitInput{
		ClientID:       clientID,
		RefundOrderNo:  input.refundOrderNo,
		PaymentOrderID: input.paymentOrderID,
	})
	if err != nil {
		refundWriteSubmitError(c, err)
		return
	}
	refundWriteSubmitResult(c, requestID, clientID, result)
}

func (h refundHandlers) queryRefundByOrderNo(c *gin.Context) {
	clientID, ok := ClientID(c)
	if !ok {
		authAbortUnauthorized(c)
		return
	}
	refundOrderNo, ok := parseRefundOrderNoRequest(c)
	if !ok {
		refundWriteError(c, http.StatusBadRequest, refundErrorCodeInvalidRequest)
		return
	}
	requestID := RequestID(c)
	result, err := h.query.Query(c.Request.Context(), requestID, refund.QueryInput{
		ClientID:      clientID,
		RefundOrderNo: refundOrderNo,
	})
	if err != nil {
		refundWriteQueryError(c, err)
		return
	}
	refundWriteRefund(c, http.StatusOK, requestID, clientID, result.Order, result.Issues, false)
}

func parseRefundSubmitRequest(c *gin.Context) (refundSubmitRequest, int) {
	var zero refundSubmitRequest
	if c == nil || c.Request == nil {
		return zero, http.StatusBadRequest
	}
	if !paymentRequestHasJSONMediaType(c.Request) {
		return zero, http.StatusUnsupportedMediaType
	}
	if !paymentRequestHasIdentityEncoding(c.Request) {
		return zero, http.StatusUnsupportedMediaType
	}
	body, status := readPaymentBody(c.Request)
	if status != 0 {
		return zero, status
	}
	if !paymentRequestQueryEmpty(c.Request) {
		return zero, http.StatusBadRequest
	}
	if !utf8.Valid(body) {
		return zero, http.StatusBadRequest
	}
	return parseRefundSubmitJSON(body)
}

func parseRefundSubmitJSON(body []byte) (refundSubmitRequest, int) {
	var zero refundSubmitRequest
	decoder := json.NewDecoder(bytes.NewReader(body))
	token, err := decoder.Token()
	if err != nil {
		return zero, http.StatusBadRequest
	}
	opening, ok := token.(json.Delim)
	if !ok || opening != '{' {
		return zero, http.StatusBadRequest
	}
	seen := make(map[string]bool, 2)
	var input refundSubmitRequest
	for decoder.More() {
		keyToken, err := decoder.Token()
		if err != nil {
			return zero, http.StatusBadRequest
		}
		key, ok := keyToken.(string)
		if !ok || seen[key] {
			return zero, http.StatusBadRequest
		}
		seen[key] = true
		valueToken, err := decoder.Token()
		if err != nil {
			return zero, http.StatusBadRequest
		}
		value, ok := valueToken.(string)
		if !ok {
			return zero, http.StatusBadRequest
		}
		switch key {
		case "payment_id":
			input.paymentOrderID = payment.PaymentOrderID(value)
		case "refund_order_no":
			input.refundOrderNo = value
		default:
			return zero, http.StatusBadRequest
		}
	}
	closing, err := decoder.Token()
	if err != nil {
		return zero, http.StatusBadRequest
	}
	closingDelim, ok := closing.(json.Delim)
	if !ok || closingDelim != '}' {
		return zero, http.StatusBadRequest
	}
	if len(seen) != 2 || !seen["payment_id"] || !seen["refund_order_no"] {
		return zero, http.StatusBadRequest
	}
	if _, err := decoder.Token(); err != io.EOF {
		return zero, http.StatusBadRequest
	}
	if refund.ValidatePaymentOrderID(input.paymentOrderID) != nil {
		return zero, http.StatusBadRequest
	}
	if refund.ValidateRefundOrderNo(input.refundOrderNo) != nil {
		return zero, http.StatusBadRequest
	}
	// The payment ID is a Hub UUID. Accept either hex case on input, but pass
	// the canonical lower-case form shared with the payment boundary.
	input.paymentOrderID = payment.PaymentOrderID(strings.ToLower(string(input.paymentOrderID)))
	return input, 0
}

func parseRefundOrderNoRequest(c *gin.Context) (string, bool) {
	if c == nil || c.Request == nil {
		return "", false
	}
	if !paymentRequestQueryEmpty(c.Request) {
		return "", false
	}
	// c.Param is the route segment after net/http decoded the escaped path
	// once (or after Gin's single configured decode). It must not be unescaped
	// again here: a double-encoded value has to stay invalid instead of being
	// accepted as a second decoding.
	refundOrderNo := c.Param("refund_order_no")
	if refund.ValidateRefundOrderNo(refundOrderNo) != nil {
		return "", false
	}
	empty, ok := paymentRequestBodyEmpty(c.Request)
	if !ok || !empty {
		return "", false
	}
	return refundOrderNo, true
}

func refundWriteSubmitResult(c *gin.Context, requestID payment.RequestID, clientID string, result refund.SubmitResult) {
	switch result.Outcome {
	case refund.RegistrationCreated:
		if result.Order == nil {
			refundWriteError(c, http.StatusInternalServerError, refundErrorCodeProcessingError)
			return
		}
		refundWriteRefund(c, http.StatusCreated, requestID, clientID, *result.Order, result.Issues, true)
	case refund.RegistrationReused:
		if result.Order == nil {
			refundWriteError(c, http.StatusInternalServerError, refundErrorCodeProcessingError)
			return
		}
		refundWriteRefund(c, http.StatusOK, requestID, clientID, *result.Order, result.Issues, false)
	case refund.RegistrationIndeterminate:
		if result.Order == nil {
			refundWriteError(c, http.StatusServiceUnavailable, refundErrorCodeRefundUnavailable)
			return
		}
		issues := refundIssuesWith(result.Issues, refund.IssueRegistrationIndeterminate)
		refundWriteRefund(c, http.StatusOK, requestID, clientID, *result.Order, issues, false)
	case refund.RegistrationOrderNoConflict:
		refundWriteError(c, http.StatusConflict, refundErrorCodeOrderNoConflict)
	case refund.RegistrationPaymentNotFound:
		refundWriteError(c, http.StatusNotFound, refundErrorCodePaymentNotFound)
	case refund.RegistrationPaymentNotRefundable:
		refundWriteError(c, http.StatusConflict, refundErrorCodeNotRefundable)
	case refund.RegistrationBlocked:
		if !refundValidBlocking(result.Blocking) {
			refundWriteError(c, http.StatusInternalServerError, refundErrorCodeProcessingError)
			return
		}
		refundWriteBlocked(c, result.Blocking)
	default:
		refundWriteError(c, http.StatusInternalServerError, refundErrorCodeProcessingError)
	}
}

func refundValidBlocking(blocking *refund.BlockingRefund) bool {
	if blocking == nil {
		return false
	}
	if refund.ValidateRefundOrderNo(blocking.RefundOrderNo) != nil {
		return false
	}
	switch blocking.Result {
	case refund.ResultUnknown, refund.ResultSucceeded:
		return true
	default:
		return false
	}
}

func refundWriteRefund(c *gin.Context, status int, requestID payment.RequestID, clientID string, order refund.RefundOrder, issues []refund.Issue, created bool) {
	responseOrder, ok := refundOrderResponseFor(order, clientID)
	if !ok {
		refundWriteError(c, http.StatusInternalServerError, refundErrorCodeProcessingError)
		return
	}
	location := ""
	if created {
		location = refundLocationPathPrefix + url.PathEscape(responseOrder.RefundOrderNo)
	}
	envelope := refundEnvelope{
		RequestID: string(requestID),
		Refund:    &responseOrder,
		Issues:    refundIssueResponses(issues),
	}
	paymentWriteJSON(c, status, envelope, location)
}

func refundWriteBlocked(c *gin.Context, blocking *refund.BlockingRefund) {
	orderNo := blocking.RefundOrderNo
	result := string(blocking.Result)
	envelope := refundEnvelope{
		RequestID: string(RequestID(c)),
		Error: &refundErrorResponse{
			Code:                  refundErrorCodeRefundBlocked,
			Message:               refundErrorMessage(refundErrorCodeRefundBlocked),
			ExistingRefundOrderNo: &orderNo,
			ExistingRefundResult:  &result,
		},
	}
	paymentWriteJSON(c, http.StatusConflict, envelope, "")
}

func refundWriteSubmitError(c *gin.Context, err error) {
	switch {
	case errors.Is(err, refund.ErrInvalidInput):
		refundWriteError(c, http.StatusBadRequest, refundErrorCodeInvalidRequest)
	case errors.Is(err, refund.ErrNotFound):
		refundWriteError(c, http.StatusNotFound, refundErrorCodePaymentNotFound)
	case errors.Is(err, refund.ErrUnavailable),
		errors.Is(err, refund.ErrConfirmationIndeterminate),
		errors.Is(err, context.DeadlineExceeded),
		errors.Is(err, context.Canceled):
		refundWriteError(c, http.StatusServiceUnavailable, refundErrorCodeRefundUnavailable)
	default:
		refundWriteError(c, http.StatusInternalServerError, refundErrorCodeProcessingError)
	}
}

func refundWriteQueryError(c *gin.Context, err error) {
	switch {
	case errors.Is(err, refund.ErrInvalidInput):
		refundWriteError(c, http.StatusBadRequest, refundErrorCodeInvalidRequest)
	case errors.Is(err, refund.ErrNotFound):
		refundWriteError(c, http.StatusNotFound, refundErrorCodeRefundNotFound)
	case errors.Is(err, refund.ErrUnavailable),
		errors.Is(err, refund.ErrConfirmationIndeterminate),
		errors.Is(err, context.DeadlineExceeded),
		errors.Is(err, context.Canceled):
		refundWriteError(c, http.StatusServiceUnavailable, refundErrorCodeRefundUnavailable)
	default:
		refundWriteError(c, http.StatusInternalServerError, refundErrorCodeProcessingError)
	}
}

func refundWriteError(c *gin.Context, status int, code string) {
	envelope := refundEnvelope{
		RequestID: string(RequestID(c)),
		Error: &refundErrorResponse{
			Code:    code,
			Message: refundErrorMessage(code),
		},
	}
	paymentWriteJSON(c, status, envelope, "")
}

func refundOrderResponseFor(order refund.RefundOrder, clientID string) (refundOrderResponse, bool) {
	if order.ClientID != clientID {
		return refundOrderResponse{}, false
	}
	if refund.ValidateRefundOrder(order) != nil {
		return refundOrderResponse{}, false
	}

	var confirmedAt *string
	if order.ConfirmedAt != nil {
		value := order.ConfirmedAt.UTC().Format(time.RFC3339Nano)
		confirmedAt = &value
	}
	return refundOrderResponse{
		RefundID:      strings.ToLower(string(order.ID)),
		PaymentID:     strings.ToLower(string(order.PaymentOrderID)),
		RefundOrderNo: order.RefundOrderNo,
		Amount:        order.Amount,
		Currency:      order.Currency,
		Result:        string(order.Result),
		RegisteredAt:  order.RegisteredAt.UTC().Format(time.RFC3339Nano),
		ConfirmedAt:   confirmedAt,
	}, true
}

func refundIssueResponses(issues []refund.Issue) []refundIssueResponse {
	if len(issues) == 0 {
		return nil
	}
	responses := make([]refundIssueResponse, 0, len(issues))
	seen := make(map[refund.Issue]bool, len(issues))
	for _, issue := range issues {
		message, ok := refundIssueMessages[issue]
		if !ok || seen[issue] {
			continue
		}
		seen[issue] = true
		responses = append(responses, refundIssueResponse{Code: string(issue), Message: message})
	}
	if len(responses) == 0 {
		return nil
	}
	return responses
}

func refundIssuesWith(issues []refund.Issue, issue refund.Issue) []refund.Issue {
	combined := append([]refund.Issue(nil), issues...)
	for _, existing := range combined {
		if existing == issue {
			return combined
		}
	}
	return append(combined, issue)
}

func refundErrorMessage(code string) string {
	if message, ok := refundErrorMessages[code]; ok {
		return message
	}
	return refundErrorMessages[refundErrorCodeProcessingError]
}

//go:build integration

package tests

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"payment-hub/internal/payment"
	"payment-hub/internal/refund"
)

// refundRecoveryRequireRefund validates one recovery response without ever
// retaining or printing the raw response body. The caller supplies the closed
// issue set for this request.
func refundRecoveryRequireRefund(t *testing.T, response *http.Response, body []byte, wantStatus int, wantID, paymentID, orderNo string, amount int64, currency string, wantResult refund.Result, wantIssues []refund.Issue) refundHTTPRefund {
	t.Helper()
	if response == nil {
		t.Fatal("refund recovery: refund response is nil")
	}
	if response.StatusCode != wantStatus {
		t.Fatalf("refund recovery: refund response status mismatch: got %d want %d", response.StatusCode, wantStatus)
	}
	if !strings.HasPrefix(response.Header.Get("Content-Type"), "application/json") {
		t.Fatal("refund recovery: refund response content type mismatch")
	}
	if !strings.Contains(response.Header.Get("Cache-Control"), "no-store") {
		t.Fatal("refund recovery: refund response cache policy mismatch")
	}
	envelope := refundParseEnvelope(t, body)
	if envelope.RequestID == "" || payment.ValidateUUIDv4(envelope.RequestID) != nil {
		t.Fatal("refund recovery: refund response request_id mismatch")
	}
	if envelope.Refund == nil || envelope.Error != nil {
		t.Fatal("refund recovery: refund response envelope mismatch")
	}
	if len(envelope.Issues) != len(wantIssues) {
		t.Fatalf("refund recovery: refund issue count = %d want %d", len(envelope.Issues), len(wantIssues))
	}
	for index, issue := range envelope.Issues {
		if issue.Code != string(wantIssues[index]) || issue.Message == "" {
			t.Fatalf("refund recovery: refund issue %d mismatch", index)
		}
	}
	got := *envelope.Refund
	if err := payment.ValidateUUIDv4(got.RefundID); err != nil {
		t.Fatal("refund recovery: refund_id is not UUIDv4")
	}
	if err := payment.ValidateUUIDv4(got.PaymentID); err != nil {
		t.Fatal("refund recovery: refund payment_id is not UUIDv4")
	}
	if got.RefundID != wantID {
		t.Fatal("refund recovery: refund_id mismatch")
	}
	if got.PaymentID != paymentID || got.RefundOrderNo != orderNo {
		t.Fatal("refund recovery: refund identity mismatch")
	}
	if got.Amount != amount || got.Currency != currency {
		t.Fatal("refund recovery: refund amount or currency mismatch")
	}
	if got.Result != string(wantResult) {
		t.Fatalf("refund recovery: refund result mismatch: got %s want %s", got.Result, wantResult)
	}
	us1RequireRFC3339Z(t, got.RegisteredAt)
	switch refund.Result(got.Result) {
	case refund.ResultUnknown:
		if got.ConfirmedAt != nil {
			t.Fatal("refund recovery: unknown refund unexpectedly carried confirmed_at")
		}
	case refund.ResultSucceeded, refund.ResultFailed:
		if got.ConfirmedAt == nil {
			t.Fatal("refund recovery: confirmed refund lacks confirmed_at")
		}
		us1RequireRFC3339Z(t, *got.ConfirmedAt)
	default:
		t.Fatal("refund recovery: refund result is not a contract value")
	}
	if wantStatus == http.StatusCreated {
		wantLocation := "/api/v1/refunds/by-order-no/" + url.PathEscape(orderNo)
		if response.Header.Get("Location") != wantLocation {
			t.Fatal("refund recovery: created refund Location mismatch")
		}
	} else if response.Header.Get("Location") != "" {
		t.Fatal("refund recovery: non-created refund response unexpectedly carried Location")
	}
	return got
}

// refundRecoveryRequireFacts checks the two independently persisted facts plus
// the committed registration count. effects always means committed successful
// Mock refund rows, never a count of Mock invocations.
func refundRecoveryRequireFacts(t *testing.T, f refundFixture, refundID, paymentID, orderNo string, amount int64, registered bool, mockResult *refund.Result, hubResult refund.Result, effects int) {
	t.Helper()
	if !registered {
		if fact, found := f.readRefund(t, refundID); found {
			t.Fatalf("refund recovery: unexpected refund row %s", fact.id)
		}
		if fact, found := f.readRefundByOrderNo(t, f.clientA, orderNo); found {
			t.Fatalf("refund recovery: unexpected refund binding %s", fact.id)
		}
		registeredCount, effectCount := f.countRefundFacts(t, paymentID)
		totalMock, succeededMock := f.countMockRefundFacts(t, paymentID)
		if registeredCount != 0 || effectCount != 0 || totalMock != 0 || succeededMock != 0 {
			t.Fatalf("refund recovery: rollback left facts: registered=%d effects=%d mock=%d succeeded=%d",
				registeredCount, effectCount, totalMock, succeededMock)
		}
		return
	}

	fact, found := f.readRefund(t, refundID)
	if !found {
		t.Fatal("refund recovery: expected refund row is missing")
	}
	if fact.id != refundID || fact.client != f.clientA || fact.paymentID != paymentID ||
		fact.orderNo != orderNo || fact.amount != amount || fact.currency != "CNY" ||
		fact.result != string(hubResult) {
		t.Fatal("refund recovery: persisted refund fact mismatch")
	}
	if fact.registeredAt.IsZero() || fact.registeredAt.Location() != time.UTC {
		t.Fatal("refund recovery: persisted registered_at is not UTC")
	}
	if hubResult == refund.ResultUnknown {
		if fact.confirmedAt != nil {
			t.Fatal("refund recovery: unknown refund unexpectedly has confirmed_at")
		}
	} else if fact.confirmedAt == nil || fact.confirmedAt.Location() != time.UTC {
		t.Fatal("refund recovery: terminal refund lacks UTC confirmed_at")
	}

	registeredCount, effectCount := f.countRefundFacts(t, paymentID)
	if registeredCount != 1 || effectCount != effects {
		t.Fatalf("refund recovery: registered/effects = %d/%d want 1/%d", registeredCount, effectCount, effects)
	}
	totalMock, succeededMock := f.countMockRefundFacts(t, paymentID)
	if mockResult == nil {
		if totalMock != 0 || succeededMock != 0 {
			t.Fatalf("refund recovery: unexpected Mock facts: total=%d succeeded=%d", totalMock, succeededMock)
		}
		if _, found := f.readMockRefundFact(t, refundID); found {
			t.Fatal("refund recovery: unexpected Mock terminal fact")
		}
		return
	}
	mockFact, found := f.readMockRefundFact(t, refundID)
	if !found {
		t.Fatal("refund recovery: expected Mock terminal fact is missing")
	}
	if mockFact.refundID != refundID || mockFact.paymentID != paymentID ||
		mockFact.amount != amount || mockFact.currency != "CNY" ||
		mockFact.result != string(*mockResult) || mockFact.decidedAt.IsZero() ||
		mockFact.decidedAt.Location() != time.UTC {
		t.Fatal("refund recovery: persisted Mock terminal fact mismatch")
	}
	wantSucceeded := 0
	if *mockResult == refund.ResultSucceeded {
		wantSucceeded = 1
	}
	if totalMock != 1 || succeededMock != wantSucceeded {
		t.Fatalf("refund recovery: Mock facts total/succeeded = %d/%d want 1/%d", totalMock, succeededMock, wantSucceeded)
	}
}

func refundRecoveryResultPtr(result refund.Result) *refund.Result {
	return &result
}

// refundRecoveryStartDroppedResponseProxy forwards one real HTTP request to the
// target Hub, reads the complete response and discards it, then closes the
// client connection without writing any response bytes. The caller therefore
// knows the Hub completed its response, while the client sees transport loss.
// This is a business-response loss, never a PostgreSQL commit-receipt fault.
func refundRecoveryStartDroppedResponseProxy(t *testing.T, target string) (string, <-chan error) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal("refund recovery: response-drop proxy listen failed")
	}
	t.Cleanup(func() { _ = listener.Close() })
	done := make(chan error, 1)
	go func() {
		defer close(done)
		conn, err := listener.Accept()
		if err != nil {
			done <- err
			return
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(us1RequestBudget))
		request, err := http.ReadRequest(bufio.NewReader(conn))
		if err != nil {
			done <- err
			return
		}
		upstream, err := net.DialTimeout("tcp", target, us1RequestBudget)
		if err != nil {
			done <- err
			return
		}
		defer upstream.Close()
		_ = upstream.SetDeadline(time.Now().Add(us1RequestBudget))
		if err := request.Write(upstream); err != nil {
			done <- err
			return
		}
		response, err := http.ReadResponse(bufio.NewReader(upstream), request)
		if err != nil {
			done <- err
			return
		}
		if _, err := io.Copy(io.Discard, response.Body); err != nil {
			_ = response.Body.Close()
			done <- err
			return
		}
		if err := response.Body.Close(); err != nil {
			done <- err
			return
		}
		// Deliberately write nothing back to the client.
		done <- nil
	}()
	return listener.Addr().String(), done
}

type refundRecoveryGetResult struct {
	response *http.Response
	body     []byte
	err      error
}

func refundRecoveryStartGet(ctx context.Context, addr, apiKey, orderNo string) <-chan refundRecoveryGetResult {
	result := make(chan refundRecoveryGetResult, 1)
	go func() {
		response, body, err := refundGet(ctx, addr, apiKey, orderNo)
		result <- refundRecoveryGetResult{response: response, body: body, err: err}
	}()
	return result
}

func refundRecoveryAwaitGet(t *testing.T, result <-chan refundRecoveryGetResult) refundRecoveryGetResult {
	t.Helper()
	timer := time.NewTimer(2 * us1RequestBudget)
	defer timer.Stop()
	select {
	case get := <-result:
		return get
	case <-timer.C:
		t.Fatal("refund recovery: query did not finish within the extended budget")
		return refundRecoveryGetResult{}
	}
}

type refundRecoveryPostResult struct {
	response *http.Response
	body     []byte
	err      error
}

func refundRecoveryStartPost(ctx context.Context, addr, apiKey, paymentID, orderNo string) <-chan refundRecoveryPostResult {
	result := make(chan refundRecoveryPostResult, 1)
	go func() {
		response, body, err := refundPost(ctx, addr, apiKey, paymentID, orderNo)
		result <- refundRecoveryPostResult{response: response, body: body, err: err}
	}()
	return result
}

func refundRecoveryAwaitPost(t *testing.T, result <-chan refundRecoveryPostResult) refundRecoveryPostResult {
	t.Helper()
	timer := time.NewTimer(us1RequestBudget)
	defer timer.Stop()
	select {
	case post := <-result:
		return post
	case <-timer.C:
		t.Fatal("refund recovery: request did not finish within budget")
		return refundRecoveryPostResult{}
	}
}

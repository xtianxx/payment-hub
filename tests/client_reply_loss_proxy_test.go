package tests

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"payment-hub/internal/payment"
)

const (
	clientReplyLossProxySchema       = "payment-hub.k6-client-reply-loss.proxy.v1"
	clientReplyLossMaxRequestBytes   = 1 << 20
	clientReplyLossMaxResponseBytes  = 4 << 20
	clientReplyLossResetErrorCode    = 1220
	clientReplyLossProxyReadDeadline = 3 * time.Second
	clientReplyLossPaymentsPath      = "/api/v1/payments"
)

// clientReplyLossProxyExchange is one redacted proxy observation. It never
// contains Authorization, API keys, raw request/response bodies, or arbitrary
// error text. Business identifiers are retained only when the response is the
// expected target and the identifiers passed local UUID/target checks.
type clientReplyLossProxyExchange struct {
	Index                int       `json:"index"`
	Target               bool      `json:"target"`
	Method               string    `json:"method"`
	Path                 string    `json:"path"`
	Swallowed            bool      `json:"swallowed"`
	UpstreamStatus       int       `json:"upstream_status"`
	UpstreamContentType  string    `json:"upstream_content_type,omitempty"`
	UpstreamBodyBytes    int64     `json:"upstream_body_bytes"`
	UpstreamBodySHA256   string    `json:"upstream_body_sha256,omitempty"`
	UpstreamBodyComplete bool      `json:"upstream_body_complete"`
	UpstreamParseOK      bool      `json:"upstream_parse_ok"`
	UpstreamRequestID    string    `json:"upstream_request_id,omitempty"`
	UpstreamPaymentID    string    `json:"upstream_payment_id,omitempty"`
	UpstreamOrderNo      string    `json:"upstream_business_order_no,omitempty"`
	UpstreamAmount       *int64    `json:"upstream_amount,omitempty"`
	UpstreamCurrency     string    `json:"upstream_currency,omitempty"`
	UpstreamResult       string    `json:"upstream_result,omitempty"`
	UpstreamConfirmedAt  bool      `json:"upstream_confirmed_at"`
	DownstreamStatus     int       `json:"downstream_status"`
	DownstreamBodyBytes  int64     `json:"downstream_body_bytes"`
	Hijacked             bool      `json:"hijacked"`
	Closed               bool      `json:"closed"`
	Failure              string    `json:"failure,omitempty"`
	StartedAt            time.Time `json:"started_at"`
	ResponseAt           time.Time `json:"response_at"`
}

type clientReplyLossProxyAudit struct {
	Schema         string                         `json:"schema"`
	UpstreamURL    string                         `json:"upstream_url"`
	TargetOrderNo  string                         `json:"target_order_no"`
	SwallowedCount int                            `json:"swallowed_count"`
	Exchanges      []clientReplyLossProxyExchange `json:"exchanges"`
}

// clientReplyLossProxy is an HTTP/1.1 loopback proxy with exactly one
// one-shot behaviour: for the first real 201 response to the configured target
// order it reads the complete upstream response, records only redacted facts,
// and then resets the client connection without writing a single response byte.
// All other requests and all non-201 responses are forwarded verbatim.
type clientReplyLossProxy struct {
	upstream *url.URL
	target   string
	client   *http.Client
	server   *http.Server
	listener net.Listener

	mu             sync.Mutex
	swallowed      bool
	swallowedCount int
	nextIndex      uint64
	exchanges      []clientReplyLossProxyExchange
}

func newClientReplyLossProxy(upstreamURL, targetOrderNo string) (*clientReplyLossProxy, error) {
	if payment.ValidateBusinessOrderNo(targetOrderNo) != nil {
		return nil, errors.New("client reply loss proxy: invalid target order")
	}
	parsed, err := url.Parse(upstreamURL)
	if err != nil || parsed.Scheme != "http" || parsed.Host == "" ||
		parsed.User != nil || parsed.Path != "" || parsed.RawQuery != "" || parsed.Fragment != "" {
		return nil, errors.New("client reply loss proxy: upstream must be a fixed loopback http origin")
	}
	host, port, err := net.SplitHostPort(parsed.Host)
	if err != nil || port == "" {
		return nil, errors.New("client reply loss proxy: upstream lacks a loopback port")
	}
	ip := net.ParseIP(host)
	if ip == nil || !ip.IsLoopback() {
		return nil, errors.New("client reply loss proxy: upstream is not loopback")
	}
	upstream := &url.URL{Scheme: "http", Host: net.JoinHostPort(ip.String(), port)}
	transport := &http.Transport{
		Proxy:                 nil,
		DialContext:           (&net.Dialer{Timeout: 3 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		DisableKeepAlives:     true,
		DisableCompression:    true,
		ForceAttemptHTTP2:     false,
		MaxIdleConns:          1,
		IdleConnTimeout:       30 * time.Second,
		TLSHandshakeTimeout:   3 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	}
	return &clientReplyLossProxy{
		upstream: upstream,
		target:   targetOrderNo,
		client: &http.Client{
			Transport: transport,
			Timeout:   10 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}, nil
}

func (p *clientReplyLossProxy) Start() error {
	if p == nil {
		return errors.New("client reply loss proxy: nil proxy")
	}
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return err
	}
	p.listener = listener
	p.server = &http.Server{
		Handler:           http.HandlerFunc(p.handle),
		ReadHeaderTimeout: 5 * time.Second,
	}
	go func() {
		_ = p.server.Serve(listener)
	}()
	return nil
}

func (p *clientReplyLossProxy) Addr() string {
	if p == nil || p.listener == nil {
		return ""
	}
	return p.listener.Addr().String()
}

func (p *clientReplyLossProxy) Close() error {
	if p == nil {
		return nil
	}
	if p.server == nil {
		return nil
	}
	err := p.server.Close()
	p.client.CloseIdleConnections()
	return err
}

func (p *clientReplyLossProxy) Snapshot() clientReplyLossProxyAudit {
	if p == nil {
		return clientReplyLossProxyAudit{}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	exchanges := make([]clientReplyLossProxyExchange, len(p.exchanges))
	copy(exchanges, p.exchanges)
	// Indexes are reserved on request arrival, but exchanges are appended only
	// after their evidence is complete (for example, after Close records
	// Closed/Failure). A retry can therefore finish recording before the
	// swallowed request; sort by arrival index so evidence order stays stable.
	sort.Slice(exchanges, func(i, j int) bool {
		return exchanges[i].Index < exchanges[j].Index
	})
	upstream := ""
	if p.upstream != nil {
		upstream = p.upstream.String()
	}
	return clientReplyLossProxyAudit{
		Schema:         clientReplyLossProxySchema,
		UpstreamURL:    upstream,
		TargetOrderNo:  p.target,
		SwallowedCount: p.swallowedCount,
		Exchanges:      exchanges,
	}
}

func (p *clientReplyLossProxy) record(exchange clientReplyLossProxyExchange) {
	p.mu.Lock()
	p.exchanges = append(p.exchanges, exchange)
	p.mu.Unlock()
}

func (p *clientReplyLossProxy) handle(w http.ResponseWriter, r *http.Request) {
	started := time.Now().UTC()
	exchange := clientReplyLossProxyExchange{
		Index:     int(atomic.AddUint64(&p.nextIndex, 1)),
		Method:    clientReplyLossSafeMethod(r.Method),
		Path:      clientReplyLossSafePath(r.URL.Path),
		StartedAt: started,
	}

	body, err := io.ReadAll(io.LimitReader(r.Body, clientReplyLossMaxRequestBytes+1))
	if err != nil || int64(len(body)) > clientReplyLossMaxRequestBytes {
		exchange.Failure = "request_body"
		p.record(exchange)
		http.Error(w, "request body unavailable", http.StatusBadRequest)
		return
	}
	exchange.Target = p.isTarget(r, body)

	upstreamRequest, err := http.NewRequestWithContext(
		r.Context(), r.Method, p.upstream.String()+r.URL.RequestURI(), bytes.NewReader(body),
	)
	if err != nil {
		exchange.Failure = "upstream_request"
		p.record(exchange)
		http.Error(w, "upstream request unavailable", http.StatusBadGateway)
		return
	}
	copyClientReplyLossRequestHeaders(upstreamRequest.Header, r.Header)

	response, err := p.client.Do(upstreamRequest)
	if err != nil {
		exchange.Failure = "upstream"
		p.record(exchange)
		http.Error(w, "upstream unavailable", http.StatusBadGateway)
		return
	}
	responseBody, readErr := io.ReadAll(io.LimitReader(response.Body, clientReplyLossMaxResponseBytes+1))
	closeErr := response.Body.Close()
	exchange.ResponseAt = time.Now().UTC()
	exchange.UpstreamStatus = response.StatusCode
	exchange.UpstreamContentType = clientReplyLossSafeContentType(response.Header.Get("Content-Type"))
	exchange.UpstreamBodyBytes = int64(len(responseBody))
	exchange.UpstreamBodySHA256 = clientReplyLossDigest(responseBody)
	exchange.UpstreamBodyComplete = readErr == nil && closeErr == nil &&
		int64(len(responseBody)) <= clientReplyLossMaxResponseBytes &&
		(response.ContentLength < 0 || response.ContentLength == int64(len(responseBody)))
	if readErr != nil || closeErr != nil || int64(len(responseBody)) > clientReplyLossMaxResponseBytes {
		exchange.Failure = "response_body"
		p.record(exchange)
		http.Error(w, "upstream response unavailable", http.StatusBadGateway)
		return
	}

	if exchange.Target {
		exchange.UpstreamParseOK = clientReplyLossApplySafeResponse(&exchange, responseBody, p.target)
	}

	swallow := false
	if exchange.Target && response.StatusCode == http.StatusCreated {
		p.mu.Lock()
		if !p.swallowed {
			p.swallowed = true
			p.swallowedCount++
			swallow = true
		}
		p.mu.Unlock()
	}

	if swallow {
		// No downstream header or body byte has been written at this point.
		exchange.Swallowed = true
		exchange.DownstreamStatus = 0
		exchange.DownstreamBodyBytes = 0
		hijacker, ok := w.(http.Hijacker)
		if !ok {
			exchange.Failure = "hijack"
			p.record(exchange)
			return
		}
		connection, _, err := hijacker.Hijack()
		if err != nil {
			exchange.Failure = "hijack"
			p.record(exchange)
			return
		}
		exchange.Hijacked = true
		if tcp, ok := connection.(*net.TCPConn); !ok {
			exchange.Failure = "downstream_reset"
		} else if err := tcp.SetLinger(0); err != nil {
			exchange.Failure = "downstream_reset"
		}
		if err := connection.Close(); err != nil {
			exchange.Failure = "downstream_close"
		} else {
			exchange.Closed = true
		}
		p.record(exchange)
		return
	}

	copyClientReplyLossResponseHeaders(w.Header(), response.Header)
	w.WriteHeader(response.StatusCode)
	written, copyErr := io.Copy(w, bytes.NewReader(responseBody))
	exchange.DownstreamStatus = response.StatusCode
	exchange.DownstreamBodyBytes = written
	if copyErr != nil {
		exchange.Failure = "downstream_write"
	}
	p.record(exchange)
}

func (p *clientReplyLossProxy) isTarget(r *http.Request, body []byte) bool {
	if r == nil {
		return false
	}
	switch {
	case r.Method == http.MethodPost && r.URL.Path == clientReplyLossPaymentsPath:
		var payload struct {
			BusinessOrderNo string `json:"business_order_no"`
		}
		if err := json.Unmarshal(body, &payload); err != nil {
			return false
		}
		return payload.BusinessOrderNo == p.target
	case r.Method == http.MethodGet && r.URL.Path == clientReplyLossPaymentsPath:
		return r.URL.Query().Get("business_order_no") == p.target
	default:
		return false
	}
}

func clientReplyLossApplySafeResponse(exchange *clientReplyLossProxyExchange, body []byte, targetOrderNo string) bool {
	var payload struct {
		RequestID string `json:"request_id"`
		Payment   *struct {
			PaymentID       string  `json:"payment_id"`
			BusinessOrderNo string  `json:"business_order_no"`
			Amount          *int64  `json:"amount"`
			Currency        string  `json:"currency"`
			Result          string  `json:"result"`
			ConfirmedAt     *string `json:"confirmed_at"`
		} `json:"payment"`
	}
	if err := json.Unmarshal(body, &payload); err != nil || payload.Payment == nil {
		return false
	}
	if payment.ValidateUUIDv4(payload.RequestID) != nil ||
		payment.ValidateUUIDv4(payload.Payment.PaymentID) != nil {
		return false
	}
	exchange.UpstreamRequestID = payload.RequestID
	exchange.UpstreamPaymentID = payload.Payment.PaymentID
	if payload.Payment.BusinessOrderNo == targetOrderNo {
		exchange.UpstreamOrderNo = targetOrderNo
	} else {
		exchange.UpstreamOrderNo = "OTHER"
	}
	if payload.Payment.Amount != nil {
		amount := *payload.Payment.Amount
		exchange.UpstreamAmount = &amount
	}
	switch payload.Payment.Currency {
	case "CNY":
		exchange.UpstreamCurrency = "CNY"
	default:
		exchange.UpstreamCurrency = "OTHER"
	}
	switch payment.Result(payload.Payment.Result) {
	case payment.ResultSucceeded, payment.ResultFailed, payment.ResultUnknown:
		exchange.UpstreamResult = payload.Payment.Result
	default:
		exchange.UpstreamResult = "OTHER"
	}
	exchange.UpstreamConfirmedAt = payload.Payment.ConfirmedAt != nil && *payload.Payment.ConfirmedAt != ""
	return true
}

func clientReplyLossDigest(body []byte) string {
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:])
}

func copyClientReplyLossRequestHeaders(dst, src http.Header) {
	for name, values := range src {
		if clientReplyLossHopByHop(name) || strings.EqualFold(name, "Content-Length") {
			continue
		}
		for _, value := range values {
			dst.Add(name, value)
		}
	}
}

func copyClientReplyLossResponseHeaders(dst, src http.Header) {
	for name, values := range src {
		if clientReplyLossHopByHop(name) {
			continue
		}
		for _, value := range values {
			dst.Add(name, value)
		}
	}
}

func clientReplyLossProxyOrderError(first, second, third clientReplyLossProxyExchange) error {
	exchanges := []struct {
		label string
		value clientReplyLossProxyExchange
	}{
		{"first", first},
		{"second", second},
		{"third", third},
	}
	for _, entry := range exchanges {
		value := entry.value
		if value.StartedAt.IsZero() || value.ResponseAt.IsZero() ||
			value.ResponseAt.Before(value.StartedAt) {
			return fmt.Errorf("client reply loss proxy %s timestamps are invalid: started=%s response=%s",
				entry.label, value.StartedAt, value.ResponseAt)
		}
		if value.Path != clientReplyLossPaymentsPath {
			return fmt.Errorf("client reply loss proxy %s path is not whitelisted: %q", entry.label, value.Path)
		}
	}
	if first.Method != http.MethodPost || second.Method != http.MethodPost || third.Method != http.MethodGet {
		return fmt.Errorf("client reply loss proxy method order mismatch: first=%s second=%s third=%s",
			first.Method, second.Method, third.Method)
	}
	if first.ResponseAt.After(second.StartedAt) {
		return fmt.Errorf("client reply loss proxy first response was not received before retry start: first_response=%s retry_start=%s",
			first.ResponseAt, second.StartedAt)
	}
	if second.ResponseAt.After(third.StartedAt) {
		return fmt.Errorf("client reply loss proxy retry response was not received before query start: retry_response=%s query_start=%s",
			second.ResponseAt, third.StartedAt)
	}
	return nil
}

func clientReplyLossSafeMethod(method string) string {
	switch method {
	case http.MethodGet, http.MethodPost:
		return method
	default:
		return "OTHER"
	}
}

func clientReplyLossSafePath(path string) string {
	if path == clientReplyLossPaymentsPath {
		return path
	}
	return "OTHER"
}

func clientReplyLossSafeContentType(value string) string {
	mediaType := strings.TrimSpace(strings.SplitN(value, ";", 2)[0])
	if strings.EqualFold(mediaType, "application/json") {
		return "application/json"
	}
	return "OTHER"
}

func clientReplyLossHopByHop(name string) bool {
	switch strings.ToLower(name) {
	case "connection", "proxy-connection", "keep-alive", "proxy-authenticate",
		"proxy-authorization", "te", "trailer", "transfer-encoding", "upgrade":
		return true
	default:
		return false
	}
}

func TestClientReplyLossProxyRejectsUnsafeConfiguration(t *testing.T) {
	cases := []string{
		"http://192.0.2.10:8080",
		"https://127.0.0.1:8443",
		"http://127.0.0.1",
		"http://127.0.0.1:8080/path",
	}
	for _, upstream := range cases {
		if _, err := newClientReplyLossProxy(upstream, "TARGET_ORDER"); err == nil {
			t.Fatalf("client reply loss proxy accepted unsafe upstream %q", upstream)
		}
	}
	if _, err := newClientReplyLossProxy("http://127.0.0.1:8080", "bad order!"); err == nil {
		t.Fatal("client reply loss proxy accepted an invalid target order")
	}
	proxy, err := newClientReplyLossProxy("http://127.0.0.1:8080", "TARGET_ORDER")
	if err != nil || proxy == nil {
		t.Fatal("client reply loss proxy rejected a valid loopback origin")
	}
}

func TestClientReplyLossProxyPassesNon201AndSwallowsOnlyOnce(t *testing.T) {
	const (
		firstPaymentID  = "11111111-1111-4111-8111-111111111111"
		secondPaymentID = "22222222-2222-4222-8222-222222222222"
		secret          = "Bearer MUST_NOT_APPEAR_IN_AUDIT"
	)
	var hits atomic.Int64
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		switch hits.Add(1) {
		case 1:
			w.Header().Set("Content-Type", "text/plain")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, "upstream-not-ready")
		case 2:
			clientReplyLossWriteSuccess(w, http.StatusCreated, firstPaymentID, "TARGET_ORDER")
		case 3:
			clientReplyLossWriteSuccess(w, http.StatusOK, firstPaymentID, "TARGET_ORDER")
		case 4:
			clientReplyLossWriteSuccess(w, http.StatusCreated, firstPaymentID, "TARGET_ORDER")
		case 5:
			clientReplyLossWriteSuccess(w, http.StatusCreated, secondPaymentID, "OTHER_ORDER")
		default:
			http.Error(w, "unexpected", http.StatusInternalServerError)
		}
	}))
	defer upstream.Close()

	proxy, err := newClientReplyLossProxy(upstream.URL, "TARGET_ORDER")
	if err != nil {
		t.Fatal("client reply loss proxy construction failed")
	}
	if err := proxy.Start(); err != nil {
		t.Fatal("client reply loss proxy start failed")
	}
	defer proxy.Close()
	client := &http.Client{
		Timeout:   3 * time.Second,
		Transport: &http.Transport{DisableKeepAlives: true},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	response, body, err := clientReplyLossPost(client, proxy.Addr(), "TARGET_ORDER", secret)
	if err != nil {
		t.Fatalf("non-201 target request unexpectedly failed: %v", err)
	}
	if response.StatusCode != http.StatusServiceUnavailable || string(body) != "upstream-not-ready" {
		t.Fatal("non-201 target response was not passed through unchanged")
	}

	response, _, err = clientReplyLossPost(client, proxy.Addr(), "TARGET_ORDER", secret)
	if err == nil || response != nil {
		t.Fatal("first target 201 was not swallowed as a transport failure")
	}

	response, body, err = clientReplyLossPost(client, proxy.Addr(), "TARGET_ORDER", secret)
	if err != nil {
		t.Fatalf("target retry was not passed through: %v", err)
	}
	if response.StatusCode != http.StatusOK || !bytes.Contains(body, []byte(firstPaymentID)) {
		t.Fatal("target retry response was not passed through unchanged")
	}

	response, body, err = clientReplyLossPost(client, proxy.Addr(), "TARGET_ORDER", secret)
	if err != nil {
		t.Fatalf("second target 201 request unexpectedly failed: %v", err)
	}
	if response.StatusCode != http.StatusCreated || !bytes.Contains(body, []byte(firstPaymentID)) {
		t.Fatal("second target 201 was swallowed instead of passed through")
	}

	response, body, err = clientReplyLossPost(client, proxy.Addr(), "OTHER_ORDER", secret)
	if err != nil {
		t.Fatalf("non-target 201 request unexpectedly failed: %v", err)
	}
	if response.StatusCode != http.StatusCreated || !bytes.Contains(body, []byte(secondPaymentID)) {
		t.Fatal("non-target 201 response was swallowed or changed")
	}

	audit := waitClientReplyLossProxyAudit(t, proxy, 5)
	if audit.SwallowedCount != 1 {
		t.Fatalf("client reply loss proxy audit shape mismatch: swallowed=%d exchanges=%d",
			audit.SwallowedCount, len(audit.Exchanges))
	}
	if !audit.Exchanges[0].Target || audit.Exchanges[0].Swallowed ||
		audit.Exchanges[0].UpstreamStatus != http.StatusServiceUnavailable ||
		audit.Exchanges[0].DownstreamStatus != http.StatusServiceUnavailable {
		t.Fatal("non-201 target exchange was not recorded as a pass-through")
	}
	if !audit.Exchanges[1].Swallowed || !audit.Exchanges[1].Hijacked || !audit.Exchanges[1].Closed ||
		audit.Exchanges[1].DownstreamBodyBytes != 0 ||
		audit.Exchanges[1].UpstreamStatus != http.StatusCreated {
		t.Fatal("first target 201 exchange was not a completed zero-byte reset")
	}
	if audit.Exchanges[2].Swallowed || audit.Exchanges[2].UpstreamStatus != http.StatusOK {
		t.Fatal("target retry was not recorded as a pass-through")
	}
	if !audit.Exchanges[3].Target || audit.Exchanges[3].Swallowed ||
		audit.Exchanges[3].UpstreamStatus != http.StatusCreated ||
		audit.Exchanges[3].DownstreamStatus != http.StatusCreated {
		t.Fatal("second target 201 was not recorded as a pass-through")
	}
	if audit.Exchanges[4].Target || audit.Exchanges[4].Swallowed {
		t.Fatal("non-target 201 response was incorrectly classified as the target")
	}
	encoded, err := json.Marshal(audit)
	if err != nil {
		t.Fatal("client reply loss proxy audit encoding failed")
	}
	if bytes.Contains(encoded, []byte("MUST_NOT_APPEAR_IN_AUDIT")) ||
		bytes.Contains(encoded, []byte("Authorization")) {
		t.Fatal("client reply loss proxy audit captured credential material")
	}
}

func TestClientReplyLossProxyWritesZeroBytesBeforeReset(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		clientReplyLossWriteSuccess(w, http.StatusCreated,
			"33333333-3333-4333-8333-333333333333", "TARGET_ORDER")
	}))
	defer upstream.Close()

	proxy, err := newClientReplyLossProxy(upstream.URL, "TARGET_ORDER")
	if err != nil {
		t.Fatal("client reply loss proxy construction failed")
	}
	if err := proxy.Start(); err != nil {
		t.Fatal("client reply loss proxy start failed")
	}
	defer proxy.Close()

	connection, err := net.DialTimeout("tcp4", proxy.Addr(), 2*time.Second)
	if err != nil {
		t.Fatal("client reply loss raw client dial failed")
	}
	defer connection.Close()
	body := `{"business_order_no":"TARGET_ORDER","amount":100,"currency":"CNY"}`
	request := fmt.Sprintf(
		"POST /api/v1/payments HTTP/1.1\r\nHost: %s\r\nContent-Type: application/json\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s",
		proxy.Addr(), len(body), body,
	)
	if _, err := io.WriteString(connection, request); err != nil {
		t.Fatal("client reply loss raw request write failed")
	}
	if err := connection.SetReadDeadline(time.Now().Add(clientReplyLossProxyReadDeadline)); err != nil {
		t.Fatal("client reply loss raw read deadline failed")
	}
	data, readErr := io.ReadAll(connection)
	if len(data) != 0 {
		t.Fatalf("client reply loss proxy wrote %d response bytes before reset", len(data))
	}
	if readErr == nil {
		t.Fatal("client reply loss proxy closed the connection gracefully; a reset is required")
	}
	var netErr net.Error
	if errors.As(readErr, &netErr) && netErr.Timeout() {
		t.Fatalf("client reply loss proxy connection was not reset before the read deadline: %v", readErr)
	}

	deadline := time.Now().Add(2 * time.Second)
	for {
		audit := proxy.Snapshot()
		if audit.SwallowedCount == 1 {
			if len(audit.Exchanges) != 1 || !audit.Exchanges[0].Swallowed ||
				audit.Exchanges[0].DownstreamBodyBytes != 0 ||
				!audit.Exchanges[0].UpstreamBodyComplete ||
				audit.Exchanges[0].UpstreamStatus != http.StatusCreated {
				t.Fatal("client reply loss proxy did not record the complete upstream 201")
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("client reply loss proxy did not swallow the first target 201")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestClientReplyLossProxyDoesNotFollowRedirects(t *testing.T) {
	var followed atomic.Int64
	follower := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		followed.Add(1)
		clientReplyLossWriteSuccess(w, http.StatusCreated,
			"44444444-4444-4444-8444-444444444444", "TARGET_ORDER")
	}))
	defer follower.Close()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Location", follower.URL)
		w.WriteHeader(http.StatusFound)
		_, _ = io.WriteString(w, "redirect-not-followed")
	}))
	defer upstream.Close()

	proxy, err := newClientReplyLossProxy(upstream.URL, "TARGET_ORDER")
	if err != nil {
		t.Fatal("client reply loss proxy construction failed")
	}
	if err := proxy.Start(); err != nil {
		t.Fatal("client reply loss proxy start failed")
	}
	defer proxy.Close()
	client := &http.Client{
		Timeout:   3 * time.Second,
		Transport: &http.Transport{DisableKeepAlives: true},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	response, body, err := clientReplyLossPost(client, proxy.Addr(), "TARGET_ORDER", "Bearer redacted")
	if err != nil {
		t.Fatalf("redirect response unexpectedly failed: %v", err)
	}
	if response.StatusCode != http.StatusFound || response.Header.Get("Location") != follower.URL ||
		string(body) != "redirect-not-followed" {
		t.Fatal("redirect response was changed or followed")
	}
	if followed.Load() != 0 {
		t.Fatal("client reply loss proxy followed an upstream redirect")
	}
	audit := waitClientReplyLossProxyAudit(t, proxy, 1)
	if audit.SwallowedCount != 0 ||
		audit.Exchanges[0].Swallowed || audit.Exchanges[0].UpstreamStatus != http.StatusFound {
		t.Fatal("redirect was not passed through as a non-201 response")
	}
}

func TestClientReplyLossProxyWhitelistsEvidenceStrings(t *testing.T) {
	const secret = "DO_NOT_RECORD_external_path_or_content_type"
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/x-"+secret)
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "ok")
	}))
	defer upstream.Close()

	proxy, err := newClientReplyLossProxy(upstream.URL, "TARGET_ORDER")
	if err != nil {
		t.Fatal("client reply loss proxy construction failed")
	}
	if err := proxy.Start(); err != nil {
		t.Fatal("client reply loss proxy start failed")
	}
	defer proxy.Close()
	client := &http.Client{
		Timeout:   3 * time.Second,
		Transport: &http.Transport{DisableKeepAlives: true},
	}

	request, err := http.NewRequest(
		http.MethodPatch,
		"http://"+proxy.Addr()+"/arbitrary/"+secret+"?query_secret="+secret,
		nil,
	)
	if err != nil {
		t.Fatal("unsafe-path request construction failed")
	}
	response, err := client.Do(request)
	if err != nil {
		t.Fatalf("unsafe-path request failed: %v", err)
	}
	_, _ = io.Copy(io.Discard, response.Body)
	_ = response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatal("unsafe-path request response status mismatch")
	}

	request, err = http.NewRequest(
		http.MethodGet,
		"http://"+proxy.Addr()+clientReplyLossPaymentsPath+"?business_order_no=OTHER&query_secret="+secret,
		nil,
	)
	if err != nil {
		t.Fatal("query request construction failed")
	}
	response, err = client.Do(request)
	if err != nil {
		t.Fatalf("query request failed: %v", err)
	}
	_, _ = io.Copy(io.Discard, response.Body)
	_ = response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatal("query request response status mismatch")
	}

	audit := waitClientReplyLossProxyAudit(t, proxy, 2)
	if audit.Exchanges[0].Path != "OTHER" || audit.Exchanges[0].Method != "OTHER" ||
		audit.Exchanges[0].UpstreamContentType != "OTHER" {
		t.Fatalf("unsafe external evidence strings were not replaced: %+v", audit.Exchanges[0])
	}
	if audit.Exchanges[1].Path != clientReplyLossPaymentsPath ||
		audit.Exchanges[1].Method != http.MethodGet ||
		audit.Exchanges[1].UpstreamContentType != "OTHER" {
		t.Fatalf("whitelisted/query evidence mismatch: %+v", audit.Exchanges[1])
	}
	encoded, err := json.Marshal(audit)
	if err != nil {
		t.Fatal("client reply loss proxy audit encoding failed")
	}
	if bytes.Contains(encoded, []byte(secret)) || bytes.Contains(encoded, []byte("query_secret")) {
		t.Fatal("client reply loss proxy evidence retained external path/content-type/query strings")
	}
}

func TestClientReplyLossProxySnapshotOrdersByArrivalIndex(t *testing.T) {
	proxy := &clientReplyLossProxy{}
	// A retry can finish recording before the swallowed request; indexes are
	// reserved on arrival, so Snapshot must still return arrival order.
	proxy.record(clientReplyLossProxyExchange{Index: 2, Method: http.MethodGet})
	proxy.record(clientReplyLossProxyExchange{Index: 1, Method: http.MethodPost})
	audit, err := json.Marshal(proxy.Snapshot())
	if err != nil {
		t.Fatalf("snapshot encoding failed: %v", err)
	}
	var decoded clientReplyLossProxyAudit
	if err := json.Unmarshal(audit, &decoded); err != nil {
		t.Fatalf("snapshot decoding failed: %v", err)
	}
	if len(decoded.Exchanges) != 2 ||
		decoded.Exchanges[0].Index != 1 || decoded.Exchanges[0].Method != http.MethodPost ||
		decoded.Exchanges[1].Index != 2 || decoded.Exchanges[1].Method != http.MethodGet {
		t.Fatalf("snapshot did not restore arrival order: %+v", decoded.Exchanges)
	}
}

func TestClientReplyLossProxyOrderUsesSamePrecisionClock(t *testing.T) {
	base := time.Date(2026, 11, 30, 4, 28, 46, 847000000, time.UTC)
	first := clientReplyLossProxyExchange{
		Method:     http.MethodPost,
		Path:       clientReplyLossPaymentsPath,
		StartedAt:  base.Add(-20 * time.Millisecond),
		ResponseAt: base,
	}
	second := clientReplyLossProxyExchange{
		Method:     http.MethodPost,
		Path:       clientReplyLossPaymentsPath,
		StartedAt:  base,
		ResponseAt: base.Add(7 * time.Millisecond),
	}
	third := clientReplyLossProxyExchange{
		Method:     http.MethodGet,
		Path:       clientReplyLossPaymentsPath,
		StartedAt:  base.Add(7 * time.Millisecond),
		ResponseAt: base.Add(9 * time.Millisecond),
	}
	if err := clientReplyLossProxyOrderError(first, second, third); err != nil {
		t.Fatalf("same-precision proxy order was rejected: %v", err)
	}

	late := first
	late.ResponseAt = second.StartedAt.Add(time.Nanosecond)
	if err := clientReplyLossProxyOrderError(late, second, third); err == nil {
		t.Fatal("proxy order accepted first response after retry start")
	}
	badTime := second
	badTime.StartedAt = time.Time{}
	if err := clientReplyLossProxyOrderError(first, badTime, third); err == nil {
		t.Fatal("proxy order accepted a zero start timestamp")
	}
	badMethod := second
	badMethod.Method = http.MethodGet
	if err := clientReplyLossProxyOrderError(first, badMethod, third); err == nil {
		t.Fatal("proxy order accepted a non-sequential method order")
	}
	badPath := first
	badPath.Path = "OTHER"
	if err := clientReplyLossProxyOrderError(badPath, second, third); err == nil {
		t.Fatal("proxy order accepted a non-whitelisted path")
	}
}

func waitClientReplyLossProxyAudit(t *testing.T, proxy *clientReplyLossProxy, wantExchanges int) clientReplyLossProxyAudit {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		audit := proxy.Snapshot()
		if len(audit.Exchanges) == wantExchanges {
			return audit
		}
		if time.Now().After(deadline) {
			t.Fatalf("client reply loss proxy recorded %d exchanges, want %d",
				len(audit.Exchanges), wantExchanges)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func clientReplyLossPost(client *http.Client, addr, orderNo, authorization string) (*http.Response, []byte, error) {
	body := fmt.Sprintf(
		`{"business_order_no":%q,"amount":100,"currency":"CNY"}`,
		orderNo,
	)
	request, err := http.NewRequest(http.MethodPost, "http://"+addr+"/api/v1/payments", strings.NewReader(body))
	if err != nil {
		return nil, nil, err
	}
	request.Header.Set("Content-Type", "application/json")
	if authorization != "" {
		request.Header.Set("Authorization", authorization)
	}
	response, err := client.Do(request)
	if err != nil {
		return nil, nil, err
	}
	data, readErr := io.ReadAll(response.Body)
	closeErr := response.Body.Close()
	if readErr != nil {
		return response, nil, readErr
	}
	if closeErr != nil {
		return response, nil, closeErr
	}
	return response, data, nil
}

func clientReplyLossWriteSuccess(w http.ResponseWriter, status int, paymentID, orderNo string) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	if status == http.StatusCreated {
		w.Header().Set("Location", "/api/v1/payments/"+paymentID)
	}
	w.WriteHeader(status)
	_, _ = io.WriteString(w, fmt.Sprintf(
		`{"request_id":"55555555-5555-4555-8555-555555555555","payment":{"payment_id":%q,"business_order_no":%q,"amount":100,"currency":"CNY","result":"SUCCEEDED","registered_at":"2026-11-30T00:00:00Z","confirmed_at":"2026-11-30T00:00:01Z"}}`,
		paymentID, orderNo,
	))
}

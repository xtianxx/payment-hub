package notification

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	// SignatureHeader carries the v1 HMAC-SHA256 of the exact request bytes.
	SignatureHeader = "Payment-Hub-Signature"

	// maxAckBytes is the maximum complete JSON body for a valid confirmation.
	maxAckBytes = 64 << 10

	defaultDialTimeout = time.Second
)

var errAckTooLarge = errors.New("notification: acknowledgement too large")

// ValidateDestination accepts only the preconfigured local Mock endpoint:
// literal http://127.0.0.1:<port>/... or http://[::1]:<port>/..., with an
// explicit port and a non-empty dedicated key.
func ValidateDestination(destination Destination) error {
	if len(destination.Key) == 0 {
		return fmt.Errorf("%w: missing notification key", ErrInvalidDestination)
	}
	parsed, err := url.Parse(destination.URL)
	if err != nil {
		return fmt.Errorf("%w: unparsable URL", ErrInvalidDestination)
	}
	if parsed.Scheme != "http" || parsed.Opaque != "" || parsed.User != nil ||
		parsed.RawQuery != "" || parsed.Fragment != "" ||
		parsed.Path == "" || !strings.HasPrefix(parsed.Path, "/") {
		return fmt.Errorf("%w: absolute loopback path without query or fragment is required", ErrInvalidDestination)
	}
	host := parsed.Hostname()
	if host != "127.0.0.1" && host != "::1" {
		return fmt.Errorf("%w: host is not a loopback literal", ErrInvalidDestination)
	}
	portText := parsed.Port()
	if portText == "" {
		return fmt.Errorf("%w: explicit non-zero port is required", ErrInvalidDestination)
	}
	port, err := strconv.ParseUint(portText, 10, 16)
	if err != nil || port == 0 {
		return fmt.Errorf("%w: invalid port", ErrInvalidDestination)
	}
	// Match the application configuration rule exactly: the host spelling must
	// be the canonical literal plus port, rejecting IPv6 zones and aliases.
	if parsed.Host != net.JoinHostPort(host, portText) {
		return fmt.Errorf("%w: host spelling is not the literal loopback form", ErrInvalidDestination)
	}
	return nil
}

// newHTTPClient returns a direct loopback client: no proxy, no redirects, no
// connection reuse, and no client-wide timeout beyond the request deadline.
func newHTTPClient() *http.Client {
	dialer := &net.Dialer{Timeout: defaultDialTimeout, KeepAlive: -1}
	transport := &http.Transport{
		Proxy: nil,
		DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
			host, _, err := net.SplitHostPort(address)
			if err != nil {
				return nil, err
			}
			if host != "127.0.0.1" && host != "::1" {
				return nil, fmt.Errorf("%w: non-loopback dial target", ErrInvalidDestination)
			}
			return dialer.DialContext(ctx, network, address)
		},
		DisableKeepAlives: true,
	}
	return &http.Client{
		Transport: transport,
		CheckRedirect: func(request *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

// deliverAttempt validates and encodes one payment notification, then delegates
// to the shared raw-body HTTP core. The returned bool means the worker was
// cancelled while waiting; in that case no outcome is asserted and recovery is
// left to the persisted original deadline.
func deliverAttempt(
	ctx context.Context,
	client *http.Client,
	destination Destination,
	attempt Attempt,
	clock func() time.Time,
) (Outcome, bool) {
	if ctx == nil {
		ctx = context.Background()
	}
	if clock == nil {
		clock = time.Now
	}

	now := clock()
	if attempt.Deadline.IsZero() || !now.Before(attempt.Deadline) {
		return timeoutOutcome(attempt.Deadline, now), false
	}
	if err := validateMessage(attempt.Message); err != nil {
		return Outcome{FinishedAt: now.UTC(), Failure: FailureConfiguration}, false
	}
	body, err := json.Marshal(attempt.Message)
	if err != nil || len(body) > maxMessageBytes {
		return Outcome{FinishedAt: now.UTC(), Failure: FailureConfiguration}, false
	}
	return deliverRawAttempt(ctx, client, destination, body, attempt.Message.NotificationID, attempt.Deadline, clock)
}

// deliverRefundAttempt validates and encodes one refund-success notification,
// then delegates to the same raw-body HTTP core. It does not persist or settle
// any database state.
func deliverRefundAttempt(
	ctx context.Context,
	client *http.Client,
	destination Destination,
	message RefundMessage,
	deadline time.Time,
	clock func() time.Time,
) (Outcome, bool) {
	if ctx == nil {
		ctx = context.Background()
	}
	if clock == nil {
		clock = time.Now
	}

	now := clock()
	if deadline.IsZero() || !now.Before(deadline) {
		return timeoutOutcome(deadline, now), false
	}
	if err := validateRefundMessage(message); err != nil {
		return Outcome{FinishedAt: now.UTC(), Failure: FailureConfiguration}, false
	}
	body, err := json.Marshal(message)
	if err != nil || len(body) > maxMessageBytes {
		return Outcome{FinishedAt: now.UTC(), Failure: FailureConfiguration}, false
	}
	return deliverRawAttempt(ctx, client, destination, body, message.NotificationID, deadline, clock)
}

// deliverRawAttempt sends already validated and encoded notification bytes.
// It owns the single constrained HTTP, signature, acknowledgement, and timing
// path shared by payment and refund messages.
func deliverRawAttempt(
	ctx context.Context,
	client *http.Client,
	destination Destination,
	body []byte,
	notificationID string,
	deadline time.Time,
	clock func() time.Time,
) (Outcome, bool) {
	if ctx == nil {
		ctx = context.Background()
	}
	if clock == nil {
		clock = time.Now
	}

	now := clock()
	if deadline.IsZero() || !now.Before(deadline) {
		return timeoutOutcome(deadline, now), false
	}
	if err := ValidateDestination(destination); err != nil {
		return Outcome{FinishedAt: now.UTC(), Failure: FailureConfiguration}, false
	}
	if len(body) == 0 || len(body) > maxMessageBytes {
		return Outcome{FinishedAt: now.UTC(), Failure: FailureConfiguration}, false
	}

	requestContext, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()

	request, err := http.NewRequestWithContext(requestContext, http.MethodPost, destination.URL, bytes.NewReader(body))
	if err != nil {
		return Outcome{FinishedAt: now.UTC(), Failure: FailureConfiguration}, false
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set(SignatureHeader, signBody(body, destination.Key))

	// A worker that selected this attempt before the deadline may still be
	// delayed; never start the request after the persisted deadline.
	if !clock().Before(deadline) {
		return timeoutOutcome(deadline, now), false
	}

	response, err := client.Do(request)
	if err != nil {
		if response != nil && response.Body != nil {
			_ = response.Body.Close()
		}
		if ctx.Err() != nil {
			return Outcome{}, true
		}
		failedAt := clock()
		if !failedAt.Before(deadline) || errors.Is(err, context.DeadlineExceeded) {
			return timeoutOutcome(deadline, failedAt), false
		}
		return Outcome{FinishedAt: failedAt.UTC(), Failure: FailureTransport}, false
	}
	defer response.Body.Close()

	receivedAt := clock()
	if !receivedAt.Before(deadline) {
		return timeoutOutcome(deadline, receivedAt), false
	}
	if response.StatusCode != http.StatusOK {
		return Outcome{FinishedAt: receivedAt.UTC(), Failure: FailureInvalidAck}, false
	}
	if !validJSONContentType(response.Header.Values("Content-Type")) {
		return Outcome{FinishedAt: receivedAt.UTC(), Failure: FailureInvalidAck}, false
	}

	acknowledgement, readErr := readAckBody(response.Body)
	receivedAt = clock()
	if readErr != nil {
		if ctx.Err() != nil {
			return Outcome{}, true
		}
		if errors.Is(readErr, errAckTooLarge) {
			if !receivedAt.Before(deadline) {
				return timeoutOutcome(deadline, receivedAt), false
			}
			return Outcome{FinishedAt: receivedAt.UTC(), Failure: FailureInvalidAck}, false
		}
		if !receivedAt.Before(deadline) || errors.Is(readErr, context.DeadlineExceeded) {
			return timeoutOutcome(deadline, receivedAt), false
		}
		return Outcome{FinishedAt: receivedAt.UTC(), Failure: FailureTransport}, false
	}
	if !receivedAt.Before(deadline) {
		return timeoutOutcome(deadline, receivedAt), false
	}
	if !decodeAck(acknowledgement, notificationID) {
		return Outcome{FinishedAt: receivedAt.UTC(), Failure: FailureInvalidAck}, false
	}
	return Outcome{FinishedAt: receivedAt.UTC(), Confirmed: true}, false
}

func timeoutOutcome(deadline, now time.Time) Outcome {
	if deadline.IsZero() {
		deadline = now
	}
	return Outcome{FinishedAt: deadline.UTC(), Failure: FailureTimeout}
}

func signBody(body, key []byte) string {
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write(body)
	return "v1=" + hex.EncodeToString(mac.Sum(nil))
}

func validJSONContentType(values []string) bool {
	if len(values) != 1 {
		return false
	}
	mediaType, _, err := mime.ParseMediaType(values[0])
	if err != nil {
		return false
	}
	return mediaType == "application/json"
}

func readAckBody(body io.Reader) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(body, maxAckBytes+1))
	if int64(len(data)) > maxAckBytes {
		return nil, errAckTooLarge
	}
	return data, err
}

func decodeAck(body []byte, expectedNotificationID string) bool {
	if len(body) == 0 || len(body) > maxAckBytes || !utf8.Valid(body) {
		return false
	}

	decoder := json.NewDecoder(bytes.NewReader(body))
	token, err := decoder.Token()
	if err != nil {
		return false
	}
	if delim, ok := token.(json.Delim); !ok || delim != '{' {
		return false
	}

	count := 0
	notificationID := ""
	for decoder.More() {
		token, err := decoder.Token()
		if err != nil {
			return false
		}
		key, ok := token.(string)
		if !ok {
			return false
		}
		var raw json.RawMessage
		if err := decoder.Decode(&raw); err != nil {
			return false
		}
		if key != "notification_id" {
			continue
		}
		count++
		if count > 1 {
			return false
		}
		notificationID, err = decodeJSONString(raw)
		if err != nil {
			return false
		}
	}

	token, err = decoder.Token()
	if err != nil {
		return false
	}
	if delim, ok := token.(json.Delim); !ok || delim != '}' {
		return false
	}
	if _, err := decoder.Token(); err != io.EOF {
		return false
	}
	return count == 1 && notificationID == expectedNotificationID
}

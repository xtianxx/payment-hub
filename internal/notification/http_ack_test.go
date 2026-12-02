package notification

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestAckContractMatrix(t *testing.T) {
	t.Parallel()

	message := testMessage()
	validAck := string(ackBody(message.NotificationID))
	duplicateOtherField := fmt.Sprintf(
		`{"notification_id":%q,"note":"first","note":"second"}`,
		message.NotificationID,
	)
	extraField := fmt.Sprintf(
		`{"notification_id":%q,"unused":{"nested":true}}`,
		message.NotificationID,
	)
	oversized := fmt.Sprintf(
		`{"notification_id":%q,"padding":%q}`,
		message.NotificationID,
		strings.Repeat("x", 1<<20),
	)

	tests := []struct {
		name            string
		status          int
		contentTypes    []string
		suppressCT      bool
		body            string
		wantConfirmed   bool
		wantFailure     Failure
		wantContentType string
	}{
		{
			name:            "valid 200 confirmation",
			status:          http.StatusOK,
			contentTypes:    []string{"application/json"},
			body:            validAck,
			wantConfirmed:   true,
			wantContentType: "application/json",
		},
		{
			name:            "valid 200 with charset parameter",
			status:          http.StatusOK,
			contentTypes:    []string{"application/json; charset=utf-8"},
			body:            validAck,
			wantConfirmed:   true,
			wantContentType: "application/json; charset=utf-8",
		},
		{
			name:            "valid 200 with case-insensitive media type",
			status:          http.StatusOK,
			contentTypes:    []string{"Application/JSON"},
			body:            validAck,
			wantConfirmed:   true,
			wantContentType: "Application/JSON",
		},
		{
			name:            "other 2xx is not a confirmation",
			status:          http.StatusCreated,
			contentTypes:    []string{"application/json"},
			body:            validAck,
			wantFailure:     FailureInvalidAck,
			wantContentType: "application/json",
		},
		{
			name:            "202 is not a confirmation",
			status:          http.StatusAccepted,
			contentTypes:    []string{"application/json"},
			body:            validAck,
			wantFailure:     FailureInvalidAck,
			wantContentType: "application/json",
		},
		{
			name:            "500 is not a confirmation",
			status:          http.StatusInternalServerError,
			contentTypes:    []string{"application/json"},
			body:            validAck,
			wantFailure:     FailureInvalidAck,
			wantContentType: "application/json",
		},
		{
			name:            "empty body",
			status:          http.StatusOK,
			contentTypes:    []string{"application/json"},
			body:            "",
			wantFailure:     FailureInvalidAck,
			wantContentType: "application/json",
		},
		{
			name:            "invalid json",
			status:          http.StatusOK,
			contentTypes:    []string{"application/json"},
			body:            "{",
			wantFailure:     FailureInvalidAck,
			wantContentType: "application/json",
		},
		{
			name:            "top level array",
			status:          http.StatusOK,
			contentTypes:    []string{"application/json"},
			body:            fmt.Sprintf(`[{"notification_id":%q}]`, message.NotificationID),
			wantFailure:     FailureInvalidAck,
			wantContentType: "application/json",
		},
		{
			name:            "top level null",
			status:          http.StatusOK,
			contentTypes:    []string{"application/json"},
			body:            "null",
			wantFailure:     FailureInvalidAck,
			wantContentType: "application/json",
		},
		{
			name:            "missing notification id",
			status:          http.StatusOK,
			contentTypes:    []string{"application/json"},
			body:            `{}`,
			wantFailure:     FailureInvalidAck,
			wantContentType: "application/json",
		},
		{
			name:            "wrong notification id",
			status:          http.StatusOK,
			contentTypes:    []string{"application/json"},
			body:            string(ackBody("some-other-notice")),
			wantFailure:     FailureInvalidAck,
			wantContentType: "application/json",
		},
		{
			name:            "empty notification id",
			status:          http.StatusOK,
			contentTypes:    []string{"application/json"},
			body:            `{"notification_id":""}`,
			wantFailure:     FailureInvalidAck,
			wantContentType: "application/json",
		},
		{
			name:            "duplicate notification id",
			status:          http.StatusOK,
			contentTypes:    []string{"application/json"},
			body:            fmt.Sprintf(`{"notification_id":%q,"notification_id":%q}`, message.NotificationID, message.NotificationID),
			wantFailure:     FailureInvalidAck,
			wantContentType: "application/json",
		},
		{
			name:            "duplicate conflicting notification id",
			status:          http.StatusOK,
			contentTypes:    []string{"application/json"},
			body:            fmt.Sprintf(`{"notification_id":%q,"notification_id":"other"}`, message.NotificationID),
			wantFailure:     FailureInvalidAck,
			wantContentType: "application/json",
		},
		{
			name:            "non string notification id",
			status:          http.StatusOK,
			contentTypes:    []string{"application/json"},
			body:            `{"notification_id":42}`,
			wantFailure:     FailureInvalidAck,
			wantContentType: "application/json",
		},
		{
			name:            "null notification id",
			status:          http.StatusOK,
			contentTypes:    []string{"application/json"},
			body:            `{"notification_id":null}`,
			wantFailure:     FailureInvalidAck,
			wantContentType: "application/json",
		},
		{
			name:            "trailing garbage",
			status:          http.StatusOK,
			contentTypes:    []string{"application/json"},
			body:            validAck + " trailing",
			wantFailure:     FailureInvalidAck,
			wantContentType: "application/json",
		},
		{
			name:            "duplicate unrelated field is ignored",
			status:          http.StatusOK,
			contentTypes:    []string{"application/json"},
			body:            duplicateOtherField,
			wantConfirmed:   true,
			wantContentType: "application/json",
		},
		{
			name:            "extra unrelated field is ignored",
			status:          http.StatusOK,
			contentTypes:    []string{"application/json"},
			body:            extraField,
			wantConfirmed:   true,
			wantContentType: "application/json",
		},
		{
			name:            "valid non ascii unrelated field is ignored",
			status:          http.StatusOK,
			contentTypes:    []string{"application/json"},
			body:            fmt.Sprintf(`{"notification_id":%q,"note":"café"}`, message.NotificationID),
			wantConfirmed:   true,
			wantContentType: "application/json",
		},
		{
			name:            "invalid utf8 in unrelated field is rejected",
			status:          http.StatusOK,
			contentTypes:    []string{"application/json"},
			body:            fmt.Sprintf(`{"notification_id":%q,"note":"%s"}`, message.NotificationID, string([]byte{0xff})),
			wantFailure:     FailureInvalidAck,
			wantContentType: "application/json",
		},
		{
			name:            "whitespace around object is valid json",
			status:          http.StatusOK,
			contentTypes:    []string{"application/json"},
			body:            " \n\t" + validAck + "\n ",
			wantConfirmed:   true,
			wantContentType: "application/json",
		},
		{
			name:        "missing content type",
			status:      http.StatusOK,
			suppressCT:  true,
			body:        validAck,
			wantFailure: FailureInvalidAck,
		},
		{
			name:            "invalid content type syntax",
			status:          http.StatusOK,
			contentTypes:    []string{"application"},
			body:            validAck,
			wantFailure:     FailureInvalidAck,
			wantContentType: "application",
		},
		{
			name:            "wrong media type",
			status:          http.StatusOK,
			contentTypes:    []string{"text/plain"},
			body:            validAck,
			wantFailure:     FailureInvalidAck,
			wantContentType: "text/plain",
		},
		{
			name:            "json suffix media type",
			status:          http.StatusOK,
			contentTypes:    []string{"application/problem+json"},
			body:            validAck,
			wantFailure:     FailureInvalidAck,
			wantContentType: "application/problem+json",
		},
		{
			name:         "multiple content type headers",
			status:       http.StatusOK,
			contentTypes: []string{"application/json", "text/plain"},
			body:         validAck,
			wantFailure:  FailureInvalidAck,
		},
		{
			name:            "oversized body",
			status:          http.StatusOK,
			contentTypes:    []string{"application/json"},
			body:            oversized,
			wantFailure:     FailureInvalidAck,
			wantContentType: "application/json",
		},
	}

	for _, test := range tests {
		test := test
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				for _, contentType := range test.contentTypes {
					w.Header().Add("Content-Type", contentType)
				}
				if test.suppressCT {
					w.Header()["Content-Type"] = nil
				}
				w.WriteHeader(test.status)
				_, _ = w.Write([]byte(test.body))
			}))
			defer server.Close()

			started := time.Now()
			outcome, cancelled := deliverAttempt(
				context.Background(),
				newTestHTTPClient(),
				Destination{URL: server.URL + "/notify", Key: []byte(testKey)},
				testAttempt(message),
				time.Now,
			)
			if cancelled {
				t.Fatal("delivery reported cancellation")
			}
			if outcome.Confirmed != test.wantConfirmed {
				t.Fatalf("Confirmed = %v, want %v (outcome %+v)", outcome.Confirmed, test.wantConfirmed, outcome)
			}
			if !test.wantConfirmed && outcome.Failure != test.wantFailure {
				t.Fatalf("Failure = %q, want %q", outcome.Failure, test.wantFailure)
			}
			if outcome.FinishedAt.Before(started) {
				t.Fatalf("finish time %v predates delivery start %v", outcome.FinishedAt, started)
			}
		})
	}
}

func TestAckBodyLimitBoundary(t *testing.T) {
	t.Parallel()

	message := testMessage()
	base := ackBody(message.NotificationID)
	if len(base) > maxAckBytes {
		t.Fatalf("base acknowledgement is already %d bytes", len(base))
	}
	atLimit := append(append([]byte(nil), base...), bytes.Repeat([]byte(" "), maxAckBytes-len(base))...)
	overLimit := append(append([]byte(nil), atLimit...), ' ')

	tests := []struct {
		name          string
		body          []byte
		wantConfirmed bool
		wantFailure   Failure
	}{
		{
			name:          "exactly maxAckBytes with JSON whitespace",
			body:          atLimit,
			wantConfirmed: true,
		},
		{
			name:        "one byte over maxAckBytes",
			body:        overLimit,
			wantFailure: FailureInvalidAck,
		},
	}

	for _, test := range tests {
		test := test
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write(test.body)
			}))
			defer server.Close()

			outcome, cancelled := deliverAttempt(
				context.Background(),
				newTestHTTPClient(),
				Destination{URL: server.URL + "/notify", Key: []byte(testKey)},
				testAttempt(message),
				time.Now,
			)
			if cancelled {
				t.Fatal("delivery reported cancellation")
			}
			if outcome.Confirmed != test.wantConfirmed {
				t.Fatalf("Confirmed = %v, want %v (outcome %+v)", outcome.Confirmed, test.wantConfirmed, outcome)
			}
			if !test.wantConfirmed && outcome.Failure != test.wantFailure {
				t.Fatalf("Failure = %q, want %q", outcome.Failure, test.wantFailure)
			}
		})
	}
}

func TestAckConnectionInterruptionIsNotConfirmation(t *testing.T) {
	t.Parallel()

	message := testMessage()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hijacker, ok := w.(http.Hijacker)
		if !ok {
			t.Errorf("response writer does not support hijacking")
			return
		}
		conn, buffer, err := hijacker.Hijack()
		if err != nil {
			t.Errorf("hijack: %v", err)
			return
		}
		defer conn.Close()
		_, _ = fmt.Fprintf(buffer,
			"HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: 100\r\n\r\n"+
				`{"notification_id":%q,"partial":`,
			message.NotificationID,
		)
		_ = buffer.Flush()

		// Reset the connection instead of closing it cleanly so the client sees
		// an interrupted response rather than EOF at a declared boundary.
		if tcpConn, ok := conn.(*net.TCPConn); ok {
			_ = tcpConn.SetLinger(0)
		}
	}))
	defer server.Close()

	outcome, cancelled := deliverAttempt(
		context.Background(),
		newTestHTTPClient(),
		Destination{URL: server.URL + "/notify", Key: []byte(testKey)},
		testAttempt(message),
		time.Now,
	)
	if cancelled {
		t.Fatal("delivery reported cancellation")
	}
	if outcome.Confirmed {
		t.Fatal("interrupted response was accepted as a confirmation")
	}
	if outcome.Failure != FailureTransport {
		t.Fatalf("Failure = %q, want %q", outcome.Failure, FailureTransport)
	}
}

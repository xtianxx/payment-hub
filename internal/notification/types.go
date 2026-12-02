// Package notification delivers persisted Mock payment results to the
// originating client. It does not authorize or change any payment result.
package notification

import (
	"context"
	"time"
)

const (
	AttemptBudget = 3 * time.Second
	MaxAttempts   = 3
)

type Message struct {
	NotificationID  string `json:"notification_id"`
	PaymentID       string `json:"payment_id"`
	BusinessOrderNo string `json:"business_order_no"`
	Result          string `json:"result"`
}

// Destination is the enabled, preconfigured endpoint and dedicated key of a
// single client. It must never be written to diagnostic logs.
type Destination struct {
	URL string
	Key []byte
}

type Failure string

const (
	FailureTimeout       Failure = "TIMEOUT"
	FailureTransport     Failure = "TRANSPORT"
	FailureInvalidAck    Failure = "INVALID_ACK"
	FailureUnobserved    Failure = "UNOBSERVED"
	FailureConfiguration Failure = "CONFIGURATION"
)

type Attempt struct {
	ClientID     string
	Message      Message
	Number       int
	RegisteredAt time.Time
	Deadline     time.Time
}

type Outcome struct {
	// FinishedAt is when the response was completely received or the attempt
	// could first be known to have failed, not the time of the database write.
	FinishedAt time.Time
	Confirmed  bool
	Failure    Failure
}

// Repository registers at most one ready notification per call. Recovery
// settles expired, abandoned registrations before selecting ready work.
// A returned attempt must have been verified committed; nil means no work.
type Repository interface {
	RegisterNext(ctx context.Context, now time.Time) (*Attempt, error)
	Finish(ctx context.Context, attempt Attempt, outcome Outcome) error
}

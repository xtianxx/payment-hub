package testcontrol

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"strconv"
	"strings"
	"unicode/utf8"
)

const (
	Version        = 1
	Version2       = 2
	Version3       = 3
	MaxFrameBytes  = 4096
	MaxRecords     = 4096
	MaxGenerations = 64

	// CapabilityQueryControl is the only v2 begin capability. It is not a
	// free-form set: v2 negotiation succeeds only with this exact value.
	CapabilityQueryControl = "query-control-v1"

	// CapabilityRefundControl is the only v3 begin capability. Version3 is a
	// separate, explicit refund-control opt-in; it keeps the v2 query-control
	// fields and the legacy payment observations but does not change v1/v2.
	CapabilityRefundControl = "refund-control-v1"
)

// QueryScenario is the closed set of trusted query-control scenarios. It is
// transported in the v2-only query_directive field; it is never a script or
// free-form payload.
type QueryScenario string

const (
	QueryScenarioNormal              QueryScenario = "normal"
	QueryScenarioFailure             QueryScenario = "failure"
	QueryScenarioSubtimeout          QueryScenario = "subtimeout"
	QueryScenarioNotVisible          QueryScenario = "notvisible"
	QueryScenarioMismatchReference   QueryScenario = "mismatch_reference"
	QueryScenarioMismatchAmount      QueryScenario = "mismatch_amount"
	QueryScenarioMismatchCurrency    QueryScenario = "mismatch_currency"
	QueryScenarioMismatchTransaction QueryScenario = "mismatch_transaction"
)

// QueryOutcome is the closed set of outcomes actually reached by one Mock
// query. The consumer reports the branch it observed, never the expected
// scenario value.
type QueryOutcome string

const (
	QueryOutcomeFound           QueryOutcome = "found"
	QueryOutcomeNotFound        QueryOutcome = "not_found"
	QueryOutcomeUnavailable     QueryOutcome = "unavailable"
	QueryOutcomeSubtimeout      QueryOutcome = "subtimeout"
	QueryOutcomeMismatchApplied QueryOutcome = "mismatch_applied"
)

type Type string

const (
	TypeBegin Type = "begin"
	TypeCall  Type = "call"
	TypeReach Type = "reach"
	TypeSeal  Type = "seal"
	TypeAck   Type = "ack"
	TypeFault Type = "fault"
)

type Kind string

const (
	KindPayment Kind = "PAYMENT"
	KindQuery   Kind = "QUERY"

	// Refund events are v3-only and always identified by the Hub refund UUID
	// in order_id. They never reuse PAYMENT or QUERY observations.
	KindRefundInitiation   Kind = "REFUND_INITIATION"
	KindRefundVerification Kind = "REFUND_VERIFICATION"
)

type Point string

const (
	PointRegistered      Point = "REGISTERED"
	PointMockCommitted   Point = "MOCK_COMMITTED"
	PointSavingResult    Point = "SAVING_RESULT"
	PointResultCommitted Point = "RESULT_COMMITTED"
	PointQueryApplied    Point = "QUERY_APPLIED"

	// Refund phases are v3-only. Each pair is the pre-commit and post-commit
	// observation of one Hub or Mock transaction; order_id is the Hub refund
	// UUID.
	PointRefundRegistering   Point = "REFUND_REGISTERING"
	PointRefundRegistered    Point = "REFUND_REGISTERED"
	PointRefundMockSaving    Point = "REFUND_MOCK_SAVING"
	PointRefundMockCommitted Point = "REFUND_MOCK_COMMITTED"
	// PointRefundVerifying is the test-mode-only observation immediately
	// before the one read-only Mock verification. It is not a Mock call and
	// never counts as a refund verification.
	PointRefundVerifying  Point = "REFUND_VERIFYING"
	PointRefundConfirming Point = "REFUND_CONFIRMING"
	PointRefundConfirmed  Point = "REFUND_CONFIRMED"
)

type Action string

const (
	ActionContinue       Action = "continue"
	ActionReplyHidden    Action = "reply_hidden"
	ActionRollbackHidden Action = "rollback_hidden"
)

type Directive string

const (
	DirectiveSucceeded Directive = "SUCCEEDED"
	DirectiveFailed    Directive = "FAILED"
	// DirectiveUnsealedFailed is the v3 refund-test-only decision that returns
	// a four-field-matching FAILED candidate without a committed or sealed Mock
	// fact. The Hub must classify it as invalid evidence and must not confirm.
	// It is never a valid payment directive.
	DirectiveUnsealedFailed Directive = "UNSEALED_FAILED"

	// The remaining values are the closed v3-only refund-evidence matrix. They
	// are carried in the existing ACK directive field only for refund
	// initiation/verification. Each one is a one-shot injected proof candidate;
	// none can confirm a refund or create a Mock row.
	DirectiveMissingRefundID   Directive = "MISSING_REFUND_ID"
	DirectiveMismatchRefundID  Directive = "MISMATCH_REFUND_ID"
	DirectiveMissingPaymentID  Directive = "MISSING_ORIGINAL_PAYMENT_ID"
	DirectiveMismatchPaymentID Directive = "MISMATCH_ORIGINAL_PAYMENT_ID"
	DirectiveMissingAmount     Directive = "MISSING_AMOUNT"
	DirectiveMismatchAmount    Directive = "MISMATCH_AMOUNT"
	DirectiveMissingCurrency   Directive = "MISSING_CURRENCY"
	DirectiveMismatchCurrency  Directive = "MISMATCH_CURRENCY"
	DirectiveNonTerminalResult Directive = "NON_TERMINAL_RESULT"
	DirectiveMissingMockFact   Directive = "MISSING_MOCK_FACT"
	DirectiveIndeterminateMock Directive = "INDETERMINATE_MOCK"
)

type FaultCode string

const (
	FaultProtocol   FaultCode = "protocol"
	FaultIncomplete FaultCode = "incomplete"
	FaultTimeout    FaultCode = "timeout"
	FaultClosed     FaultCode = "closed"
)

var (
	ErrProtocol       = errors.New("testcontrol: protocol error")
	ErrControlFault   = errors.New("testcontrol: control fault")
	ErrReplyHidden    = errors.New("testcontrol: reply hidden")
	ErrRollbackHidden = errors.New("testcontrol: rollback hidden")
	ErrUncertain      = errors.New("testcontrol: uncertain")
)

type Session struct {
	// Version is the explicit protocol opt-in. Zero keeps the legacy v1
	// boundary; v2 is required for query-control; v3 is required for
	// refund-control and also keeps the v2 query-control fields.
	Version    int
	Socket     string
	RunID      string
	Epoch      string
	Generation uint64
}

type Receipt struct {
	RunID      string
	Epoch      string
	Generation uint64
	LastSeq    uint64
}

type Frame struct {
	Version         int        `json:"v"`
	Type            Type       `json:"type"`
	RunID           string     `json:"run_id,omitempty"`
	Epoch           string     `json:"observer_epoch,omitempty"`
	Generation      uint64     `json:"generation,omitempty"`
	Seq             uint64     `json:"seq,omitempty"`
	EventID         string     `json:"event_id,omitempty"`
	Kind            Kind       `json:"kind,omitempty"`
	Point           Point      `json:"point,omitempty"`
	OrderID         string     `json:"order_id,omitempty"`
	ExpectedLastSeq *uint64    `json:"expected_last_seq,omitempty"`
	For             Type       `json:"for,omitempty"`
	Action          Action     `json:"action,omitempty"`
	Code            FaultCode  `json:"code,omitempty"`
	Directive       *Directive `json:"directive,omitempty"`
	PaymentCallSeq  *uint64    `json:"payment_call_seq,omitempty"`
	AppliedResult   *Directive `json:"applied_result,omitempty"`

	// v2 query-control extension and v3 refund-control extension. These
	// fields are rejected in v1 frames.
	Capability     string         `json:"capability,omitempty"`
	QueryDirective *QueryScenario `json:"query_directive,omitempty"`
	QueryCallSeq   *uint64        `json:"query_call_seq,omitempty"`
	QueryOutcome   *QueryOutcome  `json:"query_outcome,omitempty"`
}

var errFrame = errors.New("invalid frame")

var identityKeys = []string{"v", "type", "run_id", "observer_epoch", "generation", "event_id"}

func EncodeFrame(frame Frame) ([]byte, error) {
	if err := validateFrame(frame); err != nil {
		return nil, ErrProtocol
	}
	encoded, err := json.Marshal(frame)
	if err != nil {
		return nil, ErrProtocol
	}
	encoded = append(encoded, '\n')
	if len(encoded) > MaxFrameBytes {
		return nil, ErrProtocol
	}
	return encoded, nil
}

func DecodeFrame(data []byte) (Frame, error) {
	if len(data) == 0 || len(data) > MaxFrameBytes {
		return Frame{}, ErrProtocol
	}
	if data[len(data)-1] != '\n' {
		return Frame{}, ErrProtocol
	}
	if bytes.Count(data, []byte{'\n'}) != 1 {
		return Frame{}, ErrProtocol
	}
	if !utf8.Valid(data) {
		return Frame{}, ErrProtocol
	}
	fields, err := parseObject(data[:len(data)-1])
	if err != nil {
		return Frame{}, ErrProtocol
	}
	frame, err := frameFromFields(fields)
	if err != nil {
		return Frame{}, ErrProtocol
	}
	if err := validateFrame(frame); err != nil {
		return Frame{}, ErrProtocol
	}
	return frame, nil
}

func parseObject(body []byte) (map[string]json.RawMessage, error) {
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.UseNumber()
	token, err := decoder.Token()
	if err != nil {
		return nil, errFrame
	}
	delim, ok := token.(json.Delim)
	if !ok || delim != '{' {
		return nil, errFrame
	}
	fields := make(map[string]json.RawMessage)
	for decoder.More() {
		keyToken, err := decoder.Token()
		if err != nil {
			return nil, errFrame
		}
		key, ok := keyToken.(string)
		if !ok {
			return nil, errFrame
		}
		if _, exists := fields[key]; exists {
			return nil, errFrame
		}
		var raw json.RawMessage
		if err := decoder.Decode(&raw); err != nil {
			return nil, errFrame
		}
		fields[key] = raw
	}
	token, err = decoder.Token()
	if err != nil {
		return nil, errFrame
	}
	delim, ok = token.(json.Delim)
	if !ok || delim != '}' {
		return nil, errFrame
	}
	if _, err := decoder.Token(); err != io.EOF {
		return nil, errFrame
	}
	return fields, nil
}

func frameFromFields(fields map[string]json.RawMessage) (Frame, error) {
	version, err := decodeIntField(fields, "v")
	if err != nil || (version != Version && version != Version2 && version != Version3) {
		return Frame{}, errFrame
	}
	typeValue, err := decodeStringField(fields, "type")
	if err != nil {
		return Frame{}, errFrame
	}
	frameType := Type(typeValue)
	v2Plus := version >= Version2

	if frameType == TypeFault {
		if err := requireExactKeys(fields, "v", "type", "code"); err != nil {
			return Frame{}, errFrame
		}
		codeValue, err := decodeStringField(fields, "code")
		if err != nil {
			return Frame{}, errFrame
		}
		frame := Frame{Version: version, Type: TypeFault, Code: FaultCode(codeValue)}
		if err := validateFrame(frame); err != nil {
			return Frame{}, errFrame
		}
		return frame, nil
	}

	switch frameType {
	case TypeBegin:
		keys := append([]string{}, identityKeys...)
		if v2Plus {
			keys = append(keys, "capability")
		}
		if err := requireExactKeys(fields, keys...); err != nil {
			return Frame{}, errFrame
		}
	case TypeCall:
		if err := requireExactKeys(fields, append(append([]string{}, identityKeys...), "seq", "kind", "order_id")...); err != nil {
			return Frame{}, errFrame
		}
	case TypeReach:
		optional := []string{"payment_call_seq", "applied_result"}
		if v2Plus {
			optional = append(optional, "query_call_seq", "query_outcome")
		}
		if err := requireExactOrOptionalKeys(fields, append(append([]string{}, identityKeys...), "seq", "point", "order_id"), optional...); err != nil {
			return Frame{}, errFrame
		}
	case TypeSeal:
		if err := requireExactKeys(fields, append(append([]string{}, identityKeys...), "expected_last_seq")...); err != nil {
			return Frame{}, errFrame
		}
	case TypeAck:
		forValue, err := decodeStringField(fields, "for")
		if err != nil {
			return Frame{}, errFrame
		}
		switch Type(forValue) {
		case TypeBegin:
			keys := append(append([]string{}, identityKeys...), "for")
			if v2Plus {
				keys = append(keys, "capability")
			}
			if err := requireExactKeys(fields, keys...); err != nil {
				return Frame{}, errFrame
			}
		case TypeCall:
			optional := []string{"directive"}
			if v2Plus {
				optional = append(optional, "query_directive")
			}
			if err := requireExactOrOptionalKeys(fields, append(append([]string{}, identityKeys...), "seq", "for"), optional...); err != nil {
				return Frame{}, errFrame
			}
		case TypeReach:
			if err := requireExactKeys(fields, append(append([]string{}, identityKeys...), "seq", "for", "action")...); err != nil {
				return Frame{}, errFrame
			}
		case TypeSeal:
			if err := requireExactKeys(fields, append(append([]string{}, identityKeys...), "for", "expected_last_seq")...); err != nil {
				return Frame{}, errFrame
			}
		default:
			return Frame{}, errFrame
		}
	default:
		return Frame{}, errFrame
	}

	runID, err := decodeStringField(fields, "run_id")
	if err != nil {
		return Frame{}, errFrame
	}
	epoch, err := decodeStringField(fields, "observer_epoch")
	if err != nil {
		return Frame{}, errFrame
	}
	generation, err := decodeUintField(fields, "generation")
	if err != nil {
		return Frame{}, errFrame
	}
	eventID, err := decodeStringField(fields, "event_id")
	if err != nil {
		return Frame{}, errFrame
	}
	frame := Frame{
		Version:    version,
		Type:       frameType,
		RunID:      runID,
		Epoch:      epoch,
		Generation: generation,
		EventID:    eventID,
	}

	switch frameType {
	case TypeBegin:
		if v2Plus {
			capability, err := decodeStringField(fields, "capability")
			if err != nil {
				return Frame{}, errFrame
			}
			frame.Capability = capability
		}
	case TypeCall:
		seq, err := decodeUintField(fields, "seq")
		if err != nil {
			return Frame{}, errFrame
		}
		kindValue, err := decodeStringField(fields, "kind")
		if err != nil {
			return Frame{}, errFrame
		}
		orderID, err := decodeStringField(fields, "order_id")
		if err != nil {
			return Frame{}, errFrame
		}
		frame.Seq = seq
		frame.Kind = Kind(kindValue)
		frame.OrderID = orderID
	case TypeReach:
		seq, err := decodeUintField(fields, "seq")
		if err != nil {
			return Frame{}, errFrame
		}
		pointValue, err := decodeStringField(fields, "point")
		if err != nil {
			return Frame{}, errFrame
		}
		orderID, err := decodeStringField(fields, "order_id")
		if err != nil {
			return Frame{}, errFrame
		}
		frame.Seq = seq
		frame.Point = Point(pointValue)
		frame.OrderID = orderID
		rawCallSeq, hasCallSeq := fields["payment_call_seq"]
		rawApplied, hasApplied := fields["applied_result"]
		if hasCallSeq != hasApplied {
			return Frame{}, errFrame
		}
		if hasCallSeq {
			callSeq, err := decodeUintRaw(rawCallSeq)
			if err != nil {
				return Frame{}, errFrame
			}
			applied, err := decodeDirectiveRaw(rawApplied)
			if err != nil {
				return Frame{}, errFrame
			}
			frame.PaymentCallSeq = &callSeq
			frame.AppliedResult = &applied
		}
		if v2Plus {
			rawQuerySeq, hasQuerySeq := fields["query_call_seq"]
			rawQueryOutcome, hasQueryOutcome := fields["query_outcome"]
			if hasQuerySeq != hasQueryOutcome {
				return Frame{}, errFrame
			}
			if hasQuerySeq {
				queryCallSeq, err := decodeUintRaw(rawQuerySeq)
				if err != nil {
					return Frame{}, errFrame
				}
				outcome, err := decodeQueryOutcomeRaw(rawQueryOutcome)
				if err != nil {
					return Frame{}, errFrame
				}
				frame.QueryCallSeq = &queryCallSeq
				frame.QueryOutcome = &outcome
			}
		}
	case TypeSeal:
		expected, err := decodeUintField(fields, "expected_last_seq")
		if err != nil {
			return Frame{}, errFrame
		}
		frame.ExpectedLastSeq = &expected
	case TypeAck:
		forValue, _ := decodeStringField(fields, "for")
		frame.For = Type(forValue)
		switch frame.For {
		case TypeBegin:
			if v2Plus {
				capability, err := decodeStringField(fields, "capability")
				if err != nil {
					return Frame{}, errFrame
				}
				frame.Capability = capability
			}
		case TypeCall:
			seq, err := decodeUintField(fields, "seq")
			if err != nil {
				return Frame{}, errFrame
			}
			frame.Seq = seq
			if raw, ok := fields["directive"]; ok {
				directive, err := decodeDirectiveRaw(raw)
				if err != nil {
					return Frame{}, errFrame
				}
				frame.Directive = &directive
			}
			if v2Plus {
				if raw, ok := fields["query_directive"]; ok {
					scenario, err := decodeQueryScenarioRaw(raw)
					if err != nil {
						return Frame{}, errFrame
					}
					frame.QueryDirective = &scenario
				}
			}
		case TypeReach:
			seq, err := decodeUintField(fields, "seq")
			if err != nil {
				return Frame{}, errFrame
			}
			actionValue, err := decodeStringField(fields, "action")
			if err != nil {
				return Frame{}, errFrame
			}
			frame.Seq = seq
			frame.Action = Action(actionValue)
		case TypeSeal:
			expected, err := decodeUintField(fields, "expected_last_seq")
			if err != nil {
				return Frame{}, errFrame
			}
			frame.ExpectedLastSeq = &expected
		}
	}

	if err := validateFrame(frame); err != nil {
		return Frame{}, errFrame
	}
	return frame, nil
}

func validateFrame(frame Frame) error {
	if frame.Version != Version && frame.Version != Version2 && frame.Version != Version3 {
		return errFrame
	}
	v2Plus := frame.Version >= Version2
	if frame.Type == TypeFault {
		if !validFaultCode(frame.Code) {
			return errFrame
		}
		if frame.RunID != "" || frame.Epoch != "" || frame.Generation != 0 ||
			frame.Seq != 0 || frame.EventID != "" || frame.Kind != "" ||
			frame.Point != "" || frame.OrderID != "" || frame.ExpectedLastSeq != nil ||
			frame.For != "" || frame.Action != "" || frame.Directive != nil ||
			frame.PaymentCallSeq != nil || frame.AppliedResult != nil ||
			frame.Capability != "" || frame.QueryDirective != nil ||
			frame.QueryCallSeq != nil || frame.QueryOutcome != nil {
			return errFrame
		}
		return nil
	}

	switch frame.Type {
	case TypeBegin, TypeCall, TypeReach, TypeSeal, TypeAck:
	default:
		return errFrame
	}
	if !validLowerHex32(frame.RunID) || !validLowerHex32(frame.Epoch) || frame.Generation == 0 {
		return errFrame
	}
	if !utf8.ValidString(frame.RunID) || !utf8.ValidString(frame.Epoch) ||
		!utf8.ValidString(frame.EventID) || !utf8.ValidString(frame.OrderID) {
		return errFrame
	}
	if !v2Plus && (frame.Capability != "" || frame.QueryDirective != nil ||
		frame.QueryCallSeq != nil || frame.QueryOutcome != nil) {
		return errFrame
	}

	switch frame.Type {
	case TypeBegin:
		if !validLowerHex32(frame.EventID) {
			return errFrame
		}
		switch frame.Version {
		case Version2:
			if frame.Capability != CapabilityQueryControl {
				return errFrame
			}
		case Version3:
			if frame.Capability != CapabilityRefundControl {
				return errFrame
			}
		default:
			if frame.Capability != "" {
				return errFrame
			}
		}
		if frame.Seq != 0 || frame.Kind != "" || frame.Point != "" || frame.OrderID != "" ||
			frame.ExpectedLastSeq != nil || frame.For != "" || frame.Action != "" || frame.Code != "" ||
			frame.Directive != nil || frame.PaymentCallSeq != nil || frame.AppliedResult != nil ||
			frame.QueryDirective != nil || frame.QueryCallSeq != nil || frame.QueryOutcome != nil {
			return errFrame
		}
	case TypeCall:
		if frame.Seq < 1 || frame.Seq > MaxRecords || !validKindForVersion(frame.Version, frame.Kind) ||
			!validUUIDv4(frame.OrderID) || !validCallEventID(frame.EventID, frame.Seq) {
			return errFrame
		}
		if frame.Point != "" || frame.ExpectedLastSeq != nil || frame.For != "" ||
			frame.Action != "" || frame.Code != "" || frame.Directive != nil ||
			frame.PaymentCallSeq != nil || frame.AppliedResult != nil ||
			frame.Capability != "" || frame.QueryDirective != nil ||
			frame.QueryCallSeq != nil || frame.QueryOutcome != nil {
			return errFrame
		}
	case TypeReach:
		if frame.Seq < 1 || frame.Seq > MaxRecords || !validPointForVersion(frame.Version, frame.Point) ||
			!validUUIDv4(frame.OrderID) || !validCallEventID(frame.EventID, frame.Seq) {
			return errFrame
		}
		if frame.Kind != "" || frame.ExpectedLastSeq != nil || frame.For != "" ||
			frame.Action != "" || frame.Code != "" || frame.Directive != nil ||
			frame.Capability != "" || frame.QueryDirective != nil {
			return errFrame
		}
		if (frame.PaymentCallSeq == nil) != (frame.AppliedResult == nil) {
			return errFrame
		}
		if frame.PaymentCallSeq != nil {
			if frame.Point != PointMockCommitted || *frame.PaymentCallSeq < 1 ||
				*frame.PaymentCallSeq >= frame.Seq || frame.Seq > MaxRecords ||
				!validDirective(*frame.AppliedResult) {
				return errFrame
			}
		}
		if (frame.QueryCallSeq == nil) != (frame.QueryOutcome == nil) {
			return errFrame
		}
		if frame.QueryCallSeq != nil {
			if !v2Plus || frame.Point != PointQueryApplied ||
				*frame.QueryCallSeq < 1 || *frame.QueryCallSeq >= frame.Seq ||
				!validQueryOutcome(*frame.QueryOutcome) {
				return errFrame
			}
		}
		if v2Plus && frame.Point == PointQueryApplied && frame.QueryCallSeq == nil {
			return errFrame
		}
		if v2Plus && frame.Point != PointQueryApplied && frame.QueryCallSeq != nil {
			return errFrame
		}
	case TypeSeal:
		if frame.ExpectedLastSeq == nil || *frame.ExpectedLastSeq > MaxRecords ||
			!validSealEventID(frame.EventID) {
			return errFrame
		}
		if frame.Seq != 0 || frame.Kind != "" || frame.Point != "" || frame.OrderID != "" ||
			frame.For != "" || frame.Action != "" || frame.Code != "" ||
			frame.Directive != nil || frame.PaymentCallSeq != nil || frame.AppliedResult != nil ||
			frame.Capability != "" || frame.QueryDirective != nil ||
			frame.QueryCallSeq != nil || frame.QueryOutcome != nil {
			return errFrame
		}
	case TypeAck:
		if !validAckTarget(frame.For) {
			return errFrame
		}
		if v2Plus {
			if frame.For == TypeBegin {
				switch frame.Version {
				case Version2:
					if frame.Capability != CapabilityQueryControl {
						return errFrame
					}
				case Version3:
					if frame.Capability != CapabilityRefundControl {
						return errFrame
					}
				}
			} else if frame.Capability != "" {
				return errFrame
			}
		} else if frame.Capability != "" {
			return errFrame
		}
		switch frame.For {
		case TypeBegin:
			if !validLowerHex32(frame.EventID) {
				return errFrame
			}
			if frame.Seq != 0 || frame.Action != "" || frame.ExpectedLastSeq != nil ||
				frame.Kind != "" || frame.Point != "" || frame.OrderID != "" || frame.Code != "" ||
				frame.Directive != nil || frame.PaymentCallSeq != nil || frame.AppliedResult != nil ||
				frame.QueryDirective != nil || frame.QueryCallSeq != nil || frame.QueryOutcome != nil {
				return errFrame
			}
		case TypeCall:
			if frame.Seq < 1 || frame.Seq > MaxRecords || !validCallEventID(frame.EventID, frame.Seq) {
				return errFrame
			}
			if frame.Action != "" || frame.ExpectedLastSeq != nil || frame.Kind != "" ||
				frame.Point != "" || frame.OrderID != "" || frame.Code != "" ||
				frame.PaymentCallSeq != nil || frame.AppliedResult != nil ||
				frame.QueryCallSeq != nil || frame.QueryOutcome != nil {
				return errFrame
			}
			if frame.Directive != nil &&
				(!validAckDirective(*frame.Directive) ||
					(frame.Version < Version3 && validEvidenceDirective(*frame.Directive))) {
				return errFrame
			}
			if frame.QueryDirective != nil && !validQueryScenario(*frame.QueryDirective) {
				return errFrame
			}
			if frame.Directive != nil && frame.QueryDirective != nil {
				return errFrame
			}
		case TypeReach:
			if frame.Seq < 1 || frame.Seq > MaxRecords || !validCallEventID(frame.EventID, frame.Seq) ||
				!validActionForVersion(frame.Version, frame.Action) {
				return errFrame
			}
			if frame.ExpectedLastSeq != nil || frame.Kind != "" || frame.Point != "" ||
				frame.OrderID != "" || frame.Code != "" || frame.Directive != nil ||
				frame.PaymentCallSeq != nil || frame.AppliedResult != nil ||
				frame.QueryDirective != nil || frame.QueryCallSeq != nil || frame.QueryOutcome != nil {
				return errFrame
			}
		case TypeSeal:
			if frame.ExpectedLastSeq == nil || *frame.ExpectedLastSeq > MaxRecords ||
				!validSealEventID(frame.EventID) {
				return errFrame
			}
			if frame.Seq != 0 || frame.Action != "" || frame.Kind != "" || frame.Point != "" ||
				frame.OrderID != "" || frame.Code != "" || frame.Directive != nil ||
				frame.PaymentCallSeq != nil || frame.AppliedResult != nil ||
				frame.QueryDirective != nil || frame.QueryCallSeq != nil || frame.QueryOutcome != nil {
				return errFrame
			}
		}
	}
	return nil
}

func validPointForVersion(version int, value Point) bool {
	switch value {
	case PointRegistered, PointMockCommitted, PointSavingResult, PointResultCommitted:
		return true
	case PointQueryApplied:
		return version >= Version2
	case PointRefundRegistering, PointRefundRegistered, PointRefundMockSaving,
		PointRefundMockCommitted, PointRefundVerifying, PointRefundConfirming, PointRefundConfirmed:
		return version >= Version3
	default:
		return false
	}
}

func validRefundPoint(value Point) bool {
	return value == PointRefundVerifying || refundPreCommitPoint(value) || refundPostCommitPoint(value)
}

func refundPreCommitPoint(value Point) bool {
	switch value {
	case PointRefundRegistering, PointRefundMockSaving, PointRefundConfirming:
		return true
	default:
		return false
	}
}

func refundPostCommitPoint(value Point) bool {
	switch value {
	case PointRefundRegistered, PointRefundMockCommitted, PointRefundConfirmed:
		return true
	default:
		return false
	}
}

func validQueryScenario(value QueryScenario) bool {
	switch value {
	case QueryScenarioNormal, QueryScenarioFailure, QueryScenarioSubtimeout,
		QueryScenarioNotVisible, QueryScenarioMismatchReference,
		QueryScenarioMismatchAmount, QueryScenarioMismatchCurrency,
		QueryScenarioMismatchTransaction:
		return true
	default:
		return false
	}
}

func validQueryOutcome(value QueryOutcome) bool {
	switch value {
	case QueryOutcomeFound, QueryOutcomeNotFound, QueryOutcomeUnavailable,
		QueryOutcomeSubtimeout, QueryOutcomeMismatchApplied:
		return true
	default:
		return false
	}
}

func decodeQueryScenarioRaw(raw json.RawMessage) (QueryScenario, error) {
	var value *string
	if err := json.Unmarshal(raw, &value); err != nil || value == nil {
		return "", errFrame
	}
	if !utf8.ValidString(*value) {
		return "", errFrame
	}
	scenario := QueryScenario(*value)
	if !validQueryScenario(scenario) {
		return "", errFrame
	}
	return scenario, nil
}

func decodeQueryOutcomeRaw(raw json.RawMessage) (QueryOutcome, error) {
	var value *string
	if err := json.Unmarshal(raw, &value); err != nil || value == nil {
		return "", errFrame
	}
	if !utf8.ValidString(*value) {
		return "", errFrame
	}
	outcome := QueryOutcome(*value)
	if !validQueryOutcome(outcome) {
		return "", errFrame
	}
	return outcome, nil
}

func requireExactKeys(fields map[string]json.RawMessage, keys ...string) error {
	if len(fields) != len(keys) {
		return errFrame
	}
	for _, key := range keys {
		if _, ok := fields[key]; !ok {
			return errFrame
		}
	}
	return nil
}

func requireExactOrOptionalKeys(fields map[string]json.RawMessage, required []string, optional ...string) error {
	allowed := make(map[string]struct{}, len(required)+len(optional))
	for _, key := range required {
		allowed[key] = struct{}{}
	}
	for _, key := range optional {
		allowed[key] = struct{}{}
	}
	for key := range fields {
		if _, ok := allowed[key]; !ok {
			return errFrame
		}
	}
	for _, key := range required {
		if _, ok := fields[key]; !ok {
			return errFrame
		}
	}
	return nil
}

func decodeStringField(fields map[string]json.RawMessage, key string) (string, error) {
	raw, ok := fields[key]
	if !ok {
		return "", errFrame
	}
	var value *string
	if err := json.Unmarshal(raw, &value); err != nil || value == nil {
		return "", errFrame
	}
	if !utf8.ValidString(*value) {
		return "", errFrame
	}
	return *value, nil
}

func decodeDirectiveRaw(raw json.RawMessage) (Directive, error) {
	var value *string
	if err := json.Unmarshal(raw, &value); err != nil || value == nil {
		return "", errFrame
	}
	if !utf8.ValidString(*value) {
		return "", errFrame
	}
	directive := Directive(*value)
	if !validAckDirective(directive) {
		return "", errFrame
	}
	return directive, nil
}

func decodeUintField(fields map[string]json.RawMessage, key string) (uint64, error) {
	raw, ok := fields[key]
	if !ok {
		return 0, errFrame
	}
	return decodeUintRaw(raw)
}

func decodeUintRaw(raw json.RawMessage) (uint64, error) {
	number, err := decodeNumberRaw(raw)
	if err != nil {
		return 0, errFrame
	}
	value, err := strconv.ParseUint(number.String(), 10, 64)
	if err != nil {
		return 0, errFrame
	}
	return value, nil
}

func decodeIntField(fields map[string]json.RawMessage, key string) (int, error) {
	raw, ok := fields[key]
	if !ok {
		return 0, errFrame
	}
	number, err := decodeNumberRaw(raw)
	if err != nil {
		return 0, errFrame
	}
	value, err := strconv.ParseInt(number.String(), 10, 64)
	if err != nil {
		return 0, errFrame
	}
	return int(value), nil
}

func decodeNumberRaw(raw json.RawMessage) (json.Number, error) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return "", errFrame
	}
	number, ok := value.(json.Number)
	if !ok {
		return "", errFrame
	}
	return number, nil
}

func validKind(value Kind) bool {
	return value == KindPayment || value == KindQuery
}

func validKindForVersion(version int, value Kind) bool {
	switch value {
	case KindPayment, KindQuery:
		return true
	case KindRefundInitiation, KindRefundVerification:
		return version >= Version3
	default:
		return false
	}
}

func validPoint(value Point) bool {
	switch value {
	case PointRegistered, PointMockCommitted, PointSavingResult, PointResultCommitted:
		return true
	default:
		return false
	}
}

func validActionForVersion(version int, value Action) bool {
	switch value {
	case ActionContinue, ActionReplyHidden:
		return true
	case ActionRollbackHidden:
		return version >= Version3
	default:
		return false
	}
}

func validDirective(value Directive) bool {
	return value == DirectiveSucceeded || value == DirectiveFailed
}

// validEvidenceDirective is the closed v3-only refund-evidence matrix. It is
// carried only in a refund initiation/verification ACK and never in a payment
// directive or applied result.
func validEvidenceDirective(value Directive) bool {
	switch value {
	case DirectiveUnsealedFailed,
		DirectiveMissingRefundID, DirectiveMismatchRefundID,
		DirectiveMissingPaymentID, DirectiveMismatchPaymentID,
		DirectiveMissingAmount, DirectiveMismatchAmount,
		DirectiveMissingCurrency, DirectiveMismatchCurrency,
		DirectiveNonTerminalResult, DirectiveMissingMockFact,
		DirectiveIndeterminateMock:
		return true
	default:
		return false
	}
}

// validAckDirective is the wider closed set accepted only in an ACK call. The
// v3-only evidence values are further restricted to refund control by the
// client ACK validator; payment applied results never use this set.
func validAckDirective(value Directive) bool {
	return validDirective(value) || validEvidenceDirective(value)
}

func validFaultCode(value FaultCode) bool {
	switch value {
	case FaultProtocol, FaultIncomplete, FaultTimeout, FaultClosed:
		return true
	default:
		return false
	}
}

func validAckTarget(value Type) bool {
	switch value {
	case TypeBegin, TypeCall, TypeReach, TypeSeal:
		return true
	default:
		return false
	}
}

func validLowerHex32(value string) bool {
	if len(value) != 32 {
		return false
	}
	for i := 0; i < len(value); i++ {
		c := value[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

func validCallEventID(eventID string, seq uint64) bool {
	index := strings.LastIndexByte(eventID, ':')
	if index != 32 || seq < 1 || seq > MaxRecords {
		return false
	}
	return validLowerHex32(eventID[:index]) && eventID[index+1:] == strconv.FormatUint(seq, 10)
}

func validSealEventID(eventID string) bool {
	index := strings.LastIndexByte(eventID, ':')
	if index != 32 {
		return false
	}
	return validLowerHex32(eventID[:index]) && eventID[index+1:] == "seal"
}

func validUUIDv4(value string) bool {
	if len(value) != 36 {
		return false
	}
	for i := 0; i < len(value); i++ {
		switch i {
		case 8, 13, 18, 23:
			if value[i] != '-' {
				return false
			}
		default:
			if !isHexDigit(value[i]) {
				return false
			}
		}
	}
	if value[14] != '4' {
		return false
	}
	switch value[19] {
	case '8', '9', 'a', 'b', 'A', 'B':
		return true
	default:
		return false
	}
}

func isHexDigit(c byte) bool {
	return c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F'
}

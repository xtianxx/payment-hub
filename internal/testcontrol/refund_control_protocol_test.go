package testcontrol

import (
	"reflect"
	"testing"
)

// TestRefundControlProtocol freezes the v3 refund-control wire boundary. It
// proves that v3 is a separate explicit opt-in, that refund events use their
// own kinds, and that v1/v2 cannot carry refund observations.

const refundProtocolRefundID = "9f1e8d7c-6b5a-4c3d-8e2f-1a0b9c8d7e6f"

func refundProtocolV3Begin() Frame {
	return Frame{
		Version:    Version3,
		Type:       TypeBegin,
		RunID:      protocolTestRunID,
		Epoch:      protocolTestEpoch,
		Generation: 1,
		EventID:    protocolTestBeginID,
		Capability: CapabilityRefundControl,
	}
}

func refundProtocolV3AckBegin() Frame {
	frame := refundProtocolV3Begin()
	frame.Type = TypeAck
	frame.For = TypeBegin
	return frame
}

func refundProtocolV3Call(seq uint64, kind Kind, refundID string) Frame {
	return Frame{
		Version:    Version3,
		Type:       TypeCall,
		RunID:      protocolTestRunID,
		Epoch:      protocolTestEpoch,
		Generation: 1,
		Seq:        seq,
		EventID:    protocolTestBeginID + ":" + queryProtocolUint(seq),
		Kind:       kind,
		OrderID:    refundID,
	}
}

func refundProtocolV3Reach(seq uint64, point Point, refundID string) Frame {
	return Frame{
		Version:    Version3,
		Type:       TypeReach,
		RunID:      protocolTestRunID,
		Epoch:      protocolTestEpoch,
		Generation: 1,
		Seq:        seq,
		EventID:    protocolTestBeginID + ":" + queryProtocolUint(seq),
		Point:      point,
		OrderID:    refundID,
	}
}

func refundProtocolV3AckReach(seq uint64, action Action) Frame {
	return Frame{
		Version:    Version3,
		Type:       TypeAck,
		RunID:      protocolTestRunID,
		Epoch:      protocolTestEpoch,
		Generation: 1,
		Seq:        seq,
		EventID:    protocolTestBeginID + ":" + queryProtocolUint(seq),
		For:        TypeReach,
		Action:     action,
	}
}

func refundProtocolV3AckCall(seq uint64, directive *Directive) Frame {
	frame := Frame{
		Version:    Version3,
		Type:       TypeAck,
		RunID:      protocolTestRunID,
		Epoch:      protocolTestEpoch,
		Generation: 1,
		Seq:        seq,
		EventID:    protocolTestBeginID + ":" + queryProtocolUint(seq),
		For:        TypeCall,
	}
	if directive != nil {
		value := *directive
		frame.Directive = &value
	}
	return frame
}

func refundProtocolRoundTrip(t *testing.T, frame Frame) Frame {
	t.Helper()
	encoded, err := EncodeFrame(frame)
	if err != nil {
		t.Fatal("v3 refund frame failed to encode")
	}
	decoded, err := DecodeFrame(encoded)
	if err != nil {
		t.Fatal("v3 refund frame failed to decode")
	}
	if !reflect.DeepEqual(frame, decoded) {
		t.Fatal("v3 refund frame did not round-trip exactly")
	}
	return decoded
}

func refundProtocolRequireReject(t *testing.T, frame Frame) {
	t.Helper()
	encoded, err := EncodeFrame(frame)
	if err == nil {
		t.Fatal("invalid refund-control frame was accepted by encode")
	}
	if len(encoded) != 0 {
		t.Fatal("invalid refund-control encode returned bytes")
	}
}

func TestRefundControlProtocol(t *testing.T) {
	if Version3 != 3 {
		t.Fatal("v3 protocol version changed")
	}
	if CapabilityRefundControl != "refund-control-v1" {
		t.Fatal("refund-control capability literal changed")
	}
	if KindRefundInitiation != "REFUND_INITIATION" ||
		KindRefundVerification != "REFUND_VERIFICATION" {
		t.Fatal("refund kind literal changed")
	}

	t.Run("v3_begin_and_refund_calls_round_trip", func(t *testing.T) {
		refundProtocolRoundTrip(t, refundProtocolV3Begin())
		refundProtocolRoundTrip(t, refundProtocolV3AckBegin())
		refundProtocolRoundTrip(t, refundProtocolV3Call(1, KindRefundInitiation, refundProtocolRefundID))
		refundProtocolRoundTrip(t, refundProtocolV3Call(2, KindRefundVerification, refundProtocolRefundID))

		failed := DirectiveFailed
		refundProtocolRoundTrip(t, refundProtocolV3AckCall(1, &failed))
		refundProtocolRoundTrip(t, refundProtocolV3AckCall(1, nil))
	})

	t.Run("v3_keeps_query_control_compatible", func(t *testing.T) {
		applied := queryProtocolV2Applied(2, 1, protocolTestOrderID, QueryOutcomeUnavailable)
		applied.Version = Version3
		refundProtocolRoundTrip(t, applied)
	})

	t.Run("refund_kinds_require_v3", func(t *testing.T) {
		for _, version := range []int{Version, Version2} {
			for _, kind := range []Kind{KindRefundInitiation, KindRefundVerification} {
				frame := refundProtocolV3Call(1, kind, refundProtocolRefundID)
				frame.Version = version
				refundProtocolRequireReject(t, frame)
			}
		}
	})

	t.Run("begin_capability_is_fixed_per_version", func(t *testing.T) {
		v2WithRefund := refundProtocolV3Begin()
		v2WithRefund.Version = Version2
		refundProtocolRequireReject(t, v2WithRefund)

		v3WithQuery := refundProtocolV3Begin()
		v3WithQuery.Capability = CapabilityQueryControl
		refundProtocolRequireReject(t, v3WithQuery)

		v3WithoutCapability := refundProtocolV3Begin()
		v3WithoutCapability.Capability = ""
		refundProtocolRequireReject(t, v3WithoutCapability)

		v3AckWithQuery := refundProtocolV3AckBegin()
		v3AckWithQuery.Capability = CapabilityQueryControl
		refundProtocolRequireReject(t, v3AckWithQuery)
	})

	t.Run("refund_calls_reject_foreign_fields", func(t *testing.T) {
		withQueryDirective := refundProtocolV3Call(1, KindRefundInitiation, refundProtocolRefundID)
		value := QueryScenarioFailure
		withQueryDirective.QueryDirective = &value
		refundProtocolRequireReject(t, withQueryDirective)

		withDirective := refundProtocolV3Call(1, KindRefundInitiation, refundProtocolRefundID)
		directive := DirectiveFailed
		withDirective.Directive = &directive
		refundProtocolRequireReject(t, withDirective)

		unknownKind := refundProtocolV3Call(1, Kind("REFUND_UNKNOWN"), refundProtocolRefundID)
		refundProtocolRequireReject(t, unknownKind)
	})
}

func TestRefundPhaseProtocol(t *testing.T) {
	wantPoints := map[Point]string{
		PointRefundRegistering:   "REFUND_REGISTERING",
		PointRefundRegistered:    "REFUND_REGISTERED",
		PointRefundMockSaving:    "REFUND_MOCK_SAVING",
		PointRefundMockCommitted: "REFUND_MOCK_COMMITTED",
		PointRefundVerifying:     "REFUND_VERIFYING",
		PointRefundConfirming:    "REFUND_CONFIRMING",
		PointRefundConfirmed:     "REFUND_CONFIRMED",
	}
	for point, want := range wantPoints {
		if string(point) != want {
			t.Fatal("refund phase point literal changed")
		}
	}
	if ActionRollbackHidden != "rollback_hidden" {
		t.Fatal("rollback_hidden action literal changed")
	}

	t.Run("v3_refund_phases_round_trip", func(t *testing.T) {
		seq := uint64(1)
		for point := range wantPoints {
			refundProtocolRoundTrip(t, refundProtocolV3Reach(seq, point, refundProtocolRefundID))
			seq++
		}
		refundProtocolRoundTrip(t, refundProtocolV3AckReach(1, ActionRollbackHidden))
	})

	t.Run("refund_phases_require_v3", func(t *testing.T) {
		for _, version := range []int{Version, Version2} {
			for point := range wantPoints {
				frame := refundProtocolV3Reach(1, point, refundProtocolRefundID)
				frame.Version = version
				refundProtocolRequireReject(t, frame)
			}
		}
	})

	t.Run("rollback_hidden_requires_v3", func(t *testing.T) {
		for _, version := range []int{Version, Version2} {
			frame := refundProtocolV3AckReach(1, ActionRollbackHidden)
			frame.Version = version
			refundProtocolRequireReject(t, frame)
		}
	})

	t.Run("unsealed_failed_requires_v3", func(t *testing.T) {
		if DirectiveUnsealedFailed != "UNSEALED_FAILED" {
			t.Fatal("unsealed failed directive literal changed")
		}
		directive := DirectiveUnsealedFailed
		frame := refundProtocolV3AckCall(1, &directive)
		refundProtocolRoundTrip(t, frame)
		for _, version := range []int{Version, Version2} {
			legacy := frame
			legacy.Version = version
			refundProtocolRequireReject(t, legacy)
		}
	})

	t.Run("refund_phases_reject_foreign_proof_fields", func(t *testing.T) {
		callSeq := uint64(1)
		directive := DirectiveFailed
		withPaymentProof := refundProtocolV3Reach(2, PointRefundRegistered, refundProtocolRefundID)
		withPaymentProof.PaymentCallSeq = &callSeq
		withPaymentProof.AppliedResult = &directive
		refundProtocolRequireReject(t, withPaymentProof)

		queryCallSeq := uint64(1)
		outcome := QueryOutcomeFound
		withQueryProof := refundProtocolV3Reach(2, PointRefundRegistered, refundProtocolRefundID)
		withQueryProof.QueryCallSeq = &queryCallSeq
		withQueryProof.QueryOutcome = &outcome
		refundProtocolRequireReject(t, withQueryProof)
	})
}

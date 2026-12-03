package refund

import (
	"errors"
	"strings"
	"testing"
	"time"

	"payment-hub/internal/payment"
)

const refundDomainTestOtherPaymentID = payment.PaymentOrderID("2a1b0c9d-8e7f-4a5b-9c6d-7e8f9a0b1c2d")

func refundDomainTestCheckErr(t *testing.T, got, want error) {
	t.Helper()
	if want == nil {
		if got != nil {
			t.Fatalf("unexpected error: %v", got)
		}
		return
	}
	if !errors.Is(got, want) {
		t.Fatalf("error = %v, want errors.Is(error, %v)", got, want)
	}
}

func TestValidateRefundOrderNo(t *testing.T) {
	cases := []struct {
		name    string
		value   string
		wantErr error
	}{
		{name: "single_letter", value: "a"},
		{name: "single_upper", value: "Z"},
		{name: "single_digit", value: "0"},
		{name: "hyphen_only", value: "-"},
		{name: "underscore_only", value: "_"},
		{name: "mixed", value: "A-z_09"},
		{name: "upper_case_preserved", value: "RefundOrderNo"},
		{name: "lower_case_preserved", value: "refundorderno"},
		{name: "max_64", value: strings.Repeat("a", 64)},
		{name: "empty", value: "", wantErr: ErrInvalidRefundOrderNo},
		{name: "65_chars", value: strings.Repeat("a", 65), wantErr: ErrInvalidRefundOrderNo},
		{name: "leading_space", value: " refund", wantErr: ErrInvalidRefundOrderNo},
		{name: "trailing_space", value: "refund ", wantErr: ErrInvalidRefundOrderNo},
		{name: "internal_space", value: "ref und", wantErr: ErrInvalidRefundOrderNo},
		{name: "newline", value: "refund\n", wantErr: ErrInvalidRefundOrderNo},
		{name: "tab", value: "refund\t", wantErr: ErrInvalidRefundOrderNo},
		{name: "carriage_return", value: "refund\r", wantErr: ErrInvalidRefundOrderNo},
		{name: "nul", value: "refund\x00", wantErr: ErrInvalidRefundOrderNo},
		{name: "slash", value: "refund/1", wantErr: ErrInvalidRefundOrderNo},
		{name: "dot", value: "refund.1", wantErr: ErrInvalidRefundOrderNo},
		{name: "colon", value: "refund:1", wantErr: ErrInvalidRefundOrderNo},
		{name: "plus", value: "refund+1", wantErr: ErrInvalidRefundOrderNo},
		{name: "percent", value: "refund%201", wantErr: ErrInvalidRefundOrderNo},
		{name: "question_mark", value: "refund?", wantErr: ErrInvalidRefundOrderNo},
		{name: "cjk", value: "退款单号", wantErr: ErrInvalidRefundOrderNo},
		{name: "fullwidth", value: "Ａ", wantErr: ErrInvalidRefundOrderNo},
		{name: "combining_mark", value: "e\u0301", wantErr: ErrInvalidRefundOrderNo},
		{name: "invalid_utf8", value: string([]byte{0xff}), wantErr: ErrInvalidRefundOrderNo},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			refundDomainTestCheckErr(t, ValidateRefundOrderNo(tc.value), tc.wantErr)
		})
	}
}

func TestValidatePaymentOrderID(t *testing.T) {
	cases := []struct {
		name    string
		value   payment.PaymentOrderID
		wantErr error
	}{
		{name: "canonical_lower", value: refundDomainTestPaymentID},
		{name: "canonical_upper_hex", value: "1F0A2B3C-4D5E-4F60-8A9B-0C1D2E3F4A5B"},
		{name: "empty", value: "", wantErr: ErrInvalidPaymentOrderID},
		{name: "not_a_uuid", value: "not-a-uuid", wantErr: ErrInvalidPaymentOrderID},
		{name: "version_1", value: "1f0a2b3c-4d5e-1f60-8a9b-0c1d2e3f4a5b", wantErr: ErrInvalidPaymentOrderID},
		{name: "bad_variant", value: "1f0a2b3c-4d5e-4f60-ca9b-0c1d2e3f4a5b", wantErr: ErrInvalidPaymentOrderID},
		{name: "urn_prefix", value: "urn:uuid:1f0a2b3c-4d5e-4f60-8a9b-0c1d2e3f4a5b", wantErr: ErrInvalidPaymentOrderID},
		{name: "braces", value: "{1f0a2b3c-4d5e-4f60-8a9b-0c1d2e3f4a5b}", wantErr: ErrInvalidPaymentOrderID},
		{name: "too_short", value: "1f0a2b3c-4d5e-4f60-8a9b-0c1d2e3f4a5", wantErr: ErrInvalidPaymentOrderID},
		{name: "too_long", value: "1f0a2b3c-4d5e-4f60-8a9b-0c1d2e3f4a5bb", wantErr: ErrInvalidPaymentOrderID},
		{name: "missing_hyphen", value: "1f0a2b3c4d5e-4f60-8a9b-0c1d2e3f4a5b", wantErr: ErrInvalidPaymentOrderID},
		{name: "non_hex", value: "1f0a2b3c-4d5e-4f60-8a9b-0c1d2e3f4a5z", wantErr: ErrInvalidPaymentOrderID},
		{name: "padded", value: " 1f0a2b3c-4d5e-4f60-8a9b-0c1d2e3f4a5b ", wantErr: ErrInvalidPaymentOrderID},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			refundDomainTestCheckErr(t, ValidatePaymentOrderID(tc.value), tc.wantErr)
		})
	}
}

func TestValidateRefundOrderID(t *testing.T) {
	cases := []struct {
		name    string
		value   RefundOrderID
		wantErr error
	}{
		{name: "canonical_lower", value: refundDomainTestOrderID},
		{name: "canonical_upper_hex", value: "8B3E19BD-909A-467D-94C7-BF713984F03C"},
		{name: "empty", value: "", wantErr: ErrInvalidRefundOrderID},
		{name: "not_a_uuid", value: "refund-1", wantErr: ErrInvalidRefundOrderID},
		{name: "version_1", value: "8b3e19bd-909a-167d-94c7-bf713984f03c", wantErr: ErrInvalidRefundOrderID},
		{name: "bad_variant", value: "8b3e19bd-909a-467d-c4c7-bf713984f03c", wantErr: ErrInvalidRefundOrderID},
		{name: "missing_hyphen", value: "8b3e19bd909a-467d-94c7-bf713984f03c", wantErr: ErrInvalidRefundOrderID},
		{name: "padded", value: " 8b3e19bd-909a-467d-94c7-bf713984f03c", wantErr: ErrInvalidRefundOrderID},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			refundDomainTestCheckErr(t, ValidateRefundOrderID(tc.value), tc.wantErr)
		})
	}
}

func TestValidateRefundOrder(t *testing.T) {
	cases := []struct {
		name    string
		mutate  func(*RefundOrder)
		wantErr error
	}{
		{name: "unknown", mutate: nil},
		{name: "succeeded", mutate: func(order *RefundOrder) {
			order.Result = ResultSucceeded
			order.ConfirmedAt = refundDomainTestTimePtr(refundDomainTestTime())
		}},
		{name: "failed", mutate: func(order *RefundOrder) {
			order.Result = ResultFailed
			order.ConfirmedAt = refundDomainTestTimePtr(refundDomainTestTime())
		}},
		{name: "uppercase_uuids", mutate: func(order *RefundOrder) {
			order.ID = "8B3E19BD-909A-467D-94C7-BF713984F03C"
			order.PaymentOrderID = "1F0A2B3C-4D5E-4F60-8A9B-0C1D2E3F4A5B"
		}},
		{name: "max_order_no", mutate: func(order *RefundOrder) {
			order.RefundOrderNo = strings.Repeat("a", 64)
		}},
		{name: "fixed_zone_zero", mutate: func(order *RefundOrder) {
			order.RegisteredAt = time.Date(2026, 12, 3, 10, 0, 0, 0, time.FixedZone("UTC+0", 0))
		}},
		{name: "invalid_id", mutate: func(order *RefundOrder) {
			order.ID = "not-a-uuid"
		}, wantErr: ErrInvalidRefundOrder},
		{name: "empty_client", mutate: func(order *RefundOrder) {
			order.ClientID = ""
		}, wantErr: ErrInvalidRefundOrder},
		{name: "client_65", mutate: func(order *RefundOrder) {
			order.ClientID = strings.Repeat("c", 65)
		}, wantErr: ErrInvalidRefundOrder},
		{name: "empty_order_no", mutate: func(order *RefundOrder) {
			order.RefundOrderNo = ""
		}, wantErr: ErrInvalidRefundOrder},
		{name: "order_no_65", mutate: func(order *RefundOrder) {
			order.RefundOrderNo = strings.Repeat("r", 65)
		}, wantErr: ErrInvalidRefundOrder},
		{name: "order_no_space", mutate: func(order *RefundOrder) {
			order.RefundOrderNo = "refund 1"
		}, wantErr: ErrInvalidRefundOrder},
		{name: "invalid_payment_id", mutate: func(order *RefundOrder) {
			order.PaymentOrderID = "not-a-uuid"
		}, wantErr: ErrInvalidRefundOrder},
		{name: "amount_min", mutate: func(order *RefundOrder) {
			order.Amount = 1
		}},
		{name: "amount_max", mutate: func(order *RefundOrder) {
			order.Amount = 1_000_000
		}},
		{name: "amount_zero", mutate: func(order *RefundOrder) {
			order.Amount = 0
		}, wantErr: ErrInvalidRefundOrder},
		{name: "amount_negative", mutate: func(order *RefundOrder) {
			order.Amount = -1
		}, wantErr: ErrInvalidRefundOrder},
		{name: "amount_above_max", mutate: func(order *RefundOrder) {
			order.Amount = 1_000_001
		}, wantErr: ErrInvalidRefundOrder},
		{name: "empty_currency", mutate: func(order *RefundOrder) {
			order.Currency = ""
		}, wantErr: ErrInvalidRefundOrder},
		{name: "lowercase_currency", mutate: func(order *RefundOrder) {
			order.Currency = "cny"
		}, wantErr: ErrInvalidRefundOrder},
		{name: "usd_currency", mutate: func(order *RefundOrder) {
			order.Currency = "USD"
		}, wantErr: ErrInvalidRefundOrder},
		{name: "empty_result", mutate: func(order *RefundOrder) {
			order.Result = Result("")
		}, wantErr: ErrInvalidRefundOrder},
		{name: "pending_result", mutate: func(order *RefundOrder) {
			order.Result = Result("PENDING")
		}, wantErr: ErrInvalidRefundOrder},
		{name: "unknown_with_confirmed", mutate: func(order *RefundOrder) {
			order.ConfirmedAt = refundDomainTestTimePtr(refundDomainTestTime())
		}, wantErr: ErrInvalidRefundOrder},
		{name: "succeeded_without_confirmed", mutate: func(order *RefundOrder) {
			order.Result = ResultSucceeded
		}, wantErr: ErrInvalidRefundOrder},
		{name: "failed_without_confirmed", mutate: func(order *RefundOrder) {
			order.Result = ResultFailed
		}, wantErr: ErrInvalidRefundOrder},
		{name: "succeeded_non_utc_confirmed", mutate: func(order *RefundOrder) {
			order.Result = ResultSucceeded
			order.ConfirmedAt = refundDomainTestTimePtr(
				time.Date(2026, 12, 3, 18, 0, 0, 0, time.FixedZone("CST", 8*60*60)),
			)
		}, wantErr: ErrInvalidRefundOrder},
		{name: "registered_non_utc", mutate: func(order *RefundOrder) {
			order.RegisteredAt = time.Date(2026, 12, 3, 18, 0, 0, 0, time.FixedZone("CST", 8*60*60))
		}, wantErr: ErrInvalidRefundOrder},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			order := refundDomainTestOrder()
			if tc.mutate != nil {
				tc.mutate(&order)
			}
			refundDomainTestCheckErr(t, ValidateRefundOrder(order), tc.wantErr)
		})
	}
}

func TestValidateRegisterRefundInput(t *testing.T) {
	cases := []struct {
		name    string
		mutate  func(*RegisterRefundInput)
		wantErr error
	}{
		{name: "valid", mutate: nil},
		{name: "zero_refund_id", mutate: func(input *RegisterRefundInput) {
			input.ID = ""
		}, wantErr: ErrInvalidRefundOrderID},
		{name: "invalid_refund_id", mutate: func(input *RegisterRefundInput) {
			input.ID = "not-a-uuid"
		}, wantErr: ErrInvalidRefundOrderID},
		{name: "empty_client", mutate: func(input *RegisterRefundInput) {
			input.ClientID = ""
		}, wantErr: ErrInvalidClientID},
		{name: "client_65", mutate: func(input *RegisterRefundInput) {
			input.ClientID = strings.Repeat("c", 65)
		}, wantErr: ErrInvalidClientID},
		{name: "empty_order_no", mutate: func(input *RegisterRefundInput) {
			input.RefundOrderNo = ""
		}, wantErr: ErrInvalidRefundOrderNo},
		{name: "order_no_65", mutate: func(input *RegisterRefundInput) {
			input.RefundOrderNo = strings.Repeat("r", 65)
		}, wantErr: ErrInvalidRefundOrderNo},
		{name: "invalid_payment_id", mutate: func(input *RegisterRefundInput) {
			input.PaymentOrderID = "not-a-uuid"
		}, wantErr: ErrInvalidPaymentOrderID},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			input := RegisterRefundInput{
				ID:             refundDomainTestOrderID,
				ClientID:       refundDomainTestClientID,
				RefundOrderNo:  refundDomainTestOrderNo,
				PaymentOrderID: refundDomainTestPaymentID,
			}
			if tc.mutate != nil {
				tc.mutate(&input)
			}
			refundDomainTestCheckErr(t, ValidateRegisterRefundInput(input), tc.wantErr)
		})
	}
}

func TestValidateRegistrationDecision(t *testing.T) {
	unknown := refundDomainTestOrder()
	succeeded := refundDomainTestConfirmedOrder(ResultSucceeded)
	failed := refundDomainTestConfirmedOrder(ResultFailed)
	blockingUnknown := &BlockingRefund{RefundOrderNo: "refund-existing", Result: ResultUnknown}
	blockingSucceeded := &BlockingRefund{RefundOrderNo: "refund-existing", Result: ResultSucceeded}

	cases := []struct {
		name     string
		decision RegistrationDecision
		wantErr  error
	}{
		{
			name:     "created_unknown",
			decision: RegistrationDecision{Outcome: RegistrationCreated, Order: &unknown},
		},
		{
			name:     "created_succeeded",
			decision: RegistrationDecision{Outcome: RegistrationCreated, Order: &succeeded},
			wantErr:  ErrInvalidRegistrationDecision,
		},
		{
			name:     "created_failed",
			decision: RegistrationDecision{Outcome: RegistrationCreated, Order: &failed},
			wantErr:  ErrInvalidRegistrationDecision,
		},
		{
			name:     "created_missing_order",
			decision: RegistrationDecision{Outcome: RegistrationCreated},
			wantErr:  ErrInvalidRegistrationDecision,
		},
		{
			name: "created_with_blocking",
			decision: RegistrationDecision{
				Outcome:  RegistrationCreated,
				Order:    &unknown,
				Blocking: blockingUnknown,
			},
			wantErr: ErrInvalidRegistrationDecision,
		},
		{
			name:     "created_invalid_order",
			decision: RegistrationDecision{Outcome: RegistrationCreated, Order: refundDomainTestInvalidOrder()},
			wantErr:  ErrInvalidRegistrationDecision,
		},
		{
			name:     "reused_unknown",
			decision: RegistrationDecision{Outcome: RegistrationReused, Order: &unknown},
		},
		{
			name:     "reused_succeeded",
			decision: RegistrationDecision{Outcome: RegistrationReused, Order: &succeeded},
		},
		{
			name:     "reused_failed",
			decision: RegistrationDecision{Outcome: RegistrationReused, Order: &failed},
		},
		{
			name:     "reused_missing_order",
			decision: RegistrationDecision{Outcome: RegistrationReused},
			wantErr:  ErrInvalidRegistrationDecision,
		},
		{
			name: "reused_with_blocking",
			decision: RegistrationDecision{
				Outcome:  RegistrationReused,
				Order:    &unknown,
				Blocking: blockingUnknown,
			},
			wantErr: ErrInvalidRegistrationDecision,
		},
		{
			name:     "indeterminate_no_read_back",
			decision: RegistrationDecision{Outcome: RegistrationIndeterminate},
		},
		{
			name:     "indeterminate_read_back_unknown",
			decision: RegistrationDecision{Outcome: RegistrationIndeterminate, Order: &unknown},
		},
		{
			name:     "indeterminate_read_back_succeeded",
			decision: RegistrationDecision{Outcome: RegistrationIndeterminate, Order: &succeeded},
		},
		{
			name:     "indeterminate_read_back_invalid",
			decision: RegistrationDecision{Outcome: RegistrationIndeterminate, Order: refundDomainTestInvalidOrder()},
			wantErr:  ErrInvalidRegistrationDecision,
		},
		{
			name: "indeterminate_with_blocking",
			decision: RegistrationDecision{
				Outcome:  RegistrationIndeterminate,
				Blocking: blockingUnknown,
			},
			wantErr: ErrInvalidRegistrationDecision,
		},
		{
			name:     "order_no_conflict",
			decision: RegistrationDecision{Outcome: RegistrationOrderNoConflict},
		},
		{
			name:     "order_no_conflict_with_order",
			decision: RegistrationDecision{Outcome: RegistrationOrderNoConflict, Order: &unknown},
			wantErr:  ErrInvalidRegistrationDecision,
		},
		{
			name:     "payment_not_found",
			decision: RegistrationDecision{Outcome: RegistrationPaymentNotFound},
		},
		{
			name:     "payment_not_refundable",
			decision: RegistrationDecision{Outcome: RegistrationPaymentNotRefundable},
		},
		{
			name:     "blocked_unknown",
			decision: RegistrationDecision{Outcome: RegistrationBlocked, Blocking: blockingUnknown},
		},
		{
			name:     "blocked_succeeded",
			decision: RegistrationDecision{Outcome: RegistrationBlocked, Blocking: blockingSucceeded},
		},
		{
			name: "blocked_failed",
			decision: RegistrationDecision{
				Outcome:  RegistrationBlocked,
				Blocking: &BlockingRefund{RefundOrderNo: "refund-existing", Result: ResultFailed},
			},
			wantErr: ErrInvalidRegistrationDecision,
		},
		{
			name:     "blocked_missing_blocking",
			decision: RegistrationDecision{Outcome: RegistrationBlocked},
			wantErr:  ErrInvalidRegistrationDecision,
		},
		{
			name: "blocked_with_order",
			decision: RegistrationDecision{
				Outcome:  RegistrationBlocked,
				Order:    &unknown,
				Blocking: blockingUnknown,
			},
			wantErr: ErrInvalidRegistrationDecision,
		},
		{
			name: "blocked_empty_order_no",
			decision: RegistrationDecision{
				Outcome:  RegistrationBlocked,
				Blocking: &BlockingRefund{RefundOrderNo: "", Result: ResultUnknown},
			},
			wantErr: ErrInvalidRegistrationDecision,
		},
		{
			name: "blocked_order_no_65",
			decision: RegistrationDecision{
				Outcome:  RegistrationBlocked,
				Blocking: &BlockingRefund{RefundOrderNo: strings.Repeat("r", 65), Result: ResultUnknown},
			},
			wantErr: ErrInvalidRegistrationDecision,
		},
		{
			name: "blocked_invalid_result",
			decision: RegistrationDecision{
				Outcome:  RegistrationBlocked,
				Blocking: &BlockingRefund{RefundOrderNo: "refund-existing", Result: Result("PENDING")},
			},
			wantErr: ErrInvalidRegistrationDecision,
		},
		{
			name:     "zero_outcome",
			decision: RegistrationDecision{},
			wantErr:  ErrInvalidRegistrationDecision,
		},
		{
			name:     "unknown_outcome",
			decision: RegistrationDecision{Outcome: RegistrationOutcome("OTHER")},
			wantErr:  ErrInvalidRegistrationDecision,
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			refundDomainTestCheckErr(t, ValidateRegistrationDecision(tc.decision), tc.wantErr)
		})
	}
}

func refundDomainTestInvalidOrder() *RefundOrder {
	order := refundDomainTestOrder()
	order.Amount = 0
	return &order
}

// refundDomainTestForgedFact builds an in-package value with private fields
// populated directly. External callers cannot construct this; tests use it to
// exercise field validation and unsealed values.
func refundDomainTestForgedFact() MockRefundFact {
	return MockRefundFact{
		refundID:       refundDomainTestOrderID,
		paymentOrderID: refundDomainTestPaymentID,
		amount:         100,
		currency:       "CNY",
		result:         ResultSucceeded,
		decidedAt:      refundDomainTestTime(),
		sealed:         true,
	}
}

func TestValidateMockRefundFact(t *testing.T) {
	cases := []struct {
		name    string
		mutate  func(*MockRefundFact)
		wantErr error
	}{
		{name: "sealed_succeeded", mutate: nil},
		{name: "sealed_failed", mutate: func(fact *MockRefundFact) {
			fact.result = ResultFailed
		}},
		{name: "uppercase_uuids", mutate: func(fact *MockRefundFact) {
			fact.refundID = "8B3E19BD-909A-467D-94C7-BF713984F03C"
			fact.paymentOrderID = "1F0A2B3C-4D5E-4F60-8A9B-0C1D2E3F4A5B"
		}},
		{name: "amount_min", mutate: func(fact *MockRefundFact) {
			fact.amount = 1
		}},
		{name: "amount_max", mutate: func(fact *MockRefundFact) {
			fact.amount = 1_000_000
		}},
		{name: "zero_fact", mutate: func(fact *MockRefundFact) {
			*fact = MockRefundFact{}
		}, wantErr: ErrInvalidMockRefundEvidence},
		{name: "unsealed_succeeded", mutate: func(fact *MockRefundFact) {
			fact.sealed = false
		}, wantErr: ErrInvalidMockRefundEvidence},
		{name: "unsealed_failed", mutate: func(fact *MockRefundFact) {
			fact.result = ResultFailed
			fact.sealed = false
		}, wantErr: ErrInvalidMockRefundEvidence},
		{name: "missing_refund_id", mutate: func(fact *MockRefundFact) {
			fact.refundID = ""
		}, wantErr: ErrInvalidMockRefundEvidence},
		{name: "invalid_refund_id", mutate: func(fact *MockRefundFact) {
			fact.refundID = "not-a-uuid"
		}, wantErr: ErrInvalidMockRefundEvidence},
		{name: "invalid_payment_id", mutate: func(fact *MockRefundFact) {
			fact.paymentOrderID = "not-a-uuid"
		}, wantErr: ErrInvalidMockRefundEvidence},
		{name: "amount_zero", mutate: func(fact *MockRefundFact) {
			fact.amount = 0
		}, wantErr: ErrInvalidMockRefundEvidence},
		{name: "amount_negative", mutate: func(fact *MockRefundFact) {
			fact.amount = -1
		}, wantErr: ErrInvalidMockRefundEvidence},
		{name: "amount_above_max", mutate: func(fact *MockRefundFact) {
			fact.amount = 1_000_001
		}, wantErr: ErrInvalidMockRefundEvidence},
		{name: "empty_currency", mutate: func(fact *MockRefundFact) {
			fact.currency = ""
		}, wantErr: ErrInvalidMockRefundEvidence},
		{name: "lowercase_currency", mutate: func(fact *MockRefundFact) {
			fact.currency = "cny"
		}, wantErr: ErrInvalidMockRefundEvidence},
		{name: "usd_currency", mutate: func(fact *MockRefundFact) {
			fact.currency = "USD"
		}, wantErr: ErrInvalidMockRefundEvidence},
		{name: "unknown_result", mutate: func(fact *MockRefundFact) {
			fact.result = ResultUnknown
		}, wantErr: ErrInvalidMockRefundEvidence},
		{name: "empty_result", mutate: func(fact *MockRefundFact) {
			fact.result = Result("")
		}, wantErr: ErrInvalidMockRefundEvidence},
		{name: "zero_decided_at", mutate: func(fact *MockRefundFact) {
			fact.decidedAt = time.Time{}
		}, wantErr: ErrInvalidMockRefundEvidence},
		{name: "non_utc_decided_at", mutate: func(fact *MockRefundFact) {
			fact.decidedAt = time.Date(2026, 12, 3, 18, 0, 0, 0, time.FixedZone("CST", 8*60*60))
		}, wantErr: ErrInvalidMockRefundEvidence},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			fact := refundDomainTestForgedFact()
			if tc.mutate != nil {
				tc.mutate(&fact)
			}
			refundDomainTestCheckErr(t, ValidateMockRefundFact(fact), tc.wantErr)
		})
	}
}

func refundDomainTestEvidence(source MockRefundEvidenceSource) MockRefundEvidence {
	fact := refundDomainTestSealedFact()
	return MockRefundEvidence{Source: source, Fact: &fact}
}

func refundDomainTestEvidenceWithFact(source MockRefundEvidenceSource, fact MockRefundFact) MockRefundEvidence {
	return MockRefundEvidence{Source: source, Fact: &fact}
}

func TestConfirmableMockResult(t *testing.T) {
	cases := []struct {
		name    string
		build   func() (RefundOrder, MockRefundEvidence)
		want    Result
		wantErr error
	}{
		{
			name: "initiation_succeeded",
			build: func() (RefundOrder, MockRefundEvidence) {
				return refundDomainTestOrder(), refundDomainTestEvidence(MockRefundSourceInitiation)
			},
			want: ResultSucceeded,
		},
		{
			name: "initiation_failed",
			build: func() (RefundOrder, MockRefundEvidence) {
				fact := refundDomainTestSealedFactFor(
					refundDomainTestOrderID,
					refundDomainTestPaymentID,
					100,
					"CNY",
					ResultFailed,
				)
				return refundDomainTestOrder(), refundDomainTestEvidenceWithFact(MockRefundSourceInitiation, fact)
			},
			want: ResultFailed,
		},
		{
			name: "verification_succeeded",
			build: func() (RefundOrder, MockRefundEvidence) {
				return refundDomainTestOrder(), refundDomainTestEvidence(MockRefundSourceVerification)
			},
			want: ResultSucceeded,
		},
		{
			name: "verification_failed",
			build: func() (RefundOrder, MockRefundEvidence) {
				fact := refundDomainTestSealedFactFor(
					refundDomainTestOrderID,
					refundDomainTestPaymentID,
					100,
					"CNY",
					ResultFailed,
				)
				return refundDomainTestOrder(), refundDomainTestEvidenceWithFact(MockRefundSourceVerification, fact)
			},
			want: ResultFailed,
		},
		{
			name: "nil_fact",
			build: func() (RefundOrder, MockRefundEvidence) {
				return refundDomainTestOrder(), MockRefundEvidence{Source: MockRefundSourceInitiation}
			},
			wantErr: ErrInvalidMockRefundEvidence,
		},
		{
			name: "empty_source",
			build: func() (RefundOrder, MockRefundEvidence) {
				return refundDomainTestOrder(), refundDomainTestEvidence("")
			},
			wantErr: ErrInvalidMockRefundEvidence,
		},
		{
			name: "unknown_source",
			build: func() (RefundOrder, MockRefundEvidence) {
				return refundDomainTestOrder(), refundDomainTestEvidence(MockRefundEvidenceSource("OTHER"))
			},
			wantErr: ErrInvalidMockRefundEvidence,
		},
		{
			name: "unsealed_matching_failure",
			build: func() (RefundOrder, MockRefundEvidence) {
				fact := refundDomainTestForgedFact()
				fact.result = ResultFailed
				fact.sealed = false
				return refundDomainTestOrder(), refundDomainTestEvidenceWithFact(MockRefundSourceInitiation, fact)
			},
			wantErr: ErrInvalidMockRefundEvidence,
		},
		{
			name: "unsealed_matching_success",
			build: func() (RefundOrder, MockRefundEvidence) {
				fact := refundDomainTestForgedFact()
				fact.sealed = false
				return refundDomainTestOrder(), refundDomainTestEvidenceWithFact(MockRefundSourceVerification, fact)
			},
			wantErr: ErrInvalidMockRefundEvidence,
		},
		{
			name: "unknown_result",
			build: func() (RefundOrder, MockRefundEvidence) {
				fact := refundDomainTestForgedFact()
				fact.result = ResultUnknown
				return refundDomainTestOrder(), refundDomainTestEvidenceWithFact(MockRefundSourceInitiation, fact)
			},
			wantErr: ErrInvalidMockRefundEvidence,
		},
		{
			name: "missing_refund_id",
			build: func() (RefundOrder, MockRefundEvidence) {
				fact := refundDomainTestForgedFact()
				fact.refundID = ""
				return refundDomainTestOrder(), refundDomainTestEvidenceWithFact(MockRefundSourceInitiation, fact)
			},
			wantErr: ErrInvalidMockRefundEvidence,
		},
		{
			name: "mismatched_refund_id",
			build: func() (RefundOrder, MockRefundEvidence) {
				fact := refundDomainTestSealedFactFor(
					refundDomainTestOtherID,
					refundDomainTestPaymentID,
					100,
					"CNY",
					ResultSucceeded,
				)
				return refundDomainTestOrder(), refundDomainTestEvidenceWithFact(MockRefundSourceInitiation, fact)
			},
			wantErr: ErrMockRefundMismatch,
		},
		{
			name: "mismatched_payment_id",
			build: func() (RefundOrder, MockRefundEvidence) {
				fact := refundDomainTestSealedFactFor(
					refundDomainTestOrderID,
					refundDomainTestOtherPaymentID,
					100,
					"CNY",
					ResultSucceeded,
				)
				return refundDomainTestOrder(), refundDomainTestEvidenceWithFact(MockRefundSourceInitiation, fact)
			},
			wantErr: ErrMockRefundMismatch,
		},
		{
			name: "mismatched_amount",
			build: func() (RefundOrder, MockRefundEvidence) {
				fact := refundDomainTestSealedFactFor(
					refundDomainTestOrderID,
					refundDomainTestPaymentID,
					101,
					"CNY",
					ResultSucceeded,
				)
				return refundDomainTestOrder(), refundDomainTestEvidenceWithFact(MockRefundSourceInitiation, fact)
			},
			wantErr: ErrMockRefundMismatch,
		},
		{
			name: "invalid_currency",
			build: func() (RefundOrder, MockRefundEvidence) {
				fact := refundDomainTestForgedFact()
				fact.currency = "USD"
				return refundDomainTestOrder(), refundDomainTestEvidenceWithFact(MockRefundSourceInitiation, fact)
			},
			wantErr: ErrInvalidMockRefundEvidence,
		},
		{
			name: "zero_decided_at",
			build: func() (RefundOrder, MockRefundEvidence) {
				fact := refundDomainTestForgedFact()
				fact.decidedAt = time.Time{}
				return refundDomainTestOrder(), refundDomainTestEvidenceWithFact(MockRefundSourceVerification, fact)
			},
			wantErr: ErrInvalidMockRefundEvidence,
		},
		{
			name: "order_already_succeeded",
			build: func() (RefundOrder, MockRefundEvidence) {
				return refundDomainTestConfirmedOrder(ResultSucceeded),
					refundDomainTestEvidence(MockRefundSourceVerification)
			},
			wantErr: ErrRefundResultAlreadyConfirmed,
		},
		{
			name: "order_already_failed",
			build: func() (RefundOrder, MockRefundEvidence) {
				return refundDomainTestConfirmedOrder(ResultFailed),
					refundDomainTestEvidence(MockRefundSourceVerification)
			},
			wantErr: ErrRefundResultAlreadyConfirmed,
		},
		{
			name: "order_invalid_amount",
			build: func() (RefundOrder, MockRefundEvidence) {
				order := refundDomainTestOrder()
				order.Amount = 0
				return order, refundDomainTestEvidence(MockRefundSourceInitiation)
			},
			wantErr: ErrInvalidRefundOrder,
		},
		{
			name: "order_invalid_order_no",
			build: func() (RefundOrder, MockRefundEvidence) {
				order := refundDomainTestOrder()
				order.RefundOrderNo = ""
				return order, refundDomainTestEvidence(MockRefundSourceInitiation)
			},
			wantErr: ErrInvalidRefundOrder,
		},
		{
			name: "order_invalid_refund_id",
			build: func() (RefundOrder, MockRefundEvidence) {
				order := refundDomainTestOrder()
				order.ID = "not-a-uuid"
				return order, refundDomainTestEvidence(MockRefundSourceInitiation)
			},
			wantErr: ErrInvalidRefundOrder,
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			order, evidence := tc.build()
			got, err := ConfirmableMockResult(order, evidence)
			refundDomainTestCheckErr(t, err, tc.wantErr)
			if tc.wantErr != nil {
				if got != Result("") {
					t.Fatalf("result = %q, want zero result on error", got)
				}
				return
			}
			if got != tc.want {
				t.Fatalf("result = %q, want %q", got, tc.want)
			}
		})
	}
}

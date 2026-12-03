package refund

import (
	"context"
	"errors"
	"testing"
	"time"

	"payment-hub/internal/payment"
)

type refundServiceStoreStub struct {
	register func(context.Context, RegisterRefundInput) (RegistrationDecision, error)
	lookup   func(context.Context, QueryInput) (RefundOrder, bool, error)
	confirm  func(context.Context, RefundOrder, Result) (RefundOrder, error)
}

func (s refundServiceStoreStub) RegisterRefund(ctx context.Context, in RegisterRefundInput) (RegistrationDecision, error) {
	return s.register(ctx, in)
}

func (s refundServiceStoreStub) LookupRefund(ctx context.Context, in QueryInput) (RefundOrder, bool, error) {
	return s.lookup(ctx, in)
}

func (s refundServiceStoreStub) ConfirmRefund(ctx context.Context, order RefundOrder, result Result) (RefundOrder, error) {
	return s.confirm(ctx, order, result)
}

type refundServiceMockStub struct {
	initiate func(context.Context, RefundOrder) (MockRefundEvidence, error)
	verify   func(context.Context, RefundOrder) (MockRefundEvidence, error)
}

func (m refundServiceMockStub) InitiateRefund(ctx context.Context, order RefundOrder) (MockRefundEvidence, error) {
	return m.initiate(ctx, order)
}

func (m refundServiceMockStub) VerifyRefund(ctx context.Context, order RefundOrder) (MockRefundEvidence, error) {
	return m.verify(ctx, order)
}

func refundServiceOrder(in RegisterRefundInput) RefundOrder {
	return RefundOrder{
		ID: in.ID, ClientID: in.ClientID, RefundOrderNo: in.RefundOrderNo,
		PaymentOrderID: in.PaymentOrderID, Amount: 100, Currency: "CNY",
		Result: ResultUnknown, RegisteredAt: time.Now().UTC(),
	}
}

func refundServiceEvidence(t *testing.T, source MockRefundEvidenceSource, order RefundOrder, result Result) MockRefundEvidence {
	t.Helper()
	fact, err := NewSealedMockRefundFact(order.ID, order.PaymentOrderID, order.Amount, order.Currency, result, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	return MockRefundEvidence{Source: source, Fact: &fact}
}

func TestRefundServiceOnlyCreatedRegistrationMayInitiate(t *testing.T) {
	in := SubmitInput{ClientID: "client", RefundOrderNo: "R-001", PaymentOrderID: payment.PaymentOrderID(payment.NewUUIDv4())}
	for _, outcome := range []RegistrationOutcome{RegistrationCreated, RegistrationReused, RegistrationIndeterminate} {
		t.Run(string(outcome), func(t *testing.T) {
			var saved RefundOrder
			mockCalls := 0
			store := refundServiceStoreStub{
				register: func(_ context.Context, got RegisterRefundInput) (RegistrationDecision, error) {
					saved = refundServiceOrder(got)
					if outcome == RegistrationIndeterminate {
						return RegistrationDecision{Outcome: outcome}, nil
					}
					return RegistrationDecision{Outcome: outcome, Order: &saved}, nil
				},
				lookup: func(context.Context, QueryInput) (RefundOrder, bool, error) { return saved, true, nil },
				confirm: func(_ context.Context, order RefundOrder, result Result) (RefundOrder, error) {
					now := time.Now().UTC()
					order.Result, order.ConfirmedAt = result, &now
					return order, nil
				},
			}
			mock := refundServiceMockStub{initiate: func(_ context.Context, order RefundOrder) (MockRefundEvidence, error) {
				mockCalls++
				return refundServiceEvidence(t, MockRefundSourceInitiation, order, ResultSucceeded), nil
			}}
			got, err := NewService(store, mock, context.Background()).Submit(t.Context(), "", in)
			if err != nil || got.Outcome != outcome || got.Order == nil {
				t.Fatalf("submit did not carry durable decision: %v %v", got.Outcome, err)
			}
			want := ResultUnknown
			wantCalls := 0
			if outcome == RegistrationCreated {
				want, wantCalls = ResultSucceeded, 1
			}
			if got.Order.Result != want || mockCalls != wantCalls {
				t.Fatalf("result/calls = %s/%d, want %s/%d", got.Order.Result, mockCalls, want, wantCalls)
			}
		})
	}
}

func TestRefundServiceDoesNotPublishUnconfirmedCandidate(t *testing.T) {
	paymentID := payment.PaymentOrderID(payment.NewUUIDv4())
	order := refundServiceOrder(RegisterRefundInput{ID: RefundOrderID(payment.NewUUIDv4()), ClientID: "client", RefundOrderNo: "R-001", PaymentOrderID: paymentID})
	confirmCalls := 0
	store := refundServiceStoreStub{
		lookup: func(context.Context, QueryInput) (RefundOrder, bool, error) { return order, true, nil },
		confirm: func(context.Context, RefundOrder, Result) (RefundOrder, error) {
			confirmCalls++
			return RefundOrder{}, ErrConfirmationIndeterminate
		},
	}
	mock := refundServiceMockStub{verify: func(_ context.Context, got RefundOrder) (MockRefundEvidence, error) {
		return refundServiceEvidence(t, MockRefundSourceVerification, got, ResultFailed), nil
	}}
	got, err := NewService(store, mock, context.Background()).Query(t.Context(), "", QueryInput{ClientID: order.ClientID, RefundOrderNo: order.RefundOrderNo})
	if err != nil || got.Order.Result != ResultUnknown || confirmCalls != 1 ||
		len(got.Issues) != 1 || got.Issues[0] != IssueConfirmationUnavailable {
		t.Fatalf("unconfirmed candidate leaked or confirmation repeated: state=%s issues=%v calls=%d err=%v", got.Order.Result, got.Issues, confirmCalls, err)
	}
}

func TestRefundServiceMissingOrderNeverContactsMock(t *testing.T) {
	store := refundServiceStoreStub{
		lookup: func(context.Context, QueryInput) (RefundOrder, bool, error) { return RefundOrder{}, false, nil },
	}
	_, err := NewService(store, refundServiceMockStub{}, context.Background()).Query(t.Context(), "", QueryInput{ClientID: "client", RefundOrderNo: "absent"})
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("query error = %v, want not found", err)
	}
}

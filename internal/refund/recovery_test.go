package refund

import (
	"context"
	"errors"
	"testing"
	"time"

	"payment-hub/internal/payment"
)

func TestRefundRecoveryBudgetUsesOneSharedFinishWindow(t *testing.T) {
	if mainBudget != 10*time.Second || mockBudget != 3*time.Second || finishBudget != 2*time.Second {
		t.Fatal("refund budget differs from the approved 10/3/2 seconds")
	}
	request, cancelRequest := context.WithCancel(t.Context())
	defer cancelRequest()
	life, cancelLife := context.WithCancel(t.Context())
	defer cancelLife()
	b := newUseCaseBudget(request, life)
	defer b.close()

	mainDeadline, ok := b.main.Deadline()
	if !ok || b.hardDeadline.Sub(mainDeadline) != finishBudget {
		t.Fatal("use case did not bound main and finish to 12 seconds")
	}
	mock, cancelMock := b.mockContext()
	defer cancelMock()
	mockDeadline, ok := mock.Deadline()
	if !ok || mockDeadline.After(mainDeadline) || time.Until(mockDeadline) > mockBudget {
		t.Fatal("Mock deadline does not respect the smaller bound")
	}
	cancelRequest()
	if b.mainActive() {
		t.Fatal("canceled request kept the main context active")
	}
	probe, cancelProbe := b.verificationProbeContext()
	defer cancelProbe()
	probeDeadline, ok := probe.Deadline()
	if !ok || probe.Err() != nil || probeDeadline.After(b.hardDeadline) ||
		time.Until(probeDeadline) > mainBudget+finishBudget {
		t.Fatal("verification probe is not bounded by the shared hard deadline")
	}
	finish := b.finishContext()
	deadline, ok := finish.Deadline()
	if !ok || finish.Err() != nil || time.Until(deadline) > finishBudget || deadline.After(b.hardDeadline) {
		t.Fatal("finish must be bounded and survive request cancellation")
	}
	if finish != b.finishContext() {
		t.Fatal("nested finish operation restarted the finish clock")
	}
	cancelLife()
	select {
	case <-finish.Done():
	case <-time.After(time.Second):
		t.Fatal("application shutdown did not cancel finish")
	}
	select {
	case <-probe.Done():
	case <-time.After(time.Second):
		t.Fatal("application shutdown did not cancel the verification probe")
	}
}

func TestRefundEvidenceReceiptBoundaryUsesSharedFinish(t *testing.T) {
	order := refundServiceOrder(RegisterRefundInput{
		ID: RefundOrderID(payment.NewUUIDv4()), ClientID: "client", RefundOrderNo: "R-RECEIPT",
		PaymentOrderID: payment.PaymentOrderID(payment.NewUUIDv4()),
	})
	t.Run("late evidence after the Mock window closes is not confirmed", func(t *testing.T) {
		request, cancelRequest := context.WithCancel(t.Context())
		defer cancelRequest()
		b := newUseCaseBudget(request, t.Context())
		defer b.close()
		confirmCalls := 0
		store := refundServiceStoreStub{
			lookup: func(context.Context, QueryInput) (RefundOrder, bool, error) {
				t.Fatal("late evidence opened a finish read-back")
				return RefundOrder{}, false, nil
			},
			confirm: func(context.Context, RefundOrder, Result) (RefundOrder, error) {
				confirmCalls++
				return RefundOrder{}, nil
			},
		}
		mock := refundServiceMockStub{verify: func(_ context.Context, got RefundOrder) (MockRefundEvidence, error) {
			cancelRequest()
			return refundServiceEvidence(t, MockRefundSourceVerification, got, ResultFailed), nil
		}}
		got, issue := NewService(store, mock, t.Context()).observe(b, order, MockRefundSourceVerification, mock.VerifyRefund)
		if got.Result != ResultUnknown || issue != IssueMockUnavailable || confirmCalls != 0 {
			t.Fatalf("late evidence drove confirmation: result=%s issue=%s confirm=%d", got.Result, issue, confirmCalls)
		}
	})

	t.Run("timely evidence survives a later main-window end", func(t *testing.T) {
		request, cancelRequest := context.WithCancel(t.Context())
		defer cancelRequest()
		b := newUseCaseBudget(request, t.Context())
		defer b.close()
		service := NewService(refundServiceStoreStub{}, refundServiceMockStub{}, t.Context())
		observation := service.receiveMockEvidence(b, order, func(_ context.Context, got RefundOrder) (MockRefundEvidence, error) {
			return refundServiceEvidence(t, MockRefundSourceVerification, got, ResultFailed), nil
		})
		if !observation.received || observation.err != nil {
			t.Fatal("timely Mock evidence was not received")
		}
		cancelRequest()
		result, err := ConfirmableMockResult(order, observation.evidence)
		if err != nil || result != ResultFailed {
			t.Fatalf("timely evidence is not confirmable: result=%s err=%v", result, err)
		}
		finish := b.finishContext()
		var confirmCtx context.Context
		confirmCalls := 0
		store := refundServiceStoreStub{
			confirm: func(ctx context.Context, got RefundOrder, candidate Result) (RefundOrder, error) {
				confirmCalls++
				confirmCtx = ctx
				return refundRecoveryConfirmed(got, candidate), nil
			},
		}
		service = NewService(store, refundServiceMockStub{}, t.Context())
		got, issue := service.confirm(b, order, result)
		if got.Result != ResultFailed || issue != "" || confirmCalls != 1 {
			t.Fatalf("timely evidence was not persisted in finish: result=%s issue=%s confirm=%d", got.Result, issue, confirmCalls)
		}
		if confirmCtx != finish || confirmCtx.Err() != nil {
			t.Fatal("timely evidence did not reuse the one shared finish context")
		}
		deadline, ok := confirmCtx.Deadline()
		if !ok || time.Until(deadline) > finishBudget || deadline.After(b.hardDeadline) {
			t.Fatalf("finish confirmation deadline = %v/%v", deadline, ok)
		}
	})

	t.Run("lifecycle end rejects evidence even before main cancellation propagates", func(t *testing.T) {
		request := t.Context()
		life, cancelLife := context.WithCancel(t.Context())
		b := newUseCaseBudget(request, life)
		defer b.close()
		service := NewService(refundServiceStoreStub{}, refundServiceMockStub{}, life)
		observation := service.receiveMockEvidence(b, order, func(_ context.Context, got RefundOrder) (MockRefundEvidence, error) {
			cancelLife()
			return refundServiceEvidence(t, MockRefundSourceVerification, got, ResultFailed), nil
		})
		if observation.received {
			t.Fatal("application shutdown did not fail closed at the evidence receipt")
		}
	})
}

func TestRefundMockErrorIsNotAReceipt(t *testing.T) {
	order := refundServiceOrder(RegisterRefundInput{
		ID: RefundOrderID(payment.NewUUIDv4()), ClientID: "client", RefundOrderNo: "R-MOCK-ERROR",
		PaymentOrderID: payment.PaymentOrderID(payment.NewUUIDv4()),
	})
	for _, tc := range []struct {
		name string
		err  error
		want Issue
	}{
		{"deadline error is unavailable", context.DeadlineExceeded, IssueMockUnavailable},
		{"mismatch error keeps its classification", ErrMockRefundMismatch, IssueMockResultInvalid},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := newUseCaseBudget(t.Context(), t.Context())
			defer b.close()
			service := NewService(refundServiceStoreStub{
				confirm: func(context.Context, RefundOrder, Result) (RefundOrder, error) {
					t.Fatal("a Mock error drove confirmation")
					return RefundOrder{}, nil
				},
			}, refundServiceMockStub{}, t.Context())
			call := func(context.Context, RefundOrder) (MockRefundEvidence, error) {
				return MockRefundEvidence{}, tc.err
			}
			observation := service.receiveMockEvidence(b, order, call)
			if observation.received || !observation.timely || !errors.Is(observation.err, tc.err) {
				t.Fatalf("Mock error receipt = received:%v timely:%v err:%v, want false/true/%v",
					observation.received, observation.timely, observation.err, tc.err)
			}
			if _, issue := service.observe(b, order, MockRefundSourceVerification, call); issue != tc.want {
				t.Fatalf("issue = %s, want %s", issue, tc.want)
			}
		})
	}
}

type refundDeadlineContext struct {
	deadline time.Time
}

func (c refundDeadlineContext) Deadline() (time.Time, bool) { return c.deadline, true }
func (refundDeadlineContext) Done() <-chan struct{}         { return nil }
func (refundDeadlineContext) Err() error                    { return nil }
func (refundDeadlineContext) Value(any) any                 { return nil }

type refundReceiptContext struct {
	deadline    time.Time
	hasDeadline bool
	err         error
}

func (c refundReceiptContext) Deadline() (time.Time, bool) { return c.deadline, c.hasDeadline }
func (refundReceiptContext) Done() <-chan struct{}         { return nil }
func (c refundReceiptContext) Err() error                  { return c.err }
func (refundReceiptContext) Value(any) any                 { return nil }

func TestRefundMockEvidenceReceiptDeadlineBoundary(t *testing.T) {
	at := time.Now()
	future := refundDeadlineContext{deadline: at.Add(time.Second)}
	past := refundDeadlineContext{deadline: at}

	if !mockEvidenceReceived(future, nil, nil, at) {
		t.Fatal("evidence before the child deadline was rejected")
	}
	if mockEvidenceReceived(past, nil, nil, at) {
		t.Fatal("evidence at the child deadline was accepted before the timer marked Err")
	}
	if !mockEvidenceReceived(past, nil, nil, at.Add(-time.Nanosecond)) {
		t.Fatal("evidence strictly before the child deadline was rejected")
	}

	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	if mockEvidenceReceived(canceled, canceled.Err(), nil, at) {
		t.Fatal("evidence from a canceled child context was accepted")
	}
	life, cancelLife := context.WithCancel(t.Context())
	cancelLife()
	if mockEvidenceReceived(future, nil, life.Err(), at) {
		t.Fatal("evidence after application shutdown was accepted")
	}
	if !mockEvidenceReceived(future, nil, nil, at) {
		t.Fatal("a nil lifecycle must not reject otherwise timely evidence")
	}

	// The Mock can return and its receipt time be sampled before the runtime
	// timer marks DeadlineExceeded. The earlier receipt time and the known
	// deadline decide; a later Err read must not discard that timely receipt.
	observed := refundReceiptContext{deadline: at.Add(time.Second), hasDeadline: true, err: context.DeadlineExceeded}
	if !mockEvidenceReceived(observed, observed.Err(), nil, at) {
		t.Fatal("later DeadlineExceeded overturned a receipt before the known deadline")
	}
	if mockEvidenceReceived(observed, observed.Err(), nil, observed.deadline) {
		t.Fatal("receipt at the known deadline was accepted with DeadlineExceeded")
	}
	if mockEvidenceReceived(observed, observed.Err(), nil, observed.deadline.Add(time.Nanosecond)) {
		t.Fatal("late receipt was accepted with DeadlineExceeded")
	}
	if mockEvidenceReceived(observed, observed.Err(), life.Err(), at) {
		t.Fatal("application shutdown was accepted with DeadlineExceeded")
	}
	withoutDeadline := refundReceiptContext{err: context.DeadlineExceeded}
	if mockEvidenceReceived(withoutDeadline, withoutDeadline.Err(), nil, at) {
		t.Fatal("DeadlineExceeded without a known deadline was accepted")
	}
	explicitCancel := refundReceiptContext{deadline: at.Add(time.Second), hasDeadline: true, err: context.Canceled}
	if mockEvidenceReceived(explicitCancel, explicitCancel.Err(), nil, at) {
		t.Fatal("explicit cancellation was accepted before the deadline")
	}
	otherErr := refundReceiptContext{deadline: at.Add(time.Second), hasDeadline: true, err: errors.New("other context error")}
	if mockEvidenceReceived(otherErr, otherErr.Err(), nil, at) {
		t.Fatal("an unknown context error was accepted")
	}
}

func TestRefundExpiredMainWithNilErrStartsNoMock(t *testing.T) {
	expired := refundDeadlineContext{deadline: time.Now().Add(-time.Second)}
	if expired.Err() != nil {
		t.Fatal("fixture must model a deadline already passed while Err is still nil")
	}
	if contextActive(expired) {
		t.Fatal("an expired context was reported active while Err was still nil")
	}
	if b := (&useCaseBudget{main: expired, life: t.Context()}); b.mainActive() {
		t.Fatal("the main window accepted a Mock start after its absolute deadline")
	}
	if b := (&useCaseBudget{main: refundDeadlineContext{deadline: time.Now().Add(time.Second)}, life: t.Context()}); !b.mainActive() {
		t.Fatal("a main window before its deadline was rejected")
	}
	if contextActive(nil) {
		t.Fatal("a nil context was reported active")
	}

	input := RegisterRefundInput{
		ID: RefundOrderID(payment.NewUUIDv4()), ClientID: "client", RefundOrderNo: "R-EXPIRED",
		PaymentOrderID: payment.PaymentOrderID(payment.NewUUIDv4()),
	}
	query := QueryInput{ClientID: input.ClientID, RefundOrderNo: input.RefundOrderNo}

	t.Run("main window never starts the Mock", func(t *testing.T) {
		b := &useCaseBudget{main: expired, life: t.Context()}
		calls := 0
		service := NewService(refundServiceStoreStub{}, refundServiceMockStub{}, t.Context())
		_, issue := service.observe(b, refundServiceOrder(input), MockRefundSourceInitiation,
			func(context.Context, RefundOrder) (MockRefundEvidence, error) {
				calls++
				return MockRefundEvidence{}, nil
			})
		if calls != 0 || issue != IssueMockUnavailable {
			t.Fatalf("expired main started the Mock: calls=%d issue=%s", calls, issue)
		}
	})

	t.Run("submit never starts the Mock", func(t *testing.T) {
		registerCalls, initiateCalls, confirmCalls := 0, 0, 0
		store := refundServiceStoreStub{
			register: func(_ context.Context, got RegisterRefundInput) (RegistrationDecision, error) {
				registerCalls++
				order := refundServiceOrder(got)
				return RegistrationDecision{Outcome: RegistrationCreated, Order: &order}, nil
			},
			lookup: func(context.Context, QueryInput) (RefundOrder, bool, error) {
				t.Fatal("expired submit opened a finish read-back")
				return RefundOrder{}, false, nil
			},
			confirm: func(context.Context, RefundOrder, Result) (RefundOrder, error) {
				confirmCalls++
				return RefundOrder{}, nil
			},
		}
		mock := refundServiceMockStub{
			initiate: func(_ context.Context, got RefundOrder) (MockRefundEvidence, error) {
				initiateCalls++
				return refundServiceEvidence(t, MockRefundSourceInitiation, got, ResultSucceeded), nil
			},
			verify: func(_ context.Context, got RefundOrder) (MockRefundEvidence, error) {
				return refundRecoveryUnused(t, got)
			},
		}
		got, err := NewService(store, mock, t.Context()).Submit(expired, "", SubmitInput{
			ClientID: input.ClientID, RefundOrderNo: input.RefundOrderNo, PaymentOrderID: input.PaymentOrderID,
		})
		if err != nil {
			t.Fatalf("Submit() error = %v", err)
		}
		if registerCalls != 1 {
			t.Fatalf("register calls = %d, want 1 to reach the Mock boundary", registerCalls)
		}
		if initiateCalls != 0 || confirmCalls != 0 {
			t.Fatalf("initiate/confirm calls = %d/%d, want 0/0", initiateCalls, confirmCalls)
		}
		if got.Outcome != RegistrationCreated || got.Order == nil {
			t.Fatalf("Submit() lost the durable decision: outcome=%s order=%v", got.Outcome, got.Order)
		}
		refundRecoveryAssertOutcome(t, got.Order.Result, got.Issues, ResultUnknown, IssueMockUnavailable)
	})

	t.Run("query never starts the Mock", func(t *testing.T) {
		lookupCalls, verifyCalls, confirmCalls := 0, 0, 0
		order := refundServiceOrder(input)
		store := refundServiceStoreStub{
			lookup: func(_ context.Context, got QueryInput) (RefundOrder, bool, error) {
				lookupCalls++
				if got != query {
					t.Fatalf("lookup input = %+v, want %+v", got, query)
				}
				return order, true, nil
			},
			confirm: func(context.Context, RefundOrder, Result) (RefundOrder, error) {
				confirmCalls++
				return RefundOrder{}, nil
			},
		}
		mock := refundServiceMockStub{
			initiate: func(_ context.Context, got RefundOrder) (MockRefundEvidence, error) {
				return refundRecoveryUnused(t, got)
			},
			verify: func(_ context.Context, got RefundOrder) (MockRefundEvidence, error) {
				verifyCalls++
				return refundServiceEvidence(t, MockRefundSourceVerification, got, ResultFailed), nil
			},
		}
		got, err := NewService(store, mock, t.Context()).Query(expired, "", query)
		if err != nil {
			t.Fatalf("Query() error = %v", err)
		}
		if lookupCalls != 1 {
			t.Fatalf("lookup calls = %d, want 1 to reach the Mock boundary", lookupCalls)
		}
		if verifyCalls != 0 || confirmCalls != 0 {
			t.Fatalf("verify/confirm calls = %d/%d, want 0/0", verifyCalls, confirmCalls)
		}
		refundRecoveryAssertOutcome(t, got.Order.Result, got.Issues, ResultUnknown, IssueMockUnavailable)
	})

	t.Run("expired finish window never starts storage work", func(t *testing.T) {
		expiredFinish := refundDeadlineContext{deadline: time.Now().Add(-time.Second)}
		b := &useCaseBudget{request: t.Context(), life: t.Context(), finish: expiredFinish}
		confirmCalls := 0
		store := refundServiceStoreStub{
			lookup: func(context.Context, QueryInput) (RefundOrder, bool, error) {
				confirmCalls++
				return RefundOrder{}, false, nil
			},
			confirm: func(context.Context, RefundOrder, Result) (RefundOrder, error) {
				confirmCalls++
				return RefundOrder{}, nil
			},
		}
		got, issue := NewService(store, refundServiceMockStub{}, t.Context()).
			confirm(b, refundServiceOrder(input), ResultFailed)
		if got.Result != ResultUnknown || issue != IssueConfirmationUnavailable || confirmCalls != 0 {
			t.Fatalf("expired finish drove storage: result=%s issue=%s calls=%d", got.Result, issue, confirmCalls)
		}
	})
}

type refundRecoveryEvidenceFunc func(*testing.T, RefundOrder) (MockRefundEvidence, error)

func refundRecoverySealed(source MockRefundEvidenceSource, result Result) refundRecoveryEvidenceFunc {
	return func(t *testing.T, order RefundOrder) (MockRefundEvidence, error) {
		return refundServiceEvidence(t, source, order, result), nil
	}
}

func refundRecoveryMissing(source MockRefundEvidenceSource) refundRecoveryEvidenceFunc {
	return func(*testing.T, RefundOrder) (MockRefundEvidence, error) {
		return MockRefundEvidence{Source: source}, nil
	}
}

func refundRecoveryMismatched(source MockRefundEvidenceSource) refundRecoveryEvidenceFunc {
	return func(t *testing.T, order RefundOrder) (MockRefundEvidence, error) {
		fact, err := NewSealedMockRefundFact(order.ID,
			payment.PaymentOrderID(payment.NewUUIDv4()), order.Amount, order.Currency,
			ResultSucceeded, time.Now().UTC())
		if err != nil {
			t.Fatal(err)
		}
		return MockRefundEvidence{Source: source, Fact: &fact}, nil
	}
}

func refundRecoveryMismatchedAmount(t *testing.T, order RefundOrder) (MockRefundEvidence, error) {
	t.Helper()
	fact, err := NewSealedMockRefundFact(order.ID, order.PaymentOrderID, order.Amount+1,
		order.Currency, ResultSucceeded, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	return MockRefundEvidence{Source: MockRefundSourceVerification, Fact: &fact}, nil
}

func refundRecoveryUnsealed(source MockRefundEvidenceSource, result Result) refundRecoveryEvidenceFunc {
	return func(t *testing.T, order RefundOrder) (MockRefundEvidence, error) {
		fact, err := NewSealedMockRefundFact(order.ID, order.PaymentOrderID, order.Amount,
			order.Currency, result, time.Now().UTC())
		if err != nil {
			t.Fatal(err)
		}
		fact.sealed = false
		return MockRefundEvidence{Source: source, Fact: &fact}, nil
	}
}

func refundRecoveryError(err error) refundRecoveryEvidenceFunc {
	return func(*testing.T, RefundOrder) (MockRefundEvidence, error) {
		return MockRefundEvidence{}, err
	}
}

func refundRecoveryUnused(t *testing.T, _ RefundOrder) (MockRefundEvidence, error) {
	t.Helper()
	t.Fatal("unexpected Mock call")
	return MockRefundEvidence{}, nil
}

func refundRecoveryConfirmed(order RefundOrder, result Result) RefundOrder {
	at := time.Now().UTC()
	order.Result = result
	order.ConfirmedAt = &at
	return order
}

func refundRecoveryAssertOutcome(t *testing.T, result Result, issues []Issue, wantResult Result, wantIssue Issue) {
	t.Helper()
	if result != wantResult {
		t.Fatalf("result = %s, want %s", result, wantResult)
	}
	if wantIssue == "" {
		if len(issues) != 0 {
			t.Fatalf("issues = %v, want none", issues)
		}
		return
	}
	if len(issues) != 1 || issues[0] != wantIssue {
		t.Fatalf("issues = %v, want [%s]", issues, wantIssue)
	}
}

func TestRefundSubmitRecoveryEvidence(t *testing.T) {
	in := SubmitInput{
		ClientID:       "client",
		RefundOrderNo:  "R-RECOVERY_1",
		PaymentOrderID: payment.PaymentOrderID(payment.NewUUIDv4()),
	}
	cases := []struct {
		name             string
		evidence         refundRecoveryEvidenceFunc
		wantResult       Result
		wantIssue        Issue
		wantConfirmCalls int
		cancelBeforeMock bool
	}{
		{"sealed matching failure confirms", refundRecoverySealed(MockRefundSourceInitiation, ResultFailed), ResultFailed, "", 1, false},
		{"mismatched original payment is not confirmable", refundRecoveryMismatched(MockRefundSourceInitiation), ResultUnknown, IssueMockResultInvalid, 0, false},
		{"missing mock fact is unavailable", refundRecoveryMissing(MockRefundSourceInitiation), ResultUnknown, IssueMockUnavailable, 0, false},
		{"unsealed failure is not proof", refundRecoveryUnsealed(MockRefundSourceInitiation, ResultFailed), ResultUnknown, IssueMockResultInvalid, 0, false},
		{"mock error is indeterminate", refundRecoveryError(errors.New("mock unavailable")), ResultUnknown, IssueMockUnavailable, 0, false},
		{"mock deadline error is unavailable", refundRecoveryError(context.DeadlineExceeded), ResultUnknown, IssueMockUnavailable, 0, false},
		{"main window ends before initiation", nil, ResultUnknown, IssueMockUnavailable, 0, true},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			request, stop := context.WithCancel(t.Context())
			defer stop()
			confirmCalls := 0
			store := refundServiceStoreStub{
				register: func(_ context.Context, got RegisterRefundInput) (RegistrationDecision, error) {
					order := refundServiceOrder(got)
					if tc.cancelBeforeMock {
						stop()
					}
					return RegistrationDecision{Outcome: RegistrationCreated, Order: &order}, nil
				},
				lookup: func(context.Context, QueryInput) (RefundOrder, bool, error) {
					t.Fatal("submit read back without a confirmation receipt")
					return RefundOrder{}, false, nil
				},
				confirm: func(_ context.Context, got RefundOrder, result Result) (RefundOrder, error) {
					confirmCalls++
					return refundRecoveryConfirmed(got, result), nil
				},
			}
			initiateCalls := 0
			mock := refundServiceMockStub{
				initiate: func(_ context.Context, got RefundOrder) (MockRefundEvidence, error) {
					initiateCalls++
					if tc.evidence == nil {
						t.Fatal("Mock initiation started after the main window ended")
					}
					return tc.evidence(t, got)
				},
				verify: func(_ context.Context, got RefundOrder) (MockRefundEvidence, error) {
					return refundRecoveryUnused(t, got)
				},
			}
			got, err := NewService(store, mock, t.Context()).Submit(request, "", in)
			if err != nil {
				t.Fatalf("Submit() error = %v", err)
			}
			if got.Outcome != RegistrationCreated || got.Order == nil {
				t.Fatalf("Submit() lost the durable decision: outcome=%s order=%v", got.Outcome, got.Order)
			}
			refundRecoveryAssertOutcome(t, got.Order.Result, got.Issues, tc.wantResult, tc.wantIssue)
			wantInitiateCalls := 1
			if tc.cancelBeforeMock {
				wantInitiateCalls = 0
			}
			if initiateCalls != wantInitiateCalls || confirmCalls != tc.wantConfirmCalls {
				t.Fatalf("initiate/confirm calls = %d/%d, want %d/%d",
					initiateCalls, confirmCalls, wantInitiateCalls, tc.wantConfirmCalls)
			}
		})
	}
}

func TestRefundQueryRecoveryEvidence(t *testing.T) {
	input := QueryInput{ClientID: "client", RefundOrderNo: "R-RECOVERY_2"}
	unknown := refundServiceOrder(RegisterRefundInput{
		ID: RefundOrderID(payment.NewUUIDv4()), ClientID: input.ClientID, RefundOrderNo: input.RefundOrderNo,
		PaymentOrderID: payment.PaymentOrderID(payment.NewUUIDv4()),
	})
	confirmed := refundRecoveryConfirmed(unknown, ResultSucceeded)
	cases := []struct {
		name             string
		order            RefundOrder
		evidence         refundRecoveryEvidenceFunc
		wantResult       Result
		wantIssue        Issue
		wantVerifyCalls  int
		wantConfirmCalls int
	}{
		{"confirmed refund skips mock", confirmed, refundRecoveryUnused, ResultSucceeded, "", 0, 0},
		{"mock transaction absent is not an issue", unknown, refundRecoveryMissing(MockRefundSourceVerification), ResultUnknown, "", 1, 0},
		{"verification unavailable keeps unknown", unknown, refundRecoveryError(errors.New("mock unavailable")), ResultUnknown, IssueMockUnavailable, 1, 0},
		{"verification deadline error keeps unknown", unknown, refundRecoveryError(context.DeadlineExceeded), ResultUnknown, IssueMockUnavailable, 1, 0},
		{"mismatched amount keeps unknown", unknown, refundRecoveryMismatchedAmount, ResultUnknown, IssueMockResultInvalid, 1, 0},
		{"sealed matching failure confirms", unknown, refundRecoverySealed(MockRefundSourceVerification, ResultFailed), ResultFailed, "", 1, 1},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			confirmCalls := 0
			store := refundServiceStoreStub{
				lookup: func(_ context.Context, got QueryInput) (RefundOrder, bool, error) {
					if got != input {
						t.Fatalf("lookup input = %+v, want %+v", got, input)
					}
					return tc.order, true, nil
				},
				confirm: func(_ context.Context, got RefundOrder, result Result) (RefundOrder, error) {
					confirmCalls++
					return refundRecoveryConfirmed(got, result), nil
				},
			}
			verifyCalls := 0
			mock := refundServiceMockStub{
				initiate: func(_ context.Context, got RefundOrder) (MockRefundEvidence, error) {
					return refundRecoveryUnused(t, got)
				},
				verify: func(_ context.Context, got RefundOrder) (MockRefundEvidence, error) {
					verifyCalls++
					return tc.evidence(t, got)
				},
			}
			got, err := NewService(store, mock, t.Context()).Query(t.Context(), "", input)
			if err != nil {
				t.Fatalf("Query() error = %v", err)
			}
			refundRecoveryAssertOutcome(t, got.Order.Result, got.Issues, tc.wantResult, tc.wantIssue)
			if verifyCalls != tc.wantVerifyCalls || confirmCalls != tc.wantConfirmCalls {
				t.Fatalf("verify/confirm calls = %d/%d, want %d/%d",
					verifyCalls, confirmCalls, tc.wantVerifyCalls, tc.wantConfirmCalls)
			}
		})
	}
}

type refundCancelOnSecondErr struct {
	context.Context
	cancel context.CancelFunc
	checks int
}

func (c *refundCancelOnSecondErr) Err() error {
	c.checks++
	if c.checks == 2 {
		c.cancel()
	}
	return c.Context.Err()
}

func TestRefundFinishWindowOnlyPersistsOrReadsBack(t *testing.T) {
	order := refundServiceOrder(RegisterRefundInput{
		ID: RefundOrderID(payment.NewUUIDv4()), ClientID: "client", RefundOrderNo: "R-RECOVERY_4",
		PaymentOrderID: payment.PaymentOrderID(payment.NewUUIDv4()),
	})
	succeeded := refundRecoveryConfirmed(order, ResultSucceeded)
	cases := []struct {
		name       string
		confirm    func(context.Context, RefundOrder, Result) (RefundOrder, error)
		lookup     func(context.Context, QueryInput) (RefundOrder, bool, error)
		wantResult Result
		wantIssue  Issue
		wantLookup bool
	}{
		{
			name: "persists timely evidence",
			confirm: func(context.Context, RefundOrder, Result) (RefundOrder, error) {
				return succeeded, nil
			},
			lookup: func(context.Context, QueryInput) (RefundOrder, bool, error) {
				t.Fatal("confirmed evidence was read back again")
				return RefundOrder{}, false, nil
			},
			wantResult: ResultSucceeded,
		},
		{
			name: "reads back the same committed terminal",
			confirm: func(context.Context, RefundOrder, Result) (RefundOrder, error) {
				return RefundOrder{}, ErrConfirmationIndeterminate
			},
			lookup: func(context.Context, QueryInput) (RefundOrder, bool, error) {
				return succeeded, true, nil
			},
			wantResult: ResultSucceeded,
			wantLookup: true,
		},
		{
			name: "does not publish an unconfirmed read-back",
			confirm: func(context.Context, RefundOrder, Result) (RefundOrder, error) {
				return RefundOrder{}, ErrConfirmationIndeterminate
			},
			lookup: func(context.Context, QueryInput) (RefundOrder, bool, error) {
				return order, true, nil
			},
			wantResult: ResultUnknown,
			wantIssue:  IssueConfirmationUnavailable,
			wantLookup: true,
		},
		{
			name: "keeps a different committed terminal",
			confirm: func(context.Context, RefundOrder, Result) (RefundOrder, error) {
				return refundRecoveryConfirmed(order, ResultFailed), nil
			},
			lookup: func(context.Context, QueryInput) (RefundOrder, bool, error) {
				t.Fatal("a committed terminal was read back again")
				return RefundOrder{}, false, nil
			},
			wantResult: ResultFailed,
		},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			request, stopRequest := context.WithCancel(t.Context())
			defer stopRequest()
			life, stopLife := context.WithCancel(t.Context())
			defer stopLife()
			b := newUseCaseBudget(request, life)
			defer b.close()
			// The main window is active on selection, but ends before the
			// final check that precedes any confirmation write.
			b.main = &refundCancelOnSecondErr{Context: b.main, cancel: stopRequest}

			confirmCalls := 0
			lookupCalls := 0
			var confirmCtx, lookupCtx context.Context
			store := refundServiceStoreStub{
				lookup: func(ctx context.Context, in QueryInput) (RefundOrder, bool, error) {
					lookupCalls++
					lookupCtx = ctx
					return tc.lookup(ctx, in)
				},
				confirm: func(ctx context.Context, got RefundOrder, result Result) (RefundOrder, error) {
					confirmCalls++
					confirmCtx = ctx
					return tc.confirm(ctx, got, result)
				},
			}
			mock := refundServiceMockStub{
				initiate: func(_ context.Context, got RefundOrder) (MockRefundEvidence, error) {
					return refundRecoveryUnused(t, got)
				},
				verify: func(_ context.Context, got RefundOrder) (MockRefundEvidence, error) {
					return refundRecoveryUnused(t, got)
				},
			}
			got, issue := NewService(store, mock, life).confirm(b, order, ResultSucceeded)
			if got.Result != tc.wantResult || issue != tc.wantIssue {
				t.Fatalf("confirm() = %s/%s, want %s/%s", got.Result, issue, tc.wantResult, tc.wantIssue)
			}
			wantLookupCalls := 0
			if tc.wantLookup {
				wantLookupCalls = 1
			}
			if confirmCalls != 1 || lookupCalls != wantLookupCalls {
				t.Fatalf("confirm/lookup calls = %d/%d, want 1/%d", confirmCalls, lookupCalls, wantLookupCalls)
			}
			if confirmCtx == nil || confirmCtx != b.finish || confirmCtx.Err() != nil {
				t.Fatalf("finish storage context is not usable after request cancellation: %v", confirmCtx)
			}
			deadline, ok := confirmCtx.Deadline()
			if !ok || time.Until(deadline) > finishBudget {
				t.Fatalf("finish storage deadline = %v/%v, want bounded by %v", deadline, ok, finishBudget)
			}
			if tc.wantLookup && lookupCtx != confirmCtx {
				t.Fatal("finish read-back did not reuse the ConfirmRefund context")
			}
		})
	}
}

func TestRefundVerificationProbeStopsAtMainWindowBoundary(t *testing.T) {
	order := refundServiceOrder(RegisterRefundInput{
		ID: RefundOrderID(payment.NewUUIDv4()), ClientID: "client", RefundOrderNo: "R-PROBE",
		PaymentOrderID: payment.PaymentOrderID(payment.NewUUIDv4()),
	})

	t.Run("main already ended before probe", func(t *testing.T) {
		request, cancel := context.WithCancel(t.Context())
		cancel()
		life := t.Context()
		b := newUseCaseBudget(request, life)
		defer b.close()
		service := NewService(refundServiceStoreStub{}, refundServiceMockStub{}, life).
			WithVerificationProbe(func(context.Context, RefundOrder) error {
				t.Fatal("probe started after the main window ended")
				return nil
			})
		if issue := service.observeVerificationProbe(b, order); issue != IssueMockUnavailable {
			t.Fatalf("issue = %s, want %s", issue, IssueMockUnavailable)
		}
	})

	t.Run("main ends while probe is held", func(t *testing.T) {
		request, cancelRequest := context.WithCancel(t.Context())
		life, cancelLife := context.WithCancel(t.Context())
		b := newUseCaseBudget(request, life)
		defer b.close()
		entered := make(chan struct{})
		probeDone := make(chan struct{})
		service := NewService(refundServiceStoreStub{}, refundServiceMockStub{}, life).
			WithVerificationProbe(func(ctx context.Context, _ RefundOrder) error {
				close(entered)
				defer close(probeDone)
				<-ctx.Done()
				return ctx.Err()
			})
		result := make(chan Issue, 1)
		go func() { result <- service.observeVerificationProbe(b, order) }()
		<-entered
		cancelRequest()
		select {
		case issue := <-result:
			if issue != IssueMockUnavailable {
				t.Fatalf("issue = %s, want %s", issue, IssueMockUnavailable)
			}
		case <-time.After(time.Second):
			t.Fatal("main window end did not release the verification probe")
		}
		cancelLife()
		select {
		case <-probeDone:
		case <-time.After(time.Second):
			t.Fatal("application shutdown did not cancel the held probe")
		}
	})

	t.Run("lifecycle ends while probe is held", func(t *testing.T) {
		request := t.Context()
		life, cancelLife := context.WithCancel(t.Context())
		b := newUseCaseBudget(request, life)
		defer b.close()
		entered := make(chan struct{})
		probeDone := make(chan struct{})
		service := NewService(refundServiceStoreStub{}, refundServiceMockStub{}, life).
			WithVerificationProbe(func(ctx context.Context, _ RefundOrder) error {
				close(entered)
				defer close(probeDone)
				<-ctx.Done()
				return ctx.Err()
			})
		result := make(chan Issue, 1)
		go func() { result <- service.observeVerificationProbe(b, order) }()
		<-entered
		cancelLife()
		select {
		case issue := <-result:
			if issue != IssueMockUnavailable {
				t.Fatalf("issue = %s, want %s", issue, IssueMockUnavailable)
			}
		case <-time.After(time.Second):
			t.Fatal("lifecycle end did not release the verification probe")
		}
		select {
		case <-probeDone:
		case <-time.After(time.Second):
			t.Fatal("lifecycle end did not cancel the probe call")
		}
	})

	t.Run("probe completes while main is active", func(t *testing.T) {
		b := newUseCaseBudget(t.Context(), t.Context())
		defer b.close()
		called := 0
		service := NewService(refundServiceStoreStub{}, refundServiceMockStub{}, t.Context()).
			WithVerificationProbe(func(_ context.Context, got RefundOrder) error {
				called++
				if got.ID != order.ID {
					t.Fatalf("probe order = %s, want %s", got.ID, order.ID)
				}
				return nil
			})
		if issue := service.observeVerificationProbe(b, order); issue != "" {
			t.Fatalf("issue = %s, want none", issue)
		}
		if called != 1 {
			t.Fatalf("probe calls = %d, want 1", called)
		}
	})
}

func TestTestMockRefundEvidenceModes(t *testing.T) {
	order := refundServiceOrder(RegisterRefundInput{
		ID: RefundOrderID(payment.NewUUIDv4()), ClientID: "client", RefundOrderNo: "R-INJECT-MODES",
		PaymentOrderID: payment.PaymentOrderID(payment.NewUUIDv4()),
	})
	modes := []TestEvidenceMode{
		TestEvidenceUnsealedFailed,
		TestEvidenceMissingRefundID,
		TestEvidenceMismatchRefundID,
		TestEvidenceMissingPaymentID,
		TestEvidenceMismatchPaymentID,
		TestEvidenceMissingAmount,
		TestEvidenceMismatchAmount,
		TestEvidenceMissingCurrency,
		TestEvidenceMismatchCurrency,
		TestEvidenceNonTerminal,
	}
	for _, mode := range modes {
		mode := mode
		t.Run(string(mode), func(t *testing.T) {
			evidence, err := NewTestMockRefundEvidence(order, MockRefundSourceInitiation, mode)
			if err != nil {
				t.Fatalf("evidence construction failed: %v", err)
			}
			if evidence.Source != MockRefundSourceInitiation || evidence.Fact == nil {
				t.Fatal("injected evidence did not carry the requested source and fact")
			}
			if _, err := ConfirmableMockResult(order, evidence); err == nil {
				t.Fatal("injected candidate was confirmable")
			}
		})
	}
	t.Run("unsealed failed keeps four matching fields", func(t *testing.T) {
		evidence, err := NewTestMockRefundEvidence(order, MockRefundSourceVerification, TestEvidenceUnsealedFailed)
		if err != nil || evidence.Fact == nil {
			t.Fatalf("unsealed evidence construction = %+v/%v", evidence, err)
		}
		fact := evidence.Fact
		if fact.Sealed() || fact.RefundID() != order.ID ||
			fact.PaymentOrderID() != order.PaymentOrderID ||
			fact.Amount() != order.Amount || fact.Currency() != order.Currency ||
			fact.Result() != ResultFailed {
			t.Fatal("unsealed evidence did not preserve four matching fields and FAILED")
		}
	})
	t.Run("missing fact", func(t *testing.T) {
		evidence, err := NewTestMockRefundEvidence(order, MockRefundSourceVerification, TestEvidenceMissingFact)
		if err != nil || evidence.Source != MockRefundSourceVerification || evidence.Fact != nil {
			t.Fatalf("missing-fact evidence = %+v/%v", evidence, err)
		}
	})
	t.Run("indeterminate", func(t *testing.T) {
		if _, err := NewTestMockRefundEvidence(order, MockRefundSourceVerification, TestEvidenceIndeterminate); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("indeterminate evidence error = %v", err)
		}
	})
}

func TestRefundRecoveryCanceledBeforeVerificationIsNotAMockMiss(t *testing.T) {
	input := QueryInput{ClientID: "client", RefundOrderNo: "R-001"}
	order := refundServiceOrder(RegisterRefundInput{
		ID: RefundOrderID(payment.NewUUIDv4()), ClientID: input.ClientID, RefundOrderNo: input.RefundOrderNo,
		PaymentOrderID: payment.PaymentOrderID(payment.NewUUIDv4()),
	})
	for _, tc := range []struct {
		name string
		stop bool
	}{
		{"actual miss", false},
		{"main ended before verification", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			request, stop := context.WithCancel(t.Context())
			defer stop()
			lookupCalls := 0
			store := refundServiceStoreStub{
				lookup: func(context.Context, QueryInput) (RefundOrder, bool, error) {
					lookupCalls++
					if tc.stop {
						stop()
					}
					return order, true, nil
				},
			}
			calls := 0
			mock := refundServiceMockStub{verify: func(context.Context, RefundOrder) (MockRefundEvidence, error) {
				calls++
				return MockRefundEvidence{Source: MockRefundSourceVerification}, nil
			}}
			out, err := NewService(store, mock, t.Context()).Query(request, "", input)
			if err != nil || out.Order.Result != ResultUnknown || out.Order.ID != order.ID {
				t.Fatalf("unknown persisted fact not returned: result=%s err=%v", out.Order.Result, err)
			}
			if lookupCalls != 1 {
				t.Fatalf("query lookup calls = %d, want exactly one without a finish re-read", lookupCalls)
			}
			if tc.stop {
				if calls != 0 || len(out.Issues) != 1 || out.Issues[0] != IssueMockUnavailable {
					t.Fatalf("unstarted verification counted as miss or continued in finish: calls=%d issues=%v", calls, out.Issues)
				}
			} else if calls != 1 || len(out.Issues) != 0 {
				t.Fatalf("normal read-only miss misclassified: calls=%d issues=%v", calls, out.Issues)
			}
		})
	}
}

func refundRecoveryNoIssue(MockRefundEvidenceSource) Issue { return "" }

func refundRecoveryIssue(issue Issue) func(MockRefundEvidenceSource) Issue {
	return func(MockRefundEvidenceSource) Issue { return issue }
}

func refundRecoveryMissingFactIssue(source MockRefundEvidenceSource) Issue {
	if source == MockRefundSourceVerification {
		return ""
	}
	return IssueMockUnavailable
}

func refundRecoveryModeEvidence(mode TestEvidenceMode) func(*testing.T, MockRefundEvidenceSource, RefundOrder) (MockRefundEvidence, error) {
	return func(_ *testing.T, source MockRefundEvidenceSource, order RefundOrder) (MockRefundEvidence, error) {
		return NewTestMockRefundEvidence(order, source, mode)
	}
}

type refundRecoveryMatrixCase struct {
	name        string
	evidence    func(*testing.T, MockRefundEvidenceSource, RefundOrder) (MockRefundEvidence, error)
	wantResult  Result
	wantIssue   func(MockRefundEvidenceSource) Issue
	wantConfirm bool
}

// TestRefundRecoveryEvidenceFieldMatrix covers the same confirmation gate from
// both the synchronous initiation and the read-only query path. Each of the
// four identity fields is exercised as missing and as mismatched, followed by
// an uncertain Mock answer. A missing Mock transaction is a normal read-only
// query result but an unavailable initiation result. None of these candidates
// may be confirmed, and the query path keeps the corresponding no-transaction
// control.
func TestRefundRecoveryEvidenceFieldMatrix(t *testing.T) {
	input := RegisterRefundInput{
		ID:             RefundOrderID(payment.NewUUIDv4()),
		ClientID:       "client",
		RefundOrderNo:  "R-MATRIX_1",
		PaymentOrderID: payment.PaymentOrderID(payment.NewUUIDv4()),
	}
	cases := []refundRecoveryMatrixCase{
		{
			name: "sealed matching failure confirms",
			evidence: func(t *testing.T, source MockRefundEvidenceSource, order RefundOrder) (MockRefundEvidence, error) {
				return refundServiceEvidence(t, source, order, ResultFailed), nil
			},
			wantResult: ResultFailed, wantIssue: refundRecoveryNoIssue, wantConfirm: true,
		},
		{
			name: "sealed matching success confirms",
			evidence: func(t *testing.T, source MockRefundEvidenceSource, order RefundOrder) (MockRefundEvidence, error) {
				return refundServiceEvidence(t, source, order, ResultSucceeded), nil
			},
			wantResult: ResultSucceeded, wantIssue: refundRecoveryNoIssue, wantConfirm: true,
		},
		{
			name:       "missing refund id",
			evidence:   refundRecoveryModeEvidence(TestEvidenceMissingRefundID),
			wantResult: ResultUnknown, wantIssue: refundRecoveryIssue(IssueMockResultInvalid),
		},
		{
			name:       "mismatched refund id",
			evidence:   refundRecoveryModeEvidence(TestEvidenceMismatchRefundID),
			wantResult: ResultUnknown, wantIssue: refundRecoveryIssue(IssueMockResultInvalid),
		},
		{
			name:       "missing original payment id",
			evidence:   refundRecoveryModeEvidence(TestEvidenceMissingPaymentID),
			wantResult: ResultUnknown, wantIssue: refundRecoveryIssue(IssueMockResultInvalid),
		},
		{
			name:       "mismatched original payment id",
			evidence:   refundRecoveryModeEvidence(TestEvidenceMismatchPaymentID),
			wantResult: ResultUnknown, wantIssue: refundRecoveryIssue(IssueMockResultInvalid),
		},
		{
			name:       "missing amount",
			evidence:   refundRecoveryModeEvidence(TestEvidenceMissingAmount),
			wantResult: ResultUnknown, wantIssue: refundRecoveryIssue(IssueMockResultInvalid),
		},
		{
			name:       "mismatched amount",
			evidence:   refundRecoveryModeEvidence(TestEvidenceMismatchAmount),
			wantResult: ResultUnknown, wantIssue: refundRecoveryIssue(IssueMockResultInvalid),
		},
		{
			name:       "missing currency",
			evidence:   refundRecoveryModeEvidence(TestEvidenceMissingCurrency),
			wantResult: ResultUnknown, wantIssue: refundRecoveryIssue(IssueMockResultInvalid),
		},
		{
			name:       "mismatched currency",
			evidence:   refundRecoveryModeEvidence(TestEvidenceMismatchCurrency),
			wantResult: ResultUnknown, wantIssue: refundRecoveryIssue(IssueMockResultInvalid),
		},
		{
			name:       "missing Mock transaction",
			evidence:   refundRecoveryModeEvidence(TestEvidenceMissingFact),
			wantResult: ResultUnknown, wantIssue: refundRecoveryMissingFactIssue,
		},
		{
			name:       "unsealed matching failure",
			evidence:   refundRecoveryModeEvidence(TestEvidenceUnsealedFailed),
			wantResult: ResultUnknown, wantIssue: refundRecoveryIssue(IssueMockResultInvalid),
		},
		{
			name:       "non-terminal Mock result",
			evidence:   refundRecoveryModeEvidence(TestEvidenceNonTerminal),
			wantResult: ResultUnknown, wantIssue: refundRecoveryIssue(IssueMockResultInvalid),
		},
		{
			name:       "indeterminate Mock failure",
			evidence:   refundRecoveryModeEvidence(TestEvidenceIndeterminate),
			wantResult: ResultUnknown, wantIssue: refundRecoveryIssue(IssueMockUnavailable),
		},
		{
			name: "mismatch Mock failure",
			evidence: func(*testing.T, MockRefundEvidenceSource, RefundOrder) (MockRefundEvidence, error) {
				return MockRefundEvidence{}, ErrMockRefundMismatch
			},
			wantResult: ResultUnknown, wantIssue: refundRecoveryIssue(IssueMockResultInvalid),
		},
	}
	paths := []struct {
		name   string
		source MockRefundEvidenceSource
		run    func(*testing.T, RegisterRefundInput, func(*testing.T, RefundOrder) (MockRefundEvidence, error)) (Result, []Issue, int, int)
	}{
		{"submit", MockRefundSourceInitiation, refundRecoveryRunSubmitMatrix},
		{"query", MockRefundSourceVerification, refundRecoveryRunQueryMatrix},
	}
	for _, path := range paths {
		path := path
		for _, tc := range cases {
			tc := tc
			t.Run(path.name+"/"+tc.name, func(t *testing.T) {
				evidence := func(t *testing.T, order RefundOrder) (MockRefundEvidence, error) {
					return tc.evidence(t, path.source, order)
				}
				result, issues, mockCalls, confirmCalls := path.run(t, input, evidence)
				refundRecoveryAssertOutcome(t, result, issues, tc.wantResult, tc.wantIssue(path.source))
				if mockCalls != 1 {
					t.Fatalf("Mock calls = %d, want exactly one observation", mockCalls)
				}
				wantConfirm := 0
				if tc.wantConfirm {
					wantConfirm = 1
				}
				if confirmCalls != wantConfirm {
					t.Fatalf("confirmation calls = %d, want %d", confirmCalls, wantConfirm)
				}
			})
		}
	}
}

func refundRecoveryRunSubmitMatrix(t *testing.T, input RegisterRefundInput, evidence func(*testing.T, RefundOrder) (MockRefundEvidence, error)) (Result, []Issue, int, int) {
	t.Helper()
	confirmCalls := 0
	store := refundServiceStoreStub{
		register: func(_ context.Context, got RegisterRefundInput) (RegistrationDecision, error) {
			order := refundServiceOrder(got)
			return RegistrationDecision{Outcome: RegistrationCreated, Order: &order}, nil
		},
		lookup: func(context.Context, QueryInput) (RefundOrder, bool, error) {
			t.Fatal("submit read back without a confirmation receipt")
			return RefundOrder{}, false, nil
		},
		confirm: func(_ context.Context, got RefundOrder, result Result) (RefundOrder, error) {
			confirmCalls++
			return refundRecoveryConfirmed(got, result), nil
		},
	}
	mockCalls := 0
	mock := refundServiceMockStub{
		initiate: func(_ context.Context, got RefundOrder) (MockRefundEvidence, error) {
			mockCalls++
			return evidence(t, got)
		},
		verify: func(_ context.Context, got RefundOrder) (MockRefundEvidence, error) {
			return refundRecoveryUnused(t, got)
		},
	}
	got, err := NewService(store, mock, t.Context()).Submit(t.Context(), "", SubmitInput{
		ClientID: input.ClientID, RefundOrderNo: input.RefundOrderNo, PaymentOrderID: input.PaymentOrderID,
	})
	if err != nil {
		t.Fatalf("Submit() error = %v", err)
	}
	if got.Order == nil {
		t.Fatal("Submit() lost the created refund")
	}
	return got.Order.Result, got.Issues, mockCalls, confirmCalls
}

func refundRecoveryRunQueryMatrix(t *testing.T, input RegisterRefundInput, evidence func(*testing.T, RefundOrder) (MockRefundEvidence, error)) (Result, []Issue, int, int) {
	t.Helper()
	query := QueryInput{ClientID: input.ClientID, RefundOrderNo: input.RefundOrderNo}
	order := refundServiceOrder(input)
	lookupCalls := 0
	confirmCalls := 0
	store := refundServiceStoreStub{
		lookup: func(_ context.Context, got QueryInput) (RefundOrder, bool, error) {
			lookupCalls++
			if got != query {
				t.Fatalf("lookup input = %+v, want %+v", got, query)
			}
			return order, true, nil
		},
		confirm: func(_ context.Context, got RefundOrder, result Result) (RefundOrder, error) {
			confirmCalls++
			return refundRecoveryConfirmed(got, result), nil
		},
	}
	mockCalls := 0
	mock := refundServiceMockStub{
		initiate: func(_ context.Context, got RefundOrder) (MockRefundEvidence, error) {
			return refundRecoveryUnused(t, got)
		},
		verify: func(_ context.Context, got RefundOrder) (MockRefundEvidence, error) {
			mockCalls++
			return evidence(t, got)
		},
	}
	got, err := NewService(store, mock, t.Context()).Query(t.Context(), "", query)
	if err != nil {
		t.Fatalf("Query() error = %v", err)
	}
	if lookupCalls != 1 {
		t.Fatalf("lookup calls = %d, want exactly one", lookupCalls)
	}
	return got.Order.Result, got.Issues, mockCalls, confirmCalls
}

// TestRefundRecoveryConfirmedTerminalIsNotDowngraded proves that a saved
// terminal result is returned as-is on both paths, and that a late confirmation
// reading a different committed terminal keeps the committed fact instead of
// publishing the candidate.
func TestRefundRecoveryConfirmedTerminalIsNotDowngraded(t *testing.T) {
	t.Run("query returns saved terminal without Mock", func(t *testing.T) {
		input := QueryInput{ClientID: "client", RefundOrderNo: "R-CONFIRMED_1"}
		confirmed := refundRecoveryConfirmed(refundServiceOrder(RegisterRefundInput{
			ID: RefundOrderID(payment.NewUUIDv4()), ClientID: input.ClientID,
			RefundOrderNo: input.RefundOrderNo, PaymentOrderID: payment.PaymentOrderID(payment.NewUUIDv4()),
		}), ResultFailed)
		store := refundServiceStoreStub{
			lookup: func(context.Context, QueryInput) (RefundOrder, bool, error) {
				return confirmed, true, nil
			},
		}
		mock := refundServiceMockStub{
			initiate: func(_ context.Context, got RefundOrder) (MockRefundEvidence, error) {
				return refundRecoveryUnused(t, got)
			},
			verify: func(_ context.Context, got RefundOrder) (MockRefundEvidence, error) {
				return refundRecoveryUnused(t, got)
			},
		}
		got, err := NewService(store, mock, t.Context()).Query(t.Context(), "", input)
		if err != nil || got.Order.Result != ResultFailed || len(got.Issues) != 0 {
			t.Fatalf("confirmed query was downgraded: result=%s issues=%v err=%v", got.Order.Result, got.Issues, err)
		}
	})

	t.Run("reused submit returns saved terminal without Mock", func(t *testing.T) {
		confirmed := refundRecoveryConfirmed(refundServiceOrder(RegisterRefundInput{
			ID: RefundOrderID(payment.NewUUIDv4()), ClientID: "client",
			RefundOrderNo: "R-CONFIRMED_2", PaymentOrderID: payment.PaymentOrderID(payment.NewUUIDv4()),
		}), ResultSucceeded)
		store := refundServiceStoreStub{
			register: func(context.Context, RegisterRefundInput) (RegistrationDecision, error) {
				return RegistrationDecision{Outcome: RegistrationReused, Order: &confirmed}, nil
			},
			lookup: func(context.Context, QueryInput) (RefundOrder, bool, error) {
				t.Fatal("reused submit read back without a receipt")
				return RefundOrder{}, false, nil
			},
			confirm: func(context.Context, RefundOrder, Result) (RefundOrder, error) {
				t.Fatal("reused submit attempted confirmation")
				return RefundOrder{}, nil
			},
		}
		mock := refundServiceMockStub{
			initiate: func(_ context.Context, got RefundOrder) (MockRefundEvidence, error) {
				return refundRecoveryUnused(t, got)
			},
			verify: func(_ context.Context, got RefundOrder) (MockRefundEvidence, error) {
				return refundRecoveryUnused(t, got)
			},
		}
		got, err := NewService(store, mock, t.Context()).Submit(t.Context(), "", SubmitInput{
			ClientID: confirmed.ClientID, RefundOrderNo: confirmed.RefundOrderNo,
			PaymentOrderID: confirmed.PaymentOrderID,
		})
		if err != nil || got.Order == nil || got.Order.Result != ResultSucceeded || len(got.Issues) != 0 {
			t.Fatalf("reused confirmed refund changed: result=%v issues=%v err=%v", got.Order, got.Issues, err)
		}
	})
}

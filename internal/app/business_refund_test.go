package app

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"testing"
	"time"

	"payment-hub/internal/payment"
	"payment-hub/internal/refund"
)

type appRefundServiceStub struct {
	submitted, queried int
}

func (s *appRefundServiceStub) Submit(context.Context, payment.RequestID, refund.SubmitInput) (refund.SubmitResult, error) {
	s.submitted++
	return refund.SubmitResult{}, nil
}

func (s *appRefundServiceStub) Query(context.Context, payment.RequestID, refund.QueryInput) (refund.QueryResult, error) {
	s.queried++
	return refund.QueryResult{}, nil
}

func TestRefundBusinessSharesReadinessGate(t *testing.T) {
	gate := newReadyGate()
	underlying := &appRefundServiceStub{}
	service := &gatedRefundService{gate: gate, service: underlying}
	if _, err := service.Submit(t.Context(), "", refund.SubmitInput{}); err != nil {
		t.Fatal("open gate refused submit")
	}
	if _, err := service.Query(t.Context(), "", refund.QueryInput{}); err != nil {
		t.Fatal("open gate refused query")
	}
	gate.close()
	if _, err := service.Submit(t.Context(), "", refund.SubmitInput{}); !errors.Is(err, refund.ErrUnavailable) {
		t.Fatal("closed gate did not reject submit")
	}
	if _, err := service.Query(t.Context(), "", refund.QueryInput{}); !errors.Is(err, refund.ErrUnavailable) {
		t.Fatal("closed gate did not reject query")
	}
	if underlying.submitted != 1 || underlying.queried != 1 {
		t.Fatal("gated refund service did not enforce admission")
	}
}

func TestRefundBusinessMountsWithoutReplacingPaymentRoutes(t *testing.T) {
	lifecycleTestClearPGEnv(t)
	db := newLifecycleTestDB()
	listener := newLifecycleTestListener()
	server := newLifecycleTestServer(&lifecycleTestOrder{})
	payments := &businessTestFactory{
		submit: &businessTestSubmitFake{result: payment.SubmitResult{Order: businessTestOrder(payment.ResultUnknown), Created: true}},
		query:  &businessTestQueryFake{result: payment.QueryResult{Order: businessTestOrder(payment.ResultSucceeded)}},
	}
	var captured *http.Server
	var work context.Context
	underlying := &appRefundServiceStub{}
	deps := runtimeDeps{
		openDatabase: func(context.Context, string) (runtimeDatabase, error) { return db, nil },
		listen:       func(context.Context, string) (net.Listener, error) { return listener, nil },
		newServer: func(s *http.Server) runtimeServer {
			captured = s
			return server
		},
		newBusiness: payments.newBusiness,
		newRefundBusiness: func(ctx context.Context, got runtimeDatabase, _ *TestMode) (refundBusinessPort, error) {
			if got != db {
				return nil, ErrStartup
			}
			work = ctx
			return underlying, nil
		},
		businessRequired: true,
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	result := make(chan error, 1)
	go func() {
		result <- runWith(ctx, lifecycleTestLookup(lifecycleTestBaseValues()), io.Discard, deps, lifecycleTestLimits())
	}()
	lifecycleTestWaitSignal(t, server.started, "runtime server did not start")
	if captured == nil || captured.BaseContext(nil) != work {
		t.Fatal("refund factory and HTTP server did not share the work context")
	}
	for _, path := range []string{"/api/v1/refunds/by-order-no/R-001", businessTestPaymentPath} {
		response := businessTestServe(captured.Handler, businessTestNewRequest(http.MethodGet, path, "", false))
		if response.Code != http.StatusUnauthorized {
			t.Fatalf("route %s did not require authentication: %d", path, response.Code)
		}
	}
	if underlying.queried != 0 {
		t.Fatal("unauthenticated request entered refund use case")
	}
	response := businessTestServe(captured.Handler, businessTestNewRequest(http.MethodGet, businessTestPaymentPath, "", true))
	if response.Code != http.StatusOK {
		t.Fatalf("payment route changed after refund registration: %d", response.Code)
	}
	cancel()
	if err := lifecycleTestWaitError(t, result, 2*time.Second); err != nil {
		t.Fatal("runtime shutdown returned an error")
	}
}

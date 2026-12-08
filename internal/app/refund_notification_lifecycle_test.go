package app

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"sync"
	"testing"
	"time"
)

const refundNotificationLifecycleTestKey = "FAKE-refund-notification-key-LIFECYCLE"

func refundNotificationLifecycleTestValues() map[string]string {
	values := lifecycleTestBaseValues()
	values[refundNotificationDestinationsEnvName] = `{"` + lifecycleTestClientID + `":{"url":"http://127.0.0.1:18082/refund","key":"` + refundNotificationLifecycleTestKey + `"}}`
	return values
}

func refundNotificationLifecycleTestDualValues() map[string]string {
	values := refundNotificationLifecycleTestValues()
	values[notificationDestinationsEnvName] = `{"` + lifecycleTestClientID + `":{"url":"http://127.0.0.1:18080/notify","key":"` + notificationLifecycleTestKey + `"}}`
	values[refundNotificationDestinationsEnvName] = `{"` + lifecycleTestClientID + `":{"url":"http://127.0.0.1:18082/refund","key":"` + notificationLifecycleTestKey + `"}}`
	return values
}

func refundNotificationLifecycleTestModeDualValues(socket string) map[string]string {
	values := shutdownCleanupTestValues(socket)
	values[notificationDestinationsEnvName] = `{"` + lifecycleTestClientID + `":{"url":"http://127.0.0.1:18080/notify","key":"` + notificationLifecycleTestKey + `"}}`
	values[refundNotificationDestinationsEnvName] = `{"` + lifecycleTestClientID + `":{"url":"http://127.0.0.1:18082/refund","key":"` + notificationLifecycleTestKey + `"}}`
	return values
}

type refundNotificationLifecycleTestWorker struct {
	label        string
	order        *lifecycleTestOrder
	ignoreCancel bool

	started  chan struct{}
	canceled chan struct{}
	release  chan struct{}
	done     chan struct{}

	startOnce   sync.Once
	cancelOnce  sync.Once
	releaseOnce sync.Once
	doneOnce    sync.Once
}

func newRefundNotificationLifecycleTestWorker(label string, order *lifecycleTestOrder) *refundNotificationLifecycleTestWorker {
	return &refundNotificationLifecycleTestWorker{
		label:    label,
		order:    order,
		started:  make(chan struct{}),
		canceled: make(chan struct{}),
		release:  make(chan struct{}),
		done:     make(chan struct{}),
	}
}

func (worker *refundNotificationLifecycleTestWorker) Run(ctx context.Context) {
	worker.order.add(worker.label + ".start")
	worker.startOnce.Do(func() {
		close(worker.started)
	})
	if !worker.ignoreCancel {
		<-ctx.Done()
		worker.order.add(worker.label + ".canceled")
		worker.cancelOnce.Do(func() {
			close(worker.canceled)
		})
	}
	<-worker.release
	worker.order.add(worker.label + ".done")
	worker.doneOnce.Do(func() {
		close(worker.done)
	})
}

func (worker *refundNotificationLifecycleTestWorker) releaseNow() {
	worker.releaseOnce.Do(func() {
		close(worker.release)
	})
}

type refundNotificationLifecycleTestFactory struct {
	mu       sync.Mutex
	calls    int
	settings refundNotificationConfig
	service  refundBusinessPort
	worker   notificationRunner
	err      error
}

func (factory *refundNotificationLifecycleTestFactory) newRefundNotificationBusiness(_ context.Context, _ runtimeDatabase, _ *TestMode, settings refundNotificationConfig) (refundBusinessPort, notificationRunner, error) {
	factory.mu.Lock()
	factory.calls++
	factory.settings = settings
	factory.mu.Unlock()
	return factory.service, factory.worker, factory.err
}

func (factory *refundNotificationLifecycleTestFactory) snapshot() (int, refundNotificationConfig) {
	factory.mu.Lock()
	defer factory.mu.Unlock()
	return factory.calls, factory.settings
}

// TestRefundNotificationLifecycle covers the production-facing wiring split:
// refund-only delivery starts without turning on payment notifications, both
// loops start and stop independently, shutdown waits for both before sealing
// and closing the pool, and a configured refund factory must return a usable
// worker.
func TestRefundNotificationLifecycle(t *testing.T) {
	t.Run("refund only keeps payment delivery off", func(t *testing.T) {
		lifecycleTestClearPGEnv(t)
		order := &lifecycleTestOrder{}
		db := newLifecycleTestDB()
		listener := newLifecycleTestListener()
		server := newLifecycleTestServer(order)
		paymentWorker := newRefundNotificationLifecycleTestWorker("payment", order)
		refundWorker := newRefundNotificationLifecycleTestWorker("refund", order)
		t.Cleanup(paymentWorker.releaseNow)
		t.Cleanup(refundWorker.releaseNow)

		payments := &businessTestFactory{
			submit: &businessTestSubmitFake{},
			query:  &businessTestQueryFake{},
		}
		paymentFactory := &notificationLifecycleTestFactory{
			submit: &businessTestSubmitFake{},
			query:  &businessTestQueryFake{},
			worker: paymentWorker,
		}
		refundFactory := &refundNotificationLifecycleTestFactory{
			service: &appRefundServiceStub{},
			worker:  refundWorker,
		}
		refundCalls := 0
		deps := runtimeDeps{
			openDatabase:            func(context.Context, string) (runtimeDatabase, error) { return db, nil },
			listen:                  func(context.Context, string) (net.Listener, error) { return listener, nil },
			newServer:               func(*http.Server) runtimeServer { return server },
			newBusiness:             payments.newBusiness,
			newNotificationBusiness: paymentFactory.newNotificationBusiness,
			newRefundBusiness: func(context.Context, runtimeDatabase, *TestMode) (refundBusinessPort, error) {
				refundCalls++
				return nil, ErrStartup
			},
			newRefundNotificationBusiness: refundFactory.newRefundNotificationBusiness,
			businessRequired:              true,
		}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		t.Cleanup(func() {
			_ = listener.Close()
		})

		result := make(chan error, 1)
		go func() {
			result <- runWith(ctx, lifecycleTestLookup(refundNotificationLifecycleTestValues()), io.Discard, deps, lifecycleTestLimits())
		}()
		lifecycleTestWaitSignal(t, server.started, "runtime server did not start")
		lifecycleTestWaitSignal(t, refundWorker.started, "refund notification worker did not start")

		if calls, _ := paymentFactory.snapshot(); calls != 0 {
			t.Fatal("refund-only runtime used the payment notification factory")
		}
		select {
		case <-paymentWorker.started:
			t.Fatal("refund-only runtime started the payment notification worker")
		default:
		}
		if calls, _, _, _ := payments.snapshot(); calls != 1 {
			t.Fatal("refund-only runtime did not keep the payment business factory exactly once")
		}
		if calls, settings := refundFactory.snapshot(); calls != 1 || !settings.Enabled() {
			t.Fatal("refund notification factory was not called once with enabled configuration")
		}
		if refundCalls != 0 {
			t.Fatal("enabled refund notifications used the disabled refund factory")
		}

		cancel()
		lifecycleTestWaitSignal(t, refundWorker.canceled, "refund notification worker was not canceled during shutdown")
		refundWorker.releaseNow()
		if err := lifecycleTestWaitError(t, result, 2*time.Second); err != nil {
			t.Fatal("normal runtime shutdown returned an error")
		}
		if _, _, closeCalls, _ := db.snapshot(); closeCalls != 1 {
			t.Fatal("runtime database was not closed exactly once")
		}
	})

	t.Run("both loops start independently and shutdown waits for both", func(t *testing.T) {
		lifecycleTestClearPGEnv(t)
		observer, socket := testmodeTestStartObserver(t, 1)
		order := &lifecycleTestOrder{}
		db := newLifecycleTestDB()
		db.closeFn = func() {
			order.add("db.close")
		}
		listener := newLifecycleTestListener()
		server := newLifecycleTestServer(order)
		paymentWorker := newRefundNotificationLifecycleTestWorker("payment", order)
		refundWorker := newRefundNotificationLifecycleTestWorker("refund", order)
		t.Cleanup(paymentWorker.releaseNow)
		t.Cleanup(refundWorker.releaseNow)

		paymentFactory := &notificationLifecycleTestFactory{
			submit: &businessTestSubmitFake{},
			query:  &businessTestQueryFake{},
			worker: paymentWorker,
		}
		refundFactory := &refundNotificationLifecycleTestFactory{
			service: &appRefundServiceStub{},
			worker:  refundWorker,
		}
		refundCalls := 0
		deps := runtimeDeps{
			openDatabase:            func(context.Context, string) (runtimeDatabase, error) { return db, nil },
			listen:                  func(context.Context, string) (net.Listener, error) { return listener, nil },
			newServer:               func(*http.Server) runtimeServer { return server },
			newNotificationBusiness: paymentFactory.newNotificationBusiness,
			newRefundBusiness: func(context.Context, runtimeDatabase, *TestMode) (refundBusinessPort, error) {
				refundCalls++
				return nil, ErrStartup
			},
			newRefundNotificationBusiness: refundFactory.newRefundNotificationBusiness,
			businessRequired:              true,
		}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		t.Cleanup(func() {
			_ = listener.Close()
		})

		result := make(chan error, 1)
		go func() {
			result <- runWith(ctx, lifecycleTestLookup(refundNotificationLifecycleTestModeDualValues(socket)), io.Discard, deps, lifecycleTestLimits())
		}()
		lifecycleTestWaitSignal(t, server.started, "runtime server did not start")
		lifecycleTestWaitSignal(t, paymentWorker.started, "payment notification worker did not start")
		lifecycleTestWaitSignal(t, refundWorker.started, "refund notification worker did not start")

		if calls, settings := paymentFactory.snapshot(); calls != 1 || !settings.Enabled() {
			t.Fatal("payment notification factory was not called once with enabled configuration")
		}
		if calls, settings := refundFactory.snapshot(); calls != 1 || !settings.Enabled() {
			t.Fatal("refund notification factory was not called once with enabled configuration")
		}
		if refundCalls != 0 {
			t.Fatal("enabled refund notifications used the disabled refund factory")
		}

		cancel()
		lifecycleTestWaitSignal(t, paymentWorker.canceled, "payment notification worker was not canceled during shutdown")
		lifecycleTestWaitSignal(t, refundWorker.canceled, "refund notification worker was not canceled during shutdown")
		select {
		case err := <-result:
			t.Fatalf("runtime returned while both notification loops were still running: %v", err)
		default:
		}
		if _, _, sealed := observer.SealedGeneration(1); sealed {
			t.Fatal("test observer was sealed while both notification loops were still running")
		}
		if _, _, closeCalls, _ := db.snapshot(); closeCalls != 0 {
			t.Fatal("database was closed while both notification loops were still running")
		}

		paymentWorker.releaseNow()
		lifecycleTestWaitSignal(t, paymentWorker.done, "payment notification worker did not finish after release")
		select {
		case err := <-result:
			t.Fatalf("runtime returned before the refund notification worker stopped: %v", err)
		default:
		}
		if _, _, sealed := observer.SealedGeneration(1); sealed {
			t.Fatal("test observer was sealed while the refund notification worker was still running")
		}
		if _, _, closeCalls, _ := db.snapshot(); closeCalls != 0 {
			t.Fatal("database was closed while the refund notification worker was still running")
		}

		refundWorker.releaseNow()
		if err := lifecycleTestWaitError(t, result, 2*time.Second); err != nil {
			t.Fatal("normal runtime shutdown returned an error")
		}
		if !order.before("payment.done", "db.close") {
			t.Fatal("payment notification worker did not stop before the database was closed")
		}
		if !order.before("refund.done", "db.close") {
			t.Fatal("refund notification worker did not stop before the database was closed")
		}
		if _, _, sealed := observer.SealedGeneration(1); !sealed {
			t.Fatal("test observer was not sealed after both notification workers stopped")
		}
		if _, _, closeCalls, _ := db.snapshot(); closeCalls != 1 {
			t.Fatal("database was not closed exactly once")
		}
	})

	t.Run("configured refund factory requires a usable worker", func(t *testing.T) {
		for _, testCase := range []struct {
			name   string
			worker notificationRunner
		}{
			{name: "nil worker", worker: nil},
			{name: "typed nil worker", worker: (*refundNotificationLifecycleTestWorker)(nil)},
		} {
			t.Run(testCase.name, func(t *testing.T) {
				lifecycleTestClearPGEnv(t)
				order := &lifecycleTestOrder{}
				db := newLifecycleTestDB()
				listener := newLifecycleTestListener()
				server := newLifecycleTestServer(order)
				payments := &businessTestFactory{
					submit: &businessTestSubmitFake{},
					query:  &businessTestQueryFake{},
				}
				refundFactory := &refundNotificationLifecycleTestFactory{
					service: &appRefundServiceStub{},
					worker:  testCase.worker,
				}
				deps := runtimeDeps{
					openDatabase:                  func(context.Context, string) (runtimeDatabase, error) { return db, nil },
					listen:                        func(context.Context, string) (net.Listener, error) { return listener, nil },
					newServer:                     func(*http.Server) runtimeServer { return server },
					newBusiness:                   payments.newBusiness,
					newRefundNotificationBusiness: refundFactory.newRefundNotificationBusiness,
					businessRequired:              true,
				}
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				t.Cleanup(func() {
					_ = listener.Close()
				})

				result := make(chan error, 1)
				go func() {
					result <- runWith(ctx, lifecycleTestLookup(refundNotificationLifecycleTestValues()), io.Discard, deps, lifecycleTestLimits())
				}()
				err := lifecycleTestWaitError(t, result, 2*time.Second)
				if !errors.Is(err, ErrStartup) {
					t.Fatal("enabled refund notifications with an unusable worker did not return ErrStartup")
				}
				if calls, _ := refundFactory.snapshot(); calls != 1 {
					t.Fatal("refund notification factory was not called exactly once")
				}
				select {
				case <-server.started:
					t.Fatal("runtime server started after an unusable refund notification worker")
				default:
				}
				if _, _, closeCalls, _ := db.snapshot(); closeCalls != 1 {
					t.Fatal("startup failure did not close the runtime database exactly once")
				}
			})
		}
	})

	t.Run("blocked refund loop shares the bounded shutdown deadline", func(t *testing.T) {
		lifecycleTestClearPGEnv(t)
		order := &lifecycleTestOrder{}
		db := newLifecycleTestDB()
		listener := newLifecycleTestListener()
		server := newLifecycleTestServer(order)
		paymentWorker := newRefundNotificationLifecycleTestWorker("payment", order)
		refundWorker := newRefundNotificationLifecycleTestWorker("refund", order)
		refundWorker.ignoreCancel = true
		t.Cleanup(paymentWorker.releaseNow)
		t.Cleanup(refundWorker.releaseNow)

		paymentFactory := &notificationLifecycleTestFactory{
			submit: &businessTestSubmitFake{},
			query:  &businessTestQueryFake{},
			worker: paymentWorker,
		}
		refundFactory := &refundNotificationLifecycleTestFactory{
			service: &appRefundServiceStub{},
			worker:  refundWorker,
		}
		deps := runtimeDeps{
			openDatabase:                  func(context.Context, string) (runtimeDatabase, error) { return db, nil },
			listen:                        func(context.Context, string) (net.Listener, error) { return listener, nil },
			newServer:                     func(*http.Server) runtimeServer { return server },
			newNotificationBusiness:       paymentFactory.newNotificationBusiness,
			newRefundNotificationBusiness: refundFactory.newRefundNotificationBusiness,
			businessRequired:              true,
		}
		limits := lifecycleTestLimits()
		limits.shutdown = 150 * time.Millisecond
		limits.closeReserve = 50 * time.Millisecond
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		t.Cleanup(func() {
			_ = listener.Close()
		})

		start := time.Now()
		result := make(chan error, 1)
		go func() {
			result <- runWith(ctx, lifecycleTestLookup(refundNotificationLifecycleTestDualValues()), io.Discard, deps, limits)
		}()
		lifecycleTestWaitSignal(t, server.started, "runtime server did not start")
		lifecycleTestWaitSignal(t, paymentWorker.started, "payment notification worker did not start")
		lifecycleTestWaitSignal(t, refundWorker.started, "refund notification worker did not start")

		cancel()
		lifecycleTestWaitSignal(t, paymentWorker.canceled, "payment notification worker was not canceled during shutdown")
		paymentWorker.releaseNow()
		lifecycleTestWaitSignal(t, paymentWorker.done, "payment notification worker did not finish after cancellation")

		err := lifecycleTestWaitError(t, result, 2*time.Second)
		if !errors.Is(err, ErrShutdown) {
			t.Fatal("blocked refund notification worker did not produce ErrShutdown")
		}
		if elapsed := time.Since(start); elapsed >= time.Second {
			t.Fatal("refund notification worker stop exceeded the shutdown budget")
		}
		if _, _, closeCalls, _ := db.snapshot(); closeCalls != 0 {
			t.Fatal("database was closed while a blocked refund notification worker was still running")
		}

		refundWorker.releaseNow()
		lifecycleTestWaitSignal(t, refundWorker.done, "blocked refund notification worker did not finish after release")
	})
}

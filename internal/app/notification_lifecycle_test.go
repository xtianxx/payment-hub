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

	"payment-hub/internal/httpapi"
)

const notificationLifecycleTestKey = "FAKE-notification-key-LIFECYCLE"

func notificationLifecycleTestValues() map[string]string {
	values := lifecycleTestBaseValues()
	values[notificationDestinationsEnvName] = `{"` + lifecycleTestClientID + `":{"url":"http://127.0.0.1:18080/notify","key":"` + notificationLifecycleTestKey + `"}}`
	return values
}

func notificationLifecycleTestModeValues(socket string) map[string]string {
	values := shutdownCleanupTestValues(socket)
	values[notificationDestinationsEnvName] = `{"` + lifecycleTestClientID + `":{"url":"http://127.0.0.1:18080/notify","key":"` + notificationLifecycleTestKey + `"}}`
	return values
}

type notificationLifecycleTestWorker struct {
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

func newNotificationLifecycleTestWorker(order *lifecycleTestOrder) *notificationLifecycleTestWorker {
	return &notificationLifecycleTestWorker{
		order:    order,
		started:  make(chan struct{}),
		canceled: make(chan struct{}),
		release:  make(chan struct{}),
		done:     make(chan struct{}),
	}
}

func (worker *notificationLifecycleTestWorker) Run(ctx context.Context) {
	worker.order.add("worker.start")
	worker.startOnce.Do(func() {
		close(worker.started)
	})
	if !worker.ignoreCancel {
		<-ctx.Done()
		worker.order.add("worker.canceled")
		worker.cancelOnce.Do(func() {
			close(worker.canceled)
		})
	}
	<-worker.release
	worker.order.add("worker.done")
	worker.doneOnce.Do(func() {
		close(worker.done)
	})
}

func (worker *notificationLifecycleTestWorker) releaseNow() {
	worker.releaseOnce.Do(func() {
		close(worker.release)
	})
}

type notificationStartTestWorker struct {
	started  chan struct{}
	canceled chan struct{}
}

func newNotificationStartTestWorker() *notificationStartTestWorker {
	return &notificationStartTestWorker{
		started:  make(chan struct{}),
		canceled: make(chan struct{}),
	}
}

func (worker *notificationStartTestWorker) Run(ctx context.Context) {
	close(worker.started)
	<-ctx.Done()
	close(worker.canceled)
}

func TestStartNotificationWorkerSkipsAlreadyCanceledLifecycle(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	worker := newNotificationStartTestWorker()

	done := startNotificationWorker(ctx, worker)
	if done != nil {
		t.Fatal("canceled lifecycle context still started a notification worker")
	}
	select {
	case <-worker.started:
		t.Fatal("notification worker entered Run after lifecycle cancellation")
	default:
	}
}

func TestStartNotificationWorkerFollowsLifecycleCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	worker := newNotificationStartTestWorker()

	done := startNotificationWorker(ctx, worker)
	if done == nil {
		t.Fatal("live lifecycle context did not start a notification worker")
	}
	lifecycleTestWaitSignal(t, worker.started, "notification worker did not enter Run")
	cancel()
	lifecycleTestWaitSignal(t, worker.canceled, "notification worker did not observe lifecycle cancellation")
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("notification worker done signal did not close after cancellation")
	}
}

type notificationLifecycleTestFactory struct {
	mu       sync.Mutex
	calls    int
	settings notificationConfig
	submit   httpapi.PaymentSubmitter
	query    httpapi.PaymentQuerier
	worker   notificationRunner
	err      error
}

func (factory *notificationLifecycleTestFactory) newNotificationBusiness(_ context.Context, _ runtimeDatabase, _ *TestMode, settings notificationConfig) (httpapi.PaymentSubmitter, httpapi.PaymentQuerier, notificationRunner, error) {
	factory.mu.Lock()
	factory.calls++
	factory.settings = settings
	factory.mu.Unlock()
	return factory.submit, factory.query, factory.worker, factory.err
}

func (factory *notificationLifecycleTestFactory) snapshot() (int, notificationConfig) {
	factory.mu.Lock()
	defer factory.mu.Unlock()
	return factory.calls, factory.settings
}

func TestRunWithNotificationWorkerStopsBeforeObserverAndPool(t *testing.T) {
	lifecycleTestClearPGEnv(t)
	observer, socket := testmodeTestStartObserver(t, 1)
	order := &lifecycleTestOrder{}
	db := newLifecycleTestDB()
	db.closeFn = func() {
		order.add("db.close")
	}
	listener := newLifecycleTestListener()
	server := newLifecycleTestServer(order)
	worker := newNotificationLifecycleTestWorker(order)
	t.Cleanup(worker.releaseNow)
	factory := &notificationLifecycleTestFactory{
		submit: &businessTestSubmitFake{},
		query:  &businessTestQueryFake{},
		worker: worker,
	}
	deps := runtimeDeps{
		openDatabase:            func(context.Context, string) (runtimeDatabase, error) { return db, nil },
		listen:                  func(context.Context, string) (net.Listener, error) { return listener, nil },
		newServer:               func(*http.Server) runtimeServer { return server },
		newNotificationBusiness: factory.newNotificationBusiness,
		businessRequired:        true,
	}
	limits := lifecycleTestLimits()
	limits.shutdown = time.Second
	limits.closeReserve = 100 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	t.Cleanup(func() {
		_ = listener.Close()
	})

	result := make(chan error, 1)
	go func() {
		result <- runWith(ctx, lifecycleTestLookup(notificationLifecycleTestModeValues(socket)), io.Discard, deps, limits)
	}()
	lifecycleTestWaitSignal(t, server.started, "runtime server did not start")
	lifecycleTestWaitSignal(t, worker.started, "notification worker did not start")

	if calls, settings := factory.snapshot(); calls != 1 || !settings.Enabled() {
		t.Fatal("notification business factory was not called once with enabled configuration")
	}

	cancel()
	lifecycleTestWaitSignal(t, worker.canceled, "notification worker was not canceled during shutdown")

	select {
	case err := <-result:
		t.Fatalf("runtime returned before the worker stopped: %v", err)
	default:
	}
	if _, _, sealed := observer.SealedGeneration(1); sealed {
		t.Fatal("test observer was sealed while the notification worker was still running")
	}
	if _, _, closeCalls, _ := db.snapshot(); closeCalls != 0 {
		t.Fatal("database was closed while the notification worker was still running")
	}

	worker.releaseNow()
	if err := lifecycleTestWaitError(t, result, 2*time.Second); err != nil {
		t.Fatal("normal runtime shutdown returned an error")
	}
	if !order.before("worker.done", "db.close") {
		t.Fatal("notification worker did not stop before the database was closed")
	}
	if _, _, sealed := observer.SealedGeneration(1); !sealed {
		t.Fatal("test observer was not sealed after normal shutdown")
	}
	if _, _, closeCalls, _ := db.snapshot(); closeCalls != 1 {
		t.Fatal("database was not closed exactly once")
	}
}

func TestRunWithNotificationWorkerNotStartedWhenStartupFails(t *testing.T) {
	lifecycleTestClearPGEnv(t)
	order := &lifecycleTestOrder{}
	db := newLifecycleTestDB()
	listener := newLifecycleTestListener()
	worker := newNotificationLifecycleTestWorker(order)
	t.Cleanup(worker.releaseNow)
	factory := &notificationLifecycleTestFactory{
		submit: &businessTestSubmitFake{},
		query:  &businessTestQueryFake{},
		worker: worker,
	}
	deps := runtimeDeps{
		openDatabase:            func(context.Context, string) (runtimeDatabase, error) { return db, nil },
		listen:                  func(context.Context, string) (net.Listener, error) { return listener, nil },
		newServer:               func(*http.Server) runtimeServer { return nil },
		newNotificationBusiness: factory.newNotificationBusiness,
		businessRequired:        true,
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	t.Cleanup(func() {
		_ = listener.Close()
	})

	result := make(chan error, 1)
	go func() {
		result <- runWith(ctx, lifecycleTestLookup(notificationLifecycleTestValues()), io.Discard, deps, lifecycleTestLimits())
	}()
	err := lifecycleTestWaitError(t, result, 2*time.Second)
	if !errors.Is(err, ErrRuntime) {
		t.Fatal("server creation failure did not return ErrRuntime")
	}
	select {
	case <-worker.started:
		t.Fatal("notification worker started before all fallible startup steps completed")
	default:
	}
	if calls, _ := factory.snapshot(); calls != 1 {
		t.Fatal("notification business factory was not called exactly once")
	}
	if _, _, closeCalls, _ := db.snapshot(); closeCalls != 1 {
		t.Fatal("startup failure did not close the runtime database exactly once")
	}
}

func TestRunWithNotificationsEnabledRequiresFactoryBeforeOpen(t *testing.T) {
	lifecycleTestClearPGEnv(t)
	var openCalls int
	var mu sync.Mutex
	deps := runtimeDeps{
		openDatabase: func(context.Context, string) (runtimeDatabase, error) {
			mu.Lock()
			openCalls++
			mu.Unlock()
			return nil, errors.New("unexpected open")
		},
		listen: func(context.Context, string) (net.Listener, error) {
			return nil, errors.New("unexpected listen")
		},
		newServer: func(*http.Server) runtimeServer {
			return newLifecycleTestServer(&lifecycleTestOrder{})
		},
		businessRequired: true,
	}
	err := runWith(context.Background(), lifecycleTestLookup(notificationLifecycleTestValues()), io.Discard, deps, lifecycleTestLimits())
	if !errors.Is(err, ErrRuntimeConfig) {
		t.Fatal("enabled notifications without a business factory did not return ErrRuntimeConfig")
	}
	mu.Lock()
	calls := openCalls
	mu.Unlock()
	if calls != 0 {
		t.Fatal("invalid notification wiring opened the database")
	}
}

func TestRunWithNotificationsDisabledKeepsLegacyBusinessPath(t *testing.T) {
	lifecycleTestClearPGEnv(t)
	db := newLifecycleTestDB()
	server := newLifecycleTestServer(&lifecycleTestOrder{})
	listener := newLifecycleTestListener()
	business := &businessTestFactory{
		submit: &businessTestSubmitFake{},
		query:  &businessTestQueryFake{},
	}
	var notificationCalls int
	var mu sync.Mutex
	deps := runtimeDeps{
		openDatabase: func(context.Context, string) (runtimeDatabase, error) { return db, nil },
		listen:       func(context.Context, string) (net.Listener, error) { return listener, nil },
		newServer:    func(*http.Server) runtimeServer { return server },
		newBusiness:  business.newBusiness,
		newNotificationBusiness: func(context.Context, runtimeDatabase, *TestMode, notificationConfig) (httpapi.PaymentSubmitter, httpapi.PaymentQuerier, notificationRunner, error) {
			mu.Lock()
			notificationCalls++
			mu.Unlock()
			return nil, nil, nil, errors.New("unexpected notification factory call")
		},
		businessRequired: true,
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	t.Cleanup(func() {
		_ = listener.Close()
	})

	result := make(chan error, 1)
	go func() {
		result <- runWith(ctx, lifecycleTestLookup(lifecycleTestBaseValues()), io.Discard, deps, lifecycleTestLimits())
	}()
	lifecycleTestWaitSignal(t, server.started, "runtime server did not start")
	cancel()
	if err := lifecycleTestWaitError(t, result, 2*time.Second); err != nil {
		t.Fatal("disabled notification runtime returned an error")
	}
	if calls, _, _, _ := business.snapshot(); calls != 1 {
		t.Fatal("disabled notification runtime did not use the legacy business factory exactly once")
	}
	mu.Lock()
	calls := notificationCalls
	mu.Unlock()
	if calls != 0 {
		t.Fatal("disabled notification runtime used the notification business factory")
	}
}

func TestRunWithNotificationWorkerStopIsBounded(t *testing.T) {
	lifecycleTestClearPGEnv(t)
	order := &lifecycleTestOrder{}
	db := newLifecycleTestDB()
	listener := newLifecycleTestListener()
	server := newLifecycleTestServer(order)
	worker := newNotificationLifecycleTestWorker(order)
	worker.ignoreCancel = true
	t.Cleanup(worker.releaseNow)
	factory := &notificationLifecycleTestFactory{
		submit: &businessTestSubmitFake{},
		query:  &businessTestQueryFake{},
		worker: worker,
	}
	deps := runtimeDeps{
		openDatabase:            func(context.Context, string) (runtimeDatabase, error) { return db, nil },
		listen:                  func(context.Context, string) (net.Listener, error) { return listener, nil },
		newServer:               func(*http.Server) runtimeServer { return server },
		newNotificationBusiness: factory.newNotificationBusiness,
		businessRequired:        true,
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
		result <- runWith(ctx, lifecycleTestLookup(notificationLifecycleTestValues()), io.Discard, deps, limits)
	}()
	lifecycleTestWaitSignal(t, server.started, "runtime server did not start")
	lifecycleTestWaitSignal(t, worker.started, "notification worker did not start")
	cancel()
	err := lifecycleTestWaitError(t, result, 2*time.Second)
	if !errors.Is(err, ErrShutdown) {
		t.Fatal("blocked notification worker did not produce ErrShutdown")
	}
	if elapsed := time.Since(start); elapsed >= time.Second {
		t.Fatal("notification worker stop exceeded the shutdown budget")
	}
	if _, _, closeCalls, _ := db.snapshot(); closeCalls != 0 {
		t.Fatal("database was closed while a blocked notification worker was still running")
	}

	worker.releaseNow()
	select {
	case <-worker.done:
	case <-time.After(time.Second):
		t.Fatal("blocked notification worker did not finish after release")
	}
}

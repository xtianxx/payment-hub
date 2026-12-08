package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"strconv"
	"sync"
	"time"

	"payment-hub/internal/httpapi"
	"payment-hub/internal/metrics"
)

var errReadyzAdmissionClosed = errors.New("app: readiness admission closed")

const startupDiagnosticReserveCap = 250 * time.Millisecond

const (
	metricsReadHeaderTimeout = 2 * time.Second
	metricsReadTimeout       = 2 * time.Second
	metricsWriteTimeout      = 5 * time.Second
	metricsIdleTimeout       = 30 * time.Second
	metricsShutdownGrace     = 500 * time.Millisecond
	serveFailureLogTimeout   = 500 * time.Millisecond
)

type startupBudget struct {
	deadline time.Time
	reserve  time.Duration
}

// newStartupBudget carves a short diagnostic reserve out of the original
// absolute startup deadline. The reserve is not additive: dependency work stops
// at deadline-reserve, and the diagnostic window is bounded by the same
// deadline. The proportional term keeps short test budgets usable, and the cap
// keeps a blocked writer from consuming a large part of the default 30s budget.
func newStartupBudget(ctx context.Context, startup time.Duration) startupBudget {
	deadline := time.Now().Add(startup)
	if parentDeadline, ok := ctx.Deadline(); ok && parentDeadline.Before(deadline) {
		deadline = parentDeadline
	}
	total := time.Until(deadline)
	reserve := total / 4
	if reserve > startupDiagnosticReserveCap {
		reserve = startupDiagnosticReserveCap
	}
	if reserve < 0 {
		reserve = 0
	}
	return startupBudget{deadline: deadline, reserve: reserve}
}

func (budget startupBudget) workDeadline() time.Time {
	return budget.deadline.Add(-budget.reserve)
}

func runWith(ctx context.Context, lookup func(string) (string, bool), writer io.Writer, deps runtimeDeps, limits runtimeLimits) error {
	if ctx == nil || ctx.Err() != nil || lookup == nil || writer == nil ||
		deps.openDatabase == nil || deps.listen == nil || deps.newServer == nil ||
		!validRuntimeLimits(limits) {
		return ErrRuntimeConfig
	}
	appConfig, err := LoadConfig(lookup)
	if err != nil {
		return ErrRuntimeConfig
	}
	notificationSettings, err := LoadNotificationConfig(lookup, appConfig.APIKey)
	if err != nil {
		return fmt.Errorf("%w: %s is invalid", ErrRuntimeConfig, notificationDestinationsEnvName)
	}
	refundNotificationSettings, err := LoadRefundNotificationConfig(lookup, notificationSettings, appConfig.APIKey)
	if err != nil {
		return fmt.Errorf("%w: %s is invalid", ErrRuntimeConfig, refundNotificationDestinationsEnvName)
	}
	if notificationSettings.Enabled() && deps.newNotificationBusiness == nil {
		return fmt.Errorf("%w: %s requires notification business wiring", ErrRuntimeConfig, notificationDestinationsEnvName)
	}
	if refundNotificationSettings.Enabled() && deps.newRefundNotificationBusiness == nil {
		return fmt.Errorf("%w: %s requires refund notification business wiring", ErrRuntimeConfig, refundNotificationDestinationsEnvName)
	}
	authConfig := httpapi.AuthConfig{ClientID: appConfig.ClientID, APIKey: appConfig.APIKey}
	databaseURL, ok := lookup(databaseURLEnvName)
	if !ok || databaseURL == "" {
		return ErrRuntimeConfig
	}
	httpAddr, ok := lookup(httpAddrEnvName)
	if !ok || httpAddr == "" {
		return ErrRuntimeConfig
	}
	if !validRuntimeHTTPAddr(httpAddr) || runtimePGEnvInjected(lookup) {
		return ErrRuntimeConfig
	}
	metricsAddr, metricsEnabled, metricsErr := resolveMetricsAddr(lookup)
	if metricsErr != nil {
		return ErrRuntimeConfig
	}
	dbTimingDiagnostics, diagnosticsErr := resolveDBTimingDiagnostics(lookup)
	if diagnosticsErr != nil {
		return diagnosticsErr
	}
	if dbTimingDiagnostics && !metricsEnabled {
		return fmt.Errorf(
			"%w: %s=1 requires an explicitly configured %s",
			ErrRuntimeConfig,
			dbTimingDiagnosticsEnvName,
			metricsAddrEnvName,
		)
	}
	if metricsEnabled && deps.newMetricsRuntime == nil {
		return ErrRuntimeConfig
	}
	testModeConfig, err := LoadTestModeConfig(lookup)
	if err != nil {
		return ErrRuntimeConfig
	}
	if _, err := parseRuntimeDatabaseConfig(databaseURL); err != nil {
		return ErrRuntimeConfig
	}

	logger := newRuntimeLogger(writer)
	startup := newStartupBudget(ctx, limits.startup)
	startupCtx, cancelStartup := context.WithDeadline(ctx, startup.workDeadline())
	defer cancelStartup()
	cleanupCtx, cancelCleanup := context.WithDeadline(ctx, startup.deadline)
	defer cancelCleanup()

	// Database timing diagnostics are an explicit opt-in and require the
	// metrics listener to already be configured. The marker is passed through
	// the existing context instead of widening the runtimeDeps openDatabase
	// signature, so a normal metrics scrape installs neither tracer nor
	// histograms.
	openCtx := startupCtx
	if dbTimingDiagnostics {
		openCtx = withDatabaseInstrumentation(startupCtx)
	}
	db, err := deps.openDatabase(openCtx, databaseURL)
	if err != nil {
		logger.logStartupFailure(startup, LogStagePersistence, startupCtx.Err(), err)
		return ErrStartup
	}
	var testMode *TestMode
	var listener net.Listener
	var metricsListener net.Listener
	startupComplete := false
	defer func() {
		if startupComplete {
			return
		}
		if testMode != nil {
			_ = testMode.Close()
		}
		if metricsListener != nil {
			_ = metricsListener.Close()
		}
		if listener != nil {
			_ = listener.Close()
		}
		_ = closeRuntimeDatabaseStartup(db, cleanupCtx, limits)
	}()
	var metricsRuntime *metrics.Runtime
	if metricsEnabled {
		metricsRuntime, metricsErr = deps.newMetricsRuntime(startupCtx, db)
		if metricsErr != nil {
			logger.logStartupFailure(startup, LogStageEntry, startupCtx.Err(), metricsErr)
			return ErrStartup
		}
		if metricsRuntime == nil || metricsRuntime.Handler == nil || metricsRuntime.HTTP == nil {
			logger.logStartupFailure(startup, LogStageEntry, startupCtx.Err(), ErrStartup)
			return ErrStartup
		}
	}

	if !notificationSettings.Enabled() && deps.businessRequired && deps.newBusiness == nil {
		logger.logStartupFailure(startup, LogStageEntry, startupCtx.Err(), ErrStartup)
		return ErrStartup
	}

	var pingErr error
	for {
		pingErr = db.Ping(startupCtx)
		if pingErr == nil {
			if startupCtx.Err() != nil {
				logger.logStartupFailure(startup, LogStagePersistence, startupCtx.Err(), nil)
				return ErrStartup
			}
			break
		}
		if startupCtx.Err() != nil {
			logger.logStartupFailure(startup, LogStagePersistence, startupCtx.Err(), pingErr)
			return ErrStartup
		}
		timer := time.NewTimer(limits.retry)
		select {
		case <-startupCtx.Done():
			timer.Stop()
			logger.logStartupFailure(startup, LogStagePersistence, startupCtx.Err(), pingErr)
			return ErrStartup
		case <-timer.C:
		}
	}

	if err := db.CheckMigrations(startupCtx); err != nil {
		logger.logStartupFailure(startup, LogStagePersistence, startupCtx.Err(), err)
		return ErrStartup
	}
	if startupCtx.Err() != nil {
		logger.logStartupFailure(startup, LogStagePersistence, startupCtx.Err(), nil)
		return ErrStartup
	}
	if testModeConfig.Enabled {
		testMode, err = OpenTestMode(startupCtx, testModeConfig)
		if err != nil {
			logger.logStartupFailure(startup, LogStageEntry, startupCtx.Err(), err)
			return ErrStartup
		}
		if startupCtx.Err() != nil {
			logger.logStartupFailure(startup, LogStageEntry, startupCtx.Err(), nil)
			return ErrStartup
		}
	}
	listener, err = deps.listen(startupCtx, httpAddr)
	if err != nil {
		logger.logStartupFailure(startup, LogStageEntry, startupCtx.Err(), err)
		return ErrStartup
	}
	if listener == nil {
		logger.logStartupFailure(startup, LogStageEntry, startupCtx.Err(), ErrStartup)
		return ErrStartup
	}
	if startupCtx.Err() != nil {
		logger.logStartupFailure(startup, LogStageEntry, startupCtx.Err(), nil)
		return ErrStartup
	}
	if metricsRuntime != nil {
		metricsListener, err = deps.listen(startupCtx, metricsAddr)
		if err != nil {
			logger.logStartupFailure(startup, LogStageEntry, startupCtx.Err(), err)
			return ErrStartup
		}
		if metricsListener == nil {
			logger.logStartupFailure(startup, LogStageEntry, startupCtx.Err(), ErrStartup)
			return ErrStartup
		}
		if startupCtx.Err() != nil {
			logger.logStartupFailure(startup, LogStageEntry, startupCtx.Err(), nil)
			return ErrStartup
		}
	}

	gate := newReadyGate()
	workCtx, cancelWork := context.WithCancel(context.Background())
	defer cancelWork()
	// The delivery loops get their own cancellations so stopping notification
	// work never cancels payments that are still draining through the ready
	// gate, and so neither loop's shutdown wait can delay cancellation of the
	// other. They are derived from the Run lifecycle context, not Background, so
	// a caller cancellation between the last startup check and worker start is
	// already visible to each worker. Separate cancels still let the runtime
	// stop delivery before sealing the observer or closing the shared pool.
	workerCtx, cancelWorker := context.WithCancel(ctx)
	defer cancelWorker()
	refundWorkerCtx, cancelRefundWorker := context.WithCancel(ctx)
	defer cancelRefundWorker()

	var submit httpapi.PaymentSubmitter
	var query httpapi.PaymentQuerier
	var notificationWorker notificationRunner
	var refundNotificationWorker notificationRunner
	if notificationSettings.Enabled() {
		rawSubmit, rawQuery, rawWorker, factoryErr := deps.newNotificationBusiness(workCtx, db, testMode, notificationSettings)
		if factoryErr != nil {
			logger.logStartupFailure(startup, LogStageEntry, startupCtx.Err(), factoryErr)
			return ErrStartup
		}
		if !validBusinessPort(rawSubmit) || !validBusinessPort(rawQuery) || !validBusinessPort(rawWorker) {
			logger.logStartupFailure(startup, LogStageEntry, startupCtx.Err(), ErrStartup)
			return ErrStartup
		}
		gated, gatedErr := newGatedPaymentService(gate, rawSubmit, rawQuery)
		if gatedErr != nil {
			logger.logStartupFailure(startup, LogStageEntry, startupCtx.Err(), gatedErr)
			return ErrStartup
		}
		notificationWorker = rawWorker
		submit = gated
		query = gated
	} else if deps.newBusiness != nil {
		rawSubmit, rawQuery, factoryErr := deps.newBusiness(workCtx, db, testMode)
		if factoryErr != nil {
			logger.logStartupFailure(startup, LogStageEntry, startupCtx.Err(), factoryErr)
			return ErrStartup
		}
		if !validBusinessPort(rawSubmit) || !validBusinessPort(rawQuery) {
			logger.logStartupFailure(startup, LogStageEntry, startupCtx.Err(), ErrStartup)
			return ErrStartup
		}
		gated, gatedErr := newGatedPaymentService(gate, rawSubmit, rawQuery)
		if gatedErr != nil {
			logger.logStartupFailure(startup, LogStageEntry, startupCtx.Err(), gatedErr)
			return ErrStartup
		}
		submit = gated
		query = gated
	}

	check := func(checkCtx context.Context) error {
		done, admitted := gate.begin()
		if !admitted {
			return errReadyzAdmissionClosed
		}
		defer done()
		probeCtx, cancel := context.WithTimeout(checkCtx, limits.probe)
		defer cancel()
		return db.Ping(probeCtx)
	}
	var routerOptions []httpapi.Option
	if metricsRuntime != nil {
		routerOptions = append(routerOptions, httpapi.WithMiddleware(metricsRuntime.Middleware()))
	}
	router := httpapi.NewRouter(check, routerOptions...)
	if submit != nil {
		router, err = httpapi.NewRouterWithPayments(check, authConfig, submit, query, routerOptions...)
		if err != nil {
			logger.logStartupFailure(startup, LogStageEntry, startupCtx.Err(), err)
			return ErrStartup
		}
	}
	// Refund routes keep their existing factory while refund notifications are
	// disabled. When they are enabled, the notification-aware refund factory
	// builds the same service and the independent delivery loop from one
	// test-mode-hooked store; payment notification wiring above is untouched.
	var refundService refundBusinessPort
	refundBusinessConfigured := refundNotificationSettings.Enabled() || deps.newRefundBusiness != nil
	if refundNotificationSettings.Enabled() {
		refundService, refundNotificationWorker, err = deps.newRefundNotificationBusiness(workCtx, db, testMode, refundNotificationSettings)
	} else if deps.newRefundBusiness != nil {
		refundService, err = deps.newRefundBusiness(workCtx, db, testMode)
	}
	if refundBusinessConfigured {
		if err != nil || !validBusinessPort(refundService) {
			logger.logStartupFailure(startup, LogStageEntry, startupCtx.Err(), ErrStartup)
			return ErrStartup
		}
		if refundNotificationSettings.Enabled() && !validBusinessPort(refundNotificationWorker) {
			logger.logStartupFailure(startup, LogStageEntry, startupCtx.Err(), ErrStartup)
			return ErrStartup
		}
		gated := &gatedRefundService{
			gate:       gate,
			service:    refundService,
			failureLog: newBoundedRefundFailureLogger(logger.logger),
		}
		if err := httpapi.RegisterRefundRoutes(router, authConfig, gated, gated); err != nil {
			logger.logStartupFailure(startup, LogStageEntry, startupCtx.Err(), err)
			return ErrStartup
		}
	}
	server := &http.Server{
		Handler:           router,
		ReadHeaderTimeout: limits.read,
		ReadTimeout:       limits.read,
		WriteTimeout:      limits.write,
		IdleTimeout:       0,
		ErrorLog:          log.New(io.Discard, "", 0),
		BaseContext: func(net.Listener) context.Context {
			return workCtx
		},
	}
	var metricsServer runtimeServer
	runtimeServer := deps.newServer(server)
	if runtimeServer == nil {
		return ErrRuntime
	}
	if metricsRuntime != nil {
		metricsHTTPServer := &http.Server{
			Handler:           metricsRuntime.Handler,
			ReadHeaderTimeout: metricsReadHeaderTimeout,
			ReadTimeout:       metricsReadTimeout,
			WriteTimeout:      metricsWriteTimeout,
			IdleTimeout:       metricsIdleTimeout,
			ErrorLog:          log.New(io.Discard, "", 0),
			BaseContext: func(net.Listener) context.Context {
				return workCtx
			},
		}
		metricsServer = deps.newServer(metricsHTTPServer)
		if metricsServer == nil {
			return ErrRuntime
		}
	}
	if err := logger.log(startupCtx, LogRecord{
		Level:  LogLevelInfo,
		Event:  LogEventDependency,
		Stage:  LogStagePersistence,
		Reason: LogReasonDependency,
	}); err != nil {
		return ErrRuntime
	}
	if startupCtx.Err() != nil {
		logger.logStartupFailure(startup, LogStagePersistence, startupCtx.Err(), nil)
		return ErrStartup
	}
	startupComplete = true

	// Every fallible startup step has completed. Start both background delivery
	// loops now; they must never be started earlier, and their completion is
	// observed by the bounded shutdown path below. The helper re-checks each
	// loop's lifecycle context at this boundary because it can be canceled after
	// the last startup check and before this point. The two loops start next to
	// each other but run and stop independently.
	workerDone := startNotificationWorker(workerCtx, notificationWorker)
	refundWorkerDone := startNotificationWorker(refundWorkerCtx, refundNotificationWorker)

	serveDone := make(chan struct{})
	var serveErr error
	go func() {
		serveErr = runtimeServer.Serve(listener)
		close(serveDone)
	}()

	var metricsServeDone chan struct{}
	var metricsServeErr error
	if metricsServer != nil {
		metricsServeDone = make(chan struct{})
		go func() {
			metricsServeErr = metricsServer.Serve(metricsListener)
			close(metricsServeDone)
		}()
	}

	var runtimeErr error
	if metricsServeDone != nil {
		select {
		case <-ctx.Done():
		case <-serveDone:
			runtimeErr = ErrRuntime
		case <-metricsServeDone:
			runtimeErr = ErrRuntime
		}
	} else {
		select {
		case <-ctx.Done():
		case <-serveDone:
			runtimeErr = ErrRuntime
		}
	}

	shutdownErr := shutdownRuntime(runtimeServer, metricsServer, gate, testMode, db, listener, metricsListener, cancelWork, cancelWorker, cancelRefundWorker, serveDone, metricsServeDone, workerDone, refundWorkerDone, limits)

	// Read Serve results only after their completion channels close, then
	// record an underlying failure even when shutdown itself also failed, so
	// the operator can see what triggered the exit.
	businessFailure := stoppedServerFailure(serveDone, func() error { return serveErr })
	var metricsFailure error
	if metricsServeDone != nil {
		metricsFailure = stoppedServerFailure(metricsServeDone, func() error { return metricsServeErr })
	}
	if businessFailure != nil {
		logger.logServeFailure(businessFailure)
	} else if metricsFailure != nil {
		logger.logServeFailure(metricsFailure)
	}

	if shutdownErr != nil {
		return shutdownErr
	}
	if !serveDoneClosed(serveDone) {
		return ErrShutdown
	}
	if metricsServeDone != nil && !serveDoneClosed(metricsServeDone) {
		return ErrShutdown
	}
	if businessFailure != nil || metricsFailure != nil {
		return ErrRuntime
	}
	if runtimeErr != nil {
		return runtimeErr
	}
	return nil
}

// startNotificationWorker starts the delivery loop only when its lifecycle
// context is still live, and returns nil when no worker was started. The
// context must be derived from the Run lifecycle context by the caller. A
// cancellation that races this check therefore reaches the worker through that
// derived context; the inner check also avoids entering Run in the goroutine
// after an already-visible cancellation.
func startNotificationWorker(ctx context.Context, worker notificationRunner) <-chan struct{} {
	if worker == nil || ctx == nil || ctx.Err() != nil {
		return nil
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		if ctx.Err() != nil {
			return
		}
		worker.Run(ctx)
	}()
	return done
}

// stoppedServerFailure returns the unexpected Serve error of a finished
// server, or nil when it is still running or stopped normally. The error is
// read only after the completion channel is closed, which orders the read after
// the serving goroutine's write; read must not be called otherwise.
func stoppedServerFailure(done <-chan struct{}, read func() error) error {
	if !serveDoneClosed(done) {
		return nil
	}
	err := read()
	if err == nil || errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

func serveDoneClosed(done <-chan struct{}) bool {
	select {
	case <-done:
		return true
	default:
		return false
	}
}

func validRuntimeLimits(limits runtimeLimits) bool {
	return limits.startup > 0 &&
		limits.probe > 0 &&
		limits.read > 0 &&
		limits.write > 0 &&
		limits.shutdown > 0 &&
		limits.closeReserve >= 0 &&
		limits.closeReserve < limits.shutdown &&
		limits.retry > 0
}

func validRuntimeHTTPAddr(address string) bool {
	host, port, err := net.SplitHostPort(address)
	if err != nil || host == "" || port == "" {
		return false
	}
	_, err = strconv.ParseUint(port, 10, 16)
	return err == nil
}

func shutdownRuntime(server runtimeServer, metricsServer runtimeServer, gate *readyGate, testMode *TestMode, db runtimeDatabase, listener net.Listener, metricsListener net.Listener, cancelWork context.CancelFunc, cancelWorker context.CancelFunc, cancelRefundWorker context.CancelFunc, serveDone <-chan struct{}, metricsServeDone <-chan struct{}, workerDone <-chan struct{}, refundWorkerDone <-chan struct{}, limits runtimeLimits) error {
	gate.close()
	if cancelWorker != nil {
		cancelWorker()
	}
	if cancelRefundWorker != nil {
		cancelRefundWorker()
	}
	exitDeadline := time.Now().Add(limits.shutdown)
	exitCtx, cancelExit := context.WithDeadline(context.Background(), exitDeadline)
	defer cancelExit()

	// Both worker stops are attempted on every return path under the same
	// bounded exit deadline. Neither wait can delay cancellation of the other
	// because both loops were canceled above. The normal path also checks the
	// result explicitly before sealing the observer or closing the pool; this
	// deferred attempt keeps the bounded wait on early shutdown failures without
	// ever closing resources underneath a running loop.
	waitWorkers := func() bool {
		return waitNotificationWorkers(exitCtx, workerDone, refundWorkerDone)
	}
	defer func() {
		_ = waitWorkers()
	}()

	shutdownCtx, cancelShutdown := context.WithDeadline(context.Background(), exitDeadline.Add(-limits.closeReserve))
	metricsGrace := limits.shutdown / 4
	if metricsGrace > metricsShutdownGrace {
		metricsGrace = metricsShutdownGrace
	}
	if metricsGrace <= 0 {
		metricsGrace = time.Millisecond
	}
	metricsCtx, cancelMetrics := context.WithTimeout(context.Background(), metricsGrace)
	if metricsServer != nil {
		if err := metricsServer.Shutdown(metricsCtx); err != nil {
			_ = metricsServer.Close()
		}
	}
	if metricsListener != nil {
		_ = metricsListener.Close()
	}
	cancelMetrics()

	shutdownErr := server.Shutdown(shutdownCtx)
	cancelShutdown()

	forceCloseFailed := false
	if shutdownErr != nil {
		cancelWork()
		if err := server.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
			forceCloseFailed = true
		}
	}
	listenerCloseFailed := false
	if listener != nil {
		if err := listener.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
			listenerCloseFailed = true
		}
	}
	if forceCloseFailed || !gate.wait(exitCtx) || !waitServeDone(serveDone, exitCtx) {
		return ErrShutdown
	}
	metricsStopped := true
	if metricsServeDone != nil && !waitServeDone(metricsServeDone, exitCtx) {
		metricsStopped = false
		if metricsServer != nil {
			_ = metricsServer.Close()
		}
	}
	// All admitted readyz and business users have finished. It is now safe to
	// cancel the shared work context before sealing the observer and closing the
	// database; this must not happen before the normal gate drain.
	cancelWork()
	// The workers were canceled when shutdown began. Do not seal the observer or
	// close the pool until both background loops have stopped, or one could
	// still use the shared database after cleanup.
	if !waitWorkers() {
		return ErrShutdown
	}
	testModeFailed := false
	if testMode != nil {
		if _, err := testMode.Seal(exitCtx); err != nil {
			testModeFailed = true
			_ = testMode.Close()
		} else if err := testMode.Close(); err != nil {
			testModeFailed = true
		}
	}
	if !closeRuntimeDatabaseUntil(db, exitCtx) {
		return ErrShutdown
	}
	if shutdownErr != nil || listenerCloseFailed || testModeFailed || !metricsStopped {
		return ErrShutdown
	}
	return nil
}

func waitServeDone(serveDone <-chan struct{}, ctx context.Context) bool {
	select {
	case <-serveDone:
		return true
	case <-ctx.Done():
		select {
		case <-serveDone:
			return true
		default:
			return false
		}
	}
}

// waitNotificationWorkers waits for both background delivery loops under one
// shared bounded context. It observes each loop independently, so a blocked
// payment loop cannot consume the deadline before the refund loop is observed
// (and vice versa). A nil channel means that loop was not started.
func waitNotificationWorkers(ctx context.Context, first, second <-chan struct{}) bool {
	firstPending := first != nil
	secondPending := second != nil
	for firstPending || secondPending {
		select {
		case <-ctx.Done():
			if firstPending && !serveDoneClosed(first) {
				return false
			}
			if secondPending && !serveDoneClosed(second) {
				return false
			}
			return true
		case <-first:
			firstPending = false
			first = nil
		case <-second:
			secondPending = false
			second = nil
		}
	}
	return true
}

func closeRuntimeDatabaseStartup(db runtimeDatabase, startupCtx context.Context, limits runtimeLimits) bool {
	wait := 2 * time.Second
	if deadline, ok := startupCtx.Deadline(); ok {
		if remaining := time.Until(deadline); remaining < wait {
			wait = remaining
		}
	}
	done := make(chan struct{})
	go func() {
		db.Close()
		close(done)
	}()
	if wait <= 0 {
		return false
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-done:
		return true
	case <-timer.C:
		select {
		case <-done:
			return true
		default:
			return false
		}
	}
}

func closeRuntimeDatabaseUntil(db runtimeDatabase, ctx context.Context) bool {
	done := make(chan struct{})
	go func() {
		db.Close()
		close(done)
	}()
	select {
	case <-done:
		return true
	case <-ctx.Done():
		select {
		case <-done:
			return true
		default:
			return false
		}
	}
}

type runtimeLogger struct {
	logger  *Logger
	mu      sync.Mutex
	blocked bool
}

func newRuntimeLogger(writer io.Writer) *runtimeLogger {
	return &runtimeLogger{logger: NewLogger(writer)}
}

func (logger *runtimeLogger) log(ctx context.Context, record LogRecord) error {
	logger.mu.Lock()
	if logger.blocked {
		logger.mu.Unlock()
		return ErrRuntime
	}
	logger.mu.Unlock()

	done := make(chan error, 1)
	go func() {
		done <- logger.logger.Log(record)
	}()
	select {
	case err := <-done:
		if err != nil {
			logger.mu.Lock()
			logger.blocked = true
			logger.mu.Unlock()
			return ErrRuntime
		}
		return nil
	case <-ctx.Done():
		logger.mu.Lock()
		logger.blocked = true
		logger.mu.Unlock()
		return ErrRuntime
	}
}

// logStartupFailure writes at most one best-effort startup failure event inside
// the reserve carved from the original startup deadline. It uses a fresh
// context that does not inherit external cancellation; the deadline is
// min(original startup deadline, now+reserve). If the original deadline has
// already passed, no new window is opened. The event carries only whitelisted
// categories; Err is classified by Logger and never serialized. A blocked or
// failed write latches runtimeLogger.blocked, so no second write is attempted.
func (logger *runtimeLogger) logStartupFailure(budget startupBudget, stage LogStage, ctxErr, failure error) {
	if logger == nil || budget.reserve <= 0 {
		return
	}
	now := time.Now()
	if !now.Before(budget.deadline) {
		return
	}
	diagnosticDeadline := now.Add(budget.reserve)
	if budget.deadline.Before(diagnosticDeadline) {
		diagnosticDeadline = budget.deadline
	}
	diagnosticCtx, cancel := context.WithDeadline(context.Background(), diagnosticDeadline)
	defer cancel()

	classified := failure
	if ctxErr != nil {
		classified = ctxErr
	}
	_ = logger.log(diagnosticCtx, LogRecord{
		Level:  LogLevelError,
		Event:  LogEventDependency,
		Stage:  stage,
		Reason: startupFailureReason(ctxErr),
		Err:    classified,
	})
}

// logServeFailure writes one best-effort shutdown-scoped event for an
// unexpected Serve result so the operator sees a cause instead of only the
// fixed runtime exit code. The event carries only whitelisted categories;
// Err is classified by Logger and never serialized. A missing or timed-out
// writer is ignored because the process is already terminating.
func (logger *runtimeLogger) logServeFailure(failure error) {
	if logger == nil || failure == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), serveFailureLogTimeout)
	defer cancel()
	_ = logger.log(ctx, LogRecord{
		Level:  LogLevelError,
		Event:  LogEventShutdown,
		Stage:  LogStageShutdown,
		Reason: LogReasonInternal,
		Err:    failure,
	})
}

func startupFailureReason(ctxErr error) LogReason {
	switch {
	case errors.Is(ctxErr, context.Canceled):
		return LogReasonCanceled
	case errors.Is(ctxErr, context.DeadlineExceeded):
		return LogReasonTimeout
	default:
		return LogReasonDependency
	}
}

type readyGate struct {
	mu     sync.Mutex
	closed bool
	active int
	zero   chan struct{}
}

func newReadyGate() *readyGate {
	return &readyGate{}
}

func (gate *readyGate) begin() (func(), bool) {
	gate.mu.Lock()
	if gate.closed {
		gate.mu.Unlock()
		return nil, false
	}
	gate.active++
	gate.mu.Unlock()
	return func() {
		gate.mu.Lock()
		gate.active--
		if gate.active == 0 && gate.zero != nil {
			close(gate.zero)
			gate.zero = nil
		}
		gate.mu.Unlock()
	}, true
}

func (gate *readyGate) close() {
	gate.mu.Lock()
	gate.closed = true
	gate.mu.Unlock()
}

func (gate *readyGate) wait(ctx context.Context) bool {
	gate.mu.Lock()
	if gate.active == 0 {
		gate.mu.Unlock()
		return true
	}
	if gate.zero == nil {
		gate.zero = make(chan struct{})
	}
	zero := gate.zero
	gate.mu.Unlock()
	select {
	case <-zero:
		return true
	case <-ctx.Done():
		gate.mu.Lock()
		active := gate.active
		gate.mu.Unlock()
		return active == 0
	}
}

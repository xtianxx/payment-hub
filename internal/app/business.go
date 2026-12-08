package app

import (
	"context"
	"errors"
	"reflect"

	"github.com/jackc/pgx/v5/pgxpool"

	"payment-hub/internal/httpapi"
	"payment-hub/internal/metrics"
	"payment-hub/internal/mock"
	"payment-hub/internal/notification"
	"payment-hub/internal/payment"
	"payment-hub/internal/postgres"
	"payment-hub/internal/refund"
	"payment-hub/internal/testcontrol"
)

// notificationRunner is the app-private lifecycle port for the background
// delivery loop. Run must return after ctx is canceled; the application only
// starts it after every fallible startup step has completed and waits for it
// before sealing the test observer or closing the shared pool.
type notificationRunner interface {
	Run(context.Context)
}

// businessPoolProvider is the private seam used by the production business
// factory to reuse the single runtime pool. Only the production database
// wrapper implements it; old test fakes are not forced to grow this method.
type businessPoolProvider interface {
	BusinessPool() *pgxpool.Pool
}

// poolStatsProvider exposes the same production pool's current statistics to
// the metrics collector. Returning the snapshot function, not a single
// snapshot, keeps every scrape fresh. Only the production database wrapper
// implements it, so the metrics path cannot open a second pool.
type poolStatsProvider interface {
	BusinessPoolStats() metrics.PoolStats
}

// databaseMetricsProvider exposes the tracer-owned histograms for the same
// runtime pool. Only the production database wrapper implements it; test
// fakes and metrics-disabled runtimes leave business instrumentation nil.
type databaseMetricsProvider interface {
	DatabaseMetrics() *metrics.DBMetrics
}

// businessPool resolves the production pool from the already-open runtime
// database. A missing provider, a nil provider result, or a nil database is a
// startup failure and must never fall back to a readyz-only runtime.
func businessPool(db runtimeDatabase) (*pgxpool.Pool, error) {
	if db == nil {
		return nil, ErrStartup
	}
	provider, ok := db.(businessPoolProvider)
	if !ok || provider == nil {
		return nil, ErrStartup
	}
	pool := provider.BusinessPool()
	if pool == nil {
		return nil, ErrStartup
	}
	return pool, nil
}

// validBusinessPort rejects nil and typed-nil interface values before the
// runtime mounts business routes. A typed-nil port would otherwise pass a plain
// interface nil check and panic or silently fail inside a handler.
func validBusinessPort(port any) bool {
	if port == nil {
		return false
	}
	value := reflect.ValueOf(port)
	switch value.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Ptr, reflect.Slice:
		return !value.IsNil()
	default:
		return true
	}
}

// productionNewBusiness constructs the real business graph on the one runtime
// pool. The store, Mock channel, submitter, and query service all share the
// application work context so shutdown can drain them before sealing the
// observer and closing the pool. When test mode is disabled, the nil TestMode
// receiver returns nil hooks, which the store and channel normalize safely.
// This disabled path never touches notification configuration and keeps the
// existing runtime behavior unchanged.
func productionNewBusiness(ctx context.Context, db runtimeDatabase, testMode *TestMode) (httpapi.PaymentSubmitter, httpapi.PaymentQuerier, error) {
	submitter, query, _, err := productionBusiness(ctx, db, testMode, notificationConfig{})
	return submitter, query, err
}

// productionNewNotificationBusiness builds the same single-pool business graph
// and additionally enables notification persistence and the background worker
// for the validated per-client destinations. The worker is returned, not
// started, so runWith can start it only after every fallible startup step has
// completed. The store used by the payment ports and the notification
// repository is the same object.
func productionNewNotificationBusiness(ctx context.Context, db runtimeDatabase, testMode *TestMode, destinations notificationConfig) (httpapi.PaymentSubmitter, httpapi.PaymentQuerier, notificationRunner, error) {
	if !destinations.Enabled() {
		return nil, nil, nil, ErrStartup
	}
	return productionBusiness(ctx, db, testMode, destinations)
}

func productionBusiness(ctx context.Context, db runtimeDatabase, testMode *TestMode, destinations notificationConfig) (httpapi.PaymentSubmitter, httpapi.PaymentQuerier, notificationRunner, error) {
	if ctx == nil || ctx.Err() != nil {
		return nil, nil, nil, ErrStartup
	}
	pool, err := businessPool(db)
	if err != nil {
		return nil, nil, nil, err
	}
	var dbMetrics *metrics.DBMetrics
	if provider, ok := db.(databaseMetricsProvider); ok && provider != nil {
		dbMetrics = provider.DatabaseMetrics()
	}
	store := postgres.NewStoreWithMetrics(pool, testMode.PostgresHooks(), dbMetrics)
	if destinations.Enabled() {
		store = store.WithNotificationsEnabled(destinations.EnabledForClient)
		if store == nil {
			return nil, nil, nil, ErrStartup
		}
	}
	channel := mock.NewChannelWithMetrics(pool, testMode.MockHooks(), dbMetrics)
	submitter := payment.NewSubmitter(store, store, store, channel, ctx)
	query := payment.NewQueryService(store, store, channel, ctx)

	var worker notificationRunner
	if destinations.Enabled() {
		worker = notification.NewWorker(store, destinations.Lookup)
		if !validBusinessPort(worker) {
			return nil, nil, nil, ErrStartup
		}
	}
	return submitter, query, worker, nil
}

// gatedPaymentService is the app-private narrow port wrapper that admits every
// business call through the existing readiness gate. The HTTP layer receives
// only the httpapi port interfaces and never sees this wrapper or the gate.
// The gate is held for the complete service call, including the service's own
// bounded finish window, so shutdown cannot seal the observer or close the
// database while a business request is still finishing.
type gatedPaymentService struct {
	gate   *readyGate
	submit httpapi.PaymentSubmitter
	query  httpapi.PaymentQuerier
}

func newGatedPaymentService(gate *readyGate, submit httpapi.PaymentSubmitter, query httpapi.PaymentQuerier) (*gatedPaymentService, error) {
	if gate == nil || !validBusinessPort(submit) || !validBusinessPort(query) {
		return nil, ErrStartup
	}
	return &gatedPaymentService{gate: gate, submit: submit, query: query}, nil
}

func (service *gatedPaymentService) Submit(ctx context.Context, requestID payment.RequestID, input payment.RegisterOrderInput) (payment.SubmitResult, error) {
	if service == nil || service.gate == nil || !validBusinessPort(service.submit) {
		return payment.SubmitResult{}, payment.ErrUnavailable
	}
	done, admitted := service.gate.begin()
	if !admitted {
		return payment.SubmitResult{}, payment.ErrUnavailable
	}
	defer done()
	return service.submit.Submit(ctx, requestID, input)
}

func (service *gatedPaymentService) Query(ctx context.Context, requestID payment.RequestID, input payment.QueryInput) (payment.QueryResult, error) {
	if service == nil || service.gate == nil || !validBusinessPort(service.query) {
		return payment.QueryResult{}, payment.ErrUnavailable
	}
	done, admitted := service.gate.begin()
	if !admitted {
		return payment.QueryResult{}, payment.ErrUnavailable
	}
	defer done()
	return service.query.Query(ctx, requestID, input)
}

type refundBusinessPort interface {
	Submit(context.Context, payment.RequestID, refund.SubmitInput) (refund.SubmitResult, error)
	Query(context.Context, payment.RequestID, refund.QueryInput) (refund.QueryResult, error)
}

// refundFailureSink receives only the fixed refund-failure log record. The
// production sink is bounded and best effort; a nil sink is a no-op.
type refundFailureSink interface {
	LogRefundFailure(RefundLogRecord)
}

type gatedRefundService struct {
	gate       *readyGate
	service    refundBusinessPort
	failureLog refundFailureSink
}

func productionNewRefundBusiness(ctx context.Context, db runtimeDatabase, testMode *TestMode) (refundBusinessPort, error) {
	service, _, err := productionRefundBusiness(ctx, db, testMode, refundNotificationConfig{})
	return service, err
}

// productionNewRefundNotificationBusiness builds the same refund service and
// additionally returns the independent refund delivery loop. The refund store
// used for confirmation and the one used by the worker are the same
// test-mode-hooked store with only its notification eligibility predicate
// bound, so a refund is persisted for delivery exactly when confirmation
// succeeds and the client is configured. The worker is returned, not started,
// so runWith can start it only after every fallible startup step has completed.
func productionNewRefundNotificationBusiness(ctx context.Context, db runtimeDatabase, testMode *TestMode, destinations refundNotificationConfig) (refundBusinessPort, notificationRunner, error) {
	if !destinations.Enabled() {
		return nil, nil, ErrStartup
	}
	return productionRefundBusiness(ctx, db, testMode, destinations)
}

func productionRefundBusiness(ctx context.Context, db runtimeDatabase, testMode *TestMode, destinations refundNotificationConfig) (refundBusinessPort, notificationRunner, error) {
	if ctx == nil || ctx.Err() != nil {
		return nil, nil, ErrStartup
	}
	pool, err := businessPool(db)
	if err != nil {
		return nil, nil, err
	}
	store := postgres.NewRefundStore(pool)
	var channel refund.Mock = mock.NewRefundChannel(pool, nil)
	if testMode.refundControlEnabled() {
		store = store.WithHooks(postgres.RefundHooks{
			BeforeRegistrationCommit: testMode.refundStage(testcontrol.PointRefundRegistering),
			AfterRegistrationCommit:  testMode.refundStage(testcontrol.PointRefundRegistered),
			BeforeConfirmationCommit: testMode.refundStage(testcontrol.PointRefundConfirming),
			AfterConfirmationCommit:  testMode.refundStage(testcontrol.PointRefundConfirmed),
		})
		base := mock.NewRefundChannel(pool, chooseTestModeRefundResult).
			WithCommitHooks(testMode.refundStage(testcontrol.PointRefundMockSaving),
				testMode.refundStage(testcontrol.PointRefundMockCommitted))
		channel = &testModeRefundMock{base: base, control: testMode}
	}
	var worker notificationRunner
	if destinations.Enabled() {
		store = store.WithNotificationsEnabled(destinations.EnabledForClient)
		if store == nil {
			return nil, nil, ErrStartup
		}
		worker = notification.NewRefundWorker(store, destinations.Lookup)
		if !validBusinessPort(worker) {
			return nil, nil, ErrStartup
		}
	}
	service := refund.NewService(store, channel, ctx)
	if testMode.refundControlEnabled() {
		service = service.WithVerificationProbe(testMode.observeRefundVerificationProbe)
	}
	return service, worker, nil
}

func (s *gatedRefundService) Submit(ctx context.Context, requestID payment.RequestID, input refund.SubmitInput) (refund.SubmitResult, error) {
	done, admitted := s.gate.begin()
	if !admitted {
		s.recordRefundError(LogStageRefundRegistration, requestID, refund.ErrUnavailable)
		return refund.SubmitResult{}, refund.ErrUnavailable
	}
	defer done()
	result, err := s.service.Submit(ctx, requestID, input)
	s.recordRefundSubmitFailure(requestID, result, err)
	return result, err
}

func (s *gatedRefundService) Query(ctx context.Context, requestID payment.RequestID, input refund.QueryInput) (refund.QueryResult, error) {
	done, admitted := s.gate.begin()
	if !admitted {
		s.recordRefundError(LogStageRefundQuery, requestID, refund.ErrUnavailable)
		return refund.QueryResult{}, refund.ErrUnavailable
	}
	defer done()
	result, err := s.service.Query(ctx, requestID, input)
	s.recordRefundQueryFailure(requestID, result, err)
	return result, err
}

func (s *gatedRefundService) recordRefundSubmitFailure(requestID payment.RequestID, result refund.SubmitResult, err error) {
	if err != nil {
		s.recordRefundError(LogStageRefundRegistration, requestID, err)
		return
	}
	s.recordRefundIssues(requestID, result.Order, result.Issues)
}

func (s *gatedRefundService) recordRefundQueryFailure(requestID payment.RequestID, result refund.QueryResult, err error) {
	if err != nil {
		s.recordRefundError(LogStageRefundQuery, requestID, err)
		return
	}
	s.recordRefundIssues(requestID, &result.Order, result.Issues)
}

func (s *gatedRefundService) recordRefundIssues(requestID payment.RequestID, order *refund.RefundOrder, issues []refund.Issue) {
	if len(issues) == 0 {
		return
	}
	var refundID refund.RefundOrderID
	if order != nil {
		refundID = order.ID
	}
	for _, issue := range issues {
		stage, ok := refundIssueLogStage(issue)
		if !ok {
			continue
		}
		s.recordRefundFailure(RefundLogRecord{
			Level:     LogLevelError,
			Event:     LogEventRequest,
			Stage:     stage,
			RequestID: requestID,
			RefundID:  refundID,
			Issue:     issue,
		})
	}
}

func (s *gatedRefundService) recordRefundError(stage LogStage, requestID payment.RequestID, err error) {
	reason, ok := refundFailureLogReason(err)
	if !ok {
		return
	}
	s.recordRefundFailure(RefundLogRecord{
		Level:     LogLevelError,
		Event:     LogEventRequest,
		Stage:     stage,
		RequestID: requestID,
		Reason:    reason,
	})
}

func (s *gatedRefundService) recordRefundFailure(record RefundLogRecord) {
	if s == nil || s.failureLog == nil {
		return
	}
	s.failureLog.LogRefundFailure(record)
}

func refundIssueLogStage(issue refund.Issue) (LogStage, bool) {
	switch issue {
	case refund.IssueRegistrationIndeterminate:
		return LogStageRefundRegistration, true
	case refund.IssueMockUnavailable, refund.IssueMockResultInvalid:
		return LogStageRefundMock, true
	case refund.IssueConfirmationUnavailable:
		return LogStageRefundConfirmation, true
	default:
		return "", false
	}
}

func refundFailureLogReason(err error) (LogReason, bool) {
	switch {
	case err == nil:
		return "", false
	case errors.Is(err, refund.ErrNotFound):
		// Reliable 404 business rejection: the response already carries the
		// contract error, so do not emit a refund-failure log.
		return "", false
	case errors.Is(err, context.DeadlineExceeded):
		return LogReasonTimeout, true
	case errors.Is(err, context.Canceled):
		return LogReasonCanceled, true
	case errors.Is(err, refund.ErrInvalidInput):
		return LogReasonInvalidInput, true
	case errors.Is(err, refund.ErrUnavailable),
		errors.Is(err, refund.ErrConfirmationIndeterminate):
		return LogReasonDependency, true
	default:
		return LogReasonInternal, true
	}
}

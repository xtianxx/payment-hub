package app

// Refund failure logging contract (T035).
//
// A refund failure log may carry only the request ID, the known Hub refund
// UUID, a closed refund stage, and a closed reason/issue classification. It
// must not carry the client, original payment, client order number, credentials,
// DSN, or raw request/response/error content. These tests also pin the gated
// service's issue/error mapping, the bounded best-effort sink, and the existing
// payment log shape so adding refund support cannot widen it.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"runtime"
	"sync"
	"testing"
	"time"

	"payment-hub/internal/payment"
	"payment-hub/internal/refund"
)

const (
	refundLogTestRefundID = "1b2c3d4e-5f60-4a7b-8c9d-0e1f2a3b4c5d"
	// A valid UUID shape with a non-v4 version, used to prove that only the
	// canonical Hub refund UUID form is accepted.
	refundLogTestV1RefundID = "1b2c3d4e-5f60-1a7b-8c9d-0e1f2a3b4c5d"
)

func refundLogTestRecord() RefundLogRecord {
	return RefundLogRecord{
		Level:     LogLevelError,
		Event:     LogEventRequest,
		Stage:     LogStageRefundMock,
		RequestID: payment.RequestID(logTestRequestID),
		RefundID:  refund.RefundOrderID(refundLogTestRefundID),
		Reason:    LogReasonDependency,
		Issue:     refund.IssueMockUnavailable,
	}
}

func refundLogTestAllowedField(name string) bool {
	switch name {
	case "time", "level", "event", "stage",
		"request_id", "refund_id", "reason", "refund_issue":
		return true
	default:
		return false
	}
}

func refundLogTestAssertAllowedFields(t *testing.T, caseName string, object map[string]json.RawMessage) {
	t.Helper()

	for name := range object {
		if !refundLogTestAllowedField(name) {
			// Do not print the name: an implementation bug could have put
			// attacker-controlled text in a key.
			t.Errorf("case %q: refund log object contains a field outside the refund whitelist", caseName)
		}
	}
}

func refundLogTestAssertNoPaymentAssociations(t *testing.T, caseName string, object map[string]json.RawMessage) {
	t.Helper()

	for _, field := range []string{
		"client_id", "business_order_no", "payment_order_id",
		"result_before", "result_after", "error_kind",
	} {
		logTestWantAbsent(t, caseName, object, field)
	}
}

func TestRefundLogFailureWritesOnlyRefundWhitelist(t *testing.T) {
	const caseName = "refund failure"

	var buffer bytes.Buffer
	logger := NewLogger(&buffer)

	if err := logger.LogRefundFailure(refundLogTestRecord()); err != nil {
		t.Fatalf("case %q: LogRefundFailure returned an unexpected error", caseName)
	}

	data := buffer.Bytes()
	object := logTestOneObject(t, caseName, data)

	refundLogTestAssertAllowedFields(t, caseName, object)
	refundLogTestAssertNoPaymentAssociations(t, caseName, object)
	logTestAssertUTCTime(t, caseName, object)
	logTestWantString(t, caseName, object, "level", string(LogLevelError))
	logTestWantString(t, caseName, object, "event", string(LogEventRequest))
	logTestWantString(t, caseName, object, "stage", string(LogStageRefundMock))
	logTestWantString(t, caseName, object, "request_id", logTestRequestID)
	logTestWantString(t, caseName, object, "refund_id", refundLogTestRefundID)
	logTestWantString(t, caseName, object, "reason", string(LogReasonDependency))
	logTestWantString(t, caseName, object, "refund_issue", string(refund.IssueMockUnavailable))
	logTestAssertNoLeak(t, caseName, data, logTestSensitiveMarkers())
}

func TestRefundLogFailureOmitsInvalidIdentifiers(t *testing.T) {
	testCases := []struct {
		name   string
		mutate func(*RefundLogRecord)
		field  string
	}{
		{
			name:   "invalid request id",
			mutate: func(record *RefundLogRecord) { record.RequestID = payment.RequestID("not-a-uuid-" + logTestSecret) },
			field:  "request_id",
		},
		{
			name:   "invalid refund id",
			mutate: func(record *RefundLogRecord) { record.RefundID = refund.RefundOrderID("not-a-uuid-" + logTestSecret) },
			field:  "refund_id",
		},
		{
			name:   "non v4 refund id",
			mutate: func(record *RefundLogRecord) { record.RefundID = refund.RefundOrderID(refundLogTestV1RefundID) },
			field:  "refund_id",
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			var buffer bytes.Buffer
			logger := NewLogger(&buffer)

			record := refundLogTestRecord()
			testCase.mutate(&record)

			if err := logger.LogRefundFailure(record); err != nil {
				t.Fatalf("case %q: LogRefundFailure returned an unexpected error", testCase.name)
			}

			data := buffer.Bytes()
			object := logTestOneObject(t, testCase.name, data)

			refundLogTestAssertAllowedFields(t, testCase.name, object)
			refundLogTestAssertNoPaymentAssociations(t, testCase.name, object)
			logTestAssertUTCTime(t, testCase.name, object)
			logTestWantAbsent(t, testCase.name, object, testCase.field)
			logTestAssertNoLeak(t, testCase.name, data, logTestSensitiveMarkers())
		})
	}
}

func TestRefundLogFailureRejectsInjectedCanaries(t *testing.T) {
	const caseName = "injected canaries"

	var buffer bytes.Buffer
	logger := NewLogger(&buffer)

	record := RefundLogRecord{
		Level:     LogLevel("level " + logTestSecret),
		Event:     LogEvent("event " + logTestAuthorization),
		Stage:     LogStage("stage " + logTestDatabaseURL),
		RequestID: payment.RequestID("request " + logTestSecret),
		RefundID:  refund.RefundOrderID("refund " + logTestSQL),
		Reason:    LogReason("reason " + logTestPayload),
		Issue:     refund.Issue("issue " + logTestSecret),
	}

	if err := logger.LogRefundFailure(record); err != nil {
		t.Fatalf("case %q: LogRefundFailure returned an unexpected error", caseName)
	}

	data := buffer.Bytes()
	object := logTestOneObject(t, caseName, data)

	refundLogTestAssertAllowedFields(t, caseName, object)
	refundLogTestAssertNoPaymentAssociations(t, caseName, object)
	logTestAssertUTCTime(t, caseName, object)
	logTestWantString(t, caseName, object, "level", string(LogLevelInfo))
	logTestWantString(t, caseName, object, "event", string(LogEventUnknown))
	logTestWantString(t, caseName, object, "stage", string(LogStageUnknown))
	logTestWantString(t, caseName, object, "reason", string(LogReasonUnknown))
	logTestWantAbsent(t, caseName, object, "request_id")
	logTestWantAbsent(t, caseName, object, "refund_id")
	logTestWantAbsent(t, caseName, object, "refund_issue")
	logTestAssertNoLeak(t, caseName, data, logTestSensitiveMarkers())
}

func TestRefundLogFailureDefaultsAndNilFailClosed(t *testing.T) {
	t.Run("zero record", func(t *testing.T) {
		const caseName = "zero record"

		var buffer bytes.Buffer
		logger := NewLogger(&buffer)

		if err := logger.LogRefundFailure(RefundLogRecord{}); err != nil {
			t.Fatalf("case %q: LogRefundFailure returned an unexpected error", caseName)
		}

		data := buffer.Bytes()
		object := logTestOneObject(t, caseName, data)

		refundLogTestAssertAllowedFields(t, caseName, object)
		refundLogTestAssertNoPaymentAssociations(t, caseName, object)
		logTestAssertUTCTime(t, caseName, object)
		logTestWantString(t, caseName, object, "level", string(LogLevelInfo))
		logTestWantString(t, caseName, object, "event", string(LogEventUnknown))
		logTestWantString(t, caseName, object, "stage", string(LogStageUnknown))
		logTestWantAbsent(t, caseName, object, "request_id")
		logTestWantAbsent(t, caseName, object, "refund_id")
		logTestWantAbsent(t, caseName, object, "reason")
		logTestWantAbsent(t, caseName, object, "refund_issue")
		logTestAssertNoLeak(t, caseName, data, logTestSensitiveMarkers())
	})

	t.Run("nil logger and nil writer", func(t *testing.T) {
		record := refundLogTestRecord()

		var nilLogger *Logger
		if err := nilLogger.LogRefundFailure(record); !errors.Is(err, ErrLogWriteFailed) {
			t.Error("nil logger did not return the controlled write error")
		}
		if err := NewLogger(nil).LogRefundFailure(record); !errors.Is(err, ErrLogWriteFailed) {
			t.Error("nil writer did not return the controlled write error")
		}
	})
}

func TestRefundLogFailureWriterFailureIsControlledAndRedacted(t *testing.T) {
	const caseName = "writer failure"

	writerError := fmt.Errorf(
		"write failed: authorization=%s database_url=%s sql=%s payload=%s",
		logTestAuthorization,
		logTestDatabaseURL,
		logTestSQL,
		logTestPayload,
	)
	logger := NewLogger(logTestErrorWriter{err: writerError})

	record := refundLogTestRecord()
	before := record

	err := logger.LogRefundFailure(record)
	if err == nil {
		t.Fatalf("case %q: LogRefundFailure returned nil error for a failing writer", caseName)
	}
	if !errors.Is(err, ErrLogWriteFailed) {
		t.Errorf("case %q: LogRefundFailure did not return the controlled write error", caseName)
	}
	if err.Error() != ErrLogWriteFailed.Error() {
		t.Errorf("case %q: returned error text is not the controlled sentinel text", caseName)
	}
	logTestAssertNoLeak(t, caseName, []byte(err.Error()), logTestSensitiveMarkers())

	if record != before {
		t.Errorf("case %q: LogRefundFailure changed the refund log record", caseName)
	}
}

type refundLogTestSink struct {
	mu      sync.Mutex
	records []RefundLogRecord
}

func (s *refundLogTestSink) LogRefundFailure(record RefundLogRecord) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.records = append(s.records, record)
}

func (s *refundLogTestSink) snapshot() []RefundLogRecord {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]RefundLogRecord(nil), s.records...)
}

func (s *refundLogTestSink) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.records)
}

type refundLogTestService struct {
	submitResult refund.SubmitResult
	submitErr    error
	queryResult  refund.QueryResult
	queryErr     error
}

func (s *refundLogTestService) Submit(context.Context, payment.RequestID, refund.SubmitInput) (refund.SubmitResult, error) {
	return s.submitResult, s.submitErr
}

func (s *refundLogTestService) Query(context.Context, payment.RequestID, refund.QueryInput) (refund.QueryResult, error) {
	return s.queryResult, s.queryErr
}

func refundLogTestOrder() *refund.RefundOrder {
	return &refund.RefundOrder{ID: refund.RefundOrderID(refundLogTestRefundID)}
}

func refundLogTestGated(service refundBusinessPort, sink refundFailureSink) *gatedRefundService {
	return &gatedRefundService{gate: newReadyGate(), service: service, failureLog: sink}
}

func refundLogTestWaitInt(t *testing.T, channel <-chan int, want int) int {
	t.Helper()

	select {
	case got := <-channel:
		if got != want {
			t.Fatalf("writer event = %d, want %d", got, want)
		}
		return got
	case <-time.After(time.Second):
		t.Fatalf("timed out waiting for writer event %d", want)
		return 0
	}
}

func refundLogTestWaitSlotFree(t *testing.T, sink *boundedRefundFailureLogger) {
	t.Helper()

	deadline := time.Now().Add(time.Second)
	for len(sink.slots) != 0 {
		if time.Now().After(deadline) {
			t.Fatal("bounded refund logger did not release its slot")
		}
		runtime.Gosched()
	}
}

func refundLogTestAssertFailureRecord(t *testing.T, record RefundLogRecord, stage LogStage, issue refund.Issue, reason LogReason) {
	t.Helper()

	if record.Level != LogLevelError || record.Event != LogEventRequest {
		t.Errorf("record level/event = %s/%s, want error/request", record.Level, record.Event)
	}
	if record.Stage != stage {
		t.Errorf("record stage = %s, want %s", record.Stage, stage)
	}
	if record.Issue != issue {
		t.Errorf("record issue = %s, want %s", record.Issue, issue)
	}
	if record.Reason != reason {
		t.Errorf("record reason = %s, want %s", record.Reason, reason)
	}
	if record.RequestID != payment.RequestID(logTestRequestID) {
		t.Errorf("record request id does not match the submitted request")
	}
}

func refundLogTestAssertIssueRecord(t *testing.T, sink *refundLogTestSink, stage LogStage, issue refund.Issue) {
	t.Helper()

	records := sink.snapshot()
	if len(records) != 1 {
		t.Fatalf("got %d failure records, want 1", len(records))
	}
	refundLogTestAssertFailureRecord(t, records[0], stage, issue, "")
	if records[0].RefundID != refund.RefundOrderID(refundLogTestRefundID) {
		t.Error("record refund id does not match the known Hub refund UUID")
	}
}

func TestGatedRefundLogsKnownIssuesByStage(t *testing.T) {
	testCases := []struct {
		issue refund.Issue
		stage LogStage
	}{
		{issue: refund.IssueRegistrationIndeterminate, stage: LogStageRefundRegistration},
		{issue: refund.IssueMockUnavailable, stage: LogStageRefundMock},
		{issue: refund.IssueMockResultInvalid, stage: LogStageRefundMock},
		{issue: refund.IssueConfirmationUnavailable, stage: LogStageRefundConfirmation},
	}

	for _, testCase := range testCases {
		t.Run("submit/"+string(testCase.issue), func(t *testing.T) {
			result := refund.SubmitResult{
				RegistrationDecision: refund.RegistrationDecision{
					Outcome: refund.RegistrationCreated,
					Order:   refundLogTestOrder(),
				},
				Issues: []refund.Issue{testCase.issue},
			}
			sink := &refundLogTestSink{}
			got, err := refundLogTestGated(&refundLogTestService{submitResult: result}, sink).
				Submit(t.Context(), payment.RequestID(logTestRequestID), refund.SubmitInput{})
			if err != nil {
				t.Fatalf("Submit returned an unexpected error: %v", err)
			}
			if !reflect.DeepEqual(got, result) {
				t.Fatal("Submit changed the business result")
			}
			refundLogTestAssertIssueRecord(t, sink, testCase.stage, testCase.issue)
		})

		t.Run("query/"+string(testCase.issue), func(t *testing.T) {
			result := refund.QueryResult{
				Order:  *refundLogTestOrder(),
				Issues: []refund.Issue{testCase.issue},
			}
			sink := &refundLogTestSink{}
			got, err := refundLogTestGated(&refundLogTestService{queryResult: result}, sink).
				Query(t.Context(), payment.RequestID(logTestRequestID), refund.QueryInput{})
			if err != nil {
				t.Fatalf("Query returned an unexpected error: %v", err)
			}
			if !reflect.DeepEqual(got, result) {
				t.Fatal("Query changed the business result")
			}
			refundLogTestAssertIssueRecord(t, sink, testCase.stage, testCase.issue)
		})
	}
}

func TestGatedRefundLogsErrorFallbacks(t *testing.T) {
	testCases := []struct {
		name       string
		err        error
		stage      LogStage
		reason     LogReason
		query      bool
		closedGate bool
	}{
		{name: "submit unavailable", err: refund.ErrUnavailable, stage: LogStageRefundRegistration, reason: LogReasonDependency},
		{name: "query unavailable", err: refund.ErrUnavailable, stage: LogStageRefundQuery, reason: LogReasonDependency, query: true},
		{name: "invalid input", err: refund.ErrInvalidInput, stage: LogStageRefundRegistration, reason: LogReasonInvalidInput},
		{name: "timeout", err: context.DeadlineExceeded, stage: LogStageRefundRegistration, reason: LogReasonTimeout},
		{name: "canceled", err: context.Canceled, stage: LogStageRefundRegistration, reason: LogReasonCanceled},
		{name: "confirmation indeterminate", err: refund.ErrConfirmationIndeterminate, stage: LogStageRefundRegistration, reason: LogReasonDependency},
		{name: "unexpected", err: errors.New("unexpected " + logTestSecret), stage: LogStageRefundRegistration, reason: LogReasonInternal},
		{name: "closed gate", err: refund.ErrUnavailable, stage: LogStageRefundRegistration, reason: LogReasonDependency, closedGate: true},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			service := &refundLogTestService{}
			if !testCase.closedGate {
				if testCase.query {
					service.queryErr = testCase.err
				} else {
					service.submitErr = testCase.err
				}
			}
			gate := newReadyGate()
			if testCase.closedGate {
				gate.close()
			}
			sink := &refundLogTestSink{}
			gated := &gatedRefundService{gate: gate, service: service, failureLog: sink}

			if testCase.query {
				got, err := gated.Query(t.Context(), payment.RequestID(logTestRequestID), refund.QueryInput{})
				if !errors.Is(err, testCase.err) || !reflect.DeepEqual(got, refund.QueryResult{}) {
					t.Fatal("Query changed the service error or zero result")
				}
			} else {
				got, err := gated.Submit(t.Context(), payment.RequestID(logTestRequestID), refund.SubmitInput{})
				if !errors.Is(err, testCase.err) || !reflect.DeepEqual(got, refund.SubmitResult{}) {
					t.Fatal("Submit changed the service error or zero result")
				}
			}

			records := sink.snapshot()
			if len(records) != 1 {
				t.Fatalf("got %d failure records, want 1", len(records))
			}
			refundLogTestAssertFailureRecord(t, records[0], testCase.stage, "", testCase.reason)
			if records[0].RefundID != "" {
				t.Error("unknown refund id must be omitted")
			}
		})
	}
}

func TestGatedRefundSkipsNonFailureOutcomes(t *testing.T) {
	testCases := []struct {
		name    string
		service *refundLogTestService
		submit  bool
	}{
		{
			name:    "submit not found",
			service: &refundLogTestService{submitErr: refund.ErrNotFound},
			submit:  true,
		},
		{
			name:    "query not found",
			service: &refundLogTestService{queryErr: refund.ErrNotFound},
		},
		{
			name: "submit order no conflict",
			service: &refundLogTestService{submitResult: refund.SubmitResult{
				RegistrationDecision: refund.RegistrationDecision{Outcome: refund.RegistrationOrderNoConflict},
			}},
			submit: true,
		},
		{
			name: "submit unknown issue",
			service: &refundLogTestService{submitResult: refund.SubmitResult{
				RegistrationDecision: refund.RegistrationDecision{
					Outcome: refund.RegistrationCreated,
					Order:   refundLogTestOrder(),
				},
				Issues: []refund.Issue{refund.Issue("UNKNOWN_" + logTestSecret)},
			}},
			submit: true,
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			sink := &refundLogTestSink{}
			gated := refundLogTestGated(testCase.service, sink)

			var err error
			if testCase.submit {
				_, err = gated.Submit(t.Context(), payment.RequestID(logTestRequestID), refund.SubmitInput{})
			} else {
				_, err = gated.Query(t.Context(), payment.RequestID(logTestRequestID), refund.QueryInput{})
			}
			if testCase.service.submitErr != nil || testCase.service.queryErr != nil {
				if err == nil {
					t.Fatal("reliable business rejection lost its error")
				}
			} else if err != nil {
				t.Fatalf("business rejection returned an unexpected error: %v", err)
			}
			if got := sink.count(); got != 0 {
				t.Fatalf("reliable business rejection wrote %d failure records, want 0", got)
			}
		})
	}
}

func TestGatedRefundFailureLoggingIsRaceFree(t *testing.T) {
	const goroutines = 32

	service := &refundLogTestService{
		submitResult: refund.SubmitResult{
			RegistrationDecision: refund.RegistrationDecision{
				Outcome: refund.RegistrationCreated,
				Order:   refundLogTestOrder(),
			},
			Issues: []refund.Issue{refund.IssueMockUnavailable},
		},
		queryResult: refund.QueryResult{
			Order:  *refundLogTestOrder(),
			Issues: []refund.Issue{refund.IssueConfirmationUnavailable},
		},
	}
	sink := &refundLogTestSink{}
	gated := refundLogTestGated(service, sink)

	var waitGroup sync.WaitGroup
	for i := 0; i < goroutines; i++ {
		waitGroup.Add(1)
		go func(index int) {
			defer waitGroup.Done()
			if index%2 == 0 {
				_, _ = gated.Submit(context.Background(), payment.RequestID(logTestRequestID), refund.SubmitInput{})
				return
			}
			_, _ = gated.Query(context.Background(), payment.RequestID(logTestRequestID), refund.QueryInput{})
		}(i)
	}
	waitGroup.Wait()

	if got := sink.count(); got != goroutines {
		t.Fatalf("concurrent failures wrote %d records, want %d", got, goroutines)
	}
}

// refundLogTestGatedWriter blocks every Write until the test releases that
// specific call. Channels replace fixed sleeps so the test can prove that a
// logging call returned before the writer was released.
type refundLogTestGatedWriter struct {
	mu       sync.Mutex
	writes   int
	gates    map[int]chan struct{}
	started  chan int
	finished chan int
}

func newRefundLogTestGatedWriter() *refundLogTestGatedWriter {
	return &refundLogTestGatedWriter{
		gates:    make(map[int]chan struct{}),
		started:  make(chan int, 4),
		finished: make(chan int, 4),
	}
}

func (w *refundLogTestGatedWriter) Write(data []byte) (int, error) {
	w.mu.Lock()
	w.writes++
	index := w.writes
	gate := make(chan struct{})
	w.gates[index] = gate
	w.mu.Unlock()

	w.started <- index
	<-gate
	w.finished <- index
	return len(data), nil
}

func (w *refundLogTestGatedWriter) release(index int) {
	w.mu.Lock()
	gate := w.gates[index]
	w.mu.Unlock()
	close(gate)
}

func (w *refundLogTestGatedWriter) writeCount() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.writes
}

func TestRefundFailureLoggingDoesNotWaitOrAccumulate(t *testing.T) {
	writer := newRefundLogTestGatedWriter()
	sink := newBoundedRefundFailureLogger(NewLogger(writer))
	service := &refundLogTestService{submitResult: refund.SubmitResult{
		RegistrationDecision: refund.RegistrationDecision{
			Outcome: refund.RegistrationCreated,
			Order:   refundLogTestOrder(),
		},
		Issues: []refund.Issue{refund.IssueMockUnavailable},
	}}
	gated := refundLogTestGated(service, sink)

	type outcome struct {
		result refund.SubmitResult
		err    error
	}
	returned := make(chan outcome, 1)
	go func() {
		result, err := gated.Submit(context.Background(), payment.RequestID(logTestRequestID), refund.SubmitInput{})
		returned <- outcome{result: result, err: err}
	}()

	select {
	case got := <-returned:
		if got.err != nil {
			t.Fatalf("Submit returned an unexpected error: %v", got.err)
		}
		if !reflect.DeepEqual(got.result, service.submitResult) {
			t.Fatal("Submit changed the business result while logging")
		}
	case <-time.After(time.Second):
		t.Fatal("Submit waited for the blocked refund failure writer")
	}

	first := refundLogTestWaitInt(t, writer.started, 1)

	// The single slot is still held by the blocked first write. A second
	// submit must still return its result and must not start another write.
	got, err := gated.Submit(context.Background(), payment.RequestID(logTestRequestID), refund.SubmitInput{})
	if err != nil || !reflect.DeepEqual(got, service.submitResult) {
		t.Fatal("saturated logging changed the second submit result")
	}
	if writes := writer.writeCount(); writes != 1 {
		t.Fatalf("saturated sink started %d writes, want 1", writes)
	}

	writer.release(first)
	refundLogTestWaitInt(t, writer.finished, first)
	refundLogTestWaitSlotFree(t, sink)

	// Releasing the first write frees the slot for exactly one later attempt.
	if _, err := gated.Submit(context.Background(), payment.RequestID(logTestRequestID), refund.SubmitInput{}); err != nil {
		t.Fatalf("third submit returned an unexpected error: %v", err)
	}
	second := refundLogTestWaitInt(t, writer.started, 2)
	writer.release(second)
	refundLogTestWaitInt(t, writer.finished, second)
	refundLogTestWaitSlotFree(t, sink)
}

type refundLogTestSignalWriter struct {
	mu      sync.Mutex
	buffer  bytes.Buffer
	written chan struct{}
	once    sync.Once
}

func newRefundLogTestSignalWriter() *refundLogTestSignalWriter {
	return &refundLogTestSignalWriter{written: make(chan struct{})}
}

func (w *refundLogTestSignalWriter) Write(data []byte) (int, error) {
	w.mu.Lock()
	_, _ = w.buffer.Write(data)
	w.mu.Unlock()
	w.once.Do(func() { close(w.written) })
	return len(data), nil
}

func (w *refundLogTestSignalWriter) wait(t *testing.T) []byte {
	t.Helper()

	select {
	case <-w.written:
	case <-time.After(time.Second):
		t.Fatal("refund failure writer did not receive the log")
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]byte(nil), w.buffer.Bytes()...)
}

func TestGatedRefundLogsOnlyValidatedIdentifiers(t *testing.T) {
	writer := newRefundLogTestSignalWriter()
	sink := newBoundedRefundFailureLogger(NewLogger(writer))
	result := refund.SubmitResult{
		RegistrationDecision: refund.RegistrationDecision{
			Outcome: refund.RegistrationCreated,
			Order: &refund.RefundOrder{
				ID: refund.RefundOrderID("invalid-refund-" + logTestSecret),
			},
		},
		Issues: []refund.Issue{refund.IssueMockUnavailable},
	}
	service := &refundLogTestService{submitResult: result}
	gated := refundLogTestGated(service, sink)

	got, err := gated.Submit(
		context.Background(),
		payment.RequestID("invalid-request-"+logTestSecret),
		refund.SubmitInput{},
	)
	if err != nil {
		t.Fatalf("Submit returned an unexpected error: %v", err)
	}
	if !reflect.DeepEqual(got, result) {
		t.Fatal("Submit changed the business result while logging invalid identifiers")
	}

	data := writer.wait(t)
	object := logTestOneObject(t, "gated invalid identifiers", data)
	refundLogTestAssertAllowedFields(t, "gated invalid identifiers", object)
	refundLogTestAssertNoPaymentAssociations(t, "gated invalid identifiers", object)
	logTestWantAbsent(t, "gated invalid identifiers", object, "request_id")
	logTestWantAbsent(t, "gated invalid identifiers", object, "refund_id")
	logTestWantString(t, "gated invalid identifiers", object, "stage", string(LogStageRefundMock))
	logTestWantString(t, "gated invalid identifiers", object, "refund_issue", string(refund.IssueMockUnavailable))
	logTestAssertNoLeak(t, "gated invalid identifiers", data, logTestSensitiveMarkers())
}

type refundLogTestFailOnceWriter struct {
	mu         sync.Mutex
	calls      int
	buffer     bytes.Buffer
	firstDone  chan struct{}
	secondDone chan struct{}
}

func newRefundLogTestFailOnceWriter() *refundLogTestFailOnceWriter {
	return &refundLogTestFailOnceWriter{
		firstDone:  make(chan struct{}),
		secondDone: make(chan struct{}),
	}
}

func (w *refundLogTestFailOnceWriter) Write(data []byte) (int, error) {
	w.mu.Lock()
	w.calls++
	call := w.calls
	w.mu.Unlock()

	if call == 1 {
		close(w.firstDone)
		return 0, errors.New("simulated refund log failure " + logTestSecret)
	}

	w.mu.Lock()
	_, _ = w.buffer.Write(data)
	w.mu.Unlock()
	if call == 2 {
		close(w.secondDone)
	}
	return len(data), nil
}

func (w *refundLogTestFailOnceWriter) bytes() []byte {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]byte(nil), w.buffer.Bytes()...)
}

func TestRefundFailureLoggingDoesNotLatchRuntimeLogger(t *testing.T) {
	writer := newRefundLogTestFailOnceWriter()
	logger := NewLogger(writer)
	runtime := &runtimeLogger{logger: logger}
	sink := newBoundedRefundFailureLogger(logger)

	sink.LogRefundFailure(refundLogTestRecord())
	select {
	case <-writer.firstDone:
	case <-time.After(time.Second):
		t.Fatal("refund failure writer did not start")
	}

	runtime.logServeFailure(errors.New("serve failed"))
	select {
	case <-writer.secondDone:
	case <-time.After(time.Second):
		t.Fatal("runtime logger did not write after the refund log failure")
	}

	runtime.mu.Lock()
	blocked := runtime.blocked
	runtime.mu.Unlock()
	if blocked {
		t.Fatal("refund log failure latched runtimeLogger.blocked")
	}

	data := writer.bytes()
	objects := logTestObjects(t, "runtime log after refund failure", data)
	if len(objects) != 1 {
		t.Fatalf("got %d runtime log objects, want 1", len(objects))
	}
	logTestWantString(t, "runtime log after refund failure", objects[0], "event", string(LogEventShutdown))
	logTestAssertNoLeak(t, "runtime log after refund failure", data, logTestSensitiveMarkers())
}

func TestPaymentLoggingKeepsOriginalWhitelistAlongsideRefundLogging(t *testing.T) {
	const caseName = "payment and refund on one logger"

	var buffer bytes.Buffer
	logger := NewLogger(&buffer)

	if err := logger.Log(logTestFullRecord()); err != nil {
		t.Fatalf("case %q: payment Log returned an unexpected error", caseName)
	}
	if err := logger.LogRefundFailure(refundLogTestRecord()); err != nil {
		t.Fatalf("case %q: LogRefundFailure returned an unexpected error", caseName)
	}

	data := buffer.Bytes()
	objects := logTestObjects(t, caseName, data)
	if len(objects) != 2 {
		t.Fatalf("case %q: got %d log objects, want 2", caseName, len(objects))
	}

	paymentObject := objects[0]
	paymentCase := "payment line"
	logTestAssertAllowedFields(t, paymentCase, paymentObject)
	logTestAssertUTCTime(t, paymentCase, paymentObject)
	logTestWantString(t, paymentCase, paymentObject, "stage", string(LogStageResponse))
	logTestWantString(t, paymentCase, paymentObject, "request_id", logTestRequestID)
	logTestWantString(t, paymentCase, paymentObject, "client_id", logTestClientID)
	logTestWantString(t, paymentCase, paymentObject, "payment_order_id", logTestPaymentOrderID)
	logTestWantAbsent(t, paymentCase, paymentObject, "refund_id")
	logTestWantAbsent(t, paymentCase, paymentObject, "refund_issue")

	refundObject := objects[1]
	refundCase := "refund line"
	refundLogTestAssertAllowedFields(t, refundCase, refundObject)
	refundLogTestAssertNoPaymentAssociations(t, refundCase, refundObject)
	logTestAssertUTCTime(t, refundCase, refundObject)
	logTestWantString(t, refundCase, refundObject, "request_id", logTestRequestID)
	logTestWantString(t, refundCase, refundObject, "refund_id", refundLogTestRefundID)
	logTestWantString(t, refundCase, refundObject, "stage", string(LogStageRefundMock))
	logTestWantString(t, refundCase, refundObject, "refund_issue", string(refund.IssueMockUnavailable))

	logTestAssertNoLeak(t, caseName, data, logTestSensitiveMarkers())
}

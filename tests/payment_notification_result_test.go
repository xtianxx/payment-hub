//go:build integration

package tests

import (
	"context"
	"encoding/json"
	"net/http"
	"sync"
	"testing"
	"time"

	"payment-hub/internal/notification"
	"payment-hub/internal/payment"
	"payment-hub/internal/testcontrol"
	"payment-hub/tests/harness"
)

func TestPaymentNotificationResult(t *testing.T) {
	repoRoot := us1RepoRoot(t)
	runID := us1RunID(t)
	dsn := us1TestDatabaseURL(t)
	binary := us1BuildApplication(t, repoRoot)

	t.Run("success and failed first delivery", func(t *testing.T) {
		for _, tc := range []struct {
			name      string
			directive testcontrol.Directive
			result    payment.Result
			amount    int64
		}{
			{name: "succeeded", directive: testcontrol.DirectiveSucceeded, result: payment.ResultSucceeded, amount: 100},
			{name: "failed", directive: testcontrol.DirectiveFailed, result: payment.ResultFailed, amount: 200},
		} {
			tc := tc
			t.Run(tc.name, func(t *testing.T) {
				notificationRunFirstDelivery(t, repoRoot, runID, dsn, binary, tc.directive, tc.result, tc.amount)
			})
		}
	})

	t.Run("unknown then confirmed", func(t *testing.T) {
		notificationRunUnknownThenConfirmed(t, repoRoot, runID, dsn, binary)
	})

	t.Run("mock committed before result save has no delivery", func(t *testing.T) {
		notificationRunCommittedBeforeSave(t, repoRoot, runID, dsn, binary)
	})

	t.Run("lost payment response replay keeps one notification", func(t *testing.T) {
		notificationRunLostPaymentResponse(t, repoRoot, runID, dsn, binary)
	})

	t.Run("concurrent confirmation and repeated query keep one notification", func(t *testing.T) {
		notificationRunConcurrentConfirmation(t, repoRoot, runID, dsn, binary)
	})

	t.Run("disabled destinations keep payment and queries unchanged", func(t *testing.T) {
		notificationRunDisabled(t, repoRoot, runID, dsn, binary)
	})
}

func notificationRunFirstDelivery(t *testing.T, repoRoot, runID, dsn, binary string, directive testcontrol.Directive, wantResult payment.Result, amount int64) {
	t.Helper()
	artifacts := notificationBeginArtifacts(t, repoRoot)
	clientID := us1UniqueClientID(t)
	businessOrderNo := us1UniqueBusinessOrderNo(t)
	pool := us1OpenPool(t)
	t.Cleanup(func() { notificationCleanupBusiness(t, pool, clientID, businessOrderNo) })

	fixture := harness.NewNotificationFixture(t)
	key := notificationNewKey(t, "a")
	receiver := notificationStartReceiver(t, fixture, clientID, key)
	destinations := map[string]notificationDestination{
		clientID: {URL: receiver.URL(), Key: key},
	}

	socket := us1ObserverSocket(t)
	epoch := us1Epoch(t)
	observer := notificationStartObserver(t, runID, epoch, socket)
	if err := observer.Expect(1); err != nil {
		t.Fatal("notification first delivery observer expect failed")
	}

	submission := notificationSubmitBound(
		t, artifacts, observer, binary, repoRoot, dsn, runID, epoch, socket,
		clientID, businessOrderNo, 1, destinations, fixture, directive, wantResult, amount,
	)
	requests := notificationWaitRequests(t, receiver.capture, 1, notificationDeliveryBudget, "first delivery")
	wantMessage := notification.Message{
		PaymentID:       submission.Binding.OrderID,
		BusinessOrderNo: businessOrderNo,
		Result:          string(wantResult),
	}
	first := requests[0]
	wantMessage.NotificationID = first.Parsed.NotificationID
	if wantMessage.NotificationID == "" {
		t.Fatal("first delivery lacked a notification id")
	}
	notificationRequireBody(t, first, wantMessage)

	state := notificationWaitConfirmed(t, pool, submission.Binding.OrderID)
	if state.NotificationID != wantMessage.NotificationID {
		t.Fatalf("persisted notification id = %s, delivery id = %s", state.NotificationID, wantMessage.NotificationID)
	}
	state = notificationRequireOneNotification(t, pool, submission.Binding.OrderID, clientID, businessOrderNo, string(wantResult), "first delivery")
	if state.AttemptCount != 1 {
		t.Fatalf("first delivery registered attempts = %d, want 1", state.AttemptCount)
	}
	if effect := notificationEffectCount(t, fixture, clientID, wantMessage.NotificationID); effect != 1 {
		t.Fatalf("first delivery Mock effects = %d, want 1", effect)
	}
	notificationRequireQueryResult(t, submission.Addr, submission.Binding.OrderID, businessOrderNo, amount, wantResult, submission.Payment)

	// A normal same-intent retry after confirmation must not create a new
	// notification or another delivery.
	ctx, cancel := context.WithTimeout(context.Background(), us1RequestBudget)
	replayResponse, replayBody, err := us1PostPayment(ctx, submission.Addr, us1APIKey, businessOrderNo, amount, "CNY")
	cancel()
	if err != nil {
		t.Fatal("post-confirmation payment replay failed")
	}
	replay, _ := us1RequirePaymentResponse(t, replayResponse, replayBody, http.StatusOK, submission.Binding.OrderID, businessOrderNo, amount, "CNY", wantResult)
	us1RequireSamePayment(t, replay, submission.Payment)
	notificationRequireOneNotification(t, pool, submission.Binding.OrderID, clientID, businessOrderNo, string(wantResult), "post-confirmation replay")
	notificationRequireNoNewRequests(t, receiver.capture, 1, 6*time.Second, "confirmed notification")
	us1StopProcess(t, submission.Process)
}

func notificationRunUnknownThenConfirmed(t *testing.T, repoRoot, runID, dsn, binary string) {
	t.Helper()
	artifacts := notificationBeginArtifacts(t, repoRoot)
	clientID := us1UniqueClientID(t)
	businessOrderNo := us1UniqueBusinessOrderNo(t)
	const amount int64 = 300
	pool := us1OpenPool(t)
	t.Cleanup(func() { notificationCleanupBusiness(t, pool, clientID, businessOrderNo) })

	orderID := notificationSeedUnknownOrder(t, pool, clientID, businessOrderNo, amount)

	fixture := harness.NewNotificationFixture(t)
	key := notificationNewKey(t, "unknown")
	receiver := notificationStartReceiver(t, fixture, clientID, key)
	if err := fixture.BindOrder(context.Background(), clientID, businessOrderNo, orderID); err != nil {
		t.Fatal("unknown-to-confirmed Mock binding failed")
	}
	destinations := map[string]notificationDestination{
		clientID: {URL: receiver.URL(), Key: key},
	}
	socket := us1ObserverSocket(t)
	epoch := us1Epoch(t)
	observer := notificationStartObserver(t, runID, epoch, socket)
	if err := observer.Expect(1); err != nil {
		t.Fatal("notification unknown observer expect failed")
	}
	process, addr := notificationStartApp(t, artifacts, binary, repoRoot, dsn, runID, epoch, socket, clientID, 1, notificationEnvFor(t, nil, destinations), notificationFinalBudget)

	ctx, cancel := context.WithTimeout(context.Background(), us1RequestBudget)
	response, body, err := us1GetByBusinessOrderNo(ctx, addr, us1APIKey, businessOrderNo)
	cancel()
	if err != nil {
		t.Fatal("UNKNOWN query failed")
	}
	if response.StatusCode != http.StatusOK {
		t.Fatalf("UNKNOWN query status = %d, want 200", response.StatusCode)
	}
	var envelope us1Envelope
	if err := json.Unmarshal(body, &envelope); err != nil || envelope.Payment == nil {
		t.Fatal("UNKNOWN query response is invalid")
	}
	if envelope.Payment.PaymentID != orderID || envelope.Payment.Result != string(payment.ResultUnknown) {
		t.Fatal("UNKNOWN query did not return the seeded unknown order")
	}
	notificationRequireNoNotification(t, pool, orderID, "UNKNOWN query")
	if receiver.capture.count() != 0 {
		t.Fatal("UNKNOWN query produced a notification request")
	}

	mockID := payment.NewUUIDv4()
	notificationSeedMock(t, pool, mockID, orderID, amount, payment.ResultSucceeded)

	ctx, cancel = context.WithTimeout(context.Background(), us1RequestBudget)
	response, body, err = us1GetByBusinessOrderNo(ctx, addr, us1APIKey, businessOrderNo)
	cancel()
	if err != nil {
		t.Fatal("confirming query failed")
	}
	confirmed, _ := us1RequirePaymentResponse(t, response, body, http.StatusOK, orderID, businessOrderNo, amount, "CNY", payment.ResultSucceeded)

	requests := notificationWaitRequests(t, receiver.capture, 1, notificationDeliveryBudget, "unknown to confirmed delivery")
	want := notification.Message{
		NotificationID:  requests[0].Parsed.NotificationID,
		PaymentID:       orderID,
		BusinessOrderNo: businessOrderNo,
		Result:          string(payment.ResultSucceeded),
	}
	notificationRequireBody(t, requests[0], want)
	state := notificationWaitConfirmed(t, pool, orderID)
	if state.NotificationID != want.NotificationID {
		t.Fatal("unknown-to-confirmed notification id changed")
	}
	if effect := notificationEffectCount(t, fixture, clientID, want.NotificationID); effect != 1 {
		t.Fatalf("unknown-to-confirmed Mock effects = %d, want 1", effect)
	}
	notificationRequireQueryResult(t, addr, orderID, businessOrderNo, amount, payment.ResultSucceeded, confirmed)
	us1StopProcess(t, process)
}

func notificationRunCommittedBeforeSave(t *testing.T, repoRoot, runID, dsn, binary string) {
	t.Helper()
	artifacts := notificationBeginArtifacts(t, repoRoot)
	clientID := us1UniqueClientID(t)
	businessOrderNo := us1UniqueBusinessOrderNo(t)
	const amount int64 = 400
	pool := us1OpenPool(t)
	t.Cleanup(func() { notificationCleanupBusiness(t, pool, clientID, businessOrderNo) })

	fixture := harness.NewNotificationFixture(t)
	key := notificationNewKey(t, "before-save")
	receiver := notificationStartReceiver(t, fixture, clientID, key)
	destinations := map[string]notificationDestination{
		clientID: {URL: receiver.URL(), Key: key},
	}
	socket := us1ObserverSocket(t)
	epoch := us1Epoch(t)
	observer := notificationStartObserver(t, runID, epoch, socket)
	if err := observer.Expect(1); err != nil {
		t.Fatal("notification before-save observer expect failed")
	}
	process, addr := notificationStartApp(t, artifacts, binary, repoRoot, dsn, runID, epoch, socket, clientID, 1, notificationEnvFor(t, nil, destinations), notificationFinalBudget)

	barrier, err := observer.ArmNextCommittedPoint(1, testcontrol.PointMockCommitted)
	if err != nil {
		t.Fatal("notification before-save barrier arm failed")
	}
	ctx, cancel := context.WithTimeout(context.Background(), us1RequestBudget)
	defer cancel()
	type postResult struct {
		response *http.Response
		body     []byte
		err      error
	}
	postCh := make(chan postResult, 1)
	go func() {
		response, body, err := us1PostPayment(ctx, addr, us1APIKey, businessOrderNo, amount, "CNY")
		postCh <- postResult{response: response, body: body, err: err}
	}()
	if _, err := barrier.Wait(ctx); err != nil {
		t.Fatal("notification before-save Mock commit barrier wait failed")
	}
	binding, ok := barrier.Binding()
	if !ok || binding.OrderID == "" || payment.ValidateUUIDv4(binding.OrderID) != nil {
		t.Fatal("notification before-save barrier binding is invalid")
	}
	if err := fixture.BindOrder(ctx, clientID, businessOrderNo, binding.OrderID); err != nil {
		t.Fatal("notification before-save Mock binding failed")
	}
	// The Mock transaction is committed, but the result transaction has not
	// started. The notification exists only with the committed result.
	order := us1ReadOrderState(t, pool, clientID, businessOrderNo)
	if order.Result != string(payment.ResultUnknown) || order.ConfirmedAt != nil {
		t.Fatal("notification before-save result was already visible before release")
	}
	notificationRequireNoNotification(t, pool, binding.OrderID, "Mock committed before save")
	if receiver.capture.count() != 0 {
		t.Fatal("Mock commit alone produced a notification request")
	}
	if err := barrier.Release(testcontrol.ActionContinue); err != nil {
		t.Fatal("notification before-save barrier release failed")
	}
	post := <-postCh
	if post.err != nil {
		t.Fatal("notification before-save payment POST failed")
	}
	envelope := us1ParseEnvelope(t, post.body)
	if post.response.StatusCode != http.StatusCreated || envelope.Payment == nil {
		t.Fatalf("notification before-save payment status = %d, want a created payment", post.response.StatusCode)
	}
	created := *envelope.Payment
	wantResult := payment.Result(created.Result)
	if wantResult != payment.ResultSucceeded && wantResult != payment.ResultFailed {
		t.Fatal("notification before-save payment result is not definite")
	}
	requests := notificationWaitRequests(t, receiver.capture, 1, notificationDeliveryBudget, "before-save delivery")
	want := notification.Message{
		NotificationID:  requests[0].Parsed.NotificationID,
		PaymentID:       binding.OrderID,
		BusinessOrderNo: businessOrderNo,
		Result:          string(wantResult),
	}
	notificationRequireBody(t, requests[0], want)
	notificationWaitConfirmed(t, pool, binding.OrderID)
	notificationRequireQueryResult(t, addr, binding.OrderID, businessOrderNo, amount, wantResult, created)
	us1StopProcess(t, process)
}

func notificationRunLostPaymentResponse(t *testing.T, repoRoot, runID, dsn, binary string) {
	t.Helper()
	artifacts := notificationBeginArtifacts(t, repoRoot)
	clientID := us1UniqueClientID(t)
	businessOrderNo := us1UniqueBusinessOrderNo(t)
	const amount int64 = 500
	pool := us1OpenPool(t)
	t.Cleanup(func() { notificationCleanupBusiness(t, pool, clientID, businessOrderNo) })

	fixture := harness.NewNotificationFixture(t)
	key := notificationNewKey(t, "lost-response")
	receiver := notificationStartReceiver(t, fixture, clientID, key)
	destinations := map[string]notificationDestination{
		clientID: {URL: receiver.URL(), Key: key},
	}
	socket := us1ObserverSocket(t)
	epoch := us1Epoch(t)
	observer := notificationStartObserver(t, runID, epoch, socket)
	if err := observer.Expect(1); err != nil {
		t.Fatal("notification lost-response observer expect failed")
	}
	process, addr := notificationStartApp(t, artifacts, binary, repoRoot, dsn, runID, epoch, socket, clientID, 1, notificationEnvFor(t, nil, destinations), notificationFinalBudget)

	barrier, err := observer.ArmNextCommittedPoint(1, testcontrol.PointMockCommitted)
	if err != nil {
		t.Fatal("notification lost-response barrier arm failed")
	}
	ctx, cancel := context.WithTimeout(context.Background(), us1RequestBudget)
	defer cancel()
	type postResult struct {
		response *http.Response
		body     []byte
		err      error
	}
	firstCh := make(chan postResult, 1)
	go func() {
		response, body, err := us1PostPayment(ctx, addr, us1APIKey, businessOrderNo, amount, "CNY")
		firstCh <- postResult{response: response, body: body, err: err}
	}()
	if _, err := barrier.Wait(ctx); err != nil {
		t.Fatal("notification lost-response barrier wait failed")
	}
	binding, ok := barrier.Binding()
	if !ok || binding.OrderID == "" || payment.ValidateUUIDv4(binding.OrderID) != nil {
		t.Fatal("notification lost-response barrier binding is invalid")
	}
	if err := fixture.BindOrder(ctx, clientID, businessOrderNo, binding.OrderID); err != nil {
		t.Fatal("notification lost-response Mock binding failed")
	}
	if err := barrier.Release(testcontrol.ActionReplyHidden); err != nil {
		t.Fatal("notification lost-response barrier release failed")
	}
	first := <-firstCh
	if first.err != nil {
		t.Fatal("notification lost-response payment POST failed")
	}
	firstBody, _ := us2RequirePaymentResponse(t, first.response, first.body, http.StatusCreated, binding.OrderID, businessOrderNo, amount, "CNY", payment.ResultUnknown, us2IssuesOptionalUnconfirmed)
	notificationRequireNoNotification(t, pool, binding.OrderID, "lost payment response")
	if receiver.capture.count() != 0 {
		t.Fatal("unconfirmed payment result produced a notification request")
	}

	replayContext, cancelReplay := context.WithTimeout(context.Background(), us1RequestBudget)
	replayResponse, replayBody, err := us1PostPayment(replayContext, addr, us1APIKey, businessOrderNo, amount, "CNY")
	cancelReplay()
	if err != nil {
		t.Fatal("lost-response payment replay failed")
	}
	replay, _ := us1RequirePaymentResponse(t, replayResponse, replayBody, http.StatusOK, binding.OrderID, businessOrderNo, amount, "CNY", payment.ResultUnknown)
	us1RequireSamePayment(t, replay, firstBody)
	notificationRequireNoNotification(t, pool, binding.OrderID, "lost payment response replay")

	queryContext, cancelQuery := context.WithTimeout(context.Background(), us1RequestBudget)
	response, body, err := us1GetByBusinessOrderNo(queryContext, addr, us1APIKey, businessOrderNo)
	cancelQuery()
	if err != nil {
		t.Fatal("lost-response confirming query failed")
	}
	confirmed, _ := us1RequirePaymentResponse(t, response, body, http.StatusOK, binding.OrderID, businessOrderNo, amount, "CNY", payment.ResultSucceeded)
	requests := notificationWaitRequests(t, receiver.capture, 1, notificationDeliveryBudget, "lost-response delivery")
	want := notification.Message{
		NotificationID:  requests[0].Parsed.NotificationID,
		PaymentID:       binding.OrderID,
		BusinessOrderNo: businessOrderNo,
		Result:          string(payment.ResultSucceeded),
	}
	notificationRequireBody(t, requests[0], want)
	state := notificationWaitConfirmed(t, pool, binding.OrderID)
	if state.NotificationID != want.NotificationID {
		t.Fatal("lost-response notification id changed")
	}
	notificationRequireOneNotification(t, pool, binding.OrderID, clientID, businessOrderNo, string(payment.ResultSucceeded), "lost response")
	if effect := notificationEffectCount(t, fixture, clientID, want.NotificationID); effect != 1 {
		t.Fatalf("lost-response Mock effects = %d, want 1", effect)
	}
	notificationRequireQueryResult(t, addr, binding.OrderID, businessOrderNo, amount, payment.ResultSucceeded, confirmed)
	us1StopProcess(t, process)
}

func notificationRunConcurrentConfirmation(t *testing.T, repoRoot, runID, dsn, binary string) {
	t.Helper()
	artifacts := notificationBeginArtifacts(t, repoRoot)
	clientID := us1UniqueClientID(t)
	businessOrderNo := us1UniqueBusinessOrderNo(t)
	const amount int64 = 600
	pool := us1OpenPool(t)
	t.Cleanup(func() { notificationCleanupBusiness(t, pool, clientID, businessOrderNo) })

	orderID := notificationSeedUnknownOrder(t, pool, clientID, businessOrderNo, amount)
	notificationSeedMock(t, pool, payment.NewUUIDv4(), orderID, amount, payment.ResultSucceeded)

	fixture := harness.NewNotificationFixture(t)
	key := notificationNewKey(t, "concurrent")
	receiver := notificationStartReceiver(t, fixture, clientID, key)
	if err := fixture.BindOrder(context.Background(), clientID, businessOrderNo, orderID); err != nil {
		t.Fatal("concurrent Mock binding failed")
	}
	destinations := map[string]notificationDestination{
		clientID: {URL: receiver.URL(), Key: key},
	}
	socket := us1ObserverSocket(t)
	epoch := us1Epoch(t)
	observer := notificationStartObserver(t, runID, epoch, socket)
	if err := observer.Expect(1); err != nil {
		t.Fatal("notification concurrent observer expect failed")
	}
	process, addr := notificationStartApp(t, artifacts, binary, repoRoot, dsn, runID, epoch, socket, clientID, 1, notificationEnvFor(t, nil, destinations), notificationFinalBudget)

	const confirmers = 4
	var wait sync.WaitGroup
	type queryOutcome struct {
		response *http.Response
		body     []byte
		err      error
	}
	outcomes := make(chan queryOutcome, confirmers)
	for range confirmers {
		wait.Go(func() {
			ctx, cancel := context.WithTimeout(context.Background(), us1RequestBudget)
			defer cancel()
			response, body, err := us1GetByBusinessOrderNo(ctx, addr, us1APIKey, businessOrderNo)
			outcomes <- queryOutcome{response: response, body: body, err: err}
		})
	}
	wait.Wait()
	close(outcomes)
	var first us1Payment
	for outcome := range outcomes {
		if outcome.err != nil {
			t.Fatal("concurrent confirming query failed")
		}
		confirmed, _ := us1RequirePaymentResponse(t, outcome.response, outcome.body, http.StatusOK, orderID, businessOrderNo, amount, "CNY", payment.ResultSucceeded)
		if first.PaymentID == "" {
			first = confirmed
			continue
		}
		us1RequireSamePayment(t, confirmed, first)
	}

	requests := notificationWaitRequests(t, receiver.capture, 1, notificationDeliveryBudget, "concurrent delivery")
	want := notification.Message{
		NotificationID:  requests[0].Parsed.NotificationID,
		PaymentID:       orderID,
		BusinessOrderNo: businessOrderNo,
		Result:          string(payment.ResultSucceeded),
	}
	notificationRequireBody(t, requests[0], want)
	state := notificationWaitConfirmed(t, pool, orderID)
	if state.NotificationID != want.NotificationID {
		t.Fatal("concurrent notification id changed")
	}
	notificationRequireOneNotification(t, pool, orderID, clientID, businessOrderNo, string(payment.ResultSucceeded), "concurrent confirmation")
	if effect := notificationEffectCount(t, fixture, clientID, want.NotificationID); effect != 1 {
		t.Fatalf("concurrent Mock effects = %d, want 1", effect)
	}
	notificationRequireQueryResult(t, addr, orderID, businessOrderNo, amount, payment.ResultSucceeded, first)
	us1StopProcess(t, process)
}

func notificationRunDisabled(t *testing.T, repoRoot, runID, dsn, binary string) {
	t.Helper()
	for _, tc := range []struct {
		name string
		env  []string
	}{
		{name: "unset"},
		{name: "empty object", env: []string{notificationDestinationsEnvName + "={}"}},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			artifacts := notificationBeginArtifacts(t, repoRoot)
			clientID := us1UniqueClientID(t)
			businessOrderNo := us1UniqueBusinessOrderNo(t)
			const amount int64 = 700
			pool := us1OpenPool(t)
			t.Cleanup(func() { notificationCleanupBusiness(t, pool, clientID, businessOrderNo) })

			socket := us1ObserverSocket(t)
			epoch := us1Epoch(t)
			observer := notificationStartObserver(t, runID, epoch, socket)
			if err := observer.Expect(1); err != nil {
				t.Fatal("notification disabled observer expect failed")
			}
			process, addr := notificationStartApp(t, artifacts, binary, repoRoot, dsn, runID, epoch, socket, clientID, 1, tc.env, notificationFinalBudget)

			hold, err := observer.HoldPaymentEntry(1)
			if err != nil {
				t.Fatal("notification disabled payment hold arm failed")
			}
			ctx, cancel := context.WithTimeout(context.Background(), us1RequestBudget)
			defer cancel()
			type postResult struct {
				response *http.Response
				body     []byte
				err      error
			}
			postCh := make(chan postResult, 1)
			go func() {
				response, body, err := us1PostPayment(ctx, addr, us1APIKey, businessOrderNo, amount, "CNY")
				postCh <- postResult{response: response, body: body, err: err}
			}()
			binding, err := hold.Wait(ctx)
			if err != nil {
				t.Fatal("notification disabled payment hold wait failed")
			}
			if err := hold.Release(testcontrol.DirectiveSucceeded); err != nil {
				t.Fatal("notification disabled payment hold release failed")
			}
			post := <-postCh
			if post.err != nil {
				t.Fatal("notification disabled payment POST failed")
			}
			created, _ := us1RequirePaymentResponse(t, post.response, post.body, http.StatusCreated, binding.OrderID, businessOrderNo, amount, "CNY", payment.ResultSucceeded)
			notificationRequireNoNotification(t, pool, binding.OrderID, "disabled notifications")
			notificationRequireQueryResult(t, addr, binding.OrderID, businessOrderNo, amount, payment.ResultSucceeded, created)
			us1StopProcess(t, process)
		})
	}
}

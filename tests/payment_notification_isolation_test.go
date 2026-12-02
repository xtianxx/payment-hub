//go:build integration

package tests

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"payment-hub/internal/notification"
	"payment-hub/internal/payment"
	"payment-hub/internal/testcontrol"
	"payment-hub/tests/harness"
)

func TestPaymentNotificationIsolation(t *testing.T) {
	repoRoot := us1RepoRoot(t)
	runID := us1RunID(t)
	dsn := us1TestDatabaseURL(t)
	binary := us1BuildApplication(t, repoRoot)

	t.Run("dual clients with the same business order number", func(t *testing.T) {
		notificationRunDualClientSameNumber(t, repoRoot, runID, dsn, binary)
	})

	t.Run("payment request cannot choose a destination", func(t *testing.T) {
		notificationRunDestinationOverride(t, repoRoot, runID, dsn, binary)
	})

	t.Run("pre-enable confirmation is not backfilled", func(t *testing.T) {
		notificationRunNoBackfill(t, repoRoot, runID, dsn, binary)
	})

	t.Run("ipv6 loopback destination", func(t *testing.T) {
		notificationRunIPv6(t, repoRoot, runID, dsn, binary)
	})

	t.Run("redirect target receives no request", func(t *testing.T) {
		notificationRunRedirect(t, repoRoot, runID, dsn, binary)
	})

	t.Run("invalid destination fails startup", func(t *testing.T) {
		notificationRunInvalidDestination(t, repoRoot, runID, dsn, binary)
	})

	t.Run("hub notification bypasses the environment proxy", func(t *testing.T) {
		notificationRunNoProxy(t, repoRoot, runID, dsn, binary)
	})
}

func notificationRunDualClientSameNumber(t *testing.T, repoRoot, runID, dsn, binary string) {
	t.Helper()
	artifacts := notificationBeginArtifacts(t, repoRoot)
	clientA := us1UniqueClientID(t)
	clientB := us1UniqueClientID(t)
	if clientA == clientB {
		t.Fatal("notification dual-client ids collided")
	}
	businessOrderNo := us1UniqueBusinessOrderNo(t)
	pool := us1OpenPool(t)
	t.Cleanup(func() {
		notificationCleanupBusiness(t, pool, clientA, businessOrderNo)
		notificationCleanupBusiness(t, pool, clientB, businessOrderNo)
	})

	fixture := harness.NewNotificationFixture(t)
	keyA := notificationNewKey(t, "dual-a")
	keyB := notificationNewKey(t, "dual-b")
	if keyA == keyB {
		t.Fatal("notification dual-client keys collided")
	}
	receiverA := notificationStartReceiver(t, fixture, clientA, keyA)
	receiverB := notificationStartReceiver(t, fixture, clientB, keyB)
	destinations := map[string]notificationDestination{
		clientA: {URL: receiverA.URL(), Key: keyA},
		clientB: {URL: receiverB.URL(), Key: keyB},
	}

	socket := us1ObserverSocket(t)
	epoch := us1Epoch(t)
	observer := notificationStartObserver(t, runID, epoch, socket)
	if err := observer.Expect(1); err != nil {
		t.Fatal("dual-client observer expect generation 1 failed")
	}
	submissionA := notificationSubmitBound(
		t, artifacts, observer, binary, repoRoot, dsn, runID, epoch, socket,
		clientA, businessOrderNo, 1, destinations, fixture, testcontrol.DirectiveSucceeded, payment.ResultSucceeded, 100,
	)
	requestsA := notificationWaitRequests(t, receiverA.capture, 1, notificationDeliveryBudget, "dual-client A delivery")
	wantA := notification.Message{
		NotificationID:  requestsA[0].Parsed.NotificationID,
		PaymentID:       submissionA.Binding.OrderID,
		BusinessOrderNo: businessOrderNo,
		Result:          string(payment.ResultSucceeded),
	}
	notificationRequireBody(t, requestsA[0], wantA)
	stateA := notificationWaitConfirmed(t, pool, submissionA.Binding.OrderID)
	if stateA.ClientID != clientA || stateA.NotificationID != wantA.NotificationID {
		t.Fatal("dual-client A notification ownership mismatch")
	}
	notificationRequireQueryResult(t, submissionA.Addr, submissionA.Binding.OrderID, businessOrderNo, 100, payment.ResultSucceeded, submissionA.Payment)
	us1StopProcess(t, submissionA.Process)

	if err := observer.Expect(2); err != nil {
		t.Fatal("dual-client observer expect generation 2 failed")
	}
	submissionB := notificationSubmitBound(
		t, artifacts, observer, binary, repoRoot, dsn, runID, epoch, socket,
		clientB, businessOrderNo, 2, destinations, fixture, testcontrol.DirectiveFailed, payment.ResultFailed, 200,
	)
	requestsB := notificationWaitRequests(t, receiverB.capture, 1, notificationDeliveryBudget, "dual-client B delivery")
	wantB := notification.Message{
		NotificationID:  requestsB[0].Parsed.NotificationID,
		PaymentID:       submissionB.Binding.OrderID,
		BusinessOrderNo: businessOrderNo,
		Result:          string(payment.ResultFailed),
	}
	notificationRequireBody(t, requestsB[0], wantB)
	stateB := notificationWaitConfirmed(t, pool, submissionB.Binding.OrderID)
	if stateB.ClientID != clientB || stateB.NotificationID != wantB.NotificationID {
		t.Fatal("dual-client B notification ownership mismatch")
	}
	notificationRequireQueryResult(t, submissionB.Addr, submissionB.Binding.OrderID, businessOrderNo, 200, payment.ResultFailed, submissionB.Payment)

	if submissionA.Binding.OrderID == submissionB.Binding.OrderID {
		t.Fatal("dual clients with the same business order number shared a payment id")
	}
	if stateA.NotificationID == stateB.NotificationID {
		t.Fatal("dual clients shared a notification id")
	}
	for _, request := range requestsA {
		if request.Parsed.PaymentID == submissionB.Binding.OrderID || request.Parsed.NotificationID == stateB.NotificationID {
			t.Fatal("receiver A observed a notification belonging to client B")
		}
	}
	for _, request := range requestsB {
		if request.Parsed.PaymentID == submissionA.Binding.OrderID || request.Parsed.NotificationID == stateA.NotificationID {
			t.Fatal("receiver B observed a notification belonging to client A")
		}
	}
	for clientID, want := range map[string]int{clientA: 1, clientB: 1} {
		if effect := notificationEffectCount(t, fixture, clientID, map[string]string{clientA: stateA.NotificationID, clientB: stateB.NotificationID}[clientID]); effect != want {
			t.Fatalf("dual-client effect count for %s = %d, want %d", clientID, effect, want)
		}
	}
	us1StopProcess(t, submissionB.Process)
}

func notificationRunDestinationOverride(t *testing.T, repoRoot, runID, dsn, binary string) {
	t.Helper()
	artifacts := notificationBeginArtifacts(t, repoRoot)
	clientID := us1UniqueClientID(t)
	businessOrderNo := us1UniqueBusinessOrderNo(t)
	pool := us1OpenPool(t)
	t.Cleanup(func() { notificationCleanupBusiness(t, pool, clientID, businessOrderNo) })

	attacker := &notificationCapture{}
	attackerServer := httptest.NewServer(notificationCaptureHandler(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.WriteHeader(http.StatusOK)
	}), attacker))
	t.Cleanup(attackerServer.Close)

	fixture := harness.NewNotificationFixture(t)
	key := notificationNewKey(t, "override")
	receiver := notificationStartReceiver(t, fixture, clientID, key)
	destinations := map[string]notificationDestination{
		clientID: {URL: receiver.URL(), Key: key},
	}

	socket := us1ObserverSocket(t)
	epoch := us1Epoch(t)
	observer := notificationStartObserver(t, runID, epoch, socket)
	if err := observer.Expect(1); err != nil {
		t.Fatal("destination override observer expect failed")
	}
	process, addr := notificationStartApp(t, artifacts, binary, repoRoot, dsn, runID, epoch, socket, clientID, 1, notificationEnvFor(t, nil, destinations), notificationFinalBudget)

	body := []byte(`{"business_order_no":` + string(mustJSON(t, businessOrderNo)) + `,"amount":210,"currency":"CNY","notification_url":` + string(mustJSON(t, attackerServer.URL)) + `}`)
	ctx, cancel := context.WithTimeout(context.Background(), us1RequestBudget)
	defer cancel()
	response, responseBody, err := us1PostBytes(ctx, addr, us1APIKey, body, "application/json")
	if err != nil {
		t.Fatal("destination override POST failed")
	}
	requestID := us1RequireErrorResponse(t, response, responseBody, http.StatusBadRequest, "INVALID_REQUEST")
	if requestID == "" {
		t.Fatal("destination override rejection lacked a request id")
	}
	var orders int
	if err := pool.QueryRow(context.Background(), `SELECT count(*) FROM payment_orders WHERE client_id=$1 AND business_order_no=$2`, clientID, businessOrderNo).Scan(&orders); err != nil {
		t.Fatal("destination override order count failed")
	}
	if orders != 0 {
		t.Fatal("rejected destination override still created an order")
	}
	if attacker.count() != 0 || receiver.capture.count() != 0 {
		t.Fatal("rejected destination override produced a notification request")
	}
	us1StopProcess(t, process)
}

func mustJSON(t *testing.T, value string) []byte {
	t.Helper()
	encoded, err := json.Marshal(value)
	if err != nil {
		t.Fatal("notification JSON fixture failed")
	}
	return encoded
}

func notificationRunNoBackfill(t *testing.T, repoRoot, runID, dsn, binary string) {
	t.Helper()
	artifacts := notificationBeginArtifacts(t, repoRoot)
	clientID := us1UniqueClientID(t)
	businessOrderNo := us1UniqueBusinessOrderNo(t)
	const amount int64 = 220
	pool := us1OpenPool(t)
	t.Cleanup(func() { notificationCleanupBusiness(t, pool, clientID, businessOrderNo) })

	socket := us1ObserverSocket(t)
	epoch := us1Epoch(t)
	observer := notificationStartObserver(t, runID, epoch, socket)
	if err := observer.Expect(1); err != nil {
		t.Fatal("no-backfill observer expect generation 1 failed")
	}
	process1, addr1 := notificationStartApp(t, artifacts, binary, repoRoot, dsn, runID, epoch, socket, clientID, 1, nil, notificationFinalBudget)
	hold, err := observer.HoldPaymentEntry(1)
	if err != nil {
		t.Fatal("no-backfill payment hold arm failed")
	}
	ctx, cancel := context.WithTimeout(context.Background(), us1RequestBudget)
	type postResult struct {
		response *http.Response
		body     []byte
		err      error
	}
	postCh := make(chan postResult, 1)
	go func() {
		response, body, postErr := us1PostPayment(ctx, addr1, us1APIKey, businessOrderNo, amount, "CNY")
		postCh <- postResult{response: response, body: body, err: postErr}
	}()
	binding1, err := hold.Wait(ctx)
	if err != nil {
		cancel()
		t.Fatal("no-backfill payment hold wait failed")
	}
	if err := hold.Release(testcontrol.DirectiveSucceeded); err != nil {
		cancel()
		t.Fatal("no-backfill payment hold release failed")
	}
	post := <-postCh
	cancel()
	if post.err != nil {
		t.Fatal("no-backfill payment POST failed")
	}
	created1, _ := us1RequirePaymentResponse(t, post.response, post.body, http.StatusCreated, binding1.OrderID, businessOrderNo, amount, "CNY", payment.ResultSucceeded)
	notificationRequireNoNotification(t, pool, binding1.OrderID, "pre-enable confirmation")
	us1StopProcess(t, process1)

	fixture := harness.NewNotificationFixture(t)
	key := notificationNewKey(t, "no-backfill")
	receiver := notificationStartReceiver(t, fixture, clientID, key)
	destinations := map[string]notificationDestination{
		clientID: {URL: receiver.URL(), Key: key},
	}
	if err := observer.Expect(2); err != nil {
		t.Fatal("no-backfill observer expect generation 2 failed")
	}
	process2, addr2 := notificationStartApp(t, artifacts, binary, repoRoot, dsn, runID, epoch, socket, clientID, 2, notificationEnvFor(t, nil, destinations), notificationFinalBudget)
	notificationRequireNoNewRequests(t, receiver.capture, 0, 2*time.Second, "pre-enable confirmation backfill")
	notificationRequireNoNotification(t, pool, binding1.OrderID, "pre-enable confirmation after enable")
	notificationRequireQueryResult(t, addr2, binding1.OrderID, businessOrderNo, amount, payment.ResultSucceeded, created1)

	unknownOrderNo := us1UniqueBusinessOrderNo(t)
	unknownOrderID := notificationSeedUnknownOrder(t, pool, clientID, unknownOrderNo, 230)
	t.Cleanup(func() { notificationCleanupBusiness(t, pool, clientID, unknownOrderNo) })
	notificationSeedMock(t, pool, payment.NewUUIDv4(), unknownOrderID, 230, payment.ResultSucceeded)
	if err := fixture.BindOrder(context.Background(), clientID, unknownOrderNo, unknownOrderID); err != nil {
		t.Fatal("post-enable UNKNOWN Mock binding failed")
	}
	ctx, cancel = context.WithTimeout(context.Background(), us1RequestBudget)
	response, body, err := us1GetByBusinessOrderNo(ctx, addr2, us1APIKey, unknownOrderNo)
	cancel()
	if err != nil {
		t.Fatal("post-enable UNKNOWN confirmation query failed")
	}
	confirmed, _ := us1RequirePaymentResponse(t, response, body, http.StatusOK, unknownOrderID, unknownOrderNo, 230, "CNY", payment.ResultSucceeded)
	requests := notificationWaitRequests(t, receiver.capture, 1, notificationDeliveryBudget, "post-enable first confirmation")
	want := notification.Message{
		NotificationID:  requests[0].Parsed.NotificationID,
		PaymentID:       unknownOrderID,
		BusinessOrderNo: unknownOrderNo,
		Result:          string(payment.ResultSucceeded),
	}
	notificationRequireBody(t, requests[0], want)
	notificationWaitConfirmed(t, pool, unknownOrderID)
	notificationRequireQueryResult(t, addr2, unknownOrderID, unknownOrderNo, 230, payment.ResultSucceeded, confirmed)
	us1StopProcess(t, process2)
}

func notificationRunIPv6(t *testing.T, repoRoot, runID, dsn, binary string) {
	t.Helper()
	artifacts := notificationBeginArtifacts(t, repoRoot)
	clientID := us1UniqueClientID(t)
	businessOrderNo := us1UniqueBusinessOrderNo(t)
	const amount int64 = 240
	pool := us1OpenPool(t)
	t.Cleanup(func() { notificationCleanupBusiness(t, pool, clientID, businessOrderNo) })

	fixture := harness.NewNotificationFixture(t)
	key := notificationNewKey(t, "ipv6")
	listener, err := net.Listen("tcp6", "[::1]:0")
	if err != nil {
		t.Skip("IPv6 loopback listener is unavailable")
	}
	_ = listener.Close()
	receiver := notificationStartReceiverOn(t, fixture, clientID, key, "tcp6", "[::1]:0")
	if _, _, err := net.SplitHostPort(strings.TrimPrefix(receiver.URL(), "http://")); err != nil {
		t.Fatalf("IPv6 receiver URL is invalid: %s", receiver.URL())
	}
	destinations := map[string]notificationDestination{
		clientID: {URL: receiver.URL(), Key: key},
	}
	socket := us1ObserverSocket(t)
	epoch := us1Epoch(t)
	observer := notificationStartObserver(t, runID, epoch, socket)
	if err := observer.Expect(1); err != nil {
		t.Fatal("IPv6 observer expect failed")
	}
	submission := notificationSubmitBound(
		t, artifacts, observer, binary, repoRoot, dsn, runID, epoch, socket,
		clientID, businessOrderNo, 1, destinations, fixture, testcontrol.DirectiveSucceeded, payment.ResultSucceeded, amount,
	)
	requests := notificationWaitRequests(t, receiver.capture, 1, notificationDeliveryBudget, "IPv6 delivery")
	want := notification.Message{
		NotificationID:  requests[0].Parsed.NotificationID,
		PaymentID:       submission.Binding.OrderID,
		BusinessOrderNo: businessOrderNo,
		Result:          string(payment.ResultSucceeded),
	}
	notificationRequireBody(t, requests[0], want)
	notificationWaitConfirmed(t, pool, submission.Binding.OrderID)
	us1StopProcess(t, submission.Process)
}

func notificationRunRedirect(t *testing.T, repoRoot, runID, dsn, binary string) {
	t.Helper()
	artifacts := notificationBeginArtifacts(t, repoRoot)
	clientID := us1UniqueClientID(t)
	businessOrderNo := us1UniqueBusinessOrderNo(t)
	const amount int64 = 250
	pool := us1OpenPool(t)
	t.Cleanup(func() { notificationCleanupBusiness(t, pool, clientID, businessOrderNo) })

	var redirectTargetRequests atomic.Int64
	redirectTarget := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		redirectTargetRequests.Add(1)
		writer.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(redirectTarget.Close)
	var redirectorRequests atomic.Int64
	redirector := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		redirectorRequests.Add(1)
		http.Redirect(writer, request, redirectTarget.URL+"/stolen", http.StatusFound)
	}))
	t.Cleanup(redirector.Close)

	fixture := harness.NewNotificationFixture(t)
	key := notificationNewKey(t, "redirect")
	destinations := map[string]notificationDestination{
		clientID: {URL: redirector.URL + "/notify", Key: key},
	}
	socket := us1ObserverSocket(t)
	epoch := us1Epoch(t)
	observer := notificationStartObserver(t, runID, epoch, socket)
	if err := observer.Expect(1); err != nil {
		t.Fatal("redirect observer expect failed")
	}
	submission := notificationSubmitBound(
		t, artifacts, observer, binary, repoRoot, dsn, runID, epoch, socket,
		clientID, businessOrderNo, 1, destinations, fixture, testcontrol.DirectiveSucceeded, payment.ResultSucceeded, amount,
	)
	deadline := time.Now().Add(notificationDeliveryBudget)
	for redirectorRequests.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(notificationPollInterval)
	}
	if redirectorRequests.Load() == 0 {
		t.Fatal("redirect destination never received the first notification request")
	}
	state := notificationWaitState(t, pool, submission.Binding.OrderID, notificationDeliveryBudget, "redirect first finish", func(state notificationDBState) bool {
		return state.AttemptCount == 1 && state.CurrentAttemptFinished.Valid
	})
	if state.LastFailure == nil || *state.LastFailure != string(notification.FailureInvalidAck) {
		t.Fatal("redirect attempt did not record INVALID_ACK")
	}
	if redirectTargetRequests.Load() != 0 {
		t.Fatal("notification followed a redirect to an unconfigured target")
	}
	us1StopProcess(t, submission.Process)
}

func notificationRunInvalidDestination(t *testing.T, repoRoot, runID, dsn, binary string) {
	t.Helper()
	artifacts := notificationBeginArtifacts(t, repoRoot)
	clientID := us1UniqueClientID(t)
	key := notificationNewKey(t, "invalid")
	socket := us1ObserverSocket(t)
	epoch := us1Epoch(t)
	observer := notificationStartObserver(t, runID, epoch, socket)
	if err := observer.Expect(1); err != nil {
		t.Fatal("invalid destination observer expect failed")
	}
	addr := us1FreeLoopbackAddr(t)
	base := us1AppEnv(t, dsn, addr, clientID, socket, runID, epoch, 1)
	base = append(base, "PAYMENT_HUB_TEST_CONTROL_VERSION=2")
	env := append(base, notificationDestinationsEnvName+"="+notificationDestinationsJSON(t, map[string]notificationDestination{
		clientID: {URL: "http://example.com:8080/notify", Key: key},
	}))
	process := us1StartApplication(t, artifacts, binary, repoRoot, 1, env, 10*time.Second, 15*time.Second)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	exit, err := process.Wait(ctx)
	if err != nil && !errors.Is(err, harness.ErrProcess) {
		t.Fatal("invalid destination process observation failed")
	}
	if exit.TimedOut || exit.Canceled {
		t.Fatal("app did not exit on an invalid notification destination")
	}
	if exit.Code == 0 {
		t.Fatal("app accepted a non-loopback notification destination")
	}
}

func notificationRunNoProxy(t *testing.T, repoRoot, runID, dsn, binary string) {
	t.Helper()
	artifacts := notificationBeginArtifacts(t, repoRoot)
	clientID := us1UniqueClientID(t)
	businessOrderNo := us1UniqueBusinessOrderNo(t)
	probeOrderNo := us1UniqueBusinessOrderNo(t)
	const amount int64 = 260
	pool := us1OpenPool(t)
	t.Cleanup(func() {
		notificationCleanupBusiness(t, pool, clientID, businessOrderNo)
		notificationCleanupBusiness(t, pool, clientID, probeOrderNo)
	})

	fixture := harness.NewNotificationFixture(t)
	key := notificationNewKey(t, "proxy")
	receiver := notificationStartReceiver(t, fixture, clientID, key)
	probePaymentID := payment.NewUUIDv4()
	if err := fixture.BindOrder(context.Background(), clientID, probeOrderNo, probePaymentID); err != nil {
		t.Fatal("proxy control Mock binding failed")
	}

	var proxyRequests atomic.Int64
	transport := &http.Transport{Proxy: nil, DisableKeepAlives: true}
	proxy := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		proxyRequests.Add(1)
		if request.URL == nil || request.URL.Scheme == "" || request.URL.Host == "" {
			http.Error(writer, "absolute-form request required", http.StatusBadRequest)
			return
		}
		outbound := request.Clone(context.Background())
		outbound.RequestURI = ""
		response, err := transport.RoundTrip(outbound)
		if err != nil {
			http.Error(writer, "proxy unavailable", http.StatusBadGateway)
			return
		}
		defer response.Body.Close()
		for name, values := range response.Header {
			for _, value := range values {
				writer.Header().Add(name, value)
			}
		}
		writer.WriteHeader(response.StatusCode)
		_, _ = io.Copy(writer, response.Body)
	}))
	t.Cleanup(proxy.Close)
	proxyURL, err := url.Parse(proxy.URL)
	if err != nil {
		t.Fatal("proxy URL parse failed")
	}

	controlKey := []byte(key)
	controlBody, err := json.Marshal(notification.Message{
		NotificationID:  "proxy-control-probe",
		PaymentID:       probePaymentID,
		BusinessOrderNo: probeOrderNo,
		Result:          string(payment.ResultSucceeded),
	})
	if err != nil {
		t.Fatal("proxy control body encode failed")
	}
	controlSignature := notificationSignature(controlBody, controlKey)
	controlRequest, err := http.NewRequest(http.MethodPost, receiver.URL(), bytes.NewReader(controlBody))
	if err != nil {
		t.Fatal("proxy control request construction failed")
	}
	controlRequest.Header.Set("Content-Type", "application/json")
	controlRequest.Header.Set(notification.SignatureHeader, controlSignature)
	controlClient := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL), DisableKeepAlives: true}}
	controlResponse, err := controlClient.Do(controlRequest)
	if err != nil {
		t.Fatal("proxy control request failed")
	}
	_, _ = io.Copy(io.Discard, controlResponse.Body)
	_ = controlResponse.Body.Close()
	if controlResponse.StatusCode != http.StatusOK {
		t.Fatalf("proxy control request status = %d, want 200", controlResponse.StatusCode)
	}
	if proxyRequests.Load() != 1 {
		t.Fatalf("proxy control observation = %d, want 1", proxyRequests.Load())
	}
	if effect := notificationEffectCount(t, fixture, clientID, "proxy-control-probe"); effect != 1 {
		t.Fatalf("proxy control Mock effects = %d, want 1", effect)
	}
	controlCaptured := notificationWaitRequests(t, receiver.capture, 1, notificationDeliveryBudget, "proxy control receipt")[0]
	if controlCaptured.Parsed.NotificationID != "proxy-control-probe" {
		t.Fatal("proxy control request did not reach the same Mock receiver")
	}
	baselineProxy := proxyRequests.Load()

	destinations := map[string]notificationDestination{
		clientID: {URL: receiver.URL(), Key: key},
	}
	socket := us1ObserverSocket(t)
	epoch := us1Epoch(t)
	observer := notificationStartObserver(t, runID, epoch, socket)
	if err := observer.Expect(1); err != nil {
		t.Fatal("no-proxy observer expect failed")
	}
	// The harness process environment is intentionally allowlisted, so a
	// wrapper that execs the real app binary injects the proxy variables without
	// changing the harness or production configuration.
	wrapper := filepath.Join(t.TempDir(), "payment-hub-with-proxy")
	script := "#!/bin/sh\nexport HTTP_PROXY='" + proxy.URL + "'\nexport HTTPS_PROXY='" + proxy.URL + "'\nunset NO_PROXY\nexec '" + binary + "'\n"
	if err := os.WriteFile(wrapper, []byte(script), 0o700); err != nil {
		t.Fatal("no-proxy wrapper creation failed")
	}
	env := notificationEnvFor(t, nil, destinations)
	process, addr := notificationStartApp(t, artifacts, wrapper, repoRoot, dsn, runID, epoch, socket, clientID, 1, env, notificationFinalBudget)

	hold, err := observer.HoldPaymentEntry(1)
	if err != nil {
		t.Fatal("no-proxy payment hold arm failed")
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
		t.Fatal("no-proxy payment hold wait failed")
	}
	if err := fixture.BindOrder(ctx, clientID, businessOrderNo, binding.OrderID); err != nil {
		t.Fatal("no-proxy Mock binding failed")
	}
	if err := hold.Release(testcontrol.DirectiveSucceeded); err != nil {
		t.Fatal("no-proxy payment hold release failed")
	}
	post := <-postCh
	if post.err != nil {
		t.Fatal("no-proxy payment POST failed")
	}
	created, _ := us1RequirePaymentResponse(t, post.response, post.body, http.StatusCreated, binding.OrderID, businessOrderNo, amount, "CNY", payment.ResultSucceeded)
	requests := notificationWaitRequests(t, receiver.capture, 2, notificationDeliveryBudget, "no-proxy delivery")
	want := notification.Message{
		NotificationID:  requests[1].Parsed.NotificationID,
		PaymentID:       binding.OrderID,
		BusinessOrderNo: businessOrderNo,
		Result:          string(payment.ResultSucceeded),
	}
	notificationRequireBody(t, requests[1], want)
	notificationWaitConfirmed(t, pool, binding.OrderID)
	if proxyRequests.Load() != baselineProxy {
		t.Fatal("Hub notification used the environment proxy")
	}
	notificationRequireQueryResult(t, addr, binding.OrderID, businessOrderNo, amount, payment.ResultSucceeded, created)
	us1StopProcess(t, process)
}

func notificationSignature(body, key []byte) string {
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write(body)
	return "v1=" + hex.EncodeToString(mac.Sum(nil))
}

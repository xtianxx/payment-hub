//go:build integration && k6correctness

package tests

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"payment-hub/internal/payment"
	"payment-hub/internal/testcontrol"
	"payment-hub/tests/harness"
)

const (
	k6RecoverySchema         = "payment-hub.k6-recovery.v1"
	k6RecoveryEvidenceSchema = "payment-hub.k6-recovery.evidence.v1"
	k6RecoveryRoundsEnv      = "PAYMENT_HUB_K6_ROUNDS"
	k6RecoveryK6Env          = "PAYMENT_HUB_K6"
	k6RecoveryBackgroundPlan = 6000
	k6RecoveryBackgroundRate = 200
	k6RecoveryTargetAmount   = 100
	k6RecoveryCurrency       = "CNY"
	k6RecoveryBarrierBudget  = 30 * time.Second
	k6RecoveryK6Budget       = 150 * time.Second
	k6RecoveryFaultLifetime  = 120 * time.Second
	k6RecoveryMixedLifetime  = 240 * time.Second
	k6RecoveryRecordMarker   = "K6_RECOVERY_RECORD "
	k6RecoveryRunIDEnv       = "PAYMENT_HUB_RECOVERY_RUN_ID"
	k6RecoveryBackgroundGen  = 2
)

var (
	k6RecoveryAmounts  = []int64{100, 101, 102, 103, 999, 1000, 10000, 100000}
	k6RecoveryLogMsgRE = regexp.MustCompile(`\bmsg="((?:[^"\\]|\\.)*)"`)
)

// TestK6RecoveryCorrectness is the explicit k6-driven reply-loss recovery
// suite. It is compiled only with the k6correctness tag so the normal
// integration lane neither needs k6 nor runs the 6000-order background.
func TestK6RecoveryCorrectness(t *testing.T) {
	repoRoot := us1RepoRoot(t)
	runID := us1RunID(t)
	pool := us1OpenPool(t)
	binary := us1BuildApplication(t, repoRoot)

	k6 := os.Getenv(k6RecoveryK6Env)
	if k6 == "" {
		t.Fatalf("%s is required for the k6 recovery suite", k6RecoveryK6Env)
	}
	if info, err := os.Stat(k6); err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0o111 == 0 {
		t.Fatalf("%s does not point to an executable file", k6RecoveryK6Env)
	}
	script := filepath.Join(repoRoot, "tests", "benchmark", "correctness", "scenarios", "reply_loss_recovery", "scenario.js")
	if info, err := os.Stat(script); err != nil || !info.Mode().IsRegular() {
		t.Fatal("k6 recovery scenario script is unavailable")
	}
	rounds := os.Getenv(k6RecoveryRoundsEnv)
	if rounds == "" {
		rounds = "2"
	}
	if rounds != "1" && rounds != "2" {
		t.Fatalf("%s must be 1 or 2", k6RecoveryRoundsEnv)
	}

	if !t.Run("reply_loss_single", func(t *testing.T) {
		k6RecoveryRunSingle(t, pool, binary, repoRoot, runID, k6, script)
	}) {
		t.Log("round 2 not started because round 1 failed")
		return
	}
	if rounds == "1" {
		t.Log("round 2 skipped by explicit PAYMENT_HUB_K6_ROUNDS=1")
		return
	}
	if !t.Run("reply_loss_background", func(t *testing.T) {
		k6RecoveryRunBackground(t, pool, binary, repoRoot, runID, k6, script)
	}) {
		return
	}
}

type k6RecoveryRecord struct {
	Role               string   `json:"role"`
	OrderNo            string   `json:"order_no"`
	PlannedAmount      int64    `json:"planned_amount"`
	Status             int      `json:"status"`
	ResponseReceived   bool     `json:"response_received"`
	ParseOK            bool     `json:"parse_ok"`
	PaymentPresent     bool     `json:"payment_present"`
	PaymentID          string   `json:"payment_id"`
	Amount             *int64   `json:"amount"`
	Currency           string   `json:"currency"`
	Result             string   `json:"result"`
	ConfirmedAt        *string  `json:"confirmed_at"`
	RequestID          string   `json:"request_id"`
	Issues             []string `json:"issues"`
	IssuesPresent      bool     `json:"issues_present"`
	ErrorPresent       bool     `json:"error_present"`
	BusinessErrorCode  string   `json:"business_error_code"`
	LocationOK         bool     `json:"location_ok"`
	TransportErrorCode *int     `json:"transport_error_code"`
	StartedAtMS        int64    `json:"started_at_ms"`
	FinishedAtMS       int64    `json:"finished_at_ms"`
}

type k6RecoveryMetric struct {
	Count *int64 `json:"count"`
}

type k6RecoverySummary struct {
	Schema        string                       `json:"schema"`
	Mode          string                       `json:"mode"`
	TargetOrderNo string                       `json:"target_order_no"`
	TargetAmount  int64                        `json:"target_amount"`
	Records       []k6RecoveryRecord           `json:"records"`
	Metrics       map[string]*k6RecoveryMetric `json:"metrics"`
}

type k6RecoveryOrderFact struct {
	ID              string
	BusinessOrderNo string
	Amount          int64
	Currency        string
	Result          string
	MockID          string
	ConfirmedAt     *time.Time
}

type k6RecoveryMockFact struct {
	ID                  string
	PlatformReferenceID string
	Amount              int64
	Currency            string
	Result              string
	ProcessedAt         time.Time
}

func k6RecoveryRunSingle(t *testing.T, pool *pgxpool.Pool, binary, repoRoot, runID, k6, script string) {
	t.Helper()
	const scenarioName = "reply_loss_single"
	clientID := us1UniqueClientID(t)
	businessOrderNo := "k1" + runID + "t"
	if err := payment.ValidateBusinessOrderNo(businessOrderNo); err != nil {
		t.Fatal("k6 recovery target business order number is invalid")
	}
	t.Cleanup(func() { k6RecoveryCleanupClient(t, pool, runID, scenarioName, "target", clientID) })

	root, artifacts := k6RecoveryBeginArtifacts(t, repoRoot, runID, scenarioName)
	epoch := us1Epoch(t)
	socket := us1ObserverSocket(t)
	observer := k6RecoveryStartObserver(t, runID, epoch, socket)
	apiKey := k6RecoveryGeneratedAPIKey()
	process, addr := k6RecoveryStartTargetApp(t, artifacts, binary, repoRoot, pool, clientID, apiKey, socket, runID, epoch, k6RecoveryFaultLifetime)

	barrier, err := observer.ArmNextCommittedPoint(1, testcontrol.PointMockCommitted)
	if err != nil {
		t.Fatal("k6 recovery single barrier arm failed")
	}
	summaryPath := filepath.Join(root, "k6", "target", "summary.json")
	k6Env := k6RecoveryTargetEnv(addr, "target", businessOrderNo, summaryPath, apiKey, runID)
	provided, consolePath := k6RecoveryStartK6(t, k6, repoRoot, script, root, "target", k6Env)

	waitCtx, cancelWait := context.WithTimeout(context.Background(), k6RecoveryBarrierBudget)
	heldAt := time.Now()
	_, err = barrier.Wait(waitCtx)
	cancelWait()
	if err != nil {
		t.Fatal("k6 recovery single did not reach the real Mock COMMIT barrier")
	}
	binding, ok := barrier.Binding()
	if !ok || binding.OrderID == "" || payment.ValidateUUIDv4(binding.OrderID) != nil {
		t.Fatal("k6 recovery single barrier binding is invalid")
	}
	if err := barrier.Release(testcontrol.ActionReplyHidden); err != nil {
		t.Fatal("k6 recovery single ReplyHidden release failed")
	}
	releasedAt := time.Now()
	summary, k6Exit := k6RecoveryWait(t, provided, summaryPath, consolePath)
	k6RecoveryRequireSummaryShape(t, summary, "target", businessOrderNo)
	k6RecoveryRequireExit(t, k6Exit)
	k6RecoveryRequireRequestIDs(t, summary.Records)
	k6RecoveryRequireSchedule(t, summary, 3, false)

	submit := k6RecoverySingleRecord(t, summary, "target_submit")
	replay := k6RecoverySingleRecord(t, summary, "target_replay")
	query := k6RecoverySingleRecord(t, summary, "target_query")
	k6RecoveryRequireTargetHTTP(t, submit, replay, query, binding.OrderID, businessOrderNo)

	order, mock, records := k6RecoveryRequireConfirmedTarget(t, pool, clientID, businessOrderNo, binding.OrderID, submit.RequestID, replay.RequestID, query.RequestID)
	k6RecoveryRequireTotalCounts(t, pool, 1, 1, 2)

	counts := k6RecoveryStopAndSnapshot(t, artifacts, observer, []*harness.Process{process}, 1, 1)
	final := k6RecoveryFinalSnapshot(t, observer, 1)

	k6RecoveryWriteEvidence(t, root, scenarioName, map[string]any{
		"schema":          k6RecoveryEvidenceSchema,
		"scenario":        scenarioName,
		"run_id":          runID,
		"client_id":       clientID,
		"target_order_no": businessOrderNo,
		"target_amount":   k6RecoveryTargetAmount,
		"currency":        k6RecoveryCurrency,
		"hook":            k6RecoveryHookEvidence(binding, heldAt, releasedAt, testcontrol.ActionReplyHidden),
		"k6":              k6RecoveryK6Evidence(k6Exit, summaryPath, summary),
		"http":            map[string]any{"submit": submit, "replay": replay, "query": query},
		"db":              k6RecoveryDBEvidence(order, mock, records),
		"observer":        k6RecoveryObserverEvidence(counts, final),
		"stop":            map[string]any{"graceful_exit": true},
	})
	k6RecoveryFinishArtifacts(t, artifacts)
}

func k6RecoveryRunBackground(t *testing.T, pool *pgxpool.Pool, binary, repoRoot, runID, k6, script string) {
	t.Helper()
	const scenarioName = "reply_loss_background"
	targetClientID := us1UniqueClientID(t)
	backgroundClientID := us1UniqueClientID(t)
	businessOrderNo := "k2" + runID + "t"
	backgroundPrefix := "k2" + runID + "b"
	if err := payment.ValidateBusinessOrderNo(businessOrderNo); err != nil {
		t.Fatal("k6 recovery background target business order number is invalid")
	}
	if err := payment.ValidateBusinessOrderNo(backgroundPrefix + "00000000"); err != nil {
		t.Fatal("k6 recovery background prefix is invalid")
	}
	t.Cleanup(func() {
		k6RecoveryCleanupClient(t, pool, runID, scenarioName, "target", targetClientID)
	})
	t.Cleanup(func() {
		k6RecoveryCleanupClient(t, pool, runID, scenarioName, "background", backgroundClientID)
	})

	root, artifacts := k6RecoveryBeginArtifacts(t, repoRoot, runID, scenarioName)
	targetEpoch := us1Epoch(t)
	targetSocket := us1ObserverSocket(t)
	observer := k6RecoveryStartObserver(t, runID, targetEpoch, targetSocket)
	targetAPIKey := k6RecoveryGeneratedAPIKey()
	backgroundAPIKey := k6RecoveryGeneratedAPIKey()
	targetProcess, targetAddr := k6RecoveryStartTargetApp(
		t, artifacts, binary, repoRoot, pool, targetClientID, targetAPIKey,
		targetSocket, runID, targetEpoch, k6RecoveryMixedLifetime,
	)
	backgroundProcess, backgroundAddr := k6RecoveryStartBackgroundApp(
		t, artifacts, binary, repoRoot, pool, backgroundClientID, backgroundAPIKey,
		runID, k6RecoveryMixedLifetime,
	)

	// Step 1: produce the target UNKNOWN through the real Mock COMMIT barrier
	// on the target application only. The background application is already
	// running in normal mode against the same isolated database.
	barrier, err := observer.ArmNextCommittedPoint(1, testcontrol.PointMockCommitted)
	if err != nil {
		t.Fatal("k6 recovery background fault barrier arm failed")
	}
	faultPath := filepath.Join(root, "k6", "fault", "summary.json")
	faultEnv := k6RecoveryTargetEnv(targetAddr, "fault", businessOrderNo, faultPath, targetAPIKey, runID)
	faultProc, faultConsole := k6RecoveryStartK6(t, k6, repoRoot, script, root, "fault", faultEnv)
	waitCtx, cancelWait := context.WithTimeout(context.Background(), k6RecoveryBarrierBudget)
	heldAt := time.Now()
	if _, err := barrier.Wait(waitCtx); err != nil {
		cancelWait()
		t.Fatal("k6 recovery background fault did not reach the real Mock COMMIT barrier")
	}
	cancelWait()
	faultBinding, ok := barrier.Binding()
	if !ok || faultBinding.OrderID == "" || payment.ValidateUUIDv4(faultBinding.OrderID) != nil {
		t.Fatal("k6 recovery background fault binding is invalid")
	}
	if err := barrier.Release(testcontrol.ActionReplyHidden); err != nil {
		t.Fatal("k6 recovery background ReplyHidden release failed")
	}
	releasedAt := time.Now()
	faultSummary, faultExit := k6RecoveryWait(t, faultProc, faultPath, faultConsole)
	k6RecoveryRequireSummaryShape(t, faultSummary, "fault", businessOrderNo)
	k6RecoveryRequireExit(t, faultExit)
	k6RecoveryRequireSchedule(t, faultSummary, 1, false)
	faultRecord := k6RecoverySingleRecord(t, faultSummary, "target_submit")
	k6RecoveryRequireFaultRecord(t, faultRecord, faultBinding.OrderID, businessOrderNo)

	unknownOrder, unknownMock, unknownRecords := k6RecoveryRequireUnknownTarget(
		t, pool, targetClientID, businessOrderNo, faultBinding.OrderID, faultRecord.RequestID,
	)
	k6RecoveryRequireTotalCounts(t, pool, 1, 1, 1)

	// Step 2: background 200 new orders/s for 30s goes to the normal-mode
	// application; only the target replay/query go to the observer-backed
	// target application. Both applications share the isolated database.
	mixedPath := filepath.Join(root, "k6", "mixed", "summary.json")
	mixedEnv := k6RecoveryMixedEnv(
		targetAddr, backgroundAddr, targetAPIKey, backgroundAPIKey,
		businessOrderNo, backgroundPrefix, mixedPath, runID,
	)
	mixedProc, mixedConsole := k6RecoveryStartK6(t, k6, repoRoot, script, root, "mixed", mixedEnv)
	mixedSummary, mixedExit := k6RecoveryWait(t, mixedProc, mixedPath, mixedConsole)
	k6RecoveryRequireSummaryShape(t, mixedSummary, "mixed", businessOrderNo)
	k6RecoveryRequireExit(t, mixedExit)
	k6RecoveryRequireRequestIDs(t, append(append([]k6RecoveryRecord{}, faultSummary.Records...), mixedSummary.Records...))
	k6RecoveryRequireSchedule(t, mixedSummary, k6RecoveryBackgroundPlan+2, true)

	replay := k6RecoverySingleRecord(t, mixedSummary, "target_replay")
	query := k6RecoverySingleRecord(t, mixedSummary, "target_query")
	k6RecoveryRequireTargetReplayAndQuery(t, replay, query, faultBinding.OrderID, businessOrderNo)
	k6RecoveryRequireWindow(t, faultRecord, mixedSummary.Records, replay, query)

	order, mock, records := k6RecoveryRequireConfirmedTarget(
		t, pool, targetClientID, businessOrderNo, faultBinding.OrderID,
		faultRecord.RequestID, replay.RequestID, query.RequestID,
	)
	if !mock.ProcessedAt.Before(time.UnixMilli(replay.StartedAtMS)) {
		t.Fatal("k6 recovery target Mock transaction was not committed before the background replay")
	}
	backgroundAudit := k6RecoveryRequireBackgroundFacts(t, pool, backgroundClientID, backgroundPrefix, mixedSummary.Records)
	k6RecoveryRequireTotalCounts(t, pool, k6RecoveryBackgroundPlan+1, k6RecoveryBackgroundPlan+1, k6RecoveryBackgroundPlan+2)

	counts := k6RecoveryStopAndSnapshot(
		t, artifacts, observer,
		[]*harness.Process{targetProcess, backgroundProcess},
		1, 1,
	)
	final := k6RecoveryFinalSnapshot(t, observer, 1)
	backgroundRecords := k6RecoveryRecordsByRole(mixedSummary.Records, "background")

	k6RecoveryWriteEvidence(t, root, scenarioName, map[string]any{
		"schema":               k6RecoveryEvidenceSchema,
		"scenario":             scenarioName,
		"run_id":               runID,
		"target_client_id":     targetClientID,
		"background_client_id": backgroundClientID,
		"target_order_no":      businessOrderNo,
		"target_amount":        k6RecoveryTargetAmount,
		"currency":             k6RecoveryCurrency,
		"apps": map[string]any{
			"target": map[string]any{
				"address": targetAddr, "client_id": targetClientID,
				"test_mode": "on", "observer": "target-only",
			},
			"background": map[string]any{
				"address": backgroundAddr, "client_id": backgroundClientID,
				"test_mode": "off", "observer": "none",
			},
			"shared_database": true,
			"same_instance":   false,
		},
		"background": k6RecoveryBackgroundEvidence(backgroundPrefix, backgroundRecords, backgroundAudit),
		"hook":       k6RecoveryHookEvidence(faultBinding, heldAt, releasedAt, testcontrol.ActionReplyHidden),
		"k6": map[string]any{
			"fault_exit":    faultExit,
			"mixed_exit":    mixedExit,
			"fault_summary": faultPath,
			"mixed_summary": mixedPath,
			"fault_records": len(faultSummary.Records),
			"mixed_records": len(mixedSummary.Records),
			"mixed_metrics": mixedSummary.Metrics,
		},
		"http": map[string]any{"fault": faultRecord, "replay": replay, "query": query},
		"db": map[string]any{
			"unknown_before": k6RecoveryDBEvidence(unknownOrder, unknownMock, unknownRecords),
			"after":          k6RecoveryDBEvidence(order, mock, records),
			"background":     backgroundAudit,
		},
		"window":   k6RecoveryWindowEvidence(backgroundRecords, replay, query),
		"observer": k6RecoveryObserverEvidence(counts, final),
		"stop":     map[string]any{"target_graceful_exit": true, "background_graceful_exit": true},
	})
	k6RecoveryFinishArtifacts(t, artifacts)
}

func k6RecoveryBeginArtifacts(t *testing.T, repoRoot, runID, scenario string) (string, *harness.Artifacts) {
	t.Helper()
	root := filepath.Join(os.Getenv(us1ArtifactRootEnv), runID, "scenarios", "k6", scenario)
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal("k6 recovery artifact root creation failed")
	}
	if err := us1ValidateArtifactRoot(root); err != nil {
		t.Fatal("k6 recovery artifact root is unsafe")
	}
	artifacts, err := harness.BeginArtifacts(harness.ArtifactConfig{
		Root:       root,
		SourceRoot: repoRoot,
		RunID:      runID,
	})
	if err != nil {
		t.Fatal("k6 recovery artifacts begin failed")
	}
	t.Cleanup(func() { _, _ = artifacts.Finish() })
	return root, artifacts
}

func k6RecoveryFinishArtifacts(t *testing.T, artifacts *harness.Artifacts) {
	t.Helper()
	if _, err := artifacts.Finish(); err != nil {
		t.Fatal("k6 recovery artifacts finish failed")
	}
}

func k6RecoveryStartObserver(t *testing.T, runID, epoch, socket string) *harness.Observer {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), us1BarrierBudget)
	defer cancel()
	observer, err := harness.StartObserver(ctx, harness.ObserverConfig{
		Socket:         socket,
		RunID:          runID,
		Epoch:          epoch,
		BarrierTimeout: k6RecoveryBarrierBudget,
		Version:        testcontrol.Version2,
	})
	if err != nil || observer == nil {
		t.Fatal("k6 recovery v2 observer start failed")
	}
	if err := observer.Expect(1); err != nil {
		t.Fatal("k6 recovery observer expect generation 1 failed")
	}
	t.Cleanup(func() { us1CloseObserver(t, observer) })
	return observer
}

func k6RecoveryGeneratedAPIKey() string {
	return "FAKE-" + strings.ReplaceAll(payment.NewUUIDv4(), "-", "")
}

func k6RecoveryStartTargetApp(t *testing.T, artifacts *harness.Artifacts, binary, repoRoot string, pool *pgxpool.Pool, clientID, apiKey, socket, runID, epoch string, lifetime time.Duration) (*harness.Process, string) {
	t.Helper()
	dsn, err := us1BuildAppDSN(pool.Config().ConnConfig)
	if err != nil {
		t.Fatal("k6 recovery target app database URL construction failed")
	}
	addr := us1FreeLoopbackAddr(t)
	env := append(us3AppEnv(t, dsn, addr, clientID, apiKey, socket, runID, epoch, 1),
		k6RecoveryRunIDEnv+"="+runID)
	process := us1StartApplication(t, artifacts, binary, repoRoot, 1, env, 10*time.Second, lifetime)
	us1WaitReady(t, addr)
	return process, addr
}

func k6RecoveryStartBackgroundApp(t *testing.T, artifacts *harness.Artifacts, binary, repoRoot string, pool *pgxpool.Pool, clientID, apiKey, runID string, lifetime time.Duration) (*harness.Process, string) {
	t.Helper()
	dsn, err := us1BuildAppDSN(pool.Config().ConnConfig)
	if err != nil {
		t.Fatal("k6 recovery background app database URL construction failed")
	}
	addr := us1FreeLoopbackAddr(t)
	env := []string{
		"PAYMENT_HUB_CLIENT_ID=" + clientID,
		"PAYMENT_HUB_API_KEY=" + apiKey,
		"PAYMENT_HUB_DATABASE_URL=" + dsn,
		"PAYMENT_HUB_HTTP_ADDR=" + addr,
		"PAYMENT_HUB_TEST_MODE=off",
		k6RecoveryRunIDEnv + "=" + runID,
		"TMPDIR=" + us1IsolatedTempDir(t),
		"TZ=UTC",
	}
	process := us1StartApplication(t, artifacts, binary, repoRoot, k6RecoveryBackgroundGen, env, 10*time.Second, lifetime)
	us1WaitReady(t, addr)
	return process, addr
}

func k6RecoveryTargetEnv(addr, mode, businessOrderNo, summaryPath, apiKey, runID string) map[string]string {
	return map[string]string{
		"MODE":             mode,
		"BASE_URL":         "http://" + addr,
		"PERF_API_KEY":     apiKey,
		"SUMMARY_PATH":     summaryPath,
		"CURRENCY":         k6RecoveryCurrency,
		"TARGET_ORDER_NO":  businessOrderNo,
		"TARGET_AMOUNT":    "100",
		k6RecoveryRunIDEnv: runID,
	}
}

func k6RecoveryMixedEnv(targetAddr, backgroundAddr, targetKey, backgroundKey, businessOrderNo, backgroundPrefix, summaryPath, runID string) map[string]string {
	amounts := make([]string, 0, len(k6RecoveryAmounts))
	for _, amount := range k6RecoveryAmounts {
		amounts = append(amounts, strconv.FormatInt(amount, 10))
	}
	return map[string]string{
		"MODE":                "mixed",
		"BASE_URL":            "http://" + targetAddr,
		"PERF_API_KEY":        targetKey,
		"BACKGROUND_BASE_URL": "http://" + backgroundAddr,
		"BACKGROUND_API_KEY":  backgroundKey,
		"SUMMARY_PATH":        summaryPath,
		"CURRENCY":            k6RecoveryCurrency,
		"TARGET_ORDER_NO":     businessOrderNo,
		"TARGET_AMOUNT":       "100",
		"BACKGROUND_PREFIX":   backgroundPrefix,
		"BACKGROUND_PLANNED":  strconv.Itoa(k6RecoveryBackgroundPlan),
		"BACKGROUND_RATE":     strconv.Itoa(k6RecoveryBackgroundRate),
		"BACKGROUND_DURATION": "30s",
		"BACKGROUND_PRE_VUS":  "128",
		"BACKGROUND_MAX_VUS":  "128",
		"PROBE_START":         "10s",
		"AMOUNTS":             strings.Join(amounts, ","),
		k6RecoveryRunIDEnv:    runID,
	}
}

func k6RecoveryStartK6(t *testing.T, k6, repoRoot, script, root, tag string, env map[string]string) (*exec.Cmd, string) {
	t.Helper()
	dir := filepath.Join(root, "k6", tag)
	home := filepath.Join(dir, "home")
	tmp := filepath.Join(dir, "tmp")
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatal("k6 recovery home directory creation failed")
	}
	if err := os.MkdirAll(tmp, 0o700); err != nil {
		t.Fatal("k6 recovery tmp directory creation failed")
	}
	consolePath := filepath.Join(dir, "console.log")
	logPath := filepath.Join(dir, "k6.log")
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		t.Fatal("k6 recovery log creation failed")
	}
	ctx, cancel := context.WithTimeout(context.Background(), k6RecoveryK6Budget)
	cmd := exec.CommandContext(ctx, k6, "run", "--no-color", "--quiet", "--console-output", consolePath, script)
	cmd.Dir = repoRoot
	envList := []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + home,
		"TMPDIR=" + tmp,
		"TZ=UTC",
	}
	for key, value := range env {
		envList = append(envList, key+"="+value)
	}
	cmd.Env = envList
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	if err := cmd.Start(); err != nil {
		cancel()
		_ = logFile.Close()
		t.Fatal("k6 recovery process start failed")
	}
	t.Cleanup(func() {
		cancel()
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		_ = logFile.Close()
	})
	return cmd, consolePath
}

func k6RecoveryWait(t *testing.T, cmd *exec.Cmd, summaryPath, consolePath string) (*k6RecoverySummary, int) {
	t.Helper()
	err := cmd.Wait()
	exit := 0
	if err != nil {
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) {
			t.Fatalf("k6 recovery wait failed: %v", err)
		}
		exit = exitErr.ExitCode()
	}
	summary, readErr := k6RecoveryReadSummary(summaryPath)
	if readErr != nil {
		t.Fatalf("k6 recovery summary is unavailable: %v", readErr)
	}
	records, recordsErr := k6RecoveryReadConsole(consolePath)
	if recordsErr != nil {
		t.Fatalf("k6 recovery console records are unavailable: %v", recordsErr)
	}
	summary.Records = records
	return summary, exit
}

func k6RecoveryReadConsole(path string) ([]k6RecoveryRecord, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	records := make([]k6RecoveryRecord, 0)
	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 64*1024), 1024*1024)
	for scanner.Scan() {
		line := scanner.Text()
		if !strings.Contains(line, k6RecoveryRecordMarker) {
			continue
		}
		match := k6RecoveryLogMsgRE.FindStringSubmatch(line)
		if match == nil {
			return nil, errors.New("k6 recovery record line lacks a msg field")
		}
		message, err := strconv.Unquote(`"` + match[1] + `"`)
		if err != nil {
			return nil, errors.New("k6 recovery record msg is not a valid quoted string")
		}
		index := strings.Index(message, k6RecoveryRecordMarker)
		if index < 0 {
			continue
		}
		payload := strings.TrimSpace(message[index+len(k6RecoveryRecordMarker):])
		var record k6RecoveryRecord
		if err := json.Unmarshal([]byte(payload), &record); err != nil {
			return nil, errors.New("k6 recovery record payload is not valid JSON")
		}
		records = append(records, record)
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	return records, nil
}

func k6RecoveryReadSummary(path string) (*k6RecoverySummary, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var summary k6RecoverySummary
	if err := json.Unmarshal(data, &summary); err != nil {
		return nil, err
	}
	if summary.Schema != k6RecoverySchema {
		return nil, errors.New("unexpected k6 recovery summary schema")
	}
	return &summary, nil
}

func k6RecoveryRequireSummaryShape(t *testing.T, summary *k6RecoverySummary, mode, businessOrderNo string) {
	t.Helper()
	if summary.Mode != mode || summary.TargetOrderNo != businessOrderNo || summary.TargetAmount != k6RecoveryTargetAmount {
		t.Fatal("k6 recovery summary target shape mismatch")
	}
}

func k6RecoveryRequireExit(t *testing.T, exit int) {
	t.Helper()
	if exit != 0 {
		t.Fatalf("k6 recovery exited %d", exit)
	}
}

func k6RecoveryRequireSchedule(t *testing.T, summary *k6RecoverySummary, wantRecords int, background bool) {
	t.Helper()
	if len(summary.Records) != wantRecords {
		t.Fatalf("k6 recovery record count mismatch: got %d want %d", len(summary.Records), wantRecords)
	}
	httpReqs, ok := k6RecoveryMetricCount(summary, "http_reqs")
	if !ok || httpReqs != int64(wantRecords) {
		t.Fatalf("k6 recovery http_reqs mismatch: got %d want %d", httpReqs, wantRecords)
	}
	if dropped, ok := k6RecoveryMetricCount(summary, "dropped_iterations"); ok && dropped != 0 {
		t.Fatalf("k6 recovery dropped %d iterations", dropped)
	}
	if !background {
		return
	}
	started, ok := k6RecoveryMetricCount(summary, "background_started")
	if !ok || started != k6RecoveryBackgroundPlan {
		t.Fatalf("k6 recovery background_started mismatch: got %d", started)
	}
	completed, ok := k6RecoveryMetricCount(summary, "background_completed")
	if !ok || completed != k6RecoveryBackgroundPlan {
		t.Fatalf("k6 recovery background_completed mismatch: got %d", completed)
	}
	requests, ok := k6RecoveryMetricCount(summary, "background_request_count")
	if !ok || requests != k6RecoveryBackgroundPlan {
		t.Fatalf("k6 recovery background_request_count mismatch: got %d", requests)
	}
	boundary, ok := k6RecoveryMetricCount(summary, "background_boundary_skipped")
	if !ok {
		boundary = 0
	}
	if boundary > 1 {
		t.Fatalf("k6 recovery background boundary skips exceeded one: %d", boundary)
	}
	probeStarted, ok := k6RecoveryMetricCount(summary, "probe_started")
	if !ok || probeStarted != 1 {
		t.Fatalf("k6 recovery probe_started mismatch: got %d", probeStarted)
	}
	probeCompleted, ok := k6RecoveryMetricCount(summary, "probe_completed")
	if !ok || probeCompleted != 1 {
		t.Fatalf("k6 recovery probe_completed mismatch: got %d", probeCompleted)
	}
	probeRequests, ok := k6RecoveryMetricCount(summary, "probe_request_count")
	if !ok || probeRequests != 2 {
		t.Fatalf("k6 recovery probe_request_count mismatch: got %d", probeRequests)
	}
}

func k6RecoveryMetricCount(summary *k6RecoverySummary, name string) (int64, bool) {
	metric, exists := summary.Metrics[name]
	if !exists || metric == nil || metric.Count == nil {
		return 0, false
	}
	return *metric.Count, true
}

func k6RecoveryRecordsByRole(records []k6RecoveryRecord, role string) []k6RecoveryRecord {
	filtered := make([]k6RecoveryRecord, 0)
	for _, record := range records {
		if record.Role == role {
			filtered = append(filtered, record)
		}
	}
	return filtered
}

func k6RecoverySingleRecord(t *testing.T, summary *k6RecoverySummary, role string) k6RecoveryRecord {
	t.Helper()
	filtered := k6RecoveryRecordsByRole(summary.Records, role)
	if len(filtered) != 1 {
		t.Fatalf("k6 recovery role %q record count mismatch: %d", role, len(filtered))
	}
	return filtered[0]
}

func k6RecoveryRequireRequestIDs(t *testing.T, records []k6RecoveryRecord) {
	t.Helper()
	requests := make(map[string]bool, len(records))
	for _, record := range records {
		if payment.ValidateUUIDv4(record.RequestID) != nil {
			t.Fatal("k6 recovery record lacks a valid request_id")
		}
		if requests[record.RequestID] {
			t.Fatal("k6 recovery record reused a request_id")
		}
		requests[record.RequestID] = true
	}
	payments := make(map[string]bool)
	for _, record := range records {
		if record.Status != 201 {
			continue
		}
		if payment.ValidateUUIDv4(record.PaymentID) != nil {
			t.Fatal("k6 recovery 201 record lacks a valid payment_id")
		}
		if payments[record.PaymentID] {
			t.Fatal("k6 recovery 201 record reused a payment_id")
		}
		payments[record.PaymentID] = true
	}
}

func k6RecoveryRequireFaultRecord(t *testing.T, record k6RecoveryRecord, orderID, businessOrderNo string) {
	t.Helper()
	if record.Status != 201 || !record.ResponseReceived || !record.ParseOK || !record.PaymentPresent ||
		record.ErrorPresent || record.PaymentID != orderID || record.OrderNo != businessOrderNo {
		t.Fatal("k6 recovery fault submit response shape mismatch")
	}
	k6RecoveryRequireIssues(t, record, "MOCK_RESULT_UNCONFIRMED")
	k6RecoveryRequirePaymentFact(t, record, payment.ResultUnknown)
}

func k6RecoveryRequireIssues(t *testing.T, record k6RecoveryRecord, want string) {
	t.Helper()
	if want == "" {
		if len(record.Issues) != 0 {
			t.Fatalf("k6 recovery record carried unexpected issues: %v", record.Issues)
		}
		return
	}
	if len(record.Issues) != 1 || record.Issues[0] != want {
		t.Fatalf("k6 recovery record issue set mismatch: got %v want %s", record.Issues, want)
	}
}

func k6RecoveryRequireTargetHTTP(t *testing.T, submit, replay, query k6RecoveryRecord, orderID, businessOrderNo string) {
	t.Helper()
	k6RecoveryRequireFaultRecord(t, submit, orderID, businessOrderNo)
	if submit.PaymentID != orderID {
		t.Fatal("k6 recovery submit payment id mismatch")
	}
	k6RecoveryRequireTargetReplayAndQuery(t, replay, query, orderID, businessOrderNo)
}

func k6RecoveryRequireTargetReplayAndQuery(t *testing.T, replay, query k6RecoveryRecord, orderID, businessOrderNo string) {
	t.Helper()
	if replay.Status != 200 || !replay.ResponseReceived || !replay.ParseOK || !replay.PaymentPresent ||
		replay.ErrorPresent || replay.PaymentID != orderID || replay.OrderNo != businessOrderNo {
		t.Fatal("k6 recovery replay response shape mismatch")
	}
	k6RecoveryRequireIssues(t, replay, "")
	k6RecoveryRequirePaymentFact(t, replay, payment.ResultUnknown)
	if query.Status != 200 || !query.ResponseReceived || !query.ParseOK || !query.PaymentPresent ||
		query.ErrorPresent || query.PaymentID != orderID || query.OrderNo != businessOrderNo {
		t.Fatal("k6 recovery query response shape mismatch")
	}
	k6RecoveryRequireIssues(t, query, "")
	k6RecoveryRequirePaymentFact(t, query, payment.ResultSucceeded)
}

func k6RecoveryRequirePaymentFact(t *testing.T, record k6RecoveryRecord, wantResult payment.Result) {
	t.Helper()
	if record.Amount == nil || *record.Amount != k6RecoveryTargetAmount ||
		record.Currency != k6RecoveryCurrency || record.Result != string(wantResult) {
		t.Fatal("k6 recovery payment fact mismatch")
	}
	if wantResult == payment.ResultUnknown {
		if record.ConfirmedAt != nil {
			t.Fatal("k6 recovery UNKNOWN response unexpectedly carried confirmed_at")
		}
		return
	}
	if record.ConfirmedAt == nil {
		t.Fatal("k6 recovery confirmed response lacks confirmed_at")
	}
}

func k6RecoveryRequireWindow(t *testing.T, fault k6RecoveryRecord, records []k6RecoveryRecord, replay, query k6RecoveryRecord) {
	t.Helper()
	background := k6RecoveryRecordsByRole(records, "background")
	if len(background) != k6RecoveryBackgroundPlan {
		t.Fatalf("k6 recovery background window record count mismatch: %d", len(background))
	}
	minStart, maxEnd := background[0].StartedAtMS, background[0].FinishedAtMS
	beforeReplay, afterQuery := false, false
	for _, record := range background {
		if record.StartedAtMS == 0 || record.FinishedAtMS < record.StartedAtMS {
			t.Fatal("k6 recovery background record timestamps are invalid")
		}
		if record.StartedAtMS < minStart {
			minStart = record.StartedAtMS
		}
		if record.FinishedAtMS > maxEnd {
			maxEnd = record.FinishedAtMS
		}
		if record.FinishedAtMS <= replay.StartedAtMS {
			beforeReplay = true
		}
		if record.StartedAtMS >= query.FinishedAtMS {
			afterQuery = true
		}
	}
	if fault.FinishedAtMS >= minStart {
		t.Fatal("k6 recovery target fault did not finish before the background window")
	}
	if replay.StartedAtMS <= 0 || query.StartedAtMS <= 0 {
		t.Fatal("k6 recovery target probe timestamps are invalid")
	}
	if replay.StartedAtMS < fault.FinishedAtMS {
		t.Fatal("k6 recovery target replay started before the fault response finished")
	}
	if replay.StartedAtMS < minStart || replay.FinishedAtMS > maxEnd {
		t.Fatal("k6 recovery target replay is outside the observed background window")
	}
	if query.StartedAtMS < minStart || query.FinishedAtMS > maxEnd {
		t.Fatal("k6 recovery target query is outside the observed background window")
	}
	if !beforeReplay || !afterQuery {
		t.Fatal("k6 recovery target probe is not bracketed by actual background requests")
	}
	if query.StartedAtMS < replay.FinishedAtMS {
		t.Fatal("k6 recovery target query started before the replay finished")
	}
}

func k6RecoveryStopAndSnapshot(t *testing.T, artifacts *harness.Artifacts, observer *harness.Observer, processes []*harness.Process, wantPayment, wantQuery uint64) harness.Counts {
	t.Helper()
	for _, process := range processes {
		if process != nil {
			us1StopProcess(t, process)
		}
	}
	counts, err := observer.Snapshot()
	if err != nil {
		t.Fatal("k6 recovery observer snapshot failed")
	}
	if counts.Payment != wantPayment || counts.Query != wantQuery {
		t.Fatalf("k6 recovery observer counts mismatch: got %+v want payment=%d query=%d", counts, wantPayment, wantQuery)
	}
	if err := artifacts.RecordObserver(observer); err != nil {
		t.Fatal("k6 recovery observer artifact record failed")
	}
	us1CloseObserver(t, observer)
	return counts
}

func k6RecoveryFinalSnapshot(t *testing.T, observer *harness.Observer, wantGeneration uint64) harness.ObserverFinalSnapshot {
	t.Helper()
	final, ok := observer.FinalSnapshot()
	if !ok || !final.Trusted {
		t.Fatal("k6 recovery final observer snapshot is not trusted")
	}
	if len(final.Receipts) != 1 || final.Receipts[0].Generation != wantGeneration {
		t.Fatal("k6 recovery observer receipt mismatch")
	}
	return final
}

func k6RecoveryRequireUnknownTarget(t *testing.T, pool *pgxpool.Pool, clientID, businessOrderNo, orderID, submitRequestID string) (us1OrderState, us1MockState, []us3Record) {
	t.Helper()
	order := us1ReadOrderState(t, pool, clientID, businessOrderNo)
	if order.ID != orderID || order.Amount != k6RecoveryTargetAmount || order.Currency != k6RecoveryCurrency ||
		order.Result != string(payment.ResultUnknown) || order.MockTransactionID != "" || order.ConfirmedAt != nil {
		t.Fatal("k6 recovery fault target order is not a clean UNKNOWN")
	}
	mock := us1ReadMockState(t, pool, orderID)
	k6RecoveryRequireMockFact(t, mock, orderID)
	records := us3ReadRecords(t, pool, orderID)
	if len(records) != 1 {
		t.Fatalf("k6 recovery fault target record count mismatch: %d", len(records))
	}
	record, found := us3FindRecordByRequest(records, "PAYMENT", submitRequestID)
	if !found || record.Decision != "KEEP_UNKNOWN" || record.ResultBefore != "UNKNOWN" ||
		record.ResultAfter != "UNKNOWN" || record.ReasonCode != "MOCK_RESULT_UNCONFIRMED" {
		t.Fatal("k6 recovery fault target PAYMENT record mismatch")
	}
	return order, mock, records
}

func k6RecoveryRequireConfirmedTarget(t *testing.T, pool *pgxpool.Pool, clientID, businessOrderNo, orderID, submitRequestID, replayRequestID, queryRequestID string) (us1OrderState, us1MockState, []us3Record) {
	t.Helper()
	order := us1ReadOrderState(t, pool, clientID, businessOrderNo)
	if order.ID != orderID || order.Amount != k6RecoveryTargetAmount || order.Currency != k6RecoveryCurrency ||
		order.Result != string(payment.ResultSucceeded) || order.MockTransactionID == "" || order.ConfirmedAt == nil {
		t.Fatal("k6 recovery confirmed target order mismatch")
	}
	mock := us1ReadMockState(t, pool, orderID)
	k6RecoveryRequireMockFact(t, mock, orderID)
	if order.MockTransactionID != mock.ID {
		t.Fatal("k6 recovery target order Mock transaction id mismatch")
	}
	records := us3ReadRecords(t, pool, orderID)
	if len(records) != 2 {
		t.Fatalf("k6 recovery target handling record count mismatch: %d", len(records))
	}
	submitRecord, found := us3FindRecordByRequest(records, "PAYMENT", submitRequestID)
	if !found || submitRecord.Decision != "KEEP_UNKNOWN" || submitRecord.ResultBefore != "UNKNOWN" ||
		submitRecord.ResultAfter != "UNKNOWN" || submitRecord.ReasonCode != "MOCK_RESULT_UNCONFIRMED" {
		t.Fatal("k6 recovery target initial PAYMENT record mismatch")
	}
	if submitRecord.Evidence.PlatformReferenceID != nil || submitRecord.Evidence.MockTransactionID != nil ||
		submitRecord.Evidence.Amount != nil || submitRecord.Evidence.Currency != nil ||
		submitRecord.Evidence.Result != nil || len(submitRecord.Evidence.Differences) != 0 {
		t.Fatal("k6 recovery target initial KEEP_UNKNOWN record fabricated evidence")
	}
	queryRecord, found := us3FindRecordByRequest(records, "QUERY", queryRequestID)
	if !found || queryRecord.Decision != "ACCEPT_CONFIRMATION" || queryRecord.ResultBefore != "UNKNOWN" ||
		queryRecord.ResultAfter != "SUCCEEDED" || queryRecord.ReasonCode != "" {
		t.Fatal("k6 recovery target QUERY record mismatch")
	}
	if queryRecord.Evidence.PlatformReferenceID == nil || *queryRecord.Evidence.PlatformReferenceID != orderID ||
		queryRecord.Evidence.MockTransactionID == nil || *queryRecord.Evidence.MockTransactionID != mock.ID ||
		queryRecord.Evidence.Amount == nil || *queryRecord.Evidence.Amount != k6RecoveryTargetAmount ||
		queryRecord.Evidence.Currency == nil || *queryRecord.Evidence.Currency != k6RecoveryCurrency ||
		queryRecord.Evidence.Result == nil || *queryRecord.Evidence.Result != "SUCCEEDED" ||
		len(queryRecord.Evidence.Differences) != 0 {
		t.Fatal("k6 recovery target QUERY evidence mismatch")
	}
	for _, source := range []string{"PAYMENT", "QUERY"} {
		if _, found := us3FindRecordByRequest(records, source, replayRequestID); found {
			t.Fatal("k6 recovery same-parameter replay wrote a handling record")
		}
	}
	return order, mock, records
}

func k6RecoveryRequireMockFact(t *testing.T, mock us1MockState, orderID string) {
	t.Helper()
	if mock.PlatformReferenceID != orderID || mock.Amount != k6RecoveryTargetAmount ||
		mock.Currency != k6RecoveryCurrency || mock.Result != "SUCCEEDED" || mock.ProcessedAt.IsZero() {
		t.Fatal("k6 recovery Mock channel fact mismatch")
	}
}

type k6RecoveryBackgroundAudit struct {
	HTTPRecords  int    `json:"http_records"`
	OrderRows    int    `json:"order_rows"`
	MockRows     int    `json:"mock_rows"`
	HandlingRows int    `json:"handling_rows"`
	PlanDigest   string `json:"plan_digest"`
}

func k6RecoveryRequireBackgroundFacts(t *testing.T, pool *pgxpool.Pool, clientID, backgroundPrefix string, records []k6RecoveryRecord) k6RecoveryBackgroundAudit {
	t.Helper()
	orders, mocks, handling := k6RecoveryLoadFacts(t, pool, clientID)
	return k6RecoveryRequireBackgroundFactsFrom(t, orders, mocks, handling, backgroundPrefix, records)
}

// k6RecoveryRequireBackgroundFactsFrom applies the strict background audit to
// already-loaded facts. Callers that intentionally share one client between a
// target and the background can remove the target rows before calling this
// helper; the expected background set is still derived only from the plan.
func k6RecoveryRequireBackgroundFactsFrom(t *testing.T, orders map[string]k6RecoveryOrderFact, mocks map[string]k6RecoveryMockFact, handling map[string][]us3Record, backgroundPrefix string, records []k6RecoveryRecord) k6RecoveryBackgroundAudit {
	t.Helper()
	expected := k6RecoveryRecordsByRole(records, "background")
	if len(expected) != k6RecoveryBackgroundPlan {
		t.Fatalf("k6 recovery background HTTP record count mismatch: %d", len(expected))
	}
	if len(orders) != k6RecoveryBackgroundPlan {
		t.Fatalf("k6 recovery background order count mismatch: %d", len(orders))
	}
	if len(mocks) != k6RecoveryBackgroundPlan {
		t.Fatalf("k6 recovery background Mock count mismatch: %d", len(mocks))
	}
	if len(handling) != k6RecoveryBackgroundPlan {
		t.Fatalf("k6 recovery background handling count mismatch: %d", len(handling))
	}
	expectedByOrder := make(map[string]int64, len(expected))
	expectedRequest := make(map[string]string, len(expected))
	expectedPayment := make(map[string]string, len(expected))
	expectedIDs := make(map[string]bool, len(expected))
	seenSeq := make(map[int]bool, len(expected))
	for _, record := range expected {
		if record.Status != 201 || !record.ResponseReceived || !record.ParseOK || !record.PaymentPresent ||
			record.ErrorPresent || len(record.Issues) != 0 || record.Result != "SUCCEEDED" ||
			record.OrderNo == "OTHER" {
			t.Fatalf("k6 recovery background HTTP record is not a clean 201: %+v", record)
		}
		if !strings.HasPrefix(record.OrderNo, backgroundPrefix) {
			t.Fatalf("k6 recovery background order %q lacks the planned prefix", record.OrderNo)
		}
		suffix := strings.TrimPrefix(record.OrderNo, backgroundPrefix)
		if len(suffix) != 8 {
			t.Fatalf("k6 recovery background order %q lacks an 8-digit sequence", record.OrderNo)
		}
		seq, err := strconv.Atoi(suffix)
		if err != nil || seq < 0 || seq >= k6RecoveryBackgroundPlan {
			t.Fatalf("k6 recovery background order %q has an out-of-plan sequence", record.OrderNo)
		}
		expectedOrderNo := backgroundPrefix + fmt.Sprintf("%08d", seq)
		if record.OrderNo != expectedOrderNo {
			t.Fatalf("k6 recovery background order %q is not canonical", record.OrderNo)
		}
		expectedAmount := k6RecoveryAmounts[seq%len(k6RecoveryAmounts)]
		if record.PlannedAmount != expectedAmount {
			t.Fatalf("k6 recovery background order %q planned amount mismatch: got %d want %d", record.OrderNo, record.PlannedAmount, expectedAmount)
		}
		if record.Amount == nil || *record.Amount != expectedAmount {
			t.Fatalf("k6 recovery background order %q HTTP amount mismatch", record.OrderNo)
		}
		if record.Currency != k6RecoveryCurrency {
			t.Fatalf("k6 recovery background order %q HTTP currency mismatch", record.OrderNo)
		}
		if record.ConfirmedAt == nil {
			t.Fatalf("k6 recovery background order %q lacks HTTP confirmed_at", record.OrderNo)
		}
		if seenSeq[seq] {
			t.Fatalf("k6 recovery background sequence %d is duplicated", seq)
		}
		seenSeq[seq] = true
		if _, exists := expectedByOrder[expectedOrderNo]; exists {
			t.Fatal("k6 recovery background HTTP order is duplicated")
		}
		expectedByOrder[expectedOrderNo] = expectedAmount
		expectedRequest[expectedOrderNo] = record.RequestID
		expectedPayment[expectedOrderNo] = record.PaymentID
		expectedIDs[record.PaymentID] = true
	}
	if len(seenSeq) != k6RecoveryBackgroundPlan {
		t.Fatalf("k6 recovery background sequence coverage mismatch: %d", len(seenSeq))
	}
	for orderNo, expectedAmount := range expectedByOrder {
		order, found := orders[orderNo]
		if !found {
			t.Fatalf("k6 recovery background order %q is missing from PostgreSQL", orderNo)
		}
		if order.ID != expectedPayment[orderNo] || order.Amount != expectedAmount ||
			order.Currency != k6RecoveryCurrency || order.Result != "SUCCEEDED" ||
			order.MockID == "" || order.ConfirmedAt == nil {
			t.Fatalf("k6 recovery background order %q fact mismatch", orderNo)
		}
		mock, found := mocks[order.ID]
		if !found || mock.PlatformReferenceID != order.ID || mock.ID != order.MockID ||
			mock.Amount != expectedAmount || mock.Currency != k6RecoveryCurrency ||
			mock.Result != "SUCCEEDED" || mock.ProcessedAt.IsZero() {
			t.Fatalf("k6 recovery background order %q Mock fact mismatch", orderNo)
		}
		rows := handling[order.ID]
		if len(rows) != 1 {
			t.Fatalf("k6 recovery background order %q handling count mismatch: %d", orderNo, len(rows))
		}
		row := rows[0]
		if row.Source != "PAYMENT" || row.Decision != "ACCEPT_CONFIRMATION" ||
			row.ResultBefore != "UNKNOWN" || row.ResultAfter != "SUCCEEDED" ||
			row.RequestID != expectedRequest[orderNo] || row.ReasonCode != "" {
			t.Fatalf("k6 recovery background order %q PAYMENT record mismatch", orderNo)
		}
		if row.Evidence.PlatformReferenceID == nil || *row.Evidence.PlatformReferenceID != order.ID ||
			row.Evidence.MockTransactionID == nil || *row.Evidence.MockTransactionID != mock.ID ||
			row.Evidence.Amount == nil || *row.Evidence.Amount != expectedAmount ||
			row.Evidence.Currency == nil || *row.Evidence.Currency != k6RecoveryCurrency ||
			row.Evidence.Result == nil || *row.Evidence.Result != "SUCCEEDED" ||
			len(row.Evidence.Differences) != 0 {
			t.Fatalf("k6 recovery background order %q evidence mismatch", orderNo)
		}
	}
	for orderNo := range orders {
		if _, exists := expectedByOrder[orderNo]; !exists {
			t.Fatalf("k6 recovery unexpected background order %q in PostgreSQL", orderNo)
		}
	}
	for platformReference := range mocks {
		if !expectedIDs[platformReference] {
			t.Fatalf("k6 recovery unexpected background Mock row for %q", platformReference)
		}
	}
	pairs := make([]string, 0, len(expectedByOrder))
	for orderNo, amount := range expectedByOrder {
		pairs = append(pairs, fmt.Sprintf("%s=%d", orderNo, amount))
	}
	sort.Strings(pairs)
	digest := sha256.Sum256([]byte(strings.Join(pairs, "\n")))
	return k6RecoveryBackgroundAudit{
		HTTPRecords:  len(expected),
		OrderRows:    len(orders),
		MockRows:     len(mocks),
		HandlingRows: len(handling),
		PlanDigest:   fmt.Sprintf("%x", digest),
	}
}

func k6RecoveryLoadFacts(t *testing.T, pool *pgxpool.Pool, clientID string) (map[string]k6RecoveryOrderFact, map[string]k6RecoveryMockFact, map[string][]us3Record) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	orders := make(map[string]k6RecoveryOrderFact)
	rows, err := pool.Query(ctx, `
		SELECT id::text, business_order_no, amount, currency, result,
		       COALESCE(mock_transaction_id::text, ''), confirmed_at
		FROM payment_orders
		WHERE client_id = $1
	`, clientID)
	if err != nil {
		t.Fatalf("k6 recovery order bulk read failed (%s)", us1SQLState(err))
	}
	for rows.Next() {
		var fact k6RecoveryOrderFact
		var confirmed pgtype.Timestamptz
		if err := rows.Scan(&fact.ID, &fact.BusinessOrderNo, &fact.Amount, &fact.Currency,
			&fact.Result, &fact.MockID, &confirmed); err != nil {
			rows.Close()
			t.Fatalf("k6 recovery order bulk scan failed (%s)", us1SQLState(err))
		}
		if confirmed.Valid {
			value := confirmed.Time.UTC()
			fact.ConfirmedAt = &value
		}
		orders[fact.BusinessOrderNo] = fact
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		t.Fatalf("k6 recovery order bulk iteration failed (%s)", us1SQLState(err))
	}
	rows.Close()

	mocks := make(map[string]k6RecoveryMockFact)
	rows, err = pool.Query(ctx, `
		SELECT m.id::text, m.platform_reference_id::text, m.amount, m.currency, m.result, m.processed_at
		FROM mock_transactions m
		JOIN payment_orders o ON o.id = m.platform_reference_id
		WHERE o.client_id = $1
	`, clientID)
	if err != nil {
		t.Fatalf("k6 recovery Mock bulk read failed (%s)", us1SQLState(err))
	}
	for rows.Next() {
		var fact k6RecoveryMockFact
		if err := rows.Scan(&fact.ID, &fact.PlatformReferenceID, &fact.Amount,
			&fact.Currency, &fact.Result, &fact.ProcessedAt); err != nil {
			rows.Close()
			t.Fatalf("k6 recovery Mock bulk scan failed (%s)", us1SQLState(err))
		}
		fact.ProcessedAt = fact.ProcessedAt.UTC()
		mocks[fact.PlatformReferenceID] = fact
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		t.Fatalf("k6 recovery Mock bulk iteration failed (%s)", us1SQLState(err))
	}
	rows.Close()

	handling := make(map[string][]us3Record)
	rows, err = pool.Query(ctx, `
		SELECT r.payment_order_id::text, r.id::text, r.request_id::text, r.source, r.decision,
		       r.result_before, r.result_after, COALESCE(r.reason_code, ''), r.evidence
		FROM result_handling_records r
		JOIN payment_orders o ON o.id = r.payment_order_id
		WHERE o.client_id = $1
		ORDER BY r.payment_order_id, r.observed_at, r.id
	`, clientID)
	if err != nil {
		t.Fatalf("k6 recovery handling bulk read failed (%s)", us1SQLState(err))
	}
	for rows.Next() {
		var orderID string
		var record us3Record
		var evidence []byte
		if err := rows.Scan(&orderID, &record.RecordID, &record.RequestID, &record.Source,
			&record.Decision, &record.ResultBefore, &record.ResultAfter,
			&record.ReasonCode, &evidence); err != nil {
			rows.Close()
			t.Fatalf("k6 recovery handling bulk scan failed (%s)", us1SQLState(err))
		}
		if err := json.Unmarshal(evidence, &record.Evidence); err != nil {
			rows.Close()
			t.Fatal("k6 recovery handling evidence is invalid JSON")
		}
		handling[orderID] = append(handling[orderID], record)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		t.Fatalf("k6 recovery handling bulk iteration failed (%s)", us1SQLState(err))
	}
	rows.Close()
	return orders, mocks, handling
}

func k6RecoveryRequireTotalCounts(t *testing.T, pool *pgxpool.Pool, wantOrders, wantMocks, wantHandling int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), us1RequestBudget)
	defer cancel()
	var orders, mocks, handling int
	if err := pool.QueryRow(ctx, `
		SELECT
			(SELECT count(*) FROM payment_orders),
			(SELECT count(*) FROM mock_transactions),
			(SELECT count(*) FROM result_handling_records)
	`).Scan(&orders, &mocks, &handling); err != nil {
		t.Fatalf("k6 recovery total count read failed (%s)", us1SQLState(err))
	}
	if orders != wantOrders || mocks != wantMocks || handling != wantHandling {
		t.Fatalf("k6 recovery total counts mismatch: orders=%d mock=%d handling=%d want %d/%d/%d",
			orders, mocks, handling, wantOrders, wantMocks, wantHandling)
	}
}

func k6RecoveryCleanupClient(t *testing.T, pool *pgxpool.Pool, runID, scenario, label, clientID string) {
	t.Helper()
	us1CleanupClient(t, pool, clientID)
	orders, mocks, handling := us1CountBusinessRows(t, pool, clientID)
	if orders != 0 || mocks != 0 || handling != 0 {
		t.Errorf("k6 recovery cleanup %s left rows: orders=%d mock=%d handling=%d", label, orders, mocks, handling)
	}
	root := filepath.Join(os.Getenv(us1ArtifactRootEnv), runID, "scenarios", "k6", scenario)
	k6RecoveryWriteEvidence(t, root, "cleanup-"+label, map[string]any{
		"schema":   k6RecoveryEvidenceSchema,
		"scenario": scenario,
		"app":      label,
		"orders":   orders,
		"mocks":    mocks,
		"handling": handling,
	})
}

func k6RecoveryHookEvidence(binding harness.ControlledTerminationBinding, heldAt, releasedAt time.Time, action testcontrol.Action) map[string]any {
	return map[string]any{
		"run_id":         binding.RunID,
		"epoch":          binding.Epoch,
		"generation":     binding.Generation,
		"point":          string(binding.Point),
		"order_id":       binding.OrderID,
		"call_seq":       binding.Seq,
		"event_id":       binding.EventID,
		"held_at":        heldAt.UTC().Format(time.RFC3339Nano),
		"released_at":    releasedAt.UTC().Format(time.RFC3339Nano),
		"release_action": string(action),
	}
}

func k6RecoveryK6Evidence(exit int, summaryPath string, summary *k6RecoverySummary) map[string]any {
	return map[string]any{
		"exit":         exit,
		"summary_file": summaryPath,
		"mode":         summary.Mode,
		"record_count": len(summary.Records),
		"metrics":      summary.Metrics,
	}
}

func k6RecoveryDBEvidence(order us1OrderState, mock us1MockState, records []us3Record) map[string]any {
	return map[string]any{
		"order":   order,
		"mock":    mock,
		"records": records,
	}
}

func k6RecoveryObserverEvidence(counts harness.Counts, final harness.ObserverFinalSnapshot) map[string]any {
	receipts := make([]map[string]any, 0, len(final.Receipts))
	for _, receipt := range final.Receipts {
		receipts = append(receipts, map[string]any{
			"generation": receipt.Generation,
			"last_seq":   receipt.LastSeq,
		})
	}
	return map[string]any{
		"payment":  counts.Payment,
		"query":    counts.Query,
		"trusted":  final.Trusted,
		"receipts": receipts,
	}
}

func k6RecoveryBackgroundEvidence(prefix string, records []k6RecoveryRecord, audit k6RecoveryBackgroundAudit) map[string]any {
	minStart, maxEnd := int64(0), int64(0)
	if len(records) > 0 {
		minStart, maxEnd = records[0].StartedAtMS, records[0].FinishedAtMS
		for _, record := range records {
			if record.StartedAtMS < minStart {
				minStart = record.StartedAtMS
			}
			if record.FinishedAtMS > maxEnd {
				maxEnd = record.FinishedAtMS
			}
		}
	}
	return map[string]any{
		"prefix":          prefix,
		"planned":         k6RecoveryBackgroundPlan,
		"rate":            k6RecoveryBackgroundRate,
		"duration_s":      30,
		"record_count":    len(records),
		"window_start_ms": minStart,
		"window_end_ms":   maxEnd,
		"audit":           audit,
	}
}

func k6RecoveryWindowEvidence(background []k6RecoveryRecord, replay, query k6RecoveryRecord) map[string]any {
	beforeReplay, afterQuery := false, false
	minStart, maxEnd := int64(0), int64(0)
	if len(background) > 0 {
		minStart, maxEnd = background[0].StartedAtMS, background[0].FinishedAtMS
		for _, record := range background {
			if record.StartedAtMS < minStart {
				minStart = record.StartedAtMS
			}
			if record.FinishedAtMS > maxEnd {
				maxEnd = record.FinishedAtMS
			}
			if record.FinishedAtMS <= replay.StartedAtMS {
				beforeReplay = true
			}
			if record.StartedAtMS >= query.FinishedAtMS {
				afterQuery = true
			}
		}
	}
	return map[string]any{
		"background_start_ms":      minStart,
		"background_end_ms":        maxEnd,
		"replay_start_ms":          replay.StartedAtMS,
		"replay_end_ms":            replay.FinishedAtMS,
		"query_start_ms":           query.StartedAtMS,
		"query_end_ms":             query.FinishedAtMS,
		"background_before_replay": beforeReplay,
		"background_after_query":   afterQuery,
	}
}

func k6RecoveryWriteEvidence(t *testing.T, root, name string, value any) {
	t.Helper()
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatalf("k6 recovery evidence directory creation failed")
	}
	encoded, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		t.Fatalf("k6 recovery evidence encode failed")
	}
	if err := os.WriteFile(filepath.Join(root, name+".json"), append(encoded, '\n'), 0o600); err != nil {
		t.Fatalf("k6 recovery evidence write failed")
	}
}

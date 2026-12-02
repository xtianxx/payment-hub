//go:build integration && haproxy

package tests

// This file is the isolated HAProxy failover lab. The haproxy build tag keeps
// it out of ordinary integration runs because it requires a pinned local
// Docker image. It starts two real Hub processes on independent loopback ports
// against the same isolated PostgreSQL database, puts one HAProxy in front of
// them, and verifies an authenticated read of one confirmed Mock payment on
// both backends before a normal hub-a stop and only on hub-b afterwards.

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"payment-hub/internal/payment"
	"payment-hub/tests/harness"
)

const (
	haproxyLabImage         = "docker.io/library/haproxy@sha256:6e68cf7542cc9e23f052ce6bf95af9d3373685fe1f766caa58a6620188f34099"
	haproxyLabBackendName   = "payment_hub_hubs"
	haproxyLabServerA       = "hub-a"
	haproxyLabServerB       = "hub-b"
	haproxyLabWitnessHeader = "X-Payment-Hub-Lab-Backend"

	haproxyLabAmount       = int64(100)
	haproxyLabProxyQueries = 8

	haproxyLabUpBudget          = 15 * time.Second
	haproxyLabDownBudget        = 10 * time.Second
	haproxyLabFinalStateBudget  = 5 * time.Second
	haproxyLabPollInterval      = 50 * time.Millisecond
	haproxyLabDockerBudget      = 20 * time.Second
	haproxyLabProcessLifetime   = 180 * time.Second
	haproxyLabStatsRequestLimit = 2 * time.Second
)

func TestDualHubHAProxyFailover(t *testing.T) {
	repoRoot := us1RepoRoot(t)
	runID := us1RunID(t)
	dsn := us1TestDatabaseURL(t)
	binary := us1BuildApplication(t, repoRoot)

	clientID := us1UniqueClientID(t)
	businessOrderNo := us1UniqueBusinessOrderNo(t)
	pool := us1OpenPool(t)
	t.Cleanup(func() { us1CleanupBusiness(t, pool, clientID, businessOrderNo) })

	artifacts := haproxyLabBeginArtifacts(t, repoRoot, runID)

	addrA := us1FreeLoopbackAddr(t)
	addrB := us1FreeLoopbackAddr(t)
	if addrA == addrB {
		t.Fatal("HAProxy lab hub loopback addresses are not independent")
	}

	socketA := us1ObserverSocket(t)
	epochA := us1Epoch(t)
	observerA := us1StartObserver(t, runID, epochA, socketA)
	if err := observerA.Expect(1); err != nil {
		t.Fatal("HAProxy lab observer A expect failed")
	}

	socketB := us1ObserverSocket(t)
	epochB := us1Epoch(t)
	observerB := us1StartObserver(t, runID, epochB, socketB)
	if err := observerB.Expect(2); err != nil {
		t.Fatal("HAProxy lab observer B expect failed")
	}

	processA := us1StartApplication(t, artifacts, binary, repoRoot, 1,
		us1AppEnv(t, dsn, addrA, clientID, socketA, runID, epochA, 1),
		10*time.Second, haproxyLabProcessLifetime)
	us1WaitReady(t, addrA)
	processB := us1StartApplication(t, artifacts, binary, repoRoot, 2,
		us1AppEnv(t, dsn, addrB, clientID, socketB, runID, epochB, 2),
		10*time.Second, haproxyLabProcessLifetime)
	us1WaitReady(t, addrB)

	proxyAddr, statsAddr := haproxyLabStart(t, runID, addrA, addrB)
	statsClient := &http.Client{Timeout: haproxyLabStatsRequestLimit}
	haproxyLabWaitServer(t, statsClient, statsAddr, haproxyLabServerA, "UP", haproxyLabUpBudget, "initial hub-a")
	haproxyLabWaitServer(t, statsClient, statsAddr, haproxyLabServerB, "UP", haproxyLabUpBudget, "initial hub-b")

	paymentID := haproxyLabCreatePayment(t, addrA, businessOrderNo)
	order := us2WaitOrderConfirmed(t, pool, clientID, businessOrderNo)
	us1RequireOrderState(t, order, clientID, businessOrderNo, paymentID, haproxyLabAmount, "CNY", payment.ResultSucceeded)

	backends := map[string]int{}
	for index := 0; index < haproxyLabProxyQueries; index++ {
		backend := haproxyLabQuery(t, proxyAddr, paymentID, businessOrderNo, "initial")
		backends[backend]++
	}
	if backends[haproxyLabServerA] == 0 || backends[haproxyLabServerB] == 0 {
		t.Fatalf("HAProxy lab initial queries did not reach both backends: hub-a=%d hub-b=%d",
			backends[haproxyLabServerA], backends[haproxyLabServerB])
	}
	t.Logf("HAProxy lab initial authenticated GETs: hub-a=%d hub-b=%d; same payment SUCCEEDED",
		backends[haproxyLabServerA], backends[haproxyLabServerB])

	stopStart := time.Now()
	type stopOutcome struct {
		exit harness.Exit
		err  error
	}
	stopCh := make(chan stopOutcome, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), us1StopBudget)
		defer cancel()
		exit, err := processA.Stop(ctx)
		stopCh <- stopOutcome{exit: exit, err: err}
	}()

	downElapsed := haproxyLabWaitDown(t, statsClient, statsAddr, stopStart, haproxyLabDownBudget)
	stop := <-stopCh
	if stop.err != nil {
		t.Fatal("HAProxy lab hub A normal stop failed")
	}
	haproxyLabRequireNormalStop(t, stop.exit)
	t.Logf("HAProxy lab hub A normal stop (harness SIGTERM, not SIGKILL); hub-a DOWN observed after %s",
		downElapsed.Round(time.Millisecond))

	for index := 0; index < haproxyLabProxyQueries; index++ {
		backend := haproxyLabQuery(t, proxyAddr, paymentID, businessOrderNo, "post-failover")
		if backend != haproxyLabServerB {
			t.Fatalf("HAProxy lab post-failover query reached unexpected backend %q", backend)
		}
	}
	haproxyLabWaitServer(t, statsClient, statsAddr, haproxyLabServerA, "DOWN", haproxyLabFinalStateBudget, "post-failover hub-a")
	haproxyLabWaitServer(t, statsClient, statsAddr, haproxyLabServerB, "UP", haproxyLabFinalStateBudget, "post-failover hub-b")
	t.Logf("HAProxy lab post-failover authenticated GETs: hub-b=%d; hub-a=DOWN hub-b=UP", haproxyLabProxyQueries)

	us1StopProcess(t, processB)
	us1CloseObserver(t, observerA)
	us1CloseObserver(t, observerB)
	us1FinishArtifacts(t, artifacts)
}

func haproxyLabBeginArtifacts(t *testing.T, repoRoot, runID string) *harness.Artifacts {
	t.Helper()
	artifacts, err := harness.BeginArtifacts(harness.ArtifactConfig{
		Root:       t.TempDir(),
		SourceRoot: repoRoot,
		RunID:      runID,
	})
	if err != nil {
		t.Fatal("HAProxy lab runtime artifacts begin failed")
	}
	return artifacts
}

func haproxyLabStart(t *testing.T, runID, addrA, addrB string) (string, string) {
	t.Helper()
	dockerPath, err := exec.LookPath("docker")
	if err != nil {
		t.Fatal("HAProxy lab requires the Docker CLI, but it is unavailable")
	}
	if !filepath.IsAbs(dockerPath) {
		dockerPath, err = filepath.Abs(dockerPath)
		if err != nil {
			t.Fatal("HAProxy lab Docker CLI path is unavailable")
		}
	}

	inspectCtx, cancelInspect := context.WithTimeout(context.Background(), haproxyLabDockerBudget)
	platform, err := haproxyLabDockerCommand(inspectCtx, dockerPath,
		"image", "inspect", "--format", "{{.Os}}/{{.Architecture}}", haproxyLabImage)
	cancelInspect()
	if err != nil {
		t.Fatal("HAProxy lab pinned image is unavailable locally; the test never pulls images")
	}
	if strings.TrimSpace(string(platform)) != "linux/amd64" {
		t.Fatal("HAProxy lab pinned image is not linux/amd64")
	}

	proxyAddr := us1FreeLoopbackAddr(t)
	statsAddr := us1FreeLoopbackAddr(t)
	configPath := filepath.Join(t.TempDir(), "haproxy.cfg")
	if err := os.WriteFile(configPath, []byte(haproxyLabConfig(proxyAddr, statsAddr, addrA, addrB)), 0o600); err != nil {
		t.Fatal("HAProxy lab configuration write failed")
	}

	suffix := strings.ReplaceAll(payment.NewUUIDv4(), "-", "")
	name := "payment-hub-haproxy-lab-" + runID[:8] + "-" + suffix[:12]

	runCtx, cancelRun := context.WithTimeout(context.Background(), haproxyLabDockerBudget)
	containerID, err := haproxyLabDockerCommand(runCtx, dockerPath,
		"run", "-d", "--name", name,
		"--network", "host",
		"--platform", "linux/amd64",
		"--pull=never",
		"--label", "payment-hub-lab=haproxy-failover",
		"--label", "payment-hub-lab-run="+runID,
		"-v", configPath+":/usr/local/etc/haproxy/haproxy.cfg:ro",
		haproxyLabImage,
	)
	cancelRun()
	if err != nil {
		t.Fatal("HAProxy lab container start failed")
	}
	t.Cleanup(func() {
		cleanupCtx, cancelCleanup := context.WithTimeout(context.Background(), haproxyLabDockerBudget)
		defer cancelCleanup()
		if _, err := haproxyLabDockerCommand(cleanupCtx, dockerPath, "rm", "-f", name); err != nil {
			t.Errorf("HAProxy lab container cleanup failed")
		}
	})
	if strings.TrimSpace(string(containerID)) == "" {
		t.Fatal("HAProxy lab container start returned no container id")
	}
	return proxyAddr, statsAddr
}

func haproxyLabConfig(proxyAddr, statsAddr, addrA, addrB string) string {
	return fmt.Sprintf(`# Read-only lab stats: no "stats admin" directive and loopback-only bind.
global
    maxconn 128

defaults
    mode http
    retries 0
    timeout connect 500ms
    timeout client 2s
    timeout server 2s
    timeout http-request 2s
    timeout check 300ms

frontend payment_hub_proxy
    bind %s
    default_backend %s

backend %s
    balance roundrobin
    option httpchk
    http-check send meth GET uri /readyz ver HTTP/1.1 hdr Host 127.0.0.1
    http-check expect status 200
    default-server inter 300ms fall 2 rise 2
    server %s %s check
    server %s %s check
    http-response set-header %s %%[srv_name]

frontend payment_hub_stats
    bind %s
    mode http
    stats enable
    stats uri /stats
    stats refresh 5s
    stats show-legends
`, proxyAddr, haproxyLabBackendName, haproxyLabBackendName,
		haproxyLabServerA, addrA, haproxyLabServerB, addrB,
		haproxyLabWitnessHeader, statsAddr)
}

func haproxyLabDockerCommand(ctx context.Context, docker string, args ...string) ([]byte, error) {
	command := exec.CommandContext(ctx, docker, args...)
	command.Env = haproxyLabDockerEnvironment()
	command.WaitDelay = 2 * time.Second
	var output bytes.Buffer
	command.Stdout = &output
	command.Stderr = &output
	if err := command.Run(); err != nil {
		return nil, err
	}
	return output.Bytes(), nil
}

func haproxyLabDockerEnvironment() []string {
	env := make([]string, 0, 6)
	for _, name := range []string{
		"PATH", "HOME", "DOCKER_HOST", "DOCKER_CONTEXT", "DOCKER_CONFIG", "XDG_RUNTIME_DIR",
	} {
		if value := os.Getenv(name); value != "" {
			env = append(env, name+"="+value)
		}
	}
	return env
}

func haproxyLabWaitServer(t *testing.T, client *http.Client, statsAddr, server, want string, budget time.Duration, label string) {
	t.Helper()
	deadline := time.Now().Add(budget)
	for {
		states, err := haproxyLabServerStates(client, statsAddr)
		if err == nil && states[server] == want {
			return
		}
		if !time.Now().Before(deadline) {
			t.Fatalf("HAProxy lab %s did not reach %s within %s", label, want, budget)
		}
		time.Sleep(haproxyLabPollInterval)
	}
}

func haproxyLabWaitDown(t *testing.T, client *http.Client, statsAddr string, stopStart time.Time, budget time.Duration) time.Duration {
	t.Helper()
	deadline := time.Now().Add(budget)
	for {
		states, err := haproxyLabServerStates(client, statsAddr)
		if err == nil && states[haproxyLabServerA] == "DOWN" {
			if states[haproxyLabServerB] != "UP" {
				t.Fatal("HAProxy lab hub-b is not UP while hub-a is DOWN")
			}
			return time.Since(stopStart)
		}
		if !time.Now().Before(deadline) {
			t.Fatalf("HAProxy lab did not record hub-a DOWN within %s after the normal stop", budget)
		}
		time.Sleep(haproxyLabPollInterval)
	}
}

func haproxyLabServerStates(client *http.Client, statsAddr string) (map[string]string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), haproxyLabStatsRequestLimit)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+statsAddr+"/stats;csv", nil)
	if err != nil {
		return nil, err
	}
	response, err := client.Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HAProxy lab stats status %d", response.StatusCode)
	}

	scanner := bufio.NewScanner(io.LimitReader(response.Body, 1<<20))
	columns := make(map[string]int)
	states := make(map[string]string)
	headerSeen := false
	for scanner.Scan() {
		line := scanner.Text()
		if strings.HasPrefix(line, "#") {
			line = strings.TrimSpace(strings.TrimPrefix(line, "#"))
			if headerSeen || line == "" {
				continue
			}
			for index, name := range strings.Split(line, ",") {
				columns[name] = index
			}
			for _, required := range []string{"pxname", "svname", "status"} {
				if _, ok := columns[required]; !ok {
					return nil, fmt.Errorf("HAProxy lab stats CSV lacks %s", required)
				}
			}
			headerSeen = true
			continue
		}
		if !headerSeen || line == "" {
			continue
		}
		fields := strings.Split(line, ",")
		if columns["pxname"] >= len(fields) || columns["svname"] >= len(fields) ||
			columns["status"] >= len(fields) {
			continue
		}
		if fields[columns["pxname"]] != haproxyLabBackendName {
			continue
		}
		name := fields[columns["svname"]]
		if name != haproxyLabServerA && name != haproxyLabServerB {
			continue
		}
		states[name] = fields[columns["status"]]
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	if !headerSeen {
		return nil, fmt.Errorf("HAProxy lab stats CSV header is missing")
	}
	return states, nil
}

func haproxyLabCreatePayment(t *testing.T, addr, businessOrderNo string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), us1RequestBudget)
	defer cancel()
	response, body, err := us1PostPayment(ctx, addr, us1APIKey, businessOrderNo, haproxyLabAmount, "CNY")
	if err != nil {
		t.Fatal("HAProxy lab confirmed Mock payment POST failed")
	}
	envelope := us1ParseEnvelope(t, body)
	if envelope.Payment == nil {
		t.Fatal("HAProxy lab confirmed Mock payment response lacks a payment")
	}
	paymentID := envelope.Payment.PaymentID
	us1RequirePaymentResponse(t, response, body, http.StatusCreated, paymentID, businessOrderNo, haproxyLabAmount, "CNY", payment.ResultSucceeded)
	return paymentID
}

func haproxyLabQuery(t *testing.T, proxyAddr, paymentID, businessOrderNo, phase string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), us1RequestBudget)
	defer cancel()
	response, body, err := us1GetByID(ctx, proxyAddr, us1APIKey, paymentID)
	if err != nil {
		t.Fatalf("HAProxy lab %s authenticated GET failed", phase)
	}
	us1RequirePaymentResponse(t, response, body, http.StatusOK, paymentID, businessOrderNo, haproxyLabAmount, "CNY", payment.ResultSucceeded)
	backend := response.Header.Get(haproxyLabWitnessHeader)
	if backend != haproxyLabServerA && backend != haproxyLabServerB {
		t.Fatalf("HAProxy lab %s authenticated GET lacks a known backend witness", phase)
	}
	return backend
}

func haproxyLabRequireNormalStop(t *testing.T, exit harness.Exit) {
	t.Helper()
	if exit.Code != 0 || exit.Signal != 0 || exit.TimedOut || exit.Forced ||
		!exit.Canceled || !exit.Reaped || !exit.OutputComplete || !exit.GroupGone {
		t.Fatal("HAProxy lab hub A did not stop normally through the harness")
	}
}

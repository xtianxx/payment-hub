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
	"encoding/json"
	"errors"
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
	haproxyLabDockerHost    = "unix:///var/run/docker.sock"
	haproxyLabDockerSocket  = "/var/run/docker.sock"
	haproxyLabConfigTarget  = "/usr/local/etc/haproxy/haproxy.cfg"
	haproxyLabBackendName   = "payment_hub_hubs"
	haproxyLabServerA       = "hub-a"
	haproxyLabServerB       = "hub-b"
	haproxyLabWitnessHeader = "X-Payment-Hub-Lab-Backend"

	haproxyLabAmount       = int64(100)
	haproxyLabProxyQueries = 8

	haproxyLabUpBudget          = 15 * time.Second
	haproxyLabDownBudget        = 10 * time.Second
	haproxyLabFinalStateBudget  = 5 * time.Second
	haproxyLabStartupBudget     = 2 * time.Second
	haproxyLabIdentityWindow    = 2 * time.Second
	haproxyLabIdentityPoll      = 100 * time.Millisecond
	haproxyLabPollInterval      = 50 * time.Millisecond
	haproxyLabDockerBudget      = 20 * time.Second
	haproxyLabInspectBudget     = 5 * time.Second
	haproxyLabProcessLifetime   = 180 * time.Second
	haproxyLabStatsRequestLimit = 2 * time.Second
)

type haproxyLabDocker struct {
	path string
	env  []string
}

type haproxyLabContainer struct {
	docker        *haproxyLabDocker
	name          string
	role          string
	runID         string
	id            string
	createStarted bool
}

type haproxyLabProxy struct {
	docker    *haproxyLabDocker
	container *haproxyLabContainer
	proxyAddr string
	statsAddr string
}

type haproxyLabState struct {
	id       string
	name     string
	status   string
	exitCode int
	labels   map[string]string
}

type haproxyLabLabel struct {
	key   string
	value string
}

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

	proxy := haproxyLabStart(t, runID, addrA, addrB)
	statsClient := &http.Client{Timeout: haproxyLabStatsRequestLimit}
	haproxyLabWaitInitialUp(t, statsClient, proxy, haproxyLabUpBudget)

	paymentID := haproxyLabCreatePayment(t, addrA, businessOrderNo)
	order := us2WaitOrderConfirmed(t, pool, clientID, businessOrderNo)
	us1RequireOrderState(t, order, clientID, businessOrderNo, paymentID, haproxyLabAmount, "CNY", payment.ResultSucceeded)

	backends := map[string]int{}
	for index := 0; index < haproxyLabProxyQueries; index++ {
		backend := haproxyLabQuery(t, proxy.proxyAddr, paymentID, businessOrderNo, "initial")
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

	downElapsed := haproxyLabWaitDown(t, statsClient, proxy, stopStart, haproxyLabDownBudget)
	stop := <-stopCh
	if !errors.Is(stop.err, harness.ErrProcess) {
		t.Fatal("HAProxy lab hub A normal stop did not return controlled ErrProcess")
	}
	haproxyLabRequireNormalStop(t, stop.exit)
	t.Logf("HAProxy lab hub A normal stop (harness SIGTERM, not SIGKILL); hub-a DOWN observed after %s",
		downElapsed.Round(time.Millisecond))

	for index := 0; index < haproxyLabProxyQueries; index++ {
		backend := haproxyLabQuery(t, proxy.proxyAddr, paymentID, businessOrderNo, "post-failover")
		if backend != haproxyLabServerB {
			t.Fatalf("HAProxy lab post-failover query reached unexpected backend %q", backend)
		}
	}
	haproxyLabWaitServer(t, statsClient, proxy, haproxyLabServerA, "DOWN", haproxyLabFinalStateBudget, "post-failover hub-a")
	haproxyLabWaitServer(t, statsClient, proxy, haproxyLabServerB, "UP", haproxyLabFinalStateBudget, "post-failover hub-b")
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

func haproxyLabStart(t *testing.T, runID, addrA, addrB string) *haproxyLabProxy {
	t.Helper()
	docker := haproxyLabNewDocker(t)

	inspectCtx, cancelInspect := context.WithTimeout(context.Background(), haproxyLabDockerBudget)
	platform, err := docker.command(inspectCtx,
		"image", "inspect", "--format", "{{.Os}}/{{.Architecture}}", haproxyLabImage)
	detail := haproxyLabDockerFailure(inspectCtx, err)
	cancelInspect()
	if err != nil {
		t.Fatalf("HAProxy lab pinned image is unavailable locally (%s); the test never pulls images", detail)
	}
	if strings.TrimSpace(string(platform)) != "linux/amd64" {
		t.Fatal("HAProxy lab pinned image is not linux/amd64")
	}

	proxyAddr := us1FreeLoopbackAddr(t)
	statsAddr := us1FreeLoopbackAddr(t)
	configDir := t.TempDir()
	if err := os.Chmod(configDir, 0o700); err != nil {
		t.Fatal("HAProxy lab configuration directory permissions failed")
	}
	configPath := filepath.Join(configDir, "haproxy.cfg")
	if strings.ContainsAny(configPath, ",\r\n") {
		t.Fatal("HAProxy lab configuration path is not mount-safe")
	}
	if err := os.WriteFile(configPath, []byte(haproxyLabConfig(proxyAddr, statsAddr, addrA, addrB)), 0o644); err != nil {
		t.Fatal("HAProxy lab configuration write failed")
	}
	// The image runs HAProxy as its non-root haproxy user. The bind-mounted
	// config therefore has to be world-readable even though its host directory
	// stays private; the mount itself remains read-only. Chmod explicitly so
	// the caller's umask cannot turn the file back into 0600.
	if err := os.Chmod(configPath, 0o644); err != nil {
		t.Fatal("HAProxy lab configuration mode failed")
	}

	suffix := strings.ReplaceAll(payment.NewUUIDv4(), "-", "")
	name := "payment-hub-haproxy-lab-" + runID[:8] + "-" + suffix[:12]

	haproxyLabCheckConfig(t, docker, name+"-check", configPath, runID)

	// Register the proxy cleanup only once its create is about to be attempted.
	// An empty id then means "create result uncertain", never "not attempted".
	container := haproxyLabNewContainer(t, docker, name, "proxy", runID)
	proxy := &haproxyLabProxy{
		docker:    docker,
		container: container,
		proxyAddr: proxyAddr,
		statsAddr: statsAddr,
	}
	createArgs := []string{
		"--network", "host",
		"--platform", "linux/amd64",
		"--pull=never",
	}
	createArgs = append(createArgs, haproxyLabConfigMount(configPath)...)
	createArgs = append(createArgs, haproxyLabImage)
	container.id = haproxyLabCreateContainer(t, container, createArgs...)
	haproxyLabStartCreated(t, container)
	haproxyLabRequireRunning(t, proxy)
	return proxy
}

func haproxyLabCheckConfig(t *testing.T, docker *haproxyLabDocker, name, configPath, runID string) {
	t.Helper()
	container := haproxyLabNewContainer(t, docker, name, "preflight", runID)
	createArgs := []string{
		"--network", "none",
		"--platform", "linux/amd64",
		"--pull=never",
		"--entrypoint", "haproxy",
	}
	createArgs = append(createArgs, haproxyLabConfigMount(configPath)...)
	createArgs = append(createArgs, haproxyLabImage, "-c", "-f", haproxyLabConfigTarget)
	container.id = haproxyLabCreateContainer(t, container, createArgs...)

	startCtx, cancelStart := context.WithTimeout(context.Background(), haproxyLabDockerBudget)
	_, startErr := docker.command(startCtx, "start", "-a", container.id)
	startDetail := haproxyLabDockerFailure(startCtx, startErr)
	cancelStart()
	state, err := haproxyLabInspectContainer(container, container.id)
	if err != nil {
		t.Fatalf("HAProxy lab configuration preflight inspect failed")
	}
	if state.status != "exited" || state.exitCode != 0 {
		t.Fatalf("HAProxy lab configuration preflight failed (state=%s exit=%d start=%s)",
			state.status, state.exitCode, startDetail)
	}
}

func haproxyLabNewDocker(t *testing.T) *haproxyLabDocker {
	t.Helper()
	// Reject ambient remote selection outright. DOCKER_CONFIG is replaced by a
	// private empty directory and is not inherited; every command also carries
	// an explicit local --host.
	for _, name := range []string{"DOCKER_HOST", "DOCKER_CONTEXT", "DOCKER_TLS_VERIFY", "DOCKER_CERT_PATH"} {
		if value := os.Getenv(name); value != "" {
			t.Fatalf("HAProxy lab requires the fixed local Docker socket; %s must be empty", name)
		}
	}
	info, err := os.Stat(haproxyLabDockerSocket)
	if err != nil || info.Mode()&os.ModeSocket == 0 {
		t.Fatal("HAProxy lab local Docker Unix socket is unavailable")
	}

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

	configDir := t.TempDir()
	if err := os.Chmod(configDir, 0o700); err != nil {
		t.Fatal("HAProxy lab Docker config directory permissions failed")
	}
	env := make([]string, 0, 3)
	for _, name := range []string{"PATH", "HOME"} {
		if value := os.Getenv(name); value != "" {
			env = append(env, name+"="+value)
		}
	}
	env = append(env, "DOCKER_CONFIG="+configDir)
	return &haproxyLabDocker{path: dockerPath, env: env}
}

func (docker *haproxyLabDocker) command(ctx context.Context, args ...string) ([]byte, error) {
	commandArgs := make([]string, 0, len(args)+2)
	commandArgs = append(commandArgs, "--host", haproxyLabDockerHost)
	commandArgs = append(commandArgs, args...)
	command := exec.CommandContext(ctx, docker.path, commandArgs...)
	command.Env = docker.env
	command.WaitDelay = 2 * time.Second
	var output bytes.Buffer
	command.Stdout = &output
	// Docker warnings and container logs on stderr are never retained or
	// printed; only machine-readable stdout is parsed.
	command.Stderr = io.Discard
	if err := command.Run(); err != nil {
		return nil, err
	}
	return output.Bytes(), nil
}

func haproxyLabNewContainer(t *testing.T, docker *haproxyLabDocker, name, role, runID string) *haproxyLabContainer {
	t.Helper()
	container := &haproxyLabContainer{docker: docker, name: name, role: role, runID: runID}
	// Cleanup is registered before create, so a failed or timed-out create can
	// still be recovered and removed by full identity.
	t.Cleanup(func() { haproxyLabCleanupContainer(t, container) })
	return container
}

func (container *haproxyLabContainer) labels() []haproxyLabLabel {
	return []haproxyLabLabel{
		{key: "payment-hub-lab", value: "haproxy-failover"},
		{key: "payment-hub-lab-run", value: container.runID},
		{key: "payment-hub-lab-container", value: container.name},
		{key: "payment-hub-lab-role", value: container.role},
	}
}

func (container *haproxyLabContainer) labelArgs() []string {
	labels := container.labels()
	args := make([]string, 0, len(labels)*2)
	for _, label := range labels {
		args = append(args, "--label", label.key+"="+label.value)
	}
	return args
}

func (container *haproxyLabContainer) labelFilters() []string {
	labels := container.labels()
	filters := make([]string, 0, len(labels))
	for _, label := range labels {
		filters = append(filters, "label="+label.key+"="+label.value)
	}
	return filters
}

func (container *haproxyLabContainer) labelSummary() string {
	labels := container.labels()
	parts := make([]string, 0, len(labels))
	for _, label := range labels {
		parts = append(parts, label.key+"="+label.value)
	}
	return strings.Join(parts, ",")
}

func haproxyLabCreateContainer(t *testing.T, container *haproxyLabContainer, args ...string) string {
	t.Helper()
	createArgs := []string{"create", "--name", container.name}
	createArgs = append(createArgs, container.labelArgs()...)
	createArgs = append(createArgs, args...)
	container.createStarted = true
	ctx, cancel := context.WithTimeout(context.Background(), haproxyLabDockerBudget)
	output, err := container.docker.command(ctx, createArgs...)
	detail := haproxyLabDockerFailure(ctx, err)
	if err == nil {
		detail = "ambiguous output"
	}
	cancel()
	id := haproxyLabCreatedID(output)
	if err == nil && id != "" {
		return id
	}

	// Without a complete ID, create is uncertain: the daemon may still create
	// the container after the CLI exits. The single cleanup path observes the
	// identity for a bounded window instead of concluding from one empty query.
	t.Fatalf("HAProxy lab container create result is uncertain (%s; name=%s); cleanup will observe its identity",
		detail, container.name)
	return ""
}

func haproxyLabStartCreated(t *testing.T, container *haproxyLabContainer) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), haproxyLabDockerBudget)
	_, err := container.docker.command(ctx, "start", container.id)
	detail := haproxyLabDockerFailure(ctx, err)
	cancel()
	if err != nil {
		state, inspectErr := haproxyLabInspectContainer(container, container.id)
		if inspectErr != nil {
			t.Fatalf("HAProxy lab container start failed (%s; inspect failed)", detail)
		}
		t.Fatalf("HAProxy lab container start failed (%s; state=%s exit=%d)", detail, state.status, state.exitCode)
	}
}

func haproxyLabRequireRunning(t *testing.T, proxy *haproxyLabProxy) {
	t.Helper()
	deadline := time.Now().Add(haproxyLabStartupBudget)
	lastState := "unavailable"
	for {
		state, err := haproxyLabInspectContainer(proxy.container, proxy.container.id)
		if err != nil {
			t.Fatalf("HAProxy lab container inspect failed during startup")
		}
		lastState = fmt.Sprintf("%s/%d", state.status, state.exitCode)
		if state.status == "running" {
			return
		}
		if state.status == "exited" || state.status == "dead" {
			t.Fatalf("HAProxy lab container exited during startup (state=%s)", lastState)
		}
		if !time.Now().Before(deadline) {
			t.Fatalf("HAProxy lab container did not reach running state (state=%s)", lastState)
		}
		time.Sleep(haproxyLabPollInterval)
	}
}

func haproxyLabInspectContainer(container *haproxyLabContainer, id string) (haproxyLabState, error) {
	ctx, cancel := context.WithTimeout(context.Background(), haproxyLabInspectBudget)
	defer cancel()
	output, err := container.docker.command(ctx, "container", "inspect", id)
	if err != nil {
		return haproxyLabState{}, err
	}
	var records []struct {
		ID    string `json:"Id"`
		Name  string `json:"Name"`
		State struct {
			Status   string `json:"Status"`
			ExitCode int    `json:"ExitCode"`
		} `json:"State"`
		Config struct {
			Labels map[string]string `json:"Labels"`
		} `json:"Config"`
	}
	if err := json.Unmarshal(output, &records); err != nil || len(records) != 1 {
		return haproxyLabState{}, fmt.Errorf("HAProxy lab inspect response is invalid")
	}
	record := records[0]
	state := haproxyLabState{
		id:       record.ID,
		name:     strings.TrimPrefix(record.Name, "/"),
		status:   record.State.Status,
		exitCode: record.State.ExitCode,
		labels:   record.Config.Labels,
	}
	if state.id != id || state.name != container.name {
		return haproxyLabState{}, fmt.Errorf("HAProxy lab inspect identity mismatch")
	}
	for _, label := range container.labels() {
		if state.labels[label.key] != label.value {
			return haproxyLabState{}, fmt.Errorf("HAProxy lab inspect label mismatch")
		}
	}
	return state, nil
}

func haproxyLabContainerStateText(proxy *haproxyLabProxy) string {
	state, err := haproxyLabInspectContainer(proxy.container, proxy.container.id)
	if err != nil {
		return "inspect-failed"
	}
	return fmt.Sprintf("%s/%d", state.status, state.exitCode)
}

func haproxyLabContainerIDsByIdentity(container *haproxyLabContainer) ([]string, error) {
	args := []string{"ps", "-a", "--no-trunc", "--format", "{{.ID}}"}
	for _, filter := range container.labelFilters() {
		args = append(args, "--filter", filter)
	}
	return haproxyLabQueryContainerIDs(container.docker, args...)
}

func haproxyLabContainerIDsByID(docker *haproxyLabDocker, id string) ([]string, error) {
	return haproxyLabQueryContainerIDs(docker,
		"ps", "-a", "--no-trunc", "--format", "{{.ID}}", "--filter", "id="+id)
}

func haproxyLabQueryContainerIDs(docker *haproxyLabDocker, args ...string) ([]string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), haproxyLabInspectBudget)
	defer cancel()
	output, err := docker.command(ctx, args...)
	if err != nil {
		return nil, err
	}
	ids := make([]string, 0, 1)
	for _, line := range strings.Split(strings.TrimSpace(string(output)), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if !haproxyLabFullID(line) {
			return nil, fmt.Errorf("HAProxy lab container query returned an invalid id")
		}
		ids = append(ids, line)
	}
	return ids, nil
}

func haproxyLabFullID(value string) bool {
	if len(value) != 64 {
		return false
	}
	for index := 0; index < len(value); index++ {
		c := value[index]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

func haproxyLabCreatedID(output []byte) string {
	found := ""
	for _, line := range strings.Split(strings.TrimSpace(string(output)), "\n") {
		line = strings.TrimSpace(line)
		if !haproxyLabFullID(line) {
			continue
		}
		if found != "" {
			return ""
		}
		found = line
	}
	return found
}

func haproxyLabAwaitContainerID(budget, interval time.Duration, list func() ([]string, error)) (string, error) {
	if budget <= 0 || interval <= 0 || list == nil {
		return "", fmt.Errorf("identity observation is invalid")
	}
	deadline := time.Now().Add(budget)
	for {
		ids, err := list()
		if err != nil {
			return "", fmt.Errorf("identity query failed")
		}
		if len(ids) > 1 {
			return "", fmt.Errorf("identity is ambiguous")
		}
		if len(ids) == 1 {
			if !haproxyLabFullID(ids[0]) {
				return "", fmt.Errorf("identity query returned an invalid id")
			}
			return ids[0], nil
		}
		if !time.Now().Before(deadline) {
			return "", nil
		}
		time.Sleep(interval)
	}
}

func haproxyLabCleanupUnconfirmed(t *testing.T, container *haproxyLabContainer, reason string) {
	t.Helper()
	t.Errorf("HAProxy lab cleanup unconfirmed: %s (name=%s labels=%s)",
		reason, container.name, container.labelSummary())
}

func haproxyLabCleanupContainer(t *testing.T, container *haproxyLabContainer) {
	t.Helper()
	id := container.id
	if id == "" {
		if !container.createStarted {
			return
		}
		observed, err := haproxyLabAwaitContainerID(
			haproxyLabIdentityWindow,
			haproxyLabIdentityPoll,
			func() ([]string, error) { return haproxyLabContainerIDsByIdentity(container) },
		)
		if err != nil {
			haproxyLabCleanupUnconfirmed(t, container, "identity observation failed: "+err.Error())
			return
		}
		if observed == "" {
			haproxyLabCleanupUnconfirmed(t, container,
				fmt.Sprintf("no identity appeared within the %s bounded observation window", haproxyLabIdentityWindow))
			return
		}
		id = observed
		container.id = id
	}

	ids, err := haproxyLabContainerIDsByID(container.docker, id)
	if err != nil {
		haproxyLabCleanupUnconfirmed(t, container, "presence query failed")
		return
	}
	if len(ids) == 0 {
		return
	}
	if len(ids) != 1 || ids[0] != id {
		haproxyLabCleanupUnconfirmed(t, container, "presence identity mismatch")
		return
	}
	if _, err := haproxyLabInspectContainer(container, id); err != nil {
		haproxyLabCleanupUnconfirmed(t, container, "identity verification failed")
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), haproxyLabDockerBudget)
	_, _ = container.docker.command(ctx, "rm", "-f", id)
	cancel()
	ids, queryErr := haproxyLabContainerIDsByID(container.docker, id)
	if queryErr != nil {
		haproxyLabCleanupUnconfirmed(t, container, "post-removal query failed")
		return
	}
	if len(ids) != 0 {
		haproxyLabCleanupUnconfirmed(t, container, "container remains after removal by id")
		return
	}
}

func haproxyLabDockerFailure(ctx context.Context, err error) string {
	if ctx != nil && ctx.Err() != nil {
		return "timeout"
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return fmt.Sprintf("exit=%d", exitErr.ExitCode())
	}
	return "unavailable"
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
    # Start fully down; the test admits traffic only after one snapshot shows both UP.
    default-server init-state fully-down inter 300ms fall 2 rise 2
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

func haproxyLabConfigMount(configPath string) []string {
	return []string{
		"--mount", "type=bind,source=" + configPath + ",target=" + haproxyLabConfigTarget + ",readonly",
	}
}

func haproxyLabWaitInitialUp(t *testing.T, client *http.Client, proxy *haproxyLabProxy, budget time.Duration) {
	t.Helper()
	deadline := time.Now().Add(budget)
	for {
		states, err := haproxyLabServerStates(client, proxy.statsAddr)
		if err == nil && states[haproxyLabServerA] == "UP" && states[haproxyLabServerB] == "UP" {
			return
		}
		if !time.Now().Before(deadline) {
			t.Fatalf("HAProxy lab did not observe hub-a/hub-b UP in one stats snapshot within %s (container state=%s)",
				budget, haproxyLabContainerStateText(proxy))
		}
		time.Sleep(haproxyLabPollInterval)
	}
}

func haproxyLabWaitServer(t *testing.T, client *http.Client, proxy *haproxyLabProxy, server, want string, budget time.Duration, label string) {
	t.Helper()
	deadline := time.Now().Add(budget)
	for {
		states, err := haproxyLabServerStates(client, proxy.statsAddr)
		if err == nil && states[server] == want {
			return
		}
		if !time.Now().Before(deadline) {
			t.Fatalf("HAProxy lab %s did not reach %s within %s (container state=%s)",
				label, want, budget, haproxyLabContainerStateText(proxy))
		}
		time.Sleep(haproxyLabPollInterval)
	}
}

func haproxyLabWaitDown(t *testing.T, client *http.Client, proxy *haproxyLabProxy, stopStart time.Time, budget time.Duration) time.Duration {
	t.Helper()
	deadline := time.Now().Add(budget)
	for {
		states, err := haproxyLabServerStates(client, proxy.statsAddr)
		if err == nil && states[haproxyLabServerA] == "DOWN" {
			if states[haproxyLabServerB] != "UP" {
				t.Fatal("HAProxy lab hub-b is not UP while hub-a is DOWN")
			}
			return time.Since(stopStart)
		}
		if !time.Now().Before(deadline) {
			t.Fatalf("HAProxy lab did not record hub-a DOWN within %s after the normal stop (container state=%s)",
				budget, haproxyLabContainerStateText(proxy))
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
	if exit.Code != 0 || !exit.Canceled || exit.Forced ||
		!exit.Reaped || !exit.OutputComplete || !exit.GroupGone {
		t.Fatal("HAProxy lab hub A did not stop cleanly through the harness")
	}
}

func TestHAProxyLabCreatedID(t *testing.T) {
	id := strings.Repeat("a", 64)
	other := strings.Repeat("b", 64)
	cases := []struct {
		name  string
		input string
		want  string
	}{
		{name: "plain", input: id + "\n", want: id},
		{name: "warning", input: "WARNING: ignored output\n" + id + "\n", want: id},
		{name: "missing", input: "not an id\n", want: ""},
		{name: "short", input: strings.Repeat("a", 63), want: ""},
		{name: "uppercase", input: strings.ToUpper(id), want: ""},
		{name: "ambiguous", input: id + "\n" + other + "\n", want: ""},
	}
	for _, tc := range cases {
		if got := haproxyLabCreatedID([]byte(tc.input)); got != tc.want {
			t.Fatalf("HAProxy lab created id %s mismatch", tc.name)
		}
	}
}

func TestHAProxyLabAwaitContainerID(t *testing.T) {
	id := strings.Repeat("a", 64)
	other := strings.Repeat("b", 64)

	t.Run("delayed appearance", func(t *testing.T) {
		calls := 0
		got, err := haproxyLabAwaitContainerID(500*time.Millisecond, 5*time.Millisecond,
			func() ([]string, error) {
				calls++
				if calls < 3 {
					return nil, nil
				}
				return []string{id}, nil
			})
		if err != nil || got != id || calls < 3 {
			t.Fatal("HAProxy lab identity observation did not wait for a delayed container")
		}
	})

	t.Run("query failure", func(t *testing.T) {
		calls := 0
		got, err := haproxyLabAwaitContainerID(200*time.Millisecond, 5*time.Millisecond,
			func() ([]string, error) {
				calls++
				if calls == 1 {
					return nil, nil
				}
				return nil, errors.New("query failed")
			})
		if err == nil || got != "" || calls != 2 {
			t.Fatal("HAProxy lab identity observation treated a query failure as cleanup success")
		}
	})

	t.Run("bounded empty window", func(t *testing.T) {
		calls := 0
		got, err := haproxyLabAwaitContainerID(200*time.Millisecond, 10*time.Millisecond,
			func() ([]string, error) {
				calls++
				return nil, nil
			})
		if err != nil || got != "" || calls < 2 {
			t.Fatal("HAProxy lab identity observation stopped at the first empty query")
		}
	})

	t.Run("ambiguous identity", func(t *testing.T) {
		got, err := haproxyLabAwaitContainerID(100*time.Millisecond, 5*time.Millisecond,
			func() ([]string, error) {
				return []string{id, other}, nil
			})
		if err == nil || got != "" {
			t.Fatal("HAProxy lab identity observation accepted an ambiguous identity")
		}
	})
}

//go:build integration

package harness

import (
	"bufio"
	"context"
	"io"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"payment-hub/internal/mock"
	"payment-hub/internal/notification"
	"payment-hub/internal/payment"
	"payment-hub/internal/postgres"
)

const (
	takeoverChildMarker = "PAYMENT_HUB_NOTICE_TAKEOVER_CHILD"
	takeoverChildURL    = "PAYMENT_HUB_NOTICE_TAKEOVER_CHILD_URL"
	takeoverChildClient = "PAYMENT_HUB_NOTICE_TAKEOVER_CHILD_CLIENT"
	takeoverChildEntry  = "^TestNotificationWorkerTakeoverChild$"
)

// TestNotificationWorkerTakeoverChild is child-only. It uses the same
// production Worker.Run, real Store, and notification key as A. The test-only
// decorator reports only the first two empty polls and the third post-SIGKILL
// poll; the parent then relies on Wait plus independent database reads.
func TestNotificationWorkerTakeoverChild(t *testing.T) {
	if os.Getenv(takeoverChildMarker) != "1" {
		return // Child-only entry point; the takeover test starts exactly one B.
	}
	endpoint, client := os.Getenv(takeoverChildURL), os.Getenv(takeoverChildClient)
	key := []byte(contentionChildKey)
	if endpoint == "" || client == "" ||
		notification.ValidateDestination(notification.Destination{URL: endpoint, Key: key}) != nil {
		t.Fatal("takeover worker environment unavailable")
	}
	events := os.NewFile(3, "takeover-events")
	gate := os.NewFile(4, "takeover-gates")
	defer events.Close()
	defer gate.Close()

	store := postgres.NewStore(OpenCommittedPostgresPool(t), nil).
		WithNotificationsEnabled(func(id string) bool { return id == client })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	repository := &takeoverRepository{Repository: store, events: events, gate: gate, cancel: cancel}
	worker := notification.NewWorker(repository, func(id string) (notification.Destination, bool) {
		return notification.Destination{URL: endpoint, Key: key}, id == client
	})
	worker.Run(ctx)
	if !repository.confirmed {
		t.Fatal("takeover worker stopped before confirmation")
	}
}

type takeoverRepository struct {
	notification.Repository
	events    *os.File
	gate      *os.File
	cancel    context.CancelFunc
	polls     int
	confirmed bool
}

func (r *takeoverRepository) report(line string) error {
	_, err := io.WriteString(r.events, line+"\n")
	return err
}

func (r *takeoverRepository) waitGate() error {
	var signal [1]byte
	_, err := io.ReadFull(r.gate, signal[:])
	return err
}

func (r *takeoverRepository) RegisterNext(ctx context.Context, now time.Time) (*notification.Attempt, error) {
	r.polls++
	attempt, err := r.Repository.RegisterNext(ctx, now)
	if err != nil {
		r.cancel()
		return nil, err
	}
	if r.polls <= 3 {
		if attempt != nil {
			_ = r.report("unexpected-claim")
			r.cancel()
			return nil, context.Canceled
		}
		line := "poll-empty-before-order"
		switch r.polls {
		case 2:
			line = "poll-empty-a-live"
		case 3:
			line = "poll-empty"
		}
		if err := r.report(line); err != nil {
			r.cancel()
			return nil, err
		}
		if r.polls <= 2 {
			if err := r.waitGate(); err != nil {
				r.cancel()
				return nil, err
			}
		}
		return nil, nil
	}
	return attempt, nil
}

func (r *takeoverRepository) Finish(ctx context.Context, attempt notification.Attempt, outcome notification.Outcome) error {
	err := r.Repository.Finish(ctx, attempt, outcome)
	if err == nil && outcome.Confirmed {
		r.confirmed = true
		r.cancel()
	}
	return err
}

type takeoverChild struct {
	*contentionChild
	gate *os.File
}

func startTakeoverChild(t *testing.T, ctx context.Context, endpoint, client string) *takeoverChild {
	t.Helper()
	binary, err := os.Executable()
	if err != nil {
		t.Fatal("takeover worker binary not available")
	}
	eventsRead, eventsWrite, err := os.Pipe()
	if err != nil {
		t.Fatal("takeover event pipe unavailable")
	}
	gateRead, gateWrite, err := os.Pipe()
	if err != nil {
		_ = eventsRead.Close()
		_ = eventsWrite.Close()
		t.Fatal("takeover gate pipe unavailable")
	}
	cmd := exec.CommandContext(ctx, binary, "-test.run", takeoverChildEntry)
	cmd.Env = append(os.Environ(),
		takeoverChildMarker+"=1",
		takeoverChildURL+"="+endpoint,
		takeoverChildClient+"="+client,
	)
	cmd.ExtraFiles = []*os.File{eventsWrite, gateRead}
	if err := cmd.Start(); err != nil {
		_ = eventsRead.Close()
		_ = eventsWrite.Close()
		_ = gateRead.Close()
		_ = gateWrite.Close()
		t.Fatal("takeover worker could not start")
	}
	_ = eventsWrite.Close()
	_ = gateRead.Close()
	return &takeoverChild{
		contentionChild: &contentionChild{cmd: cmd, events: eventsRead, reader: bufio.NewReader(eventsRead)},
		gate:            gateWrite,
	}
}

func (c *takeoverChild) release(t *testing.T) {
	t.Helper()
	if _, err := c.gate.Write([]byte{1}); err != nil {
		t.Fatal("takeover worker gate unavailable")
	}
}

func reapContentionChild(c *contentionChild) {
	if c == nil {
		return
	}
	if !c.waited {
		_ = c.cmd.Process.Kill()
		_ = c.cmd.Wait()
		c.waited = true
	}
	_ = c.events.Close()
}

func takeoverKilledBySIGKILL(err error) bool {
	exit, ok := err.(*exec.ExitError)
	if !ok || exit.ProcessState.Exited() {
		return false
	}
	status, ok := exit.ProcessState.Sys().(syscall.WaitStatus)
	return ok && status.Signaled() && status.Signal() == syscall.SIGKILL
}

func requireTakeoverPendingBeforeDeadline(t *testing.T, row contentionRow, notificationID string, deadline time.Time, message string) {
	t.Helper()
	if row.id != notificationID || row.attempts != 1 || row.status != "PENDING" ||
		row.finishedAt != nil || row.deadline == nil || !row.deadline.Equal(deadline) ||
		row.nextAt != nil || row.confirmedAt != nil {
		t.Fatal(message)
	}
	if !deadline.After(time.Now()) {
		t.Fatal(message + " after the original deadline")
	}
}

func readTakeoverRegisteredAt(ctx context.Context, db *pgxpool.Pool, paymentID string) (*time.Time, error) {
	var registeredAt *time.Time
	err := db.QueryRow(ctx, `SELECT current_attempt_registered_at
		FROM payment_notifications WHERE payment_order_id=$1`, paymentID).Scan(&registeredAt)
	return registeredAt, err
}

func waitTakeoverRow(t *testing.T, ctx context.Context, db *pgxpool.Pool, paymentID string, ready func(contentionRow) bool) contentionRow {
	t.Helper()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		row, err := readContentionRow(ctx, db, paymentID)
		if err != nil {
			t.Fatal("takeover notification row unavailable")
		}
		if ready(row) {
			return row
		}
		select {
		case <-ctx.Done():
			t.Fatal("takeover notification did not reach the expected state")
		case <-ticker.C:
		}
	}
}

func TestNotificationWorkerTakeoverIntegration(t *testing.T) {
	db := OpenCommittedPostgresPool(t)
	client := "notice-takeover-" + payment.NewUUIDv4()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	t.Cleanup(func() { cleanupNotificationWorkerFixture(t, db, client) })
	store := postgres.NewStore(db, nil).WithNotificationsEnabled(func(id string) bool { return id == client })
	fixture := NewNotificationFixture(t)
	receiver := fixture.Receiver(client, []byte(contentionChildKey))
	server := httptest.NewServer(receiver)
	t.Cleanup(server.Close)

	childB := startTakeoverChild(t, ctx, server.URL+"/notify", client)
	t.Cleanup(func() {
		reapContentionChild(childB.contentionChild)
		_ = childB.gate.Close()
	})
	// B's first event is a real Store poll before the order exists. It then
	// blocks at the poll boundary until A has registered.
	if line := childB.read(t, "the pre-order empty poll"); line != "poll-empty-before-order" {
		t.Fatal("takeover worker B did not observe the pre-order empty poll")
	}

	const orderNo = "takeover-before-send"
	result, err := payment.NewSubmitter(store, store, store, mock.NewChannel(db, nil), ctx).Submit(ctx,
		payment.RequestID(payment.NewUUIDv4()),
		payment.RegisterOrderInput{ClientID: client, BusinessOrderNo: orderNo, Amount: 100, Currency: "CNY"})
	if err != nil || result.Order.Result != payment.ResultSucceeded || result.Order.ConfirmedAt == nil {
		t.Fatal("takeover fixture payment did not reliably confirm")
	}
	paymentID := string(result.Order.ID)
	if err := fixture.BindOrder(ctx, client, orderNo, paymentID); err != nil {
		t.Fatal("takeover fixture order binding failed")
	}

	startRead, startWrite, err := os.Pipe()
	if err != nil {
		t.Fatal("takeover A start gate unavailable")
	}
	sendRead, sendWrite, err := os.Pipe()
	if err != nil {
		_ = startRead.Close()
		_ = startWrite.Close()
		t.Fatal("takeover A send gate unavailable")
	}
	var childA *contentionChild
	t.Cleanup(func() {
		reapContentionChild(childA)
		_ = startWrite.Close()
		_ = sendWrite.Close()
		_ = startRead.Close()
		_ = sendRead.Close()
	})
	childA = startContentionChild(t, ctx, 0, startRead, sendRead, server.URL+"/notify", client)
	if line := childA.read(t, "readiness"); line != "ready" {
		t.Fatal("takeover worker A did not report readiness")
	}
	if err := startWrite.Close(); err != nil {
		t.Fatal("takeover A start gate could not be released")
	}
	claimed := childA.read(t, "registration")
	notificationID := strings.TrimPrefix(claimed, "claimed ")
	if !strings.HasPrefix(claimed, "claimed ") || notificationID == "" {
		t.Fatal("takeover worker A did not register the original notification")
	}

	claim, err := readContentionRow(ctx, db, paymentID)
	if err != nil || claim.deadline == nil {
		t.Fatal("takeover worker A registration is unavailable")
	}
	requireTakeoverPendingBeforeDeadline(t, claim, notificationID, *claim.deadline, "A left an unexpected registration")
	if receiver.Requests() != 0 {
		t.Fatal("takeover worker A sent HTTP before being stopped")
	}

	// Release B's next real poll only after A has registered. B must observe no
	// ready work while A is alive; the parent stops A before its deadline.
	childB.release(t)
	if line := childB.read(t, "the empty poll while A is alive"); line != "poll-empty-a-live" {
		t.Fatal("takeover worker B did not observe no work while A was alive")
	}
	live, err := readContentionRow(ctx, db, paymentID)
	if err != nil {
		t.Fatal("takeover live row unavailable")
	}
	requireTakeoverPendingBeforeDeadline(t, live, notificationID, *claim.deadline, "B changed or settled A's live registration")

	if err := syscall.Kill(childA.cmd.Process.Pid, syscall.SIGKILL); err != nil {
		t.Fatal("takeover worker A could not be SIGKILLed")
	}
	waitErr := childA.cmd.Wait()
	childA.waited = true
	if !takeoverKilledBySIGKILL(waitErr) || ctx.Err() != nil {
		t.Fatal("takeover worker A did not terminate by SIGKILL")
	}

	// The third real empty poll is still before the original deadline. B is not
	// blocked through the backoff interval; after this event it polls freely.
	childB.release(t)
	if line := childB.read(t, "the post-SIGKILL empty poll"); line != "poll-empty" {
		t.Fatal("takeover worker B did not continue its real empty polls")
	}
	afterB, err := readContentionRow(ctx, db, paymentID)
	if err != nil {
		t.Fatal("takeover post-SIGKILL B poll row unavailable")
	}
	requireTakeoverPendingBeforeDeadline(t, afterB, notificationID, *claim.deadline, "B settled or changed the registration before its deadline")
	if receiver.Requests() != 0 {
		t.Fatal("takeover worker B sent HTTP before the deadline")
	}

	settled := waitTakeoverRow(t, ctx, db, paymentID, func(row contentionRow) bool {
		return row.status == "PENDING" && row.attempts == 1 && row.finishedAt != nil
	})
	if settled.id != notificationID || settled.finishedAt == nil || !settled.finishedAt.Equal(*claim.deadline) ||
		settled.deadline == nil || !settled.deadline.Equal(*claim.deadline) ||
		settled.nextAt == nil || !settled.nextAt.Equal(claim.deadline.Add(5*time.Second)) ||
		settled.confirmedAt != nil {
		t.Fatal("takeover abandoned registration did not settle at its original deadline plus five seconds")
	}
	if receiver.Requests() != 0 {
		t.Fatal("takeover settlement sent HTTP")
	}

	waitErr = childB.cmd.Wait()
	childB.waited = true
	if waitErr != nil {
		t.Fatalf("takeover worker B did not exit normally: %v", waitErr)
	}

	final, err := readContentionRow(ctx, db, paymentID)
	if err != nil || final.id != notificationID || final.status != "CONFIRMED" || final.attempts != 2 ||
		final.finishedAt == nil || final.confirmedAt == nil || final.nextAt != nil {
		t.Fatal("takeover second registration did not confirm the original notification")
	}
	secondRegisteredAt, err := readTakeoverRegisteredAt(ctx, db, paymentID)
	if err != nil || secondRegisteredAt == nil || secondRegisteredAt.Before(claim.deadline.Add(5*time.Second)) {
		t.Fatal("takeover second registration started before the original deadline plus five seconds")
	}
	if receiver.Requests() != 1 {
		t.Fatalf("takeover delivery sent %d HTTP requests, want one", receiver.Requests())
	}
	effects, err := fixture.EffectCount(ctx, client, notificationID)
	if err != nil || effects != 1 {
		t.Fatal("takeover delivery did not persist exactly one Mock effect")
	}
	t.Logf("A 登记通知 %s 后未发送并被 SIGKILL；B 在同一配置下于 A 存活时真实 Poll 无任务，"+
		"并在第三次真实空 Poll 时仍早于原截止 %s；B 于原截止结案，PENDING/attempt=1/next=%s；"+
		"第 2 次登记于 %s 接管，B 退出后复核 HTTP=1、Mock效果=1、CONFIRMED",
		notificationID, claim.deadline.Format(time.RFC3339Nano),
		settled.nextAt.Format(time.RFC3339Nano), secondRegisteredAt.Format(time.RFC3339Nano))
}

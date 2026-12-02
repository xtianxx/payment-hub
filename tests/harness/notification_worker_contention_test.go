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
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"payment-hub/internal/mock"
	"payment-hub/internal/notification"
	"payment-hub/internal/payment"
	"payment-hub/internal/postgres"
)

const (
	contentionChildMarker = "PAYMENT_HUB_NOTICE_CONTENTION_CHILD"
	contentionChildURL    = "PAYMENT_HUB_NOTICE_CONTENTION_CHILD_URL"
	contentionChildClient = "PAYMENT_HUB_NOTICE_CONTENTION_CHILD_CLIENT"
	contentionChildKey    = "ephemeral-notification-contention-key"
	contentionChildEntry  = "^TestNotificationContentionChild$"
)

// TestNotificationContentionChild is the child-only helper process entry.
func TestNotificationContentionChild(t *testing.T) {
	if os.Getenv(contentionChildMarker) != "1" {
		return // Child-only entry point; the contention test starts it twice.
	}
	endpoint, client := os.Getenv(contentionChildURL), os.Getenv(contentionChildClient)
	key := []byte(contentionChildKey)
	if endpoint == "" || client == "" || notification.ValidateDestination(notification.Destination{URL: endpoint, Key: key}) != nil {
		t.Fatal("contention worker environment unavailable")
	}
	startGate := os.NewFile(3, "contention-start-gate")
	sendGate := os.NewFile(4, "contention-send-gate")
	events := os.NewFile(5, "contention-events")
	if startGate == nil || sendGate == nil || events == nil {
		t.Fatal("contention worker control pipes unavailable")
	}
	defer startGate.Close()
	defer sendGate.Close()
	defer events.Close()

	store := postgres.NewStore(OpenCommittedPostgresPool(t), nil).WithNotificationsEnabled(func(id string) bool { return id == client })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	repository := &contentionRepository{Repository: store, events: events, sendGate: sendGate, cancel: cancel}
	worker := notification.NewWorker(repository, func(id string) (notification.Destination, bool) {
		return notification.Destination{URL: endpoint, Key: key}, id == client
	})
	if err := repository.report("ready"); err != nil {
		t.Fatal("contention worker could not report readiness")
	}
	if _, err := io.ReadAll(startGate); err != nil {
		t.Fatal("contention worker start gate failed")
	}
	worker.Run(ctx)
	if ctx.Err() != context.Canceled || repository.rounds != 1 {
		t.Fatal("contention worker did not stop after one completed claim")
	}
}

type contentionRepository struct {
	notification.Repository
	events   *os.File
	sendGate *os.File
	cancel   context.CancelFunc
	rounds   int
}

func (r *contentionRepository) report(line string) error {
	_, err := io.WriteString(r.events, line+"\n")
	return err
}

func (r *contentionRepository) RegisterNext(ctx context.Context, now time.Time) (*notification.Attempt, error) {
	r.rounds++
	attempt, err := r.Repository.RegisterNext(ctx, now)
	if err != nil {
		_ = r.report("register-error")
		r.cancel()
		return nil, err
	}
	if attempt == nil {
		err := r.report("no-work")
		r.cancel()
		return nil, err
	}
	if err := r.report("claimed " + attempt.Message.NotificationID); err != nil {
		r.cancel()
		return nil, err
	}
	if _, err := io.ReadAll(r.sendGate); err != nil {
		r.cancel()
		return nil, err
	}
	return attempt, nil
}

func (r *contentionRepository) Finish(ctx context.Context, attempt notification.Attempt, outcome notification.Outcome) error {
	err := r.Repository.Finish(ctx, attempt, outcome)
	r.cancel()
	return err
}

type contentionChild struct {
	index  int
	cmd    *exec.Cmd
	events *os.File
	reader *bufio.Reader
	waited bool
}

func (c *contentionChild) read(t *testing.T, phase string) string {
	t.Helper()
	if err := c.events.SetReadDeadline(time.Now().Add(8 * time.Second)); err != nil {
		t.Fatal("contention event deadline unavailable")
	}
	line, err := c.reader.ReadString('\n')
	if err != nil {
		t.Fatalf("contention worker %d did not report %s", c.index, phase)
	}
	return strings.TrimSuffix(line, "\n")
}

func startContentionChild(t *testing.T, ctx context.Context, index int, startGate, sendGate *os.File, endpoint, client string) *contentionChild {
	t.Helper()
	binary, err := os.Executable()
	if err != nil {
		t.Fatal("contention worker binary not available")
	}
	eventsRead, eventsWrite, err := os.Pipe()
	if err != nil {
		t.Fatal("contention event pipe unavailable")
	}
	cmd := exec.CommandContext(ctx, binary, "-test.run", contentionChildEntry)
	cmd.Env = append(os.Environ(),
		contentionChildMarker+"=1",
		contentionChildURL+"="+endpoint,
		contentionChildClient+"="+client,
	)
	cmd.ExtraFiles = []*os.File{startGate, sendGate, eventsWrite}
	if err := cmd.Start(); err != nil {
		_ = eventsRead.Close()
		_ = eventsWrite.Close()
		t.Fatal("contention worker could not start")
	}
	_ = eventsWrite.Close()
	return &contentionChild{index: index, cmd: cmd, events: eventsRead, reader: bufio.NewReader(eventsRead)}
}

type contentionRow struct {
	id          string
	attempts    int16
	status      string
	finishedAt  *time.Time
	deadline    *time.Time
	nextAt      *time.Time
	confirmedAt *time.Time
}

func readContentionRow(ctx context.Context, db *pgxpool.Pool, paymentID string) (contentionRow, error) {
	var row contentionRow
	err := db.QueryRow(ctx, `SELECT id::text, attempt_count, status, current_attempt_finished_at,
			current_attempt_deadline, next_attempt_at, confirmed_at
		FROM payment_notifications WHERE payment_order_id=$1`, paymentID).Scan(
		&row.id, &row.attempts, &row.status, &row.finishedAt,
		&row.deadline, &row.nextAt, &row.confirmedAt,
	)
	return row, err
}

func TestNotificationWorkerContentionIntegration(t *testing.T) {
	db := OpenCommittedPostgresPool(t)
	client := "notice-contention-" + payment.NewUUIDv4()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	t.Cleanup(func() { cleanupNotificationWorkerFixture(t, db, client) })
	store := postgres.NewStore(db, nil).WithNotificationsEnabled(func(id string) bool { return id == client })
	const orderNo = "contention-single-round"
	result, err := payment.NewSubmitter(store, store, store, mock.NewChannel(db, nil), ctx).Submit(ctx,
		payment.RequestID(payment.NewUUIDv4()),
		payment.RegisterOrderInput{ClientID: client, BusinessOrderNo: orderNo, Amount: 100, Currency: "CNY"})
	if err != nil || result.Order.Result != payment.ResultSucceeded || result.Order.ConfirmedAt == nil {
		t.Fatal("contention fixture payment did not reliably confirm")
	}
	paymentID := string(result.Order.ID)
	fixture := NewNotificationFixture(t)
	if err := fixture.BindOrder(ctx, client, orderNo, paymentID); err != nil {
		t.Fatal("contention fixture order binding failed")
	}
	key := []byte(contentionChildKey)
	receiver := fixture.Receiver(client, key)
	server := httptest.NewServer(receiver)
	defer server.Close()

	startRead, startWrite, err := os.Pipe()
	if err != nil {
		t.Fatal("contention start gate unavailable")
	}
	sendRead, sendWrite, err := os.Pipe()
	if err != nil {
		_ = startRead.Close()
		_ = startWrite.Close()
		t.Fatal("contention send gate unavailable")
	}
	var children []*contentionChild
	t.Cleanup(func() {
		_ = startWrite.Close()
		_ = sendWrite.Close()
		_ = startRead.Close()
		_ = sendRead.Close()
		for _, child := range children {
			if !child.waited {
				_ = child.cmd.Process.Kill()
				_ = child.cmd.Wait()
				child.waited = true
			}
			_ = child.events.Close()
		}
	})
	endpoint := server.URL + "/notify"
	children = append(children, startContentionChild(t, ctx, 0, startRead, sendRead, endpoint, client))
	children = append(children, startContentionChild(t, ctx, 1, startRead, sendRead, endpoint, client))

	for _, child := range children {
		if child.read(t, "readiness") != "ready" {
			t.Fatalf("contention worker %d did not report readiness", child.index)
		}
	}
	before, err := readContentionRow(ctx, db, paymentID)
	if err != nil || before.id == "" || before.attempts != 0 || before.status != "PENDING" ||
		before.finishedAt != nil || before.deadline != nil || before.nextAt != nil || before.confirmedAt != nil {
		t.Fatal("contention notification was not pending with zero registrations at the start gate")
	}
	if receiver.Requests() != 0 {
		t.Fatal("contention notification received HTTP before registration")
	}

	if err := startWrite.Close(); err != nil {
		t.Fatal("contention start gate could not release both workers")
	}

	claimed, claimedID, noWork := -1, "", 0
	for index, child := range children {
		line := child.read(t, "registration result")
		switch {
		case strings.HasPrefix(line, "claimed ") && claimed < 0 && strings.TrimPrefix(line, "claimed ") != "":
			claimed, claimedID = index, strings.TrimPrefix(line, "claimed ")
		case line == "no-work":
			noWork++
		default:
			t.Fatalf("contention worker %d reported an unexpected registration result", index)
		}
	}
	if claimed < 0 || noWork != 1 || claimedID != before.id {
		t.Fatal("contention registration did not produce one claim of the original notification and one no-work")
	}

	claim, err := readContentionRow(ctx, db, paymentID)
	if err != nil || claim.id != before.id || claim.attempts != 1 || claim.status != "PENDING" ||
		claim.finishedAt != nil || claim.deadline == nil || !claim.deadline.After(time.Now()) || claim.nextAt != nil || claim.confirmedAt != nil {
		t.Fatal("contention winner was not pending with a live registration at the HTTP gate")
	}
	if receiver.Requests() != 0 {
		t.Fatal("contention winner sent HTTP before both registrations were observed")
	}

	if err := sendWrite.Close(); err != nil {
		t.Fatal("contention send gate could not release the winner")
	}
	for _, child := range children {
		err := child.cmd.Wait()
		child.waited = true
		if err != nil {
			t.Fatalf("contention worker %d did not exit normally", child.index)
		}
	}

	final, err := readContentionRow(ctx, db, paymentID)
	if err != nil || final.id != before.id || final.status != "CONFIRMED" || final.attempts != 1 || final.finishedAt == nil || final.confirmedAt == nil || final.nextAt != nil {
		t.Fatal("contention confirmation did not persist the expected terminal row")
	}
	if receiver.Requests() != 1 {
		t.Fatalf("contention delivery sent %d HTTP requests, want one", receiver.Requests())
	}
	effects, err := fixture.EffectCount(ctx, client, before.id)
	if err != nil || effects != 1 {
		t.Fatal("contention delivery did not persist exactly one Mock effect")
	}
	t.Log("two workers shared one notification: 1 registration, 1 no-work, 1 HTTP delivery, 1 Mock effect, 1 durable confirmation")
}

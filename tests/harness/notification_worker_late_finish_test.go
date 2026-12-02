//go:build integration

package harness

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"payment-hub/internal/mock"
	"payment-hub/internal/notification"
	"payment-hub/internal/payment"
	"payment-hub/internal/postgres"
)

const (
	lateFinishChildMarker = "PAYMENT_HUB_NOTICE_LATE_FINISH_CHILD"
	lateFinishChildURL    = "PAYMENT_HUB_NOTICE_LATE_FINISH_CHILD_URL"
	lateFinishChildClient = "PAYMENT_HUB_NOTICE_LATE_FINISH_CHILD_CLIENT"
	lateFinishChildEntry  = "^TestNotificationWorkerLateFinishChild$"

	// The ACK is delivered about one second before the persisted deadline.
	lateAckLead = time.Second

	lateFinishStaleError = "postgres: notification attempt is not current"
)

// TestNotificationWorkerLateFinishChild is A's child-only entry. It runs the
// production Worker and Store, receives one valid ACK before the deadline,
// pauses at the real Store.Finish boundary, and reports only the ACK time and
// a fixed applied/stale/unknown status after both ctx checks pass.
func TestNotificationWorkerLateFinishChild(t *testing.T) {
	if os.Getenv(lateFinishChildMarker) != "1" {
		return // Child-only entry point; the integration test starts one A.
	}
	endpoint, client := os.Getenv(lateFinishChildURL), os.Getenv(lateFinishChildClient)
	key := []byte(contentionChildKey)
	if endpoint == "" || client == "" ||
		notification.ValidateDestination(notification.Destination{URL: endpoint, Key: key}) != nil {
		t.Fatal("late-finish worker environment unavailable")
	}
	events, gate := os.NewFile(3, "late-finish-events"), os.NewFile(4, "late-finish-gate")
	if events == nil || gate == nil {
		t.Fatal("late-finish worker control pipes unavailable")
	}
	defer events.Close()
	defer gate.Close()
	store := postgres.NewStore(OpenCommittedPostgresPool(t), nil).
		WithNotificationsEnabled(func(id string) bool { return id == client })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	repository := &lateFinishRepository{Repository: store, events: events, gate: gate, cancel: cancel}
	notification.NewWorker(repository, func(id string) (notification.Destination, bool) {
		return notification.Destination{URL: endpoint, Key: key}, id == client
	}).Run(ctx)
	if repository.claims != 1 || !repository.finished {
		t.Fatal("late-finish worker did not complete exactly one claimed attempt")
	}
}

type lateFinishRepository struct {
	notification.Repository
	events   *os.File
	gate     *os.File
	cancel   context.CancelFunc
	claims   int
	finished bool
}

func (r *lateFinishRepository) report(line string) error {
	_, err := io.WriteString(r.events, line+"\n")
	return err
}

func (r *lateFinishRepository) RegisterNext(ctx context.Context, now time.Time) (*notification.Attempt, error) {
	attempt, err := r.Repository.RegisterNext(ctx, now)
	if err != nil {
		_ = r.report("register-error")
		r.cancel()
		return nil, err
	}
	if attempt == nil {
		return nil, nil
	}
	r.claims++
	if r.claims != 1 {
		_ = r.report("unexpected-claim")
		r.cancel()
		return nil, context.Canceled
	}
	if err := r.report("claimed " + attempt.Message.NotificationID); err != nil {
		r.cancel()
		return nil, err
	}
	return attempt, nil
}

func (r *lateFinishRepository) Finish(ctx context.Context, attempt notification.Attempt, outcome notification.Outcome) error {
	defer r.cancel()
	if !outcome.Confirmed || attempt.Number != 1 || !outcome.FinishedAt.Before(attempt.Deadline) {
		_ = r.report("invalid")
		return fmt.Errorf("late-finish: unexpected attempt outcome")
	}
	if err := r.report("ack " + outcome.FinishedAt.UTC().Format(time.RFC3339Nano)); err != nil {
		return err
	}
	var signal [1]byte
	if _, err := io.ReadFull(r.gate, signal[:]); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		_ = r.report("dead")
		return err
	}
	err := r.Repository.Finish(ctx, attempt, outcome)
	if ctx.Err() != nil {
		_ = r.report("dead")
		return err
	}
	status := "status unknown"
	if err == nil {
		status = "status applied"
	} else if err.Error() == lateFinishStaleError {
		status = "status stale"
	}
	if reportErr := r.report(status); reportErr != nil {
		return err
	}
	r.finished = true
	return err
}

func startLateFinishChild(t *testing.T, ctx context.Context, endpoint, client string) *takeoverChild {
	t.Helper()
	binary, err := os.Executable()
	if err != nil {
		t.Fatal("late-finish worker binary not available")
	}
	eventsRead, eventsWrite, err := os.Pipe()
	if err != nil {
		t.Fatal("late-finish event pipe unavailable")
	}
	gateRead, gateWrite, err := os.Pipe()
	if err != nil {
		_ = eventsRead.Close()
		_ = eventsWrite.Close()
		t.Fatal("late-finish gate pipe unavailable")
	}
	cmd := exec.CommandContext(ctx, binary, "-test.run", lateFinishChildEntry)
	cmd.Env = append(os.Environ(),
		lateFinishChildMarker+"=1",
		lateFinishChildURL+"="+endpoint,
		lateFinishChildClient+"="+client,
	)
	cmd.ExtraFiles = []*os.File{eventsWrite, gateRead}
	if err := cmd.Start(); err != nil {
		_ = eventsRead.Close()
		_ = eventsWrite.Close()
		_ = gateRead.Close()
		_ = gateWrite.Close()
		t.Fatal("late-finish worker could not start")
	}
	_ = eventsWrite.Close()
	_ = gateRead.Close()
	return &takeoverChild{
		contentionChild: &contentionChild{cmd: cmd, events: eventsRead, reader: bufio.NewReader(eventsRead)},
		gate:            gateWrite,
	}
}

func TestNotificationWorkerLateFinishIntegration(t *testing.T) {
	db := OpenCommittedPostgresPool(t)
	client := "notice-late-finish-" + payment.NewUUIDv4()
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()
	t.Cleanup(func() { cleanupNotificationWorkerFixture(t, db, client) })
	store := postgres.NewStore(db, nil).WithNotificationsEnabled(func(id string) bool { return id == client })
	fixture := NewNotificationFixture(t)
	key := []byte(contentionChildKey)
	receiver := fixture.Receiver(client, key)
	// AfterCommit gates only the first valid delivery's ACK; the receipt and
	// effect are already durable, later requests (the retry) pass through.
	ackTarget := make(chan time.Time, 1)
	var firstAck atomic.Bool
	receiver.AfterCommit = func(reqCtx context.Context, _ notification.Message) bool {
		if !firstAck.CompareAndSwap(false, true) {
			return true
		}
		select {
		case target := <-ackTarget:
			if wait := time.Until(target); wait > 0 {
				timer := time.NewTimer(wait)
				defer timer.Stop()
				select {
				case <-timer.C:
				case <-reqCtx.Done():
					return false
				}
			}
			return true
		case <-reqCtx.Done():
			return false
		}
	}
	server := httptest.NewServer(receiver)
	t.Cleanup(server.Close)

	bCtx, stopB := context.WithCancel(ctx)
	defer stopB()
	childB := startTakeoverChild(t, bCtx, server.URL+"/notify", client)
	t.Cleanup(func() {
		reapContentionChild(childB.contentionChild)
		_ = childB.gate.Close()
	})
	// B's first event is a real Store poll strictly before the order exists.
	if line := childB.read(t, "the pre-order empty poll"); line != "poll-empty-before-order" {
		t.Fatal("late-finish worker B did not observe the pre-order empty poll")
	}

	const orderNo = "late-finish-before-deadline"
	result, err := payment.NewSubmitter(store, store, store, mock.NewChannel(db, nil), ctx).Submit(ctx,
		payment.RequestID(payment.NewUUIDv4()),
		payment.RegisterOrderInput{ClientID: client, BusinessOrderNo: orderNo, Amount: 100, Currency: "CNY"})
	if err != nil || result.Order.Result != payment.ResultSucceeded || result.Order.ConfirmedAt == nil {
		t.Fatal("late-finish fixture payment did not reliably confirm")
	}
	paymentID := string(result.Order.ID)
	if err := fixture.BindOrder(ctx, client, orderNo, paymentID); err != nil {
		t.Fatal("late-finish fixture order binding failed")
	}

	childA := startLateFinishChild(t, ctx, server.URL+"/notify", client)
	t.Cleanup(func() {
		reapContentionChild(childA.contentionChild)
		_ = childA.gate.Close()
	})
	claimed := childA.read(t, "registration")
	notificationID := strings.TrimPrefix(claimed, "claimed ")
	if !strings.HasPrefix(claimed, "claimed ") || notificationID == "" {
		t.Fatal("late-finish worker A did not register the original notification")
	}
	first, err := readContentionRow(ctx, db, paymentID)
	if err != nil || first.deadline == nil || first.id != notificationID {
		t.Fatal("late-finish worker A left an unavailable initial registration")
	}
	requireTakeoverPendingBeforeDeadline(t, first, notificationID, *first.deadline, "A left an unexpected initial registration")
	firstDeadline := *first.deadline
	ackTarget <- firstDeadline.Add(-lateAckLead)

	childB.release(t)
	if line := childB.read(t, "the empty poll while A is alive"); line != "poll-empty-a-live" {
		t.Fatal("late-finish worker B did not observe no work while A was alive")
	}
	childB.release(t)
	if line := childB.read(t, "the free empty poll"); line != "poll-empty" {
		t.Fatal("late-finish worker B did not continue its real empty polls")
	}

	ackLine := childA.read(t, "the timely ACK")
	if !strings.HasPrefix(ackLine, "ack ") {
		t.Fatalf("late-finish worker A did not fully receive a valid ACK: %q", ackLine)
	}
	ackAt, err := time.Parse(time.RFC3339Nano, strings.TrimPrefix(ackLine, "ack "))
	if err != nil || !ackAt.Before(firstDeadline) {
		t.Fatalf("late-finish ACK %q was not completed before the persisted deadline %s",
			ackLine, firstDeadline.Format(time.RFC3339Nano))
	}
	paused, err := readContentionRow(ctx, db, paymentID)
	pausedAt := time.Now()
	if err != nil {
		t.Fatal("late-finish paused row unavailable")
	}
	if !pausedAt.Before(firstDeadline) {
		t.Fatalf("late-finish control window lost: paused read completed at %s, not before %s",
			pausedAt.Format(time.RFC3339Nano), firstDeadline.Format(time.RFC3339Nano))
	}
	requireTakeoverPendingBeforeDeadline(t, paused, notificationID, firstDeadline, "A's timely ACK was not still unpersisted at the Finish boundary")

	settled := waitTakeoverRow(t, ctx, db, paymentID, func(row contentionRow) bool {
		return row.status == "PENDING" && row.attempts == 1 && row.finishedAt != nil
	})
	settledAt := time.Now()
	if settled.id != notificationID || settled.finishedAt == nil || !settled.finishedAt.Equal(firstDeadline) ||
		settled.deadline == nil || !settled.deadline.Equal(firstDeadline) ||
		settled.nextAt == nil || !settled.nextAt.Equal(firstDeadline.Add(5*time.Second)) ||
		settled.confirmedAt != nil {
		t.Fatal("B did not settle the abandoned attempt at the original deadline with the 5s backoff")
	}
	// The detached production finish budget is 2s; releasing within 1.5s of
	// the ACK keeps a real slice for Store.Finish (control guard, not a change).
	if cutoff := ackAt.Add(1500 * time.Millisecond); !time.Now().Before(cutoff) {
		t.Fatalf("late-finish control window lost: releasing A at/after %s leaves under 500ms of the fixed 2s finish budget",
			cutoff.Format(time.RFC3339Nano))
	}
	childA.release(t)
	releasedAt := time.Now()
	if !releasedAt.After(*settled.finishedAt) {
		t.Fatal("late-finish A was released before B's durable timeout settlement")
	}

	statusLine := childA.read(t, "the real Finish status")
	waitErrA := childA.cmd.Wait()
	childA.waited = true
	if waitErrA != nil {
		t.Fatalf("late-finish worker A did not exit normally (status=%q): %v", statusLine, waitErrA)
	}

	var (
		finalRow     contentionRow
		wantAttempts int16
		wantRequests int64
	)
	retryNote := "未重投"
	outcome := "旧确认被拒（stale），保留首截止+5s 退避"
	switch statusLine {
	case "status applied":
		// The old timely ACK rewrote B's settled row; shared checks cover the
		// terminal shape and counts.
		finalRow, err = readContentionRow(ctx, db, paymentID)
		if err != nil {
			t.Fatal("late-finish applied row unavailable")
		}
		ackAt = ackAt.UTC().Truncate(time.Microsecond)
		if finalRow.finishedAt == nil || !finalRow.finishedAt.Equal(ackAt) ||
			finalRow.confirmedAt == nil || !finalRow.confirmedAt.Equal(ackAt) {
			t.Fatal("applied status did not persist the old ACK time into the settled row")
		}
		outcome = "旧确认改写已结案行（applied）"
		stopB()
		reapContentionChild(childB.contentionChild)
		wantAttempts, wantRequests = 1, 1
	case "status stale":
		// The old timely ACK was rejected; the row stays at B's deadline
		// settlement until the 5s retry becomes due.
		finalRow, err = readContentionRow(ctx, db, paymentID)
		afterAAt := time.Now()
		retryDueAt := firstDeadline.Add(5 * time.Second)
		if err != nil {
			t.Fatal("late-finish stale row unavailable")
		}
		if !afterAAt.Before(retryDueAt) {
			t.Fatalf("late-finish control window lost: A's result read completed at %s, not before retry due %s",
				afterAAt.Format(time.RFC3339Nano), retryDueAt.Format(time.RFC3339Nano))
		}
		if finalRow.id != notificationID || finalRow.status != "PENDING" || finalRow.attempts != 1 ||
			finalRow.finishedAt == nil || !finalRow.finishedAt.Equal(firstDeadline) ||
			finalRow.deadline == nil || !finalRow.deadline.Equal(firstDeadline) ||
			finalRow.nextAt == nil || !finalRow.nextAt.Equal(retryDueAt) || finalRow.confirmedAt != nil {
			t.Fatal("stale status changed B's settled row or lost the 5s backoff")
		}
		finalRow = waitTakeoverRow(t, ctx, db, paymentID, func(row contentionRow) bool {
			return row.status == "CONFIRMED" && row.attempts == 2
		})
		secondRegisteredAt, err := readTakeoverRegisteredAt(ctx, db, paymentID)
		if err != nil || secondRegisteredAt == nil || secondRegisteredAt.Before(retryDueAt) {
			t.Fatal("late-finish second registration began before the original deadline plus five seconds")
		}
		waitErrB := childB.cmd.Wait()
		childB.waited = true
		if waitErrB != nil {
			t.Fatalf("late-finish worker B did not exit normally after confirmation: %v", waitErrB)
		}
		retryNote = fmt.Sprintf("同 ID 第 2 次登记于 %s（不早于 %s）",
			secondRegisteredAt.Format(time.RFC3339Nano), retryDueAt.Format(time.RFC3339Nano))
		wantAttempts, wantRequests = 2, 2
	default:
		t.Fatalf("late-finish A's real Finish did not return applied/stale under a live context: %q", statusLine)
	}

	if finalRow.id != notificationID || finalRow.status != "CONFIRMED" || finalRow.attempts != wantAttempts ||
		finalRow.finishedAt == nil || finalRow.confirmedAt == nil || finalRow.nextAt != nil {
		t.Fatalf("late-finish terminal row=%+v, want CONFIRMED/attempt=%d/next=nil", finalRow, wantAttempts)
	}
	if requests := receiver.Requests(); requests != wantRequests {
		t.Fatalf("late-finish receiver got %d HTTP requests, want %d", requests, wantRequests)
	}
	if effects, err := fixture.EffectCount(ctx, client, notificationID); err != nil || effects != 1 {
		t.Fatal("late-finish delivery did not keep exactly one Mock effect")
	}
	t.Logf("A 在首截止 %s 前 %s 完整收到有效 ACK 并暂停（读取完成于 %s）；B 以原截止为结案时间（观察于 %s）；"+
		"A 于 %s 放行并在活 ctx 下完成真实 Finish=%s；%s；%s；同 ID 登记 %d 次、HTTP=%d、Mock效果=1、CONFIRMED、无下次",
		firstDeadline.Format(time.RFC3339Nano), firstDeadline.Sub(ackAt).Round(time.Millisecond),
		pausedAt.Format(time.RFC3339Nano), settledAt.Format(time.RFC3339Nano), releasedAt.Format(time.RFC3339Nano),
		strings.TrimPrefix(statusLine, "status "), outcome, retryNote, wantAttempts, wantRequests)
}

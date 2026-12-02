//go:build integration

package harness

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"payment-hub/internal/mock"
	"payment-hub/internal/notification"
	"payment-hub/internal/payment"
	"payment-hub/internal/postgres"
)

type deadlineFixture struct {
	db               *pgxpool.Pool
	store            *postgres.Store
	client, business string
	order            payment.PaymentOrder
	paymentID        string
}

func newDeadlineFixture(t *testing.T, ctx context.Context, business string) *deadlineFixture {
	db := OpenCommittedPostgresPool(t)
	client := "notice-deadline-" + payment.NewUUIDv4()
	t.Cleanup(func() { cleanupNotificationWorkerFixture(t, db, client) })
	store := postgres.NewStore(db, nil).WithNotificationsEnabled(func(id string) bool { return id == client })
	result, err := payment.NewSubmitter(store, store, store, mock.NewChannel(db, nil), ctx).Submit(ctx,
		payment.RequestID(payment.NewUUIDv4()),
		payment.RegisterOrderInput{ClientID: client, BusinessOrderNo: business, Amount: 100, Currency: "CNY"})
	if err != nil || result.Order.Result != payment.ResultSucceeded || result.Order.ConfirmedAt == nil {
		t.Fatal("deadline fixture payment did not reliably confirm")
	}
	f := &deadlineFixture{db: db, store: store, client: client, business: business, order: result.Order, paymentID: string(result.Order.ID)}
	return f
}
func (f *deadlineFixture) seedTwoFailures(t *testing.T, ctx context.Context) {
	now := time.Now().Add(-time.Minute).UTC().Truncate(time.Microsecond)
	for number, next := range []time.Duration{5 * time.Second, 30 * time.Second} {
		attempt, err := f.store.RegisterNext(ctx, now)
		if err != nil || attempt == nil || attempt.Number != number+1 || attempt.Message.PaymentID != f.paymentID {
			t.Fatalf("deadline seed attempt %d was not registered", number+1)
		}
		if err := f.store.Finish(ctx, *attempt, notification.Outcome{FinishedAt: attempt.Deadline, Failure: notification.FailureInvalidAck}); err != nil {
			t.Fatalf("deadline seed attempt %d did not settle", number+1)
		}
		now = attempt.Deadline.Add(next)
	}
}

type deadlineRow struct {
	status    string
	attempts  int
	confirmed bool
}

func readDeadlineRow(ctx context.Context, db *pgxpool.Pool, paymentID string) (deadlineRow, error) {
	var row deadlineRow
	err := db.QueryRow(ctx, `SELECT status, attempt_count, confirmed_at IS NOT NULL
		FROM payment_notifications WHERE payment_order_id=$1`, paymentID).
		Scan(&row.status, &row.attempts, &row.confirmed)
	return row, err
}

type deadlineObservation struct {
	attempt   notification.Attempt
	outcome   notification.Outcome
	remaining time.Duration
	row       deadlineRow
	err       error
}
type deadlineRepository struct {
	notification.Repository
	now      time.Time
	db       *pgxpool.Pool
	payment  string
	observed chan deadlineObservation
	hold     bool
	release  <-chan struct{}
}

func (r *deadlineRepository) RegisterNext(ctx context.Context, _ time.Time) (*notification.Attempt, error) {
	return r.Repository.RegisterNext(ctx, r.now)
}
func (r *deadlineRepository) Finish(ctx context.Context, attempt notification.Attempt, outcome notification.Outcome) error {
	row, err := readDeadlineRow(ctx, r.db, r.payment)
	select {
	case r.observed <- deadlineObservation{attempt, outcome, time.Until(attempt.Deadline), row, err}:
	default:
	}
	if r.hold {
		select {
		case <-r.release:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return r.Repository.Finish(ctx, attempt, outcome)
}

type deadlineReceiver struct {
	late        bool
	key         []byte
	requests    atomic.Int64
	once        sync.Once
	received    chan notification.Message
	prefixAt    atomic.Int64
	cancelledAt chan time.Time
}

func (r *deadlineReceiver) signal(message notification.Message) {
	r.once.Do(func() { r.received <- message })
}
func (r *deadlineReceiver) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	r.requests.Add(1)
	body, err := io.ReadAll(req.Body)
	var message notification.Message
	if err == nil {
		message, err = notification.ParseRequest(body, req.Header.Get(notification.SignatureHeader), r.key)
	}
	if err != nil {
		r.signal(notification.Message{})
		http.Error(w, "invalid notification", http.StatusBadRequest)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	ack := `{"notification_id":"` + message.NotificationID + `"}`
	w.WriteHeader(http.StatusOK)
	if !r.late {
		_, _ = io.WriteString(w, ack)
		r.signal(message)
		return
	}
	_, _ = io.WriteString(w, `{"notification_id":"`)
	flusher, ok := w.(http.Flusher)
	if !ok {
		r.signal(notification.Message{})
		return
	}
	flusher.Flush()
	r.prefixAt.Store(time.Now().UnixNano())
	r.signal(message)
	<-req.Context().Done()
	select {
	case r.cancelledAt <- time.Now():
	default:
	}
	_, _ = io.WriteString(w, message.NotificationID+"\"}")
}
func waitDeadline[T any](t *testing.T, ctx context.Context, channel <-chan T, what string) T {
	select {
	case value := <-channel:
		return value
	case <-ctx.Done():
		t.Fatalf("%s: %v", what, ctx.Err())
	}
	return *new(T)
}
func waitDeadlineRow(t *testing.T, ctx context.Context, db *pgxpool.Pool, paymentID, want string) deadlineRow {
	for {
		row, err := readDeadlineRow(ctx, db, paymentID)
		if err != nil {
			t.Fatal("deadline persistent row is unavailable")
		}
		if row.status == want {
			return row
		}
		select {
		case <-ctx.Done():
			t.Fatalf("deadline notification did not reach %s", want)
		case <-time.After(10 * time.Millisecond):
		}
	}
}
func testNotificationWorkerDeadline(t *testing.T) {
	for _, name := range []string{"timely", "late"} {
		late := name == "late"
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			fixture := newDeadlineFixture(t, ctx, "deadline-"+name)
			fixture.seedTwoFailures(t, ctx)
			key := []byte("ephemeral-deadline-" + name + "-key")
			receiver := &deadlineReceiver{
				late: late, key: key, received: make(chan notification.Message, 1),
				cancelledAt: make(chan time.Time, 1),
			}
			server := httptest.NewServer(receiver)
			defer server.Close()
			release := make(chan struct{})
			var releaseOnce sync.Once
			t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })
			repository := &deadlineRepository{Repository: fixture.store, now: time.Now().Add(-1500 * time.Millisecond).UTC().Truncate(time.Microsecond), db: fixture.db, payment: fixture.paymentID, observed: make(chan deadlineObservation, 1), hold: !late, release: release}
			workerCtx, stop := context.WithCancel(ctx)
			done := make(chan struct{})
			worker := notification.NewWorker(repository, func(id string) (notification.Destination, bool) {
				return notification.Destination{URL: server.URL + "/notify", Key: key}, id == fixture.client
			})
			go func() { worker.Run(workerCtx); close(done) }()
			defer func() { stop(); <-done }()
			message := waitDeadline(t, ctx, receiver.received, "deadline receiver")
			if message.NotificationID == "" || message.PaymentID != fixture.paymentID ||
				message.BusinessOrderNo != fixture.business || message.Result != string(payment.ResultSucceeded) {
				t.Fatal("deadline notification body mismatch")
			}
			observation := waitDeadline(t, ctx, repository.observed, "deadline Finish entry")
			if observation.err != nil || observation.row.status != "PENDING" || observation.row.attempts != 3 || observation.row.confirmed ||
				(!late && (observation.remaining <= 0 || observation.remaining >= notification.AttemptBudget)) {
				t.Fatalf("deadline Finish entry is not pending/timely: row=%+v remaining=%s", observation.row, observation.remaining)
			}
			if late {
				if observation.outcome.Confirmed || observation.outcome.Failure != notification.FailureTimeout ||
					observation.outcome.FinishedAt.Before(observation.attempt.Deadline) {
					t.Fatal("deadline late attempt was accepted or settled early")
				}
				prefixAt := time.Unix(0, receiver.prefixAt.Load())
				cancelledAt := waitDeadline(t, ctx, receiver.cancelledAt, "deadline receiver request cancellation")
				if !prefixAt.Before(observation.attempt.Deadline) || cancelledAt.Before(observation.attempt.Deadline) {
					t.Fatal("deadline late stream did not cross the persisted deadline at cancellation")
				}
			} else {
				if !observation.outcome.Confirmed || !observation.outcome.FinishedAt.Before(observation.attempt.Deadline) {
					t.Fatal("deadline timely acknowledgement was not valid before the persisted deadline")
				}
				timer := time.NewTimer(time.Until(observation.attempt.Deadline) + 10*time.Millisecond)
				defer timer.Stop()
				select {
				case <-timer.C:
				case <-ctx.Done():
					t.Fatal("deadline timer did not fire")
				}
				row, err := readDeadlineRow(ctx, fixture.db, fixture.paymentID)
				if err != nil || row.status != "PENDING" || row.attempts != 3 || row.confirmed {
					t.Fatal("deadline row was not pending after crossing the deadline before release")
				}
				releaseOnce.Do(func() { close(release) })
			}
			want := "CONFIRMED"
			if late {
				want = "EXHAUSTED"
			}
			row := waitDeadlineRow(t, ctx, fixture.db, fixture.paymentID, want)
			if row.attempts != 3 || receiver.requests.Load() != 1 {
				t.Fatalf("deadline terminal row attempts=%d requests=%d, want 3/1", row.attempts, receiver.requests.Load())
			}
			if late && row.confirmed {
				t.Fatal("deadline late row was confirmed")
			}
			if !late && !row.confirmed {
				t.Fatal("deadline timely row did not persist confirmation")
			}
			byID, found, err := fixture.store.FindOrderByID(ctx, fixture.client, fixture.order.ID)
			if err != nil || !found || byID.ID != fixture.order.ID || byID.Result != payment.ResultSucceeded {
				t.Fatal("deadline delivery changed the confirmed payment")
			}
			next, err := fixture.store.RegisterNext(ctx, time.Now().UTC().Add(24*time.Hour))
			if err != nil || next != nil {
				t.Fatal("deadline terminal notification registered a fourth attempt")
			}
			t.Logf("%s: attempt=3 remaining=%s pending_at_finish=true status=%s confirmed=%t requests=%d no_fourth=true payment=SUCCEEDED", name, observation.remaining.Round(time.Millisecond), row.status, row.confirmed, receiver.requests.Load())
		})
	}
}

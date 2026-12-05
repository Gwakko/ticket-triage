//go:build integration

package app

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	blobfs "github.com/Gwakko/ticket-triage/internal/adapter/blobstore/fs"
	"github.com/Gwakko/ticket-triage/internal/adapter/idgen"
	"github.com/Gwakko/ticket-triage/internal/adapter/imaging"
	"github.com/Gwakko/ticket-triage/internal/adapter/postgres"
	"github.com/Gwakko/ticket-triage/internal/config"
	"github.com/Gwakko/ticket-triage/internal/testkit"
	"github.com/Gwakko/ticket-triage/internal/usecase/port"
	"github.com/Gwakko/ticket-triage/internal/usecase/submitticket"
)

func TestMain(m *testing.M) { testkit.Main(m) }

const guard = 20 * time.Second

type fixedRandom float64

func (r fixedRandom) Float64() float64 { return float64(r) }

type workerRig struct {
	pool   *pgxpool.Pool
	url    string
	clock  *testkit.FakeClock
	queue  *postgres.JobQueue
	submit *submitticket.UseCase
	n      int
}

func newWorkerRig(t *testing.T, maxAttempts int) *workerRig {
	t.Helper()
	url := testkit.NewDBURL(t)
	pool, err := pgxpool.New(context.Background(), url)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	blobs, err := blobfs.New(t.TempDir())
	require.NoError(t, err)
	clock := testkit.NewFakeClock(time.Date(2026, 12, 4, 9, 0, 0, 0, time.UTC))
	store := postgres.NewStore(pool)
	return &workerRig{
		pool: pool, url: url, clock: clock, queue: postgres.NewJobQueue(store),
		submit: submitticket.New(submitticket.Deps{
			Tx: store, Blobs: blobs, Images: imaging.Inspector{}, Clock: clock, IDs: idgen.UUIDv7{},
			Config: submitticket.Config{MaxProcessing: 2 * time.Hour, JobMaxAttempts: maxAttempts},
		}),
	}
}

func (r *workerRig) ticket(t *testing.T) uuid.UUID {
	t.Helper()
	return r.ticketWith(t, fmt.Sprintf("ticket %d", r.n+1))
}

func (r *workerRig) ticketWith(t *testing.T, text string) uuid.UUID {
	t.Helper()
	r.n++
	out, err := r.submit.Execute(context.Background(), submitticket.Input{
		Actor:          port.Actor{KeyName: "intake-a", Role: port.RoleIntake},
		IdempotencyKey: fmt.Sprintf("worker-key-%08d", r.n),
		CustomerID:     "cust-1", Channel: "email", Text: text,
	})
	require.NoError(t, err)
	return out.TicketID
}

func (r *workerRig) config(concurrency int, grace time.Duration) config.Config {
	return config.Config{
		DBURL: r.url, DBStatementTimeout: 10 * time.Second, LogLevel: slog.LevelError + 4,
		WorkerConcurrency: concurrency, JobLease: time.Minute, WorkerShutdownGrace: grace,
		Publisher: config.PublisherLog, OutboxPoll: 10 * time.Millisecond,
	}
}

type jobState struct {
	Status   string
	Attempts int
	RunAt    time.Time
	Code     *string
	Token    *uuid.UUID
	Until    *time.Time
}

func (r *workerRig) job(t *testing.T, ticket uuid.UUID) jobState {
	t.Helper()
	var j jobState
	require.NoError(t, r.pool.QueryRow(context.Background(),
		`SELECT status, attempts, run_at, last_error_code, lease_token, lease_until FROM jobs WHERE ticket_id = $1`, ticket).
		Scan(&j.Status, &j.Attempts, &j.RunAt, &j.Code, &j.Token, &j.Until))
	return j
}

func (r *workerRig) eventually(t *testing.T, ticket uuid.UUID, cond func(jobState) bool, msg string) {
	t.Helper()
	require.Eventually(t, func() bool { return cond(r.job(t, ticket)) }, guard, 10*time.Millisecond, msg)
}

// run starts the worker and returns a stop function that cancels it and waits for Run to return.
func (r *workerRig) run(t *testing.T, cfg config.Config, opts ...WorkerOption) (stop func()) {
	t.Helper()
	w, err := BuildWorker(context.Background(), cfg, loadRouting(t, "routing.fake.json"), loadPolicy(t), append([]WorkerOption{WithClock(r.clock), WithRandom(fixedRandom(0.5)), WithoutJobHandler()}, opts...)...)
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- w.Run(ctx) }()
	var once sync.Once
	stop = func() {
		once.Do(func() {
			cancel()
			select {
			case err := <-done:
				require.NoError(t, err)
			case <-time.After(guard):
				t.Fatal("worker did not stop")
			}
		})
	}
	t.Cleanup(stop)
	return stop
}

type handlerFunc func(ctx context.Context, job port.LeasedJob) error

func (f handlerFunc) Handle(ctx context.Context, job port.LeasedJob) error { return f(ctx, job) }

func TestWorker_ProcessesLeasedJobsWithThePluggedHandler(t *testing.T) {
	r := newWorkerRig(t, 5)
	ticket := r.ticket(t)
	seen := make(chan port.LeasedJob, 1)

	stop := r.run(t, r.config(1, time.Second), WithJobHandler(handlerFunc(func(ctx context.Context, job port.LeasedJob) error {
		seen <- job
		ok, err := r.queue.Complete(ctx, job.ID, job.LeaseToken, r.clock.Now())
		if err == nil && !ok {
			err = fmt.Errorf("lease lost")
		}
		return err
	})))

	r.eventually(t, ticket, func(j jobState) bool { return j.Status == "done" }, "job done")
	stop()
	job := <-seen
	require.Equal(t, ticket, job.TicketID)
	require.Equal(t, 1, job.Attempts)
	require.Regexp(t, `^worker:.+:\d+$`, job.LeaseOwner)
}

func TestWorker_CountedFailureIsRescheduledWithDeterministicBackoff(t *testing.T) {
	r := newWorkerRig(t, 5)
	ticket := r.ticket(t)
	failedAt := r.clock.Now()

	r.run(t, r.config(1, time.Second), WithJobHandler(handlerFunc(func(context.Context, port.LeasedJob) error {
		return port.CountedJobFailure("llm_unavailable", nil)
	})))

	r.eventually(t, ticket, func(j jobState) bool { return j.Status == "queued" && j.Attempts == 1 }, "job rescheduled")
	j := r.job(t, ticket)
	require.True(t, failedAt.Add(30*time.Second).Equal(j.RunAt), "backoff(1) = 30 s, jitter factor 1.0 from the fixed random source; got %s", j.RunAt)
	require.Equal(t, "llm_unavailable", *j.Code)
	require.Nil(t, j.Token)
}

func TestWorker_LastCountedAttemptMakesTheJobDead(t *testing.T) {
	r := newWorkerRig(t, 1)
	ticket := r.ticket(t)

	r.run(t, r.config(1, time.Second), WithJobHandler(handlerFunc(func(context.Context, port.LeasedJob) error {
		return port.CountedJobFailure("llm_unavailable", nil)
	})))

	r.eventually(t, ticket, func(j jobState) bool { return j.Status == "dead" }, "job dead")
	require.Equal(t, "llm_unavailable", *r.job(t, ticket).Code)
	var n int
	require.NoError(t, r.pool.QueryRow(context.Background(), `SELECT count(*) FROM audit_log WHERE ticket_id = $1 AND action = 'job.dead'`, ticket).Scan(&n))
	require.Equal(t, 1, n)
}

func TestWorker_UncountedFailureKeepsTheAttemptBudget(t *testing.T) {
	r := newWorkerRig(t, 5)
	ticket := r.ticket(t)
	retryAt := r.clock.Now().Add(10 * time.Minute)

	r.run(t, r.config(1, time.Second), WithJobHandler(handlerFunc(func(context.Context, port.LeasedJob) error {
		return port.UncountedJobFailure("llm_breaker_open", retryAt, nil)
	})))

	want := retryAt.Add(2500 * time.Millisecond) // RetryAt + jitter 0.5 * 5 s
	r.eventually(t, ticket, func(j jobState) bool { return j.Status == "queued" && j.RunAt.Equal(want) }, "job rescheduled")
	require.Equal(t, 0, r.job(t, ticket).Attempts)
}

// Covers: EC-96
func TestWorker_ShutdownAfterTheGraceReleasesTheRunningJob(t *testing.T) {
	r := newWorkerRig(t, 5)
	ticket := r.ticket(t)
	r.clock.Advance(time.Minute) // the release must stamp the current fake time, not the submit time
	inHandler := make(chan struct{})
	cancelled := make(chan error, 1)

	// The stand-in for the fake provider's block_until_cancelled behavior.
	stop := r.run(t, r.config(1, 50*time.Millisecond), WithJobHandler(handlerFunc(func(ctx context.Context, _ port.LeasedJob) error {
		close(inHandler)
		<-ctx.Done()
		cancelled <- context.Cause(ctx)
		return ctx.Err()
	})))
	<-inHandler
	r.eventually(t, ticket, func(j jobState) bool { return j.Status == "running" && j.Attempts == 1 }, "job running")

	stop() // SIGTERM: the grace period of 50 ms expires while the handler is blocked

	require.ErrorContains(t, <-cancelled, "shutdown")
	j := r.job(t, ticket)
	require.Equal(t, "queued", j.Status)
	require.Equal(t, 0, j.Attempts, "the attempt is not counted")
	require.True(t, r.clock.Now().Equal(j.RunAt), "run_at = now, got %s want %s", j.RunAt, r.clock.Now())
	require.Nil(t, j.Token)
	require.Nil(t, j.Until)
}

func TestWorker_ShutdownWaitsForAJobThatFinishesWithinTheGrace(t *testing.T) {
	r := newWorkerRig(t, 5)
	ticket := r.ticket(t)
	inHandler := make(chan struct{})
	finish := make(chan struct{})

	stop := r.run(t, r.config(1, 30*time.Second), WithJobHandler(handlerFunc(func(ctx context.Context, job port.LeasedJob) error {
		close(inHandler)
		<-finish
		_, err := r.queue.Complete(context.WithoutCancel(ctx), job.ID, job.LeaseToken, r.clock.Now())
		return err
	})))
	<-inHandler
	stopped := make(chan struct{})
	go func() { stop(); close(stopped) }()
	close(finish)
	<-stopped

	j := r.job(t, ticket)
	require.Equal(t, "done", j.Status, "the job finished inside the grace period and is not released")
	require.Equal(t, 1, j.Attempts)
}

func TestWorker_RunsConfiguredNumberOfJobsInParallel(t *testing.T) {
	const n = 3
	r := newWorkerRig(t, 5)
	tickets := make([]uuid.UUID, n)
	for i := range tickets {
		tickets[i] = r.ticket(t)
	}
	var arrived sync.WaitGroup
	arrived.Add(n)
	release := make(chan struct{})

	r.run(t, r.config(n, time.Second), WithJobHandler(handlerFunc(func(ctx context.Context, job port.LeasedJob) error {
		arrived.Done()
		<-release // returns only when all three handlers are inside at once
		_, err := r.queue.Complete(ctx, job.ID, job.LeaseToken, r.clock.Now())
		return err
	})))
	allIn := make(chan struct{})
	go func() { arrived.Wait(); close(allIn) }()
	select {
	case <-allIn:
	case <-time.After(guard):
		t.Fatal("jobs did not run in parallel")
	}
	close(release)
	for _, tk := range tickets {
		r.eventually(t, tk, func(j jobState) bool { return j.Status == "done" }, "job done")
	}
}

func TestWorker_KeepsTheLeaseAliveWhileTheHandlerRuns(t *testing.T) {
	r := newWorkerRig(t, 5)
	ticket := r.ticket(t)
	cfg := r.config(1, time.Second)
	cfg.JobLease = 60 * time.Millisecond // renewal every 20 ms of real time
	inHandler := make(chan struct{})
	finish := make(chan struct{})

	r.run(t, cfg, WithJobHandler(handlerFunc(func(ctx context.Context, job port.LeasedJob) error {
		close(inHandler)
		<-finish
		_, err := r.queue.Complete(ctx, job.ID, job.LeaseToken, r.clock.Now())
		return err
	})))
	<-inHandler
	r.clock.Advance(time.Hour)
	want := r.clock.Now().Add(cfg.JobLease)
	r.eventually(t, ticket, func(j jobState) bool { return j.Until != nil && !j.Until.Before(want) }, "lease_until follows the clock")
	close(finish)
	r.eventually(t, ticket, func(j jobState) bool { return j.Status == "done" }, "job done")
}

func TestWorker_WithoutAHandlerLeasesNothing(t *testing.T) {
	r := newWorkerRig(t, 5)
	ticket := r.ticket(t)

	stop := r.run(t, r.config(2, time.Second))
	stop()

	j := r.job(t, ticket)
	require.Equal(t, "queued", j.Status)
	require.Equal(t, 0, j.Attempts)
}

// capturePublisher records the events it receives.
type capturePublisher struct {
	mu     sync.Mutex
	events []port.Event
}

func (c *capturePublisher) Publish(_ context.Context, e port.Event) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.events = append(c.events, e)
	return nil
}

func (c *capturePublisher) types() map[string]int {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := map[string]int{}
	for _, e := range c.events {
		out[e.Type]++
	}
	return out
}

// The relay goroutine of BuildWorker runs even without a job handler and marks events published at the fake time.
func TestWorker_RelaysOutboxEventsWithoutAJobHandler(t *testing.T) {
	r := newWorkerRig(t, 5)
	ticket := r.ticket(t)
	pub := &capturePublisher{}
	publishedAt := r.clock.Now()

	stop := r.run(t, r.config(1, time.Second), WithPublisher(pub))

	require.Eventually(t, func() bool {
		var n int
		require.NoError(t, r.pool.QueryRow(context.Background(), `SELECT count(*) FROM outbox WHERE published_at IS NOT NULL`).Scan(&n))
		return n == 1
	}, guard, 10*time.Millisecond, "event published")
	stop()
	require.Equal(t, map[string]int{"ticket.received": 1}, pub.types())
	var got time.Time
	require.NoError(t, r.pool.QueryRow(context.Background(), `SELECT published_at FROM outbox WHERE aggregate_id = $1`, ticket).Scan(&got))
	require.True(t, publishedAt.Equal(got), "published_at comes from the Clock: %s", got)
}

// The default job handler decides a ticket end to end: classification on the fake provider, the
// shipped policy, the decision, and the outbox events published by the relay.
func TestWorker_DefaultHandlerDecidesATicketAndTheRelayPublishesItsEvents(t *testing.T) {
	r := newWorkerRig(t, 5)
	id := r.ticketWith(t, "Where is my order A-100234? It is late.")
	cfg := r.config(1, time.Second)
	cfg.TokenBudgetPerTicket, cfg.LLMMaxTextRunes = 100000, 12000
	rec := &recordingPublisher{}
	w, err := BuildWorker(context.Background(), cfg, loadRouting(t, "routing.fake.json"), loadPolicy(t),
		WithClock(r.clock), WithRandom(fixedRandom(0.5)), WithPublisher(rec))
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- w.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		require.NoError(t, <-done)
	})

	r.eventually(t, id, func(j jobState) bool { return j.Status == "done" }, "job done")

	var status, outcome string
	require.NoError(t, r.pool.QueryRow(context.Background(), `SELECT status FROM tickets WHERE id = $1`, id).Scan(&status))
	require.NoError(t, r.pool.QueryRow(context.Background(), `SELECT outcome FROM decisions WHERE ticket_id = $1`, id).Scan(&outcome))
	require.Equal(t, "auto_handled", status)
	require.Equal(t, "auto_handle", outcome)
	require.Eventually(t, func() bool { return rec.has("ticket.classified") && rec.has("ticket.auto_handled") },
		guard, 10*time.Millisecond, "the relay publishes the finalization events")
}

type recordingPublisher struct {
	mu    sync.Mutex
	types []string
}

func (p *recordingPublisher) Publish(_ context.Context, e port.Event) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.types = append(p.types, e.Type)
	return nil
}

func (p *recordingPublisher) has(typ string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, t := range p.types {
		if t == typ {
			return true
		}
	}
	return false
}

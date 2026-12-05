package jobrunner_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/Gwakko/ticket-triage/internal/testkit"
	"github.com/Gwakko/ticket-triage/internal/usecase/jobrunner"
	"github.com/Gwakko/ticket-triage/internal/usecase/port"
)

const guard = 10 * time.Second // upper bound of a wait for a test event; never reached when the test passes

var t0 = time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)

func job(attempts, maxAttempts int) port.LeasedJob {
	return port.LeasedJob{ID: uuid.UUID{0: 1}, TicketID: uuid.UUID{0: 2}, Kind: "process_ticket", Attempts: attempts, MaxAttempts: maxAttempts}
}

type rig struct {
	q      *fakeQueue
	timers *timers
	clock  *testkit.FakeClock
}

func start(t *testing.T, q *fakeQueue, h port.JobHandler, rnd port.Random, c jobrunner.Config) (*rig, context.CancelFunc, <-chan error) {
	t.Helper()
	return startWithMetrics(t, q, h, rnd, c, nil)
}

func startWithMetrics(t *testing.T, q *fakeQueue, h port.JobHandler, rnd port.Random, c jobrunner.Config, m port.Metrics) (*rig, context.CancelFunc, <-chan error) {
	t.Helper()
	r := &rig{q: q, timers: newTimers(), clock: testkit.NewFakeClock(t0)}
	if c.Lease == 0 {
		c.Lease = 3 * time.Second // renewal period 1s
	}
	c.Owner = "worker:test:1"
	runner := jobrunner.New(jobrunner.Deps{Queue: q, Handler: h, Clock: r.clock, IDs: &seqIDs{}, Rand: rnd, After: r.timers.After, Metrics: m}, c)
	ctx, cancel := context.WithCancel(context.Background())
	errc := make(chan error, 1)
	go func() { errc <- runner.Run(ctx) }()
	t.Cleanup(cancel)
	return r, cancel, errc
}

func waitEvent(t *testing.T, q *fakeQueue, want string) {
	t.Helper()
	deadline := time.After(guard)
	for {
		select {
		case ev := <-q.events:
			if ev == want {
				return
			}
		case <-deadline:
			t.Fatalf("timed out waiting for queue event %q", want)
		}
	}
}

func stop(t *testing.T, cancel context.CancelFunc, errc <-chan error) {
	t.Helper()
	cancel()
	select {
	case err := <-errc:
		require.NoError(t, err)
	case <-time.After(guard):
		t.Fatal("Run did not return")
	}
}

func TestBackoff_FollowsTheSpecSequence(t *testing.T) {
	// 03 section 5.3: 30 s, 2 min, 8 min, 30 min, then capped, times a factor in [0.8, 1.2).
	mid := fixedRand(0.5) // factor 1.0
	for attempts, want := range map[int]time.Duration{
		1: 30 * time.Second, 2: 2 * time.Minute, 3: 8 * time.Minute, 4: 30 * time.Minute, 5: 30 * time.Minute, 9: 30 * time.Minute,
	} {
		require.Equal(t, want, jobrunner.Backoff(attempts, mid), "attempts=%d", attempts)
	}
	require.Equal(t, 24*time.Second, jobrunner.Backoff(1, fixedRand(0)), "lower bound 0.8 * 30 s")
	require.Equal(t, 36*time.Minute, jobrunner.Backoff(7, fixedRand(1)), "upper bound 1.2 * 30 min")
	require.Equal(t, 30*time.Second, jobrunner.Backoff(0, mid), "attempts below 1 count as the first")
}

func TestJitter_StaysWithinFiveSeconds(t *testing.T) {
	require.Equal(t, time.Duration(0), jobrunner.Jitter(fixedRand(0)))
	require.Equal(t, 2500*time.Millisecond, jobrunner.Jitter(fixedRand(0.5)))
	require.Less(t, jobrunner.Jitter(fixedRand(0.999999)), 5*time.Second)
}

func TestRunner_LeaseUsesClockAndOwner(t *testing.T) {
	q := newFakeQueue(job(1, 5))
	done := make(chan struct{})
	r, cancel, errc := start(t, q, handlerFunc(func(context.Context, port.LeasedJob) error {
		close(done)
		return nil
	}), fixedRand(0.5), jobrunner.Config{Concurrency: 1})
	<-done
	stop(t, cancel, errc)

	require.NotEmpty(t, q.leases)
	require.Equal(t, port.LeaseParams{Owner: "worker:test:1", Token: q.leases[0].Token, Now: t0, LeaseUntil: t0.Add(3 * time.Second)}, q.leases[0])
	require.NotEqual(t, uuid.Nil, q.leases[0].Token)
	require.Empty(t, q.reschedules, "a handler that returns nil finishes the job itself")
	_ = r
}

func TestRunner_CountedFailureIsRescheduledWithBackoff(t *testing.T) {
	q := newFakeQueue(job(2, 5))
	boom := errors.New("storage failure")
	r, cancel, errc := start(t, q, handlerFunc(func(context.Context, port.LeasedJob) error { return boom }),
		fixedRand(0.5), jobrunner.Config{Concurrency: 1})
	waitEvent(t, q, "reschedule")
	stop(t, cancel, errc)

	require.Len(t, q.reschedules, 1)
	p := q.reschedules[0]
	require.False(t, p.Uncounted)
	require.Equal(t, port.JobCodeFailed, p.ErrorCode)
	require.Equal(t, t0.Add(2*time.Minute), p.RunAt, "backoff(2) with factor 1.0 is 2 min")
	require.Equal(t, t0, p.Now)
	_ = r
}

func TestRunner_UncountedFailureWaitsForRetryAtPlusJitter(t *testing.T) {
	q := newFakeQueue(job(1, 5))
	retryAt := t0.Add(90 * time.Second)
	_, cancel, errc := start(t, q, handlerFunc(func(context.Context, port.LeasedJob) error {
		return port.UncountedJobFailure("llm_breaker_open", retryAt, errors.New("breaker open"))
	}), fixedRand(0.5), jobrunner.Config{Concurrency: 1})
	waitEvent(t, q, "reschedule")
	stop(t, cancel, errc)

	p := q.reschedules[0]
	require.True(t, p.Uncounted)
	require.Equal(t, "llm_breaker_open", p.ErrorCode)
	require.Equal(t, retryAt.Add(2500*time.Millisecond), p.RunAt, "RetryAt + jitter(0..5 s), here 2.5 s")
}

func TestRunner_LastCountedAttemptEndsTheJob(t *testing.T) {
	t.Run("marked dead without an exhauster", func(t *testing.T) {
		q := newFakeQueue(job(5, 5))
		_, cancel, errc := start(t, q, handlerFunc(func(context.Context, port.LeasedJob) error {
			return port.CountedJobFailure("llm_unavailable", nil)
		}), fixedRand(0.5), jobrunner.Config{Concurrency: 1})
		waitEvent(t, q, "dead")
		stop(t, cancel, errc)
		require.Equal(t, []string{"llm_unavailable"}, q.dead)
		require.Empty(t, q.reschedules)
	})
	t.Run("handed to the exhauster", func(t *testing.T) {
		q := newFakeQueue(job(5, 5))
		h := exhauster{
			handlerFunc: func(context.Context, port.LeasedJob) error { return errors.New("db down") },
			codes:       make(chan string, 1),
		}
		_, cancel, errc := start(t, q, h, fixedRand(0.5), jobrunner.Config{Concurrency: 1})
		select {
		case code := <-h.codes:
			require.Equal(t, port.JobCodeFailed, code)
		case <-time.After(guard):
			t.Fatal("exhauster was not called")
		}
		stop(t, cancel, errc)
		require.Empty(t, q.dead)
		require.Empty(t, q.reschedules)
	})
	t.Run("uncounted failure on the last attempt is still rescheduled", func(t *testing.T) {
		q := newFakeQueue(job(5, 5))
		_, cancel, errc := start(t, q, handlerFunc(func(context.Context, port.LeasedJob) error {
			return port.UncountedJobFailure("llm_breaker_open", t0, nil)
		}), fixedRand(0), jobrunner.Config{Concurrency: 1})
		waitEvent(t, q, "reschedule")
		stop(t, cancel, errc)
		require.Empty(t, q.dead)
	})
}

func TestRunner_PanicIsACountedFailure(t *testing.T) {
	q := newFakeQueue(job(1, 5))
	_, cancel, errc := start(t, q, handlerFunc(func(context.Context, port.LeasedJob) error { panic("boom") }),
		fixedRand(0.5), jobrunner.Config{Concurrency: 1})
	waitEvent(t, q, "reschedule")
	stop(t, cancel, errc)
	require.Equal(t, port.JobCodeFailed, q.reschedules[0].ErrorCode)
	require.False(t, q.reschedules[0].Uncounted)
}

func TestRunner_RenewsTheLeaseAndStopsWhenItIsLost(t *testing.T) {
	q := newFakeQueue(job(1, 5))
	inHandler := make(chan struct{})
	handlerCtxErr := make(chan error, 1)
	r, cancel, errc := start(t, q, handlerFunc(func(ctx context.Context, _ port.LeasedJob) error {
		close(inHandler)
		<-ctx.Done()
		handlerCtxErr <- context.Cause(ctx)
		return ctx.Err()
	}), fixedRand(0.5), jobrunner.Config{Concurrency: 1})
	r.timers.hold(time.Second) // lease 3 s -> renewal every 1 s
	<-inHandler

	r.clock.Advance(time.Second)
	r.timers.fire(time.Second)
	waitEvent(t, q, "extend")
	require.Equal(t, []time.Time{t0.Add(time.Second).Add(3 * time.Second)}, q.extends, "now + lease")

	q.mu.Lock()
	q.extendOK = false // another worker took the job
	q.mu.Unlock()
	r.timers.fire(time.Second)
	select {
	case cause := <-handlerCtxErr:
		require.ErrorContains(t, cause, "lease lost")
	case <-time.After(guard):
		t.Fatal("handler context was not cancelled")
	}
	stop(t, cancel, errc)
	require.Empty(t, q.reschedules, "a worker that lost the lease must not touch the job")
	require.Empty(t, q.releases)
	require.Empty(t, q.dead)
}

func TestRunner_IdlePollingGrowsAndResets(t *testing.T) {
	q := newFakeQueue()
	tm := newTimers()
	tm.auto = true
	runner := jobrunner.New(jobrunner.Deps{
		Queue: q, Clock: testkit.NewFakeClock(t0), IDs: &seqIDs{}, Rand: fixedRand(0), After: tm.After,
		Handler: handlerFunc(func(context.Context, port.LeasedJob) error { return nil }),
	}, jobrunner.Config{Concurrency: 1, Lease: time.Minute})
	ctx, cancel := context.WithCancel(context.Background())
	tm.onCall = func(n int) {
		if n == 8 {
			cancel()
		}
	}
	require.NoError(t, runner.Run(ctx))
	require.Equal(t, []time.Duration{
		200 * time.Millisecond, 400 * time.Millisecond, 800 * time.Millisecond, 1600 * time.Millisecond,
		3200 * time.Millisecond, 5 * time.Second, 5 * time.Second, 5 * time.Second,
	}, tm.recorded()[:8], "200 ms doubling up to 5 s")
}

func TestRunner_RunsUpToConcurrencyJobsAtOnce(t *testing.T) {
	const n = 3
	jobs := make([]port.LeasedJob, n)
	for i := range jobs {
		jobs[i] = job(1, 5)
		jobs[i].ID = uuid.UUID{0: byte(10 + i)}
	}
	q := newFakeQueue(jobs...)
	var arrived sync.WaitGroup
	arrived.Add(n)
	release := make(chan struct{})
	_, cancel, errc := start(t, q, handlerFunc(func(context.Context, port.LeasedJob) error {
		arrived.Done()
		<-release
		return nil
	}), fixedRand(0.5), jobrunner.Config{Concurrency: n})
	allIn := make(chan struct{})
	go func() { arrived.Wait(); close(allIn) }()
	select {
	case <-allIn: // all three handlers are inside at the same time
	case <-time.After(guard):
		t.Fatal("jobs did not run in parallel")
	}
	close(release)
	stop(t, cancel, errc)
}

func TestRunner_ShutdownLetsJobsFinishWithinTheGrace(t *testing.T) {
	q := newFakeQueue(job(1, 5))
	inHandler := make(chan struct{})
	finish := make(chan struct{})
	_, cancel, errc := start(t, q, handlerFunc(func(ctx context.Context, _ port.LeasedJob) error {
		close(inHandler)
		<-finish
		return ctx.Err() // nil: the grace period has not expired
	}), fixedRand(0.5), jobrunner.Config{Concurrency: 1, ShutdownGrace: 30 * time.Second})
	<-inHandler
	cancel() // SIGTERM
	close(finish)
	select {
	case err := <-errc:
		require.NoError(t, err)
	case <-time.After(guard):
		t.Fatal("Run did not return")
	}
	require.Empty(t, q.releases, "a job that finished in time is not released")
	require.Empty(t, q.reschedules)
}

func TestRunner_ShutdownReleasesJobsAfterTheGrace(t *testing.T) {
	q := newFakeQueue(job(1, 5))
	inHandler := make(chan struct{})
	handlerErr := make(chan error, 1)
	r, cancel, errc := start(t, q, handlerFunc(func(ctx context.Context, _ port.LeasedJob) error {
		close(inHandler)
		<-ctx.Done()
		handlerErr <- context.Cause(ctx)
		return ctx.Err()
	}), fixedRand(0.5), jobrunner.Config{Concurrency: 1, ShutdownGrace: 30 * time.Second})
	r.timers.hold(30 * time.Second)
	<-inHandler
	cancel() // SIGTERM; the handler keeps running for the grace period
	select {
	case err := <-handlerErr:
		t.Fatalf("handler context cancelled before the grace expired: %v", err)
	case err := <-errc:
		t.Fatalf("Run returned before the grace expired: %v", err)
	default:
	}
	r.timers.fire(30 * time.Second) // grace expired
	select {
	case err := <-errc:
		require.NoError(t, err)
	case <-time.After(guard):
		t.Fatal("Run did not return")
	}
	require.ErrorContains(t, <-handlerErr, "shutdown")
	require.Len(t, q.releases, 1)
	require.Empty(t, q.reschedules, "shutdown is a release, not a retry with backoff")
	require.Empty(t, q.dead)
}

// jobCounter records the results reported to tt_jobs_total.
type jobCounter struct {
	port.Telemetry
	mu      sync.Mutex
	results []string
}

func (c *jobCounter) Job(result string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.results = append(c.results, result)
}

func (c *jobCounter) got() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.results...)
}

func newJobCounter() *jobCounter { return &jobCounter{Telemetry: port.NopTelemetry()} }

func TestRunner_CountsRetryDeadAndLeaseLostButNotWhatTheHandlerEnds(t *testing.T) {
	t.Run("a failed attempt that is rescheduled is a retry", func(t *testing.T) {
		q, m := newFakeQueue(job(2, 5)), newJobCounter()
		_, cancel, errc := startWithMetrics(t, q, handlerFunc(func(context.Context, port.LeasedJob) error { return errors.New("boom") }),
			fixedRand(0.5), jobrunner.Config{Concurrency: 1}, m)
		waitEvent(t, q, "reschedule")
		stop(t, cancel, errc)
		require.Equal(t, []string{"retry"}, m.got())
	})
	t.Run("the last attempt marked dead by the runner is dead", func(t *testing.T) {
		q, m := newFakeQueue(job(5, 5)), newJobCounter()
		_, cancel, errc := startWithMetrics(t, q, handlerFunc(func(context.Context, port.LeasedJob) error {
			return port.CountedJobFailure("llm_unavailable", nil)
		}), fixedRand(0.5), jobrunner.Config{Concurrency: 1}, m)
		waitEvent(t, q, "dead")
		stop(t, cancel, errc)
		require.Equal(t, []string{"dead"}, m.got())
	})
	t.Run("a handler that ends the job itself leaves the count to the handler", func(t *testing.T) {
		q, m := newFakeQueue(job(1, 5)), newJobCounter()
		done := make(chan struct{})
		_, cancel, errc := startWithMetrics(t, q, handlerFunc(func(context.Context, port.LeasedJob) error {
			defer close(done)
			return nil
		}), fixedRand(0.5), jobrunner.Config{Concurrency: 1}, m)
		<-done
		stop(t, cancel, errc)
		require.Empty(t, m.got())
	})
}

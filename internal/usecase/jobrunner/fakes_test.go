package jobrunner_test

import (
	"context"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/Gwakko/ticket-triage/internal/usecase/port"
)

// fixedRand always returns the same value.
type fixedRand float64

func (r fixedRand) Float64() float64 { return float64(r) }

// seqIDs hands out distinct ids.
type seqIDs struct {
	mu sync.Mutex
	n  byte
}

func (s *seqIDs) NewID() (uuid.UUID, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.n++
	return uuid.UUID{15: s.n}, nil
}

// timers is the injected After. Durations registered with manual() block until fire(); every other
// duration is recorded and fires immediately when auto is set, or never.
type timers struct {
	mu     sync.Mutex
	manual map[time.Duration]chan time.Time
	auto   bool
	calls  []time.Duration
	onCall func(n int) // called without the lock after each recorded automatic call
}

func newTimers() *timers { return &timers{manual: map[time.Duration]chan time.Time{}} }

func (t *timers) hold(d time.Duration) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.manual[d] = make(chan time.Time)
}

func (t *timers) fire(d time.Duration) {
	t.mu.Lock()
	ch := t.manual[d]
	t.mu.Unlock()
	ch <- time.Time{}
}

func (t *timers) After(d time.Duration) <-chan time.Time {
	t.mu.Lock()
	if ch, ok := t.manual[d]; ok {
		t.mu.Unlock()
		return ch
	}
	t.calls = append(t.calls, d)
	n := len(t.calls)
	auto, onCall := t.auto, t.onCall
	t.mu.Unlock()
	ch := make(chan time.Time, 1)
	if auto {
		ch <- time.Time{}
	}
	if onCall != nil {
		onCall(n)
	}
	return ch
}

func (t *timers) recorded() []time.Duration {
	t.mu.Lock()
	defer t.mu.Unlock()
	return append([]time.Duration(nil), t.calls...)
}

// fakeQueue is a scripted port.JobQueue.
type fakeQueue struct {
	mu   sync.Mutex
	jobs []port.LeasedJob // handed out in order, then "no job"

	extendOK bool // result of Extend

	leases      []port.LeaseParams
	extends     []time.Time
	reschedules []port.RescheduleParams
	releases    []uuid.UUID
	dead        []string

	events chan string // "reschedule", "release", "dead", "extend", "lease"
}

func newFakeQueue(jobs ...port.LeasedJob) *fakeQueue {
	return &fakeQueue{jobs: jobs, extendOK: true, events: make(chan string, 64)}
}

func (q *fakeQueue) Lease(_ context.Context, p port.LeaseParams) (port.LeasedJob, bool, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.leases = append(q.leases, p)
	if len(q.jobs) == 0 {
		return port.LeasedJob{}, false, nil
	}
	j := q.jobs[0]
	q.jobs = q.jobs[1:]
	j.LeaseToken, j.LeaseOwner, j.LeaseUntil = p.Token, p.Owner, p.LeaseUntil
	q.events <- "lease"
	return j, true, nil
}

func (q *fakeQueue) Extend(_ context.Context, _, _ uuid.UUID, _, leaseUntil time.Time) (bool, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.extends = append(q.extends, leaseUntil)
	q.events <- "extend"
	return q.extendOK, nil
}

func (q *fakeQueue) Reschedule(_ context.Context, p port.RescheduleParams) (bool, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.reschedules = append(q.reschedules, p)
	q.events <- "reschedule"
	return true, nil
}

func (q *fakeQueue) Release(_ context.Context, id, _ uuid.UUID, _ time.Time) (bool, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.releases = append(q.releases, id)
	q.events <- "release"
	return true, nil
}

func (q *fakeQueue) Complete(context.Context, uuid.UUID, uuid.UUID, time.Time) (bool, error) {
	return true, nil
}

func (q *fakeQueue) MarkDead(_ context.Context, _, _ uuid.UUID, _ time.Time, code string) (bool, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.dead = append(q.dead, code)
	q.events <- "dead"
	return true, nil
}

// handlerFunc adapts a function to port.JobHandler.
type handlerFunc func(ctx context.Context, job port.LeasedJob) error

func (f handlerFunc) Handle(ctx context.Context, job port.LeasedJob) error { return f(ctx, job) }

// exhauster is a handler that also takes over exhausted jobs.
type exhauster struct {
	handlerFunc
	codes chan string
}

func (e exhauster) Exhausted(_ context.Context, _ port.LeasedJob, code string) error {
	e.codes <- code
	return nil
}

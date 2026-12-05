//go:build integration

package postgres_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/Gwakko/ticket-triage/internal/adapter/postgres"
	"github.com/Gwakko/ticket-triage/internal/usecase/port"
)

const testLease = 5 * time.Minute

type queueRig struct {
	*intake
	queue *postgres.JobQueue
	store *postgres.Store
	n     int
}

func newQueueRig(t *testing.T) *queueRig {
	t.Helper()
	in := newIntake(t)
	store := postgres.NewStore(in.pool)
	return &queueRig{intake: in, queue: postgres.NewJobQueue(store), store: store}
}

// submit creates a ticket with its queued job (run_at = current fake time) and returns the ticket id.
func (r *queueRig) submit(t *testing.T) uuid.UUID {
	t.Helper()
	r.n++
	out, err := r.uc.Execute(context.Background(), submitInput(fmt.Sprintf("job-key-%08d", r.n), fmt.Sprintf("ticket number %d", r.n)))
	require.NoError(t, err)
	return out.TicketID
}

func (r *queueRig) lease(t *testing.T, owner string) (port.LeasedJob, bool) {
	t.Helper()
	return r.leaseAt(t, owner, r.clock.Now())
}

func (r *queueRig) leaseAt(t *testing.T, owner string, now time.Time) (port.LeasedJob, bool) {
	t.Helper()
	token, err := uuid.NewV7()
	require.NoError(t, err)
	job, ok, err := r.queue.Lease(context.Background(), port.LeaseParams{Owner: owner, Token: token, Now: now, LeaseUntil: now.Add(testLease)})
	require.NoError(t, err)
	return job, ok
}

type jobRow struct {
	Status        string
	Attempts      int
	RunAt         time.Time
	LeaseOwner    *string
	LeaseToken    *uuid.UUID
	LeaseUntil    *time.Time
	LastErrorCode *string
	UpdatedAt     time.Time
}

func readJob(t *testing.T, pool *pgxpool.Pool, id uuid.UUID) jobRow {
	t.Helper()
	var j jobRow
	require.NoError(t, pool.QueryRow(context.Background(),
		`SELECT status, attempts, run_at, lease_owner, lease_token, lease_until, last_error_code, updated_at FROM jobs WHERE id = $1`, id).
		Scan(&j.Status, &j.Attempts, &j.RunAt, &j.LeaseOwner, &j.LeaseToken, &j.LeaseUntil, &j.LastErrorCode, &j.UpdatedAt))
	return j
}

func TestJobQueue_LeaseTakesADueJobAndRecordsTheLease(t *testing.T) {
	r := newQueueRig(t)
	r.submit(t)
	now := r.clock.Now()

	job, ok := r.lease(t, "worker:host:1")
	require.True(t, ok)
	require.Equal(t, 1, job.Attempts)
	require.Equal(t, 5, job.MaxAttempts)
	require.Equal(t, "process_ticket", job.Kind)
	require.Equal(t, "worker:host:1", job.LeaseOwner)
	require.NotEqual(t, uuid.Nil, job.LeaseToken)
	require.True(t, now.Add(testLease).Equal(job.LeaseUntil))

	row := readJob(t, r.pool, job.ID)
	require.Equal(t, "running", row.Status)
	require.Equal(t, 1, row.Attempts)
	require.Equal(t, job.LeaseToken, *row.LeaseToken)
	require.True(t, now.Add(testLease).Equal(*row.LeaseUntil))
	require.True(t, now.Equal(row.UpdatedAt), "updated_at comes from the clock")

	_, again := r.lease(t, "worker:host:2")
	require.False(t, again, "a running job with a live lease is not leased again")
}

func TestJobQueue_LeaseIgnoresJobsThatAreNotDueByTheFakeClock(t *testing.T) {
	r := newQueueRig(t)
	r.submit(t) // run_at = fake now, which lies before the real current time of the database
	runAt := r.clock.Now()

	_, ok := r.leaseAt(t, "w", runAt.Add(-time.Second))
	require.False(t, ok, "decided by the $now parameter, not by the database clock")
	_, ok = r.leaseAt(t, "w", runAt)
	require.True(t, ok, "run_at <= $now")
}

func TestJobQueue_LeaseOrdersByRunAt(t *testing.T) {
	r := newQueueRig(t)
	first := r.submit(t)
	r.clock.Advance(time.Minute)
	second := r.submit(t)
	r.clock.Advance(time.Minute)

	a, ok := r.lease(t, "w")
	require.True(t, ok)
	b, ok := r.lease(t, "w")
	require.True(t, ok)
	require.Equal(t, first, a.TicketID)
	require.Equal(t, second, b.TicketID)
}

// Covers: EC-89
func TestJobQueue_TwoWorkersRaceForOneJobAndExactlyOneWins(t *testing.T) {
	r := newQueueRig(t)
	for rep := 0; rep < 20; rep++ {
		r.submit(t)
		now := r.clock.Now()
		var (
			wg      sync.WaitGroup
			barrier = make(chan struct{})
			won     [2]bool
			errs    [2]error
		)
		for i := range won {
			token, err := uuid.NewV7()
			require.NoError(t, err)
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-barrier
				_, won[i], errs[i] = r.queue.Lease(context.Background(), port.LeaseParams{
					Owner: fmt.Sprintf("worker:%d", i), Token: token, Now: now, LeaseUntil: now.Add(testLease),
				})
			}()
		}
		close(barrier)
		wg.Wait()

		require.NoError(t, errs[0], "rep %d", rep)
		require.NoError(t, errs[1], "rep %d", rep)
		require.NotEqual(t, won[0], won[1], "rep %d: exactly one worker gets the job", rep)
		require.Equal(t, 1, count(t, r.pool, `SELECT count(*) FROM jobs WHERE status = 'running' AND attempts = 1`), "rep %d", rep)
		// finish the job so the next repetition has a free slot and a clean state
		_, err := r.pool.Exec(context.Background(), `UPDATE jobs SET status = 'done'`)
		require.NoError(t, err)
	}
}

func TestJobQueue_ExpiredLeaseIsTakenOverWithTheNextAttempt(t *testing.T) {
	r := newQueueRig(t)
	r.submit(t)
	a, ok := r.lease(t, "worker:a")
	require.True(t, ok)

	_, ok = r.leaseAt(t, "worker:b", a.LeaseUntil)
	require.False(t, ok, "lease_until < $now is strict: the lease is alive at its expiry instant")

	b, ok := r.leaseAt(t, "worker:b", a.LeaseUntil.Add(time.Second))
	require.True(t, ok)
	require.Equal(t, a.ID, b.ID)
	require.Equal(t, 2, b.Attempts, "a crashed worker costs an attempt")
	require.NotEqual(t, a.LeaseToken, b.LeaseToken)
	require.Equal(t, "worker:b", *readJob(t, r.pool, a.ID).LeaseOwner)
}

func TestJobQueue_ExtendMovesTheExpiryOfTheLeaseHolderOnly(t *testing.T) {
	r := newQueueRig(t)
	r.submit(t)
	job, _ := r.lease(t, "w")
	ctx := context.Background()
	later := r.clock.Now().Add(4 * time.Minute)

	ok, err := r.queue.Extend(ctx, job.ID, uuid.New(), later, later.Add(testLease))
	require.NoError(t, err)
	require.False(t, ok, "a foreign token extends nothing")
	require.True(t, job.LeaseUntil.Equal(*readJob(t, r.pool, job.ID).LeaseUntil))

	ok, err = r.queue.Extend(ctx, job.ID, job.LeaseToken, later, later.Add(testLease))
	require.NoError(t, err)
	require.True(t, ok)
	row := readJob(t, r.pool, job.ID)
	require.True(t, later.Add(testLease).Equal(*row.LeaseUntil))
	require.True(t, later.Equal(row.UpdatedAt))

	_, err = r.pool.Exec(ctx, `UPDATE jobs SET status = 'done' WHERE id = $1`, job.ID)
	require.NoError(t, err)
	ok, err = r.queue.Extend(ctx, job.ID, job.LeaseToken, later, later.Add(testLease))
	require.NoError(t, err)
	require.False(t, ok, "a finished job is not extended")
}

// Covers: EC-91
func TestJobQueue_SlowWorkerThatLostItsLeaseIsFencedOut(t *testing.T) {
	r := newQueueRig(t)
	ticket := r.submit(t)
	ctx := context.Background()

	a, ok := r.lease(t, "worker:a")
	require.True(t, ok)
	r.clock.Advance(testLease + time.Second) // A stalls, its lease expires
	b, ok := r.lease(t, "worker:b")
	require.True(t, ok)
	require.Equal(t, a.ID, b.ID)

	// Both workers run a finalization-shaped transaction: write something, then the fenced
	// "UPDATE jobs ... WHERE lease_token" decides whether it may commit (03 section 5.2).
	finalize := func(job port.LeasedJob) error {
		return r.store.InTx(ctx, func(ctx context.Context, tx port.Tx) error {
			if err := tx.Audit.Append(ctx, port.AuditEntry{
				OccurredAt: r.clock.Now(), ActorType: port.ActorTypeSystem, ActorID: port.ActorIDSystem,
				Action: "test.finalized", TicketID: &ticket, Details: map[string]string{"owner": job.LeaseOwner},
			}); err != nil {
				return err
			}
			won, err := tx.Jobs.Complete(ctx, job.ID, job.LeaseToken, r.clock.Now())
			if err != nil {
				return err
			}
			if !won {
				return errLeaseLost
			}
			return nil
		})
	}

	require.NoError(t, finalize(b))
	require.ErrorIs(t, finalize(a), errLeaseLost, "A: fencing gives 0 rows")

	require.Equal(t, 1, count(t, r.pool, `SELECT count(*) FROM audit_log WHERE action = 'test.finalized'`), "A's transaction rolled back, only B's write exists")
	require.Equal(t, 1, count(t, r.pool, `SELECT count(*) FROM audit_log WHERE action = 'test.finalized' AND details->>'owner' = 'worker:b'`))
	row := readJob(t, r.pool, a.ID)
	require.Equal(t, "done", row.Status)
	require.Equal(t, 2, row.Attempts)

	// Every other lease-token operation of A is fenced as well.
	now := r.clock.Now()
	ok, err := r.queue.Extend(ctx, a.ID, a.LeaseToken, now, now.Add(testLease))
	require.NoError(t, err)
	require.False(t, ok)
	ok, err = r.queue.Reschedule(ctx, port.RescheduleParams{ID: a.ID, Token: a.LeaseToken, Now: now, RunAt: now, ErrorCode: "x"})
	require.NoError(t, err)
	require.False(t, ok)
	ok, err = r.queue.Release(ctx, a.ID, a.LeaseToken, now)
	require.NoError(t, err)
	require.False(t, ok)
	ok, err = r.queue.MarkDead(ctx, a.ID, a.LeaseToken, now, "x")
	require.NoError(t, err)
	require.False(t, ok)
	require.Equal(t, 0, count(t, r.pool, `SELECT count(*) FROM audit_log WHERE action IN ('job.retry_scheduled', 'job.dead')`), "fenced calls leave no audit trace")
	require.Equal(t, "done", readJob(t, r.pool, a.ID).Status)
}

var errLeaseLost = errors.New("lease lost")

func TestJobQueue_RescheduleCountedKeepsTheAttemptAndAudits(t *testing.T) {
	r := newQueueRig(t)
	ticket := r.submit(t)
	job, _ := r.lease(t, "w")
	now := r.clock.Now()
	runAt := now.Add(30 * time.Second)

	ok, err := r.queue.Reschedule(context.Background(), port.RescheduleParams{
		ID: job.ID, Token: job.LeaseToken, Now: now, RunAt: runAt, ErrorCode: "llm_unavailable",
	})
	require.NoError(t, err)
	require.True(t, ok)

	row := readJob(t, r.pool, job.ID)
	require.Equal(t, "queued", row.Status)
	require.Equal(t, 1, row.Attempts, "counted: the attempt of the lease stays")
	require.True(t, runAt.Equal(row.RunAt))
	require.Equal(t, "llm_unavailable", *row.LastErrorCode)
	require.Nil(t, row.LeaseOwner)
	require.Nil(t, row.LeaseToken)
	require.Nil(t, row.LeaseUntil)

	require.Equal(t, 1, count(t, r.pool, `SELECT count(*) FROM audit_log WHERE ticket_id = $1 AND action = 'job.retry_scheduled'
		AND actor_type = 'system' AND details->>'error_code' = 'llm_unavailable' AND details->>'attempt' = '1'
		AND details->>'counted' = 'true' AND details->>'job_id' = $2`, ticket, job.ID.String()))

	_, ok = r.leaseAt(t, "w", runAt.Add(-time.Second))
	require.False(t, ok, "not leasable before the new run_at")
	again, ok := r.leaseAt(t, "w", runAt)
	require.True(t, ok)
	require.Equal(t, 2, again.Attempts)
}

func TestJobQueue_RescheduleUncountedGivesTheAttemptBack(t *testing.T) {
	r := newQueueRig(t)
	r.submit(t)
	job, _ := r.lease(t, "w")
	now := r.clock.Now()

	ok, err := r.queue.Reschedule(context.Background(), port.RescheduleParams{
		ID: job.ID, Token: job.LeaseToken, Now: now, RunAt: now.Add(time.Minute), ErrorCode: "llm_breaker_open", Uncounted: true,
	})
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, 0, readJob(t, r.pool, job.ID).Attempts)
	require.Equal(t, 1, count(t, r.pool, `SELECT count(*) FROM audit_log WHERE action = 'job.retry_scheduled' AND details->>'counted' = 'false' AND details->>'attempt' = '0'`))
}

func TestJobQueue_ReleaseRequeuesNowWithoutCountingTheAttempt(t *testing.T) {
	r := newQueueRig(t)
	r.submit(t)
	a, _ := r.lease(t, "w")
	r.clock.Advance(time.Minute)
	now := r.clock.Now()

	ok, err := r.queue.Release(context.Background(), a.ID, a.LeaseToken, now)
	require.NoError(t, err)
	require.True(t, ok)

	row := readJob(t, r.pool, a.ID)
	require.Equal(t, "queued", row.Status)
	require.Equal(t, 0, row.Attempts)
	require.True(t, now.Equal(row.RunAt), "run_at = $now")
	require.Nil(t, row.LeaseToken)
	require.Nil(t, row.LeaseOwner)
	require.Nil(t, row.LeaseUntil)

	b, ok := r.lease(t, "w2")
	require.True(t, ok)
	require.Equal(t, 1, b.Attempts, "the next worker starts as if the released attempt never happened")
}

func TestJobQueue_CompleteAndMarkDead(t *testing.T) {
	r := newQueueRig(t)
	ticket := r.submit(t)
	ctx := context.Background()
	now := r.clock.Now()

	job, _ := r.lease(t, "w")
	ok, err := r.queue.Complete(ctx, job.ID, job.LeaseToken, now)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, "done", readJob(t, r.pool, job.ID).Status)
	ok, err = r.queue.Complete(ctx, job.ID, job.LeaseToken, now)
	require.NoError(t, err)
	require.False(t, ok, "completing twice changes nothing")

	// A new job for the same ticket is allowed once the previous one is finished (EC-99 concerns active jobs only).
	require.NoError(t, r.store.InTx(ctx, func(ctx context.Context, tx port.Tx) error {
		return tx.Jobs.EnqueueProcessTicket(ctx, port.NewJob{ID: uuid.New(), TicketID: ticket, MaxAttempts: 5, RunAt: now, CreatedAt: now})
	}))
	next, ok := r.lease(t, "w")
	require.True(t, ok)
	ok, err = r.queue.MarkDead(ctx, next.ID, next.LeaseToken, now, "processing_failed")
	require.NoError(t, err)
	require.True(t, ok)
	row := readJob(t, r.pool, next.ID)
	require.Equal(t, "dead", row.Status)
	require.Equal(t, "processing_failed", *row.LastErrorCode)
	require.Equal(t, 1, count(t, r.pool, `SELECT count(*) FROM audit_log WHERE ticket_id = $1 AND action = 'job.dead' AND details->>'error_code' = 'processing_failed'`, ticket))
}

// Covers: EC-99
func TestJobQueue_SecondActiveJobForATicketIsRejectedByTheRepository(t *testing.T) {
	r := newQueueRig(t)
	ticket := r.submit(t)
	now := r.clock.Now()

	err := r.store.InTx(context.Background(), func(ctx context.Context, tx port.Tx) error {
		return tx.Jobs.EnqueueProcessTicket(ctx, port.NewJob{ID: uuid.New(), TicketID: ticket, MaxAttempts: 5, RunAt: now, CreatedAt: now})
	})
	var pgErr *pgconn.PgError
	require.ErrorAs(t, err, &pgErr)
	require.Equal(t, "jobs_one_active_per_ticket", pgErr.ConstraintName)

	// still rejected while the first job is running
	_, ok := r.lease(t, "w")
	require.True(t, ok)
	err = r.store.InTx(context.Background(), func(ctx context.Context, tx port.Tx) error {
		return tx.Jobs.EnqueueProcessTicket(ctx, port.NewJob{ID: uuid.New(), TicketID: ticket, MaxAttempts: 5, RunAt: now, CreatedAt: now})
	})
	require.ErrorAs(t, err, &pgErr)
	require.Equal(t, "jobs_one_active_per_ticket", pgErr.ConstraintName)
}

//go:build integration

package processticket_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	blobfs "github.com/Gwakko/ticket-triage/internal/adapter/blobstore/fs"
	"github.com/Gwakko/ticket-triage/internal/adapter/imaging"
	"github.com/Gwakko/ticket-triage/internal/adapter/postgres"
	"github.com/Gwakko/ticket-triage/internal/domain/classification"
	"github.com/Gwakko/ticket-triage/internal/domain/resultmeta"
	"github.com/Gwakko/ticket-triage/internal/domain/ticket"
	"github.com/Gwakko/ticket-triage/internal/prompts"
	"github.com/Gwakko/ticket-triage/internal/testkit"
	"github.com/Gwakko/ticket-triage/internal/testkit/memstore"
	"github.com/Gwakko/ticket-triage/internal/usecase/cancelticket"
	"github.com/Gwakko/ticket-triage/internal/usecase/jobrunner"
	"github.com/Gwakko/ticket-triage/internal/usecase/port"
	"github.com/Gwakko/ticket-triage/internal/usecase/processticket"
	"github.com/Gwakko/ticket-triage/internal/usecase/routing"
	"github.com/Gwakko/ticket-triage/internal/usecase/submitticket"
)

func TestMain(m *testing.M) { testkit.Main(m) }

var actor = port.Actor{KeyName: "intake-a", Role: port.RoleIntake}

// irig is the T-I rig: the handler on a real PostgreSQL, the fake provider behind the real
// decorators and a fake clock (the database clock is never read).
type irig struct {
	t      *testing.T
	pool   *pgxpool.Pool
	clock  *testkit.FakeClock
	store  *postgres.Store
	queue  *postgres.JobQueue
	submit *submitticket.UseCase
	cancel *cancelticket.UseCase
	llm    *llm
	lg     *logs
	h      *processticket.Handler
	n      int
	blobs  *blobfs.Store
	// opts are the handler options of the rig: the image pipeline when the routing has image stages.
	opts []func(*processticket.Deps)
}

func newIRig(t *testing.T, s llmSpec) *irig {
	t.Helper()
	pool := testkit.NewDB(t)
	blobs, err := blobfs.New(t.TempDir())
	require.NoError(t, err)
	clock := testkit.NewFakeClock(t0)
	store := postgres.NewStore(pool)
	r := &irig{t: t, pool: pool, clock: clock, store: store, queue: postgres.NewJobQueue(store), lg: &logs{}, blobs: blobs}
	r.submit = submitticket.New(submitticket.Deps{
		Tx: store, Blobs: blobs, Images: imaging.Inspector{}, Clock: clock, IDs: memstore.IDs{},
		Config: submitticket.Config{MaxProcessing: 2 * time.Hour, JobMaxAttempts: 5},
	})
	r.cancel = cancelticket.New(cancelticket.Deps{Tx: store, Clock: clock, IDs: memstore.IDs{}})
	r.llm = newLLM(t, clock, s)
	if s.imageAnalyze != "" {
		r.opts = append(r.opts, func(d *processticket.Deps) {
			d.Images = &processticket.ImageDeps{Blobs: blobs, Sanitizer: imaging.NewService(1568)}
		})
	}
	r.h = r.handler(r.llm.reg)
	return r
}

// handler builds a handler over the registry with the options of the rig.
func (r *irig) handler(reg port.AnalyzerRegistry) *processticket.Handler {
	r.t.Helper()
	return newHandlerWith(r.t, testPolicy(), r.store, r.clock, reg, r.llm.rc, 100000, r.lg, r.opts...)
}

func (r *irig) send(text string) submitticket.Output { return r.sendWith(secretSubject, text) }

func (r *irig) sendWith(subject, text string) submitticket.Output {
	r.t.Helper()
	r.n++
	out, err := r.submit.Execute(context.Background(), submitticket.Input{
		Actor: actor, IdempotencyKey: fmt.Sprintf("proc-key-%08d", r.n),
		CustomerID: "cust-1", Channel: "email", Subject: subject, Text: text,
	})
	require.NoError(r.t, err)
	return out
}

func (r *irig) lease() port.LeasedJob {
	r.t.Helper()
	token, err := uuid.NewV7()
	require.NoError(r.t, err)
	now := r.clock.Now()
	job, ok, err := r.queue.Lease(context.Background(), port.LeaseParams{Owner: "test", Token: token, Now: now, LeaseUntil: now.Add(5 * time.Minute)})
	require.NoError(r.t, err)
	require.True(r.t, ok, "a job is ready")
	return job
}

func (r *irig) count(query string, args ...any) int {
	r.t.Helper()
	var n int
	require.NoError(r.t, r.pool.QueryRow(context.Background(), query, args...).Scan(&n))
	return n
}

func (r *irig) status(id uuid.UUID) string {
	r.t.Helper()
	var s string
	require.NoError(r.t, r.pool.QueryRow(context.Background(), `SELECT status FROM tickets WHERE id = $1`, id).Scan(&s))
	return s
}

func (r *irig) jobStatus(id uuid.UUID) string {
	r.t.Helper()
	var s string
	require.NoError(r.t, r.pool.QueryRow(context.Background(), `SELECT status FROM jobs WHERE ticket_id = $1`, id).Scan(&s))
	return s
}

func (r *irig) classifications(id uuid.UUID) []port.StoredClassification {
	r.t.Helper()
	var out []port.StoredClassification
	require.NoError(r.t, r.store.InTx(context.Background(), func(ctx context.Context, tx port.Tx) error {
		var err error
		out, err = tx.Classifications.ListForTicket(ctx, id, prompts.ClassifyVersion, prompts.ClassificationSchemaName)
		return err
	}))
	return out
}

func TestIntegrationSavesTheClassificationAndTheCallAccountingWithTheirMeta(t *testing.T) {
	r := newIRig(t, healthy())
	out := r.send(secretText)
	job := r.lease()

	require.NoError(t, r.h.Handle(context.Background(), job))

	require.Equal(t, "auto_handled", r.status(out.TicketID))
	require.Equal(t, "done", r.jobStatus(out.TicketID))
	require.Equal(t, "auto_handle", r.decision(out.TicketID).Outcome)
	got := r.classifications(out.TicketID)
	require.Len(t, got, 1)
	c := got[0].Classification
	require.Equal(t, classification.CategoryDelivery, c.Category, "the stored result reads back")
	require.Equal(t, []string{"A-100234"}, c.OrderRefs)
	require.Equal(t, resultmeta.RouteID(routeFast), c.Meta.RouteID)
	require.Equal(t, "r1", c.Meta.RoutingVersion)
	require.Nil(t, got[0].CopiedFrom)

	var provider, route, routing, stage, step, tier, outcome string
	var depth, attempt, in int
	require.NoError(t, r.pool.QueryRow(context.Background(),
		`SELECT provider, route_id, routing_version, stage, step, tier, outcome, fallback_depth, attempt, input_tokens FROM llm_calls WHERE ticket_id = $1`,
		out.TicketID).Scan(&provider, &route, &routing, &stage, &step, &tier, &outcome, &depth, &attempt, &in))
	require.Equal(t, []any{"fake", routeFast, "r1", "ticket_classify", "classify", "fast", "ok", 0, 1}, []any{provider, route, routing, stage, step, tier, outcome, depth, attempt})
	require.Positive(t, in)
	require.Equal(t, 1, r.count(`SELECT count(*) FROM audit_log WHERE ticket_id = $1 AND action = 'ticket.processing_started'`, out.TicketID))
	require.Equal(t, 1, r.count(`SELECT count(*) FROM audit_log WHERE ticket_id = $1 AND action = 'ticket.classified'`, out.TicketID))
	require.Equal(t, 1, r.count(`SELECT count(*) FROM decisions`))
}

// A second run counts the tokens of the first one against the ticket budget (03 section 6.5).
func TestIntegrationTheBudgetStartsFromTheTokensOfEarlierCalls(t *testing.T) {
	r := newIRig(t, healthy())
	out := r.send(secretText)
	job := r.lease()
	_, err := r.pool.Exec(context.Background(), `INSERT INTO llm_calls (id, ticket_id, step, stage, tier, provider, route_id, routing_version,
		model_id, prompt_version, attempt, outcome, input_tokens, output_tokens, latency_ms, created_at)
		VALUES ($1, $2, 'classify', 'ticket_classify', 'fast', 'fake', $3, 'r1', 'fake-fast', 'classify.v1', 1, 'server_error', 70000, 29990, 5, $4)`,
		uuid.New(), out.TicketID, routeFast, t0)
	require.NoError(t, err)

	require.NoError(t, r.h.Handle(context.Background(), job))

	require.Zero(t, r.llm.totalCalls())
	require.Equal(t, 1, r.count(`SELECT count(*) FROM llm_calls WHERE ticket_id = $1 AND outcome = 'budget_exceeded'`, out.TicketID))
	require.Empty(t, r.classifications(out.TicketID))
}

// Covers: EC-05
func TestIntegrationADuplicateGetsTheCopiedClassificationAndNoCall(t *testing.T) {
	r := newIRig(t, healthy())
	src := r.send(secretText)
	require.NoError(t, r.h.Handle(context.Background(), r.lease()))
	callsBefore := r.llm.totalCalls()
	rowsBefore := r.count(`SELECT count(*) FROM llm_calls`)
	srcCls := r.classifications(src.TicketID)
	require.Len(t, srcCls, 1)

	dup := r.send("  " + secretText + "  ") // another key, the same content
	require.NotNil(t, dup.DuplicateOf)
	require.Equal(t, src.TicketID, *dup.DuplicateOf)
	require.NoError(t, r.h.Handle(context.Background(), r.lease()))

	require.Equal(t, callsBefore, r.llm.totalCalls(), "no classification call for the duplicate")
	require.Equal(t, rowsBefore, r.count(`SELECT count(*) FROM llm_calls`), "a copy spends no tokens")
	got := r.classifications(dup.TicketID)
	require.Len(t, got, 1)
	require.NotNil(t, got[0].CopiedFrom)
	require.Equal(t, srcCls[0].ID, *got[0].CopiedFrom)
	require.Equal(t, srcCls[0].Classification, got[0].Classification, "result and meta are copied")
	require.Equal(t, "done", r.jobStatus(dup.TicketID))

	// The copy is a repeat submission: a human decides, with high priority (Р-10). T-EV is not covered here.
	srcDec, dupDec := r.decision(src.TicketID), r.decision(dup.TicketID)
	require.Equal(t, "auto_handle", srcDec.Outcome, "the source itself is a normal ticket")
	require.Equal(t, "needs_human", dupDec.Outcome)
	require.Equal(t, []string{"repeat_submission"}, dupDec.Reasons)
	require.Equal(t, "high", *dupDec.Priority)
	require.Equal(t, "in_review", r.status(dup.TicketID))
}

// Covers: EC-07
func TestIntegrationADuplicateOfATicketWithoutClassificationIsClassified(t *testing.T) {
	r := newIRig(t, healthy())
	src := r.send(secretText)
	_, err := r.pool.Exec(context.Background(), `UPDATE tickets SET status = 'processing' WHERE id = $1`, src.TicketID)
	require.NoError(t, err) // the source is being processed, nothing classified yet
	// The source job is out of the way; only the duplicate is leased.
	_, err = r.pool.Exec(context.Background(), `UPDATE jobs SET status = 'running', lease_until = $2, lease_token = $3 WHERE ticket_id = $1`,
		src.TicketID, t0.Add(time.Hour), uuid.New())
	require.NoError(t, err)

	dup := r.send(secretText)
	require.NotNil(t, dup.DuplicateOf)
	require.NoError(t, r.h.Handle(context.Background(), r.lease()))

	require.Equal(t, 1, r.llm.totalCalls(), "the classification is called")
	got := r.classifications(dup.TicketID)
	require.Len(t, got, 1)
	require.Nil(t, got[0].CopiedFrom)
	require.Empty(t, r.classifications(src.TicketID))
	d := r.decision(dup.TicketID)
	require.Equal(t, "needs_human", d.Outcome)
	require.Equal(t, []string{"repeat_submission"}, d.Reasons)
}

// Covers: EC-94
func TestIntegrationACancelRequestBeforeTheCallStopsTheWorker(t *testing.T) {
	r := newIRig(t, healthy())
	out := r.send(secretText)
	job := r.lease()
	var answer string
	r.h = newHandler(t, r.store, r.clock, hookRegistry{AnalyzerRegistry: r.llm.reg, onText: func() {
		res, err := r.cancel.Execute(context.Background(), cancelticket.Input{Actor: actor, TicketID: out.TicketID})
		require.NoError(t, err)
		require.True(t, res.CancelRequested, "the API answers 202: the ticket is processing")
		answer = string(res.Status)
	}}, r.llm.rc, 100000, r.lg)

	require.NoError(t, r.h.Handle(context.Background(), job))

	require.Equal(t, "processing", answer)
	require.Equal(t, "cancelled", r.status(out.TicketID))
	require.Equal(t, "cancelled", r.jobStatus(out.TicketID))
	require.Zero(t, r.llm.totalCalls(), "the classification was not called")
	require.Zero(t, r.count(`SELECT count(*) FROM decisions`))
	require.Empty(t, r.classifications(out.TicketID))
	require.Equal(t, 1, r.count(`SELECT count(*) FROM audit_log WHERE ticket_id = $1 AND action = 'ticket.cancelled' AND actor_type = 'system'`, out.TicketID))
	require.Equal(t, 1, r.count(`SELECT count(*) FROM outbox WHERE aggregate_id = $1 AND event_type = 'ticket.cancelled'`, out.TicketID))
}

// The queued ticket was cancelled by the API while the worker already leased its job: the job
// stays running and the handler must notice the cancelled ticket (HANDOFF, M2.5 deviation 3).
func TestIntegrationATicketCancelledWhileItsJobIsLeasedEndsWithoutACall(t *testing.T) {
	r := newIRig(t, healthy())
	out := r.send(secretText)
	job := r.lease()
	res, err := r.cancel.Execute(context.Background(), cancelticket.Input{Actor: actor, TicketID: out.TicketID})
	require.NoError(t, err)
	require.Equal(t, ticket.StatusCancelled, res.Status)
	require.Equal(t, "running", r.jobStatus(out.TicketID), "the API leaves a running job alone")
	eventsBefore := r.count(`SELECT count(*) FROM outbox WHERE event_type = 'ticket.cancelled'`)

	require.NoError(t, r.h.Handle(context.Background(), job))

	require.Equal(t, "cancelled", r.jobStatus(out.TicketID))
	require.Equal(t, "cancelled", r.status(out.TicketID))
	require.Zero(t, r.llm.totalCalls())
	require.Equal(t, eventsBefore, r.count(`SELECT count(*) FROM outbox WHERE event_type = 'ticket.cancelled'`), "no second event")
}

func TestIntegrationALostLeaseRollsBackTheResultsButKeepsTheAccounting(t *testing.T) {
	r := newIRig(t, healthy())
	out := r.send(secretText)
	job := r.lease()
	// The lease expires during the call and worker B takes the job over.
	r.h = newHandler(t, r.store, r.clock, afterTakeover{AnalyzerRegistry: r.llm.reg, take: func() {
		r.clock.Advance(10 * time.Minute)
		taken := r.lease()
		require.NotEqual(t, job.LeaseToken, taken.LeaseToken)
	}}, r.llm.rc, 100000, r.lg)

	require.NoError(t, r.h.Handle(context.Background(), job), "not an error: the job belongs to the other worker")

	require.Equal(t, 1, r.llm.totalCalls())
	require.Equal(t, 1, r.count(`SELECT count(*) FROM llm_calls WHERE ticket_id = $1`, out.TicketID), "the spent tokens are accounted")
	require.Empty(t, r.classifications(out.TicketID), "the fenced write found 0 rows and rolled back")
	require.Equal(t, "running", r.jobStatus(out.TicketID), "worker B owns it")
}

// runnerRig drives the real job runner with the handler and reads the job after its first run.
func (r *irig) runOnce(t *testing.T) {
	t.Helper()
	run := jobrunner.New(jobrunner.Deps{
		Queue: r.queue, Handler: r.h, Clock: r.clock, IDs: memstore.IDs{}, Rand: fixedRandom(0.5),
	}, jobrunner.Config{Owner: "test", Concurrency: 1, Lease: time.Hour, ShutdownGrace: time.Second})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- run.Run(ctx) }()
	require.Eventually(t, func() bool {
		return r.count(`SELECT count(*) FROM jobs WHERE status = 'queued' AND last_error_code IS NOT NULL`) == 1
	}, 20*time.Second, 10*time.Millisecond, "the failed job is rescheduled")
	cancel()
	require.NoError(t, <-done)
}

type fixedRandom float64

func (f fixedRandom) Float64() float64 { return float64(f) }

type jobState struct {
	Attempts int
	RunAt    time.Time
	Code     string
}

func (r *irig) job(id uuid.UUID) jobState {
	r.t.Helper()
	var j jobState
	require.NoError(r.t, r.pool.QueryRow(context.Background(),
		`SELECT attempts, run_at, last_error_code FROM jobs WHERE ticket_id = $1`, id).Scan(&j.Attempts, &j.RunAt, &j.Code))
	return j
}

// Covers: EC-132
func TestIntegrationWholeChainUnavailable(t *testing.T) {
	t.Run("all routes fail after retries: counted, run_at = now + backoff", func(t *testing.T) {
		r := newIRig(t, llmSpec{
			providers: []provSpec{{name: "down", failAll: "server_error"}, {name: "alt", failAll: "server_error"}},
			routes: []routeSpec{
				{id: routeDown, provider: "down", retries: 3, fallback: []string{routeAlt}},
				{id: routeAlt, provider: "alt", retries: 3},
			},
			classify: routeDown,
		})
		out := r.send(secretText)

		r.runOnce(t)

		j := r.job(out.TicketID)
		require.Equal(t, 1, j.Attempts, "the attempt taken by the lease counts")
		require.Equal(t, "llm_unavailable", j.Code)
		// The pauses between the retries inside the calls advanced the fake clock: "now" is its current value.
		require.True(t, r.clock.Now().Add(30*time.Second).Equal(j.RunAt), "run_at = now + backoff(1) = now + 30 s (random factor 1.0), got %s, now %s", j.RunAt, r.clock.Now())
		require.Equal(t, 6, r.llm.totalCalls())
		require.Equal(t, 6, r.count(`SELECT count(*) FROM llm_calls WHERE ticket_id = $1`, out.TicketID))
		require.Equal(t, "processing", r.status(out.TicketID))
	})

	t.Run("all routes skipped by open breakers: not counted, run_at = RetryAt + jitter, no calls", func(t *testing.T) {
		open := func(d time.Duration) routing.Breaker {
			return routing.Breaker{Failures: 1, Open: d, OpenMax: time.Hour}
		}
		r := newIRig(t, llmSpec{
			providers: []provSpec{
				{name: "down", failAll: "server_error", breaker: open(20 * time.Second)},
				{name: "alt", failAll: "server_error", breaker: open(50 * time.Second)},
			},
			routes: []routeSpec{
				{id: routeDown, provider: "down", retries: 1, fallback: []string{routeAlt}},
				{id: routeAlt, provider: "alt", retries: 1},
			},
			classify: routeDown,
		})
		out := r.send(secretText)
		r.runOnce(t) // opens both breakers (one failing call each)
		calls := r.llm.totalCalls()
		require.Equal(t, 2, calls)
		// Make the job due again at the same fake time: the breakers are open for 20 s and 50 s from now.
		_, err := r.pool.Exec(context.Background(), `UPDATE jobs SET run_at = $1, last_error_code = NULL WHERE ticket_id = $2`, r.clock.Now(), out.TicketID)
		require.NoError(t, err)

		r.runOnce(t)

		j := r.job(out.TicketID)
		require.Equal(t, 1, j.Attempts, "the attempt is given back: only the first run counted")
		require.Equal(t, "llm_circuit_open", j.Code)
		require.GreaterOrEqual(t, j.RunAt.Sub(r.clock.Now()), 20*time.Second)
		require.Less(t, j.RunAt.Sub(r.clock.Now()), 25*time.Second, "now + 20 s (earliest RetryAt) + jitter of 0 to 5 s")
		require.Equal(t, calls, r.llm.totalCalls(), "no calls")
		require.Equal(t, 2, r.count(`SELECT count(*) FROM llm_calls WHERE ticket_id = $1 AND outcome = 'circuit_open'`, out.TicketID))
	})
}

package processticket_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/Gwakko/ticket-triage/internal/adapter/llm/fake"
	"github.com/Gwakko/ticket-triage/internal/domain/resultmeta"
	"github.com/Gwakko/ticket-triage/internal/domain/ticket"
	"github.com/Gwakko/ticket-triage/internal/testkit/memstore"
	"github.com/Gwakko/ticket-triage/internal/usecase/jobrunner"
	"github.com/Gwakko/ticket-triage/internal/usecase/port"
	"github.com/Gwakko/ticket-triage/internal/usecase/processticket"
)

// oneJobQueue is a JobQueue holding one leased job; it reports every Reschedule on a channel and
// accepts every other call.
type oneJobQueue struct {
	job         port.LeasedJob
	given       bool
	rescheduled chan port.RescheduleParams
}

func (q *oneJobQueue) Lease(context.Context, port.LeaseParams) (port.LeasedJob, bool, error) {
	if q.given {
		return port.LeasedJob{}, false, nil
	}
	q.given = true
	return q.job, true, nil
}

func (q *oneJobQueue) Extend(context.Context, uuid.UUID, uuid.UUID, time.Time, time.Time) (bool, error) {
	return true, nil
}

func (q *oneJobQueue) Reschedule(_ context.Context, p port.RescheduleParams) (bool, error) {
	q.rescheduled <- p
	return true, nil
}

func (q *oneJobQueue) Release(context.Context, uuid.UUID, uuid.UUID, time.Time) (bool, error) {
	return true, nil
}

func (q *oneJobQueue) Complete(context.Context, uuid.UUID, uuid.UUID, time.Time) (bool, error) {
	return true, nil
}

func (q *oneJobQueue) MarkDead(context.Context, uuid.UUID, uuid.UUID, time.Time, string) (bool, error) {
	return true, nil
}

// constRandom always returns the same number in [0, 1).
type constRandom float64

func (c constRandom) Float64() float64 { return float64(c) }

// Covers: EC-78
func TestAProviderThatNeverAnswersGivesThreeAttemptsThenAJobRetryAboutThirtySecondsLater(t *testing.T) {
	// The random factor of the backoff is 0.8 + 0.4*rnd: rnd 0 is the lower end of +-20%, rnd just
	// below 1 is the upper end.
	for name, tc := range map[string]struct {
		rnd      float64
		min, max time.Duration
	}{
		"lowest jitter":  {0, 24 * time.Second, 24 * time.Second},
		"no jitter":      {0.5, 30 * time.Second, 30 * time.Second},
		"highest jitter": {0.999999, 35 * time.Second, 36 * time.Second},
	} {
		t.Run(name, func(t *testing.T) {
			spec := scripted(fake.Script{scriptKey(resultmeta.TierFast): {{BlockUntilCancelled: true}}})
			spec.expireAttempts = true
			r := newFRig(t, spec)
			tk, job := r.queuedScripted()
			q := &oneJobQueue{job: job, rescheduled: make(chan port.RescheduleParams, 1)}
			run := jobrunner.New(jobrunner.Deps{
				Queue: q, Handler: r.h, Clock: r.clock, IDs: memstore.IDs{}, Rand: constRandom(tc.rnd),
				After: func(time.Duration) <-chan time.Time { return nil },
			}, jobrunner.Config{Owner: "test", Concurrency: 1, Lease: time.Hour, ShutdownGrace: time.Second})
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan error, 1)
			go func() { done <- run.Run(ctx) }()

			var p port.RescheduleParams
			select {
			case p = <-q.rescheduled:
			case <-time.After(20 * time.Second):
				t.Fatal("the job was not rescheduled")
			}
			cancel()
			require.NoError(t, <-done)

			require.Len(t, r.llm.clients["fake"].Calls(), 3, "three attempts inside the call")
			require.Equal(t, []port.CallOutcome{port.OutcomeTimeout, port.OutcomeTimeout, port.OutcomeTimeout}, outcomes(r.store.LLMCalls))
			require.False(t, p.Uncounted, "the attempt counts")
			require.Equal(t, processticket.CodeLLMUnavailable, p.ErrorCode)
			require.GreaterOrEqual(t, p.RunAt.Sub(p.Now), tc.min)
			require.LessOrEqual(t, p.RunAt.Sub(p.Now), tc.max)
			require.Empty(t, r.store.Classifications)
			require.Equal(t, ticket.StatusProcessing, r.ticket(tk.ID).Status, "the ticket waits for the retry")
		})
	}
}

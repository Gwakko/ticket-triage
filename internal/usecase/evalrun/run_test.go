package evalrun_test

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Gwakko/ticket-triage/internal/usecase/evalrun"
)

// recorder is a Processor that remembers the order of the calls.
type recorder struct {
	mu    sync.Mutex
	order []string
	fail  map[string]error
}

func (r *recorder) Process(_ context.Context, e evalrun.Example) (evalrun.Result, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.order = append(r.order, e.ID)
	return evalrun.Result{Outcome: e.Expected.Outcome}, r.fail[e.ID]
}

func TestRunExamples_SequentialRunKeepsTheOrderOfIDs(t *testing.T) {
	examples := []evalrun.Example{ex("E-1", auto, false), ex("E-2", human, true), ex("E-3", approval, false)}
	p := &recorder{}

	results, err := evalrun.RunExamples(context.Background(), p, examples, evalrun.RunOptions{Mode: evalrun.ModeFake, Concurrency: 1})

	require.NoError(t, err)
	require.Equal(t, []string{"E-1", "E-2", "E-3"}, p.order)
	require.Equal(t, "E-2", results[1].ID, "results are parallel to the examples")
}

func TestRunExamples_LiveModeSkipsExamplesThatAreNotLive(t *testing.T) {
	a, b := ex("E-1", auto, false), ex("E-2", human, true)
	b.Live = false
	p := &recorder{}

	results, err := evalrun.RunExamples(context.Background(), p, []evalrun.Example{a, b}, evalrun.RunOptions{Mode: evalrun.ModeLive})

	require.NoError(t, err)
	require.Equal(t, []string{"E-1"}, p.order)
	require.True(t, results[1].Skipped)

	// fake mode runs everything
	p = &recorder{}
	_, err = evalrun.RunExamples(context.Background(), p, []evalrun.Example{a, b}, evalrun.RunOptions{Mode: evalrun.ModeFake})
	require.NoError(t, err)
	require.Len(t, p.order, 2)
}

func TestRunExamples_RepeatsRunAfterTheirSourceEvenWithConcurrency(t *testing.T) {
	src, other, rep := ex("E-1", auto, false), ex("E-2", auto, false), ex("E-3", human, true)
	rep.RepeatOf = "E-1"
	p := &recorder{}

	_, err := evalrun.RunExamples(context.Background(), p, []evalrun.Example{src, other, rep}, evalrun.RunOptions{Mode: evalrun.ModeFake, Concurrency: 4})

	require.NoError(t, err)
	require.Equal(t, "E-3", p.order[len(p.order)-1], "the repeat is processed after the independent examples")
}

func TestRunExamples_AProcessingErrorBecomesAHarnessErrorOfThatExampleOnly(t *testing.T) {
	examples := []evalrun.Example{ex("E-1", auto, false), ex("E-2", auto, false)}
	p := &recorder{fail: map[string]error{"E-1": errors.New("boom")}}

	results, err := evalrun.RunExamples(context.Background(), p, examples, evalrun.RunOptions{Mode: evalrun.ModeFake})

	require.NoError(t, err)
	require.Len(t, results[0].Errors, 1)
	require.Contains(t, results[0].Errors[0], evalrun.ErrProcessing)
	require.Empty(t, results[1].Errors)
}

func TestRunExamples_CancelledContextStopsTheRun(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err := evalrun.RunExamples(ctx, &recorder{}, []evalrun.Example{ex("E-1", auto, false)}, evalrun.RunOptions{})

	require.ErrorIs(t, err, context.Canceled)
}

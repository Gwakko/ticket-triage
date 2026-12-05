package app

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Gwakko/ticket-triage/internal/adapter/evalset"
	"github.com/Gwakko/ticket-triage/internal/config"
	"github.com/Gwakko/ticket-triage/internal/usecase/evalrun"
)

func newTestProcessor(t *testing.T) *evalProcessor {
	t.Helper()
	cfg, err := config.LoadEval()
	require.NoError(t, err)
	rc, err := config.LoadRouting(fakeRouting(), Catalog())
	require.NoError(t, err)
	pc, err := config.LoadPolicy(filepath.Join(repoRoot, "config/policy.json"))
	require.NoError(t, err)
	return newEvalProcessor(cfg, rc, pc, evalrun.ModeFake, nil)
}

func firstDev(t *testing.T, keep func(evalrun.Example) bool) evalrun.Example {
	t.Helper()
	all, err := evalset.Load(filepath.Join(repoRoot, "eval"), evalrun.SetDev)
	require.NoError(t, err)
	for _, ex := range all {
		if keep(ex) {
			return ex
		}
	}
	t.Fatal("no such example in the dev set")
	return evalrun.Example{}
}

func TestEvalProcessor_ProcessesAnExampleThroughTheHandler(t *testing.T) {
	ex := firstDev(t, func(e evalrun.Example) bool {
		return e.Expected.Outcome == "auto_handle" && len(e.Attachments) == 0 && e.RepeatOf == ""
	})
	res, err := newTestProcessor(t).Process(context.Background(), ex)
	require.NoError(t, err)
	require.Empty(t, res.Errors)
	require.EqualValues(t, ex.Expected.Outcome, res.Outcome)
	require.NotEmpty(t, res.Calls, "the fake provider was called through the registry")
	require.NotNil(t, res.Labels)
}

func TestEvalProcessor_AMissingFixtureIsAHarnessError(t *testing.T) {
	ex := firstDev(t, func(e evalrun.Example) bool {
		return e.Expected.Outcome == "auto_handle" && len(e.Attachments) == 0 && e.RepeatOf == ""
	})
	ex.Fake = evalrun.Fake{} // no steps at all: the first call has no answer
	res, err := newTestProcessor(t).Process(context.Background(), ex)
	require.NoError(t, err)
	require.NotEmpty(t, res.Errors)
	require.Contains(t, res.Errors[0], evalrun.ErrUnexpectedCall)
}

func TestEvalProcessor_ExamplesDoNotShareState(t *testing.T) {
	ex := firstDev(t, func(e evalrun.Example) bool {
		return e.Expected.Outcome == "auto_handle" && len(e.Attachments) == 0 && e.RepeatOf == ""
	})
	p := newTestProcessor(t)
	a, err := p.Process(context.Background(), ex)
	require.NoError(t, err)
	b, err := p.Process(context.Background(), ex)
	require.NoError(t, err)
	require.Equal(t, a.Outcome, b.Outcome)
	require.Equal(t, len(a.Calls), len(b.Calls), "the second run is not served from the first one's rows")
}

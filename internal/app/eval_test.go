package app

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Gwakko/ticket-triage/internal/config"
	"github.com/Gwakko/ticket-triage/internal/usecase/evalrun"
)

const repoRoot = "../.."

func evalArgs(t *testing.T, extra ...string) []string {
	t.Helper()
	root := repoRoot
	return append([]string{
		"-eval-dir", filepath.Join(root, "eval"),
		"-policy", filepath.Join(root, "config/policy.json"),
		"-thresholds", filepath.Join(root, "eval/thresholds.json"),
		"-out", t.TempDir(),
	}, extra...)
}

func runEval(t *testing.T, args []string) (code int, out, errOut string) {
	t.Helper()
	var so, se bytes.Buffer
	code = EvalMain(context.Background(), args, &so, &se)
	return code, so.String(), se.String()
}

func fakeRouting() string     { return filepath.Join(repoRoot, "config/routing.fake.json") }
func fallbackRouting() string { return filepath.Join(repoRoot, "config/routing.fake-fallback.json") }

// Covers: EC-129
func TestEval_FakeRunsOfTheShippedSetPassAllThresholds(t *testing.T) {
	routing := fakeRouting() + "," + fallbackRouting()
	code, out, errOut := runEval(t, evalArgs(t, "-set", "all", "-routing", routing))
	require.Equal(t, EvalOK, code, "stdout:\n%s\nstderr:\n%s", out, errOut)
	for _, id := range []string{"G1", "G2", "G3", "G4", "G5", "G6", "G7", "G8", "H1", "H2", "H3"} {
		require.Contains(t, out, "    "+id+" ", "threshold %s is missing from the output", id)
	}
	require.NotContains(t, out, "ok=false")
	require.Contains(t, out, "comparison:", "two runs are compared")
}

func TestEval_HoldoutIsPrintedAsAggregatesOnly(t *testing.T) {
	code, out, _ := runEval(t, evalArgs(t, "-set", "holdout", "-routing", fakeRouting()))
	require.Equal(t, EvalOK, code)
	require.NotContains(t, out, "failure ")
	require.NotRegexp(t, `H-\d{4}`, out)
}

func TestEval_ReportWrittenAndCompareReadsIt(t *testing.T) {
	dir := t.TempDir()
	args := []string{
		"-eval-dir", filepath.Join(repoRoot, "eval"), "-policy", filepath.Join(repoRoot, "config/policy.json"),
		"-thresholds", filepath.Join(repoRoot, "eval/thresholds.json"), "-out", dir, "-set", "dev",
	}
	for _, r := range []string{fakeRouting(), fallbackRouting()} {
		code, out, errOut := runEval(t, append(append([]string{}, args...), "-routing", r))
		require.Equal(t, EvalOK, code, "%s\n%s", out, errOut)
	}
	reports, err := filepath.Glob(filepath.Join(dir, "*-fake-dev*.json"))
	require.NoError(t, err)
	require.Len(t, reports, 2)

	code, out, errOut := runEval(t, append([]string{"compare", "-out", dir}, reports...))
	require.Equal(t, EvalOK, code, "%s\n%s", out, errOut)
	require.Contains(t, out, "rank 1")
}

// Covers: EC-145
func TestEval_CompareRefusesReportsOfDifferentSets(t *testing.T) {
	dir := t.TempDir()
	base := func(set string) string {
		code, out, errOut := runEval(t, []string{
			"-eval-dir", filepath.Join(repoRoot, "eval"), "-policy", filepath.Join(repoRoot, "config/policy.json"),
			"-thresholds", filepath.Join(repoRoot, "eval/thresholds.json"), "-out", dir, "-set", set, "-routing", fakeRouting(),
		})
		require.Equal(t, EvalOK, code, "%s\n%s", out, errOut)
		return ""
	}
	base("dev")
	base("holdout")
	reports, err := filepath.Glob(filepath.Join(dir, "*.json"))
	require.NoError(t, err)
	require.Len(t, reports, 2)

	code, _, errOut := runEval(t, append([]string{"compare", "-out", dir}, reports...))
	require.Equal(t, EvalUsage, code)
	require.Contains(t, errOut, "reports are not comparable")
}

func TestEval_CompareNeedsTwoReports(t *testing.T) {
	code, _, errOut := runEval(t, []string{"compare", "only-one.json"})
	require.Equal(t, EvalUsage, code)
	require.Contains(t, errOut, "at least two")
}

func TestEval_CheckGoldListsDevMismatchesAndNeverHoldoutIDs(t *testing.T) {
	_, out, _ := runEval(t, evalArgs(t, "-set", "all", "-check-gold", "-routing", fakeRouting()))
	require.Contains(t, out, "check-gold dev: 312 examples")
	require.Contains(t, out, "check-gold holdout: 101 examples")
	require.NotRegexp(t, `H-\d{4}`, out)
	require.NotContains(t, out, "FAR=", "the gold check computes no metrics")
}

func TestEval_UsageErrorsExitWithTwo(t *testing.T) {
	cases := map[string][]string{
		"unknown set":       {"-set", "nope"},
		"missing routing":   {"-routing", "does/not/exist.json"},
		"unknown flag":      {"-nope"},
		"calibrate on fake": {"-calibrate", "fake.fast.classify"},
	}
	for name, extra := range cases {
		t.Run(name, func(t *testing.T) {
			code, _, errOut := runEval(t, evalArgs(t, extra...))
			require.Equal(t, EvalUsage, code)
			require.NotEmpty(t, errOut)
		})
	}
}

func TestModeOf(t *testing.T) {
	rc, err := config.LoadRouting(filepath.Join(repoRoot, "config/routing.fake.json"), Catalog())
	require.NoError(t, err)
	mode, err := modeOf(rc)
	require.NoError(t, err)
	require.Equal(t, evalrun.ModeFake, mode)

	live, err := config.LoadRouting(filepath.Join(repoRoot, "config/routing.json"), Catalog())
	require.NoError(t, err)
	mode, err = modeOf(live)
	require.NoError(t, err)
	require.Equal(t, evalrun.ModeLive, mode)

	// Two providers reachable, one of them real: a mixed configuration.
	mixed, err := config.LoadRouting(fallbackRouting(), Catalog())
	require.NoError(t, err)
	p := mixed.Providers["fake_alt"]
	p.Adapter = "anthropic"
	mixed.Providers["fake_alt"] = p
	live = mixed
	_, err = modeOf(live)
	require.ErrorContains(t, err, "mixes the fake provider")
}

func TestEval_LiveRunNeedsConfirmSpendAndStopsBeforeAnyCall(t *testing.T) {
	// No key is set: BuildAnalyzers would fail if the run got that far, so exit 2 proves the order.
	t.Setenv("ANTHROPIC_API_KEY", "")
	code, out, errOut := runEval(t, evalArgs(t, "-routing", filepath.Join(repoRoot, "config/routing.json")))
	require.Equal(t, EvalUsage, code)
	require.Contains(t, out, "spends money")
	require.Contains(t, errOut, "-confirm-spend")
}

func TestEval_DifferingModesAreRefused(t *testing.T) {
	routing := fakeRouting() + "," + filepath.Join(repoRoot, "config/routing.json")
	code, _, errOut := runEval(t, evalArgs(t, "-routing", routing))
	require.Equal(t, EvalUsage, code)
	require.Contains(t, errOut, "cannot be mixed")
}

func TestEval_ReportsDirIsCreated(t *testing.T) {
	out := filepath.Join(t.TempDir(), "nested", "reports")
	args := evalArgs(t, "-set", "dev", "-routing", fakeRouting(), "-out", out)
	code, so, se := runEval(t, args)
	require.Equal(t, EvalOK, code, "%s\n%s", so, se)
	entries, err := os.ReadDir(out)
	require.NoError(t, err)
	var exts []string
	for _, e := range entries {
		exts = append(exts, filepath.Ext(e.Name()))
	}
	require.ElementsMatch(t, []string{".json", ".md"}, exts)
}

package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func loadFixture(t *testing.T) ([]Case, []Marker) {
	t.Helper()
	f, err := os.Open("testdata/spec.md")
	require.NoError(t, err)
	defer func() { _ = f.Close() }()
	cases, err := ParseSpec(f)
	require.NoError(t, err)
	markers, err := Scan("testdata/repo")
	require.NoError(t, err)
	return cases, markers
}

func TestParseSpec_ReadsIDsAndLevels(t *testing.T) {
	cases, _ := loadFixture(t)
	require.Len(t, cases, 10)
	require.Equal(t, Case{ID: "EC-03", Title: "integration and unit", Levels: []string{"T-I", "T-U"}}, cases[2])
	require.Equal(t, []string{"T-F", "T-U"}, cases[4].Levels)
}

func TestParseSpec_RejectsBrokenTables(t *testing.T) {
	cases := map[string]string{
		"no rows":       "# nothing here\n",
		"unknown level": "| EC-01 | a | b | c | T-X |\n",
		"duplicate id":  "| EC-01 | a | b | c | T-U |\n| EC-01 | a | b | c | T-U |\n",
		"short row":     "| EC-01 | a | b | T-U |\n",
		"long row":      "| EC-01 | a | b | c | d | T-U |\n",
		"empty level":   "| EC-01 | a | b | c |  |\n",
	}
	for name, text := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := ParseSpec(strings.NewReader(text))
			require.Error(t, err)
		})
	}
}

func TestParseSpec_RealCatalogue(t *testing.T) {
	f, err := os.Open("../../docs/spec/05_edge_cases.md")
	require.NoError(t, err)
	defer func() { _ = f.Close() }()
	cases, err := ParseSpec(f)
	require.NoError(t, err, "the real catalogue must parse without errors")
	require.Len(t, cases, 155)
	require.Equal(t, "EC-01", cases[0].ID)
}

func TestScan_AssignsLevelsFromPathAndBuildTag(t *testing.T) {
	_, markers := loadFixture(t)
	got := map[string]string{}
	for _, m := range markers {
		got[m.EC+"@"+m.File] = m.Level
	}
	require.Equal(t, map[string]string{
		"EC-01@internal/domain/a/a_test.go":          LevelUnit,
		"EC-07@internal/domain/a/a_test.go":          LevelUnit,
		"EC-77@internal/domain/a/a_test.go":          LevelUnit,
		"EC-02@internal/adapter/postgres/b_test.go":  LevelIntegration,
		"EC-03@internal/adapter/postgres/b_test.go":  LevelIntegration,
		"EC-04@internal/adapter/httpapi/c_test.go":   LevelAPI,
		"EC-05@internal/usecase/triage/d_test.go":    LevelFlow,
		"EC-09@internal/adapter/blobstore/f_test.go": LevelIntegration,
		"EC-10@internal/adapter/imaging/g_test.go":   LevelUnit,
		"EC-06@eval/dataset/tickets.jsonl":           LevelEval,
		"EC-01@eval/dataset/tickets.jsonl":           LevelEval,
	}, got)
}

func TestScan_IgnoresHoldoutAndDocs(t *testing.T) {
	_, markers := loadFixture(t)
	for _, m := range markers {
		require.NotContains(t, m.File, "holdout")
		require.NotContains(t, m.File, "docs/")
	}
}

func TestEvaluate_StatusPerEC(t *testing.T) {
	cases, markers := loadFixture(t)
	rep := Evaluate(cases, markers)

	status := map[string]Status{}
	missing := map[string][]string{}
	for _, row := range rep.Rows {
		status[row.ID] = row.Status
		missing[row.ID] = row.Missing
	}
	require.Equal(t, map[string]Status{
		"EC-01": StatusOK,
		"EC-02": StatusOK,
		"EC-03": StatusPartial,
		"EC-04": StatusOK,
		"EC-05": StatusPartial,
		"EC-06": StatusOK,
		"EC-07": StatusMissing, // a unit marker does not satisfy an API-level requirement
		"EC-08": StatusMissing, // markers in docs/ and holdout do not count
		"EC-09": StatusOK,
		"EC-10": StatusMissing, // //go:build !integration is not an integration test
	}, status)
	require.Equal(t, []string{"T-U"}, missing["EC-03"])
	require.Equal(t, []string{"T-U"}, missing["EC-05"])
	require.Equal(t, []string{"T-A"}, missing["EC-07"])

	require.Len(t, rep.Unknown, 1)
	require.Equal(t, "EC-77", rep.Unknown[0].EC)
	require.True(t, rep.Failed())
}

func TestEvaluate_FullyCoveredPasses(t *testing.T) {
	cases := []Case{{ID: "EC-01", Levels: []string{LevelUnit, LevelIntegration}}}
	rep := Evaluate(cases, []Marker{
		{EC: "EC-01", Level: LevelUnit, File: "a_test.go", Line: 1},
		{EC: "EC-01", Level: LevelIntegration, File: "b_test.go", Line: 1},
	})
	require.False(t, rep.Failed())
	require.Equal(t, StatusOK, rep.Rows[0].Status)
}

func TestRun_ExitCodes(t *testing.T) {
	spec := "testdata/spec.md"
	root := "testdata/repo"

	require.Equal(t, 1, runQuiet(t, "-spec", spec, "-root", root), "strict mode fails on uncovered EC")
	require.Equal(t, 1, runQuiet(t, "-soft", "-spec", spec, "-root", root), "unknown markers fail even in soft mode")
	require.Equal(t, 2, runQuiet(t, "-spec", "testdata/missing.md", "-root", root))
	require.Equal(t, 2, runQuiet(t, "-nosuchflag"))

	// A tree without unknown markers passes in soft mode although coverage is incomplete.
	empty := t.TempDir()
	require.Equal(t, 0, runQuiet(t, "-soft", "-spec", spec, "-root", empty))
	require.Equal(t, 1, runQuiet(t, "-spec", spec, "-root", empty))
}

func TestRun_MarkdownReport(t *testing.T) {
	out := filepath.Join(t.TempDir(), "out.md")
	f, err := os.Create(out)
	require.NoError(t, err)
	code := run([]string{"-soft", "-markdown", "-spec", "testdata/spec.md", "-root", t.TempDir()}, f, os.Stderr)
	require.NoError(t, f.Close())
	require.Equal(t, 0, code)

	raw, err := os.ReadFile(out)
	require.NoError(t, err)
	text := string(raw)
	require.Contains(t, text, "| EC | Status | Levels | Missing |")
	require.Contains(t, text, "| EC-03 | missing | T-I, T-U | T-I, T-U |")
	require.Contains(t, text, "Total 10: ok 0, partial 0, missing 10.")
}

func runQuiet(t *testing.T, args ...string) int {
	t.Helper()
	devnull, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	require.NoError(t, err)
	defer func() { _ = devnull.Close() }()
	return run(args, devnull, devnull)
}

func TestWriteText_Summary(t *testing.T) {
	cases, markers := loadFixture(t)
	var buf bytes.Buffer
	Evaluate(cases, markers).WriteText(&buf)
	require.Contains(t, buf.String(), "total=10 ok=5 partial=2 missing=3 unknown_markers=1")
	require.Contains(t, buf.String(), "unknown\tEC-77\tinternal/domain/a/a_test.go:")
}

func TestRun_IntoReplacesOnlyTheGeneratedBlock(t *testing.T) {
	path := filepath.Join(t.TempDir(), "report.md")
	require.NoError(t, os.WriteFile(path, []byte("# Report\n\nhand-written intro\n\n"+BlockBegin+"\nstale\n"+BlockEnd+"\n\nhand-written outro\n"), 0o644))

	require.Equal(t, 0, runQuiet(t, "-soft", "-into", path, "-spec", "testdata/spec.md", "-root", t.TempDir()))

	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	text := string(raw)
	require.NotContains(t, text, "stale")
	require.Contains(t, text, "hand-written intro")
	require.Contains(t, text, "hand-written outro")
	require.Contains(t, text, "| EC-03 | missing | T-I, T-U | T-I, T-U |")
	require.Equal(t, 1, strings.Count(text, BlockBegin))

	// A second run gives the same file.
	require.Equal(t, 0, runQuiet(t, "-soft", "-into", path, "-spec", "testdata/spec.md", "-root", t.TempDir()))
	again, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, text, string(again))
}

func TestRun_IntoAppendsTheBlockToAFileWithoutMarkers(t *testing.T) {
	path := filepath.Join(t.TempDir(), "report.md")
	require.NoError(t, os.WriteFile(path, []byte("# Report"), 0o644))

	require.Equal(t, 0, runQuiet(t, "-soft", "-into", path, "-spec", "testdata/spec.md", "-root", t.TempDir()))

	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	require.True(t, strings.HasPrefix(string(raw), "# Report\n\n"+BlockBegin+"\n## EC status\n"))
	require.True(t, strings.HasSuffix(string(raw), BlockEnd+"\n"))
}

func TestRun_IntoRejectsUnbalancedMarkers(t *testing.T) {
	path := filepath.Join(t.TempDir(), "report.md")
	require.NoError(t, os.WriteFile(path, []byte(BlockEnd+"\n"+BlockBegin+"\n"), 0o644))

	require.Equal(t, 2, runQuiet(t, "-soft", "-into", path, "-spec", "testdata/spec.md", "-root", t.TempDir()))
}

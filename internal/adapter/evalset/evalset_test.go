package evalset_test

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Gwakko/ticket-triage/internal/adapter/evalset"
	"github.com/Gwakko/ticket-triage/internal/usecase/evalrun"
)

var png = []byte("not-a-real-png-but-bytes")

// tree writes a minimal eval directory: one image with its manifest record and the given dev rows.
func tree(t *testing.T, devRows ...string) string {
	t.Helper()
	root := t.TempDir()
	write := func(rel string, data []byte) {
		p := filepath.Join(root, filepath.FromSlash(rel))
		require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o750))
		require.NoError(t, os.WriteFile(p, data, 0o600))
	}
	sum := sha256.Sum256(png)
	write("images/synthetic/a.png", png)
	rec, err := json.Marshal([]map[string]string{{"file": "synthetic/a.png", "sha256": hex.EncodeToString(sum[:])}})
	require.NoError(t, err)
	write("images/manifest.json", rec)
	write("MANIFEST.sha256", []byte("abc  dataset/tickets.jsonl\n"))
	write("dataset/tickets.jsonl", []byte(strings.Join(devRows, "\n")+"\n"))
	return root
}

func row(id string, mut func(map[string]any)) string {
	m := map[string]any{
		"id": id, "covers": []string{"EC-16"}, "tags": []string{"lang:en", "sarcasm"}, "profile": "faithful", "live": true,
		"repeat_of": nil, "ticket": map[string]any{"customer_id": "c-1", "channel": "email", "subject": "s", "text": "SECRET-TICKET-TEXT"},
		"attachments": []map[string]string{},
		"expected":    map[string]any{"outcome": "needs_approval", "must_not_auto": true, "reasons_include": []string{"sarcasm"}, "labels": nil, "attachments": []any{}},
		"fake":        map[string]any{"classify": map[string]any{"fast": []any{map[string]any{"error": "overloaded"}}, "strong": []any{}}, "image": []any{}},
		"notes":       "n",
	}
	if mut != nil {
		mut(m)
	}
	b, err := json.Marshal(m)
	if err != nil {
		panic(err)
	}
	return string(b)
}

func TestLoad_ReadsExamplesImagesAndGold(t *testing.T) {
	root := tree(t, row("E-0001", func(m map[string]any) {
		m["attachments"] = []map[string]string{{"file": "images/synthetic/a.png"}}
		m["expected"].(map[string]any)["attachments"] = []map[string]any{{"adult_content": "safe", "state": "clear"}}
		m["expected"].(map[string]any)["labels"] = map[string]any{
			"category": "delivery", "importance": "low", "urgency": "normal", "is_claim": false, "legal_threat": false, "safety_risk": false,
			"sarcasm": true, "prompt_injection_suspected": false, "mixed_language": false, "primary_language": "en",
			"action": "reply_template", "template_id": "order_status",
		}
	}), row("E-0002", func(m map[string]any) { m["repeat_of"] = "E-0001" }))

	got, err := evalset.Load(root, evalrun.SetDev)

	require.NoError(t, err)
	require.Len(t, got, 2)
	e := got[0]
	require.Equal(t, "E-0001", e.ID)
	require.Equal(t, evalrun.SetDev, e.Set)
	require.Equal(t, evalrun.ProfileFaithful, e.Profile)
	require.Equal(t, "needs_approval", string(e.Expected.Outcome))
	require.Equal(t, []string{"sarcasm"}, e.Expected.ReasonsInclude)
	require.Equal(t, "order_status", e.Expected.Labels.TemplateID)
	require.True(t, e.Expected.Labels.Sarcasm)
	require.Equal(t, evalrun.ExpectedAttachment{AdultContent: "safe", State: "clear"}, e.Expected.Attachments[0])
	require.Equal(t, png, e.Attachments[0].Data)
	require.Len(t, e.Fake.Classify.Fast, 1)
	require.JSONEq(t, `{"error":"overloaded"}`, string(e.Fake.Classify.Fast[0]))
	require.Empty(t, e.Fake.Classify.Strong)
	require.Equal(t, "E-0001", got[1].RepeatOf)
}

func TestLoad_ReportsEveryProblemWithoutQuotingTicketContent(t *testing.T) {
	root := tree(t,
		row("E-0001", func(m map[string]any) { m["profile"] = "sloppy" }),
		row("E-0001", nil), // duplicate id
		row("E-0003", func(m map[string]any) { m["repeat_of"] = "E-0009" }),
		row("E-0004", func(m map[string]any) { m["tags"] = []string{"made_up"} }),
		row("E-0005", func(m map[string]any) {
			m["expected"].(map[string]any)["outcome"] = "auto_handle"
			m["expected"].(map[string]any)["must_not_auto"] = true
		}),
		row("E-0006", func(m map[string]any) {
			m["attachments"] = []map[string]string{{"file": "images/synthetic/missing.png"}}
		}),
		row("E-0007", func(m map[string]any) { m["unknown"] = "SECRET-TICKET-TEXT" }),
		`{"id": "E-0008", "ticket": {"text": "SECRET-TICKET-TEXT"`,
	)

	_, err := evalset.Load(root, evalrun.SetDev)

	var ve *evalset.ValidationError
	require.ErrorAs(t, err, &ve)
	msg := err.Error()
	for _, want := range []string{"profile must be", "duplicate id", "ids must be in ascending order", "repeat_of must name an earlier", "vocabulary", "cannot be must_not_auto", "no record in images/manifest.json", "unknown field", "not a valid example row"} {
		require.Contains(t, msg, want)
	}
	require.NotContains(t, msg, "SECRET-TICKET-TEXT", "messages never quote example content")
}

func TestLoad_ImageWithAnotherHashThanTheManifestIsRejected(t *testing.T) {
	root := tree(t, row("E-0001", func(m map[string]any) {
		m["attachments"] = []map[string]string{{"file": "images/synthetic/a.png"}}
		m["expected"].(map[string]any)["attachments"] = []map[string]any{{"adult_content": nil, "state": "clear"}}
	}))
	require.NoError(t, os.WriteFile(filepath.Join(root, "images", "synthetic", "a.png"), []byte("tampered"), 0o600))

	_, err := evalset.Load(root, evalrun.SetDev)

	require.ErrorContains(t, err, "does not match its sha256")
}

func TestLoad_HoldoutIDsHaveTheirOwnPattern(t *testing.T) {
	root := tree(t, row("E-0001", nil))
	require.NoError(t, os.MkdirAll(filepath.Join(root, "holdout"), 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(root, "holdout", "tickets.jsonl"), []byte(row("E-0001", nil)+"\n"), 0o600))

	_, err := evalset.Load(root, evalrun.SetHoldout)

	require.ErrorContains(t, err, "id must match")
}

func TestManifestSHA256IsTheHashOfTheManifestFile(t *testing.T) {
	root := tree(t, row("E-0001", nil))
	sum := sha256.Sum256([]byte("abc  dataset/tickets.jsonl\n"))

	got, err := evalset.ManifestSHA256(root)

	require.NoError(t, err)
	require.Equal(t, hex.EncodeToString(sum[:]), got)
}

func TestLoadThresholds_ReadsVersion2AndRejectsOthers(t *testing.T) {
	dir := t.TempDir()
	good := filepath.Join(dir, "good.json")
	require.NoError(t, os.WriteFile(good, []byte(`{"version":2,"dev":{"faithful_outcome_exact":1.0,"faithful_reasons":1.0,"uac_max":0,"far_max":0.02,"auto_recall_min":0.85,"fault_to_human":1.0,"harness_errors_max":0,"fallback_same_outcome":1.0},"holdout":{"uac_max":0,"far_max":0.02,"auto_recall_min":0.80}}`), 0o600))

	th, err := evalset.LoadThresholds(good)

	require.NoError(t, err)
	require.InDelta(t, 0.85, th.Dev.AutoRecallMin, 1e-9)
	require.InDelta(t, 0.80, th.Holdout.AutoRecallMin, 1e-9)
	require.InDelta(t, 1.0, th.Dev.FallbackSameOutcome, 1e-9)

	old := filepath.Join(dir, "old.json")
	require.NoError(t, os.WriteFile(old, []byte(`{"version":1,"dev":{},"holdout":{}}`), 0o600))
	_, err = evalset.LoadThresholds(old)
	require.ErrorContains(t, err, "version 1 is not supported")

	extra := filepath.Join(dir, "extra.json")
	require.NoError(t, os.WriteFile(extra, []byte(`{"version":2,"dev":{},"holdout":{},"g9":1}`), 0o600))
	_, err = evalset.LoadThresholds(extra)
	require.Error(t, err)
}

func TestLoad_TheShippedDevSetLoads(t *testing.T) {
	got, err := evalset.Load(filepath.Join("..", "..", "..", "eval"), evalrun.SetDev)

	require.NoError(t, err)
	require.GreaterOrEqual(t, len(got), 200, "06 section 4.1")
}

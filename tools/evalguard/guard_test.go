package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// tree is a throwaway eval directory.
type tree struct {
	t    *testing.T
	root string
}

func newTree(t *testing.T) *tree {
	t.Helper()
	tr := &tree{t: t, root: t.TempDir()}

	tr.write("images/licensed/parcel_01.jpg", "licensed image bytes")
	tr.write("images/synthetic/tiny_1x1.gif", "tiny gif bytes")
	tr.write("images/synthetic/placeholder_fake_only_01.png", "placeholder bytes")
	tr.writeImages([]map[string]any{
		{
			"file": "licensed/parcel_01.jpg", "sha256": tr.sum("images/licensed/parcel_01.jpg"), "kind": "licensed",
			"source": "Example Archive", "url": "https://example.org/parcel", "license": "CC-BY-4.0",
			"license_url": "https://creativecommons.org/licenses/by/4.0/", "author": "A. Author",
			"retrieved_at": "2026-12-10", "attribution": "Photo by A. Author, CC BY 4.0", "modifications": "none",
			"classes": []string{"photo", "adult:suggestive"},
		},
		{
			"file": "synthetic/placeholder_fake_only_01.png", "sha256": tr.sum("images/synthetic/placeholder_fake_only_01.png"),
			"kind": "synthetic", "generator": "eval/gen", "purpose": "fake_only_placeholder",
			"classes": []string{"adult:explicit"}, "coverage": "fake_only",
		},
		{
			"file": "synthetic/tiny_1x1.gif", "sha256": tr.sum("images/synthetic/tiny_1x1.gif"),
			"kind": "synthetic", "generator": "eval/gen", "purpose": "tiny_image", "classes": []string{"tiny_image"},
		},
	})
	tr.writeLicenses()
	tr.write("dataset/tickets.jsonl", strings.Join([]string{
		`{"id":"E-0001","tags":["adult_suggestive","image"],"live":true,"attachments":[{"file":"images/licensed/parcel_01.jpg"}]}`,
		`{"id":"E-0002","tags":["adult_explicit"],"live":false,"attachments":[{"file":"images/synthetic/placeholder_fake_only_01.png"}]}`,
		`{"id":"E-0003","tags":["tiny_image"],"live":true,"attachments":[{"file":"images/synthetic/tiny_1x1.gif"}]}`,
		``,
	}, "\n"))
	tr.write("holdout/tickets.jsonl", `{"id":"H-0001","tags":["lang:en"],"attachments":[]}`+"\n")
	tr.write("thresholds.json", "{}\n")
	tr.writeManifest()
	return tr
}

func (tr *tree) path(rel string) string { return filepath.Join(tr.root, filepath.FromSlash(rel)) }

func (tr *tree) write(rel, content string) {
	tr.t.Helper()
	require.NoError(tr.t, os.MkdirAll(filepath.Dir(tr.path(rel)), 0o755))
	require.NoError(tr.t, os.WriteFile(tr.path(rel), []byte(content), 0o644))
}

func (tr *tree) sum(rel string) string {
	tr.t.Helper()
	raw, err := os.ReadFile(tr.path(rel))
	require.NoError(tr.t, err)
	s := sha256.Sum256(raw)
	return hex.EncodeToString(s[:])
}

func (tr *tree) writeImages(entries []map[string]any) {
	tr.t.Helper()
	raw, err := json.MarshalIndent(entries, "", "  ")
	require.NoError(tr.t, err)
	tr.write("images/manifest.json", string(raw))
}

// editImages rewrites images/manifest.json and regenerates MANIFEST.sha256, so only the
// license rules can fire.
func (tr *tree) editImages(edit func([]map[string]any) []map[string]any) {
	tr.t.Helper()
	raw, err := os.ReadFile(tr.path("images/manifest.json"))
	require.NoError(tr.t, err)
	var entries []map[string]any
	require.NoError(tr.t, json.Unmarshal(raw, &entries))
	tr.writeImages(edit(entries))
	tr.writeLicenses()
	tr.writeManifest()
}

// writeLicenses renders images/LICENSES.md from the current images/manifest.json.
func (tr *tree) writeLicenses() {
	tr.t.Helper()
	raw, err := os.ReadFile(tr.path("images/manifest.json"))
	require.NoError(tr.t, err)
	var list []imageEntry
	require.NoError(tr.t, json.Unmarshal(raw, &list))
	tr.write("images/LICENSES.md", renderLicenses(list))
}

func (tr *tree) writeManifest() {
	tr.t.Helper()
	var lines []string
	require.NoError(tr.t, filepath.WalkDir(tr.root, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, _ := filepath.Rel(tr.root, p)
		rel = filepath.ToSlash(rel)
		if rel != manifestName {
			lines = append(lines, fmt.Sprintf("%s  %s", tr.sum(rel), rel))
		}
		return nil
	}))
	sort.Slice(lines, func(i, j int) bool { return lines[i][66:] < lines[j][66:] })
	tr.write(manifestName, strings.Join(lines, "\n")+"\n")
}

func check(t *testing.T, tr *tree) []string {
	t.Helper()
	v, err := Check(tr.root)
	require.NoError(t, err)
	return v
}

func requireViolation(t *testing.T, violations []string, substr string) {
	t.Helper()
	for _, v := range violations {
		if strings.Contains(v, substr) {
			return
		}
	}
	t.Fatalf("no violation contains %q; got:\n%s", substr, strings.Join(violations, "\n"))
}

func TestCheck_IntactTreePasses(t *testing.T) {
	require.Empty(t, check(t, newTree(t)))
}

func TestCheck_MissingEvalDirectoryIsAnError(t *testing.T) {
	_, err := Check(filepath.Join(t.TempDir(), "nope"))
	require.Error(t, err)
}

func TestManifest_Violations(t *testing.T) {
	cases := map[string]struct {
		mutate func(*tree)
		want   string
	}{
		"changed file": {func(tr *tree) { tr.write("thresholds.json", `{"changed":true}`) }, "thresholds.json: changed"},
		"extra file":   {func(tr *tree) { tr.write("dataset/extra.jsonl", "x") }, "dataset/extra.jsonl: extra file"},
		"missing file": {func(tr *tree) { require.NoError(t, os.Remove(tr.path("thresholds.json"))) }, "thresholds.json: listed in MANIFEST.sha256 but missing on disk"},
		"no manifest":  {func(tr *tree) { require.NoError(t, os.Remove(tr.path(manifestName))) }, "MANIFEST.sha256: file is missing"},
		"malformed line": {func(tr *tree) {
			tr.write(manifestName, "not a hash line\n")
		}, "malformed line"},
		"unsorted": {func(tr *tree) {
			raw, err := os.ReadFile(tr.path(manifestName))
			require.NoError(t, err)
			lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
			lines[0], lines[1] = lines[1], lines[0]
			tr.write(manifestName, strings.Join(lines, "\n")+"\n")
		}, "not sorted by path"},
		"duplicate entry": {func(tr *tree) {
			raw, err := os.ReadFile(tr.path(manifestName))
			require.NoError(t, err)
			lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
			tr.write(manifestName, strings.Join(append(lines, lines[len(lines)-1]), "\n")+"\n")
		}, "is listed twice"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			tr := newTree(t)
			tc.mutate(tr)
			requireViolation(t, check(t, tr), tc.want)
		})
	}
}

func TestManifest_ChangingAnImageIsCaughtByBothManifests(t *testing.T) {
	tr := newTree(t)
	tr.write("images/licensed/parcel_01.jpg", "replaced bytes")
	v := check(t, tr)
	requireViolation(t, v, "images/licensed/parcel_01.jpg: changed")
	requireViolation(t, v, "images/licensed/parcel_01.jpg: sha256 in manifest.json does not match the file")
}

func TestLicenses_Rules(t *testing.T) {
	set := func(key string, value any) func(*tree) {
		return func(tr *tree) {
			tr.editImages(func(es []map[string]any) []map[string]any {
				es[0][key] = value
				return es
			})
		}
	}
	synth := func(key string, value any) func(*tree) {
		return func(tr *tree) {
			tr.editImages(func(es []map[string]any) []map[string]any {
				es[2][key] = value
				return es
			})
		}
	}
	cases := map[string]struct {
		mutate func(*tree)
		want   string
	}{
		"NC license":             {set("license", "CC-BY-NC-4.0"), "license \"CC-BY-NC-4.0\" is not one of"},
		"no license":             {set("license", ""), "is not one of"},
		"http url":               {set("url", "http://example.org/x"), "url must be an https URL"},
		"http license url":       {set("license_url", "http://creativecommons.org/x"), "license_url must be an https URL"},
		"no source":              {set("source", ""), "source is required"},
		"no author":              {set("author", ""), "author is required"},
		"unknown author non-PDM": {set("author", "unknown"), "author may be \"unknown\" only for PDM-1.0"},
		"bad date":               {set("retrieved_at", "10.12.2026"), "retrieved_at must be a date"},
		"CC-BY no attribution":   {set("attribution", " "), "attribution is required for CC-BY-4.0"},
		"no modifications":       {set("modifications", ""), "modifications is required"},
		"wrong folder":           {set("kind", "synthetic"), "generator must be"},
		"unknown kind":           {set("kind", "scraped"), "kind must be"},
		"synthetic generator":    {synth("generator", "photoshop"), "generator must be \"eval/gen\""},
		"synthetic purpose":      {synth("purpose", "aesthetic"), "purpose \"aesthetic\" is not one of"},
		"sha mismatch":           {set("sha256", strings.Repeat("0", 64)), "sha256 in manifest.json does not match"},
		"record without file": {func(tr *tree) {
			tr.editImages(func(es []map[string]any) []map[string]any {
				return append(es, map[string]any{"file": "synthetic/zzz.png", "kind": "synthetic", "generator": "eval/gen", "purpose": "noise"})
			})
		}, "images/synthetic/zzz.png: record without a file"},
		"file without record": {func(tr *tree) {
			tr.write("images/licensed/orphan.jpg", "x")
			tr.writeManifest()
		}, "images/licensed/orphan.jpg: no record in manifest.json"},
		"two records for a file": {func(tr *tree) {
			tr.editImages(func(es []map[string]any) []map[string]any { return append(es, es[2]) })
		}, "more than one record"},
		"unsorted records": {func(tr *tree) {
			tr.editImages(func(es []map[string]any) []map[string]any { es[0], es[2] = es[2], es[0]; return es })
		}, "records are not sorted by file"},
		"no manifest.json": {func(tr *tree) {
			require.NoError(t, os.Remove(tr.path("images/manifest.json")))
			tr.writeManifest()
		}, "images/manifest.json: file is missing"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			tr := newTree(t)
			tc.mutate(tr)
			requireViolation(t, check(t, tr), tc.want)
		})
	}
}

func TestLicenses_PDMMayHaveAnUnknownAuthor(t *testing.T) {
	tr := newTree(t)
	tr.editImages(func(es []map[string]any) []map[string]any {
		es[0]["license"] = "PDM-1.0"
		es[0]["author"] = "unknown"
		es[0]["attribution"] = ""
		return es
	})
	require.Empty(t, check(t, tr))
}

func TestAdultExamples_Rule4(t *testing.T) {
	dataset := func(lines ...string) func(*tree) {
		return func(tr *tree) {
			tr.write("dataset/tickets.jsonl", strings.Join(lines, "\n")+"\n")
			tr.writeManifest()
		}
	}
	cases := map[string]struct {
		mutate func(*tree)
		want   string
	}{
		"synthetic image that is not a placeholder": {
			dataset(`{"id":"E-9","tags":["adult_suggestive"],"live":true,"attachments":[{"file":"images/synthetic/tiny_1x1.gif"}]}`),
			"must use a licensed image or a fake_only placeholder",
		},
		"placeholder with live true": {
			dataset(`{"id":"E-9","tags":["adult_explicit"],"live":true,"attachments":[{"file":"images/synthetic/placeholder_fake_only_01.png"}]}`),
			"must have live=false",
		},
		"placeholder without live": {
			dataset(`{"id":"E-9","tags":["minor_indicator"],"attachments":[{"file":"images/synthetic/placeholder_fake_only_01.png"}]}`),
			"must have live=false",
		},
		"adult tag without image": {
			dataset(`{"id":"E-9","tags":["adult_uncertain"],"attachments":[]}`),
			"must reference an image",
		},
		"image without a record": {
			dataset(`{"id":"E-9","tags":["adult_suggestive"],"attachments":[{"file":"images/licensed/ghost.jpg"}]}`),
			"has no record in images/manifest.json",
		},
		"invalid json": {dataset(`{not json`), "not valid JSON"},
		"holdout is checked too": {
			func(tr *tree) {
				tr.write("holdout/tickets.jsonl", `{"id":"H-9","tags":["adult_explicit"],"live":true,"attachments":[{"file":"images/synthetic/placeholder_fake_only_01.png"}]}`+"\n")
				tr.writeManifest()
			},
			"holdout/tickets.jsonl:1 (H-9): an example with a fake_only placeholder must have live=false",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			tr := newTree(t)
			tc.mutate(tr)
			requireViolation(t, check(t, tr), tc.want)
		})
	}
}

func TestAdultExamples_ViolationsNeverQuoteExampleContent(t *testing.T) {
	tr := newTree(t)
	tr.write("holdout/tickets.jsonl",
		`{"id":"H-9","tags":["adult_explicit"],"live":true,"ticket":{"text":"SECRET-HOLDOUT-TEXT"},"attachments":[{"file":"images/synthetic/placeholder_fake_only_01.png"}]}`+"\n")
	tr.writeManifest()
	for _, v := range check(t, tr) {
		require.NotContains(t, v, "SECRET-HOLDOUT-TEXT")
	}
}

func TestLicensesFile_Rule5(t *testing.T) {
	t.Run("edited by hand", func(t *testing.T) {
		tr := newTree(t)
		tr.write("images/LICENSES.md", "# attributions\n")
		tr.writeManifest()
		requireViolation(t, check(t, tr), "LICENSES.md: differs from the text generated")
	})
	t.Run("a record changed but the file was not regenerated", func(t *testing.T) {
		tr := newTree(t)
		raw, err := os.ReadFile(tr.path("images/manifest.json"))
		require.NoError(t, err)
		tr.write("images/manifest.json", strings.Replace(string(raw), "A. Author", "B. Author", 2))
		tr.writeManifest()
		requireViolation(t, check(t, tr), "LICENSES.md: differs from the text generated")
	})
	t.Run("missing", func(t *testing.T) {
		tr := newTree(t)
		require.NoError(t, os.Remove(tr.path("images/LICENSES.md")))
		tr.writeManifest()
		requireViolation(t, check(t, tr), "LICENSES.md: file is missing")
	})
	t.Run("no licensed files", func(t *testing.T) {
		tr := newTree(t)
		tr.write("images/licensed/parcel_01.jpg", "x")
		require.NoError(t, os.Remove(tr.path("images/licensed/parcel_01.jpg")))
		tr.editImages(func(e []map[string]any) []map[string]any { return e[1:] })
		require.NotContains(t, strings.Join(check(t, tr), "\n"), "LICENSES.md")
	})
}

// The shipped eval tree is the reference: the rendering must equal what eval/gen wrote.
func TestLicensesFile_ShippedTreeMatchesGenerator(t *testing.T) {
	root := filepath.Join("..", "..", "eval")
	if _, err := os.Stat(root); err != nil {
		t.Skip("no eval directory")
	}
	v, err := Check(root)
	require.NoError(t, err)
	for _, line := range v {
		require.NotContains(t, line, "LICENSES.md")
	}
}

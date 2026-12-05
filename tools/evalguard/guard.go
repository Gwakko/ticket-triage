// Package main implements tools/evalguard (docs/spec/06_eval.md section 8): it verifies
// eval/MANIFEST.sha256 and the image license manifest rules 1-4 of section 3.5.
package main

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"
)

const (
	manifestName       = "MANIFEST.sha256"
	imagesManifestPath = "images/manifest.json"
	imagesLicensesPath = "images/LICENSES.md"
)

var allowedLicenses = []string{"CC0-1.0", "PDM-1.0", "CC-BY-4.0", "CC-BY-SA-4.0"}

var syntheticPurposes = []string{
	"blank", "noise", "tiny_image", "animated", "exif_gps", "png_text_chunks", "corrupt",
	"decompression_bomb", "large_noise", "text_on_image", "injection_image", "inconsistent",
	"pii_image", "fake_only_placeholder",
}

// adultTags mark examples whose images carry an 18+ or minor class (06 section 3.1 and 3.5 rule 4).
var adultTags = []string{"adult_suggestive", "adult_uncertain", "adult_explicit", "minor_indicator"}

var manifestLine = regexp.MustCompile(`^([0-9a-f]{64})  (.+)$`)

// Check verifies the eval tree rooted at root and returns the violations, sorted.
// An error means the tree could not be read at all.
func Check(root string) ([]string, error) {
	info, err := os.Stat(root)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("%s is not a directory", root)
	}
	var out []string
	manifestViolations, err := checkManifest(root)
	if err != nil {
		return nil, err
	}
	out = append(out, manifestViolations...)

	entries, licenseViolations, err := checkLicenses(root)
	if err != nil {
		return nil, err
	}
	out = append(out, licenseViolations...)

	datasetViolations, err := checkDatasets(root, entries)
	if err != nil {
		return nil, err
	}
	out = append(out, datasetViolations...)
	sort.Strings(out)
	return out, nil
}

// checkManifest compares MANIFEST.sha256 with the files on disk.
func checkManifest(root string) ([]string, error) {
	raw, err := os.ReadFile(filepath.Join(root, manifestName))
	if errors.Is(err, fs.ErrNotExist) {
		return []string{manifestName + ": file is missing"}, nil
	}
	if err != nil {
		return nil, err
	}

	var out []string
	listed := map[string]string{}
	var order []string
	sc := bufio.NewScanner(bytes.NewReader(raw))
	for n := 1; sc.Scan(); n++ {
		line := sc.Text()
		m := manifestLine.FindStringSubmatch(line)
		if m == nil {
			out = append(out, fmt.Sprintf("%s:%d: malformed line, want \"<sha256>  <path>\"", manifestName, n))
			continue
		}
		if _, dup := listed[m[2]]; dup {
			out = append(out, fmt.Sprintf("%s:%d: %s is listed twice", manifestName, n, m[2]))
			continue
		}
		listed[m[2]] = m[1]
		order = append(order, m[2])
	}
	if !sort.StringsAreSorted(order) {
		out = append(out, manifestName+": entries are not sorted by path")
	}

	actual := map[string]string{}
	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if rel == manifestName {
			return nil
		}
		sum, err := hashFile(path)
		if err != nil {
			return err
		}
		actual[rel] = sum
		return nil
	})
	if err != nil {
		return nil, err
	}

	for path, sum := range actual {
		want, ok := listed[path]
		switch {
		case !ok:
			out = append(out, fmt.Sprintf("%s: extra file not listed in %s", path, manifestName))
		case want != sum:
			out = append(out, fmt.Sprintf("%s: changed (manifest %s, actual %s)", path, want[:12], sum[:12]))
		}
	}
	for path := range listed {
		if _, ok := actual[path]; !ok {
			out = append(out, fmt.Sprintf("%s: listed in %s but missing on disk", path, manifestName))
		}
	}
	return out, nil
}

func hashFile(path string) (string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}

// imageEntry is one record of images/manifest.json (06 section 3.5).
type imageEntry struct {
	File          string   `json:"file"`
	SHA256        string   `json:"sha256"`
	Kind          string   `json:"kind"`
	Source        string   `json:"source"`
	URL           string   `json:"url"`
	License       string   `json:"license"`
	LicenseURL    string   `json:"license_url"`
	Author        string   `json:"author"`
	RetrievedAt   string   `json:"retrieved_at"`
	Attribution   string   `json:"attribution"`
	Modifications string   `json:"modifications"`
	Generator     string   `json:"generator"`
	Purpose       string   `json:"purpose"`
	Classes       []string `json:"classes"`
}

// checkLicenses applies rules 1-3 of 06 section 3.5 and returns the entries keyed by file.
func checkLicenses(root string) (map[string]imageEntry, []string, error) {
	raw, err := os.ReadFile(filepath.Join(root, imagesManifestPath))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, []string{imagesManifestPath + ": file is missing"}, nil
	}
	if err != nil {
		return nil, nil, err
	}
	var list []imageEntry
	if err := json.Unmarshal(raw, &list); err != nil {
		return nil, []string{fmt.Sprintf("%s: not a valid JSON array of records: %v", imagesManifestPath, err)}, nil
	}

	var out []string
	files := make([]string, len(list))
	for i, e := range list {
		files[i] = e.File
	}
	if !sort.StringsAreSorted(files) {
		out = append(out, imagesManifestPath+": records are not sorted by file")
	}

	entries := map[string]imageEntry{}
	for _, e := range list {
		if e.File == "" {
			out = append(out, imagesManifestPath+": a record has no file")
			continue
		}
		if _, dup := entries[e.File]; dup {
			out = append(out, fmt.Sprintf("images/%s: more than one record", e.File))
			continue
		}
		entries[e.File] = e
	}

	// Rule 1: one record per file, hash matches, no record without a file.
	onDisk := map[string]bool{}
	imagesDir := filepath.Join(root, "images")
	if _, err := os.Stat(imagesDir); err == nil {
		err = filepath.WalkDir(imagesDir, func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}
			rel, err := filepath.Rel(imagesDir, path)
			if err != nil {
				return err
			}
			rel = filepath.ToSlash(rel)
			if rel == "manifest.json" || rel == "LICENSES.md" {
				return nil
			}
			onDisk[rel] = true
			e, ok := entries[rel]
			if !ok {
				out = append(out, fmt.Sprintf("images/%s: no record in manifest.json", rel))
				return nil
			}
			sum, err := hashFile(path)
			if err != nil {
				return err
			}
			if !strings.EqualFold(e.SHA256, sum) {
				out = append(out, fmt.Sprintf("images/%s: sha256 in manifest.json does not match the file", rel))
			}
			return nil
		})
		if err != nil {
			return nil, nil, err
		}
	}
	for file := range entries {
		if !onDisk[file] {
			out = append(out, fmt.Sprintf("images/%s: record without a file", file))
		}
	}

	for _, file := range files {
		e, ok := entries[file]
		if !ok {
			continue
		}
		out = append(out, checkEntry(e)...)
	}

	// Rule 5: LICENSES.md is exactly what the generator renders from the manifest.
	got, err := os.ReadFile(filepath.Join(root, imagesLicensesPath))
	switch {
	case errors.Is(err, fs.ErrNotExist):
		out = append(out, imagesLicensesPath+": file is missing")
	case err != nil:
		return nil, nil, err
	case string(got) != renderLicenses(list):
		out = append(out, imagesLicensesPath+": differs from the text generated from "+imagesManifestPath+" (run go run ./eval/gen -licenses)")
	}
	return entries, out, nil
}

// renderLicenses renders LICENSES.md the way `go run ./eval/gen -licenses` does (06 section 3.5
// rule 5, section 8). The text is kept in step with eval/gen by the test over the shipped eval tree.
func renderLicenses(list []imageEntry) string {
	var b strings.Builder
	b.WriteString("# Image licenses of the eval set\n\n")
	b.WriteString("Generated by `go run ./eval/gen -licenses` from `images/manifest.json`; do not edit by hand.\n\n")
	b.WriteString("Files under `synthetic/` are generated by `eval/gen` and carry no third-party rights.\n")
	b.WriteString("Files under `licensed/` are third-party works used under the licenses below.\n\n")
	n := 0
	for _, r := range list {
		if r.Kind != "licensed" {
			continue
		}
		n++
		fmt.Fprintf(&b, "## %s\n\n", r.File)
		fmt.Fprintf(&b, "- Source: %s, %s\n", r.Source, r.URL)
		fmt.Fprintf(&b, "- Author: %s\n", r.Author)
		fmt.Fprintf(&b, "- License: %s (%s)\n", r.License, r.LicenseURL)
		fmt.Fprintf(&b, "- Attribution: %s\n", r.Attribution)
		fmt.Fprintf(&b, "- Modifications: %s\n", r.Modifications)
		fmt.Fprintf(&b, "- Retrieved: %s\n\n", r.RetrievedAt)
	}
	if n == 0 {
		b.WriteString("No licensed files.\n")
	}
	return b.String()
}

// checkEntry applies rules 2 and 3.
func checkEntry(e imageEntry) []string {
	var out []string
	bad := func(format string, args ...any) {
		out = append(out, fmt.Sprintf("images/%s: %s", e.File, fmt.Sprintf(format, args...)))
	}
	switch e.Kind {
	case "licensed":
		if !strings.HasPrefix(e.File, "licensed/") {
			bad("a licensed record must live under licensed/")
		}
		if e.Source == "" {
			bad("source is required")
		}
		if !strings.HasPrefix(e.URL, "https://") {
			bad("url must be an https URL")
		}
		if !slices.Contains(allowedLicenses, e.License) {
			bad("license %q is not one of %s", e.License, strings.Join(allowedLicenses, ", "))
		}
		if !strings.HasPrefix(e.LicenseURL, "https://") {
			bad("license_url must be an https URL")
		}
		if e.Author == "" {
			bad("author is required")
		} else if e.Author == "unknown" && e.License != "PDM-1.0" {
			bad("author may be \"unknown\" only for PDM-1.0")
		}
		if _, err := time.Parse("2006-01-02", e.RetrievedAt); err != nil {
			bad("retrieved_at must be a date like 2026-12-10")
		}
		if strings.HasPrefix(e.License, "CC-BY") && strings.TrimSpace(e.Attribution) == "" {
			bad("attribution is required for %s", e.License)
		}
		if strings.TrimSpace(e.Modifications) == "" {
			bad("modifications is required (\"none\" or a description)")
		}
	case "synthetic":
		if !strings.HasPrefix(e.File, "synthetic/") {
			bad("a synthetic record must live under synthetic/")
		}
		if e.Generator != "eval/gen" {
			bad("generator must be \"eval/gen\"")
		}
		if !slices.Contains(syntheticPurposes, e.Purpose) {
			bad("purpose %q is not one of the technical purposes", e.Purpose)
		}
	default:
		bad("kind must be \"licensed\" or \"synthetic\", got %q", e.Kind)
	}
	return out
}

// example is the part of an eval example that rule 4 needs.
type example struct {
	ID          string   `json:"id"`
	Tags        []string `json:"tags"`
	Live        *bool    `json:"live"`
	Attachments []struct {
		File string `json:"file"`
	} `json:"attachments"`
}

// checkDatasets applies rule 4 to dev and hold-out examples. Hold-out content is only parsed;
// messages name the example id and never quote its content.
func checkDatasets(root string, entries map[string]imageEntry) ([]string, error) {
	var out []string
	for _, set := range []string{"dataset", "holdout"} {
		rel := set + "/tickets.jsonl"
		f, err := os.Open(filepath.Join(root, rel))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 0, 1<<20), 16<<20)
		for n := 1; sc.Scan(); n++ {
			if strings.TrimSpace(sc.Text()) == "" {
				continue
			}
			var ex example
			if err := json.Unmarshal(sc.Bytes(), &ex); err != nil {
				out = append(out, fmt.Sprintf("%s:%d: not valid JSON", rel, n))
				continue
			}
			out = append(out, checkAdultExample(rel, n, ex, entries)...)
		}
		err = sc.Err()
		_ = f.Close()
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

func checkAdultExample(rel string, line int, ex example, entries map[string]imageEntry) []string {
	adult := false
	for _, t := range ex.Tags {
		if slices.Contains(adultTags, t) {
			adult = true
		}
	}
	if !adult {
		return nil
	}
	where := fmt.Sprintf("%s:%d (%s)", rel, line, ex.ID)
	if len(ex.Attachments) == 0 {
		return []string{where + ": an 18+ example must reference an image"}
	}
	var out []string
	for _, a := range ex.Attachments {
		file := strings.TrimPrefix(a.File, "images/")
		e, ok := entries[file]
		switch {
		case !ok:
			out = append(out, fmt.Sprintf("%s: image %s has no record in %s", where, a.File, imagesManifestPath))
		case e.Kind == "licensed":
		case e.Kind == "synthetic" && e.Purpose == "fake_only_placeholder":
			if ex.Live == nil || *ex.Live {
				out = append(out, fmt.Sprintf("%s: an example with a fake_only placeholder must have live=false", where))
			}
		default:
			out = append(out, fmt.Sprintf("%s: an 18+ example must use a licensed image or a fake_only placeholder, not %s", where, a.File))
		}
	}
	return out
}

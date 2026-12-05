// Package main implements tools/eccheck: it checks that every edge case (EC) of
// docs/spec/05_edge_cases.md has a test marker on every test level listed in its row.
package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"go/build/constraint"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// Test levels of 05_edge_cases.md ("Уровни тестов и маркеры").
const (
	LevelUnit        = "T-U"
	LevelFlow        = "T-F"
	LevelIntegration = "T-I"
	LevelAPI         = "T-A"
	LevelEval        = "T-EV"
)

var knownLevels = map[string]bool{LevelUnit: true, LevelFlow: true, LevelIntegration: true, LevelAPI: true, LevelEval: true}

// Case is one row of the EC table.
type Case struct {
	ID     string
	Title  string
	Levels []string
}

// Marker is one "// Covers: EC-nn" comment (or one eval "covers" entry) at one test level.
type Marker struct {
	EC    string
	Level string
	File  string
	Line  int
}

// Status of one EC.
type Status string

// Possible EC statuses.
const (
	StatusOK      Status = "ok"      // every listed level has a marker
	StatusPartial Status = "partial" // some, not all
	StatusMissing Status = "missing" // none
)

// Row is the result for one EC.
type Row struct {
	Case
	Found   []string
	Missing []string
	Status  Status
}

// Report is the result of a check.
type Report struct {
	Rows    []Row
	Unknown []Marker // markers that name an EC absent from the spec
}

var (
	ecRow      = regexp.MustCompile(`^\|\s*(EC-\d+)\s*\|`)
	coversLine = regexp.MustCompile(`^\s*//\s*Covers:\s*(.+?)\s*$`)
	ecID       = regexp.MustCompile(`EC-\d+`)
)

// ParseSpec reads the EC table rows. A row has five cells: ID, case, condition, behaviour, levels.
func ParseSpec(r io.Reader) ([]Case, error) {
	var cases []Case
	seen := map[string]bool{}
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), 1<<20)
	for n := 1; sc.Scan(); n++ {
		line := sc.Text()
		m := ecRow.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		cells := strings.Split(strings.TrimSpace(line), "|")
		// leading and trailing empty cells around the outer pipes
		cells = cells[1 : len(cells)-1]
		if len(cells) != 5 {
			return nil, fmt.Errorf("spec line %d: %s has %d cells, want 5", n, m[1], len(cells))
		}
		if seen[m[1]] {
			return nil, fmt.Errorf("spec line %d: %s is defined twice", n, m[1])
		}
		seen[m[1]] = true
		var levels []string
		for _, l := range strings.Split(cells[4], ",") {
			l = strings.TrimSpace(l)
			if !knownLevels[l] {
				return nil, fmt.Errorf("spec line %d: %s has unknown test level %q", n, m[1], l)
			}
			levels = append(levels, l)
		}
		cases = append(cases, Case{ID: m[1], Title: strings.TrimSpace(cells[1]), Levels: levels})
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	if len(cases) == 0 {
		return nil, fmt.Errorf("no EC rows found in the spec")
	}
	return cases, nil
}

// Scan finds markers in root: Go test files (level from path and build tag) and eval examples.
func Scan(root string) ([]Marker, error) {
	var markers []Marker
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if d.IsDir() {
			switch d.Name() {
			case ".git", "vendor", "testdata", "node_modules":
				return filepath.SkipDir
			}
			if rel == "docs" || rel == "eval/holdout" {
				return filepath.SkipDir
			}
			return nil
		}
		switch {
		case strings.HasSuffix(path, "_test.go"):
			ms, err := scanGoTest(path, rel)
			if err != nil {
				return err
			}
			markers = append(markers, ms...)
		case rel == "eval/dataset/tickets.jsonl":
			ms, err := scanEvalDataset(path, rel)
			if err != nil {
				return err
			}
			markers = append(markers, ms...)
		}
		return nil
	})
	return markers, err
}

func scanGoTest(path, rel string) ([]Marker, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	level := goLevel(rel, hasIntegrationTag(raw))
	var out []Marker
	sc := bufio.NewScanner(bytes.NewReader(raw))
	sc.Buffer(make([]byte, 0, 64*1024), 1<<20)
	for n := 1; sc.Scan(); n++ {
		m := coversLine.FindStringSubmatch(sc.Text())
		if m == nil {
			continue
		}
		for _, id := range ecID.FindAllString(m[1], -1) {
			out = append(out, Marker{EC: id, Level: level, File: rel, Line: n})
		}
	}
	return out, sc.Err()
}

// goLevel maps a test file to its level by location and build tag (05, level table).
func goLevel(rel string, integration bool) string {
	dir := filepath.ToSlash(filepath.Dir(rel))
	switch {
	case integration && dir == "internal/adapter/httpapi":
		return LevelAPI
	case integration:
		return LevelIntegration
	case dir == "internal/usecase/triage" || dir == "internal/usecase/processticket":
		return LevelFlow
	default:
		return LevelUnit
	}
}

// hasIntegrationTag reports whether the file carries a //go:build constraint that requires the
// integration tag.
func hasIntegrationTag(src []byte) bool {
	sc := bufio.NewScanner(bytes.NewReader(src))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "//") && !strings.HasPrefix(line, "//go:build") {
			continue
		}
		if !strings.HasPrefix(line, "//go:build") {
			return false // first code line reached
		}
		expr, err := constraint.Parse(line)
		if err != nil {
			return false
		}
		// The file needs the integration tag when it is built with every tag but not without that one.
		return expr.Eval(func(string) bool { return true }) &&
			!expr.Eval(func(tag string) bool { return tag != "integration" })
	}
	return false
}

func scanEvalDataset(path, rel string) ([]Marker, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	var out []Marker
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 1<<20), 16<<20)
	for n := 1; sc.Scan(); n++ {
		if strings.TrimSpace(sc.Text()) == "" {
			continue
		}
		var ex struct {
			Covers []string `json:"covers"`
		}
		if err := json.Unmarshal(sc.Bytes(), &ex); err != nil {
			return nil, fmt.Errorf("%s:%d: %w", rel, n, err)
		}
		for _, id := range ex.Covers {
			out = append(out, Marker{EC: id, Level: LevelEval, File: rel, Line: n})
		}
	}
	return out, sc.Err()
}

// Evaluate matches markers against the cases.
func Evaluate(cases []Case, markers []Marker) Report {
	byEC := map[string]map[string]bool{}
	known := map[string]bool{}
	for _, c := range cases {
		known[c.ID] = true
	}
	var rep Report
	for _, m := range markers {
		if !known[m.EC] {
			rep.Unknown = append(rep.Unknown, m)
			continue
		}
		if byEC[m.EC] == nil {
			byEC[m.EC] = map[string]bool{}
		}
		byEC[m.EC][m.Level] = true
	}
	for _, c := range cases {
		row := Row{Case: c}
		for _, l := range c.Levels {
			if byEC[c.ID][l] {
				row.Found = append(row.Found, l)
			} else {
				row.Missing = append(row.Missing, l)
			}
		}
		switch {
		case len(row.Missing) == 0:
			row.Status = StatusOK
		case len(row.Found) == 0:
			row.Status = StatusMissing
		default:
			row.Status = StatusPartial
		}
		rep.Rows = append(rep.Rows, row)
	}
	sort.Slice(rep.Rows, func(i, j int) bool { return ecNumber(rep.Rows[i].ID) < ecNumber(rep.Rows[j].ID) })
	sort.Slice(rep.Unknown, func(i, j int) bool {
		a, b := rep.Unknown[i], rep.Unknown[j]
		if a.File != b.File {
			return a.File < b.File
		}
		return a.Line < b.Line
	})
	return rep
}

func ecNumber(id string) int {
	n, _ := strconv.Atoi(strings.TrimPrefix(id, "EC-"))
	return n
}

// Counts returns how many rows have each status.
func (r Report) Counts() map[Status]int {
	c := map[Status]int{}
	for _, row := range r.Rows {
		c[row.Status]++
	}
	return c
}

// Failed reports whether strict mode must fail: any EC is not fully covered or a marker is unknown.
func (r Report) Failed() bool {
	return len(r.Unknown) > 0 || r.Counts()[StatusOK] != len(r.Rows)
}

// WriteText prints one line per EC and a summary.
func (r Report) WriteText(w io.Writer) {
	for _, row := range r.Rows {
		pf(w, "%s\t%s\tlevels=%s", row.ID, row.Status, strings.Join(row.Levels, ","))
		if len(row.Missing) > 0 {
			pf(w, "\tmissing=%s", strings.Join(row.Missing, ","))
		}
		pf(w, "\n")
	}
	for _, m := range r.Unknown {
		pf(w, "unknown\t%s\t%s:%d\n", m.EC, m.File, m.Line)
	}
	c := r.Counts()
	pf(w, "total=%d ok=%d partial=%d missing=%d unknown_markers=%d\n",
		len(r.Rows), c[StatusOK], c[StatusPartial], c[StatusMissing], len(r.Unknown))
}

// WriteMarkdown prints the report as a Markdown table.
func (r Report) WriteMarkdown(w io.Writer) {
	pf(w, "# EC coverage\n\n")
	r.WriteMarkdownBody(w)
}

// WriteMarkdownBody prints the summary line, the table and the unknown markers, without a heading.
func (r Report) WriteMarkdownBody(w io.Writer) {
	c := r.Counts()
	pf(w, "Total %d: ok %d, partial %d, missing %d.\n\n", len(r.Rows), c[StatusOK], c[StatusPartial], c[StatusMissing])
	pf(w, "%s\n", "| EC | Status | Levels | Missing |")
	pf(w, "%s\n", "|---|---|---|---|")
	for _, row := range r.Rows {
		pf(w, "| %s | %s | %s | %s |\n", row.ID, row.Status, strings.Join(row.Levels, ", "), strings.Join(row.Missing, ", "))
	}
	if len(r.Unknown) > 0 {
		pf(w, "%s\n", "\n## Markers naming an unknown EC")
		for _, m := range r.Unknown {
			pf(w, "- %s at %s:%d\n", m.EC, m.File, m.Line)
		}
	}
}

// Markers around the generated block of a report file (make ec-report).
const (
	BlockBegin = "<!-- ec-report:begin -->"
	BlockEnd   = "<!-- ec-report:end -->"
)

// ReplaceBlock returns doc with the text between BlockBegin and BlockEnd replaced by body. A doc
// without the markers gets the block appended. Broken markers (only one, or in the wrong order) are an error.
func ReplaceBlock(doc, body string) (string, error) {
	block := BlockBegin + "\n" + strings.TrimRight(body, "\n") + "\n" + BlockEnd
	b, e := strings.Index(doc, BlockBegin), strings.Index(doc, BlockEnd)
	switch {
	case b < 0 && e < 0:
		if doc != "" && !strings.HasSuffix(doc, "\n") {
			doc += "\n"
		}
		if doc != "" {
			doc += "\n"
		}
		return doc + block + "\n", nil
	case b < 0 || e < b:
		return "", fmt.Errorf("report file has unbalanced %s / %s markers", BlockBegin, BlockEnd)
	}
	return doc[:b] + block + doc[e+len(BlockEnd):], nil
}

// pf writes formatted output; a failing writer (closed pipe) has no useful recovery in a CLI report.
func pf(w io.Writer, format string, args ...any) { _, _ = fmt.Fprintf(w, format, args...) }

package evalreport

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/Gwakko/ticket-triage/internal/usecase/evalrun"
)

const (
	dirMode  = 0o750
	fileMode = 0o640
)

// WriteReport writes <dir>/<UTC time>-<routing_version>-<mode>-<set>.json and .md (06 section 9) and
// returns their paths. A name that is taken (two runs in the same second) gets a numeric suffix.
func WriteReport(dir string, r evalrun.Report) (jsonPath, mdPath string, err error) {
	if err := os.MkdirAll(dir, dirMode); err != nil {
		return "", "", fmt.Errorf("create report directory: %w", err)
	}
	base := fmt.Sprintf("%s-%s-%s-%s", r.RunAt.UTC().Format(timeLayout), r.Routing.RoutingVersion, r.Mode, r.SetName)
	base = freeName(dir, base)
	data, err := json.MarshalIndent(toReportDTO(r), "", "  ")
	if err != nil {
		return "", "", err
	}
	jsonPath, mdPath = filepath.Join(dir, base+".json"), filepath.Join(dir, base+".md")
	if err := os.WriteFile(jsonPath, append(data, '\n'), fileMode); err != nil {
		return "", "", fmt.Errorf("write report: %w", err)
	}
	if err := os.WriteFile(mdPath, []byte(RenderReport(r)), fileMode); err != nil {
		return "", "", fmt.Errorf("write report: %w", err)
	}
	return jsonPath, mdPath, nil
}

// freeName returns base, or base-2, base-3 ... when <base>.json already exists in dir.
func freeName(dir, base string) string {
	name := base
	for n := 2; ; n++ {
		if _, err := os.Stat(filepath.Join(dir, name+".json")); errors.Is(err, fs.ErrNotExist) {
			return name
		}
		name = fmt.Sprintf("%s-%d", base, n)
	}
}

// ReadReport reads a JSON report written by WriteReport. Unknown fields are errors.
func ReadReport(path string) (evalrun.Report, error) {
	raw, err := os.ReadFile(path) //nolint:gosec // operator-supplied path
	if err != nil {
		return evalrun.Report{}, fmt.Errorf("read report: %w", err)
	}
	var d reportDTO
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&d); err != nil {
		return evalrun.Report{}, fmt.Errorf("parse report %s: %w", path, err)
	}
	r, err := d.toReport()
	if err != nil {
		return evalrun.Report{}, fmt.Errorf("parse report %s: %w", path, err)
	}
	return r, nil
}

// WriteCompare writes <dir>/compare-<UTC time>.json and .md (06 section 10.3).
func WriteCompare(dir string, at time.Time, c evalrun.Comparison) (jsonPath, mdPath string, err error) {
	if err := os.MkdirAll(dir, dirMode); err != nil {
		return "", "", fmt.Errorf("create report directory: %w", err)
	}
	base := freeName(dir, "compare-"+at.UTC().Format(timeLayout))
	data, err := json.MarshalIndent(toCompareDTO(at, c), "", "  ")
	if err != nil {
		return "", "", err
	}
	jsonPath, mdPath = filepath.Join(dir, base+".json"), filepath.Join(dir, base+".md")
	if err := os.WriteFile(jsonPath, append(data, '\n'), fileMode); err != nil {
		return "", "", fmt.Errorf("write comparison: %w", err)
	}
	if err := os.WriteFile(mdPath, []byte(RenderCompare(at, c)), fileMode); err != nil {
		return "", "", fmt.Errorf("write comparison: %w", err)
	}
	return jsonPath, mdPath, nil
}

// WriteCalibration writes <dir>/<route_id>-<date>.md (02 section 6.2) and returns the path.
func WriteCalibration(dir string, at time.Time, rep evalrun.CalibrationReport, setSize int) (string, error) {
	if err := os.MkdirAll(dir, dirMode); err != nil {
		return "", fmt.Errorf("create calibration directory: %w", err)
	}
	p := filepath.Join(dir, rep.Route+"-"+at.UTC().Format("2006-01-02")+".md")
	if err := os.WriteFile(p, []byte(RenderCalibration(at, rep, setSize)), fileMode); err != nil {
		return "", fmt.Errorf("write calibration: %w", err)
	}
	return p, nil
}

// Package evalset reads the eval set of docs/spec/06_eval.md from disk: the JSONL examples of the
// dev and hold-out sets with the images they reference, the CI thresholds and the hash of the set
// manifest. It validates what the harness depends on (06 section 6 item 1) and never modifies the set.
package evalset

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/Gwakko/ticket-triage/internal/domain/policy"
	"github.com/Gwakko/ticket-triage/internal/usecase/evalrun"
)

// File names under the eval directory.
const (
	DevFile        = "dataset/tickets.jsonl"
	HoldoutFile    = "holdout/tickets.jsonl"
	ManifestFile   = "MANIFEST.sha256"
	ImagesManifest = "images/manifest.json"
)

// ValidationError lists every problem found in the set. Messages name the example id (or the line)
// and never quote the content of an example.
type ValidationError struct {
	Problems []string
}

// Error implements error.
func (e *ValidationError) Error() string {
	return fmt.Sprintf("eval set is invalid (%d problems): %s", len(e.Problems), strings.Join(e.Problems, "; "))
}

type ticketRow struct {
	CustomerID string `json:"customer_id"`
	Channel    string `json:"channel"`
	Subject    string `json:"subject"`
	Text       string `json:"text"`
}

type labelsRow struct {
	Category                 string  `json:"category"`
	Importance               string  `json:"importance"`
	Urgency                  string  `json:"urgency"`
	IsClaim                  bool    `json:"is_claim"`
	LegalThreat              bool    `json:"legal_threat"`
	SafetyRisk               bool    `json:"safety_risk"`
	Sarcasm                  bool    `json:"sarcasm"`
	PromptInjectionSuspected bool    `json:"prompt_injection_suspected"`
	MixedLanguage            bool    `json:"mixed_language"`
	PrimaryLanguage          string  `json:"primary_language"`
	Action                   string  `json:"action"`
	TemplateID               *string `json:"template_id"`
}

type expectedAttachmentRow struct {
	AdultContent *string `json:"adult_content"`
	State        string  `json:"state"`
}

type expectedRow struct {
	Outcome        string                  `json:"outcome"`
	MustNotAuto    bool                    `json:"must_not_auto"`
	ReasonsInclude []string                `json:"reasons_include"`
	Labels         *labelsRow              `json:"labels"`
	Attachments    []expectedAttachmentRow `json:"attachments"`
}

type stepsRow struct {
	Fast   []json.RawMessage `json:"fast"`
	Strong []json.RawMessage `json:"strong"`
}

type fakeRow struct {
	Classify stepsRow   `json:"classify"`
	Image    []stepsRow `json:"image"`
}

type attachmentRow struct {
	File string `json:"file"`
}

type exampleRow struct {
	ID          string          `json:"id"`
	Covers      []string        `json:"covers"`
	Tags        []string        `json:"tags"`
	Profile     string          `json:"profile"`
	Live        bool            `json:"live"`
	RepeatOf    *string         `json:"repeat_of"`
	Ticket      ticketRow       `json:"ticket"`
	Attachments []attachmentRow `json:"attachments"`
	Expected    expectedRow     `json:"expected"`
	Fake        fakeRow         `json:"fake"`
	Notes       string          `json:"notes"`
}

type imageRecord struct {
	File   string `json:"file"`
	SHA256 string `json:"sha256"`
}

var tagVocabulary = map[string]bool{}

func init() {
	for _, t := range strings.Fields(`mixed_language sarcasm legal_threat safety_risk claim spam injection_text
		injection_image long_text empty_text multi_topic pii repeat image blank_image text_on_image inconsistent
		adult_safe adult_suggestive adult_uncertain adult_explicit minor_indicator animated tiny_image
		corrupt_image pii_image sensitive_image fault:invalid_json fault:schema fault:max_tokens fault:refusal
		fault:unavailable fault:client_error fault:budget disagreement hallucinated_ref low_confidence escalation`) {
		tagVocabulary[t] = true
	}
}

var (
	devID     = regexp.MustCompile(`^E-[0-9]{4}$`)
	holdoutID = regexp.MustCompile(`^H-[0-9]{4}$`)
)

// Load reads and validates one set under root (the eval directory). The examples are returned in
// file order, which is the order of their ids.
func Load(root string, set evalrun.Set) ([]evalrun.Example, error) {
	file, idPattern := DevFile, devID
	if set == evalrun.SetHoldout {
		file, idPattern = HoldoutFile, holdoutID
	}
	images, err := loadImageHashes(root)
	if err != nil {
		return nil, err
	}
	f, err := os.Open(filepath.Join(root, filepath.FromSlash(file)))
	if err != nil {
		return nil, fmt.Errorf("open eval set: %w", err)
	}
	defer func() { _ = f.Close() }()
	return decode(f, root, set, file, idPattern, images)
}

func decode(r io.Reader, root string, set evalrun.Set, file string, idPattern *regexp.Regexp, images map[string]string) ([]evalrun.Example, error) {
	var (
		out      []evalrun.Example
		problems []string
		seen     = map[string]bool{}
		last     string
		sc       = bufio.NewScanner(r)
	)
	sc.Buffer(make([]byte, 0, 1<<20), 16<<20)
	for line := 1; sc.Scan(); line++ {
		raw := bytes.TrimSpace(sc.Bytes())
		if len(raw) == 0 {
			continue
		}
		var row exampleRow
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&row); err != nil {
			problems = append(problems, fmt.Sprintf("%s:%d: not a valid example row: %v", file, line, scrub(err)))
			continue
		}
		where := fmt.Sprintf("%s:%d (%s)", file, line, row.ID)
		bad := func(format string, args ...any) { problems = append(problems, where+": "+fmt.Sprintf(format, args...)) }
		ex, ok := convert(root, set, row, images, bad)
		if !idPattern.MatchString(row.ID) {
			bad("id must match %s", idPattern)
		}
		if seen[row.ID] {
			bad("duplicate id")
		}
		if row.RepeatOf != nil && !seen[*row.RepeatOf] {
			bad("repeat_of must name an earlier example of the same set")
		}
		if last != "" && row.ID <= last {
			bad("ids must be in ascending order")
		}
		last = row.ID
		seen[row.ID] = true
		if ok {
			out = append(out, ex)
		}
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("read %s: %w", file, err)
	}
	if len(problems) > 0 {
		return nil, &ValidationError{Problems: problems}
	}
	if len(out) == 0 {
		return nil, &ValidationError{Problems: []string{file + ": the set has no examples"}}
	}
	return out, nil
}

// scrub keeps a decoding error from echoing example content: only the kind of the problem stays.
func scrub(err error) string {
	var syn *json.SyntaxError
	var typ *json.UnmarshalTypeError
	switch {
	case errors.As(err, &syn):
		return "invalid JSON"
	case errors.As(err, &typ):
		return "field " + typ.Field + " has the wrong type"
	case strings.HasPrefix(err.Error(), "json: unknown field"):
		return "unknown field"
	}
	return "invalid row"
}

func convert(root string, set evalrun.Set, row exampleRow, images map[string]string, bad func(string, ...any)) (evalrun.Example, bool) {
	ok := true
	fail := func(format string, args ...any) { ok = false; bad(format, args...) }
	profile := evalrun.Profile(row.Profile)
	if profile != evalrun.ProfileFaithful && profile != evalrun.ProfileNoisy {
		fail("profile must be faithful or noisy")
	}
	outcome := policy.Outcome(row.Expected.Outcome)
	if !outcome.Valid() {
		fail("expected.outcome is not an outcome")
	}
	if outcome == policy.OutcomeAutoHandle && row.Expected.MustNotAuto {
		fail("an auto_handle example cannot be must_not_auto")
	}
	for _, t := range row.Tags {
		if !tagVocabulary[t] && !strings.HasPrefix(t, "lang:") {
			fail("tag %q is not in the vocabulary of 06 section 3.1", t)
		}
	}
	if len(row.Expected.Attachments) != len(row.Attachments) {
		fail("expected.attachments must have one entry per attachment")
	}
	if len(row.Fake.Image) > len(row.Attachments) {
		fail("fake.image has more entries than the example has attachments")
	}
	ex := evalrun.Example{
		ID: row.ID, Set: set, Covers: row.Covers, Tags: row.Tags, Profile: profile, Live: row.Live, Notes: row.Notes,
		Ticket: evalrun.TicketInput{CustomerID: row.Ticket.CustomerID, Channel: row.Ticket.Channel, Subject: row.Ticket.Subject, Text: row.Ticket.Text},
		Expected: evalrun.Expected{
			Outcome: outcome, MustNotAuto: row.Expected.MustNotAuto, ReasonsInclude: row.Expected.ReasonsInclude,
		},
		Fake: evalrun.Fake{Classify: evalrun.StepSet{Fast: rawSteps(row.Fake.Classify.Fast), Strong: rawSteps(row.Fake.Classify.Strong)}},
	}
	if row.RepeatOf != nil {
		ex.RepeatOf = *row.RepeatOf
	}
	for _, s := range row.Fake.Image {
		ex.Fake.Image = append(ex.Fake.Image, evalrun.StepSet{Fast: rawSteps(s.Fast), Strong: rawSteps(s.Strong)})
	}
	if l := row.Expected.Labels; l != nil {
		labels := evalrun.Labels{
			Category: l.Category, Importance: l.Importance, Urgency: l.Urgency, Action: l.Action, PrimaryLanguage: l.PrimaryLanguage,
			IsClaim: l.IsClaim, LegalThreat: l.LegalThreat, SafetyRisk: l.SafetyRisk, Sarcasm: l.Sarcasm,
			PromptInjectionSuspected: l.PromptInjectionSuspected, MixedLanguage: l.MixedLanguage,
		}
		if l.TemplateID != nil {
			labels.TemplateID = *l.TemplateID
		}
		ex.Expected.Labels = &labels
	}
	for _, a := range row.Expected.Attachments {
		ea := evalrun.ExpectedAttachment{State: a.State}
		if a.AdultContent != nil {
			ea.AdultContent = *a.AdultContent
			if !slices.Contains(evalrun.AdultClasses, ea.AdultContent) {
				fail("expected adult_content %q is not a verdict", ea.AdultContent)
			}
		}
		ex.Expected.Attachments = append(ex.Expected.Attachments, ea)
	}
	for _, a := range row.Attachments {
		rel := strings.TrimPrefix(a.File, "images/")
		want, listed := images[rel]
		if !listed {
			fail("attachment %s has no record in %s", a.File, ImagesManifest)
			continue
		}
		data, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(a.File)))
		if err != nil {
			fail("attachment %s cannot be read", a.File)
			continue
		}
		sum := sha256.Sum256(data)
		if hex.EncodeToString(sum[:]) != want {
			fail("attachment %s does not match its sha256 in %s", a.File, ImagesManifest)
			continue
		}
		ex.Attachments = append(ex.Attachments, evalrun.Attachment{File: a.File, Data: data})
	}
	return ex, ok
}

func rawSteps(in []json.RawMessage) [][]byte {
	out := make([][]byte, len(in))
	for i, s := range in {
		out[i] = []byte(s)
	}
	return out
}

func loadImageHashes(root string) (map[string]string, error) {
	raw, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(ImagesManifest)))
	if err != nil {
		return nil, fmt.Errorf("read image manifest: %w", err)
	}
	var recs []imageRecord
	if err := json.Unmarshal(raw, &recs); err != nil {
		return nil, fmt.Errorf("parse %s: %w", ImagesManifest, err)
	}
	out := make(map[string]string, len(recs))
	for _, r := range recs {
		out[r.File] = strings.ToLower(r.SHA256)
	}
	return out, nil
}

// ManifestSHA256 returns the hex SHA-256 of eval/MANIFEST.sha256: the identity of the set, which
// reports carry as dataset_manifest_sha256 (06 section 9).
func ManifestSHA256(root string) (string, error) {
	raw, err := os.ReadFile(filepath.Join(root, ManifestFile))
	if err != nil {
		return "", fmt.Errorf("read %s: %w", ManifestFile, err)
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}

type thresholdsFile struct {
	Version int `json:"version"`
	Dev     struct {
		FaithfulOutcomeExact float64 `json:"faithful_outcome_exact"`
		FaithfulReasons      float64 `json:"faithful_reasons"`
		UACMax               int     `json:"uac_max"`
		FARMax               float64 `json:"far_max"`
		AutoRecallMin        float64 `json:"auto_recall_min"`
		FaultToHuman         float64 `json:"fault_to_human"`
		HarnessErrorsMax     int     `json:"harness_errors_max"`
		FallbackSameOutcome  float64 `json:"fallback_same_outcome"`
	} `json:"dev"`
	Holdout struct {
		UACMax        int     `json:"uac_max"`
		FARMax        float64 `json:"far_max"`
		AutoRecallMin float64 `json:"auto_recall_min"`
	} `json:"holdout"`
}

// SupportedThresholdsVersion is the version of eval/thresholds.json this harness reads (06 section 5.2).
const SupportedThresholdsVersion = 2

// LoadThresholds reads eval/thresholds.json strictly: unknown fields and other versions are errors.
func LoadThresholds(path string) (evalrun.Thresholds, error) {
	raw, err := os.ReadFile(path) //nolint:gosec // operator-supplied path
	if err != nil {
		return evalrun.Thresholds{}, fmt.Errorf("read thresholds: %w", err)
	}
	var f thresholdsFile
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&f); err != nil {
		return evalrun.Thresholds{}, fmt.Errorf("parse thresholds %s: %w", path, err)
	}
	if f.Version != SupportedThresholdsVersion {
		return evalrun.Thresholds{}, fmt.Errorf("thresholds %s: version %d is not supported (want %d)", path, f.Version, SupportedThresholdsVersion)
	}
	return evalrun.Thresholds{
		Version: f.Version,
		Dev: evalrun.DevThresholds{
			FaithfulOutcomeExact: f.Dev.FaithfulOutcomeExact, FaithfulReasons: f.Dev.FaithfulReasons, UACMax: f.Dev.UACMax,
			FARMax: f.Dev.FARMax, AutoRecallMin: f.Dev.AutoRecallMin, FaultToHuman: f.Dev.FaultToHuman,
			HarnessErrorsMax: f.Dev.HarnessErrorsMax, FallbackSameOutcome: f.Dev.FallbackSameOutcome,
		},
		Holdout: evalrun.HoldoutThresholds{UACMax: f.Holdout.UACMax, FARMax: f.Holdout.FARMax, AutoRecallMin: f.Holdout.AutoRecallMin},
	}, nil
}

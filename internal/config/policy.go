package config

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"reflect"
	"sort"
	"strings"

	"github.com/Gwakko/ticket-triage/internal/domain/classification"
	"github.com/Gwakko/ticket-triage/internal/domain/policy"
	"github.com/Gwakko/ticket-triage/internal/domain/resultmeta"
	"github.com/Gwakko/ticket-triage/internal/usecase/routing"
)

// Codes of the policy loader. They share the type of the routing codes so that one error shape
// serves both files.
const (
	// CodePolicyInvalid is a violation of the validation rules 1 to 7 of 02 section 6.
	CodePolicyInvalid routing.Code = "policy_invalid"
	// CodeMissingField is a required key that is absent (rule 2: auto, approval, auto_allowed of a
	// text route, safe_min_confidence of an image route, the three fields of a threshold set).
	CodeMissingField routing.Code = "missing_field"
)

// PolicyErrors is the list of problems of policy.json, each with a JSON path and a code.
type PolicyErrors []routing.Error

// Error implements error.
func (es PolicyErrors) Error() string {
	parts := make([]string, len(es))
	for i, e := range es {
		parts[i] = e.Error()
	}
	return "invalid policy configuration: " + strings.Join(parts, "; ")
}

// Contains reports whether the list has an error with the code at the path.
func (es PolicyErrors) Contains(code routing.Code, path string) bool {
	return routing.Errors(es).Contains(code, path)
}

func policyErrors(list []routing.Error) error {
	err := routing.NewErrors(list)
	if err == nil {
		return nil
	}
	var es routing.Errors
	errors.As(err, &es)
	return PolicyErrors(es)
}

// The JSON shape of config/policy.json (02 section 6). Pointers mark keys whose absence is an error.

type policyFile struct {
	PolicyVersion string                     `json:"policy_version"`
	Auto          policyAutoFile             `json:"auto"`
	Routes        map[string]policyRouteFile `json:"routes"`
	Escalation    policyEscalationFile       `json:"escalation"`
	Categories    policyCategoriesFile       `json:"categories"`
	Actions       policyActionsFile          `json:"actions"`
	Templates     map[string][]string        `json:"templates"`
}

type policyAutoFile struct {
	Languages []string `json:"languages"`
}

type policyEscalationFile struct {
	Enabled *bool `json:"enabled"`
}

type policyCategoriesFile struct {
	Auto  []string `json:"auto"`
	Human []string `json:"human"`
}

type policyActionsFile struct {
	Auto     []string `json:"auto"`
	Approval []string `json:"approval"`
	Human    []string `json:"human"`
}

type policyRouteFile struct {
	Kind              string          `json:"kind"`
	AutoAllowed       *bool           `json:"auto_allowed"`
	Calibration       string          `json:"calibration"`
	Auto              *policyThreshes `json:"auto"`
	Approval          *policyThreshes `json:"approval"`
	SafeMinConfidence *float64        `json:"safe_min_confidence"`
}

type policyThreshes struct {
	Category   *float64 `json:"category"`
	Action     *float64 `json:"action"`
	Importance *float64 `json:"importance"`
}

// LoadPolicy reads the policy file, parses it (unknown keys, wrong types and missing required keys
// are errors with the JSON path) and runs policy.Config.Validate (rules 1 to 7 of 02 section 6).
// The SHA-256 of the file is recorded in the result. The cross-check with routing (rule 9) is
// CheckPolicyRouting.
func LoadPolicy(path string) (policy.Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return policy.Config{}, fmt.Errorf("read policy file %s: %w", path, err)
	}
	return ParsePolicy(data)
}

// ParsePolicy parses and validates the contents of a policy file. Errors are PolicyErrors; they
// never echo values of the file.
func ParsePolicy(data []byte) (policy.Config, error) {
	var generic any
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	if err := dec.Decode(&generic); err != nil {
		return policy.Config{}, policyErrors([]routing.Error{{
			Code: routing.CodeInvalidJSON, Path: "$", Message: jsonProblem(err),
		}})
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return policy.Config{}, policyErrors([]routing.Error{{
			Code: routing.CodeInvalidJSON, Path: "$", Message: "unexpected data after the JSON document",
		}})
	}

	var problems []routing.Error
	unknownFields(&problems, "", generic, reflect.TypeFor[policyFile]())
	if len(problems) > 0 {
		return policy.Config{}, policyErrors(problems)
	}

	var file policyFile
	strict := json.NewDecoder(bytes.NewReader(data))
	strict.DisallowUnknownFields()
	if err := strict.Decode(&file); err != nil {
		var typeErr *json.UnmarshalTypeError
		if errors.As(err, &typeErr) {
			return policy.Config{}, policyErrors([]routing.Error{{
				Code: routing.CodeInvalidValue, Path: typeErr.Field,
				Message: fmt.Sprintf("expected %s", typeErr.Type),
			}})
		}
		return policy.Config{}, policyErrors([]routing.Error{{
			Code: routing.CodeInvalidJSON, Path: "$", Message: jsonProblem(err),
		}})
	}

	cfg := file.build(&problems)
	if len(problems) > 0 {
		return policy.Config{}, policyErrors(problems)
	}
	cfg.PolicySHA256 = sha256.Sum256(data)
	if err := cfg.Validate(); err != nil {
		var ce *policy.ConfigError
		if errors.As(err, &ce) {
			return policy.Config{}, policyErrors([]routing.Error{{Code: CodePolicyInvalid, Path: ce.Field, Message: ce.Reason}})
		}
		return policy.Config{}, err
	}
	return cfg, nil
}

func missing(problems *[]routing.Error, path string) {
	*problems = append(*problems, routing.Error{Code: CodeMissingField, Path: path, Message: "required key is absent"})
}

func forbidden(problems *[]routing.Error, path, kind string) {
	*problems = append(*problems, routing.Error{Code: routing.CodeUnknownField, Path: path, Message: "not allowed for a route of kind " + kind})
}

func (f policyFile) build(problems *[]routing.Error) policy.Config {
	cfg := policy.Config{
		PolicyVersion: f.PolicyVersion,
		Routes:        make(map[resultmeta.RouteID]policy.Route, len(f.Routes)),
		Templates:     make(map[classification.TemplateID][]classification.Category, len(f.Templates)),
	}
	for _, l := range f.Auto.Languages {
		cfg.AutoLanguages = append(cfg.AutoLanguages, classification.LanguageCode(l))
	}
	if f.Escalation.Enabled == nil {
		missing(problems, "escalation.enabled")
	} else {
		cfg.EscalationEnabled = *f.Escalation.Enabled
	}
	cfg.AutoCategories = convert[classification.Category](f.Categories.Auto)
	cfg.HumanCategories = convert[classification.Category](f.Categories.Human)
	cfg.AutoActions = convert[classification.Action](f.Actions.Auto)
	cfg.ApprovalActions = convert[classification.Action](f.Actions.Approval)
	cfg.HumanActions = convert[classification.Action](f.Actions.Human)
	for id, cats := range f.Templates {
		cfg.Templates[classification.TemplateID(id)] = convert[classification.Category](cats)
	}
	for id, r := range f.Routes {
		cfg.Routes[resultmeta.RouteID(id)] = r.build("routes."+id, problems)
	}
	return cfg
}

func convert[T ~string](in []string) []T {
	var out []T
	for _, s := range in {
		out = append(out, T(s))
	}
	return out
}

func (r policyRouteFile) build(base string, problems *[]routing.Error) policy.Route {
	route := policy.Route{Kind: policy.RouteKind(r.Kind), Calibration: r.Calibration}
	switch route.Kind {
	case policy.RouteText:
		if r.SafeMinConfidence != nil {
			forbidden(problems, base+".safe_min_confidence", r.Kind)
		}
		if r.AutoAllowed == nil {
			missing(problems, base+".auto_allowed")
		} else {
			route.AutoAllowed = *r.AutoAllowed
		}
		route.Auto = r.Auto.build(base+".auto", problems)
		route.Approval = r.Approval.build(base+".approval", problems)
	case policy.RouteImage:
		for _, k := range []struct {
			name    string
			present bool
		}{{"auto_allowed", r.AutoAllowed != nil}, {"auto", r.Auto != nil}, {"approval", r.Approval != nil}} {
			if k.present {
				forbidden(problems, base+"."+k.name, r.Kind)
			}
		}
		if r.SafeMinConfidence == nil {
			missing(problems, base+".safe_min_confidence")
		} else {
			route.SafeMinConfidence = *r.SafeMinConfidence
		}
	}
	// Any other kind is reported by policy.Config.Validate (rule 2).
	return route
}

func (t *policyThreshes) build(path string, problems *[]routing.Error) policy.Thresholds {
	if t == nil {
		missing(problems, path)
		return policy.Thresholds{}
	}
	get := func(name string, v *float64) float64 {
		if v == nil {
			missing(problems, path+"."+name)
			return 0
		}
		return *v
	}
	return policy.Thresholds{
		Category: get("category", t.Category), Action: get("action", t.Action), Importance: get("importance", t.Importance),
	}
}

// CheckPolicyRouting is the cross-check of 02 section 6 rule 9 and 03 section 6.9 V10: every
// route of every configured stage plan (primary and fallback) of the routing configuration has an
// entry in the policy routes whose kind equals the kind of the stage. Routes of the policy that no
// stage uses are allowed (one policy serves routing.json and routing.fake*.json). It is pure; the
// error is routing.Errors with the code route_thresholds_missing and the JSON path of the stage
// or of the fallback entry that reaches the route, all problems at once.
func CheckPolicyRouting(rc routing.Config, pc policy.Config) error {
	var problems []routing.Error
	for _, stage := range routing.Stages() {
		if !rc.StageConfigured(stage) {
			continue
		}
		want := policy.RouteText
		if stage.Kind() == routing.KindImage {
			want = policy.RouteImage
		}
		for i, id := range rc.Plan(stage) {
			path := "stages." + string(stage)
			if i > 0 {
				path = fmt.Sprintf("routes.%s.fallback", *rc.Stages[stage])
			}
			entry, ok := pc.Routes[id]
			switch {
			case !ok:
				problems = append(problems, routing.Error{
					Code: routing.CodeRouteThresholdsMissing, Path: path,
					Message: fmt.Sprintf("route %s has no entry in policy routes (%s)", id, pc.PolicyVersion),
				})
			case entry.Kind != want:
				problems = append(problems, routing.Error{
					Code: routing.CodeRouteThresholdsMissing, Path: path,
					Message: fmt.Sprintf("route %s is %s in the policy but the stage needs %s", id, entry.Kind, want),
				})
			}
		}
	}
	if len(problems) == 0 {
		return nil
	}
	// The same route reached by several stages is reported once per path; keep the output stable.
	sort.SliceStable(problems, func(i, j int) bool { return problems[i].Path < problems[j].Path })
	return routing.NewErrors(problems)
}

// ParsePolicyLock parses config/policy.lock; the line format is that of routing.lock:
// "<file> <policy_version> <sha256 hex>".
func ParsePolicyLock(data []byte) (map[string]RoutingLockEntry, error) {
	return parseLock("policy", data)
}

// VerifyPolicyLock checks that the contents of the policy file called name match its lock entry:
// the same policy_version and the same SHA-256 (02 section 6, last paragraph).
func VerifyPolicyLock(lock []byte, name string, contents []byte) error {
	return verifyLock("policy", lock, name, contents)
}

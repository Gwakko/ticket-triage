// Package validate is the response validation of the triage LLM steps
// shared by every adapter, provider and route (01 section 7): L0 stop reason, L1 structure by the
// JSON schema, L2 ranges and lengths. The functions are pure and never log or return model content.
package validate

import (
	"bytes"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/santhosh-tekuri/jsonschema/v6"

	"github.com/Gwakko/ticket-triage/internal/prompts"
	"github.com/Gwakko/ticket-triage/internal/usecase/port"
)

// FailureKind tells what the caller does with a rejected response.
type FailureKind string

// Failure kinds.
const (
	// FailureRefused: the model refused; no retries, needs_human with llm_refusal (03 section 6).
	FailureRefused FailureKind = "refused"
	// FailureInvalid: the response is invalid; handled by the attempt sequence of 03 section 6.4.
	FailureInvalid FailureKind = "invalid"
)

// InvalidCode is the code of an invalid response (01 section 7).
type InvalidCode string

// Invalid response codes.
const (
	CodeTruncatedOutput InvalidCode = "truncated_output"
	CodeUnexpectedStop  InvalidCode = "unexpected_stop"
	CodeInvalidJSON     InvalidCode = "invalid_json"
	CodeSchemaViolation InvalidCode = "schema_violation"
	CodeOutOfRange      InvalidCode = "out_of_range"
	CodeMissingTemplate InvalidCode = "missing_template"
)

// Failure is a rejected response. It carries a code and a JSON path only, never model text.
type Failure struct {
	Kind FailureKind
	// Code is empty for a refusal.
	Code InvalidCode
	// Path is the JSON path of the offending field (schema_violation, out_of_range, missing_template).
	Path string
}

// Error implements error.
func (f *Failure) Error() string {
	switch {
	case f.Kind == FailureRefused:
		return "model response rejected: refusal"
	case f.Path != "":
		return fmt.Sprintf("model response invalid: %s at %s", f.Code, f.Path)
	}
	return fmt.Sprintf("model response invalid: %s", f.Code)
}

// Retryable reports whether the failure is a max_tokens stop: the next attempt doubles max_tokens.
func (f *Failure) Retryable() bool { return f.Code == CodeTruncatedOutput }

// Report lists the silent normalizations that are not part of the result's SanitizedFields
// (they are written to the log as "normalized", 01 section 7.3).
type Report struct {
	Normalized []string
}

func invalid(code InvalidCode, path string) *Failure {
	return &Failure{Kind: FailureInvalid, Code: code, Path: path}
}

func outOfRange(path string) *Failure { return invalid(CodeOutOfRange, path) }

// Length limits of 01 section 7.2 that the domain packages restate as invariants.
const (
	maxReasonRunes      = 300
	maxProductRunes     = 64
	maxOrderRefs        = 10
	maxObjects          = 10
	maxObjectRunes      = 40
	maxVisibleTextRunes = 2000
)

// enumFields are the string fields lower-cased and trimmed before the schema check (01 section 7.2 step 2).
var enumFields = []string{
	"category", "sentiment", "importance", "urgency", "suggested_action", "template_id",
	"image_text_consistency", "content_type", "adult_content", "minor_indicator",
}

var schemaCache sync.Map // schema name -> *jsonschema.Schema

func compiledSchema(p prompts.Prompt) (*jsonschema.Schema, error) {
	if s, ok := schemaCache.Load(p.SchemaName); ok {
		return s.(*jsonschema.Schema), nil
	}
	doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(p.Schema))
	if err != nil {
		return nil, err
	}
	c := jsonschema.NewCompiler()
	url := p.SchemaName + ".json"
	if err := c.AddResource(url, doc); err != nil {
		return nil, err
	}
	s, err := c.Compile(url)
	if err != nil {
		return nil, err
	}
	schemaCache.Store(p.SchemaName, s)
	return s, nil
}

// decode runs L0 and L1: stop reason, one JSON object, enum normalization, schema check. It returns
// the generic object (numbers are json.Number); after success every schema property is present with
// the schema type.
func decode(resp port.ModelResponse, p prompts.Prompt) (map[string]any, *Failure) {
	switch resp.StopReason {
	case port.StopEndTurn:
	case port.StopRefusal:
		return nil, &Failure{Kind: FailureRefused}
	case port.StopMaxTokens:
		return nil, invalid(CodeTruncatedOutput, "")
	default:
		return nil, invalid(CodeUnexpectedStop, "")
	}
	doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(resp.Body))
	if err != nil {
		return nil, invalid(CodeInvalidJSON, "")
	}
	obj, ok := doc.(map[string]any)
	if !ok {
		return nil, invalid(CodeInvalidJSON, "")
	}
	normalizeEnums(obj)
	schema, err := compiledSchema(p)
	if err != nil {
		// The embedded schema is verified by the prompts tests; treat a compile failure as a response
		// the code cannot accept rather than panicking in a worker.
		return nil, invalid(CodeSchemaViolation, "")
	}
	if err := schema.Validate(doc); err != nil {
		var ve *jsonschema.ValidationError
		if errors.As(err, &ve) {
			return nil, invalid(CodeSchemaViolation, violationPath(ve))
		}
		return nil, invalid(CodeSchemaViolation, "")
	}
	return obj, nil
}

func normalizeEnums(obj map[string]any) {
	for _, k := range enumFields {
		if s, ok := obj[k].(string); ok {
			obj[k] = strings.ToLower(strings.TrimSpace(s))
		}
	}
	if arr, ok := obj["sensitive_flags"].([]any); ok {
		for i, e := range arr {
			if s, ok := e.(string); ok {
				arr[i] = strings.ToLower(strings.TrimSpace(s))
			}
		}
	}
}

// violationPath returns the JSON path of the first innermost schema error, for example "/category".
func violationPath(ve *jsonschema.ValidationError) string {
	for len(ve.Causes) > 0 {
		ve = ve.Causes[0]
	}
	return "/" + strings.Join(ve.InstanceLocation, "/")
}

func runes(s string) int { return utf8.RuneCountInString(s) }

func str(obj map[string]any, key string) string {
	s, _ := obj[key].(string)
	return s
}

func boolean(obj map[string]any, key string) bool {
	b, _ := obj[key].(bool)
	return b
}

func number(v any) float64 {
	n, ok := v.(interface{ Float64() (float64, error) })
	if !ok {
		return 0
	}
	f, _ := n.Float64()
	return f
}

func strings1(obj map[string]any, key string) []string {
	arr, _ := obj[key].([]any)
	out := make([]string, 0, len(arr))
	for _, e := range arr {
		s, _ := e.(string)
		out = append(out, s)
	}
	return out
}

// inUnitRange reports whether x is finite and 0 <= x <= 1.
func inUnitRange(x float64) bool { return x >= 0 && x <= 1 }

// trimReason applies the shared reason/description rule: 1-300 runes after trim.
func trimReason(s string) (string, bool) {
	t := strings.TrimSpace(s)
	n := runes(t)
	return t, n >= 1 && n <= maxReasonRunes
}

func dedupe(in []string) []string {
	out := make([]string, 0, len(in))
	for _, s := range in {
		if !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	return out
}

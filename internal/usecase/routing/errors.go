package routing

import (
	"fmt"
	"sort"
	"strings"
)

// Code is the machine-readable code of a validation error (03 section 6.9).
type Code string

// Codes of 03 section 6.9, plus the codes of file parsing used by internal/config and a few
// codes for cases the specification table does not name.
const (
	CodeRoutingVersionInvalid Code = "routing_version_invalid"
	CodeUnknownProvider       Code = "unknown_provider"
	CodeUnknownAdapter        Code = "unknown_adapter"
	CodeUnknownModel          Code = "unknown_model"
	CodeCapabilityMissing     Code = "capability_missing"
	CodeParamUnsupported      Code = "param_unsupported"
	CodeParamOutOfRange       Code = "param_out_of_range"
	CodeFallbackCycle         Code = "fallback_cycle"
	CodeFallbackUnknownRoute  Code = "fallback_unknown_route"
	CodeFallbackTooLong       Code = "fallback_too_long"
	CodeRouteKindMismatch     Code = "route_kind_mismatch"
	CodeStageMissing          Code = "stage_missing"
	CodeStageUnknown          Code = "stage_unknown"
	CodeSecretEnvInvalid      Code = "secret_env_invalid"
	CodeSecretInConfig        Code = "secret_in_config"
	// CodeRouteThresholdsMissing is V10 (cross-check with policy.json), produced by internal/config.
	CodeRouteThresholdsMissing Code = "route_thresholds_missing"
	// CodeSecretMissing (V9, environment part) and CodeModelVerifyFailed (V11) are produced by
	// internal/app, which owns the process environment and the provider clients.
	CodeSecretMissing     Code = "secret_missing"
	CodeModelVerifyFailed Code = "model_verify_failed"

	// Not in the table of 03 section 6.9.
	CodeUnknownRoute          Code = "unknown_route"          // a stage refers to a route that does not exist
	CodeRouteIDInvalid        Code = "route_id_invalid"       // a route id does not match the RouteID format
	CodeCapabilityUnknown     Code = "capability_unknown"     // a model declares a capability that does not exist
	CodeCapabilityUnsupported Code = "capability_unsupported" // a model declares a capability its adapter kind lacks
	CodeUnknownField          Code = "unknown_field"          // parsing: a field the schema does not have
	CodeInvalidJSON           Code = "invalid_json"           // parsing: not a JSON document
	CodeInvalidValue          Code = "invalid_value"          // parsing: a value of the wrong type
	CodeInvalidDuration       Code = "invalid_duration"       // parsing: a duration that is not a Go duration string
)

// Error is one problem with a JSON path of the file, for example routes.anthropic.haiku.image.model.
// The message never contains values of the file that may be secrets.
type Error struct {
	Code    Code
	Path    string
	Message string
}

// Error implements error.
func (e Error) Error() string {
	return fmt.Sprintf("%s: %s: %s", e.Path, e.Code, e.Message)
}

// Errors is the list of problems found in one pass, sorted by path and code.
type Errors []Error

// Error implements error.
func (es Errors) Error() string {
	parts := make([]string, len(es))
	for i, e := range es {
		parts[i] = e.Error()
	}
	return "invalid routing configuration: " + strings.Join(parts, "; ")
}

// Contains reports whether the list has an error with the code at the path.
func (es Errors) Contains(code Code, path string) bool {
	for _, e := range es {
		if e.Code == code && e.Path == path {
			return true
		}
	}
	return false
}

// Codes returns the distinct codes in the list.
func (es Errors) Codes() []Code {
	seen := map[Code]bool{}
	var out []Code
	for _, e := range es {
		if !seen[e.Code] {
			seen[e.Code] = true
			out = append(out, e.Code)
		}
	}
	return out
}

// NewErrors sorts and de-duplicates the problems and returns nil for an empty list.
func NewErrors(list []Error) error {
	if len(list) == 0 {
		return nil
	}
	sort.SliceStable(list, func(i, j int) bool {
		if list[i].Path != list[j].Path {
			return list[i].Path < list[j].Path
		}
		if list[i].Code != list[j].Code {
			return list[i].Code < list[j].Code
		}
		return list[i].Message < list[j].Message
	})
	out := make(Errors, 0, len(list))
	for _, e := range list {
		if n := len(out); n > 0 && out[n-1] == e {
			continue
		}
		out = append(out, e)
	}
	return out
}

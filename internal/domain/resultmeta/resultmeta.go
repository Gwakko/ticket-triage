// Package resultmeta holds the metadata shared by every LLM result value object (classification,
// image analysis, adult check) and the opaque route identifier. It is a leaf package of the domain
// so that classification, imageanalysis and policy can use it without import cycles.
//
// The domain does not interpret Provider or ModelID: policy uses only RouteID to choose thresholds.
package resultmeta

import (
	"errors"
	"fmt"
)

// Tier is the level of an LLM step, derived from the stage that produced the result:
// fast = ticket_classify / image_analyze, strong = ticket_escalate / image_escalate,
// adult_check = image_adult_check.
//
// classification.Tier and imageanalysis.Tier of the specification are subsets of this type; it is
// declared here because ResultMeta must not import those packages.
type Tier string

// Tier values.
const (
	TierFast       Tier = "fast"
	TierStrong     Tier = "strong"
	TierAdultCheck Tier = "adult_check"
)

// Valid reports whether t is a known tier.
func (t Tier) Valid() bool {
	switch t {
	case TierFast, TierStrong, TierAdultCheck:
		return true
	}
	return false
}

// ParseTier converts a string to a Tier.
func ParseTier(s string) (Tier, error) {
	t := Tier(s)
	if !t.Valid() {
		return "", fmt.Errorf("invalid tier %q", s)
	}
	return t, nil
}

// RouteID identifies a route of routing.json: ^[a-z0-9][a-z0-9._-]{0,63}$. The domain treats it as
// an opaque string.
type RouteID string

// ParseRouteID validates and converts a string.
func ParseRouteID(s string) (RouteID, error) {
	if !validRouteID(s) {
		return "", fmt.Errorf("route id %q must match ^[a-z0-9][a-z0-9._-]{0,63}$", s)
	}
	return RouteID(s), nil
}

// Valid reports whether r is a well-formed route id.
func (r RouteID) Valid() bool { return validRouteID(string(r)) }

func validRouteID(s string) bool {
	if len(s) < 1 || len(s) > 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'a' && c <= 'z', c >= '0' && c <= '9':
		case i > 0 && (c == '.' || c == '_' || c == '-'):
		default:
			return false
		}
	}
	return true
}

// ResultMeta describes how an LLM result was obtained.
type ResultMeta struct {
	// Tier is derived from the stage (see Tier).
	Tier Tier
	// RouteID is the route that produced the result (after a fallback: the fallback route).
	RouteID RouteID
	// Provider is the provider instance name from routing.json ("anthropic", "fake", ...).
	Provider string
	// ModelID is the actual model id from the provider response; when the provider returned none,
	// the id configured in the route.
	ModelID string
	// PromptVersion and SchemaVersion are the versions used, for example "classify.v1" and
	// "classification.v1".
	PromptVersion string
	SchemaVersion string
	// RoutingVersion is the version of routing.json the result was obtained under: ^r[0-9]+$.
	RoutingVersion string
	// FallbackDepth is 0 for the primary route of the stage and n for the n-th route of its
	// fallback chain; for the "next candidate" of the escalation stage after an invalid answer it
	// is 1.
	FallbackDepth int
}

// ErrInvalidMeta is wrapped by every Validate error.
var ErrInvalidMeta = errors.New("invalid result meta")

// Validate checks all invariants.
func (m ResultMeta) Validate() error {
	switch {
	case !m.Tier.Valid():
		return fmt.Errorf("%w: tier %q", ErrInvalidMeta, m.Tier)
	case !m.RouteID.Valid():
		return fmt.Errorf("%w: route id %q", ErrInvalidMeta, m.RouteID)
	case m.Provider == "":
		return fmt.Errorf("%w: provider is empty", ErrInvalidMeta)
	case m.ModelID == "":
		return fmt.Errorf("%w: model id is empty", ErrInvalidMeta)
	case m.PromptVersion == "":
		return fmt.Errorf("%w: prompt version is empty", ErrInvalidMeta)
	case m.SchemaVersion == "":
		return fmt.Errorf("%w: schema version is empty", ErrInvalidMeta)
	case !validRoutingVersion(m.RoutingVersion):
		return fmt.Errorf("%w: routing version %q must match ^r[0-9]+$", ErrInvalidMeta, m.RoutingVersion)
	case m.FallbackDepth < 0:
		return fmt.Errorf("%w: fallback depth %d is negative", ErrInvalidMeta, m.FallbackDepth)
	}
	return nil
}

func validRoutingVersion(s string) bool {
	if len(s) < 2 || s[0] != 'r' {
		return false
	}
	for i := 1; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

package policy

import (
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/Gwakko/ticket-triage/internal/domain/classification"
	"github.com/Gwakko/ticket-triage/internal/domain/resultmeta"
)

// RouteKind is the kind of a policy route: it must match the kind of the routing stage.
type RouteKind string

// RouteKind values.
const (
	RouteText  RouteKind = "text"
	RouteImage RouteKind = "image"
)

// Thresholds are the three confidence thresholds of a text route.
type Thresholds struct {
	Category   float64
	Action     float64
	Importance float64
}

// Route holds the thresholds of one route (02 section 6.1). Text routes use AutoAllowed, Auto and
// Approval; image routes use SafeMinConfidence only.
type Route struct {
	Kind        RouteKind
	AutoAllowed bool
	// Calibration is a label (prior, fixtures, none, eval:<YYYY-MM-DD>); it does not take part in decisions.
	Calibration       string
	Auto              Thresholds
	Approval          Thresholds
	SafeMinConfidence float64
}

// Config is the decision policy (02 section 6). The loader (internal/config) fills it from
// config/policy.json; PolicySHA256 is the hash of that file.
type Config struct {
	PolicyVersion string
	PolicySHA256  [32]byte

	AutoLanguages     []classification.LanguageCode
	Routes            map[resultmeta.RouteID]Route
	EscalationEnabled bool

	AutoCategories  []classification.Category
	HumanCategories []classification.Category

	AutoActions     []classification.Action
	ApprovalActions []classification.Action
	HumanActions    []classification.Action

	// Templates lists the categories each template may answer.
	Templates map[classification.TemplateID][]classification.Category
}

// ErrInvalidConfig is wrapped by every ConfigError.
var ErrInvalidConfig = errors.New("invalid policy config")

// ConfigError names the offending field by its path in policy.json.
type ConfigError struct {
	Field  string
	Reason string
}

func (e *ConfigError) Error() string { return fmt.Sprintf("policy config: %s: %s", e.Field, e.Reason) }

// Unwrap lets errors.Is match ErrInvalidConfig.
func (e *ConfigError) Unwrap() error { return ErrInvalidConfig }

func fieldErr(field, format string, args ...any) error {
	return &ConfigError{Field: field, Reason: fmt.Sprintf(format, args...)}
}

// Route returns the route of the id and whether it is present with the wanted kind.
func (c Config) route(id resultmeta.RouteID, kind RouteKind) (Route, bool) {
	r, ok := c.Routes[id]
	if !ok || r.Kind != kind {
		return Route{}, false
	}
	return r, true
}

// Validate checks the rules 1 to 7 of 02 section 6. Rule 8 (unknown JSON keys) belongs to the
// loader and rule 9 (cross-check with routing) to internal/config. It returns the first error,
// with the path of the field.
func (c Config) Validate() error {
	checks := []func() error{
		c.validateVersion, c.validateRoutes, c.validateActions, c.validateCategories,
		c.validateTemplates, c.validateLanguages,
	}
	for _, check := range checks {
		if err := check(); err != nil {
			return err
		}
	}
	return nil
}

// Rule 1: ^p[0-9]+$.
func (c Config) validateVersion() error {
	v := c.PolicyVersion
	if len(v) < 2 || v[0] != 'p' || strings.Trim(v[1:], "0123456789") != "" {
		return fieldErr("policy_version", "%q must match ^p[0-9]+$", v)
	}
	return nil
}

// Rules 2 and 3.
func (c Config) validateRoutes() error {
	ids := make([]resultmeta.RouteID, 0, len(c.Routes))
	for id := range c.Routes {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	for _, id := range ids {
		r := c.Routes[id]
		base := fmt.Sprintf("routes.%s", id)
		if !id.Valid() {
			return fieldErr(base, "key is not a valid route id")
		}
		if err := validateCalibration(base+".calibration", r.Calibration); err != nil {
			return err
		}
		switch r.Kind {
		case RouteText:
			if err := validateTextRoute(base, r); err != nil {
				return err
			}
		case RouteImage:
			if err := validateImageRoute(base, r); err != nil {
				return err
			}
		default:
			return fieldErr(base+".kind", "%q must be %s or %s", r.Kind, RouteText, RouteImage)
		}
	}
	return nil
}

func validateTextRoute(base string, r Route) error {
	if r.SafeMinConfidence != 0 {
		return fieldErr(base+".safe_min_confidence", "is only for image routes")
	}
	groups := []struct {
		name string
		t    Thresholds
	}{{"auto", r.Auto}, {"approval", r.Approval}}
	for _, g := range groups {
		fields := []struct {
			name string
			v    float64
		}{{"category", g.t.Category}, {"action", g.t.Action}, {"importance", g.t.Importance}}
		for _, f := range fields {
			if err := validateUnit(base+"."+g.name+"."+f.name, f.v); err != nil {
				return err
			}
		}
	}
	pairs := []struct {
		name           string
		approval, auto float64
	}{
		{"category", r.Approval.Category, r.Auto.Category},
		{"action", r.Approval.Action, r.Auto.Action},
		{"importance", r.Approval.Importance, r.Auto.Importance},
	}
	for _, p := range pairs {
		if p.approval > p.auto {
			return fieldErr(base+".approval."+p.name, "%v is above auto.%s %v", p.approval, p.name, p.auto)
		}
	}
	return nil
}

func validateImageRoute(base string, r Route) error {
	if r.AutoAllowed {
		return fieldErr(base+".auto_allowed", "is only for text routes")
	}
	if r.Auto != (Thresholds{}) {
		return fieldErr(base+".auto", "is only for text routes")
	}
	if r.Approval != (Thresholds{}) {
		return fieldErr(base+".approval", "is only for text routes")
	}
	return validateUnit(base+".safe_min_confidence", r.SafeMinConfidence)
}

func validateUnit(field string, v float64) error {
	if math.IsNaN(v) || v < 0 || v > 1 {
		return fieldErr(field, "%v must be a number within [0, 1]", v)
	}
	return nil
}

func validateCalibration(field, s string) error {
	switch s {
	case "prior", "fixtures", "none":
		return nil
	}
	if date, ok := strings.CutPrefix(s, "eval:"); ok {
		if _, err := time.Parse(time.DateOnly, date); err == nil {
			return nil
		}
	}
	return fieldErr(field, "%q must be prior, fixtures, none or eval:<YYYY-MM-DD>", s)
}

// Rule 4: every action in exactly one list.
func (c Config) validateActions() error {
	lists := []struct {
		name string
		list []classification.Action
	}{{"actions.auto", c.AutoActions}, {"actions.approval", c.ApprovalActions}, {"actions.human", c.HumanActions}}
	count := map[classification.Action]int{}
	for _, l := range lists {
		for _, a := range l.list {
			if !a.Valid() {
				return fieldErr(l.name, "unknown action %q", a)
			}
			count[a]++
			if count[a] > 1 {
				return fieldErr(l.name, "action %q is listed more than once", a)
			}
		}
	}
	for _, a := range classification.Actions() {
		if count[a] == 0 {
			return fieldErr("actions", "action %q is in none of auto, approval, human", a)
		}
	}
	return nil
}

// Rule 5.
func (c Config) validateCategories() error {
	for _, l := range []struct {
		name string
		list []classification.Category
	}{{"categories.auto", c.AutoCategories}, {"categories.human", c.HumanCategories}} {
		for _, v := range l.list {
			if !v.Valid() {
				return fieldErr(l.name, "unknown category %q", v)
			}
		}
	}
	for _, v := range c.AutoCategories {
		if slices.Contains(c.HumanCategories, v) {
			return fieldErr("categories.human", "category %q is also in categories.auto", v)
		}
	}
	return nil
}

// Rule 6: exactly all template ids, each with a non-empty list of valid categories.
func (c Config) validateTemplates() error {
	for _, id := range classification.TemplateIDs() {
		cats, ok := c.Templates[id]
		if !ok {
			return fieldErr("templates", "template %q is missing", id)
		}
		if len(cats) == 0 {
			return fieldErr("templates."+string(id), "category list is empty")
		}
		for _, v := range cats {
			if !v.Valid() {
				return fieldErr("templates."+string(id), "unknown category %q", v)
			}
		}
	}
	for id := range c.Templates {
		if !id.Valid() {
			return fieldErr("templates", "unknown template %q", id)
		}
	}
	return nil
}

// Rule 7: non-empty, ^[a-z]{2}$, unique.
func (c Config) validateLanguages() error {
	if len(c.AutoLanguages) == 0 {
		return fieldErr("auto.languages", "must not be empty")
	}
	for i, l := range c.AutoLanguages {
		if l == classification.Und || !l.Valid() {
			return fieldErr("auto.languages", "%q must match ^[a-z]{2}$", l)
		}
		if slices.Contains(c.AutoLanguages[:i], l) {
			return fieldErr("auto.languages", "%q is listed more than once", l)
		}
	}
	return nil
}

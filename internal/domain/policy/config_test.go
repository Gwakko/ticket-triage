package policy_test

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Gwakko/ticket-triage/internal/domain/classification"
	"github.com/Gwakko/ticket-triage/internal/domain/policy"
	"github.com/Gwakko/ticket-triage/internal/domain/resultmeta"
)

func TestConfigValidate_Default(t *testing.T) {
	require.NoError(t, defaultConfig().Validate())
}

// Covers: EC-115
func TestConfigValidate_Invalid(t *testing.T) {
	setRoute := func(id resultmeta.RouteID, mut func(*policy.Route)) func(*policy.Config) {
		return func(c *policy.Config) {
			r := c.Routes[id]
			mut(&r)
			c.Routes[id] = r
		}
	}
	cases := []struct {
		name  string
		mut   func(*policy.Config)
		field string
	}{
		{"action in two lists", func(c *policy.Config) {
			c.ApprovalActions = append(c.ApprovalActions, classification.ActionRequestInfo)
		}, "actions.approval"},
		{"threshold 1.2", setRoute(fastText, func(r *policy.Route) { r.Auto.Action = 1.2 }), "routes." + string(fastText) + ".auto.action"},
		{"approval above auto", setRoute(fastText, func(r *policy.Route) { r.Approval.Importance = 0.85 }),
			"routes." + string(fastText) + ".approval.importance"},
		{"negative threshold", setRoute(fastText, func(r *policy.Route) { r.Approval.Category = -0.1 }),
			"routes." + string(fastText) + ".approval.category"},
		{"safe_min_confidence above 1", setRoute(fastImage, func(r *policy.Route) { r.SafeMinConfidence = 1.01 }),
			"routes." + string(fastImage) + ".safe_min_confidence"},
		{"action in no list", func(c *policy.Config) { c.HumanActions = []classification.Action{classification.ActionEscalate} }, "actions"},
		{"version without p", func(c *policy.Config) { c.PolicyVersion = "v1" }, "policy_version"},
		{"version without digits", func(c *policy.Config) { c.PolicyVersion = "p" }, "policy_version"},
		{"route kind unknown", setRoute(fastText, func(r *policy.Route) { r.Kind = "audio" }), "routes." + string(fastText) + ".kind"},
		{"image route with auto_allowed", setRoute(fastImage, func(r *policy.Route) { r.AutoAllowed = true }),
			"routes." + string(fastImage) + ".auto_allowed"},
		{"calibration label unknown", setRoute(fastText, func(r *policy.Route) { r.Calibration = "guess" }),
			"routes." + string(fastText) + ".calibration"},
		{"calibration eval date malformed", setRoute(fastText, func(r *policy.Route) { r.Calibration = "eval:2026-13-40" }),
			"routes." + string(fastText) + ".calibration"},
		{"invalid route id", func(c *policy.Config) { c.Routes["Bad Id"] = c.Routes[fastText] }, "routes.Bad Id"},
		{"category in auto and human", func(c *policy.Config) {
			c.HumanCategories = append(c.HumanCategories, classification.CategoryDelivery)
		}, "categories.human"},
		{"unknown category", func(c *policy.Config) { c.AutoCategories = append(c.AutoCategories, "weather") }, "categories.auto"},
		{"template missing", func(c *policy.Config) { delete(c.Templates, classification.TemplateHowToUse) }, "templates"},
		{"template with empty list", func(c *policy.Config) {
			c.Templates[classification.TemplateHowToUse] = nil
		}, "templates.how_to_use"},
		{"template with unknown category", func(c *policy.Config) {
			c.Templates[classification.TemplateHowToUse] = []classification.Category{"weather"}
		}, "templates.how_to_use"},
		{"unknown template", func(c *policy.Config) {
			c.Templates["gift"] = []classification.Category{classification.CategoryFeedback}
		}, "templates"},
		{"no languages", func(c *policy.Config) { c.AutoLanguages = nil }, "auto.languages"},
		{"language und", func(c *policy.Config) { c.AutoLanguages = []classification.LanguageCode{"en", "und"} }, "auto.languages"},
		{"language upper case", func(c *policy.Config) { c.AutoLanguages = []classification.LanguageCode{"EN"} }, "auto.languages"},
		{"language repeated", func(c *policy.Config) { c.AutoLanguages = []classification.LanguageCode{"en", "en"} }, "auto.languages"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := defaultConfig()
			tc.mut(&cfg)
			err := cfg.Validate()
			require.Error(t, err)
			require.ErrorIs(t, err, policy.ErrInvalidConfig)
			var ce *policy.ConfigError
			require.True(t, errors.As(err, &ce))
			require.Equal(t, tc.field, ce.Field)
		})
	}
}

func TestConfigValidate_EdgeValuesAllowed(t *testing.T) {
	cfg := defaultConfig()
	r := cfg.Routes[fastText]
	r.Auto = policy.Thresholds{Category: 1, Action: 1, Importance: 1}
	r.Approval = policy.Thresholds{}
	cfg.Routes[fastText] = r
	require.NoError(t, cfg.Validate())

	r.Calibration = "eval:2026-12-05"
	cfg.Routes[fastText] = r
	require.NoError(t, cfg.Validate())
}

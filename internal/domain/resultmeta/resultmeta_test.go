package resultmeta_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Gwakko/ticket-triage/internal/domain/resultmeta"
)

func validMeta() resultmeta.ResultMeta {
	return resultmeta.ResultMeta{
		Tier:           resultmeta.TierFast,
		RouteID:        "fake.fast.classify",
		Provider:       "fake",
		ModelID:        "fake-model",
		PromptVersion:  "classify.v1",
		SchemaVersion:  "classification.v1",
		RoutingVersion: "r1",
		FallbackDepth:  0,
	}
}

func TestParseRouteID(t *testing.T) {
	valid := []string{"a", "0", "anthropic.haiku.classify", "fake_alt.fast-1.image", strings.Repeat("a", 64)}
	for _, s := range valid {
		id, err := resultmeta.ParseRouteID(s)
		require.NoError(t, err, s)
		require.Equal(t, resultmeta.RouteID(s), id)
		require.True(t, id.Valid())
	}
	invalid := []string{"", ".a", "-a", "_a", "A", "a b", "a/b", "a:b", strings.Repeat("a", 65), "ключ"}
	for _, s := range invalid {
		_, err := resultmeta.ParseRouteID(s)
		require.Error(t, err, s)
		require.False(t, resultmeta.RouteID(s).Valid())
	}
}

func TestParseTier(t *testing.T) {
	for _, s := range []string{"fast", "strong", "adult_check"} {
		tier, err := resultmeta.ParseTier(s)
		require.NoError(t, err)
		require.True(t, tier.Valid())
	}
	for _, s := range []string{"", "Fast", "medium", "adult"} {
		_, err := resultmeta.ParseTier(s)
		require.Error(t, err, s)
	}
}

func TestResultMeta_ValidateAcceptsValid(t *testing.T) {
	require.NoError(t, validMeta().Validate())
	m := validMeta()
	m.Tier = resultmeta.TierStrong
	m.FallbackDepth = 2
	m.RoutingVersion = "r120"
	require.NoError(t, m.Validate())
}

func TestResultMeta_ValidateRejectsEachBadField(t *testing.T) {
	cases := map[string]func(m *resultmeta.ResultMeta){
		"tier":               func(m *resultmeta.ResultMeta) { m.Tier = "medium" },
		"empty tier":         func(m *resultmeta.ResultMeta) { m.Tier = "" },
		"route":              func(m *resultmeta.ResultMeta) { m.RouteID = "Bad Route" },
		"empty route":        func(m *resultmeta.ResultMeta) { m.RouteID = "" },
		"provider":           func(m *resultmeta.ResultMeta) { m.Provider = "" },
		"model":              func(m *resultmeta.ResultMeta) { m.ModelID = "" },
		"prompt version":     func(m *resultmeta.ResultMeta) { m.PromptVersion = "" },
		"schema version":     func(m *resultmeta.ResultMeta) { m.SchemaVersion = "" },
		"routing version":    func(m *resultmeta.ResultMeta) { m.RoutingVersion = "1" },
		"routing version r":  func(m *resultmeta.ResultMeta) { m.RoutingVersion = "r" },
		"routing version rx": func(m *resultmeta.ResultMeta) { m.RoutingVersion = "r1x" },
		"empty routing":      func(m *resultmeta.ResultMeta) { m.RoutingVersion = "" },
		"negative fallback":  func(m *resultmeta.ResultMeta) { m.FallbackDepth = -1 },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			m := validMeta()
			mutate(&m)
			err := m.Validate()
			require.ErrorIs(t, err, resultmeta.ErrInvalidMeta)
		})
	}
}

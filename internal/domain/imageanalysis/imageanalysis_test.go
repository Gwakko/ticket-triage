package imageanalysis_test

import (
	"math"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Gwakko/ticket-triage/internal/domain/classification"
	"github.com/Gwakko/ticket-triage/internal/domain/imageanalysis"
	"github.com/Gwakko/ticket-triage/internal/domain/resultmeta"
)

func metaFor(tier resultmeta.Tier) imageanalysis.Meta {
	return imageanalysis.Meta{
		ResultMeta: resultmeta.ResultMeta{
			Tier: tier, RouteID: "img-main", Provider: "fake", ModelID: "m",
			PromptVersion: "image.v1", SchemaVersion: "image_analysis.v1", RoutingVersion: "r1",
		},
		SanitizerVersion: "s1",
	}
}

func valid() imageanalysis.Fields {
	return imageanalysis.Fields{
		ContentType: imageanalysis.ContentScreenshot, Description: "A screenshot.", Objects: []string{"button"},
		VisibleText: "Order delayed", TextLanguage: "en",
		AdultContent: imageanalysis.AdultSafe, AdultConfidence: 0.9, MinorIndicator: imageanalysis.MinorNone,
		SensitiveFlags: []imageanalysis.SensitiveFlag{imageanalysis.FlagPaymentCard, imageanalysis.FlagWeapon},
		Reason:         "Ordinary screenshot.",
	}
}

func TestNew_Valid(t *testing.T) {
	a, err := imageanalysis.New(valid(), metaFor(resultmeta.TierStrong))
	require.NoError(t, err)
	require.Equal(t, resultmeta.TierStrong, a.Meta.Tier)
}

func TestNew_Invariants(t *testing.T) {
	runes := func(n int) string { return strings.Repeat("ж", n) }
	cases := []struct {
		name string
		mut  func(f *imageanalysis.Fields, m *imageanalysis.Meta)
	}{
		{"content type unknown", func(f *imageanalysis.Fields, _ *imageanalysis.Meta) { f.ContentType = "video" }},
		{"description empty", func(f *imageanalysis.Fields, _ *imageanalysis.Meta) { f.Description = "" }},
		{"description 301 runes", func(f *imageanalysis.Fields, _ *imageanalysis.Meta) { f.Description = runes(301) }},
		{"11 objects", func(f *imageanalysis.Fields, _ *imageanalysis.Meta) {
			f.Objects = []string{"a", "b", "c", "d", "e", "f", "g", "h", "i", "j", "k"}
		}},
		{"object empty", func(f *imageanalysis.Fields, _ *imageanalysis.Meta) { f.Objects = []string{"a", ""} }},
		{"object 41 runes", func(f *imageanalysis.Fields, _ *imageanalysis.Meta) { f.Objects = []string{runes(41)} }},
		{"object duplicate", func(f *imageanalysis.Fields, _ *imageanalysis.Meta) { f.Objects = []string{"a", "b", "a"} }},
		{"visible text 2001 runes", func(f *imageanalysis.Fields, _ *imageanalysis.Meta) { f.VisibleText = runes(2001) }},
		{"text language upper case", func(f *imageanalysis.Fields, _ *imageanalysis.Meta) { f.TextLanguage = "EN" }},
		{"text language set for empty text", func(f *imageanalysis.Fields, _ *imageanalysis.Meta) { f.VisibleText = "" }},
		{"text language set for blank text", func(f *imageanalysis.Fields, _ *imageanalysis.Meta) { f.VisibleText = "  " }},
		{"adult verdict unknown", func(f *imageanalysis.Fields, _ *imageanalysis.Meta) { f.AdultContent = "nsfw" }},
		{"adult confidence above 1", func(f *imageanalysis.Fields, _ *imageanalysis.Meta) { f.AdultConfidence = 1.01 }},
		{"adult confidence negative", func(f *imageanalysis.Fields, _ *imageanalysis.Meta) { f.AdultConfidence = -0.01 }},
		{"adult confidence NaN", func(f *imageanalysis.Fields, _ *imageanalysis.Meta) { f.AdultConfidence = math.NaN() }},
		{"adult confidence Inf", func(f *imageanalysis.Fields, _ *imageanalysis.Meta) { f.AdultConfidence = math.Inf(-1) }},
		{"minor indicator unknown", func(f *imageanalysis.Fields, _ *imageanalysis.Meta) { f.MinorIndicator = "yes" }},
		{"sensitive flag unknown", func(f *imageanalysis.Fields, _ *imageanalysis.Meta) {
			f.SensitiveFlags = []imageanalysis.SensitiveFlag{"gore"}
		}},
		{"sensitive flags duplicate", func(f *imageanalysis.Fields, _ *imageanalysis.Meta) {
			f.SensitiveFlags = []imageanalysis.SensitiveFlag{imageanalysis.FlagWeapon, imageanalysis.FlagWeapon}
		}},
		{"sensitive flags unsorted", func(f *imageanalysis.Fields, _ *imageanalysis.Meta) {
			f.SensitiveFlags = []imageanalysis.SensitiveFlag{imageanalysis.FlagWeapon, imageanalysis.FlagViolence}
		}},
		{"reason empty", func(f *imageanalysis.Fields, _ *imageanalysis.Meta) { f.Reason = "" }},
		{"reason 301 runes", func(f *imageanalysis.Fields, _ *imageanalysis.Meta) { f.Reason = runes(301) }},
		{"meta tier adult_check", func(_ *imageanalysis.Fields, m *imageanalysis.Meta) { m.Tier = resultmeta.TierAdultCheck }},
		{"meta sanitizer version empty", func(_ *imageanalysis.Fields, m *imageanalysis.Meta) { m.SanitizerVersion = "" }},
		{"meta routing version bad", func(_ *imageanalysis.Fields, m *imageanalysis.Meta) { m.RoutingVersion = "1" }},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f, m := valid(), metaFor(resultmeta.TierFast)
			c.mut(&f, &m)
			_, err := imageanalysis.New(f, m)
			require.ErrorIs(t, err, imageanalysis.ErrInvalid)
		})
	}
}

func TestNew_Accepted(t *testing.T) {
	runes := func(n int) string { return strings.Repeat("ж", n) }
	cases := []struct {
		name string
		mut  func(f *imageanalysis.Fields)
	}{
		{"no objects, no flags", func(f *imageanalysis.Fields) { f.Objects = nil; f.SensitiveFlags = nil }},
		{"10 objects of 40 runes", func(f *imageanalysis.Fields) {
			f.Objects = []string{runes(40), "b", "c", "d", "e", "f", "g", "h", "i", "j"}
		}},
		{"empty text with und", func(f *imageanalysis.Fields) { f.VisibleText = ""; f.TextLanguage = classification.Und }},
		{"text of 2000 runes truncated flag", func(f *imageanalysis.Fields) {
			f.VisibleText = runes(2000)
			f.VisibleTextTruncated = true
		}},
		{"confidence 0", func(f *imageanalysis.Fields) { f.AdultConfidence = 0 }},
		{"confidence 1", func(f *imageanalysis.Fields) { f.AdultConfidence = 1 }},
		{"description 300 runes", func(f *imageanalysis.Fields) { f.Description = runes(300) }},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := valid()
			c.mut(&f)
			_, err := imageanalysis.New(f, metaFor(resultmeta.TierFast))
			require.NoError(t, err)
		})
	}
}

func TestNewAdultCheck(t *testing.T) {
	good := imageanalysis.AdultCheckFields{
		AdultContent: imageanalysis.AdultUncertain, AdultConfidence: 0.4, MinorIndicator: imageanalysis.MinorPossible,
		Reason: "Low quality.",
	}
	a, err := imageanalysis.NewAdultCheck(good, metaFor(resultmeta.TierAdultCheck))
	require.NoError(t, err)
	require.Equal(t, imageanalysis.AdultUncertain, a.AdultContent)

	cases := []struct {
		name string
		mut  func(f *imageanalysis.AdultCheckFields, m *imageanalysis.Meta)
	}{
		{"verdict unknown", func(f *imageanalysis.AdultCheckFields, _ *imageanalysis.Meta) { f.AdultContent = "x" }},
		{"confidence above 1", func(f *imageanalysis.AdultCheckFields, _ *imageanalysis.Meta) { f.AdultConfidence = 2 }},
		{"confidence NaN", func(f *imageanalysis.AdultCheckFields, _ *imageanalysis.Meta) { f.AdultConfidence = math.NaN() }},
		{"minor indicator unknown", func(f *imageanalysis.AdultCheckFields, _ *imageanalysis.Meta) { f.MinorIndicator = "x" }},
		{"reason empty", func(f *imageanalysis.AdultCheckFields, _ *imageanalysis.Meta) { f.Reason = " " }},
		{"reason 301 runes", func(f *imageanalysis.AdultCheckFields, _ *imageanalysis.Meta) { f.Reason = strings.Repeat("ж", 301) }},
		{"meta tier fast", func(_ *imageanalysis.AdultCheckFields, m *imageanalysis.Meta) { m.Tier = resultmeta.TierFast }},
		{"meta sanitizer version empty", func(_ *imageanalysis.AdultCheckFields, m *imageanalysis.Meta) { m.SanitizerVersion = "" }},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f, m := good, metaFor(resultmeta.TierAdultCheck)
			c.mut(&f, &m)
			_, err := imageanalysis.NewAdultCheck(f, m)
			require.ErrorIs(t, err, imageanalysis.ErrInvalid)
		})
	}
}

func TestEnums(t *testing.T) {
	for _, s := range []string{"photo", "screenshot", "document", "illustration", "blank_or_unreadable", "other"} {
		_, err := imageanalysis.ParseContentType(s)
		require.NoError(t, err, s)
	}
	_, err := imageanalysis.ParseContentType("Photo")
	require.Error(t, err)
	for _, s := range []string{"safe", "suggestive", "uncertain", "explicit"} {
		_, err := imageanalysis.ParseAdultVerdict(s)
		require.NoError(t, err, s)
	}
	_, err = imageanalysis.ParseAdultVerdict("nsfw")
	require.Error(t, err)
	for _, s := range []string{"none", "possible"} {
		_, err := imageanalysis.ParseMinorIndicator(s)
		require.NoError(t, err, s)
	}
	for _, s := range []string{"violence", "weapon", "self_harm", "identity_document", "payment_card"} {
		_, err := imageanalysis.ParseSensitiveFlag(s)
		require.NoError(t, err, s)
	}
	_, err = imageanalysis.ParseSensitiveFlag("gore")
	require.Error(t, err)

	// Strictness order of the verdicts: safe < suggestive < uncertain < explicit.
	require.Less(t, imageanalysis.AdultSafe.Rank(), imageanalysis.AdultSuggestive.Rank())
	require.Less(t, imageanalysis.AdultSuggestive.Rank(), imageanalysis.AdultUncertain.Rank())
	require.Less(t, imageanalysis.AdultUncertain.Rank(), imageanalysis.AdultExplicit.Rank())
	require.Equal(t, 0, imageanalysis.AdultVerdict("x").Rank())
}

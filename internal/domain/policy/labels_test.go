package policy_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Gwakko/ticket-triage/internal/domain/classification"
	"github.com/Gwakko/ticket-triage/internal/domain/policy"
	"github.com/Gwakko/ticket-triage/internal/domain/resultmeta"
)

func TestEffectiveLabelsOfFastOnlyAreTheFastLabels(t *testing.T) {
	f := fast(t)

	l := policy.EffectiveLabels(f, nil)

	require.Equal(t, classification.CategoryDelivery, l.Category)
	require.Equal(t, classification.ImportanceMedium, l.Importance)
	require.Equal(t, classification.ActionReplyTemplate, l.Action)
	require.Equal(t, resultmeta.TierFast, l.Meta.Tier)
	require.Equal(t, fastText, l.Meta.RouteID)
}

func TestEffectiveLabelsTakeStrongLabelsMaximaAndFlags(t *testing.T) {
	f := fast(t)
	s := strong(t, func(f *classification.Fields) {
		f.Importance = classification.ImportanceHigh
		f.Urgency = classification.UrgencyHigh
		f.IsClaim = true
		f.Action = classification.ActionRequestInfo
		f.TemplateID = nil
	})

	l := policy.EffectiveLabels(f, s)

	require.Equal(t, classification.ImportanceHigh, l.Importance)
	require.Equal(t, classification.UrgencyHigh, l.Urgency)
	require.True(t, l.IsClaim)
	require.Equal(t, classification.ActionRequestInfo, l.Action)
	require.Nil(t, l.TemplateID)
	require.Equal(t, resultmeta.TierStrong, l.Meta.Tier)
}

package anthropic_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Gwakko/ticket-triage/internal/adapter/llm/anthropic"
	"github.com/Gwakko/ticket-triage/internal/usecase/routing"
)

// Covers: EC-125
// The adapter description for the routing catalog accepts effort but not temperature, and has no
// sampling capability, so routing.Validate rejects temperature on an Anthropic route at startup.
func TestSpec_TemperatureIsNotAcceptable(t *testing.T) {
	spec := anthropic.Spec()
	require.True(t, spec.AcceptsParam(routing.ParamEffort))
	require.False(t, spec.AcceptsParam(routing.ParamTemperature))
	require.False(t, spec.HasCapability(routing.CapSampling))
	for _, c := range []routing.Capability{routing.CapText, routing.CapVision, routing.CapStructuredOutput, routing.CapEffort} {
		require.True(t, spec.HasCapability(c), c)
	}
	require.True(t, spec.RequiresAPIKey)
	require.Empty(t, spec.ExtraKeys)
}

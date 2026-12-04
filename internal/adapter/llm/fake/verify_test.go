package fake_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Gwakko/ticket-triage/internal/adapter/llm/fake"
	"github.com/Gwakko/ticket-triage/internal/usecase/port"
	"github.com/Gwakko/ticket-triage/internal/usecase/routing"
)

var allCaps = []routing.Capability{routing.CapText, routing.CapVision, routing.CapStructuredOutput}

func TestVerifyModel_WithoutAListingConfirmsEverything(t *testing.T) {
	c := newClient(t, fake.Config{})
	require.NoError(t, c.VerifyModel(context.Background(), "any", port.ModelExpectation{Capabilities: allCaps, MaxTokens: 1 << 20}))
}

func TestVerifyModel_AgainstAListing(t *testing.T) {
	c := newClient(t, fake.Config{})
	c.SetModelListing(map[string]fake.ModelListing{
		"fast":   {Capabilities: []routing.Capability{routing.CapText, routing.CapStructuredOutput}, MaxTokens: 4096},
		"strong": {Capabilities: allCaps, MaxTokens: 8192},
	})
	ctx := context.Background()

	require.NoError(t, c.VerifyModel(ctx, "strong", port.ModelExpectation{Capabilities: allCaps, MaxTokens: 8192}))
	require.NoError(t, c.VerifyModel(ctx, "fast", port.ModelExpectation{Capabilities: []routing.Capability{routing.CapText}, MaxTokens: 4096}))

	cases := map[string]struct {
		model string
		want  port.ModelExpectation
	}{
		"capability missing": {"fast", port.ModelExpectation{Capabilities: allCaps}},
		"unknown model":      {"other", port.ModelExpectation{Capabilities: []routing.Capability{routing.CapText}}},
		"max_tokens too big": {"fast", port.ModelExpectation{Capabilities: []routing.Capability{routing.CapText}, MaxTokens: 4097}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			require.ErrorIs(t, c.VerifyModel(ctx, tc.model, tc.want), port.ErrModelMismatch)
		})
	}
}

func TestVerifyModel_UnavailableIsNotAMismatch(t *testing.T) {
	c := newClient(t, fake.Config{})
	c.SetModelsUnavailable(fake.ErrModelsDown)
	err := c.VerifyModel(context.Background(), "fast", port.ModelExpectation{})
	require.ErrorIs(t, err, fake.ErrModelsDown)
	require.NotErrorIs(t, err, port.ErrModelMismatch)

	c.SetModelListing(map[string]fake.ModelListing{"fast": {Capabilities: allCaps}})
	require.NoError(t, c.VerifyModel(context.Background(), "fast", port.ModelExpectation{Capabilities: allCaps}),
		"a listing replaces the unavailable state")
}

func TestVerifyModel_HonoursCancellation(t *testing.T) {
	c := newClient(t, fake.Config{})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	require.ErrorIs(t, c.VerifyModel(ctx, "fast", port.ModelExpectation{}), context.Canceled)
}

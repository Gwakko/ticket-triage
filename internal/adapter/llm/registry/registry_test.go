package registry_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Gwakko/ticket-triage/internal/adapter/llm/registry"
	"github.com/Gwakko/ticket-triage/internal/domain/resultmeta"
	"github.com/Gwakko/ticket-triage/internal/usecase/port"
)

type textStub struct{ name string }

func (textStub) AnalyzeText(context.Context, port.TextRequest) (port.ModelResponse, error) {
	return port.ModelResponse{}, nil
}

type imageStub struct{ name string }

func (imageStub) AnalyzeImage(context.Context, port.ImageRequest) (port.ModelResponse, error) {
	return port.ModelResponse{}, nil
}

func TestRegistry_ReturnsTheAnalyzerOfTheRoute(t *testing.T) {
	text, image := textStub{"t"}, imageStub{"i"}
	var reg port.AnalyzerRegistry
	reg, err := registry.New([]registry.Entry{
		{Route: "a.fast.classify", Text: text},
		{Route: "a.fast.image", Text: textStub{"t2"}, Image: image},
	})
	require.NoError(t, err)

	got, err := reg.Text("a.fast.classify")
	require.NoError(t, err)
	require.Equal(t, text, got)
	gotImg, err := reg.Image("a.fast.image")
	require.NoError(t, err)
	require.Equal(t, image, gotImg)
	gotText, err := reg.Text("a.fast.image")
	require.NoError(t, err)
	require.Equal(t, textStub{"t2"}, gotText)
}

func TestRegistry_UnknownRoute(t *testing.T) {
	reg, err := registry.New([]registry.Entry{{Route: "a.fast.classify", Text: textStub{}}})
	require.NoError(t, err)
	_, err = reg.Text("b.fast.classify")
	require.ErrorIs(t, err, port.ErrRouteNotFound)
	_, err = reg.Image("b.fast.classify")
	require.ErrorIs(t, err, port.ErrRouteNotFound)
}

func TestRegistry_CapabilityTheRouteLacks(t *testing.T) {
	reg, err := registry.New([]registry.Entry{
		{Route: "a.fast.classify", Text: textStub{}},
		{Route: "a.fast.image", Image: imageStub{}},
	})
	require.NoError(t, err)
	_, err = reg.Image("a.fast.classify")
	require.ErrorIs(t, err, port.ErrCapabilityUnsupported)
	require.NotErrorIs(t, err, port.ErrRouteNotFound)
	_, err = reg.Text("a.fast.image")
	require.ErrorIs(t, err, port.ErrCapabilityUnsupported)
}

func TestRegistry_RejectsBrokenEntries(t *testing.T) {
	cases := map[string][]registry.Entry{
		"duplicate route":   {{Route: "a.fast.classify", Text: textStub{}}, {Route: "a.fast.classify", Text: textStub{}}},
		"no analyzer":       {{Route: "a.fast.classify"}},
		"invalid route id":  {{Route: "Not A Route", Text: textStub{}}},
		"empty route id":    {{Route: "", Text: textStub{}}},
		"second one broken": {{Route: "a.fast.classify", Text: textStub{}}, {Route: "a.fast.image"}},
	}
	for name, entries := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := registry.New(entries)
			require.Error(t, err)
		})
	}
}

func TestRegistry_EmptyRegistryIsValid(t *testing.T) {
	reg, err := registry.New(nil)
	require.NoError(t, err)
	_, err = reg.Text("a.fast.classify")
	require.ErrorIs(t, err, port.ErrRouteNotFound)
	require.Empty(t, reg.Routes())
}

func TestRegistry_RoutesAreSorted(t *testing.T) {
	reg, err := registry.New([]registry.Entry{
		{Route: "b.fast.classify", Text: textStub{}}, {Route: "a.fast.classify", Text: textStub{}},
	})
	require.NoError(t, err)
	require.Equal(t, []resultmeta.RouteID{"a.fast.classify", "b.fast.classify"}, reg.Routes())
}

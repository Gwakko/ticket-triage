package app

import (
	"github.com/Gwakko/ticket-triage/internal/adapter/llm/anthropic"
	"github.com/Gwakko/ticket-triage/internal/usecase/port"
	"github.com/Gwakko/ticket-triage/internal/usecase/routing"
)

// anthropicProvider adapts an anthropic.Client to ProviderClient: the adapter binds analyzers to a
// model and parameters, the route carries both. It also satisfies port.ModelVerifier (V11) through
// the embedded client.
type anthropicProvider struct{ *anthropic.Client }

var (
	_ ProviderClient     = anthropicProvider{}
	_ port.ModelVerifier = anthropicProvider{}
)

// newAnthropicProvider is the factory of the "anthropic" adapter kind. The key comes from the
// variable named by providers.<n>.api_key_env, read by the composition root (V9).
func newAnthropicProvider(in ProviderInit) (ProviderClient, error) {
	c, err := anthropic.New(anthropic.Config{Name: in.Name, APIKey: in.APIKey, Endpoint: in.Provider.Endpoint})
	if err != nil {
		return nil, err
	}
	return anthropicProvider{c}, nil
}

func (p anthropicProvider) TextAnalyzer(r routing.Route) port.TextAnalyzer {
	return p.Client.TextAnalyzer(r.Model, r.Params)
}

func (p anthropicProvider) ImageAnalyzer(r routing.Route) port.ImageAnalyzer {
	return p.Client.ImageAnalyzer(r.Model, r.Params)
}

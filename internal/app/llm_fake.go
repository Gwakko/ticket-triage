package app

import (
	"context"
	"maps"

	"github.com/Gwakko/ticket-triage/internal/adapter/llm/fake"
	"github.com/Gwakko/ticket-triage/internal/usecase/port"
	"github.com/Gwakko/ticket-triage/internal/usecase/routing"
)

// fakeProvider adapts a fake.Client to ProviderClient (the fake binds a route label to its
// analyzers for the per-route concurrency counters).
type fakeProvider struct{ c *fake.Client }

var (
	_ ProviderClient     = fakeProvider{}
	_ port.ModelVerifier = fakeProvider{}
)

// newFakeProvider is the factory of the "fake" adapter kind. TT_FAKE_FIXTURES_DIR, when set,
// overrides extra.fixtures_dir of routing.json (00 section 7).
func newFakeProvider(in ProviderInit) (ProviderClient, error) {
	extra := maps.Clone(in.Provider.Extra)
	if in.FakeFixturesDir != "" {
		if extra == nil {
			extra = map[string]string{}
		}
		extra[fake.ExtraFixturesDir] = in.FakeFixturesDir
	}
	cfg, err := fake.ConfigFromExtra(in.Name, extra, "")
	if err != nil {
		return nil, err
	}
	if in.FakeFixtures != nil {
		cfg.Fixtures = in.FakeFixtures
	}
	c, err := fake.New(cfg)
	if err != nil {
		return nil, err
	}
	return fakeProvider{c: c}, nil
}

func (p fakeProvider) TextAnalyzer(r routing.Route) port.TextAnalyzer {
	return p.c.TextAnalyzer(r.Model, r.Params, fake.WithRoute(string(r.ID)))
}

func (p fakeProvider) ImageAnalyzer(r routing.Route) port.ImageAnalyzer {
	return p.c.ImageAnalyzer(r.Model, r.Params, fake.WithRoute(string(r.ID)))
}

func (p fakeProvider) VerifyModel(ctx context.Context, model string, want port.ModelExpectation) error {
	return p.c.VerifyModel(ctx, model, want)
}

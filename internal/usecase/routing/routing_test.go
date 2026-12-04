package routing_test

import (
	"crypto/sha256"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/Gwakko/ticket-triage/internal/usecase/routing"
)

// Neutral provider, model and route names: the tests do not depend on real model ids.

func catalog() routing.AdapterCatalog {
	return routing.StaticCatalog{
		"anthropic": {
			Capabilities:   []routing.Capability{routing.CapText, routing.CapVision, routing.CapStructuredOutput, routing.CapEffort},
			RouteParams:    []string{routing.ParamEffort},
			RequiresAPIKey: true,
		},
		"fake": {
			Capabilities: []routing.Capability{
				routing.CapText, routing.CapVision, routing.CapStructuredOutput, routing.CapEffort, routing.CapSampling,
			},
			RouteParams: []string{routing.ParamEffort, routing.ParamTemperature},
			ExtraKeys:   []string{"fixtures_dir", "fail_all"},
		},
	}
}

func ptr[T any](v T) *T { return &v }

func route(id, provider, model string, fallback ...routing.RouteID) routing.Route {
	effort := ptr("low")
	if model == "model-text" {
		effort = nil // the model has no effort capability
	}
	return routing.Route{
		ID:          routing.RouteID(id),
		Provider:    provider,
		Model:       model,
		Params:      routing.Params{Effort: effort, MaxTokens: 4096},
		Timeout:     60 * time.Second,
		Retries:     3,
		TokenBudget: 40000,
		Fallback:    fallback,
	}
}

// base returns a valid configuration shaped like the default one of 03 section 6.8.
func base() routing.Config {
	full := []routing.Capability{routing.CapText, routing.CapVision, routing.CapStructuredOutput, routing.CapEffort}
	cfg := routing.Config{
		RoutingVersion: "r1",
		Providers: map[string]routing.Provider{
			"main": {
				Name: "main", Adapter: "anthropic", APIKeyEnv: "MAIN_API_KEY", MaxInflight: 4,
				Breaker: routing.Breaker{Failures: 5, Open: 30 * time.Second, OpenMax: 5 * time.Minute},
				Models: map[string]routing.ModelInfo{
					"model-fast":   {Capabilities: full},
					"model-strong": {Capabilities: full},
					"model-text":   {Capabilities: []routing.Capability{routing.CapText, routing.CapStructuredOutput}},
				},
			},
		},
		Routes: map[routing.RouteID]routing.Route{},
		Stages: map[routing.Stage]*routing.RouteID{},
	}
	for _, r := range []routing.Route{
		route("main.fast.classify", "main", "model-fast"),
		route("main.strong.classify", "main", "model-strong"),
		route("main.fast.image", "main", "model-fast"),
		route("main.strong.image", "main", "model-strong"),
	} {
		cfg.Routes[r.ID] = r
	}
	stage := func(s routing.Stage, id string) {
		r := routing.RouteID(id)
		cfg.Stages[s] = &r
	}
	stage(routing.StageTicketClassify, "main.fast.classify")
	stage(routing.StageTicketEscalate, "main.strong.classify")
	stage(routing.StageImageAnalyze, "main.fast.image")
	stage(routing.StageImageEscalate, "main.strong.image")
	cfg.Stages[routing.StageImageAdultCheck] = nil
	return cfg
}

func setRoute(cfg routing.Config, id string, f func(*routing.Route)) {
	r := cfg.Routes[routing.RouteID(id)]
	f(&r)
	cfg.Routes[routing.RouteID(id)] = r
}

func setProvider(cfg routing.Config, name string, f func(*routing.Provider)) {
	p := cfg.Providers[name]
	f(&p)
	cfg.Providers[name] = p
}

func addRoute(cfg routing.Config, r routing.Route) { cfg.Routes[r.ID] = r }

func stageTo(cfg routing.Config, s routing.Stage, id string) {
	r := routing.RouteID(id)
	cfg.Stages[s] = &r
}

func problems(t *testing.T, err error) routing.Errors {
	t.Helper()
	var es routing.Errors
	require.ErrorAs(t, err, &es)
	return es
}

type validateCase struct {
	name   string
	mutate func(cfg routing.Config)
	code   routing.Code
	path   string
}

func runValidateCases(t *testing.T, cases []validateCase) {
	t.Helper()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := base()
			tc.mutate(cfg)
			err := routing.Validate(cfg, catalog())
			require.Error(t, err)
			es := problems(t, err)
			require.Truef(t, es.Contains(tc.code, tc.path), "want %s at %s, got: %v", tc.code, tc.path, err)
			require.Lenf(t, es, 1, "exactly one problem expected, got: %v", err)
		})
	}
}

func TestValidate_BaseIsValid(t *testing.T) {
	require.NoError(t, routing.Validate(base(), catalog()))
}

// V1: routing_version format.
func TestValidate_RoutingVersion(t *testing.T) {
	for _, v := range []string{"v1", "", "r", "r1x", "R1", "1"} {
		t.Run("version "+v, func(t *testing.T) {
			cfg := base()
			cfg.RoutingVersion = v
			es := problems(t, routing.Validate(cfg, catalog()))
			require.True(t, es.Contains(routing.CodeRoutingVersionInvalid, "routing_version"), "%v", es)
		})
	}
	for _, v := range []string{"r0", "r1", "r42"} {
		cfg := base()
		cfg.RoutingVersion = v
		require.NoError(t, routing.Validate(cfg, catalog()), v)
	}
}

// EC-126, scenario routing_version "v1".
// Covers: EC-126
func TestValidate_RoutingVersionV1(t *testing.T) {
	cfg := base()
	cfg.RoutingVersion = "v1"
	es := problems(t, routing.Validate(cfg, catalog()))
	require.True(t, es.Contains(routing.CodeRoutingVersionInvalid, "routing_version"))
}

// V2: unknown provider.
func TestValidate_UnknownProvider(t *testing.T) {
	cases := []validateCase{
		// EC-121, scenario "route refers to provider openai that is not in providers".
		// Covers: EC-121
		{"route refers to unknown provider", func(c routing.Config) {
			setRoute(c, "main.strong.image", func(r *routing.Route) { r.Provider = "openai" })
		}, routing.CodeUnknownProvider, "routes.main.strong.image.provider"},
	}
	runValidateCases(t, cases)
}

// V2: the adapter kind must be registered. (The factory table itself is built by internal/app.)
func TestValidate_UnknownAdapter(t *testing.T) {
	runValidateCases(t, []validateCase{
		{"adapter without factory", func(c routing.Config) {
			setProvider(c, "main", func(p *routing.Provider) { p.Adapter = "openaicompat" })
		}, routing.CodeUnknownAdapter, "providers.main.adapter"},
	})
}

// V3: model in the catalog of the provider.
func TestValidate_UnknownModel(t *testing.T) {
	runValidateCases(t, []validateCase{
		{"route model not in catalog", func(c routing.Config) {
			setRoute(c, "main.fast.classify", func(r *routing.Route) { r.Model = "model-missing" })
		}, routing.CodeUnknownModel, "routes.main.fast.classify.model"},
		{"unused route model not in catalog", func(c routing.Config) {
			addRoute(c, route("main.spare", "main", "model-missing"))
		}, routing.CodeUnknownModel, "routes.main.spare.model"},
	})
}

// V4: capabilities of the primary route and of the routes of its fallback chain.
func TestValidate_Capabilities(t *testing.T) {
	runValidateCases(t, []validateCase{
		// EC-122 (a): image_analyze points at a model without vision.
		// Covers: EC-122
		{"image_analyze on a model without vision", func(c routing.Config) {
			setRoute(c, "main.fast.image", func(r *routing.Route) { r.Model = "model-text"; r.Params.Effort = nil })
		}, routing.CodeCapabilityMissing, "routes.main.fast.image.model"},
		// EC-122 (b): a model without vision only in the fallback chain of image_escalate.
		// Covers: EC-122
		{"model without vision in the fallback chain of image_escalate", func(c routing.Config) {
			addRoute(c, route("main.novision.image", "main", "model-text"))
			setRoute(c, "main.strong.image", func(r *routing.Route) { r.Fallback = []routing.RouteID{"main.novision.image"} })
		}, routing.CodeCapabilityMissing, "routes.main.novision.image.model"},
		{"text stage on a model without structured_output", func(c routing.Config) {
			setProvider(c, "main", func(p *routing.Provider) {
				p.Models["model-text"] = routing.ModelInfo{Capabilities: []routing.Capability{routing.CapText}}
			})
			setRoute(c, "main.strong.classify", func(r *routing.Route) { r.Model = "model-text"; r.Params.Effort = nil })
		}, routing.CodeCapabilityMissing, "routes.main.strong.classify.model"},
		{"text stage on a model without text", func(c routing.Config) {
			setProvider(c, "main", func(p *routing.Provider) {
				p.Models["model-text"] = routing.ModelInfo{Capabilities: []routing.Capability{routing.CapStructuredOutput}}
			})
			setRoute(c, "main.strong.classify", func(r *routing.Route) { r.Model = "model-text"; r.Params.Effort = nil })
		}, routing.CodeCapabilityMissing, "routes.main.strong.classify.model"},
		{"adult check on a model without vision", func(c routing.Config) {
			addRoute(c, route("main.adult", "main", "model-text"))
			stageTo(c, routing.StageImageAdultCheck, "main.adult")
		}, routing.CodeCapabilityMissing, "routes.main.adult.model"},
	})
}

// EC-122 (c): an unused image route without vision does not stop the start.
// Covers: EC-122
func TestValidate_UnusedRouteWithoutVisionStarts(t *testing.T) {
	cfg := base()
	addRoute(cfg, route("main.spare.image", "main", "model-text"))
	require.NoError(t, routing.Validate(cfg, catalog()))
}

func TestValidate_UnknownCapabilityInCatalog(t *testing.T) {
	runValidateCases(t, []validateCase{
		{"capability that does not exist", func(c routing.Config) {
			setProvider(c, "main", func(p *routing.Provider) {
				p.Models["model-text"] = routing.ModelInfo{Capabilities: []routing.Capability{routing.CapText, routing.CapStructuredOutput, "telepathy"}}
			})
		}, routing.CodeCapabilityUnknown, "providers.main.models.model-text.capabilities[2]"},
		{"capability the adapter kind cannot provide", func(c routing.Config) {
			setProvider(c, "main", func(p *routing.Provider) {
				p.Models["model-text"] = routing.ModelInfo{Capabilities: []routing.Capability{routing.CapText, routing.CapStructuredOutput, routing.CapSampling}}
			})
		}, routing.CodeCapabilityUnsupported, "providers.main.models.model-text.capabilities[2]"},
	})
}

// V5: route parameters.
func TestValidate_Params(t *testing.T) {
	fakeProvider := func(c routing.Config) {
		c.Providers["fake"] = routing.Provider{
			Name: "fake", Adapter: "fake", MaxInflight: 4,
			Breaker: routing.Breaker{Failures: 5, Open: time.Second, OpenMax: time.Minute},
			Models: map[string]routing.ModelInfo{
				"fake-fast": {Capabilities: []routing.Capability{routing.CapText, routing.CapVision, routing.CapStructuredOutput, routing.CapEffort, routing.CapSampling}},
			},
		}
		addRoute(c, route("fake.spare", "fake", "fake-fast"))
	}
	runValidateCases(t, []validateCase{
		// EC-125: temperature on a route of the adapter that does not accept it.
		// Covers: EC-125
		{"temperature on an anthropic-like route", func(c routing.Config) {
			setRoute(c, "main.fast.classify", func(r *routing.Route) { r.Params.Temperature = ptr(0.2) })
		}, routing.CodeParamUnsupported, "routes.main.fast.classify.params.temperature"},
		// EC-125: effort on a model without the effort capability.
		// Covers: EC-125
		{"effort on a model without effort", func(c routing.Config) {
			setProvider(c, "main", func(p *routing.Provider) {
				p.Models["model-noeffort"] = routing.ModelInfo{Capabilities: []routing.Capability{routing.CapText, routing.CapVision, routing.CapStructuredOutput}}
			})
			setRoute(c, "main.fast.classify", func(r *routing.Route) { r.Model = "model-noeffort" })
		}, routing.CodeParamUnsupported, "routes.main.fast.classify.params.effort"},
		// EC-125: effort "extreme".
		// Covers: EC-125
		{"effort extreme", func(c routing.Config) {
			setRoute(c, "main.fast.classify", func(r *routing.Route) { r.Params.Effort = ptr("extreme") })
		}, routing.CodeParamOutOfRange, "routes.main.fast.classify.params.effort"},
		// EC-125: route max_inflight 8 against the provider limit of 4.
		// Covers: EC-125
		{"route max_inflight above the provider", func(c routing.Config) {
			setRoute(c, "main.strong.classify", func(r *routing.Route) { r.MaxInflight = 8 })
		}, routing.CodeParamOutOfRange, "routes.main.strong.classify.max_inflight"},
		// EC-125: token_budget not above max_tokens.
		// Covers: EC-125
		{"token_budget equals max_tokens", func(c routing.Config) {
			setRoute(c, "main.fast.classify", func(r *routing.Route) { r.TokenBudget = r.Params.MaxTokens })
		}, routing.CodeParamOutOfRange, "routes.main.fast.classify.token_budget"},
		{"token_budget below max_tokens", func(c routing.Config) {
			setRoute(c, "main.fast.classify", func(r *routing.Route) { r.TokenBudget = 10 })
		}, routing.CodeParamOutOfRange, "routes.main.fast.classify.token_budget"},
		// EC-125: timeout "0s".
		// Covers: EC-125
		{"timeout zero", func(c routing.Config) {
			setRoute(c, "main.fast.classify", func(r *routing.Route) { r.Timeout = 0 })
		}, routing.CodeParamOutOfRange, "routes.main.fast.classify.timeout"},
		{"timeout above 10 minutes", func(c routing.Config) {
			setRoute(c, "main.fast.classify", func(r *routing.Route) { r.Timeout = 10*time.Minute + time.Second })
		}, routing.CodeParamOutOfRange, "routes.main.fast.classify.timeout"},
		{"max_tokens zero", func(c routing.Config) {
			setRoute(c, "main.fast.classify", func(r *routing.Route) { r.Params.MaxTokens = 0 })
		}, routing.CodeParamOutOfRange, "routes.main.fast.classify.params.max_tokens"},
		{"max_tokens above 128000", func(c routing.Config) {
			setRoute(c, "main.fast.classify", func(r *routing.Route) { r.Params.MaxTokens = 128001; r.TokenBudget = 200000 })
		}, routing.CodeParamOutOfRange, "routes.main.fast.classify.params.max_tokens"},
		{"retries zero", func(c routing.Config) {
			setRoute(c, "main.fast.classify", func(r *routing.Route) { r.Retries = 0 })
		}, routing.CodeParamOutOfRange, "routes.main.fast.classify.retries"},
		{"retries six", func(c routing.Config) {
			setRoute(c, "main.fast.classify", func(r *routing.Route) { r.Retries = 6 })
		}, routing.CodeParamOutOfRange, "routes.main.fast.classify.retries"},
		{"negative route max_inflight", func(c routing.Config) {
			setRoute(c, "main.fast.classify", func(r *routing.Route) { r.MaxInflight = -1 })
		}, routing.CodeParamOutOfRange, "routes.main.fast.classify.max_inflight"},
		{"route breaker without failures", func(c routing.Config) {
			setRoute(c, "main.fast.classify", func(r *routing.Route) {
				r.Breaker = &routing.Breaker{Failures: 0, Open: time.Second, OpenMax: time.Minute}
			})
		}, routing.CodeParamOutOfRange, "routes.main.fast.classify.breaker.failures"},
		{"provider breaker open_max below open", func(c routing.Config) {
			setProvider(c, "main", func(p *routing.Provider) { p.Breaker.OpenMax = time.Second })
		}, routing.CodeParamOutOfRange, "providers.main.breaker.open_max"},
		{"provider max_inflight zero", func(c routing.Config) {
			setProvider(c, "main", func(p *routing.Provider) { p.MaxInflight = 0 })
			setRoute(c, "main.fast.classify", func(r *routing.Route) { r.MaxInflight = 0 })
		}, routing.CodeParamOutOfRange, "providers.main.max_inflight"},
		{"provider endpoint on an adapter without endpoint", func(c routing.Config) {
			setProvider(c, "main", func(p *routing.Provider) { p.Endpoint = "https://llm.example.test" })
		}, routing.CodeParamUnsupported, "providers.main.endpoint"},
		{"provider extra key the adapter does not know", func(c routing.Config) {
			fakeProvider(c)
			setProvider(c, "fake", func(p *routing.Provider) { p.Extra = map[string]string{"mystery": "x"} })
		}, routing.CodeParamUnsupported, "providers.fake.extra.mystery"},
	})
}

func TestValidate_TemperatureAllowedWithSampling(t *testing.T) {
	cfg := base()
	cfg.Providers["fake"] = routing.Provider{
		Name: "fake", Adapter: "fake", MaxInflight: 4,
		Breaker: routing.Breaker{Failures: 5, Open: time.Second, OpenMax: time.Minute},
		Models: map[string]routing.ModelInfo{
			"fake-fast": {Capabilities: []routing.Capability{routing.CapText, routing.CapVision, routing.CapStructuredOutput, routing.CapEffort, routing.CapSampling}},
		},
	}
	r := route("fake.fast.classify", "fake", "fake-fast")
	r.Params.Temperature = ptr(0.2)
	addRoute(cfg, r)
	require.NoError(t, routing.Validate(cfg, catalog()))
}

// V6: fallback graph.
func TestValidate_FallbackGraph(t *testing.T) {
	runValidateCases(t, []validateCase{
		// EC-123: A -> B -> A.
		// Covers: EC-123
		{"two-route cycle", func(c routing.Config) {
			addRoute(c, route("main.a", "main", "model-fast", "main.b"))
			addRoute(c, route("main.b", "main", "model-fast", "main.a"))
			setRoute(c, "main.fast.classify", func(r *routing.Route) { r.Fallback = []routing.RouteID{"main.a"} })
		}, routing.CodeFallbackCycle, "routes.main.b.fallback[0]"},
		// EC-123: A -> A.
		// Covers: EC-123
		{"self reference", func(c routing.Config) {
			setRoute(c, "main.strong.classify", func(r *routing.Route) { r.Fallback = []routing.RouteID{"main.strong.classify"} })
		}, routing.CodeFallbackCycle, "routes.main.strong.classify.fallback[0]"},
		// EC-123: a reference to a route that does not exist.
		// Covers: EC-123
		{"unknown fallback route", func(c routing.Config) {
			setRoute(c, "main.fast.classify", func(r *routing.Route) { r.Fallback = []routing.RouteID{"main.nowhere"} })
		}, routing.CodeFallbackUnknownRoute, "routes.main.fast.classify.fallback[0]"},
		// EC-123: a chain of four routes for one stage (primary and three fallbacks).
		// Covers: EC-123
		{"chain of four routes", func(c routing.Config) {
			addRoute(c, route("main.b", "main", "model-fast"))
			addRoute(c, route("main.c", "main", "model-fast"))
			addRoute(c, route("main.d", "main", "model-fast"))
			setRoute(c, "main.fast.classify", func(r *routing.Route) {
				r.Fallback = []routing.RouteID{"main.b", "main.c", "main.d"}
			})
		}, routing.CodeFallbackTooLong, "routes.main.fast.classify.fallback"},
		// EC-123: a cycle between routes no stage uses is still an error.
		// Covers: EC-123
		{"cycle between unused routes", func(c routing.Config) {
			addRoute(c, route("main.x", "main", "model-fast", "main.y"))
			addRoute(c, route("main.y", "main", "model-fast", "main.x"))
		}, routing.CodeFallbackCycle, "routes.main.y.fallback[0]"},
		{"cycle that is not reachable from the first route in plan order", func(c routing.Config) {
			// strong.classify -> p -> q -> p: the cycle does not include the start.
			addRoute(c, route("main.p", "main", "model-fast", "main.q"))
			addRoute(c, route("main.q", "main", "model-fast", "main.p"))
			setRoute(c, "main.strong.classify", func(r *routing.Route) { r.Fallback = []routing.RouteID{"main.p"} })
		}, routing.CodeFallbackCycle, "routes.main.q.fallback[0]"},
		{"the same route twice in one list", func(c routing.Config) {
			addRoute(c, route("main.b", "main", "model-fast"))
			setRoute(c, "main.fast.classify", func(r *routing.Route) { r.Fallback = []routing.RouteID{"main.b", "main.b"} })
		}, routing.CodeFallbackCycle, "routes.main.fast.classify.fallback[1]"},
	})
}

func TestValidate_FallbackChainOfThreeIsAllowed(t *testing.T) {
	cfg := base()
	addRoute(cfg, route("main.b", "main", "model-fast"))
	addRoute(cfg, route("main.c", "main", "model-fast"))
	setRoute(cfg, "main.fast.classify", func(r *routing.Route) { r.Fallback = []routing.RouteID{"main.b", "main.c"} })
	require.NoError(t, routing.Validate(cfg, catalog()))
}

// V7: one route is used by stages of one kind only.
func TestValidate_RouteKind(t *testing.T) {
	runValidateCases(t, []validateCase{
		// EC-126: a text route in the chain of an image stage.
		// Covers: EC-126
		{"text route in the fallback chain of an image stage", func(c routing.Config) {
			setRoute(c, "main.fast.image", func(r *routing.Route) { r.Fallback = []routing.RouteID{"main.fast.classify"} })
		}, routing.CodeRouteKindMismatch, "routes.main.fast.image.fallback[0]"},
		{"image route as primary of a text stage", func(c routing.Config) {
			stageTo(c, routing.StageTicketEscalate, "main.fast.image")
		}, routing.CodeRouteKindMismatch, "stages.image_analyze"},
	})
}

func TestValidate_SameKindMayShareRoutes(t *testing.T) {
	cfg := base()
	stageTo(cfg, routing.StageTicketEscalate, "main.fast.classify")
	stageTo(cfg, routing.StageImageAdultCheck, "main.fast.image")
	require.NoError(t, routing.Validate(cfg, catalog()))
}

// V8: stages.
func TestValidate_Stages(t *testing.T) {
	runValidateCases(t, []validateCase{
		// EC-126: ticket_classify is absent.
		// Covers: EC-126
		{"ticket_classify absent", func(c routing.Config) {
			delete(c.Stages, routing.StageTicketClassify)
		}, routing.CodeStageMissing, "stages.ticket_classify"},
		// EC-126: image_analyze is null.
		// Covers: EC-126
		{"image_analyze null", func(c routing.Config) {
			c.Stages[routing.StageImageAnalyze] = nil
		}, routing.CodeStageMissing, "stages.image_analyze"},
		// EC-126: an unknown stage ticket_summary.
		// Covers: EC-126
		{"unknown stage", func(c routing.Config) {
			stageTo(c, "ticket_summary", "main.fast.classify")
		}, routing.CodeStageUnknown, "stages.ticket_summary"},
		{"optional stage absent", func(c routing.Config) {
			delete(c.Stages, routing.StageImageAdultCheck)
		}, routing.CodeStageMissing, "stages.image_adult_check"},
		{"stage refers to a route that does not exist", func(c routing.Config) {
			stageTo(c, routing.StageTicketEscalate, "main.nowhere")
		}, routing.CodeUnknownRoute, "stages.ticket_escalate"},
	})
}

func TestValidate_OptionalStagesMayBeNull(t *testing.T) {
	cfg := base()
	cfg.Stages[routing.StageTicketEscalate] = nil
	cfg.Stages[routing.StageImageEscalate] = nil
	require.NoError(t, routing.Validate(cfg, catalog()))
}

// V9, pure part: names of secret variables and keys pasted into the file.
func TestValidate_Secrets(t *testing.T) {
	fakeWithExtra := func(c routing.Config, extra map[string]string) {
		c.Providers["fake"] = routing.Provider{
			Name: "fake", Adapter: "fake", MaxInflight: 4, Extra: extra,
			Breaker: routing.Breaker{Failures: 5, Open: time.Second, OpenMax: time.Minute},
			Models: map[string]routing.ModelInfo{
				"fake-fast": {Capabilities: []routing.Capability{routing.CapText, routing.CapVision, routing.CapStructuredOutput, routing.CapEffort}},
			},
		}
	}
	runValidateCases(t, []validateCase{
		// EC-124 (b): sk-test-123 in extra.
		// Covers: EC-124
		{"sk- value in extra", func(c routing.Config) {
			fakeWithExtra(c, map[string]string{"fixtures_dir": "sk-test-123"})
		}, routing.CodeSecretInConfig, "providers.fake.extra.fixtures_dir"},
		// EC-124 (d): api_key_env PATH.
		// Covers: EC-124
		{"api_key_env PATH", func(c routing.Config) {
			setProvider(c, "main", func(p *routing.Provider) { p.APIKeyEnv = "PATH" })
		}, routing.CodeSecretEnvInvalid, "providers.main.api_key_env"},
		{"api_key_env lower case", func(c routing.Config) {
			setProvider(c, "main", func(p *routing.Provider) { p.APIKeyEnv = "main_api_key" })
		}, routing.CodeSecretEnvInvalid, "providers.main.api_key_env"},
		{"api_key_env holds a key", func(c routing.Config) {
			setProvider(c, "main", func(p *routing.Provider) { p.APIKeyEnv = "sk-ant-abcdef" })
		}, routing.CodeSecretInConfig, "providers.main.api_key_env"},
		{"api_key_env missing for a reachable provider that needs a key", func(c routing.Config) {
			setProvider(c, "main", func(p *routing.Provider) { p.APIKeyEnv = "" })
		}, routing.CodeSecretEnvInvalid, "providers.main.api_key_env"},
	})
}

func TestValidate_SecretEnvNameFormat(t *testing.T) {
	for _, ok := range []string{"ANTHROPIC_API_KEY", "OPENAI_COMPAT_API_KEY", "A_SECRET", "X1_API_KEY"} {
		require.True(t, routing.ValidSecretEnvName(ok), ok)
	}
	for _, bad := range []string{"", "PATH", "api_key", "_API_KEY", "1_API_KEY", "ANTHROPIC_KEY", "ANTHROPIC_API_KEY ", "anthropic_API_KEY"} {
		require.False(t, routing.ValidSecretEnvName(bad), bad)
	}
}

func TestValidate_UnusedProviderWithoutKeyName(t *testing.T) {
	cfg := base()
	cfg.Providers["spare"] = routing.Provider{
		Name: "spare", Adapter: "anthropic", MaxInflight: 1,
		Breaker: routing.Breaker{Failures: 1, Open: time.Second, OpenMax: time.Second},
		Models:  map[string]routing.ModelInfo{},
	}
	require.NoError(t, routing.Validate(cfg, catalog()))
}

func TestValidate_ReportsEveryProblemSortedWithPaths(t *testing.T) {
	cfg := base()
	cfg.RoutingVersion = "x"
	setRoute(cfg, "main.fast.classify", func(r *routing.Route) { r.Retries = 9; r.Timeout = 0 })
	err := routing.Validate(cfg, catalog())
	es := problems(t, err)
	require.Len(t, es, 3)
	for i := 1; i < len(es); i++ {
		require.LessOrEqual(t, es[i-1].Path, es[i].Path)
	}
	require.Contains(t, err.Error(), "routes.main.fast.classify.retries")
	require.Contains(t, err.Error(), "param_out_of_range")
}

func TestValidate_NilCatalogRejectsAllAdapters(t *testing.T) {
	es := problems(t, routing.Validate(base(), nil))
	require.True(t, es.Contains(routing.CodeUnknownAdapter, "providers.main.adapter"))
}

func TestErrorsIsErrorsAs(t *testing.T) {
	cfg := base()
	cfg.RoutingVersion = "bad"
	err := routing.Validate(cfg, catalog())
	var es routing.Errors
	require.True(t, errors.As(err, &es))
	require.Equal(t, []routing.Code{routing.CodeRoutingVersionInvalid}, es.Codes())
}

func TestValidate_InvalidRouteID(t *testing.T) {
	cfg := base()
	addRoute(cfg, route("Bad Id", "main", "model-fast"))
	es := problems(t, routing.Validate(cfg, catalog()))
	require.True(t, es.Contains(routing.CodeRouteIDInvalid, "routes.Bad Id"))
}

func TestPlan(t *testing.T) {
	cfg := base()
	addRoute(cfg, route("main.b", "main", "model-fast", "main.nested"))
	addRoute(cfg, route("main.c", "main", "model-fast"))
	addRoute(cfg, route("main.nested", "main", "model-fast"))
	setRoute(cfg, "main.fast.classify", func(r *routing.Route) { r.Fallback = []routing.RouteID{"main.b", "main.c"} })

	require.Equal(t, routing.Plan{"main.fast.classify", "main.b", "main.c"}, cfg.Plan(routing.StageTicketClassify),
		"the fallback lists of fallback routes are not expanded")
	require.Equal(t, routing.Plan{"main.strong.classify"}, cfg.Plan(routing.StageTicketEscalate))
	require.Nil(t, cfg.Plan(routing.StageImageAdultCheck), "a switched-off stage has no plan")
	require.Nil(t, cfg.Plan("ticket_summary"))
}

func TestStageConfigured(t *testing.T) {
	cfg := base()
	require.True(t, cfg.StageConfigured(routing.StageTicketClassify))
	require.True(t, cfg.StageConfigured(routing.StageImageEscalate))
	require.False(t, cfg.StageConfigured(routing.StageImageAdultCheck), "null stage")
	require.False(t, cfg.StageConfigured("ticket_summary"), "unknown stage")
	delete(cfg.Stages, routing.StageTicketEscalate)
	require.False(t, cfg.StageConfigured(routing.StageTicketEscalate), "absent stage")
}

func TestKind(t *testing.T) {
	cfg := base()
	addRoute(cfg, route("main.spare", "main", "model-fast"))
	require.Equal(t, routing.KindText, cfg.Kind("main.fast.classify"))
	require.Equal(t, routing.KindText, cfg.Kind("main.strong.classify"))
	require.Equal(t, routing.KindImage, cfg.Kind("main.fast.image"))
	require.Equal(t, routing.KindImage, cfg.Kind("main.strong.image"))
	require.Equal(t, routing.StageKind(""), cfg.Kind("main.spare"), "unused route has no kind")
	setRoute(cfg, "main.fast.image", func(r *routing.Route) { r.Fallback = []routing.RouteID{"main.spare"} })
	require.Equal(t, routing.KindImage, cfg.Kind("main.spare"), "a fallback route takes the kind of its stage")
}

func TestStageKinds(t *testing.T) {
	require.Equal(t, routing.KindText, routing.StageTicketClassify.Kind())
	require.Equal(t, routing.KindText, routing.StageTicketEscalate.Kind())
	require.Equal(t, routing.KindImage, routing.StageImageAnalyze.Kind())
	require.Equal(t, routing.KindImage, routing.StageImageEscalate.Kind())
	require.Equal(t, routing.KindImage, routing.StageImageAdultCheck.Kind())
	require.Len(t, routing.Stages(), 5)
}

// 01 section 5.2: route_fingerprint = sha256(adapter_kind "\n" model "\n" canonical_json(params)).
func TestFingerprint(t *testing.T) {
	r := route("main.fast.image", "main", "model-fast")
	want := sha256.Sum256([]byte("anthropic\nmodel-fast\n{\"effort\":\"low\"}"))
	require.Equal(t, want, routing.Fingerprint(r, "anthropic"))

	t.Run("max_tokens does not take part", func(t *testing.T) {
		r2 := r
		r2.Params.MaxTokens = 999
		require.Equal(t, want, routing.Fingerprint(r2, "anthropic"))
	})
	t.Run("instance name, timeout and fallback do not take part", func(t *testing.T) {
		r2 := r
		r2.Provider, r2.ID, r2.Timeout, r2.Fallback = "other", "other.id", time.Hour, []routing.RouteID{"x"}
		require.Equal(t, want, routing.Fingerprint(r2, "anthropic"))
	})
	t.Run("effort changes it", func(t *testing.T) {
		r2 := r
		r2.Params.Effort = ptr("high")
		require.NotEqual(t, want, routing.Fingerprint(r2, "anthropic"))
	})
	t.Run("model changes it", func(t *testing.T) {
		r2 := r
		r2.Model = "model-strong"
		require.NotEqual(t, want, routing.Fingerprint(r2, "anthropic"))
	})
	t.Run("adapter kind changes it", func(t *testing.T) {
		require.NotEqual(t, want, routing.Fingerprint(r, "fake"))
	})
	t.Run("temperature takes part, keys are sorted", func(t *testing.T) {
		r2 := r
		r2.Params.Temperature = ptr(0.5)
		want2 := sha256.Sum256([]byte("anthropic\nmodel-fast\n{\"effort\":\"low\",\"temperature\":0.5}"))
		require.Equal(t, want2, routing.Fingerprint(r2, "anthropic"))
	})
	t.Run("no parameters", func(t *testing.T) {
		r2 := r
		r2.Params.Effort = nil
		want2 := sha256.Sum256([]byte("anthropic\nmodel-fast\n{}"))
		require.Equal(t, want2, routing.Fingerprint(r2, "anthropic"))
	})
}

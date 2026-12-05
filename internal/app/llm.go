package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/Gwakko/ticket-triage/internal/adapter/llm/anthropic"
	"github.com/Gwakko/ticket-triage/internal/adapter/llm/fake"
	"github.com/Gwakko/ticket-triage/internal/adapter/llm/registry"
	"github.com/Gwakko/ticket-triage/internal/adapter/llm/resilient"
	"github.com/Gwakko/ticket-triage/internal/adapter/random"
	"github.com/Gwakko/ticket-triage/internal/config"
	"github.com/Gwakko/ticket-triage/internal/domain/policy"
	"github.com/Gwakko/ticket-triage/internal/domain/resultmeta"
	"github.com/Gwakko/ticket-triage/internal/usecase/port"
	"github.com/Gwakko/ticket-triage/internal/usecase/routing"
)

// ProviderInit is what a factory receives to create one provider instance.
type ProviderInit struct {
	// Name is the instance name in routing.json ("providers.<name>").
	Name     string
	Provider routing.Provider
	// APIKey is the value of the variable named by Provider.APIKeyEnv; empty for adapter kinds
	// that need no key. It must never be logged or put in an error.
	APIKey string
	// FakeFixturesDir is TT_FAKE_FIXTURES_DIR.
	FakeFixturesDir string
	// FakeFixtures, when not nil, puts the "fake" adapter in fixture mode with this (usually empty)
	// map; the eval harness fills the instance per example (WithFakeFixtures).
	FakeFixtures fake.Script
}

// ProviderClient is a created provider instance. It binds analyzers to routes; the model, the
// parameters and the route id come from the route. A client that can check models against the
// provider's own API also implements port.ModelVerifier (V11).
type ProviderClient interface {
	TextAnalyzer(route routing.Route) port.TextAnalyzer
	ImageAnalyzer(route routing.Route) port.ImageAnalyzer
}

// ProviderFactory creates a provider instance of one adapter kind.
type ProviderFactory func(ProviderInit) (ProviderClient, error)

// adapterKind is one row of the factory table: what the kind can do (for the routing catalog) and
// how to create an instance.
type adapterKind struct {
	Spec routing.AdapterSpec
	New  ProviderFactory
}

// adapterKinds is the table "adapter kind -> constructor" (00 section 5, 03 section 6 "Assembly").
// Adding an adapter kind is one line here; the catalog, V2 and the assembly follow from the table.
func adapterKinds() map[string]adapterKind {
	return map[string]adapterKind{
		fake.Kind:      {fake.Spec(), newFakeProvider},
		anthropic.Kind: {anthropic.Spec(), newAnthropicProvider},
	}
}

// kindCatalog is the routing.AdapterCatalog of a factory table.
type kindCatalog map[string]adapterKind

// Adapter implements routing.AdapterCatalog.
func (k kindCatalog) Adapter(kind string) (routing.AdapterSpec, bool) {
	a, ok := k[kind]
	return a.Spec, ok
}

// Catalog returns the catalog of the adapter kinds registered in this binary: the permitted
// parameters and capabilities of every kind that has a factory (V2: a kind without one is
// unknown_adapter).
func Catalog() routing.AdapterCatalog { return kindCatalog(adapterKinds()) }

// LoadRouting loads and validates cfg.RoutingFile (V1 to V8 and the pure part of V9) against the
// catalog of the registered adapter kinds. config.Load does not do this: the catalog lives here.
func LoadRouting(cfg config.Config) (routing.Config, error) {
	return config.LoadRouting(cfg.RoutingFile, Catalog())
}

// LoadPolicy loads and validates cfg.PolicyFile (rules 1 to 8 of 02 section 6).
func LoadPolicy(cfg config.Config) (policy.Config, error) {
	return config.LoadPolicy(cfg.PolicyFile)
}

// checkPolicy is the startup cross-check of the policy and the routing (V10, 02 section 6 rule 9):
// every route of an active stage plan has thresholds of the right kind. Any error stops the start.
func checkPolicy(rc routing.Config, pc policy.Config) error {
	if err := config.CheckPolicyRouting(rc, pc); err != nil {
		return fmt.Errorf("policy and routing: %w", err)
	}
	return nil
}

// Analyzers is the assembled LLM side: the registry the use cases read and the guards, which the
// metrics of M8.2 read.
type Analyzers struct {
	Registry       *registry.Registry
	ProviderGuards map[string]*resilient.ProviderGuard
	RouteGuards    map[resultmeta.RouteID]*resilient.RouteGuard
	// VerifyFailures counts the model checks (V11) that failed in mode warn.
	VerifyFailures int
}

// LLMOption customizes BuildAnalyzers.
type LLMOption func(*llmOptions)

type llmOptions struct {
	kinds   map[string]adapterKind
	secrets config.SecretLookup
	rand    port.Random
	onVerif func(provider string, route resultmeta.RouteID, reason string)
	// fixtures switches the "fake" instances to fixture mode; onFake receives each of them.
	fixtures bool
	onFake   func(name string, c *fake.Client)
	// sleep replaces the pause between the retries of a call (the eval harness advances a fake clock).
	sleep func(ctx context.Context, d time.Duration) error
}

// WithSecrets replaces the lookup of provider secrets (tests).
func WithSecrets(l config.SecretLookup) LLMOption { return func(o *llmOptions) { o.secrets = l } }

// WithJitter replaces the retry jitter source (tests).
func WithJitter(r port.Random) LLMOption { return func(o *llmOptions) { o.rand = r } }

// WithModelVerifyFailureHook is called once per failed model check, in warn mode and in strict
// mode. M8.2 increments tt_llm_model_verify_failures_total here.
func WithModelVerifyFailureHook(f func(provider string, route resultmeta.RouteID, reason string)) LLMOption {
	return func(o *llmOptions) { o.onVerif = f }
}

// WithFakeFixtures puts every "fake" provider instance in fixture mode with an empty fixture map
// and hands each instance to onClient, so that the caller can load the steps of an example into it
// (fake.Client.SetSteps). The eval harness uses it; ordinary processes keep the rules mode.
func WithFakeFixtures(onClient func(name string, c *fake.Client)) LLMOption {
	return func(o *llmOptions) { o.fixtures, o.onFake = true, onClient }
}

// WithRetryPause replaces the pause between the retries inside a call (03 section 6.2). With a fake
// clock the replacement advances the clock instead of waiting (eval harness, tests).
func WithRetryPause(f func(ctx context.Context, d time.Duration) error) LLMOption {
	return func(o *llmOptions) { o.sleep = f }
}

// withAdapterKinds replaces the factory table (tests).
func withAdapterKinds(k map[string]adapterKind) LLMOption { return func(o *llmOptions) { o.kinds = k } }

const (
	verifyMismatch    = "mismatch"
	verifyUnavailable = "unavailable"
	redacted          = "[redacted]"
)

// BuildAnalyzers assembles the analyzer registry from a validated routing configuration
// (03 section 6, "Assembly"):
//
//  1. every provider of a reachable route (primary or fallback of a stage) needs a registered
//     adapter kind (V2) and, when the kind requires a key, a non-empty environment variable (V9);
//  2. one client per such provider, one resilient.ProviderGuard per client;
//  3. one resilient.RouteGuard per route; the analyzers of the capabilities the catalog lists for
//     the model are wrapped with resilient.WrapText/WrapImage;
//  4. with TT_LLM_VERIFY_MODELS not off, clients that implement port.ModelVerifier confirm the
//     models of reachable routes (V11): warn logs model_verify_failed, strict refuses to start;
//  5. registry.New gets the ready analyzers.
//
// Routes no stage can reach are registered too when their provider exists, but their provider is
// not created for them, and they are not checked by V9 or V11. Problems are returned as
// routing.Errors. Secret values never appear in errors or logs.
func BuildAnalyzers(ctx context.Context, cfg config.Config, rc routing.Config, clock port.Clock, logger *slog.Logger, opts ...LLMOption) (*Analyzers, error) {
	o := llmOptions{kinds: adapterKinds(), secrets: config.EnvSecrets, rand: random.Source{}}
	for _, opt := range opts {
		opt(&o)
	}
	mode := cfg.LLMVerifyModels
	switch mode {
	case "":
		mode = config.VerifyWarn
	case config.VerifyOff, config.VerifyWarn, config.VerifyStrict:
	default:
		return nil, fmt.Errorf("TT_LLM_VERIFY_MODELS=%q is not off, warn or strict", mode)
	}

	reachable := reachableRoutes(rc)
	used := usedProviders(rc, reachable)

	// V2 (adapter kind) and V9 (secrets): collect every problem before failing.
	var problems []routing.Error
	for _, name := range slices.Sorted(maps.Keys(rc.Providers)) {
		if _, ok := o.kinds[rc.Providers[name].Adapter]; !ok {
			problems = append(problems, routing.Error{
				Code: routing.CodeUnknownAdapter, Path: "providers." + name + ".adapter",
				Message: fmt.Sprintf("adapter %q is not registered", rc.Providers[name].Adapter),
			})
		}
	}
	keys := map[string]string{}
	var secretValues []string
	for _, name := range used {
		p := rc.Providers[name]
		kind, ok := o.kinds[p.Adapter]
		if !ok || !kind.Spec.RequiresAPIKey {
			continue
		}
		v, found := o.secrets(p.APIKeyEnv)
		if !found || v == "" {
			problems = append(problems, routing.Error{
				Code: routing.CodeSecretMissing, Path: "providers." + name + ".api_key_env",
				Message: fmt.Sprintf("environment variable %s is not set or is empty", p.APIKeyEnv),
			})
			continue
		}
		keys[name] = v
		secretValues = append(secretValues, v)
	}
	if len(problems) > 0 {
		return nil, routing.NewErrors(problems)
	}
	scrub := func(s string) string {
		for _, v := range secretValues {
			s = strings.ReplaceAll(s, v, redacted)
		}
		return s
	}

	clients := make(map[string]ProviderClient, len(used))
	providerGuards := make(map[string]*resilient.ProviderGuard, len(used))
	for _, name := range used {
		p := rc.Providers[name]
		client, err := o.kinds[p.Adapter].New(ProviderInit{
			Name: name, Provider: p, APIKey: keys[name], FakeFixturesDir: cfg.FakeFixturesDir,
			FakeFixtures: fixtureMap(o.fixtures),
		})
		if err != nil {
			return nil, scrubbed(fmt.Sprintf("provider %q: create %s client: %v", name, p.Adapter, err), scrub, err)
		}
		clients[name] = client
		if fp, ok := client.(fakeProvider); ok && o.onFake != nil {
			o.onFake(name, fp.c)
		}
		providerGuards[name] = resilient.NewProviderGuard(p, clock)
	}

	// V11: confirm the models of reachable routes with the provider's own API.
	var verifyFailures int
	if mode != config.VerifyOff {
		var strict []routing.Error
		for _, id := range reachable {
			route := rc.Routes[id]
			verifier, ok := clients[route.Provider].(port.ModelVerifier)
			if !ok {
				continue
			}
			model := rc.Providers[route.Provider].Models[route.Model]
			err := verifier.VerifyModel(ctx, route.Model, port.ModelExpectation{
				Capabilities: model.Capabilities, MaxTokens: route.Params.MaxTokens,
			})
			if err == nil {
				continue
			}
			reason := verifyUnavailable
			if errors.Is(err, port.ErrModelMismatch) {
				reason = verifyMismatch
			}
			verifyFailures++
			if o.onVerif != nil {
				o.onVerif(route.Provider, id, reason)
			}
			logger.WarnContext(ctx, "model_verify_failed",
				"provider", route.Provider, "route", string(id), "model", route.Model,
				"reason", reason, "error", scrub(err.Error()))
			if mode == config.VerifyStrict {
				strict = append(strict, routing.Error{
					Code: routing.CodeModelVerifyFailed, Path: "routes." + string(id) + ".model",
					Message: fmt.Sprintf("model %q of provider %q failed verification (%s): %s",
						route.Model, route.Provider, reason, scrub(err.Error())),
				})
			}
		}
		if len(strict) > 0 {
			return nil, routing.NewErrors(strict)
		}
	}

	routeGuards := make(map[resultmeta.RouteID]*resilient.RouteGuard, len(rc.Routes))
	wrapOpts := []resilient.Option{resilient.WithRandom(o.rand)}
	if o.sleep != nil {
		wrapOpts = append(wrapOpts, resilient.WithSleep(o.sleep))
	}
	var entries []registry.Entry
	for _, id := range slices.Sorted(maps.Keys(rc.Routes)) {
		route := rc.Routes[id]
		client, ok := clients[route.Provider]
		if !ok {
			continue // a route of a provider no stage can reach
		}
		provider := rc.Providers[route.Provider]
		guard := resilient.NewRouteGuard(route, provider, clock)
		routeGuards[id] = guard
		e := registry.Entry{Route: id}
		model := provider.Models[route.Model]
		if model.Has(routing.CapText) {
			e.Text = resilient.WrapText(client.TextAnalyzer(route), guard, providerGuards[route.Provider], clock, wrapOpts...)
		}
		if model.Has(routing.CapVision) {
			e.Image = resilient.WrapImage(client.ImageAnalyzer(route), guard, providerGuards[route.Provider], clock, wrapOpts...)
		}
		if e.Text == nil && e.Image == nil {
			continue // the model has neither capability: nothing to serve
		}
		entries = append(entries, e)
	}
	reg, err := registry.New(entries)
	if err != nil {
		return nil, fmt.Errorf("build analyzer registry: %w", err)
	}
	logger.InfoContext(ctx, "llm routes assembled",
		"routing_version", rc.RoutingVersion, "providers", len(clients), "routes", len(entries),
		"verify_models", mode, "verify_failures", verifyFailures)
	return &Analyzers{Registry: reg, ProviderGuards: providerGuards, RouteGuards: routeGuards, VerifyFailures: verifyFailures}, nil
}

// fixtureMap is the empty fixture map that selects the fixture mode, or nil.
func fixtureMap(on bool) fake.Script {
	if !on {
		return nil
	}
	return fake.Script{}
}

// reachableRoutes lists, sorted, the routes of every configured stage plan (primary and fallback).
func reachableRoutes(rc routing.Config) []resultmeta.RouteID {
	seen := map[resultmeta.RouteID]bool{}
	for _, stage := range routing.Stages() {
		for _, id := range rc.Plan(stage) {
			if _, ok := rc.Routes[id]; ok {
				seen[id] = true
			}
		}
	}
	return slices.Sorted(maps.Keys(seen))
}

// usedProviders lists, sorted, the providers of the reachable routes.
func usedProviders(rc routing.Config, reachable []resultmeta.RouteID) []string {
	seen := map[string]bool{}
	for _, id := range reachable {
		seen[rc.Routes[id].Provider] = true
	}
	return slices.Sorted(maps.Keys(seen))
}

// scrubbedError carries a message with secret values removed; the original is kept for errors.Is
// and errors.As only and is not part of the text.
type scrubbedError struct {
	msg string
	err error
}

func (e *scrubbedError) Error() string { return e.msg }
func (e *scrubbedError) Unwrap() error { return e.err }

func scrubbed(msg string, scrub func(string) string, cause error) error {
	return &scrubbedError{msg: scrub(msg), err: cause}
}

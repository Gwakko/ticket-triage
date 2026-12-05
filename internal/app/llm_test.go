package app

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/Gwakko/ticket-triage/internal/adapter/llm/anthropic"
	"github.com/Gwakko/ticket-triage/internal/adapter/llm/fake"
	"github.com/Gwakko/ticket-triage/internal/config"
	"github.com/Gwakko/ticket-triage/internal/domain/attachment"
	"github.com/Gwakko/ticket-triage/internal/domain/policy"
	"github.com/Gwakko/ticket-triage/internal/domain/resultmeta"
	"github.com/Gwakko/ticket-triage/internal/prompts"
	"github.com/Gwakko/ticket-triage/internal/testkit"
	"github.com/Gwakko/ticket-triage/internal/usecase/port"
	"github.com/Gwakko/ticket-triage/internal/usecase/routing"
)

const (
	secretValue = "k9Zq-TOPSECRET-value-7731"
	keyedKind   = "keyed"
	keyedEnv    = "KEYED_API_KEY"
)

// zeroRandom makes the retry pause zero so that tests do not wait.
type zeroRandom struct{}

func (zeroRandom) Float64() float64 { return 0 }

func testClock() *testkit.FakeClock {
	return testkit.NewFakeClock(time.Date(2100, 1, 1, 9, 0, 0, 0, time.UTC))
}

// loadRouting loads and validates a shipped routing file with the app catalog.
func loadRouting(t *testing.T, name string) routing.Config {
	t.Helper()
	rc, err := LoadRouting(config.Config{RoutingFile: filepath.Join("..", "..", "config", name)})
	require.NoError(t, err)
	return rc
}

// loadPolicy loads and validates the shipped policy with the app loader.
func loadPolicy(t *testing.T) policy.Config {
	t.Helper()
	pc, err := LoadPolicy(config.Config{PolicyFile: filepath.Join("..", "..", "config", "policy.json")})
	require.NoError(t, err)
	return pc
}

// logCapture is a slog handler that keeps every record and flattens message and attributes.
type logCapture struct {
	mu      sync.Mutex
	records []string
	msgs    []string
}

func (h *logCapture) Enabled(context.Context, slog.Level) bool { return true }
func (h *logCapture) WithAttrs([]slog.Attr) slog.Handler       { return h }
func (h *logCapture) WithGroup(string) slog.Handler            { return h }
func (h *logCapture) Handle(_ context.Context, r slog.Record) error {
	var b strings.Builder
	b.WriteString(r.Message)
	r.Attrs(func(a slog.Attr) bool {
		fmt.Fprintf(&b, " %s=%v", a.Key, a.Value.Any())
		return true
	})
	h.mu.Lock()
	defer h.mu.Unlock()
	h.records = append(h.records, b.String())
	h.msgs = append(h.msgs, r.Message)
	return nil
}

func (h *logCapture) all() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return strings.Join(h.records, "\n")
}

func (h *logCapture) count(msg string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	n := 0
	for _, m := range h.msgs {
		if m == msg {
			n++
		}
	}
	return n
}

func newCapture() (*logCapture, *slog.Logger) {
	h := &logCapture{}
	return h, slog.New(h)
}

func build(t *testing.T, cfg config.Config, rc routing.Config, opts ...LLMOption) (*Analyzers, *logCapture, error) {
	t.Helper()
	h, logger := newCapture()
	opts = append([]LLMOption{WithJitter(zeroRandom{})}, opts...)
	a, err := BuildAnalyzers(context.Background(), cfg, rc, testClock(), logger, opts...)
	return a, h, err
}

func classifyRequest() port.TextRequest {
	p := prompts.Classify()
	return port.TextRequest{
		PromptVersion: p.Version, SystemPrompt: p.System, SchemaName: p.SchemaName, Schema: p.Schema,
		UserText: "My parcel has not arrived.",
		Trace:    port.CallTrace{TicketID: uuid.New(), Stage: string(routing.StageTicketClassify), Tier: resultmeta.TierFast, Attempt: 1},
	}
}

func imageRequest() port.ImageRequest {
	p := prompts.Image()
	return port.ImageRequest{
		TextRequest: port.TextRequest{
			PromptVersion: p.Version, SystemPrompt: p.System, SchemaName: p.SchemaName, Schema: p.Schema,
			UserText: "Describe the image.",
			Trace:    port.CallTrace{TicketID: uuid.New(), Stage: string(routing.StageImageAnalyze), Tier: resultmeta.TierFast, Attempt: 1},
		},
		Image: port.ImageInput{MediaType: attachment.MediaType("image/png"), Bytes: []byte{1, 2, 3}, Width: 2, Height: 3},
	}
}

// Assembly on the shipped fake config: every route of every stage plan resolves to a working
// analyzer of the right capability, and the registry knows nothing else.
func TestBuildAnalyzers_ShippedFakeConfigs(t *testing.T) {
	for _, file := range []string{"routing.fake.json", "routing.fake-fallback.json"} {
		t.Run(file, func(t *testing.T) {
			rc := loadRouting(t, file)
			a, logs, err := build(t, config.Config{}, rc)
			require.NoError(t, err)
			require.Equal(t, 1, logs.count("llm routes assembled"))

			for _, stage := range routing.Stages() {
				for _, id := range rc.Plan(stage) {
					switch stage.Kind() {
					case routing.KindText:
						an, err := a.Registry.Text(id)
						require.NoError(t, err, "stage %s route %s", stage, id)
						if rc.Providers[rc.Routes[id].Provider].Extra["fail_all"] == "" {
							resp, err := an.AnalyzeText(context.Background(), classifyRequest())
							require.NoError(t, err)
							require.Equal(t, rc.Routes[id].Provider, resp.Provider)
						}
					case routing.KindImage:
						an, err := a.Registry.Image(id)
						require.NoError(t, err, "stage %s route %s", stage, id)
						if rc.Providers[rc.Routes[id].Provider].Extra["fail_all"] == "" {
							_, err := an.AnalyzeImage(context.Background(), imageRequest())
							require.NoError(t, err)
						}
					}
				}
			}
			_, err = a.Registry.Text("no.such.route")
			require.ErrorIs(t, err, port.ErrRouteNotFound)
			require.Len(t, a.ProviderGuards, len(rc.Providers))
			require.Len(t, a.RouteGuards, len(rc.Routes))
		})
	}
}

// The provider guard is created once per provider instance and shared by its routes (03 section
// 6.3): failures on one route of fake_down open the breaker for its other route, while the
// provider fake_alt, which has its own guard, keeps working.
func TestBuildAnalyzers_ProviderGuardIsSharedByTheRoutesOfAProvider(t *testing.T) {
	rc := loadRouting(t, "routing.fake-fallback.json")
	a, _, err := build(t, config.Config{}, rc)
	require.NoError(t, err)

	classify, err := a.Registry.Text("fake_down.fast.classify")
	require.NoError(t, err)
	var le *port.LLMError
	for range 3 { // 3 attempts per call, breaker opens at 5 consecutive failures
		_, err = classify.AnalyzeText(context.Background(), classifyRequest())
		require.Error(t, err)
	}
	require.NotErrorAs(t, err, &le, "the last call was refused by the open breaker, not by the provider")

	image, err := a.Registry.Image("fake_down.fast.image")
	require.NoError(t, err)
	_, err = image.AnalyzeImage(context.Background(), imageRequest())
	var open port.ErrCircuitOpen
	require.ErrorAs(t, err, &open)
	require.Equal(t, port.ScopeProvider, open.Scope)

	alt, err := a.Registry.Text("fake_alt.fast.classify")
	require.NoError(t, err)
	_, err = alt.AnalyzeText(context.Background(), classifyRequest())
	require.NoError(t, err)
}

// A model without vision gets no image analyzer; text only models get no image analyzer either.
func TestBuildAnalyzers_CapabilityDecidesWhichAnalyzersExist(t *testing.T) {
	rc := loadRouting(t, "routing.fake.json")
	p := rc.Providers["fake"]
	p.Models = map[string]routing.ModelInfo{
		"fake-fast":   {Capabilities: []routing.Capability{routing.CapText, routing.CapStructuredOutput, routing.CapEffort}},
		"fake-strong": rc.Providers["fake"].Models["fake-strong"],
	}
	rc.Providers = map[string]routing.Provider{"fake": p}
	a, _, err := build(t, config.Config{}, rc)
	require.NoError(t, err)
	_, err = a.Registry.Text("fake.fast.classify")
	require.NoError(t, err)
	_, err = a.Registry.Image("fake.fast.classify")
	require.ErrorIs(t, err, port.ErrCapabilityUnsupported)
	_, err = a.Registry.Image("fake.strong.image")
	require.NoError(t, err)
}

// Covers: EC-121
// A provider whose adapter has no factory in the table is rejected at start with unknown_adapter at
// providers.<name>.adapter (the unknown_provider half of the row is checked in the routing tests).
func TestLoadRouting_UnknownAdapterIsRejected(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "config", "routing.fake.json"))
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "routing.json")
	require.NoError(t, os.WriteFile(path, bytes.ReplaceAll(data, []byte(`"adapter": "fake"`), []byte(`"adapter": "openaicompat"`)), 0o600))

	_, err = LoadRouting(config.Config{RoutingFile: path})
	var errs routing.Errors
	require.ErrorAs(t, err, &errs)
	require.True(t, errs.Contains(routing.CodeUnknownAdapter, "providers.fake.adapter"), "%v", err)
}

// The default catalog is the table: fake.Spec() including deny_vision and anthropic.Spec().
func TestCatalog_ComesFromTheFactoryTable(t *testing.T) {
	spec, ok := Catalog().Adapter(fake.Kind)
	require.True(t, ok)
	require.Equal(t, fake.Spec(), spec)
	require.Contains(t, spec.ExtraKeys, fake.ExtraDenyVision)
	aspec, ok := Catalog().Adapter(anthropic.Kind)
	require.True(t, ok)
	require.Equal(t, anthropic.Spec(), aspec)

	// deny_vision is a legal extra key of the fake provider in a routing file.
	rc := loadRouting(t, "routing.fake.json")
	p := rc.Providers["fake"]
	p.Extra = map[string]string{fake.ExtraDenyVision: "true"}
	rc.Providers["fake"] = p
	require.NoError(t, routing.Validate(rc, Catalog()))
}

// keyedKinds is the default table plus one more kind that needs an API key. Adding it is one line;
// its factory records what it received.
func keyedKinds(received *[]ProviderInit, verifier func(fakeProvider) ProviderClient) map[string]adapterKind {
	spec := fake.Spec()
	spec.RequiresAPIKey = true
	kinds := adapterKinds()
	kinds[keyedKind] = adapterKind{spec, func(in ProviderInit) (ProviderClient, error) {
		if received != nil {
			*received = append(*received, in)
		}
		p, err := newFakeProvider(in)
		if err != nil {
			return nil, err
		}
		if verifier != nil {
			return verifier(p.(fakeProvider)), nil
		}
		return p, nil
	}}
	return kinds
}

// withKeyedProvider adds a provider of the keyed kind with one fast classify route; when used is
// true the ticket_classify stage points at it, otherwise no stage reaches it.
func withKeyedProvider(rc routing.Config, used bool) routing.Config {
	base := rc.Providers["fake"]
	p := base
	p.Adapter, p.APIKeyEnv = keyedKind, keyedEnv
	providers := map[string]routing.Provider{"fake": base, "spare": p}
	routes := map[routing.RouteID]routing.Route{}
	for id, r := range rc.Routes {
		routes[id] = r
	}
	r := rc.Routes["fake.fast.classify"]
	r.ID, r.Provider = "spare.fast.classify", "spare"
	routes[r.ID] = r
	stages := map[routing.Stage]*routing.RouteID{}
	for s, id := range rc.Stages {
		stages[s] = id
	}
	if used {
		stages[routing.StageTicketClassify] = &r.ID
	}
	rc.Providers, rc.Routes, rc.Stages = providers, routes, stages
	return rc
}

func secrets(env map[string]string) config.SecretLookup {
	return func(name string) (string, bool) { v, ok := env[name]; return v, ok }
}

// Covers: EC-124
// (c) the key variable of a used provider is not set: secret_missing at providers.<name>.api_key_env;
// an empty value counts as not set.
func TestBuildAnalyzers_MissingSecretOfAUsedProvider(t *testing.T) {
	rc := withKeyedProvider(loadRouting(t, "routing.fake.json"), true)
	for name, env := range map[string]map[string]string{"unset": {}, "empty": {keyedEnv: ""}} {
		t.Run(name, func(t *testing.T) {
			a, logs, err := build(t, config.Config{}, rc, withAdapterKinds(keyedKinds(nil, nil)), WithSecrets(secrets(env)))
			require.Nil(t, a)
			var errs routing.Errors
			require.ErrorAs(t, err, &errs)
			require.True(t, errs.Contains(routing.CodeSecretMissing, "providers.spare.api_key_env"), "%v", err)
			require.Contains(t, err.Error(), keyedEnv, "the variable name is reported")
			require.NotContains(t, logs.all(), secretValue)
		})
	}
}

// Covers: EC-124
// (d) the same missing variable on a provider no reachable route uses: the start succeeds, no
// client is created for it, its route is not registered, and the other secrets are not asked for.
func TestBuildAnalyzers_MissingSecretOfAnUnusedProviderIsIgnored(t *testing.T) {
	rc := withKeyedProvider(loadRouting(t, "routing.fake.json"), false)
	var received []ProviderInit
	asked := map[string]bool{}
	lookup := func(name string) (string, bool) { asked[name] = true; return "", false }
	a, _, err := build(t, config.Config{}, rc, withAdapterKinds(keyedKinds(&received, nil)), WithSecrets(lookup))
	require.NoError(t, err)
	require.Empty(t, received, "no client for a provider no stage reaches")
	require.Empty(t, asked)
	_, err = a.Registry.Text("spare.fast.classify")
	require.ErrorIs(t, err, port.ErrRouteNotFound)
}

// The key reaches the factory (and only the factory); a kind without a key requirement gets none.
func TestBuildAnalyzers_KeyIsGivenToTheFactoryOnly(t *testing.T) {
	rc := withKeyedProvider(loadRouting(t, "routing.fake.json"), true)
	var received []ProviderInit
	a, logs, err := build(t, config.Config{}, rc, withAdapterKinds(keyedKinds(&received, nil)),
		WithSecrets(secrets(map[string]string{keyedEnv: secretValue})))
	require.NoError(t, err)
	require.NotNil(t, a)
	byName := map[string]ProviderInit{}
	for _, in := range received {
		byName[in.Name] = in
	}
	require.Equal(t, secretValue, byName["spare"].APIKey)
	require.Empty(t, byName["fake"].APIKey)
	require.NotContains(t, logs.all(), secretValue)
}

// leakyClient wraps the fake client; its verifier and nothing else echoes the API key in its error.
type leakyClient struct {
	fakeProvider
	err error
}

func (c leakyClient) VerifyModel(context.Context, string, port.ModelExpectation) error { return c.err }

// Secret values never reach errors or logs, even when an adapter puts the key into its own error
// text (a factory failure, a failed model check in warn and in strict mode).
func TestBuildAnalyzers_SecretValueNeverReachesErrorsOrLogs(t *testing.T) {
	base := withKeyedProvider(loadRouting(t, "routing.fake.json"), true)
	env := WithSecrets(secrets(map[string]string{keyedEnv: secretValue}))
	leak := fmt.Errorf("models api: GET /v1/models: 401 for key %s: %w", secretValue, port.ErrModelMismatch)

	t.Run("factory error", func(t *testing.T) {
		kinds := adapterKinds()
		spec := fake.Spec()
		spec.RequiresAPIKey = true
		kinds[keyedKind] = adapterKind{spec, func(in ProviderInit) (ProviderClient, error) {
			return nil, fmt.Errorf("dial failed using key %s", in.APIKey)
		}}
		_, logs, err := build(t, config.Config{}, base, withAdapterKinds(kinds), env)
		require.Error(t, err)
		require.NotContains(t, err.Error(), secretValue)
		require.Contains(t, err.Error(), "provider \"spare\"")
		require.NotContains(t, logs.all(), secretValue)
	})

	leaky := func(p fakeProvider) ProviderClient { return leakyClient{fakeProvider: p, err: leak} }
	for _, mode := range []string{config.VerifyWarn, config.VerifyStrict} {
		t.Run("verify "+mode, func(t *testing.T) {
			_, logs, err := build(t, config.Config{LLMVerifyModels: mode}, base,
				withAdapterKinds(keyedKinds(nil, leaky)), env)
			require.Equal(t, 1, logs.count("model_verify_failed"))
			require.NotContains(t, logs.all(), secretValue)
			require.Contains(t, logs.all(), redacted)
			if mode == config.VerifyStrict {
				require.Error(t, err)
				require.NotContains(t, err.Error(), secretValue)
			} else {
				require.NoError(t, err)
			}
		})
	}

	t.Run("success", func(t *testing.T) {
		_, logs, err := build(t, config.Config{}, base, withAdapterKinds(keyedKinds(nil, nil)), env)
		require.NoError(t, err)
		require.NotContains(t, logs.all(), secretValue)
	})
}

// listedClient makes a fake client answer model checks from a listing and counts how often it is asked.
func listedKinds(listing map[string]fake.ModelListing, unavailable error, asked *int) map[string]adapterKind {
	spec := fake.Spec()
	kinds := adapterKinds()
	kinds[fake.Kind] = adapterKind{spec, func(in ProviderInit) (ProviderClient, error) {
		p, err := newFakeProvider(in)
		if err != nil {
			return nil, err
		}
		fp := p.(fakeProvider)
		switch {
		case unavailable != nil:
			fp.c.SetModelsUnavailable(unavailable)
		case listing != nil:
			fp.c.SetModelListing(listing)
		}
		return countingVerifier{fakeProvider: fp, asked: asked}, nil
	}}
	return kinds
}

type countingVerifier struct {
	fakeProvider
	asked *int
}

func (c countingVerifier) VerifyModel(ctx context.Context, model string, want port.ModelExpectation) error {
	*c.asked++
	return c.fakeProvider.VerifyModel(ctx, model, want)
}

// Covers: EC-128
// The Models API (here the fake ModelVerifier) says the model of the image route has no vision.
// warn: the start continues, model_verify_failed is logged and the failure counter moves;
// strict: the start is refused with model_verify_failed at routes.<id>.model. Then the API is
// unavailable: warn starts, strict refuses.
func TestBuildAnalyzers_ModelVerification(t *testing.T) {
	all := []routing.Capability{routing.CapText, routing.CapVision, routing.CapStructuredOutput, routing.CapEffort, routing.CapSampling}
	noVision := map[string]fake.ModelListing{
		"fake-fast":   {Capabilities: []routing.Capability{routing.CapText, routing.CapStructuredOutput, routing.CapEffort, routing.CapSampling}},
		"fake-strong": {Capabilities: all},
	}
	rc := loadRouting(t, "routing.fake.json")

	type result struct {
		a      *Analyzers
		logs   *logCapture
		err    error
		asked  int
		failed []resultmeta.RouteID
	}
	run := func(mode string, listing map[string]fake.ModelListing, down error) result {
		var asked int
		var failed []resultmeta.RouteID
		hook := WithModelVerifyFailureHook(func(_ string, id resultmeta.RouteID, _ string) { failed = append(failed, id) })
		a, logs, err := build(t, config.Config{LLMVerifyModels: mode}, rc, withAdapterKinds(listedKinds(listing, down, &asked)), hook)
		return result{a, logs, err, asked, failed}
	}

	t.Run("warn mismatch", func(t *testing.T) {
		r := run(config.VerifyWarn, noVision, nil)
		require.NoError(t, r.err)
		require.Equal(t, 2, r.logs.count("model_verify_failed"), "one per reachable route on the model: classify and image")
		require.Contains(t, r.logs.all(), "reason=mismatch")
		require.Equal(t, 2, r.a.VerifyFailures)
		require.ElementsMatch(t, []resultmeta.RouteID{"fake.fast.image", "fake.fast.classify"}, r.failed)
	})
	t.Run("strict mismatch", func(t *testing.T) {
		r := run(config.VerifyStrict, noVision, nil)
		require.Nil(t, r.a)
		var errs routing.Errors
		require.ErrorAs(t, r.err, &errs)
		require.True(t, errs.Contains(routing.CodeModelVerifyFailed, "routes.fake.fast.image.model"), "%v", r.err)
	})
	t.Run("warn unavailable", func(t *testing.T) {
		r := run(config.VerifyWarn, nil, fake.ErrModelsDown)
		require.NoError(t, r.err)
		require.Equal(t, 4, r.logs.count("model_verify_failed"), "every reachable route")
		require.Contains(t, r.logs.all(), "reason=unavailable")
		require.Equal(t, 4, r.a.VerifyFailures)
		require.Len(t, r.failed, 4)
	})
	t.Run("strict unavailable", func(t *testing.T) {
		r := run(config.VerifyStrict, nil, fake.ErrModelsDown)
		require.Nil(t, r.a)
		var errs routing.Errors
		require.ErrorAs(t, r.err, &errs)
		require.Equal(t, []routing.Code{routing.CodeModelVerifyFailed}, errs.Codes())
	})
	t.Run("matching listing passes in strict", func(t *testing.T) {
		ok := map[string]fake.ModelListing{"fake-fast": {Capabilities: all, MaxTokens: 4096}, "fake-strong": {Capabilities: all, MaxTokens: 4096}}
		r := run(config.VerifyStrict, ok, nil)
		require.NoError(t, r.err)
		require.Zero(t, r.a.VerifyFailures)
		require.Equal(t, 4, r.asked)
	})
	t.Run("max_tokens above the model limit", func(t *testing.T) {
		low := map[string]fake.ModelListing{"fake-fast": {Capabilities: all, MaxTokens: 1000}, "fake-strong": {Capabilities: all}}
		r := run(config.VerifyStrict, low, nil)
		require.Error(t, r.err)
		require.Len(t, r.failed, 2)
	})
	t.Run("off does not ask", func(t *testing.T) {
		r := run(config.VerifyOff, noVision, nil)
		require.NoError(t, r.err)
		require.Zero(t, r.asked)
		require.Zero(t, r.a.VerifyFailures)
		require.Zero(t, r.logs.count("model_verify_failed"))
	})
	t.Run("unused routes are not verified", func(t *testing.T) {
		rc2 := withKeyedProvider(loadRouting(t, "routing.fake.json"), false)
		var asked int
		kinds := listedKinds(nil, nil, &asked)
		kinds[keyedKind] = keyedKinds(nil, nil)[keyedKind]
		_, _, err := build(t, config.Config{LLMVerifyModels: config.VerifyStrict}, rc2,
			withAdapterKinds(kinds), WithSecrets(secrets(nil)))
		require.NoError(t, err)
		require.Equal(t, 4, asked)
	})
}

func TestBuildAnalyzers_RejectsUnknownVerifyMode(t *testing.T) {
	_, _, err := build(t, config.Config{LLMVerifyModels: "sometimes"}, loadRouting(t, "routing.fake.json"))
	require.ErrorContains(t, err, "TT_LLM_VERIFY_MODELS")
}

// A routing configuration built by hand with a kind that has no factory is refused too (V2 is also
// checked at assembly, not only by the loader).
func TestBuildAnalyzers_UnknownAdapterAtAssembly(t *testing.T) {
	rc := loadRouting(t, "routing.fake.json")
	p := rc.Providers["fake"]
	p.Adapter = "nope"
	rc.Providers = map[string]routing.Provider{"fake": p}
	_, _, err := build(t, config.Config{}, rc)
	var errs routing.Errors
	require.ErrorAs(t, err, &errs)
	require.True(t, errs.Contains(routing.CodeUnknownAdapter, "providers.fake.adapter"))
}

func TestWorkerAnalyzers_RegistryIsBuiltByBuildWorkerAndFailsStartOnMissingSecret(t *testing.T) {
	rc := withKeyedProvider(loadRouting(t, "routing.fake.json"), true)
	pc := loadPolicy(t)
	pc.Routes["spare.fast.classify"] = pc.Routes["fake.fast.classify"]
	_, err := BuildWorker(context.Background(), config.Config{DBURL: "postgres://tt@localhost/tt", Publisher: config.PublisherLog}, rc, pc,
		WithLLMOptions(withAdapterKinds(keyedKinds(nil, nil)), WithSecrets(secrets(nil))))
	var errs routing.Errors
	require.True(t, errors.As(err, &errs), "%v", err)
	require.True(t, errs.Contains(routing.CodeSecretMissing, "providers.spare.api_key_env"))
}

func TestBuildAnalyzers_WithFakeFixturesHandsEveryFakeClientToTheCaller(t *testing.T) {
	rc := loadRouting(t, "routing.fake-fallback.json")
	seen := map[string]*fake.Client{}
	a, _, err := build(t, config.Config{}, rc, WithFakeFixtures(func(name string, c *fake.Client) { seen[name] = c }))
	require.NoError(t, err)
	require.Contains(t, seen, "fake_alt")
	require.Contains(t, seen, "fake_down")

	// Fixture mode: no steps registered, so the request has no answer; with steps it is answered.
	req := classifyRequest()
	an, err := a.Registry.Text("fake_alt.fast.classify")
	require.NoError(t, err)
	_, err = an.AnalyzeText(context.Background(), req)
	var nr *fake.NoResponseError
	require.ErrorAs(t, err, &nr)

	require.NoError(t, seen["fake_alt"].SetSteps(fake.TextKey(req), []fake.Step{{Body: []byte(`{"x":1}`)}}))
	resp, err := an.AnalyzeText(context.Background(), req)
	require.NoError(t, err)
	require.JSONEq(t, `{"x":1}`, string(resp.Body))
}

func TestBuildAnalyzers_WithRetryPauseReplacesTheSleepBetweenRetries(t *testing.T) {
	rc := loadRouting(t, "routing.fake-fallback.json")
	var pauses int
	a, _, err := build(t, config.Config{}, rc, WithRetryPause(func(context.Context, time.Duration) error {
		pauses++
		return nil
	}))
	require.NoError(t, err)
	an, err := a.Registry.Text("fake_down.fast.classify")
	require.NoError(t, err)
	_, err = an.AnalyzeText(context.Background(), classifyRequest())
	require.Error(t, err, "the provider fails every call")
	require.Positive(t, pauses, "the retries paused through the replacement")
}

package app

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Gwakko/ticket-triage/internal/config"
	"github.com/Gwakko/ticket-triage/internal/domain/resultmeta"
	"github.com/Gwakko/ticket-triage/internal/usecase/routing"
)

const anthropicEnv = "ANTHROPIC_API_KEY"

// dummyKey is a placeholder; nothing in these tests reaches the network.
const dummyKey = "dummy-key-for-assembly-tests"

func lookupDummy(name string) (string, bool) {
	if name == anthropicEnv {
		return dummyKey, true
	}
	return "", false
}

// Covers: EC-125
// temperature on a route of an Anthropic provider is rejected with param_unsupported and the JSON
// path of the field: the shipped catalog (anthropic.Spec) has no temperature parameter.
func TestLoadRouting_TemperatureOnAnthropicRouteIsRejected(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "config", "routing.json"))
	require.NoError(t, err)
	patched := bytes.Replace(data, []byte(`"params": {"effort": "low", "max_tokens": 4096}`),
		[]byte(`"params": {"effort": "low", "max_tokens": 4096, "temperature": 0.2}`), 1)
	require.NotEqual(t, data, patched, "the fixture edit did not apply: routing.json changed shape")
	path := filepath.Join(t.TempDir(), "routing.json")
	require.NoError(t, os.WriteFile(path, patched, 0o600))

	_, err = LoadRouting(config.Config{RoutingFile: path})

	var errs routing.Errors
	require.ErrorAs(t, err, &errs)
	require.True(t, errs.Contains(routing.CodeParamUnsupported, "routes.anthropic.haiku.classify.params.temperature"), "%v", err)
}

// The shipped routing.json loads against the app catalog (anthropic is registered) and every route
// of every stage resolves to an analyzer; verification is off and no network is used.
func TestBuildAnalyzers_ShippedAnthropicRouting(t *testing.T) {
	rc := loadRouting(t, "routing.json")

	a, _, err := build(t, config.Config{LLMVerifyModels: config.VerifyOff}, rc, WithSecrets(lookupDummy))

	require.NoError(t, err)
	for _, id := range []string{"anthropic.haiku.classify", "anthropic.opus.escalate"} {
		_, err := a.Registry.Text(resultmeta.RouteID(id))
		require.NoError(t, err, id)
	}
	for _, id := range []string{"anthropic.haiku.image", "anthropic.opus.image"} {
		_, err := a.Registry.Image(resultmeta.RouteID(id))
		require.NoError(t, err, id)
	}
	// The unused sonnet route of a reachable provider is registered as well.
	_, err = a.Registry.Text(resultmeta.RouteID("anthropic.sonnet.escalate"))
	require.NoError(t, err)
}

// V9: without the key variable the Anthropic provider is refused at start with secret_missing.
func TestBuildAnalyzers_AnthropicWithoutKeyIsRefused(t *testing.T) {
	rc := loadRouting(t, "routing.json")

	_, _, err := build(t, config.Config{LLMVerifyModels: config.VerifyOff}, rc,
		WithSecrets(func(string) (string, bool) { return "", false }))

	var errs routing.Errors
	require.ErrorAs(t, err, &errs)
	require.True(t, errs.Contains(routing.CodeSecretMissing, "providers.anthropic.api_key_env"), "%v", err)
}

// BuildWorker and BuildAPI assemble with config/routing.json when the key variable is set (a dummy
// value, no network: V11 is off, the pool connects lazily).
func TestBuildWorkerAndAPI_WithAnthropicRouting(t *testing.T) {
	t.Setenv(anthropicEnv, dummyKey)
	rc := loadRouting(t, "routing.json")
	cfg := config.Config{
		DBURL:           "postgres://tt@localhost:1/tt",
		BlobDir:         t.TempDir(),
		Publisher:       config.PublisherLog,
		LLMVerifyModels: config.VerifyOff,
		// The default job handler needs the ticket token budget (config.Load always sets it).
		TokenBudgetPerTicket: 100000,
	}

	w, err := BuildWorker(context.Background(), cfg, rc, loadPolicy(t))
	require.NoError(t, err)
	require.NotNil(t, w.Analyzers())
	_, err = w.Analyzers().Registry.Text(resultmeta.RouteID("anthropic.haiku.classify"))
	require.NoError(t, err)
	w.pool.Close()

	api, err := BuildAPI(cfg, rc, loadPolicy(t))
	require.NoError(t, err)
	require.NotNil(t, api)
	api.pool.Close()
}

// modelsServer is an httptest Models API: haiku lacks image input, the other models are complete.
func modelsServer(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := strings.TrimPrefix(r.URL.Path, "/v1/models/")
		image := !strings.Contains(id, "haiku")
		sup := func(b bool) string { return fmt.Sprintf(`{"supported":%t}`, b) }
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"id":%q,"type":"model","display_name":"m","created_at":"2026-01-01T00:00:00Z","lifecycle":"active",`+
			`"max_input_tokens":1000000,"max_tokens":128000,"capabilities":{"batch":%s,"citations":%s,"code_execution":%s,`+
			`"context_management":{"supported":false},"effort":{"supported":true,"low":%s,"medium":%s,"high":%s,"xhigh":%s,"max":%s},`+
			`"image_input":%s,"pdf_input":%s,"server_tools":{"supported":false},"structured_outputs":%s,"thinking":{"supported":true}}}`,
			id, sup(true), sup(true), sup(false), sup(true), sup(true), sup(true), sup(true), sup(true), sup(image), sup(true), sup(true))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func routingWithEndpoint(t *testing.T, endpoint string) routing.Config {
	t.Helper()
	rc := loadRouting(t, "routing.json")
	p := rc.Providers["anthropic"]
	p.Endpoint = endpoint
	rc.Providers["anthropic"] = p
	return rc
}

// Covers: EC-128
// The real Anthropic client verifies the catalog against an httptest Models API: the image-input
// capability of haiku is missing there, so warn starts and logs model_verify_failed, strict refuses
// to start (the routes of that model are the classify and the image route); an unavailable API
// follows the same modes; off makes no request.
func TestBuildAnalyzers_AnthropicModelVerification(t *testing.T) {
	srv := modelsServer(t)
	rc := routingWithEndpoint(t, srv.URL)

	t.Run("warn mismatch starts and logs", func(t *testing.T) {
		a, logs, err := build(t, config.Config{LLMVerifyModels: config.VerifyWarn}, rc, WithSecrets(lookupDummy))
		require.NoError(t, err)
		require.NotNil(t, a)
		require.Equal(t, 2, logs.count("model_verify_failed"), "haiku serves a classify and an image route")
		require.NotContains(t, logs.all(), dummyKey)
	})
	t.Run("strict mismatch is refused", func(t *testing.T) {
		_, _, err := build(t, config.Config{LLMVerifyModels: config.VerifyStrict}, rc, WithSecrets(lookupDummy))
		var errs routing.Errors
		require.ErrorAs(t, err, &errs)
		require.True(t, errs.Contains(routing.CodeModelVerifyFailed, "routes.anthropic.haiku.image.model"), "%v", err)
		require.NotContains(t, err.Error(), dummyKey)
	})
	t.Run("off asks nobody", func(t *testing.T) {
		down := httptest.NewServer(http.NotFoundHandler())
		url := down.URL
		down.Close()
		_, logs, err := build(t, config.Config{LLMVerifyModels: config.VerifyOff}, routingWithEndpoint(t, url), WithSecrets(lookupDummy))
		require.NoError(t, err)
		require.Zero(t, logs.count("model_verify_failed"))
	})
	t.Run("unavailable API: warn starts, strict refuses", func(t *testing.T) {
		down := httptest.NewServer(http.NotFoundHandler())
		url := down.URL
		down.Close()
		dead := routingWithEndpoint(t, url)

		_, logs, err := build(t, config.Config{LLMVerifyModels: config.VerifyWarn}, dead, WithSecrets(lookupDummy))
		require.NoError(t, err)
		require.Positive(t, logs.count("model_verify_failed"))
		require.NotContains(t, logs.all(), dummyKey)

		_, _, err = build(t, config.Config{LLMVerifyModels: config.VerifyStrict}, dead, WithSecrets(lookupDummy))
		var errs routing.Errors
		require.ErrorAs(t, err, &errs)
		require.Contains(t, errs.Codes(), routing.CodeModelVerifyFailed)
		require.NotContains(t, err.Error(), dummyKey)
	})
}

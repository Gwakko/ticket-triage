package config_test

import (
	"crypto/sha256"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/Gwakko/ticket-triage/internal/config"
	"github.com/Gwakko/ticket-triage/internal/usecase/routing"
)

const configDir = "../../config"

// adapterCatalog stands for the catalog the composition root builds (M3.5): what each adapter kind
// accepts, as described in 00 section 5, 03 section 6.8 rule 4 and section 9.
func adapterCatalog() routing.AdapterCatalog {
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

var routingFiles = []string{"routing.json", "routing.fake.json", "routing.fake-fallback.json"}

func readConfigFile(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(configDir, name))
	require.NoError(t, err)
	return data
}

// mutated loads a routing file, lets f change its generic JSON form and returns the new bytes.
func mutated(t *testing.T, name string, f func(doc map[string]any)) []byte {
	t.Helper()
	var doc map[string]any
	require.NoError(t, json.Unmarshal(readConfigFile(t, name), &doc))
	f(doc)
	out, err := json.Marshal(doc)
	require.NoError(t, err)
	return out
}

func obj(m map[string]any, keys ...string) map[string]any {
	for _, k := range keys {
		m = m[k].(map[string]any)
	}
	return m
}

func writeTemp(t *testing.T, data []byte) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "routing.json")
	require.NoError(t, os.WriteFile(path, data, 0o600))
	return path
}

func requireProblem(t *testing.T, err error, code routing.Code, path string) {
	t.Helper()
	require.Error(t, err)
	var es routing.Errors
	require.ErrorAs(t, err, &es)
	require.Truef(t, es.Contains(code, path), "want %s at %s, got: %v", code, path, err)
}

func TestLoadRouting_ShippedFilesAreValid(t *testing.T) {
	for _, name := range routingFiles {
		t.Run(name, func(t *testing.T) {
			cfg, err := config.LoadRouting(filepath.Join(configDir, name), adapterCatalog())
			require.NoError(t, err)
			require.Equal(t, "r1", cfg.RoutingVersion)
			require.Equal(t, sha256.Sum256(readConfigFile(t, name)), cfg.SHA256)
			require.True(t, cfg.StageConfigured(routing.StageTicketClassify))
			require.True(t, cfg.StageConfigured(routing.StageImageAnalyze))
			require.False(t, cfg.StageConfigured(routing.StageImageAdultCheck), "the adult check is off by default")
		})
	}
}

// 03 section 6.8 and 00 section 3.2: the shipped defaults.
func TestLoadRouting_DefaultAnthropicConfig(t *testing.T) {
	cfg, err := config.LoadRouting(filepath.Join(configDir, "routing.json"), adapterCatalog())
	require.NoError(t, err)

	require.Equal(t, routing.Plan{"anthropic.haiku.classify"}, cfg.Plan(routing.StageTicketClassify))
	require.Equal(t, routing.Plan{"anthropic.opus.escalate"}, cfg.Plan(routing.StageTicketEscalate))
	require.Equal(t, routing.Plan{"anthropic.haiku.image"}, cfg.Plan(routing.StageImageAnalyze))
	require.Equal(t, routing.Plan{"anthropic.opus.image"}, cfg.Plan(routing.StageImageEscalate))

	p := cfg.Providers["anthropic"]
	require.Equal(t, "anthropic", p.Adapter)
	require.Equal(t, "ANTHROPIC_API_KEY", p.APIKeyEnv)
	require.Equal(t, 4, p.MaxInflight)
	require.Equal(t, routing.Breaker{Failures: 5, Open: 30 * time.Second, OpenMax: 5 * time.Minute}, p.Breaker)
	require.Len(t, p.Models, 3)

	haiku := cfg.Routes["anthropic.haiku.classify"]
	require.Equal(t, "claude-haiku-5-5", haiku.Model)
	require.Equal(t, "low", *haiku.Params.Effort)
	require.Equal(t, 4096, haiku.Params.MaxTokens)
	require.Equal(t, 60*time.Second, haiku.Timeout)
	require.Equal(t, 3, haiku.Retries)
	require.Equal(t, 40000, haiku.TokenBudget)
	require.Empty(t, haiku.Fallback)

	opus := cfg.Routes["anthropic.opus.escalate"]
	require.Equal(t, "claude-opus-5-5", opus.Model)
	require.Equal(t, "medium", *opus.Params.Effort)
	require.Equal(t, 90*time.Second, opus.Timeout)
	require.Equal(t, 2, opus.MaxInflight)

	require.Equal(t, 2048, cfg.Routes["anthropic.haiku.image"].Params.MaxTokens)
	require.Equal(t, 20000, cfg.Routes["anthropic.opus.image"].TokenBudget)
	require.Equal(t, "claude-sonnet-5-5", cfg.Routes["anthropic.sonnet.escalate"].Model)
	require.Equal(t, routing.StageKind(""), cfg.Kind("anthropic.sonnet.escalate"), "the sonnet route is defined but unused")
}

func TestLoadRouting_FakeConfigs(t *testing.T) {
	cfg, err := config.LoadRouting(filepath.Join(configDir, "routing.fake.json"), adapterCatalog())
	require.NoError(t, err)
	require.Equal(t, "fake", cfg.Providers["fake"].Adapter)
	require.Contains(t, cfg.Providers["fake"].Models, "fake-fast")
	require.Contains(t, cfg.Providers["fake"].Models, "fake-strong")
	for _, id := range []routing.RouteID{"fake.fast.classify", "fake.strong.classify", "fake.fast.image", "fake.strong.image"} {
		require.Contains(t, cfg.Routes, id)
	}
	for _, m := range cfg.Providers["fake"].Models {
		require.Len(t, m.Capabilities, 5, "fake models have every capability")
	}

	fb, err := config.LoadRouting(filepath.Join(configDir, "routing.fake-fallback.json"), adapterCatalog())
	require.NoError(t, err)
	require.Equal(t, "overloaded", fb.Providers["fake_down"].Extra["fail_all"])
	require.Equal(t, "fake", fb.Providers["fake_alt"].Adapter)
	require.Empty(t, fb.Providers["fake_alt"].Extra)
	require.Equal(t, routing.Plan{"fake_down.fast.classify", "fake_alt.fast.classify"}, fb.Plan(routing.StageTicketClassify))
	require.Equal(t, routing.Plan{"fake_down.fast.image", "fake_alt.fast.image"}, fb.Plan(routing.StageImageAnalyze))
	require.Equal(t, routing.KindText, fb.Kind("fake_alt.fast.classify"))
	require.Equal(t, routing.KindImage, fb.Kind("fake_alt.fast.image"))
}

// EC-124 (a): an api_key field is an unknown field.
// Covers: EC-124
func TestParseRouting_APIKeyFieldIsRejected(t *testing.T) {
	data := mutated(t, "routing.json", func(doc map[string]any) {
		obj(doc, "providers", "anthropic")["api_key"] = "not-a-real-key"
	})
	_, err := config.ParseRouting(data)
	requireProblem(t, err, routing.CodeUnknownField, "providers.anthropic.api_key")
	require.NotContains(t, err.Error(), "not-a-real-key", "values are not echoed")
}

func TestParseRouting_UnknownFieldsAtEveryLevel(t *testing.T) {
	cases := map[string]struct {
		mutate func(doc map[string]any)
		path   string
	}{
		"top level":     {func(d map[string]any) { d["extras"] = 1 }, "extras"},
		"route":         {func(d map[string]any) { obj(d, "routes", "anthropic.haiku.classify")["timout"] = "5s" }, "routes.anthropic.haiku.classify.timout"},
		"route params":  {func(d map[string]any) { obj(d, "routes", "anthropic.haiku.classify", "params")["top_p"] = 1 }, "routes.anthropic.haiku.classify.params.top_p"},
		"provider":      {func(d map[string]any) { obj(d, "providers", "anthropic")["region"] = "x" }, "providers.anthropic.region"},
		"breaker":       {func(d map[string]any) { obj(d, "providers", "anthropic", "breaker")["window"] = "1s" }, "providers.anthropic.breaker.window"},
		"model catalog": {func(d map[string]any) { obj(d, "providers", "anthropic", "models", "claude-haiku-5-5")["price"] = 1 }, "providers.anthropic.models.claude-haiku-5-5.price"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := config.ParseRouting(mutated(t, "routing.json", tc.mutate))
			requireProblem(t, err, routing.CodeUnknownField, tc.path)
		})
	}
}

// EC-124 (b): the string sk-test-123 in extra.
// Covers: EC-124
func TestParseRouting_SkValueInExtraIsRejected(t *testing.T) {
	data := mutated(t, "routing.fake.json", func(doc map[string]any) {
		obj(doc, "providers", "fake")["extra"] = map[string]any{"fixtures_dir": "sk-test-123"}
	})
	_, err := config.ParseRouting(data)
	requireProblem(t, err, routing.CodeSecretInConfig, "providers.fake.extra.fixtures_dir")
	require.NotContains(t, err.Error(), "sk-test-123", "the value is not echoed")

	_, err = config.LoadRouting(writeTemp(t, data), adapterCatalog())
	requireProblem(t, err, routing.CodeSecretInConfig, "providers.fake.extra.fixtures_dir")
}

func TestParseRouting_SkValueAnywhereIsRejected(t *testing.T) {
	data := mutated(t, "routing.json", func(doc map[string]any) {
		obj(doc, "routes", "anthropic.haiku.classify")["fallback"] = []any{"sk-ant-1"}
	})
	_, err := config.ParseRouting(data)
	requireProblem(t, err, routing.CodeSecretInConfig, "routes.anthropic.haiku.classify.fallback[0]")
}

// EC-124 (d): api_key_env must be a secret variable name, PATH is not one.
// Covers: EC-124
func TestLoadRouting_APIKeyEnvFormat(t *testing.T) {
	for _, name := range []string{"PATH", "anthropic_api_key", "ANTHROPIC_KEY", "HOME"} {
		t.Run(name, func(t *testing.T) {
			data := mutated(t, "routing.json", func(doc map[string]any) {
				obj(doc, "providers", "anthropic")["api_key_env"] = name
			})
			_, err := config.LoadRouting(writeTemp(t, data), adapterCatalog())
			requireProblem(t, err, routing.CodeSecretEnvInvalid, "providers.anthropic.api_key_env")
		})
	}
}

// EC-121, scenario "a route refers to provider openai that is not in providers".
// Covers: EC-121
func TestLoadRouting_UnknownProvider(t *testing.T) {
	data := mutated(t, "routing.json", func(doc map[string]any) {
		obj(doc, "routes", "anthropic.opus.image")["provider"] = "openai"
	})
	_, err := config.LoadRouting(writeTemp(t, data), adapterCatalog())
	requireProblem(t, err, routing.CodeUnknownProvider, "routes.anthropic.opus.image.provider")
}

// EC-125, scenario timeout "0s"; the value is read as a Go duration.
// Covers: EC-125
func TestLoadRouting_TimeoutZero(t *testing.T) {
	data := mutated(t, "routing.json", func(doc map[string]any) {
		obj(doc, "routes", "anthropic.haiku.classify")["timeout"] = "0s"
	})
	_, err := config.LoadRouting(writeTemp(t, data), adapterCatalog())
	requireProblem(t, err, routing.CodeParamOutOfRange, "routes.anthropic.haiku.classify.timeout")
}

// EC-125, scenario temperature 0.2 on an Anthropic route.
// Covers: EC-125
func TestLoadRouting_TemperatureOnAnthropicRoute(t *testing.T) {
	data := mutated(t, "routing.json", func(doc map[string]any) {
		obj(doc, "routes", "anthropic.haiku.classify", "params")["temperature"] = 0.2
	})
	_, err := config.LoadRouting(writeTemp(t, data), adapterCatalog())
	requireProblem(t, err, routing.CodeParamUnsupported, "routes.anthropic.haiku.classify.params.temperature")
}

func TestParseRouting_Durations(t *testing.T) {
	t.Run("go duration strings are read", func(t *testing.T) {
		data := mutated(t, "routing.json", func(doc map[string]any) {
			obj(doc, "routes", "anthropic.haiku.classify")["timeout"] = "1m30s"
			obj(doc, "providers", "anthropic", "breaker")["open"] = "250ms"
		})
		cfg, err := config.ParseRouting(data)
		require.NoError(t, err)
		require.Equal(t, 90*time.Second, cfg.Routes["anthropic.haiku.classify"].Timeout)
		require.Equal(t, 250*time.Millisecond, cfg.Providers["anthropic"].Breaker.Open)
	})
	for _, bad := range []string{"60", "sixty seconds", "1 minute"} {
		t.Run("rejects "+bad, func(t *testing.T) {
			data := mutated(t, "routing.json", func(doc map[string]any) {
				obj(doc, "routes", "anthropic.haiku.classify")["timeout"] = bad
			})
			_, err := config.ParseRouting(data)
			requireProblem(t, err, routing.CodeInvalidDuration, "routes.anthropic.haiku.classify.timeout")
		})
	}
	t.Run("breaker duration", func(t *testing.T) {
		data := mutated(t, "routing.json", func(doc map[string]any) {
			obj(doc, "providers", "anthropic", "breaker")["open_max"] = "soon"
		})
		_, err := config.ParseRouting(data)
		requireProblem(t, err, routing.CodeInvalidDuration, "providers.anthropic.breaker.open_max")
	})
	t.Run("a number instead of a string", func(t *testing.T) {
		data := mutated(t, "routing.json", func(doc map[string]any) {
			obj(doc, "routes", "anthropic.haiku.classify")["timeout"] = 60
		})
		_, err := config.ParseRouting(data)
		requireProblem(t, err, routing.CodeInvalidValue, "routes.anthropic.haiku.classify.timeout")
	})
}

func TestParseRouting_MalformedDocuments(t *testing.T) {
	for name, data := range map[string]string{
		"empty":         "",
		"syntax":        `{"routing_version": `,
		"trailing data": `{} {}`,
		"not an object": `[]`,
	} {
		t.Run(name, func(t *testing.T) {
			_, err := config.ParseRouting([]byte(data))
			require.Error(t, err)
		})
	}
	t.Run("wrong type", func(t *testing.T) {
		data := mutated(t, "routing.json", func(doc map[string]any) {
			obj(doc, "routes", "anthropic.haiku.classify")["retries"] = "3"
		})
		_, err := config.ParseRouting(data)
		var es routing.Errors
		require.ErrorAs(t, err, &es)
		require.Equal(t, []routing.Code{routing.CodeInvalidValue}, es.Codes())
	})
}

// EC-126: routing_version "v1" is not ^r[0-9]+$.
// Covers: EC-126
func TestLoadRouting_VersionV1(t *testing.T) {
	data := mutated(t, "routing.json", func(doc map[string]any) { doc["routing_version"] = "v1" })
	_, err := config.LoadRouting(writeTemp(t, data), adapterCatalog())
	requireProblem(t, err, routing.CodeRoutingVersionInvalid, "routing_version")
}

// EC-126: image_analyze set to null.
// Covers: EC-126
func TestLoadRouting_ImageAnalyzeNull(t *testing.T) {
	data := mutated(t, "routing.json", func(doc map[string]any) { obj(doc, "stages")["image_analyze"] = nil })
	_, err := config.LoadRouting(writeTemp(t, data), adapterCatalog())
	requireProblem(t, err, routing.CodeStageMissing, "stages.image_analyze")
}

// EC-126: ticket_classify is missing from stages.
// Covers: EC-126
func TestLoadRouting_ClassifyStageMissing(t *testing.T) {
	data := mutated(t, "routing.json", func(doc map[string]any) { delete(obj(doc, "stages"), "ticket_classify") })
	_, err := config.LoadRouting(writeTemp(t, data), adapterCatalog())
	requireProblem(t, err, routing.CodeStageMissing, "stages.ticket_classify")
}

// EC-126: the stage ticket_summary does not exist.
// Covers: EC-126
func TestLoadRouting_UnknownStage(t *testing.T) {
	data := mutated(t, "routing.json", func(doc map[string]any) {
		obj(doc, "stages")["ticket_summary"] = "anthropic.haiku.classify"
	})
	_, err := config.LoadRouting(writeTemp(t, data), adapterCatalog())
	requireProblem(t, err, routing.CodeStageUnknown, "stages.ticket_summary")
}

// EC-123: a loop in the fallback graph is found through the loader as well.
// Covers: EC-123
func TestLoadRouting_FallbackCycleBetweenUnusedRoutes(t *testing.T) {
	data := mutated(t, "routing.json", func(doc map[string]any) {
		sonnet := obj(doc, "routes", "anthropic.sonnet.escalate")
		sonnet["fallback"] = []any{"anthropic.haiku.classify"}
		obj(doc, "routes", "anthropic.haiku.classify")["fallback"] = []any{"anthropic.sonnet.escalate"}
	})
	_, err := config.LoadRouting(writeTemp(t, data), adapterCatalog())
	requireProblem(t, err, routing.CodeFallbackCycle, "routes.anthropic.sonnet.escalate.fallback[0]")
}

func TestLoadRouting_MissingFile(t *testing.T) {
	_, err := config.LoadRouting(filepath.Join(t.TempDir(), "nope.json"), adapterCatalog())
	require.ErrorIs(t, err, os.ErrNotExist)
}

// The shipped lock matches the shipped files: a file changed without a new routing_version and a
// new lock line fails this test.
func TestRoutingLock_ShippedFilesMatch(t *testing.T) {
	lock, err := os.ReadFile(filepath.Join(configDir, "routing.lock"))
	require.NoError(t, err)
	entries, err := config.ParseRoutingLock(lock)
	require.NoError(t, err)
	require.Len(t, entries, len(routingFiles), "every routing file has a lock line")
	for _, name := range routingFiles {
		require.NoError(t, config.VerifyRoutingLock(lock, "config/"+name, readConfigFile(t, name)), name)
	}
}

func TestRoutingLock_Verify(t *testing.T) {
	original := readConfigFile(t, "routing.json")
	sum := sha256.Sum256(original)
	lock := func(version string, hash [sha256.Size]byte) []byte {
		return []byte("# comment\n\nconfig/routing.json " + version + " " + hexOf(hash) + "\n")
	}

	t.Run("matching file passes", func(t *testing.T) {
		require.NoError(t, config.VerifyRoutingLock(lock("r1", sum), "config/routing.json", original))
	})
	// EC-126: the file is edited, routing_version stays r1, the lock is not updated.
	// Covers: EC-126
	t.Run("edited without a new version fails", func(t *testing.T) {
		edited := mutated(t, "routing.json", func(doc map[string]any) {
			obj(doc, "routes", "anthropic.haiku.classify", "params")["effort"] = "high"
		})
		err := config.VerifyRoutingLock(lock("r1", sum), "config/routing.json", edited)
		require.ErrorContains(t, err, "without a new routing_version")
	})
	t.Run("new version without a lock update fails", func(t *testing.T) {
		bumped := mutated(t, "routing.json", func(doc map[string]any) { doc["routing_version"] = "r2" })
		require.Error(t, config.VerifyRoutingLock(lock("r1", sum), "config/routing.json", bumped))
	})
	t.Run("new version and a new hash in the lock pass", func(t *testing.T) {
		bumped := mutated(t, "routing.json", func(doc map[string]any) { doc["routing_version"] = "r2" })
		require.NoError(t, config.VerifyRoutingLock(lock("r2", sha256.Sum256(bumped)), "config/routing.json", bumped))
	})
	t.Run("missing entry fails", func(t *testing.T) {
		require.ErrorContains(t, config.VerifyRoutingLock(lock("r1", sum), "config/routing.fake.json", original), "no entry")
	})
	t.Run("malformed lock fails", func(t *testing.T) {
		for _, bad := range []string{"config/routing.json r1", "config/routing.json r1 xyz", "a r1 " + hexOf(sum) + "\na r1 " + hexOf(sum)} {
			require.Error(t, config.VerifyRoutingLock([]byte(bad), "config/routing.json", original), bad)
		}
	})
}

func hexOf(h [sha256.Size]byte) string {
	const digits = "0123456789abcdef"
	out := make([]byte, 0, 2*len(h))
	for _, b := range h {
		out = append(out, digits[b>>4], digits[b&0xf])
	}
	return string(out)
}

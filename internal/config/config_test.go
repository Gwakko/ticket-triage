package config_test

import (
	"crypto/sha256"
	"encoding/hex"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/Gwakko/ticket-triage/internal/config"
)

func hashOf(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

func baseEnv() map[string]string {
	return map[string]string{
		"TT_DB_URL":   "postgres://u:p@localhost:5432/db",
		"TT_BLOB_DIR": "/data/blobs",
		"TT_API_KEYS": "intake-1:intake:" + hashOf("k1"),
	}
}

func TestLoadFrom_Defaults(t *testing.T) {
	c, err := config.LoadFrom(baseEnv())
	require.NoError(t, err)

	require.Equal(t, ":8080", c.HTTPAddr)
	require.Equal(t, 5*time.Second, c.DBStatementTimeout)
	require.Equal(t, "config/policy.json", c.PolicyFile)
	require.Equal(t, "config/routing.json", c.RoutingFile)
	require.Equal(t, "config/webhooks.json", c.WebhooksFile)
	require.Equal(t, config.VerifyWarn, c.LLMVerifyModels)
	require.Equal(t, 12000, c.LLMMaxTextRunes)
	require.Equal(t, 4, c.WorkerConcurrency)
	require.Equal(t, 5*time.Minute, c.JobLease)
	require.Equal(t, 5, c.JobMaxAttempts)
	require.Equal(t, 2*time.Hour, c.TicketMaxProcessing)
	require.Equal(t, 30*time.Second, c.WorkerShutdownGrace)
	require.Equal(t, time.Second, c.OutboxPoll)
	require.Equal(t, 100000, c.TokenBudgetPerTicket)
	require.Equal(t, 1568, c.ImageMaxLongEdge)
	require.Equal(t, config.PublisherLog, c.Publisher)
	require.False(t, c.WebhookAllowPrivate)
	require.Equal(t, time.Second, c.WebhookDispatchPoll)
	require.Equal(t, 4, c.WebhookDispatchConcurrency)
	require.Equal(t, slog.LevelInfo, c.LogLevel)
	require.Equal(t, config.LogFormatJSON, c.LogFormat)
	require.Equal(t, config.OtelNone, c.OtelExporter)
	require.Equal(t, ":9090", c.MetricsAddr)
	require.Empty(t, c.FakeFixturesDir)
}

func TestLoadFrom_Overrides(t *testing.T) {
	env := baseEnv()
	env["TT_HTTP_ADDR"] = "127.0.0.1:9000"
	env["TT_ROUTING_FILE"] = "config/routing.fake.json"
	env["TT_JOB_LEASE"] = "90s"
	env["TT_PUBLISHER"] = "webhook"
	env["TT_WEBHOOK_ALLOW_PRIVATE"] = "true"
	env["TT_LOG_LEVEL"] = "debug"
	env["TT_LOG_FORMAT"] = "text"
	env["TT_LLM_VERIFY_MODELS"] = "strict"

	c, err := config.LoadFrom(env)
	require.NoError(t, err)
	require.Equal(t, "127.0.0.1:9000", c.HTTPAddr)
	require.Equal(t, "config/routing.fake.json", c.RoutingFile)
	require.Equal(t, 90*time.Second, c.JobLease)
	require.Equal(t, config.PublisherWebhook, c.Publisher)
	require.True(t, c.WebhookAllowPrivate)
	require.Equal(t, slog.LevelDebug, c.LogLevel)
	require.Equal(t, config.LogFormatText, c.LogFormat)
	require.Equal(t, config.VerifyStrict, c.LLMVerifyModels)
}

func TestLoadFrom_ErrorNamesVariable(t *testing.T) {
	cases := []struct {
		variable string
		value    string
	}{
		{"TT_DB_STATEMENT_TIMEOUT", "soon"},
		{"TT_DB_STATEMENT_TIMEOUT", "-5s"},
		{"TT_LLM_VERIFY_MODELS", "maybe"},
		{"TT_LLM_MAX_TEXT_RUNES", "0"},
		{"TT_WORKER_CONCURRENCY", "many"},
		{"TT_JOB_LEASE", "0s"},
		{"TT_PUBLISHER", "kafka"},
		{"TT_WEBHOOK_ALLOW_PRIVATE", "perhaps"},
		{"TT_LOG_LEVEL", "loud"},
		{"TT_LOG_FORMAT", "xml"},
		{"TT_OTEL_EXPORTER", "jaeger"},
		{"TT_API_KEYS", "broken"},
	}
	for _, tc := range cases {
		t.Run(tc.variable+"="+tc.value, func(t *testing.T) {
			env := baseEnv()
			env[tc.variable] = tc.value
			_, err := config.LoadFrom(env)
			require.Error(t, err)
			require.Contains(t, err.Error(), tc.variable)
		})
	}
}

func TestLoadFrom_RequiredVariablesAreNamed(t *testing.T) {
	for _, name := range []string{"TT_DB_URL", "TT_BLOB_DIR", "TT_API_KEYS"} {
		t.Run(name, func(t *testing.T) {
			env := baseEnv()
			delete(env, name)
			_, err := config.LoadFrom(env)
			require.Error(t, err)
			require.Contains(t, err.Error(), name)
		})
	}
}

func TestLoadFrom_ReportsAllProblemsAtOnce(t *testing.T) {
	_, err := config.LoadFrom(map[string]string{"TT_JOB_LEASE": "x"})
	require.Error(t, err)
	for _, name := range []string{"TT_DB_URL", "TT_BLOB_DIR", "TT_API_KEYS", "TT_JOB_LEASE"} {
		require.Contains(t, err.Error(), name)
	}
}

func TestLoadFrom_ErrorDoesNotLeakKeyHash(t *testing.T) {
	env := baseEnv()
	secretish := strings.Repeat("ab", 31) // 62 hex characters: invalid length
	env["TT_API_KEYS"] = "k:reviewer:" + secretish
	_, err := config.LoadFrom(env)
	require.Error(t, err)
	require.NotContains(t, err.Error(), secretish)
}

func TestParseAPIKeys_Valid(t *testing.T) {
	h1, h2 := hashOf("one"), hashOf("two")
	keys, err := config.ParseAPIKeys("svc-a:intake:" + h1 + ",rev:reviewer:" + strings.ToUpper(h2))
	require.NoError(t, err)
	require.Len(t, keys, 2)

	require.Equal(t, "svc-a", keys[0].Name)
	require.Equal(t, config.RoleIntake, keys[0].Role)
	want1 := sha256.Sum256([]byte("one"))
	require.Equal(t, want1, keys[0].SHA256)

	require.Equal(t, "rev", keys[1].Name)
	require.Equal(t, config.RoleReviewer, keys[1].Role)
	want2 := sha256.Sum256([]byte("two"))
	require.Equal(t, want2, keys[1].SHA256)
}

func TestParseAPIKeys_Invalid(t *testing.T) {
	good := hashOf("x")
	cases := map[string]string{
		"empty":            "",
		"blank":            "   ",
		"missing parts":    "a:intake",
		"extra parts":      "a:intake:" + good + ":more",
		"empty name":       ":intake:" + good,
		"unknown role":     "a:admin:" + good,
		"role case":        "a:Intake:" + good,
		"short hash":       "a:intake:" + good[:63],
		"long hash":        "a:intake:" + good + "0",
		"non hex":          "a:intake:" + strings.Repeat("z", 64),
		"second is broken": "a:intake:" + good + ",b:reviewer:abc",
		"trailing comma":   "a:intake:" + good + ",",
	}
	for name, raw := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := config.ParseAPIKeys(raw)
			require.Error(t, err)
		})
	}
}

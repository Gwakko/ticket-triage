// Package config is the only place that reads the process environment.
package config

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"time"
)

// Roles an API key can hold.
const (
	RoleIntake   = "intake"
	RoleReviewer = "reviewer"
)

// Allowed values of enumerated settings.
const (
	VerifyOff    = "off"
	VerifyWarn   = "warn"
	VerifyStrict = "strict"

	PublisherLog     = "log"
	PublisherWebhook = "webhook"

	LogFormatJSON = "json"
	LogFormatText = "text"

	OtelNone   = "none"
	OtelStdout = "stdout"
)

// APIKey is one entry of TT_API_KEYS: a named key stored only as a SHA-256 hash.
type APIKey struct {
	Name   string
	Role   string
	SHA256 [sha256.Size]byte
}

// Config holds every setting read from the environment.
// Policy thresholds, routes and webhook recipients live in files; only their paths are here.
type Config struct {
	HTTPAddr           string
	DBURL              string
	DBStatementTimeout time.Duration
	BlobDir            string
	PolicyFile         string
	RoutingFile        string
	APIKeys            []APIKey

	LLMVerifyModels string
	LLMMaxTextRunes int
	FakeFixturesDir string

	WorkerConcurrency    int
	JobLease             time.Duration
	JobMaxAttempts       int
	TicketMaxProcessing  time.Duration
	WorkerShutdownGrace  time.Duration
	OutboxPoll           time.Duration
	TokenBudgetPerTicket int
	ImageMaxLongEdge     int

	Publisher                  string
	WebhooksFile               string
	WebhookAllowPrivate        bool
	WebhookDispatchPoll        time.Duration
	WebhookDispatchConcurrency int

	LogLevel       slog.Level
	LogFormat      string
	OtelExporter   string
	MetricsAddr    string
	TestDBAdminURL string
}

// Load reads and validates the configuration from the process environment.
func Load() (Config, error) {
	return LoadFrom(environ())
}

// LoadFrom reads and validates the configuration from the given variables.
// Every error names the offending variable.
func LoadFrom(env map[string]string) (Config, error) {
	r := reader{env: env}
	c := Config{
		HTTPAddr:           r.str("TT_HTTP_ADDR", ":8080"),
		DBURL:              r.required("TT_DB_URL"),
		DBStatementTimeout: r.duration("TT_DB_STATEMENT_TIMEOUT", 5*time.Second),
		BlobDir:            r.required("TT_BLOB_DIR"),
		PolicyFile:         r.str("TT_POLICY_FILE", "config/policy.json"),
		RoutingFile:        r.str("TT_ROUTING_FILE", "config/routing.json"),

		LLMVerifyModels: r.enum("TT_LLM_VERIFY_MODELS", VerifyWarn, VerifyOff, VerifyWarn, VerifyStrict),
		LLMMaxTextRunes: r.positiveInt("TT_LLM_MAX_TEXT_RUNES", 12000),
		FakeFixturesDir: r.str("TT_FAKE_FIXTURES_DIR", ""),

		WorkerConcurrency:    r.positiveInt("TT_WORKER_CONCURRENCY", 4),
		JobLease:             r.duration("TT_JOB_LEASE", 5*time.Minute),
		JobMaxAttempts:       r.positiveInt("TT_JOB_MAX_ATTEMPTS", 5),
		TicketMaxProcessing:  r.duration("TT_TICKET_MAX_PROCESSING", 2*time.Hour),
		WorkerShutdownGrace:  r.duration("TT_WORKER_SHUTDOWN_GRACE", 30*time.Second),
		OutboxPoll:           r.duration("TT_OUTBOX_POLL", time.Second),
		TokenBudgetPerTicket: r.positiveInt("TT_TOKEN_BUDGET_PER_TICKET", 100000),
		ImageMaxLongEdge:     r.positiveInt("TT_IMAGE_MAX_LONG_EDGE", 1568),

		Publisher:                  r.enum("TT_PUBLISHER", PublisherLog, PublisherLog, PublisherWebhook),
		WebhooksFile:               r.str("TT_WEBHOOKS_FILE", "config/webhooks.json"),
		WebhookAllowPrivate:        r.boolean("TT_WEBHOOK_ALLOW_PRIVATE", false),
		WebhookDispatchPoll:        r.duration("TT_WEBHOOK_DISPATCH_POLL", time.Second),
		WebhookDispatchConcurrency: r.positiveInt("TT_WEBHOOK_DISPATCH_CONCURRENCY", 4),

		LogFormat:      r.enum("TT_LOG_FORMAT", LogFormatJSON, LogFormatJSON, LogFormatText),
		OtelExporter:   r.enum("TT_OTEL_EXPORTER", OtelNone, OtelNone, OtelStdout),
		MetricsAddr:    r.str("TT_METRICS_ADDR", ":9090"),
		TestDBAdminURL: r.str("TT_TEST_DB_ADMIN_URL", ""),
	}
	if c.HTTPAddr == "" {
		r.fail("TT_HTTP_ADDR", "must not be empty")
	}

	level, err := parseLevel(r.str("TT_LOG_LEVEL", "info"))
	if err != nil {
		r.fail("TT_LOG_LEVEL", err.Error())
	}
	c.LogLevel = level

	keys, err := ParseAPIKeys(env["TT_API_KEYS"])
	if err != nil {
		r.fail("TT_API_KEYS", err.Error())
	}
	c.APIKeys = keys

	if err := r.err(); err != nil {
		return Config{}, err
	}
	return c, nil
}

// ParseAPIKeys parses a comma-separated list of name:role:sha256hex entries.
func ParseAPIKeys(raw string) ([]APIKey, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, fmt.Errorf("is required and must contain at least one name:role:sha256hex entry")
	}
	parts := strings.Split(raw, ",")
	keys := make([]APIKey, 0, len(parts))
	for i, part := range parts {
		fields := strings.Split(strings.TrimSpace(part), ":")
		if len(fields) != 3 {
			return nil, fmt.Errorf("entry %d: want name:role:sha256hex", i+1)
		}
		name, role, hexHash := fields[0], fields[1], fields[2]
		if name == "" {
			return nil, fmt.Errorf("entry %d: name must not be empty", i+1)
		}
		if role != RoleIntake && role != RoleReviewer {
			return nil, fmt.Errorf("entry %d (%s): role must be %q or %q", i+1, name, RoleIntake, RoleReviewer)
		}
		if len(hexHash) != 2*sha256.Size {
			return nil, fmt.Errorf("entry %d (%s): sha256 must be %d hex characters", i+1, name, 2*sha256.Size)
		}
		raw, err := hex.DecodeString(hexHash)
		if err != nil {
			return nil, fmt.Errorf("entry %d (%s): sha256 is not valid hex", i+1, name)
		}
		key := APIKey{Name: name, Role: role}
		copy(key.SHA256[:], raw)
		keys = append(keys, key)
	}
	return keys, nil
}

func parseLevel(s string) (slog.Level, error) {
	var l slog.Level
	if err := l.UnmarshalText([]byte(s)); err != nil {
		return 0, fmt.Errorf("must be one of debug, info, warn, error: %q", s)
	}
	return l, nil
}

func environ() map[string]string {
	pairs := os.Environ()
	env := make(map[string]string, len(pairs))
	for _, p := range pairs {
		if k, v, ok := strings.Cut(p, "="); ok {
			env[k] = v
		}
	}
	return env
}

// reader collects every problem so a misconfigured process reports them all at once.
type reader struct {
	env  map[string]string
	errs []string
}

func (r *reader) fail(name, msg string) {
	r.errs = append(r.errs, fmt.Sprintf("%s: %s", name, msg))
}

func (r *reader) err() error {
	if len(r.errs) == 0 {
		return nil
	}
	return fmt.Errorf("invalid configuration: %s", strings.Join(r.errs, "; "))
}

func (r *reader) str(name, def string) string {
	if v, ok := r.env[name]; ok && v != "" {
		return v
	}
	return def
}

func (r *reader) required(name string) string {
	v := r.env[name]
	if v == "" {
		r.fail(name, "is required")
	}
	return v
}

func (r *reader) enum(name, def string, allowed ...string) string {
	v := r.str(name, def)
	for _, a := range allowed {
		if v == a {
			return v
		}
	}
	r.fail(name, fmt.Sprintf("must be one of %s, got %q", strings.Join(allowed, ", "), v))
	return def
}

func (r *reader) duration(name string, def time.Duration) time.Duration {
	v := r.env[name]
	if v == "" {
		return def
	}
	d, err := time.ParseDuration(v)
	if err != nil || d <= 0 {
		r.fail(name, fmt.Sprintf("must be a positive duration such as 5s, got %q", v))
		return def
	}
	return d
}

func (r *reader) positiveInt(name string, def int) int {
	v := r.env[name]
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil || n <= 0 {
		r.fail(name, fmt.Sprintf("must be a positive integer, got %q", v))
		return def
	}
	return n
}

func (r *reader) boolean(name string, def bool) bool {
	v := r.env[name]
	if v == "" {
		return def
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		r.fail(name, fmt.Sprintf("must be a boolean, got %q", v))
		return def
	}
	return b
}

// TestDBAdminURL returns TT_TEST_DB_ADMIN_URL (empty when unset). Only the test kit uses it,
// so tests do not need the full production configuration.
func TestDBAdminURL() string {
	return os.Getenv("TT_TEST_DB_ADMIN_URL")
}

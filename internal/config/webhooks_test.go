package config_test

import (
	"fmt"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/Gwakko/ticket-triage/internal/config"
	"github.com/Gwakko/ticket-triage/internal/usecase/routing"
)

const goodSecret = "0123456789abcdef0123456789abcdef-secret-marker"

func lookup(values map[string]string) config.SecretLookup {
	return func(name string) (string, bool) { v, ok := values[name]; return v, ok }
}

func oneRecipient(fields string) []byte {
	return []byte(`{"recipients":[{"id":"crm","url":"https://hooks.example.org/tt","secret_env":"TT_WEBHOOK_CRM_SECRET","events":["ticket.classified"]` + fields + `}]}`)
}

func envWithSecret() config.SecretLookup {
	return lookup(map[string]string{"TT_WEBHOOK_CRM_SECRET": goodSecret})
}

func requireWebhookError(t *testing.T, err error, code routing.Code, path string) {
	t.Helper()
	require.Error(t, err)
	var es config.WebhookErrors
	require.ErrorAs(t, err, &es)
	require.Truef(t, es.Contains(code, path), "want %s at %s in: %v", code, path, err)
	require.NotContains(t, err.Error(), goodSecret)
}

// 03 section 10.2: the shipped example is a valid file.
func TestLoadWebhooks_ShippedExample(t *testing.T) {
	w, err := config.LoadWebhooks("../../config/webhooks.example.json", envWithSecret(), false)
	require.NoError(t, err)
	require.Len(t, w.Recipients, 1)
	r := w.Recipients[0]
	require.Equal(t, "crm", r.ID)
	require.Equal(t, 5*time.Second, r.Timeout)
	require.Equal(t, 65536, r.MaxBodyBytes)
	require.Equal(t, 12, r.MaxAttempts)
	require.True(t, r.Enabled)
	require.False(t, r.AllowPrivate)
	require.True(t, r.Subscribes("ticket.review_opened"))
	require.False(t, r.Subscribes("ticket.received"))
	require.Equal(t, goodSecret, string(r.Secret.Reveal()))
}

func TestParseWebhooks_DefaultsOfOmittedKeys(t *testing.T) {
	w, err := config.ParseWebhooks(oneRecipient(``), envWithSecret(), false)
	require.NoError(t, err)
	r := w.Recipients[0]
	require.Equal(t, 5*time.Second, r.Timeout)
	require.Equal(t, 64<<10, r.MaxBodyBytes)
	require.Equal(t, 12, r.MaxAttempts)
	require.True(t, r.Enabled)
}

// Covers: EC-155
func TestParseWebhooks_InvalidFilesDoNotStart(t *testing.T) {
	cases := []struct {
		name    string
		doc     []byte
		secrets config.SecretLookup
		allow   bool
		code    routing.Code
		path    string
	}{
		{"http without permission", []byte(`{"recipients":[{"id":"crm","url":"http://hooks.example.org/tt","secret_env":"TT_WEBHOOK_CRM_SECRET","events":["ticket.classified"]}]}`),
			envWithSecret(), false, config.CodeWebhookInvalid, "recipients[0].url"},
		{"secret variable not set", oneRecipient(``), lookup(nil), false, config.CodeWebhookSecretMissing, "recipients[0].secret_env"},
		{"secret shorter than 32 bytes", oneRecipient(``), lookup(map[string]string{"TT_WEBHOOK_CRM_SECRET": "too-short"}), false, config.CodeWebhookSecretMissing, "recipients[0].secret_env"},
		{"unknown event", []byte(`{"recipients":[{"id":"crm","url":"https://hooks.example.org/tt","secret_env":"TT_WEBHOOK_CRM_SECRET","events":["ticket.classified","ticket.exploded"]}]}`),
			envWithSecret(), false, config.CodeWebhookInvalid, "recipients[0].events[1]"},
		{"duplicate id", []byte(`{"recipients":[
			{"id":"crm","url":"https://a.example.org/tt","secret_env":"TT_WEBHOOK_CRM_SECRET","events":["ticket.classified"]},
			{"id":"crm","url":"https://b.example.org/tt","secret_env":"TT_WEBHOOK_CRM_SECRET","events":["ticket.classified"]}]}`),
			envWithSecret(), false, config.CodeWebhookInvalid, "recipients[1].id"},
		{"timeout above 10 seconds", oneRecipient(`,"timeout":"30s"`), envWithSecret(), false, config.CodeWebhookInvalid, "recipients[0].timeout"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := config.ParseWebhooks(tc.doc, tc.secrets, tc.allow)
			requireWebhookError(t, err, tc.code, tc.path)
		})
	}
}

// Covers: EC-148
func TestParseWebhooks_ForbiddenLiteralHostsFailAtStart(t *testing.T) {
	for _, host := range []string{"127.0.0.1", "10.0.0.5", "169.254.169.254", "[::1]", "[::ffff:127.0.0.1]"} {
		t.Run(host, func(t *testing.T) {
			doc := []byte(fmt.Sprintf(`{"recipients":[{"id":"crm","url":"https://%s/tt","secret_env":"TT_WEBHOOK_CRM_SECRET","events":["ticket.classified"]}]}`, host))
			_, err := config.ParseWebhooks(doc, envWithSecret(), false)
			requireWebhookError(t, err, config.CodeWebhookInvalid, "recipients[0].url")
		})
	}
}

func TestParseWebhooks_PrivateNetworkNeedsBothSwitches(t *testing.T) {
	doc := []byte(`{"recipients":[{"id":"dev","url":"http://127.0.0.1:9000/h","secret_env":"TT_WEBHOOK_CRM_SECRET","events":["ticket.classified"],"allow_private_network":true}]}`)

	_, err := config.ParseWebhooks(doc, envWithSecret(), false)
	requireWebhookError(t, err, config.CodeWebhookInvalid, "recipients[0].allow_private_network")

	w, err := config.ParseWebhooks(doc, envWithSecret(), true)
	require.NoError(t, err)
	require.True(t, w.Recipients[0].AllowPrivate)

	// Without allow_private_network on the recipient the global switch is not enough.
	plain := []byte(`{"recipients":[{"id":"dev","url":"http://127.0.0.1:9000/h","secret_env":"TT_WEBHOOK_CRM_SECRET","events":["ticket.classified"]}]}`)
	_, err = config.ParseWebhooks(plain, envWithSecret(), true)
	requireWebhookError(t, err, config.CodeWebhookInvalid, "recipients[0].url")
}

func TestParseWebhooks_FieldRules(t *testing.T) {
	cases := []struct {
		name   string
		fields string
		path   string
	}{
		{"max_body_bytes below 1 KiB", `,"max_body_bytes":512`, "recipients[0].max_body_bytes"},
		{"max_body_bytes above 1 MiB", `,"max_body_bytes":2097152`, "recipients[0].max_body_bytes"},
		{"max_attempts zero", `,"max_attempts":0`, "recipients[0].max_attempts"},
		{"max_attempts above 20", `,"max_attempts":21`, "recipients[0].max_attempts"},
		{"timeout zero", `,"timeout":"0s"`, "recipients[0].timeout"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := config.ParseWebhooks(oneRecipient(tc.fields), envWithSecret(), false)
			requireWebhookError(t, err, config.CodeWebhookInvalid, tc.path)
		})
	}
	_, err := config.ParseWebhooks(oneRecipient(`,"timeout":"soon"`), envWithSecret(), false)
	requireWebhookError(t, err, routing.CodeInvalidDuration, "recipients[0].timeout")
}

func TestParseWebhooks_BadIdentifiersAndURLs(t *testing.T) {
	cases := []struct{ name, id, url, secretEnv, path string }{
		{"id with capitals", "CRM", "https://h.example.org/x", "TT_WEBHOOK_CRM_SECRET", "recipients[0].id"},
		{"id too long", strings.Repeat("a", 33), "https://h.example.org/x", "TT_WEBHOOK_CRM_SECRET", "recipients[0].id"},
		{"userinfo", "crm", "https://user:pw@h.example.org/x", "TT_WEBHOOK_CRM_SECRET", "recipients[0].url"},
		{"fragment", "crm", "https://h.example.org/x#top", "TT_WEBHOOK_CRM_SECRET", "recipients[0].url"},
		{"relative", "crm", "/x", "TT_WEBHOOK_CRM_SECRET", "recipients[0].url"},
		{"ftp", "crm", "ftp://h.example.org/x", "TT_WEBHOOK_CRM_SECRET", "recipients[0].url"},
		{"secret_env without the suffix", "crm", "https://h.example.org/x", "TT_WEBHOOK_CRM", "recipients[0].secret_env"},
		{"secret_env in lower case", "crm", "https://h.example.org/x", "crm_secret", "recipients[0].secret_env"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			doc := fmt.Sprintf(`{"recipients":[{"id":%q,"url":%q,"secret_env":%q,"events":["ticket.classified"]}]}`, tc.id, tc.url, tc.secretEnv)
			_, err := config.ParseWebhooks([]byte(doc), lookup(map[string]string{tc.secretEnv: goodSecret}), false)
			requireWebhookError(t, err, config.CodeWebhookInvalid, tc.path)
			require.NotContains(t, err.Error(), "pw@", "credentials of a URL are not echoed")
		})
	}
	_, err := config.ParseWebhooks([]byte(`{"recipients":[{"id":"crm","url":"https://h.example.org/x","secret_env":"TT_WEBHOOK_CRM_SECRET","events":[]}]}`), envWithSecret(), false)
	requireWebhookError(t, err, config.CodeWebhookInvalid, "recipients[0].events")
}

func TestParseWebhooks_UnknownKeysAndMalformedDocuments(t *testing.T) {
	_, err := config.ParseWebhooks(oneRecipient(`,"secret":"inline"`), envWithSecret(), false)
	requireWebhookError(t, err, routing.CodeUnknownField, "recipients[0].secret")

	_, err = config.ParseWebhooks([]byte(`{"recipients":[],"extra":1}`), envWithSecret(), false)
	requireWebhookError(t, err, routing.CodeUnknownField, "extra")

	_, err = config.ParseWebhooks([]byte(`{"recipients":`), envWithSecret(), false)
	requireWebhookError(t, err, routing.CodeInvalidJSON, "$")

	_, err = config.ParseWebhooks(oneRecipient(`,"max_attempts":"many"`), envWithSecret(), false)
	require.Error(t, err)

	w, err := config.ParseWebhooks([]byte(`{"recipients":[]}`), envWithSecret(), false)
	require.NoError(t, err)
	require.Empty(t, w.Recipients)
}

// A disabled recipient needs no secret in the environment.
func TestParseWebhooks_DisabledRecipientNeedsNoSecret(t *testing.T) {
	w, err := config.ParseWebhooks(oneRecipient(`,"enabled":false`), lookup(nil), false)
	require.NoError(t, err)
	require.False(t, w.Recipients[0].Enabled)
}

// The secret never prints: not with %v, %+v, %#v, not in slog.
func TestWebhookSecret_NeverPrints(t *testing.T) {
	w, err := config.ParseWebhooks(oneRecipient(``), envWithSecret(), false)
	require.NoError(t, err)
	r := w.Recipients[0]
	var buf strings.Builder
	slog.New(slog.NewTextHandler(&buf, nil)).Info("recipient", "r", r, "secret", r.Secret)
	for _, s := range []string{fmt.Sprintf("%v", r), fmt.Sprintf("%+v", r), fmt.Sprintf("%#v", r), fmt.Sprint(r.Secret), buf.String()} {
		require.NotContains(t, s, "secret-marker")
	}
}

func TestLoadWebhooks_MissingFile(t *testing.T) {
	_, err := config.LoadWebhooks(t.TempDir()+"/absent.json", envWithSecret(), false)
	require.ErrorIs(t, err, os.ErrNotExist)
}

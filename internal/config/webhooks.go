package config

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"net/url"
	"os"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/Gwakko/ticket-triage/internal/usecase/routing"
	"github.com/Gwakko/ticket-triage/internal/usecase/webhookaddr"
)

// Codes of the webhook loader. They share the type of the routing codes, so one error shape serves
// every config file.
const (
	// CodeWebhookInvalid is a value that breaks a rule of 03 section 10.2.
	CodeWebhookInvalid routing.Code = "webhook_invalid"
	// CodeWebhookSecretMissing is a secret_env that names a variable that is unset or too short.
	CodeWebhookSecretMissing routing.Code = "secret_missing"
)

// Limits of 03 section 10.2.
const (
	// MinWebhookSecretBytes is the least length of a recipient secret.
	MinWebhookSecretBytes = 32
	// MaxWebhookTimeout bounds the timeout of a recipient.
	MaxWebhookTimeout = 10 * time.Second
	// MinWebhookBodyBytes and MaxWebhookBodyBytes bound max_body_bytes.
	MinWebhookBodyBytes = 1 << 10
	MaxWebhookBodyBytes = 1 << 20
	// MaxWebhookAttempts bounds max_attempts.
	MaxWebhookAttempts = 20

	defaultWebhookTimeout      = 5 * time.Second
	defaultWebhookBodyBytes    = 64 << 10
	defaultWebhookMaxAttempts  = 12
	webhookRecipientIDPattern  = `^[a-z0-9-]{1,32}$`
	webhookSecretEnvPattern    = `^[A-Z][A-Z0-9_]*_(API_KEY|SECRET)$`
	webhookSecretEnvPatternDoc = "^[A-Z][A-Z0-9_]*_(API_KEY|SECRET)$"
)

// WebhookEventTypes are the event types a recipient may subscribe to (04 section 6).
var WebhookEventTypes = []string{
	"ticket.received", "ticket.classified", "ticket.auto_handled", "ticket.review_opened",
	"ticket.review_resolved", "ticket.cancelled", "attachment.quarantined",
}

var (
	recipientIDRe = regexp.MustCompile(webhookRecipientIDPattern)
	secretEnvRe   = regexp.MustCompile(webhookSecretEnvPattern)
)

// WebhookSecret is the HMAC key of a recipient. It prints as a placeholder in every format and in
// slog, so that it cannot reach a log or an error by accident.
type WebhookSecret string

// String implements fmt.Stringer.
func (WebhookSecret) String() string { return "[redacted]" }

// GoString implements fmt.GoStringer.
func (WebhookSecret) GoString() string { return "[redacted]" }

// Format implements fmt.Formatter: every verb prints the placeholder.
func (WebhookSecret) Format(f fmt.State, _ rune) { _, _ = io.WriteString(f, "[redacted]") }

// Reveal returns the secret bytes; only the composition root hands them to the sender.
func (s WebhookSecret) Reveal() []byte { return []byte(s) }

// WebhookRecipient is one validated entry of webhooks.json.
type WebhookRecipient struct {
	ID           string
	URL          string
	SecretEnv    string
	Secret       WebhookSecret
	Events       []string
	Timeout      time.Duration
	MaxBodyBytes int
	MaxAttempts  int
	Enabled      bool
	AllowPrivate bool
}

// Subscribes reports whether the recipient takes events of the type.
func (r WebhookRecipient) Subscribes(eventType string) bool {
	return slices.Contains(r.Events, eventType)
}

// Webhooks is the validated content of webhooks.json.
type Webhooks struct {
	Recipients []WebhookRecipient
	SHA256     [sha256.Size]byte
}

// Recipient returns the recipient with the id.
func (w Webhooks) Recipient(id string) (WebhookRecipient, bool) {
	for _, r := range w.Recipients {
		if r.ID == id {
			return r, true
		}
	}
	return WebhookRecipient{}, false
}

// WebhookErrors is the list of problems of webhooks.json, each with a JSON path and a code.
type WebhookErrors []routing.Error

// Error implements error.
func (es WebhookErrors) Error() string {
	parts := make([]string, len(es))
	for i, e := range es {
		parts[i] = e.Error()
	}
	return "invalid webhooks configuration: " + strings.Join(parts, "; ")
}

// Contains reports whether the list has an error with the code at the path.
func (es WebhookErrors) Contains(code routing.Code, path string) bool {
	return routing.Errors(es).Contains(code, path)
}

func webhookErrors(list []routing.Error) error {
	if len(list) == 0 {
		return nil
	}
	return WebhookErrors(list)
}

// The JSON shape of config/webhooks.json (03 section 10.2). Pointers mark keys with a default.

type webhooksFile struct {
	Recipients []recipientFile `json:"recipients"`
}

type recipientFile struct {
	ID                  string   `json:"id"`
	URL                 string   `json:"url"`
	SecretEnv           string   `json:"secret_env"`
	Events              []string `json:"events"`
	Timeout             *string  `json:"timeout"`
	MaxBodyBytes        *int     `json:"max_body_bytes"`
	MaxAttempts         *int     `json:"max_attempts"`
	Enabled             *bool    `json:"enabled"`
	AllowPrivateNetwork *bool    `json:"allow_private_network"`
}

// LoadWebhooks reads the recipients file, parses it and validates it (03 section 10.2). secrets
// reads the value of each secret_env of an enabled recipient; allowPrivate is TT_WEBHOOK_ALLOW_PRIVATE.
// Errors are WebhookErrors with the JSON path of every problem; they never contain a secret value.
func LoadWebhooks(path string, secrets SecretLookup, allowPrivate bool) (Webhooks, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Webhooks{}, fmt.Errorf("read webhooks file %s: %w", path, err)
	}
	return ParseWebhooks(data, secrets, allowPrivate)
}

// ParseWebhooks parses and validates the contents of a recipients file.
func ParseWebhooks(data []byte, secrets SecretLookup, allowPrivate bool) (Webhooks, error) {
	var generic any
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	if err := dec.Decode(&generic); err != nil {
		return Webhooks{}, webhookErrors([]routing.Error{{Code: routing.CodeInvalidJSON, Path: "$", Message: jsonProblem(err)}})
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return Webhooks{}, webhookErrors([]routing.Error{{
			Code: routing.CodeInvalidJSON, Path: "$", Message: "unexpected data after the JSON document",
		}})
	}
	var problems []routing.Error
	unknownFields(&problems, "", generic, reflect.TypeFor[webhooksFile]())
	if len(problems) > 0 {
		return Webhooks{}, webhookErrors(problems)
	}

	var file webhooksFile
	strict := json.NewDecoder(bytes.NewReader(data))
	strict.DisallowUnknownFields()
	if err := strict.Decode(&file); err != nil {
		var typeErr *json.UnmarshalTypeError
		if errors.As(err, &typeErr) {
			return Webhooks{}, webhookErrors([]routing.Error{{
				Code: routing.CodeInvalidValue, Path: typeErr.Field, Message: fmt.Sprintf("expected %s", typeErr.Type),
			}})
		}
		return Webhooks{}, webhookErrors([]routing.Error{{Code: routing.CodeInvalidJSON, Path: "$", Message: jsonProblem(err)}})
	}

	out := Webhooks{SHA256: sha256.Sum256(data)}
	seen := map[string]bool{}
	for i, rf := range file.Recipients {
		base := fmt.Sprintf("recipients[%d]", i)
		r := rf.build(base, &problems, secrets, allowPrivate)
		if r.ID != "" {
			if seen[r.ID] {
				problems = append(problems, routing.Error{Code: CodeWebhookInvalid, Path: base + ".id", Message: "duplicate recipient id"})
			}
			seen[r.ID] = true
		}
		out.Recipients = append(out.Recipients, r)
	}
	if len(problems) > 0 {
		return Webhooks{}, webhookErrors(problems)
	}
	return out, nil
}

func (rf recipientFile) build(base string, problems *[]routing.Error, secrets SecretLookup, allowPrivate bool) WebhookRecipient {
	bad := func(field, msg string) {
		*problems = append(*problems, routing.Error{Code: CodeWebhookInvalid, Path: base + "." + field, Message: msg})
	}
	r := WebhookRecipient{
		ID: rf.ID, URL: rf.URL, SecretEnv: rf.SecretEnv, Events: rf.Events,
		Timeout: defaultWebhookTimeout, MaxBodyBytes: defaultWebhookBodyBytes, MaxAttempts: defaultWebhookMaxAttempts,
		Enabled: true,
	}
	if rf.Enabled != nil {
		r.Enabled = *rf.Enabled
	}
	if rf.AllowPrivateNetwork != nil {
		r.AllowPrivate = *rf.AllowPrivateNetwork
	}

	if !recipientIDRe.MatchString(rf.ID) {
		bad("id", "must match "+webhookRecipientIDPattern)
	}
	if r.AllowPrivate && !allowPrivate {
		bad("allow_private_network", "true needs TT_WEBHOOK_ALLOW_PRIVATE=true (local development and tests only)")
	}
	privateOK := r.AllowPrivate && allowPrivate
	rf.checkURL(base, problems, privateOK)

	if !secretEnvRe.MatchString(rf.SecretEnv) {
		bad("secret_env", "must match "+webhookSecretEnvPatternDoc)
	} else if r.Enabled {
		value, ok := "", false
		if secrets != nil {
			value, ok = secrets(rf.SecretEnv)
		}
		switch {
		case !ok || value == "":
			*problems = append(*problems, routing.Error{
				Code: CodeWebhookSecretMissing, Path: base + ".secret_env", Message: "the variable is not set in the environment",
			})
		case len(value) < MinWebhookSecretBytes:
			*problems = append(*problems, routing.Error{
				Code: CodeWebhookSecretMissing, Path: base + ".secret_env",
				Message: fmt.Sprintf("the secret must be at least %d bytes", MinWebhookSecretBytes),
			})
		default:
			r.Secret = WebhookSecret(value)
		}
	}

	if len(rf.Events) == 0 {
		bad("events", "must name at least one event type")
	}
	for j, ev := range rf.Events {
		if !slices.Contains(WebhookEventTypes, ev) {
			*problems = append(*problems, routing.Error{
				Code: CodeWebhookInvalid, Path: fmt.Sprintf("%s.events[%d]", base, j), Message: "unknown event type",
			})
		}
	}

	if rf.Timeout != nil {
		d, err := time.ParseDuration(*rf.Timeout)
		switch {
		case err != nil:
			*problems = append(*problems, routing.Error{
				Code: routing.CodeInvalidDuration, Path: base + ".timeout", Message: `must be a Go duration string such as "5s"`,
			})
		case d <= 0 || d > MaxWebhookTimeout:
			bad("timeout", fmt.Sprintf("must be above 0 and at most %s", MaxWebhookTimeout))
		default:
			r.Timeout = d
		}
	}
	if rf.MaxBodyBytes != nil {
		if *rf.MaxBodyBytes < MinWebhookBodyBytes || *rf.MaxBodyBytes > MaxWebhookBodyBytes {
			bad("max_body_bytes", fmt.Sprintf("must be between %d and %d", MinWebhookBodyBytes, MaxWebhookBodyBytes))
		} else {
			r.MaxBodyBytes = *rf.MaxBodyBytes
		}
	}
	if rf.MaxAttempts != nil {
		if *rf.MaxAttempts < 1 || *rf.MaxAttempts > MaxWebhookAttempts {
			bad("max_attempts", fmt.Sprintf("must be between 1 and %d", MaxWebhookAttempts))
		} else {
			r.MaxAttempts = *rf.MaxAttempts
		}
	}
	return r
}

// checkURL applies the url rules of 03 section 10.2: absolute https without userinfo and fragment
// (http only for a private-network recipient), and no literal IP host in a forbidden range.
func (rf recipientFile) checkURL(base string, problems *[]routing.Error, privateOK bool) {
	bad := func(msg string) {
		*problems = append(*problems, routing.Error{Code: CodeWebhookInvalid, Path: base + ".url", Message: msg})
	}
	u, err := url.Parse(rf.URL)
	switch {
	case err != nil || u.Host == "" || u.Hostname() == "":
		bad("must be an absolute URL with a host")
		return
	case u.User != nil:
		bad("must not contain user information")
	case u.Fragment != "" || strings.Contains(rf.URL, "#"):
		bad("must not contain a fragment")
	}
	switch u.Scheme {
	case "https":
	case "http":
		if !privateOK {
			bad("http is allowed only with allow_private_network and TT_WEBHOOK_ALLOW_PRIVATE=true; use https")
		}
	default:
		bad("the scheme must be https")
		return
	}
	if addr, err := netip.ParseAddr(u.Hostname()); err == nil && !privateOK && webhookaddr.Forbidden(addr) {
		bad("the host is an address in a forbidden range (loopback, private, link-local, reserved)")
	}
}

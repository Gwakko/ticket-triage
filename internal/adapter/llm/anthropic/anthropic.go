// Package anthropic is the Anthropic adapter of the LLM ports (03 sections 6, 6.1, 6.8, 6.9). It
// implements port.TextAnalyzer and port.ImageAnalyzer on the Messages API and port.ModelVerifier on
// the Models API, using github.com/anthropics/anthropic-sdk-go/v2.
//
// The model id, effort and max_tokens come only from the route; this package knows no model id.
// A request carries exactly: model, max_tokens, system (with cache_control), messages and
// output_config (effort, format). It never sends thinking, temperature, top_p, top_k, an assistant
// prefill, tool_choice or server-side fallbacks (00 section 3.2). SDK retries are off: retries are
// made by llm/resilient (03 section 6.2).
package anthropic

import (
	"errors"
	"net/http"
	"time"

	sdk "github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/option"

	"github.com/Gwakko/ticket-triage/internal/usecase/routing"
)

// Kind is the adapter kind in routing.json ("adapter": "anthropic").
const Kind = "anthropic"

// DefaultName is the provider instance name used when Config.Name is empty.
const DefaultName = "anthropic"

// defaultRequestTimeout is the SDK-side upper bound of one request. The per-attempt deadline of the
// route (a context deadline from llm/resilient) is always shorter; this bound only keeps the SDK
// from refusing a large max_tokens as "streaming required" (its default timeout estimate).
const defaultRequestTimeout = 10 * time.Minute

// Spec describes the adapter for the routing AdapterCatalog (V2, V5, V9): the capabilities a model
// of this adapter may declare and the route parameters it accepts. There is no sampling capability
// and no temperature parameter, so temperature on an Anthropic route is param_unsupported (EC-125).
func Spec() routing.AdapterSpec {
	return routing.AdapterSpec{
		Capabilities: []routing.Capability{
			routing.CapText, routing.CapVision, routing.CapStructuredOutput, routing.CapEffort,
		},
		RouteParams:      []string{routing.ParamEffort},
		ExtraKeys:        nil,
		RequiresAPIKey:   true,
		SupportsEndpoint: true,
	}
}

// Config creates one provider instance.
type Config struct {
	// Name is the provider instance name (Provider of every response); default DefaultName.
	Name string
	// APIKey is the API key. It is never logged and never part of an error.
	APIKey string
	// Endpoint is an optional base URL ("providers.<n>.endpoint"); empty is the production API.
	Endpoint string
	// HTTPClient is optional (tests); default is a client without its own timeout, the context rules.
	HTTPClient *http.Client
	// RequestTimeout bounds one request inside the SDK; default 10 minutes.
	RequestTimeout time.Duration
}

// Client is one provider instance. It is safe for concurrent use.
type Client struct {
	name    string
	api     sdk.Client
	timeout time.Duration
}

// New creates a client. The environment is not consulted: the SDK's own environment and profile
// autoload is switched off, the key comes from Config only.
func New(cfg Config) (*Client, error) {
	if cfg.APIKey == "" {
		return nil, errors.New("anthropic: api key is empty")
	}
	name := cfg.Name
	if name == "" {
		name = DefaultName
	}
	timeout := cfg.RequestTimeout
	if timeout <= 0 {
		timeout = defaultRequestTimeout
	}
	hc := cfg.HTTPClient
	if hc == nil {
		hc = &http.Client{}
	}
	opts := []option.RequestOption{
		option.WithoutEnvironmentDefaults(),
		option.WithAPIKey(cfg.APIKey),
		option.WithHTTPClient(hc),
		option.WithMaxRetries(0),
	}
	if cfg.Endpoint != "" {
		opts = append(opts, option.WithBaseURL(cfg.Endpoint))
	}
	return &Client{name: name, api: sdk.NewClient(opts...), timeout: timeout}, nil
}

// Name returns the provider instance name.
func (c *Client) Name() string { return c.name }

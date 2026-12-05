// Package fake is the deterministic LLM provider adapter without network (03 section 9). It
// implements port.TextAnalyzer and port.ImageAnalyzer in three modes: script (Go API), fixture
// (a directory or a map keyed by response key) and rules (keywords, images always safe). One
// process may hold several instances (fake, fake_alt, fake_down); each has its own step cursors,
// counters and recorded calls.
package fake

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"time"

	"github.com/Gwakko/ticket-triage/internal/usecase/port"
	"github.com/Gwakko/ticket-triage/internal/usecase/routing"
)

// Kind is the adapter kind in routing.json ("adapter": "fake").
const Kind = "fake"

// Keys of provider "extra" the adapter understands.
const (
	ExtraFixturesDir = "fixtures_dir"
	ExtraFailAll     = "fail_all"
	ExtraDenyVision  = "deny_vision"
)

// Spec describes the adapter for the routing AdapterCatalog (what the composition root registers).
func Spec() routing.AdapterSpec {
	return routing.AdapterSpec{
		Capabilities: []routing.Capability{
			routing.CapText, routing.CapVision, routing.CapStructuredOutput, routing.CapEffort, routing.CapSampling,
		},
		RouteParams:      []string{routing.ParamEffort, routing.ParamTemperature},
		ExtraKeys:        []string{ExtraFixturesDir, ExtraFailAll, ExtraDenyVision},
		RequiresAPIKey:   false,
		SupportsEndpoint: false,
	}
}

// Mode is where a client takes answers from.
type Mode string

// Modes.
const (
	ModeScript  Mode = "script"
	ModeFixture Mode = "fixture"
	ModeRules   Mode = "rules"
)

// failAllKinds are the values of extra.fail_all (03 section 9).
var failAllKinds = map[string]bool{"overloaded": true, "server_error": true, "timeout": true, "client_error": true}

// Config creates one provider instance.
type Config struct {
	// Name is the provider instance name (Provider of every response); default "fake".
	Name string
	// Mode is inferred when empty: Script set -> script, Fixtures or FixturesDir set -> fixture,
	// otherwise rules.
	Mode Mode
	// Script holds the steps of script mode.
	Script Script
	// Fixtures is a fixture map (fixture mode), merged over the files of FixturesDir.
	Fixtures Script
	// FixturesDir is a directory read by LoadFixtures (fixture mode).
	FixturesDir string
	// FailAll makes every call fail with this kind (overloaded, server_error, timeout, client_error).
	FailAll string
	// DenyVision makes every image call return ErrCapabilityUnsupported.
	DenyVision bool
}

// ConfigFromExtra builds a Config from the "extra" of a routing provider; defaultFixturesDir is
// TT_FAKE_FIXTURES_DIR. A fixtures directory selects fixture mode, otherwise the mode is rules.
func ConfigFromExtra(name string, extra map[string]string, defaultFixturesDir string) (Config, error) {
	cfg := Config{Name: name, FixturesDir: defaultFixturesDir}
	for k, v := range extra {
		switch k {
		case ExtraFixturesDir:
			cfg.FixturesDir = v
		case ExtraFailAll:
			cfg.FailAll = v
		case ExtraDenyVision:
			b, err := strconv.ParseBool(v)
			if err != nil {
				return Config{}, fmt.Errorf("fake: extra.%s must be true or false", ExtraDenyVision)
			}
			cfg.DenyVision = b
		default:
			return Config{}, fmt.Errorf("fake: unknown extra key %q", k)
		}
	}
	return cfg, nil
}

// Stats are the concurrency counters of a provider instance or a route label.
type Stats struct {
	// Current is the number of calls in flight now.
	Current int
	// Max is the largest number of calls that were in flight at the same time.
	Max int
	// Total is the number of calls started.
	Total int
}

// Call is one received request, recorded for assertions in tests. Byte slices are shared with the
// caller and must not be modified.
type Call struct {
	// Route is the route label given by WithRoute (empty when none).
	Route string
	Model string
	// Image is true for an image call.
	Image bool
	// Key is the response key computed from the request.
	Key string
	// Request is the text part of the request (for an image call, the embedded one).
	Request port.TextRequest
	// ImageInput is set for an image call.
	ImageInput *port.ImageInput
	// MaxTokens is the effective output limit: the request value, else the route's max_tokens.
	MaxTokens int
}

// NoResponseError is the cause of the client_error returned when script or fixtures have no
// answer for a key. Its text is "fake: no response for key <hex>".
type NoResponseError struct{ Key string }

// Error implements error.
func (e *NoResponseError) Error() string { return "fake: no response for key " + e.Key }

// Client is one fake provider instance.
type Client struct {
	name       string
	mode       Mode
	steps      Script
	failAll    string
	denyVision bool

	mu       sync.Mutex
	cursors  map[string]int
	calls    []Call
	provider Stats
	routes   map[string]*Stats
	seq      int

	listing    map[string]ModelListing
	listingErr error
}

// New creates a provider instance.
func New(cfg Config) (*Client, error) {
	c := &Client{
		name: cfg.Name, mode: cfg.Mode, failAll: cfg.FailAll, denyVision: cfg.DenyVision,
		cursors: map[string]int{}, routes: map[string]*Stats{},
	}
	if c.name == "" {
		c.name = Kind
	}
	if c.failAll != "" && !failAllKinds[c.failAll] {
		return nil, fmt.Errorf("fake: unsupported fail_all %q", c.failAll)
	}
	if c.mode == "" {
		switch {
		case cfg.Script != nil:
			c.mode = ModeScript
		case cfg.Fixtures != nil || cfg.FixturesDir != "":
			c.mode = ModeFixture
		default:
			c.mode = ModeRules
		}
	}
	switch c.mode {
	case ModeScript:
		c.steps = cfg.Script
	case ModeFixture:
		c.steps = Script{}
		if cfg.FixturesDir != "" {
			dir, err := LoadFixtures(cfg.FixturesDir)
			if err != nil {
				return nil, err
			}
			for k, v := range dir {
				c.steps[k] = v
			}
		}
		for k, v := range cfg.Fixtures {
			c.steps[k] = v
		}
	case ModeRules:
	default:
		return nil, fmt.Errorf("fake: unknown mode %q", c.mode)
	}
	if err := validateScript(c.steps); err != nil {
		return nil, err
	}
	return c, nil
}

// Name returns the provider instance name.
func (c *Client) Name() string { return c.name }

// Mode returns the mode of the client.
func (c *Client) Mode() Mode { return c.mode }

// AnalyzerOption configures an analyzer.
type AnalyzerOption func(*analyzer)

// WithRoute labels the analyzer with a route id, for the per-route counters and recorded calls.
func WithRoute(label string) AnalyzerOption { return func(a *analyzer) { a.route = label } }

// TextAnalyzer returns the text analyzer of a model. The caller creates it only for models with
// the text capability.
func (c *Client) TextAnalyzer(model string, params routing.Params, opts ...AnalyzerOption) port.TextAnalyzer {
	return c.newAnalyzer(model, params, opts)
}

// ImageAnalyzer returns the image analyzer of a model. The caller creates it only for models with
// the vision capability; DenyVision still makes calls fail at run time.
func (c *Client) ImageAnalyzer(model string, params routing.Params, opts ...AnalyzerOption) port.ImageAnalyzer {
	return c.newAnalyzer(model, params, opts)
}

func (c *Client) newAnalyzer(model string, params routing.Params, opts []AnalyzerOption) *analyzer {
	a := &analyzer{c: c, model: model, params: params}
	for _, o := range opts {
		o(a)
	}
	return a
}

// Calls returns the recorded requests in order of arrival.
func (c *Client) Calls() []Call {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]Call(nil), c.calls...)
}

// SetSteps registers the steps answering a response key and restarts the cursor of that key. It is
// how the eval harness loads the fixtures of one example into a client in fixture mode, after the
// key is known from the request (03 section 9).
func (c *Client) SetSteps(key string, steps []Step) error {
	if c.mode != ModeFixture {
		return fmt.Errorf("fake: SetSteps needs fixture mode, the client is in %s mode", c.mode)
	}
	if err := validateScript(Script{key: steps}); err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.steps[key] = append([]Step(nil), steps...)
	delete(c.cursors, key)
	return nil
}

// ResetCalls forgets the recorded requests (counters and step cursors stay).
func (c *Client) ResetCalls() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls = nil
}

// ProviderStats returns the concurrency counters of the whole instance.
func (c *Client) ProviderStats() Stats {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.provider
}

// RouteStats returns the concurrency counters of a route label.
func (c *Client) RouteStats(label string) Stats {
	c.mu.Lock()
	defer c.mu.Unlock()
	if s, ok := c.routes[label]; ok {
		return *s
	}
	return Stats{}
}

type analyzer struct {
	c      *Client
	model  string
	route  string
	params routing.Params
}

// AnalyzeText implements port.TextAnalyzer.
func (a *analyzer) AnalyzeText(ctx context.Context, req port.TextRequest) (port.ModelResponse, error) {
	return a.c.call(ctx, a, req, nil)
}

// AnalyzeImage implements port.ImageAnalyzer.
func (a *analyzer) AnalyzeImage(ctx context.Context, req port.ImageRequest) (port.ModelResponse, error) {
	return a.c.call(ctx, a, req.TextRequest, &req.Image)
}

func (c *Client) call(ctx context.Context, a *analyzer, req port.TextRequest, img *port.ImageInput) (port.ModelResponse, error) {
	key := TextKey(req)
	if img != nil {
		key = ImageKey(port.ImageRequest{TextRequest: req, Image: *img})
	}
	maxTokens := req.MaxOutputTokens
	if maxTokens == 0 {
		maxTokens = a.params.MaxTokens
	}
	leave := c.enter(a, Call{
		Route: a.route, Model: a.model, Image: img != nil, Key: key, Request: req, ImageInput: img, MaxTokens: maxTokens,
	})
	defer leave()

	if err := ctx.Err(); err != nil {
		return port.ModelResponse{}, ctxError(err)
	}
	if img != nil && c.denyVision {
		return port.ModelResponse{}, &port.LLMError{Kind: port.KindCapabilityUnsupported, Err: port.ErrCapabilityUnsupported}
	}
	if c.failAll != "" {
		return port.ModelResponse{}, injected(Step{Error: c.failAll})
	}
	if c.mode == ModeRules {
		return c.respond(a, req, Step{Body: rulesBody(req)})
	}
	step, ok := c.nextStep(key)
	if !ok {
		return port.ModelResponse{}, &port.LLMError{
			Kind: port.KindClientError, HTTPStatus: 400, Err: &NoResponseError{Key: key},
		}
	}
	switch {
	case step.Error != "":
		return port.ModelResponse{}, injected(step)
	case step.BlockUntilCancelled:
		<-ctx.Done()
		return port.ModelResponse{}, ctxError(ctx.Err())
	case step.Wait != nil:
		select {
		case <-step.Wait:
		case <-ctx.Done():
			return port.ModelResponse{}, ctxError(ctx.Err())
		}
	}
	return c.respond(a, req, step)
}

func rulesBody(req port.TextRequest) []byte {
	switch stepOf(req) {
	case StepAdultCheck:
		return rulesAdultCheck()
	case StepImage:
		return rulesImage()
	}
	return rulesClassification(req.UserText)
}

// enter records the call, raises the counters and returns the function that lowers them.
func (c *Client) enter(a *analyzer, call Call) func() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls = append(c.calls, call)
	rs := c.routes[a.route]
	if rs == nil {
		rs = &Stats{}
		c.routes[a.route] = rs
	}
	for _, s := range []*Stats{&c.provider, rs} {
		s.Current++
		s.Total++
		s.Max = max(s.Max, s.Current)
	}
	return func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		c.provider.Current--
		rs.Current--
	}
}

// nextStep returns the step for the key: steps bound to other instances are skipped, consecutive
// calls take consecutive steps, the last one repeats.
func (c *Client) nextStep(key string) (Step, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	var own []Step
	for _, s := range c.steps[key] {
		if s.Provider == "" || s.Provider == c.name {
			own = append(own, s)
		}
	}
	if len(own) == 0 {
		return Step{}, false
	}
	i := c.cursors[key]
	c.cursors[key] = i + 1
	return own[min(i, len(own)-1)], true
}

func (c *Client) respond(a *analyzer, req port.TextRequest, st Step) (port.ModelResponse, error) {
	body := []byte(st.Raw)
	if len(st.Body) > 0 {
		body = append([]byte(nil), st.Body...)
	}
	stop := port.StopReason(st.StopReason)
	if stop == "" {
		stop = port.StopEndTurn
	}
	usage := port.Usage{Input: ceilDiv(len(req.UserText), 3) + 100, Output: ceilDiv(len(body), 3)}
	if st.Usage != nil {
		usage = port.Usage{Input: st.Usage.Input, Output: st.Usage.Output, CacheRead: st.Usage.CacheRead}
	}
	c.mu.Lock()
	c.seq++
	id := fmt.Sprintf("fake-%s-%d", c.name, c.seq)
	c.mu.Unlock()
	return port.ModelResponse{
		Body: body, StopReason: stop, Provider: c.name, ModelID: a.model, Usage: usage, ProviderRequestID: id,
	}, nil
}

func ceilDiv(n, d int) int { return (n + d - 1) / d }

// injected maps an error step to an *port.LLMError with the status and breaker scope of 03 section 6.1.
func injected(st Step) error {
	e := &port.LLMError{
		Kind: port.LLMErrorKind(st.Error), RetryAfter: time.Duration(st.RetryAfterS) * time.Second,
		Err: fmt.Errorf("fake: injected %s", st.Error),
	}
	switch e.Kind {
	case port.KindTimeout:
		e.Scope = port.ScopeBoth
	case port.KindNetworkError:
		e.Scope = port.ScopeProvider
	case port.KindRateLimited:
		e.HTTPStatus = 429
	case port.KindServerError:
		e.HTTPStatus, e.Scope = 500, port.ScopeBoth
	case port.KindOverloaded:
		e.HTTPStatus, e.Scope = 529, port.ScopeBoth
	case port.KindAuthError:
		e.HTTPStatus, e.Scope = 401, port.ScopeProvider
	case port.KindClientError:
		e.HTTPStatus = 400
	}
	return e
}

// ctxError classifies a finished context like a real adapter: the route timeout is a timeout,
// anything else is a cancellation.
func ctxError(err error) error {
	if errors.Is(err, context.DeadlineExceeded) {
		return &port.LLMError{Kind: port.KindTimeout, Scope: port.ScopeBoth, Err: err}
	}
	return &port.LLMError{Kind: port.KindCancelled, Err: err}
}

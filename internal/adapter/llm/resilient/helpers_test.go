package resilient_test

import (
	"context"
	"errors"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/Gwakko/ticket-triage/internal/adapter/llm/fake"
	"github.com/Gwakko/ticket-triage/internal/adapter/llm/resilient"
	"github.com/Gwakko/ticket-triage/internal/domain/resultmeta"
	"github.com/Gwakko/ticket-triage/internal/testkit"
	"github.com/Gwakko/ticket-triage/internal/usecase/port"
	"github.com/Gwakko/ticket-triage/internal/usecase/routing"
)

const okBody = `{"category":"delivery"}`

var t0 = time.Date(2100, 12, 4, 9, 0, 0, 0, time.UTC) // far future: real context deadlines built from it never expire

// textReq builds a request; the text selects the response key of the fake.
func textReq(text string) port.TextRequest {
	return port.TextRequest{
		SystemPrompt: "system", SchemaName: "classification.v1", UserText: text,
		Trace: port.CallTrace{Stage: "ticket_classify", Tier: resultmeta.TierFast, Log: &port.CallLog{}},
	}
}

func okStep() fake.Step { return fake.Step{StopReason: "end_turn", Body: []byte(okBody)} }

func errStep(kind string) fake.Step { return fake.Step{Error: kind} }

// script answers requests of the given text with the steps, in order (the last repeats).
func script(text string, steps ...fake.Step) fake.Script {
	return fake.Script{fake.TextKey(textReq(text)): steps}
}

func provider(name string, maxInflight, failures int, open, openMax time.Duration) routing.Provider {
	return routing.Provider{
		Name: name, Adapter: "fake", MaxInflight: maxInflight,
		Breaker: routing.Breaker{Failures: failures, Open: open, OpenMax: openMax},
	}
}

func route(id string, p routing.Provider) routing.Route {
	return routing.Route{
		ID: resultmeta.RouteID(id), Provider: p.Name, Model: "fake-fast", Timeout: 60 * time.Second, Retries: 1,
		Params: routing.Params{MaxTokens: 100},
	}
}

// env is one provider instance (one fake client, one provider guard) on a fake clock.
type env struct {
	t     *testing.T
	clock *testkit.FakeClock
	fk    *fake.Client
	prov  routing.Provider
	pg    *resilient.ProviderGuard

	mu     sync.Mutex
	sleeps []time.Duration
}

func newEnv(t *testing.T, p routing.Provider, sc fake.Script) *env {
	t.Helper()
	fk, err := fake.New(fake.Config{Name: p.Name, Script: sc})
	require.NoError(t, err)
	clock := testkit.NewFakeClock(t0)
	return &env{t: t, clock: clock, fk: fk, prov: p, pg: resilient.NewProviderGuard(p, clock)}
}

// sleep is the injected pause: it records the duration and moves the fake clock.
func (e *env) sleep(ctx context.Context, d time.Duration) error {
	e.mu.Lock()
	e.sleeps = append(e.sleeps, d)
	e.mu.Unlock()
	e.clock.Advance(d)
	return ctx.Err()
}

func (e *env) pauses() []time.Duration {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]time.Duration(nil), e.sleeps...)
}

type fixedRandom float64

func (r fixedRandom) Float64() float64 { return float64(r) }

// routeEnv is a decorated route.
type routeEnv struct {
	Guard *resilient.RouteGuard
	A     port.TextAnalyzer
}

func (e *env) route(r routing.Route, opts ...resilient.Option) routeEnv {
	return e.wrap(r, e.fk.TextAnalyzer(r.Model, r.Params, fake.WithRoute(string(r.ID))), opts...)
}

func (e *env) wrap(r routing.Route, inner port.TextAnalyzer, opts ...resilient.Option) routeEnv {
	g := resilient.NewRouteGuard(r, e.prov, e.clock)
	opts = append([]resilient.Option{resilient.WithSleep(e.sleep), resilient.WithRandom(fixedRandom(0.5))}, opts...)
	return routeEnv{Guard: g, A: resilient.WrapText(inner, g, e.pg, e.clock, opts...)}
}

func (r routeEnv) call(text string) (port.ModelResponse, []port.CallEvent, error) {
	req := textReq(text)
	resp, err := r.A.AnalyzeText(context.Background(), req)
	return resp, req.Trace.Log.Events(), err
}

// stub is an analyzer returning scripted results, for errors the fake cannot produce.
type stub struct {
	mu    sync.Mutex
	errs  []error
	calls int
}

func (s *stub) AnalyzeText(context.Context, port.TextRequest) (port.ModelResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	i := min(s.calls, len(s.errs)-1)
	s.calls++
	if s.errs[i] != nil {
		return port.ModelResponse{}, s.errs[i]
	}
	return port.ModelResponse{Body: []byte(okBody), StopReason: port.StopEndTurn, Provider: "stub"}, nil
}

func (s *stub) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls
}

func llmErr(kind port.LLMErrorKind, status int, scope port.Scope) error {
	return &port.LLMError{Kind: kind, HTTPStatus: status, Scope: scope, Err: errors.New("stub")}
}

// waitFor yields until cond holds; it never sleeps.
func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	for range 20_000_000 {
		if cond() {
			return
		}
		runtime.Gosched()
	}
	t.Fatal("condition not reached")
}

func requireKind(t *testing.T, err error, kind port.LLMErrorKind) {
	t.Helper()
	_ = kindOf(t, err, kind)
}

func kindOf(t *testing.T, err error, kind port.LLMErrorKind) *port.LLMError {
	t.Helper()
	var le *port.LLMError
	require.ErrorAs(t, err, &le)
	require.Equal(t, kind, le.Kind)
	return le
}

func requireOpen(t *testing.T, err error, scope port.Scope) {
	t.Helper()
	_ = openOf(t, err, scope)
}

func openOf(t *testing.T, err error, scope port.Scope) port.ErrCircuitOpen {
	t.Helper()
	var co port.ErrCircuitOpen
	require.ErrorAs(t, err, &co)
	require.Equal(t, scope, co.Scope)
	return co
}

func outcomes(evs []port.CallEvent) []port.CallOutcome {
	var out []port.CallOutcome
	for _, e := range evs {
		out = append(out, e.Outcome)
	}
	return out
}

type routingBreaker = routing.Breaker

type routingRoute = routing.Route

package processticket_test

import (
	"bytes"
	"context"
	"log/slog"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/Gwakko/ticket-triage/internal/adapter/injection"
	"github.com/Gwakko/ticket-triage/internal/adapter/llm/fake"
	"github.com/Gwakko/ticket-triage/internal/adapter/llm/registry"
	"github.com/Gwakko/ticket-triage/internal/adapter/llm/resilient"
	"github.com/Gwakko/ticket-triage/internal/adapter/pii"
	"github.com/Gwakko/ticket-triage/internal/domain/resultmeta"
	"github.com/Gwakko/ticket-triage/internal/testkit"
	"github.com/Gwakko/ticket-triage/internal/testkit/memstore"
	"github.com/Gwakko/ticket-triage/internal/usecase/port"
	"github.com/Gwakko/ticket-triage/internal/usecase/processticket"
	"github.com/Gwakko/ticket-triage/internal/usecase/routing"
	"github.com/Gwakko/ticket-triage/internal/usecase/triage"
)

var t0 = time.Date(2100, 12, 4, 9, 0, 0, 0, time.UTC)

const (
	routeFast = "fake.fast.classify"
	routeDown = "fake.down.classify"
	routeAlt  = "fake.alt.classify"

	// Distinctive ticket content: it must never reach a log line.
	secretSubject = "Zq-subject-9f3a"
	secretText    = "Zq-body-text-71bd where is my order A-100234, it is late"
)

// provSpec is one fake provider instance.
type provSpec struct {
	name    string
	failAll string
	breaker routing.Breaker
}

// routeSpec is one route.
type routeSpec struct {
	id       string
	provider string
	retries  int
	fallback []string
}

type llmSpec struct {
	providers []provSpec
	routes    []routeSpec
	classify  string
}

// llm is the fake LLM side: clients, the real resilient decorators and the registry.
type llm struct {
	clients map[string]*fake.Client
	reg     *registry.Registry
	rc      routing.Config
}

// healthy is one provider "fake" answering by its rules, one route.
func healthy() llmSpec {
	return llmSpec{
		providers: []provSpec{{name: "fake"}},
		routes:    []routeSpec{{id: routeFast, provider: "fake", retries: 3}},
		classify:  routeFast,
	}
}

func newLLM(t *testing.T, clock *testkit.FakeClock, s llmSpec) *llm {
	t.Helper()
	l := &llm{clients: map[string]*fake.Client{}}
	rc := routing.Config{
		RoutingVersion: "r1",
		Providers:      map[string]routing.Provider{},
		Routes:         map[routing.RouteID]routing.Route{},
		Stages:         map[routing.Stage]*routing.RouteID{},
	}
	guards := map[string]*resilient.ProviderGuard{}
	for _, p := range s.providers {
		br := p.breaker
		if br.Failures == 0 {
			br = routing.Breaker{Failures: 5, Open: 30 * time.Second, OpenMax: 5 * time.Minute}
		}
		rp := routing.Provider{Name: p.name, Adapter: "fake", MaxInflight: 4, Breaker: br}
		rc.Providers[p.name] = rp
		c, err := fake.New(fake.Config{Name: p.name, FailAll: p.failAll})
		require.NoError(t, err)
		l.clients[p.name] = c
		guards[p.name] = resilient.NewProviderGuard(rp, clock)
	}
	var entries []registry.Entry
	for _, r := range s.routes {
		rt := routing.Route{
			ID: routing.RouteID(r.id), Provider: r.provider, Model: "fake-fast",
			Params: routing.Params{MaxTokens: 4096}, Timeout: 30 * time.Second, Retries: max(r.retries, 1),
		}
		for _, f := range r.fallback {
			rt.Fallback = append(rt.Fallback, routing.RouteID(f))
		}
		rc.Routes[rt.ID] = rt
		inner := l.clients[r.provider].TextAnalyzer("fake-fast", rt.Params, fake.WithRoute(r.id))
		wrapped := resilient.WrapText(inner, resilient.NewRouteGuard(rt, rc.Providers[r.provider], clock), guards[r.provider], clock,
			resilient.WithSleep(func(_ context.Context, d time.Duration) error { clock.Advance(d); return nil }))
		entries = append(entries, registry.Entry{Route: rt.ID, Text: wrapped})
	}
	rid := routing.RouteID(s.classify)
	rc.Stages[routing.StageTicketClassify] = &rid
	reg, err := registry.New(entries)
	require.NoError(t, err)
	l.reg, l.rc = reg, rc
	return l
}

// totalCalls is the number of provider calls over all clients.
func (l *llm) totalCalls() int {
	n := 0
	for _, c := range l.clients {
		n += len(c.Calls())
	}
	return n
}

// hookRegistry runs onText every time the use case asks the registry for a text analyzer, which
// happens right before an LLM call. Tests use it to change the world between the checks after the
// lease and the call.
type hookRegistry struct {
	port.AnalyzerRegistry
	onText func()
}

func (r hookRegistry) Text(route resultmeta.RouteID) (port.TextAnalyzer, error) {
	if r.onText != nil {
		r.onText()
	}
	return r.AnalyzerRegistry.Text(route)
}

// logs captures log lines.
type logs struct{ buf bytes.Buffer }

func (l *logs) logger() *slog.Logger {
	return slog.New(slog.NewTextHandler(&l.buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
}

func (l *logs) String() string { return l.buf.String() }

func newHandler(t *testing.T, tx port.TxRunner, clock port.Clock, reg port.AnalyzerRegistry, rc routing.Config, budget int, lg *logs) *processticket.Handler {
	t.Helper()
	h, err := processticket.New(processticket.Deps{
		Tx: tx, Clock: clock, IDs: memstore.IDs{}, Logger: lg.logger(),
		Config: processticket.Config{TokenBudget: budget},
		Triage: triage.Deps{Registry: reg, Routing: rc, Masker: pii.New(), Injection: injection.New(), Clock: clock},
	})
	require.NoError(t, err)
	return h
}

func outcomes(calls []port.LLMCall) []port.CallOutcome {
	out := make([]port.CallOutcome, 0, len(calls))
	for _, c := range calls {
		out = append(out, c.Outcome)
	}
	return out
}

func actions(entries []port.AuditEntry) []string {
	out := make([]string, 0, len(entries))
	for _, e := range entries {
		out = append(out, e.Action)
	}
	return out
}

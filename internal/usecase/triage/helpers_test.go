package triage_test

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/Gwakko/ticket-triage/internal/adapter/injection"
	"github.com/Gwakko/ticket-triage/internal/adapter/llm/fake"
	"github.com/Gwakko/ticket-triage/internal/adapter/llm/registry"
	"github.com/Gwakko/ticket-triage/internal/adapter/llm/resilient"
	"github.com/Gwakko/ticket-triage/internal/adapter/pii"
	"github.com/Gwakko/ticket-triage/internal/domain/policy"
	"github.com/Gwakko/ticket-triage/internal/domain/resultmeta"
	"github.com/Gwakko/ticket-triage/internal/prompts"
	"github.com/Gwakko/ticket-triage/internal/testkit"
	"github.com/Gwakko/ticket-triage/internal/usecase/port"
	"github.com/Gwakko/ticket-triage/internal/usecase/routing"
	"github.com/Gwakko/ticket-triage/internal/usecase/triage"
)

var t0 = time.Date(2100, 12, 4, 9, 0, 0, 0, time.UTC)

const (
	routeFast   = "fake.fast.classify"
	routeStrong = "fake.strong.classify"
	ticketText  = "Where is my order A-100234? It is late."
)

// provSpec is one provider instance.
type provSpec struct {
	name    string
	script  fake.Script
	failAll string
	breaker routing.Breaker
	// denyVision makes every image call fail with capability_unsupported (03 section 9).
	denyVision bool
}

// routeSpec is one route.
type routeSpec struct {
	id        string
	provider  string
	model     string
	maxTokens int
	budget    int
	retries   int
	fallback  []string
}

type spec struct {
	providers  []provSpec
	routes     []routeSpec
	classify   string
	escalate   string
	escalation bool
	decider    triage.EscalationDecider
	// unregistered routes are in the routing but have no analyzer in the registry.
	unregistered []string
	// Image stages: empty means the stage is off. imageAnalyze switches the image step on.
	imageAnalyze, imageEscalate, imageAdult string
	// policy is the policy of the image step; nil means imagePolicy().
	policy *policy.Config
	// cache is the image cache; nil switches it off.
	cache port.ImageAnalysisCache
}

// harness is the pipeline of the classification step on fake providers and a fake clock.
type harness struct {
	t       *testing.T
	clock   *testkit.FakeClock
	clients map[string]*fake.Client
	reg     *registry.Registry
	audit   *auditLog
	cl      *triage.Classifier
	img     *triage.ImageStep
	rc      routing.Config
	policy  policy.Config
	logs    *syncBuffer
}

// auditLog is the AuditRepo that keeps entries in memory.
type auditLog struct {
	mu      sync.Mutex
	entries []port.AuditEntry
}

func (a *auditLog) Append(_ context.Context, e port.AuditEntry) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.entries = append(a.entries, e)
	return nil
}

func (a *auditLog) fallbacks() []port.AuditEntry {
	a.mu.Lock()
	defer a.mu.Unlock()
	var out []port.AuditEntry
	for _, e := range a.entries {
		if e.Action == "llm.fallback_used" {
			out = append(out, e)
		}
	}
	return out
}

func newHarness(t *testing.T, s spec) *harness {
	t.Helper()
	clock := testkit.NewFakeClock(t0)
	h := &harness{t: t, clock: clock, clients: map[string]*fake.Client{}, audit: &auditLog{}}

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
		c, err := fake.New(fake.Config{Name: p.name, Script: p.script, FailAll: p.failAll, DenyVision: p.denyVision})
		require.NoError(t, err)
		h.clients[p.name] = c
		guards[p.name] = resilient.NewProviderGuard(rp, clock)
	}

	var entries []registry.Entry
	for _, r := range s.routes {
		model := r.model
		if model == "" {
			model = "fake-fast"
		}
		rt := routing.Route{
			ID: routing.RouteID(r.id), Provider: r.provider, Model: model,
			Params: routing.Params{MaxTokens: r.maxTokens}, Timeout: 30 * time.Second,
			Retries: max(r.retries, 1), TokenBudget: r.budget,
		}
		for _, f := range r.fallback {
			rt.Fallback = append(rt.Fallback, routing.RouteID(f))
		}
		rc.Routes[rt.ID] = rt
		inner := h.clients[r.provider].TextAnalyzer(model, rt.Params, fake.WithRoute(r.id))
		wrapped := resilient.WrapText(inner, resilient.NewRouteGuard(rt, rc.Providers[r.provider], clock), guards[r.provider], clock,
			resilient.WithSleep(func(_ context.Context, d time.Duration) error { clock.Advance(d); return nil }))
		innerImg := h.clients[r.provider].ImageAnalyzer(model, rt.Params, fake.WithRoute(r.id))
		wrappedImg := resilient.WrapImage(innerImg, resilient.NewRouteGuard(rt, rc.Providers[r.provider], clock), guards[r.provider], clock,
			resilient.WithSleep(func(_ context.Context, d time.Duration) error { clock.Advance(d); return nil }))
		if !slices.Contains(s.unregistered, r.id) {
			entries = append(entries, registry.Entry{Route: rt.ID, Text: wrapped, Image: wrappedImg})
		}
	}
	setStage := func(stage routing.Stage, id string) {
		if id == "" {
			rc.Stages[stage] = nil
			return
		}
		rid := routing.RouteID(id)
		rc.Stages[stage] = &rid
	}
	setStage(routing.StageTicketClassify, s.classify)
	setStage(routing.StageTicketEscalate, s.escalate)
	setStage(routing.StageImageAnalyze, s.imageAnalyze)
	setStage(routing.StageImageEscalate, s.imageEscalate)
	setStage(routing.StageImageAdultCheck, s.imageAdult)

	reg, err := registry.New(entries)
	require.NoError(t, err)
	h.reg = reg

	cl, err := triage.NewClassifier(triage.Deps{
		Registry: reg, Routing: rc, Masker: pii.New(), Injection: injection.New(),
		Clock: clock, Audit: h.audit,
		Config:         triage.Config{EscalationEnabled: s.escalation},
		ShouldEscalate: s.decider,
	})
	require.NoError(t, err)
	h.cl = cl
	h.rc = rc

	h.logs = &syncBuffer{}
	h.policy = imagePolicy()
	if s.policy != nil {
		h.policy = *s.policy
	}
	if s.imageAnalyze != "" {
		img, err := triage.NewImageStep(triage.ImageStepDeps{
			Registry: reg, Routing: rc, Masker: pii.New(), Cache: s.cache, Clock: clock, Audit: h.audit,
			Logger: slog.New(slog.NewTextHandler(h.logs, nil)), Policy: h.policy,
		})
		require.NoError(t, err)
		h.img = img
	}
	return h
}

// defaultSpec is the default fake routing: one fast route and one strong route of provider "fake".
func defaultSpec(script fake.Script) spec {
	return spec{
		providers:  []provSpec{{name: "fake", script: script}},
		routes:     []routeSpec{{id: routeFast, provider: "fake", maxTokens: 4096, retries: 3}, {id: routeStrong, provider: "fake", model: "fake-strong", maxTokens: 4096, retries: 3}},
		classify:   routeFast,
		escalate:   routeStrong,
		escalation: true,
	}
}

// userMessage is the user message of 03 section 4.4 for a ticket without images.
func userMessage(channel string, attachments int, subject, text string) string {
	return fmt.Sprintf("<meta channel=%q attachments=\"%d\"/>\n<subject>%s</subject>\n<ticket_text>\n%s\n</ticket_text>",
		channel, attachments, subject, text)
}

const subject = "Late order"

func ticketMessage() string { return userMessage("email", 0, subject, ticketText) }

// keyFor is the fake response key of the classify step for a tier and a message.
func keyFor(tier resultmeta.Tier, msg string) string {
	return fake.Key(fake.StepClassify, tier, prompts.ClassifyVersion, fake.ClassifyContentKey(msg))
}

func fastKey() string { return keyFor(resultmeta.TierFast, ticketMessage()) }

func (h *harness) input() triage.ClassifyInput {
	return triage.ClassifyInput{
		TicketID: uuid.New(), Channel: "email", Subject: subject, Text: ticketText,
		Budget: triage.NewTokenBudget(100000, 0),
	}
}

func (h *harness) classify(in triage.ClassifyInput) (triage.ClassifyResult, error) {
	h.t.Helper()
	return h.cl.Classify(context.Background(), in)
}

// callsOf returns the recorded calls of a route of a provider.
func (h *harness) callsOf(provider, route string) []fake.Call {
	var out []fake.Call
	for _, c := range h.clients[provider].Calls() {
		if c.Route == route {
			out = append(out, c)
		}
	}
	return out
}

func outcomes(res triage.ClassifyResult) []port.CallOutcome {
	out := make([]port.CallOutcome, 0, len(res.Calls))
	for _, c := range res.Calls {
		out = append(out, c.Outcome)
	}
	return out
}

// classBody is a valid classification.v1 answer; fn may change it.
func classBody(t *testing.T, fn func(m map[string]any)) string {
	t.Helper()
	m := map[string]any{
		"primary_language": "en", "mixed_language": false, "category": "delivery", "product": nil,
		"sentiment": "neutral", "importance": "medium", "urgency": "normal", "is_claim": false,
		"legal_threat": false, "safety_risk": false, "sarcasm": false, "prompt_injection_suspected": false,
		"order_refs": []string{"A-100234"}, "suggested_action": "reply_template", "template_id": "order_status",
		"image_text_consistency": "not_applicable",
		"confidence":             map[string]any{"category": 0.94, "importance": 0.88, "action": 0.91},
		"reason":                 "Customer asks where order A-100234 is; the status template fits.",
	}
	if fn != nil {
		fn(m)
	}
	b, err := json.Marshal(m)
	require.NoError(t, err)
	return string(b)
}

func okStep(t *testing.T) fake.Step {
	return fake.Step{StopReason: "end_turn", Body: json.RawMessage(classBody(t, nil))}
}

func rawStep(raw string) fake.Step { return fake.Step{StopReason: "end_turn", Raw: raw} }

func errStep(kind string) fake.Step { return fake.Step{Error: kind} }

func (a *auditLog) byAction(action string) []port.AuditEntry {
	a.mu.Lock()
	defer a.mu.Unlock()
	var out []port.AuditEntry
	for _, e := range a.entries {
		if e.Action == action {
			out = append(out, e)
		}
	}
	return out
}

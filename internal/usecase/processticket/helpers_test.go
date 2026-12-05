package processticket_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/Gwakko/ticket-triage/internal/adapter/injection"
	"github.com/Gwakko/ticket-triage/internal/adapter/llm/fake"
	"github.com/Gwakko/ticket-triage/internal/adapter/llm/registry"
	"github.com/Gwakko/ticket-triage/internal/adapter/llm/resilient"
	"github.com/Gwakko/ticket-triage/internal/adapter/pii"
	"github.com/Gwakko/ticket-triage/internal/domain/classification"
	"github.com/Gwakko/ticket-triage/internal/domain/policy"
	"github.com/Gwakko/ticket-triage/internal/domain/resultmeta"
	"github.com/Gwakko/ticket-triage/internal/prompts"
	"github.com/Gwakko/ticket-triage/internal/testkit"
	"github.com/Gwakko/ticket-triage/internal/testkit/memstore"
	"github.com/Gwakko/ticket-triage/internal/usecase/port"
	"github.com/Gwakko/ticket-triage/internal/usecase/processticket"
	"github.com/Gwakko/ticket-triage/internal/usecase/routing"
	"github.com/Gwakko/ticket-triage/internal/usecase/triage"
)

var t0 = time.Date(2100, 12, 4, 9, 0, 0, 0, time.UTC)

const (
	routeFast   = "fake.fast.classify"
	routeStrong = "fake.strong.classify"
	routeNoAuto = "test.noauto.classify"
	routeDown   = "fake.down.classify"
	routeAlt    = "fake.alt.classify"

	routeImgFast   = "fake.fast.image"
	routeImgStrong = "fake.strong.image"
	routeImgAdult  = "fake.check.image"
	routeImgAlt    = "fake_alt.fast.image"
	// Routes of the cache tests (EC-141): the fast image route renamed, and with another effort.
	routeImgRenamed = "fake.renamed.image"
	routeImgMedium  = "fake.medium.image"

	// Distinctive ticket content: it must never reach a log line.
	secretSubject = "Zq-subject-9f3a"
	secretText    = "Zq-body-text-71bd where is my order A-100234, it is late"
)

// provSpec is one fake provider instance.
type provSpec struct {
	name    string
	failAll string
	breaker routing.Breaker
	// script, when set, makes the provider answer by key instead of by the rules (03 section 9).
	script fake.Script
}

// routeSpec is one route.
type routeSpec struct {
	id       string
	provider string
	retries  int
	fallback []string
	// image makes the route an image route (an image analyzer in the registry).
	image bool
	// effort is the effort parameter of the route; nil leaves it unset.
	effort *string
}

type llmSpec struct {
	providers []provSpec
	routes    []routeSpec
	classify  string
	// escalate is the route of the stage ticket_escalate; empty leaves the stage unset.
	escalate string
	// imageAnalyze, imageEscalate and imageAdult are the routes of the image stages; empty leaves
	// the stage unset. A set imageAnalyze switches the image pipeline of the handler on.
	imageAnalyze, imageEscalate, imageAdult string
	// version is the routing version; empty means r1.
	version string
	// expireAttempts makes the timeout of every attempt elapse at once, so a call that blocks until
	// it is cancelled ends with a timeout without waiting for the clock.
	expireAttempts bool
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
	version := s.version
	if version == "" {
		version = "r1"
	}
	rc := routing.Config{
		RoutingVersion: version,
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
		c, err := fake.New(fake.Config{Name: p.name, FailAll: p.failAll, Script: p.script})
		require.NoError(t, err)
		l.clients[p.name] = c
		guards[p.name] = resilient.NewProviderGuard(rp, clock)
	}
	var entries []registry.Entry
	for _, r := range s.routes {
		rt := routing.Route{
			ID: routing.RouteID(r.id), Provider: r.provider, Model: "fake-fast",
			Params: routing.Params{MaxTokens: 4096, Effort: r.effort}, Timeout: 30 * time.Second, Retries: max(r.retries, 1),
		}
		for _, f := range r.fallback {
			rt.Fallback = append(rt.Fallback, routing.RouteID(f))
		}
		rc.Routes[rt.ID] = rt
		sleep := resilient.WithSleep(func(_ context.Context, d time.Duration) error { clock.Advance(d); return nil })
		opts := []resilient.Option{sleep}
		if s.expireAttempts {
			opts = append(opts, resilient.WithAttemptContext(func(ctx context.Context, _ time.Duration) (context.Context, context.CancelFunc) {
				return context.WithDeadline(ctx, time.Unix(1, 0))
			}))
		}
		rg := resilient.NewRouteGuard(rt, rc.Providers[r.provider], clock)
		if r.image {
			inner := l.clients[r.provider].ImageAnalyzer("fake-fast", rt.Params, fake.WithRoute(r.id))
			entries = append(entries, registry.Entry{Route: rt.ID, Image: resilient.WrapImage(inner, rg, guards[r.provider], clock, opts...)})
			continue
		}
		inner := l.clients[r.provider].TextAnalyzer("fake-fast", rt.Params, fake.WithRoute(r.id))
		entries = append(entries, registry.Entry{Route: rt.ID, Text: resilient.WrapText(inner, rg, guards[r.provider], clock, opts...)})
	}
	for stage, id := range map[routing.Stage]string{
		routing.StageImageAnalyze: s.imageAnalyze, routing.StageImageEscalate: s.imageEscalate, routing.StageImageAdultCheck: s.imageAdult,
	} {
		if id != "" {
			rid := routing.RouteID(id)
			rc.Stages[stage] = &rid
		}
	}
	rid := routing.RouteID(s.classify)
	rc.Stages[routing.StageTicketClassify] = &rid
	if s.escalate != "" {
		eid := routing.RouteID(s.escalate)
		rc.Stages[routing.StageTicketEscalate] = &eid
	}
	reg, err := registry.New(entries)
	require.NoError(t, err)
	l.reg, l.rc = reg, rc
	return l
}

// callsOf is the number of calls the provider got on a route.
func (l *llm) callsOf(provider, route string) int {
	n := 0
	for _, c := range l.clients[provider].Calls() {
		if c.Route == route {
			n++
		}
	}
	return n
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

// testPolicy is the policy of 02 section 6 for the routes the tests use: the fake routes of the
// shipped policy, the routes of the fallback tests (thresholds of the fake fast route) and
// test.noauto.classify, which may never decide alone (02 section 8).
func testPolicy() policy.Config {
	auto := policy.Thresholds{Category: 0.85, Action: 0.85, Importance: 0.80}
	approval := policy.Thresholds{Category: 0.70, Action: 0.70, Importance: 0.60}
	image := policy.Route{Kind: policy.RouteImage, Calibration: "fixtures", SafeMinConfidence: 0.90}
	text := func(autoAllowed bool) policy.Route {
		return policy.Route{Kind: policy.RouteText, AutoAllowed: autoAllowed, Calibration: "fixtures", Auto: auto, Approval: approval}
	}
	return policy.Config{
		PolicyVersion: "p1",
		AutoLanguages: []classification.LanguageCode{"en", "uk", "ru"},
		Routes: map[resultmeta.RouteID]policy.Route{
			routeFast: text(true), routeStrong: text(true), routeDown: text(true), routeAlt: text(true),
			routeNoAuto:  text(false),
			routeImgFast: image, routeImgStrong: image, routeImgAdult: image, routeImgAlt: image,
			routeImgRenamed: image, routeImgMedium: image,
		},
		EscalationEnabled: true,
		AutoCategories: []classification.Category{
			classification.CategoryDelivery, classification.CategoryAccountAccess,
			classification.CategoryProductQuery, classification.CategoryFeedback,
		},
		HumanCategories: []classification.Category{classification.CategoryOther},
		AutoActions:     []classification.Action{classification.ActionReplyTemplate, classification.ActionRequestInfo},
		ApprovalActions: []classification.Action{classification.ActionRefund, classification.ActionCloseSpam},
		HumanActions:    []classification.Action{classification.ActionEscalate, classification.ActionNone},
		Templates: map[classification.TemplateID][]classification.Category{
			classification.TemplateOrderStatus:    {classification.CategoryDelivery},
			classification.TemplateDeliveryTimes:  {classification.CategoryDelivery},
			classification.TemplatePasswordReset:  {classification.CategoryAccountAccess},
			classification.TemplateRefundPolicy:   {classification.CategoryRefundRequest, classification.CategoryBilling},
			classification.TemplateHowToUse:       {classification.CategoryProductQuery, classification.CategoryTechnicalIssue},
			classification.TemplateThanksFeedback: {classification.CategoryFeedback},
		},
	}
}

func newHandler(t *testing.T, tx port.TxRunner, clock port.Clock, reg port.AnalyzerRegistry, rc routing.Config, budget int, lg *logs) *processticket.Handler {
	t.Helper()
	return newHandlerWith(t, testPolicy(), tx, clock, reg, rc, budget, lg)
}

func newHandlerWith(t *testing.T, pc policy.Config, tx port.TxRunner, clock port.Clock, reg port.AnalyzerRegistry, rc routing.Config, budget int, lg *logs,
	opts ...func(*processticket.Deps)) *processticket.Handler {
	t.Helper()
	d := processticket.Deps{
		Tx: tx, Clock: clock, IDs: memstore.IDs{}, Logger: lg.logger(),
		Config: processticket.Config{TokenBudget: budget},
		Policy: pc,
		Triage: triage.Deps{Registry: reg, Routing: rc, Masker: pii.New(), Injection: injection.New(), Clock: clock},
	}
	for _, o := range opts {
		o(&d)
	}
	h, err := processticket.New(d)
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

// Scripted answers. The ticket the scripted tests send has the text and the subject below; the
// message of 03 section 4.4 built from them is the key of the answers.
const (
	scriptSubject = "Late order"
	scriptText    = "Where is my order A-100234? It is late."
)

func scriptKey(tier resultmeta.Tier) string {
	msg := fmt.Sprintf("<meta channel=\"email\" attachments=\"0\"/>\n<subject>%s</subject>\n<ticket_text>\n%s\n</ticket_text>", scriptSubject, scriptText)
	return fake.Key(fake.StepClassify, tier, prompts.ClassifyVersion, fake.ClassifyContentKey(msg))
}

// answer is a valid classification.v1 body of a delivery ticket; fn may change it.
func answer(t *testing.T, fn func(m map[string]any)) fake.Step {
	t.Helper()
	m := map[string]any{
		"primary_language": "en", "mixed_language": false, "category": "delivery", "product": nil,
		"sentiment": "neutral", "importance": "medium", "urgency": "normal", "is_claim": false,
		"legal_threat": false, "safety_risk": false, "sarcasm": false, "prompt_injection_suspected": false,
		"order_refs": []string{"A-100234"}, "suggested_action": "reply_template", "template_id": "order_status",
		"image_text_consistency": "not_applicable",
		"confidence":             map[string]any{"category": 0.95, "importance": 0.95, "action": 0.95},
		"reason":                 "Customer asks where order A-100234 is; the status template fits.",
	}
	if fn != nil {
		fn(m)
	}
	b, err := json.Marshal(m)
	require.NoError(t, err)
	return fake.Step{StopReason: "end_turn", Body: b}
}

func withConfidence(category, importance, action float64) func(map[string]any) {
	return func(m map[string]any) {
		m["confidence"] = map[string]any{"category": category, "importance": importance, "action": action}
	}
}

func rawAnswer(raw string) fake.Step { return fake.Step{StopReason: "end_turn", Raw: raw} }

func failing(kind string) fake.Step { return fake.Step{Error: kind} }

// failingDecisions fails the insert of a decision (once, when armed) to test the rollback of the
// finalization (EC-92).
type failingDecisions struct {
	port.DecisionRepo
	armed *bool
}

func (f failingDecisions) Insert(ctx context.Context, d port.NewDecision) error {
	if *f.armed {
		*f.armed = false
		return errors.New("injected failure of INSERT decisions")
	}
	return f.DecisionRepo.Insert(ctx, d)
}

// faultyTx injects the failure of the decision insert into every transaction of the inner runner.
type faultyTx struct {
	inner port.TxRunner
	armed bool
}

func (f *faultyTx) InTx(ctx context.Context, fn func(context.Context, port.Tx) error) error {
	return f.inner.InTx(ctx, func(ctx context.Context, tx port.Tx) error {
		tx.Decisions = failingDecisions{DecisionRepo: tx.Decisions, armed: &f.armed}
		return fn(ctx, tx)
	})
}

package processticket_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	dto "github.com/prometheus/client_model/go"
	"github.com/prometheus/common/expfmt"
	"github.com/prometheus/common/model"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/Gwakko/ticket-triage/internal/adapter/telemetry"
	"github.com/Gwakko/ticket-triage/internal/usecase/processticket"
)

// telRig is a frig whose handler reports to a real telemetry adapter with an in-memory exporter.
type telRig struct {
	*frig
	tel   *telemetry.Telemetry
	spans *tracetest.InMemoryExporter
}

func newTelRig(t *testing.T, s llmSpec) *telRig {
	t.Helper()
	exp := tracetest.NewInMemoryExporter()
	tel, err := telemetry.New(telemetry.Options{SpanExporter: exp})
	require.NoError(t, err)
	r := newFRig(t, s)
	r.h = newHandlerWith(t, r.pc, r.faulty, r.clock, r.llm.reg, r.llm.rc, 100000, r.lg,
		func(d *processticket.Deps) { d.Telemetry = tel })
	return &telRig{frig: r, tel: tel, spans: exp}
}

func (r *telRig) metrics() map[string]*dto.MetricFamily {
	r.t.Helper()
	rec := httptest.NewRecorder()
	r.tel.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	parser := expfmt.NewTextParser(model.LegacyValidation)
	f, err := parser.TextToMetricFamilies(strings.NewReader(rec.Body.String()))
	require.NoError(r.t, err)
	return f
}

// counter is the value of the counter sample with exactly these labels; 0 when there is none.
func counter(f *dto.MetricFamily, labels map[string]string) float64 {
	for _, m := range f.GetMetric() {
		got := map[string]string{}
		for _, l := range m.GetLabel() {
			got[l.GetName()] = l.GetValue()
		}
		if len(got) != len(labels) {
			continue
		}
		ok := true
		for k, v := range labels {
			ok = ok && got[k] == v
		}
		if ok {
			return m.GetCounter().GetValue()
		}
	}
	return 0
}

func TestHandle_ReportsTheSpansOfSection11WithoutTicketContent(t *testing.T) {
	r := newTelRig(t, healthy())
	tk, job := r.queued() // the ticket holds secretSubject and secretText

	require.NoError(t, r.handle(job))

	byName := map[string][]tracetest.SpanStub{}
	for _, s := range r.spans.GetSpans() {
		byName[s.Name] = append(byName[s.Name], s)
		for _, a := range s.Attributes {
			for _, secret := range []string{secretSubject, secretText, "A-100234", "late"} {
				require.NotContains(t, a.Value.String(), secret, "span %s attribute %s", s.Name, a.Key)
			}
		}
	}
	for _, name := range []string{"process_ticket", "classify", "llm.call", "policy.evaluate", "finalize"} {
		require.NotEmpty(t, byName[name], "span %s", name)
	}
	root := byName["process_ticket"][0]
	attrs := attrMap(root)
	require.Equal(t, tk.ID.String(), attrs["ticket.id"])
	require.Equal(t, "1", attrs["job.attempt"])
	for _, child := range []string{"classify", "finalize"} {
		require.Equal(t, root.SpanContext.SpanID(), byName[child][0].Parent.SpanID(), "%s is a child of process_ticket", child)
	}
	call := attrMap(byName["llm.call"][0])
	for key, want := range map[string]string{
		"stage": "ticket_classify", "tier": "fast", "provider": "fake", "route": routeFast, "model": "fake-fast",
		"routing_version": "r1", "fallback_depth": "0", "outcome": "ok",
	} {
		require.Equal(t, want, call[key], "llm.call %s", key)
	}
	require.Contains(t, call, "prompt_version")
	require.NotEqual(t, "0", call["tokens_input"])
	require.Equal(t, byName["classify"][0].SpanContext.SpanID(), byName["llm.call"][0].Parent.SpanID())
}

func attrMap(s tracetest.SpanStub) map[string]string {
	m := map[string]string{}
	for _, a := range s.Attributes {
		m[string(a.Key)] = a.Value.String()
	}
	return m
}

func TestHandle_CountsTheJobTheDecisionAndTheCall(t *testing.T) {
	r := newTelRig(t, healthy())
	_, job := r.queued()

	require.NoError(t, r.handle(job))

	f := r.metrics()
	require.InDelta(t, 1, counter(f["tt_jobs_total"], map[string]string{"result": "done"}), 0)
	require.InDelta(t, 0, counter(f["tt_jobs_total"], map[string]string{"result": "dead"}), 0)
	require.InDelta(t, 1, counter(f["tt_decisions_total"], map[string]string{"outcome": "auto_handle"}), 0)
	require.InDelta(t, 1, counter(f["tt_llm_calls_total"], map[string]string{
		"stage": "ticket_classify", "provider": "fake", "route": routeFast, "outcome": "ok"}), 0)
	require.Positive(t, counter(f["tt_llm_tokens_total"], map[string]string{
		"stage": "ticket_classify", "provider": "fake", "route": routeFast, "kind": "input"}))
}

func TestHandle_CountsACancelledJobAndNoDecision(t *testing.T) {
	r := newTelRig(t, healthy())
	tk, job := r.queued()
	stored := r.ticket(tk.ID)
	now := r.clock.Now()
	stored.CancelRequestedAt = &now
	r.store.SetTicket(stored)

	require.NoError(t, r.handle(job))

	f := r.metrics()
	require.InDelta(t, 1, counter(f["tt_jobs_total"], map[string]string{"result": "cancelled"}), 0)
	require.InDelta(t, 0, counter(f["tt_jobs_total"], map[string]string{"result": "done"}), 0)
	for _, o := range []string{"auto_handle", "needs_human", "needs_approval"} {
		require.InDelta(t, 0, counter(f["tt_decisions_total"], map[string]string{"outcome": o}), 0, o)
	}
}

func TestHandle_DoesNotCountADecisionWhoseTransactionRolledBack(t *testing.T) {
	r := newTelRig(t, healthy())
	_, job := r.queued()
	r.failDecisionInsertOnce() // EC-92: the finalization fails and is rolled back

	require.Error(t, r.handle(job))

	f := r.metrics()
	for _, o := range []string{"auto_handle", "needs_human", "needs_approval"} {
		require.InDelta(t, 0, counter(f["tt_decisions_total"], map[string]string{"outcome": o}), 0, o)
	}
	require.InDelta(t, 0, counter(f["tt_jobs_total"], map[string]string{"result": "done"}), 0)
}

func TestHandle_CountsTheFallbackWithItsCause(t *testing.T) {
	s := llmSpec{
		providers: []provSpec{{name: "down", failAll: "overloaded"}, {name: "alt"}},
		routes: []routeSpec{
			{id: routeDown, provider: "down", retries: 1, fallback: []string{routeAlt}},
			{id: routeAlt, provider: "alt", retries: 1},
		},
		classify: routeDown,
	}
	r := newTelRig(t, s)
	_, job := r.queued()

	require.NoError(t, r.handle(job))

	f := r.metrics()
	require.InDelta(t, 1, counter(f["tt_llm_fallback_total"], map[string]string{
		"stage": "ticket_classify", "from_route": routeDown, "to_route": routeAlt, "cause": "unavailable"}), 0,
		"the cause is the one of the audit record llm.fallback_used")
	require.InDelta(t, 1, counter(f["tt_llm_calls_total"], map[string]string{
		"stage": "ticket_classify", "provider": "down", "route": routeDown, "outcome": "overloaded"}), 0)
	require.InDelta(t, 1, counter(f["tt_llm_calls_total"], map[string]string{
		"stage": "ticket_classify", "provider": "alt", "route": routeAlt, "outcome": "ok"}), 0)
}

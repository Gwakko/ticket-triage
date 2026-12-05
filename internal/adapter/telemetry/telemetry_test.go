package telemetry_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	dto "github.com/prometheus/client_model/go"
	"github.com/prometheus/common/expfmt"
	"github.com/prometheus/common/model"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/Gwakko/ticket-triage/internal/adapter/telemetry"
	"github.com/Gwakko/ticket-triage/internal/testkit"
	"github.com/Gwakko/ticket-triage/internal/usecase/port"
)

// specTable is the table of docs/spec/03_pipeline_and_failures.md section 11, copied literally:
// metric name, type and label names.
var specTable = []struct {
	name   string
	typ    dto.MetricType
	labels []string
}{
	{"tt_tickets_received_total", dto.MetricType_COUNTER, []string{"channel", "replayed"}},
	{"tt_decisions_total", dto.MetricType_COUNTER, []string{"outcome"}},
	{"tt_decision_reasons_total", dto.MetricType_COUNTER, []string{"reason"}},
	{"tt_llm_calls_total", dto.MetricType_COUNTER, []string{"stage", "provider", "route", "outcome"}},
	{"tt_llm_tokens_total", dto.MetricType_COUNTER, []string{"stage", "provider", "route", "kind"}},
	{"tt_llm_call_duration_seconds", dto.MetricType_HISTOGRAM, []string{"stage", "provider", "route"}},
	{"tt_llm_breaker_state", dto.MetricType_GAUGE, []string{"scope", "name"}},
	{"tt_llm_fallback_total", dto.MetricType_COUNTER, []string{"stage", "from_route", "to_route", "cause"}},
	{"tt_llm_model_verify_failures_total", dto.MetricType_COUNTER, []string{"provider", "model"}},
	{"tt_routing_info", dto.MetricType_GAUGE, []string{"routing_version", "routing_sha256"}},
	{"tt_webhook_deliveries_total", dto.MetricType_COUNTER, []string{"recipient", "result"}},
	{"tt_webhook_pending", dto.MetricType_GAUGE, []string{"recipient"}},
	{"tt_image_cache_total", dto.MetricType_COUNTER, []string{"result"}},
	{"tt_jobs_total", dto.MetricType_COUNTER, []string{"result"}},
	{"tt_jobs_ready", dto.MetricType_GAUGE, nil},
	{"tt_outbox_pending", dto.MetricType_GAUGE, nil},
	{"tt_reviews_open", dto.MetricType_GAUGE, []string{"priority"}},
}

type statsFunc func(context.Context, time.Time) (port.QueueStats, error)

func (f statsFunc) QueueStats(ctx context.Context, now time.Time) (port.QueueStats, error) {
	return f(ctx, now)
}

func scrape(t *testing.T, h http.Handler) map[string]*dto.MetricFamily {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	require.Equal(t, http.StatusOK, rec.Code)
	parser := expfmt.NewTextParser(model.LegacyValidation)
	families, err := parser.TextToMetricFamilies(strings.NewReader(rec.Body.String()))
	require.NoError(t, err)
	return families
}

// sample returns the metric of the family whose labels equal want.
func sample(t *testing.T, f *dto.MetricFamily, want map[string]string) *dto.Metric {
	t.Helper()
	for _, m := range f.GetMetric() {
		got := map[string]string{}
		for _, l := range m.GetLabel() {
			got[l.GetName()] = l.GetValue()
		}
		if len(got) == len(want) {
			match := true
			for k, v := range want {
				match = match && got[k] == v
			}
			if match {
				return m
			}
		}
	}
	t.Fatalf("%s has no sample with labels %v", f.GetName(), want)
	return nil
}

// drive makes every metric of the table appear, through the public API only.
func drive(t *testing.T, tel *telemetry.Telemetry) {
	t.Helper()
	tel.TicketReceived("email", false)
	tel.TicketReceived("chat", true)
	tel.Decision("needs_human", []string{"low_confidence", "legal_threat"})
	tel.LLMCall(port.LLMCallMetric{
		Stage: "ticket_classify", Provider: "fake", Route: "fake.fast.classify", Outcome: "ok",
		Timed: true, Duration: 1500 * time.Millisecond, Input: 120, Output: 40, CacheRead: 7,
	})
	tel.Fallback("ticket_classify", "fake.fast.classify", "fake.alt.classify", "circuit_open")
	tel.ImageCache(true)
	tel.ImageCache(false)
	tel.Job("done")
	tel.WebhookDelivery("crm", "delivered")
	tel.ModelVerifyFailure("anthropic", "claude-haiku-5-5")
	tel.SetRoutingInfo("r1", "0123456789abcdef0123456789abcdef")
	tel.SetBreakerSource(func() []telemetry.BreakerReading {
		return []telemetry.BreakerReading{{Scope: "provider", Name: "fake", State: 0}, {Scope: "route", Name: "fake.fast.classify", State: 2}}
	})
	poller := tel.NewPoller(statsFunc(func(context.Context, time.Time) (port.QueueStats, error) {
		return port.QueueStats{JobsReady: 3, OutboxPending: 5, ReviewsOpen: map[string]int{"high": 2}, WebhookPending: map[string]int{"crm": 4}}, nil
	}), testkit.NewFakeClock(time.Date(2026, 12, 5, 9, 0, 0, 0, time.UTC)), telemetry.PollerOptions{})
	require.NoError(t, poller.Poll(context.Background()))
}

func TestMetrics_ScrapeHasEveryMetricOfTheSpecTableWithItsTypeAndLabels(t *testing.T) {
	tel, err := telemetry.New(telemetry.Options{})
	require.NoError(t, err)
	drive(t, tel)

	families := scrape(t, tel.Handler())

	for _, want := range specTable {
		f, ok := families[want.name]
		require.True(t, ok, "metric %s is missing from /metrics", want.name)
		require.Equal(t, want.typ, f.GetType(), want.name)
		require.NotEmpty(t, f.GetMetric(), want.name)
		for _, m := range f.GetMetric() {
			var names []string
			for _, l := range m.GetLabel() {
				names = append(names, l.GetName())
			}
			slices.Sort(names)
			wantLabels := slices.Clone(want.labels)
			slices.Sort(wantLabels)
			require.Equal(t, wantLabels, nilToEmpty(names), "%s: label names of the table", want.name)
		}
	}
}

func nilToEmpty(s []string) []string {
	if len(s) == 0 {
		return nil
	}
	return s
}

func TestMetrics_ValuesFollowTheEvents(t *testing.T) {
	tel, err := telemetry.New(telemetry.Options{})
	require.NoError(t, err)
	drive(t, tel)
	tel.TicketReceived("email", false)
	tel.Job("done")
	tel.Job("retry")

	f := scrape(t, tel.Handler())

	require.InDelta(t, 2, sample(t, f["tt_tickets_received_total"], map[string]string{"channel": "email", "replayed": "false"}).GetCounter().GetValue(), 0)
	require.InDelta(t, 1, sample(t, f["tt_tickets_received_total"], map[string]string{"channel": "chat", "replayed": "true"}).GetCounter().GetValue(), 0)
	require.InDelta(t, 1, sample(t, f["tt_decisions_total"], map[string]string{"outcome": "needs_human"}).GetCounter().GetValue(), 0)
	require.InDelta(t, 1, sample(t, f["tt_decision_reasons_total"], map[string]string{"reason": "legal_threat"}).GetCounter().GetValue(), 0)
	route := map[string]string{"stage": "ticket_classify", "provider": "fake", "route": "fake.fast.classify"}
	withOutcome := func(k, v string) map[string]string {
		m := map[string]string{k: v}
		for a, b := range route {
			m[a] = b
		}
		return m
	}
	require.InDelta(t, 1, sample(t, f["tt_llm_calls_total"], withOutcome("outcome", "ok")).GetCounter().GetValue(), 0)
	require.InDelta(t, 120, sample(t, f["tt_llm_tokens_total"], withOutcome("kind", "input")).GetCounter().GetValue(), 0)
	require.InDelta(t, 40, sample(t, f["tt_llm_tokens_total"], withOutcome("kind", "output")).GetCounter().GetValue(), 0)
	require.InDelta(t, 7, sample(t, f["tt_llm_tokens_total"], withOutcome("kind", "cache_read")).GetCounter().GetValue(), 0)
	hist := sample(t, f["tt_llm_call_duration_seconds"], route).GetHistogram()
	require.EqualValues(t, 1, hist.GetSampleCount())
	require.InDelta(t, 1.5, hist.GetSampleSum(), 1e-9)
	require.InDelta(t, 2, sample(t, f["tt_llm_breaker_state"], map[string]string{"scope": "route", "name": "fake.fast.classify"}).GetGauge().GetValue(), 0)
	require.InDelta(t, 0, sample(t, f["tt_llm_breaker_state"], map[string]string{"scope": "provider", "name": "fake"}).GetGauge().GetValue(), 0)
	require.InDelta(t, 1, sample(t, f["tt_routing_info"], map[string]string{"routing_version": "r1", "routing_sha256": "0123456789ab"}).GetGauge().GetValue(), 0)
	require.InDelta(t, 1, sample(t, f["tt_image_cache_total"], map[string]string{"result": "hit"}).GetCounter().GetValue(), 0)
	require.InDelta(t, 1, sample(t, f["tt_image_cache_total"], map[string]string{"result": "miss"}).GetCounter().GetValue(), 0)
	require.InDelta(t, 2, sample(t, f["tt_jobs_total"], map[string]string{"result": "done"}).GetCounter().GetValue(), 0)
	require.InDelta(t, 1, sample(t, f["tt_jobs_total"], map[string]string{"result": "retry"}).GetCounter().GetValue(), 0)
	require.InDelta(t, 3, f["tt_jobs_ready"].GetMetric()[0].GetGauge().GetValue(), 0)
	require.InDelta(t, 5, f["tt_outbox_pending"].GetMetric()[0].GetGauge().GetValue(), 0)
	require.InDelta(t, 2, sample(t, f["tt_reviews_open"], map[string]string{"priority": "high"}).GetGauge().GetValue(), 0)
	require.InDelta(t, 0, sample(t, f["tt_reviews_open"], map[string]string{"priority": "critical"}).GetGauge().GetValue(), 0)
	require.InDelta(t, 4, sample(t, f["tt_webhook_pending"], map[string]string{"recipient": "crm"}).GetGauge().GetValue(), 0)
	require.InDelta(t, 1, sample(t, f["tt_webhook_deliveries_total"], map[string]string{"recipient": "crm", "result": "delivered"}).GetCounter().GetValue(), 0)
	require.InDelta(t, 1, sample(t, f["tt_llm_model_verify_failures_total"], map[string]string{"provider": "anthropic", "model": "claude-haiku-5-5"}).GetCounter().GetValue(), 0)
	require.InDelta(t, 1, sample(t, f["tt_llm_fallback_total"], map[string]string{
		"stage": "ticket_classify", "from_route": "fake.fast.classify", "to_route": "fake.alt.classify", "cause": "circuit_open"}).GetCounter().GetValue(), 0)
}

func TestMetrics_AFinishedQueueKeepsItsSeriesAtZero(t *testing.T) {
	tel, err := telemetry.New(telemetry.Options{})
	require.NoError(t, err)
	pending := map[string]int{"crm": 4}
	poller := tel.NewPoller(statsFunc(func(context.Context, time.Time) (port.QueueStats, error) {
		return port.QueueStats{WebhookPending: pending}, nil
	}), testkit.NewFakeClock(time.Date(2026, 12, 5, 9, 0, 0, 0, time.UTC)), telemetry.PollerOptions{})
	require.NoError(t, poller.Poll(context.Background()))
	pending = map[string]int{}
	require.NoError(t, poller.Poll(context.Background()))

	f := scrape(t, tel.Handler())

	require.InDelta(t, 0, sample(t, f["tt_webhook_pending"], map[string]string{"recipient": "crm"}).GetGauge().GetValue(), 0)
}

func TestMetrics_LabelsAreLowCardinality(t *testing.T) {
	tel, err := telemetry.New(telemetry.Options{})
	require.NoError(t, err)
	drive(t, tel)
	// Many tickets and attempts must not create series: the API has no way to pass an id.
	for range 200 {
		tel.TicketReceived("email", false)
		tel.Decision("auto_handle", nil)
		tel.Job("done")
		tel.LLMCall(port.LLMCallMetric{Stage: "ticket_classify", Provider: "fake", Route: "fake.fast.classify", Outcome: "ok", Input: 1})
	}
	families := scrape(t, tel.Handler())

	forbidden := []string{"ticket", "ticket_id", "customer", "customer_id", "request_id", "delivery_id", "job_id", "attachment_id", "event_id"}
	for name, f := range families {
		if !strings.HasPrefix(name, "tt_") {
			continue
		}
		require.LessOrEqual(t, len(f.GetMetric()), 12, "%s: series count", name)
		for _, m := range f.GetMetric() {
			for _, l := range m.GetLabel() {
				require.NotContains(t, forbidden, l.GetName(), "%s has the label %s", name, l.GetName())
				require.LessOrEqual(t, len(l.GetValue()), 64, "%s: value of %s looks like content", name, l.GetName())
			}
		}
	}
}

func TestMetrics_AFreshProcessAlreadyListsTheBoundedSeries(t *testing.T) {
	tel, err := telemetry.New(telemetry.Options{})
	require.NoError(t, err)

	f := scrape(t, tel.Handler())

	for _, name := range []string{"tt_decisions_total", "tt_jobs_total", "tt_image_cache_total", "tt_reviews_open"} {
		require.Contains(t, f, name)
	}
	require.Len(t, f["tt_jobs_total"].GetMetric(), 5, "done, retry, dead, cancelled, lease_lost")
}

func TestTracer_AttributesCarryOnlyTheValuesTheCallerPassed(t *testing.T) {
	exp := tracetest.NewInMemoryExporter()
	tel, err := telemetry.New(telemetry.Options{SpanExporter: exp})
	require.NoError(t, err)

	type holder struct{ Text string }
	ctx, parent := tel.Start(context.Background(), "process_ticket", port.StringAttr("ticket.id", "t-1"), port.IntAttr("job.attempt", 2))
	_, child := tel.Start(ctx, "classify", port.BoolAttr("ok", true), port.Attr{Key: "leak", Value: holder{Text: "MARKER-STRUCT"}})
	child.End()
	parent.End()

	spans := exp.GetSpans()
	require.Len(t, spans, 2)
	byName := map[string]tracetest.SpanStub{}
	for _, s := range spans {
		byName[s.Name] = s
	}
	require.Equal(t, byName["process_ticket"].SpanContext.SpanID(), byName["classify"].Parent.SpanID(), "the child span follows the context")
	for _, a := range byName["classify"].Attributes {
		require.NotEqual(t, "leak", string(a.Key), "a value that is not a string, an int or a bool is dropped")
		require.NotContains(t, a.Value.String(), "MARKER-STRUCT")
	}
	require.Len(t, byName["process_ticket"].Attributes, 2)
}

func TestHTTPMiddleware_SpanHasMethodRouteAndStatusButNoRequestContent(t *testing.T) {
	exp := tracetest.NewInMemoryExporter()
	tel, err := telemetry.New(telemetry.Options{SpanExporter: exp})
	require.NoError(t, err)
	const marker = "ZZ-HTTP-MARKER-31c7"
	h := tel.HTTPMiddleware()(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTeapot) }))

	req := httptest.NewRequest(http.MethodPost, "/v1/tickets/0190b2c4-5d6e-7f80-9a1b-2c3d4e5f6071/cancel?subject="+marker, strings.NewReader(marker))
	req.Header.Set("Authorization", "Bearer "+marker)
	req.Header.Set("Idempotency-Key", marker)
	h.ServeHTTP(httptest.NewRecorder(), req)
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/metrics", nil))
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/healthz", nil))

	spans := exp.GetSpans()
	require.Len(t, spans, 1, "the probes and /metrics are not traced")
	attrs := map[string]string{}
	for _, a := range spans[0].Attributes {
		attrs[string(a.Key)] = a.Value.String()
		require.NotContains(t, a.Value.String(), marker)
	}
	require.NotContains(t, spans[0].Name, marker)
	require.Equal(t, "POST", attrs["http.request.method"])
	require.Equal(t, "/v1/tickets/:id/cancel", attrs["http.route"])
	require.Equal(t, "418", attrs["http.response.status_code"])
}

func TestNew_RejectsAnUnknownExporterAndStdoutWithoutAWriter(t *testing.T) {
	_, err := telemetry.New(telemetry.Options{Exporter: "jaeger"})
	require.Error(t, err)
	_, err = telemetry.New(telemetry.Options{Exporter: telemetry.ExporterStdout})
	require.Error(t, err)
}

func TestStdoutExporter_WritesTheSpansOnShutdown(t *testing.T) {
	var out strings.Builder
	tel, err := telemetry.New(telemetry.Options{Exporter: telemetry.ExporterStdout, Stdout: &out})
	require.NoError(t, err)
	_, sp := tel.Start(context.Background(), "finalize", port.StringAttr("outcome", "auto_handle"))
	sp.End()
	require.NoError(t, tel.Shutdown(context.Background()))
	require.Contains(t, out.String(), "finalize")
}

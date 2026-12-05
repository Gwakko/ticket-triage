//go:build integration

package app

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	dto "github.com/prometheus/client_model/go"
	"github.com/prometheus/common/expfmt"
	"github.com/prometheus/common/model"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/Gwakko/ticket-triage/internal/adapter/telemetry"
	"github.com/Gwakko/ticket-triage/internal/config"
	"github.com/Gwakko/ticket-triage/internal/usecase/port"
)

// tableMetrics are the names of the table of 03 section 11, copied literally.
var tableMetrics = []string{
	"tt_tickets_received_total", "tt_decisions_total", "tt_decision_reasons_total", "tt_llm_calls_total",
	"tt_llm_tokens_total", "tt_llm_call_duration_seconds", "tt_llm_breaker_state", "tt_llm_fallback_total",
	"tt_llm_model_verify_failures_total", "tt_routing_info", "tt_webhook_deliveries_total", "tt_webhook_pending",
	"tt_image_cache_total", "tt_jobs_total", "tt_jobs_ready", "tt_outbox_pending", "tt_reviews_open",
}

func httpGet(t *testing.T, url string) string {
	t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, url, nil)
	require.NoError(t, err)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode, url)
	return string(body)
}

func parseMetrics(t *testing.T, text string) map[string]*dto.MetricFamily {
	t.Helper()
	parser := expfmt.NewTextParser(model.LegacyValidation)
	f, err := parser.TextToMetricFamilies(strings.NewReader(text))
	require.NoError(t, err)
	return f
}

func metricValue(f *dto.MetricFamily, labels map[string]string) (float64, bool) {
	for _, m := range f.GetMetric() {
		got := map[string]string{}
		for _, l := range m.GetLabel() {
			got[l.GetName()] = l.GetValue()
		}
		match := len(got) == len(labels)
		for k, v := range labels {
			match = match && got[k] == v
		}
		if match {
			if m.Counter != nil {
				return m.GetCounter().GetValue(), true
			}
			return m.GetGauge().GetValue(), true
		}
	}
	return 0, false
}

// keepSpans keeps the spans when the process shuts its telemetry down (InMemoryExporter resets).
type keepSpans struct{ *tracetest.InMemoryExporter }

func (keepSpans) Shutdown(context.Context) error { return nil }

type okSender struct{ n atomic.Int32 }

func (s *okSender) Send(context.Context, port.WebhookRequest) port.WebhookResult {
	s.n.Add(1)
	return port.WebhookResult{HTTPStatus: 200}
}

// Covers: EC-112
//
// One run through the app package with real telemetry: the API serves /metrics on its own port,
// the worker serves it on TT_METRICS_ADDR, and both together list every metric of the table of
// 03 section 11 that the run can produce (the fallback and the model check have their own tests).
// Spans of both processes are read through an in-memory exporter: none carries ticket content,
// and no metric label holds an id of a ticket or of a customer.
func TestTelemetry_FullRunServesTheMetricsOfTheTableAndSpansWithoutContent(t *testing.T) {
	apiSpans, workerSpans := &keepSpans{tracetest.NewInMemoryExporter()}, &keepSpans{tracetest.NewInMemoryExporter()}
	apiTel, err := telemetry.New(telemetry.Options{SpanExporter: apiSpans})
	require.NoError(t, err)
	workerTel, err := telemetry.New(telemetry.Options{SpanExporter: workerSpans})
	require.NoError(t, err)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	sender := &okSender{}
	hooks := config.Webhooks{Recipients: []config.WebhookRecipient{{
		ID: "crm", URL: "http://crm.example/hook", Events: []string{"ticket.classified", "ticket.auto_handled", "ticket.review_opened"},
		Timeout: 5 * time.Second, MaxAttempts: 3, Enabled: true,
	}}}
	h := newLogsRigWith(t, "routing.fake.json", nil, rigOptions{
		api: []APIOption{WithAPITelemetry(apiTel)},
		worker: []WorkerOption{
			WithWorkerTelemetry(workerTel), WithMetricsListener(ln), WithWebhooks(hooks), WithWebhookSender(sender),
		},
		cfg: func(c *config.Config) {
			c.Publisher = config.PublisherWebhook
			c.WebhookDispatchPoll, c.WebhookDispatchConcurrency = 10*time.Millisecond, 1
		},
	})
	h.startWorker()

	img := samplePNG(t)
	refundText := "I want a refund for my broken order A-100234. " + specMarker + " mail " + emailMarker
	refundSubject := "Refund " + subjectMarker
	first := h.api.submit(intakeTok, "tel-run-key-0001", refundSubject, refundText, img)
	h.waitFor(func() bool { return h.jobDone(first) }, "first ticket processed")
	dup := h.api.submit(intakeTok, "tel-run-key-0002", refundSubject, refundText, img)
	h.waitFor(func() bool { return h.jobDone(dup) }, "duplicate processed")
	low := h.api.submit(intakeTok, "tel-run-key-0003", "Question "+subjectMarker, "Hello, I have something to tell you. "+specMarker, nil)
	h.waitFor(func() bool { return h.jobDone(low) }, "low confidence ticket processed")
	h.waitFor(func() bool { return sender.n.Load() > 0 }, "a webhook delivery was sent")
	require.NoError(t, h.worker.poller.Poll(context.Background()))
	h.waitFor(func() bool {
		f := parseMetrics(t, httpGet(t, "http://"+ln.Addr().String()+"/metrics"))
		v, ok := metricValue(f["tt_webhook_deliveries_total"], map[string]string{"recipient": "crm", "result": "delivered"})
		return ok && v > 0
	}, "the delivery is counted")

	// Both processes serve /metrics; the API does not ask for a token.
	apiText := httpGet(t, h.api.base+"/metrics")
	workerText := httpGet(t, "http://"+ln.Addr().String()+"/metrics")
	api, worker := parseMetrics(t, apiText), parseMetrics(t, workerText)
	union := map[string]bool{}
	for name := range api {
		union[name] = true
	}
	for name := range worker {
		union[name] = true
	}
	for _, name := range tableMetrics {
		if name == "tt_llm_fallback_total" || name == "tt_llm_model_verify_failures_total" {
			continue
		}
		require.True(t, union[name], "%s is not served by the API or the worker", name)
	}
	require.Contains(t, api, "tt_tickets_received_total", "tickets are counted where they are accepted")
	v, _ := metricValue(api["tt_tickets_received_total"], map[string]string{"channel": "email", "replayed": "false"})
	require.InDelta(t, 3, v, 0)
	for _, name := range []string{"tt_decisions_total", "tt_llm_calls_total", "tt_llm_tokens_total", "tt_llm_call_duration_seconds",
		"tt_jobs_total", "tt_routing_info", "tt_llm_breaker_state", "tt_image_cache_total"} {
		require.Contains(t, worker, name, "the worker counts what it processes")
	}
	done, _ := metricValue(worker["tt_jobs_total"], map[string]string{"result": "done"})
	require.InDelta(t, 3, done, 0)
	hits, _ := metricValue(worker["tt_image_cache_total"], map[string]string{"result": "hit"})
	misses, _ := metricValue(worker["tt_image_cache_total"], map[string]string{"result": "miss"})
	require.Positive(t, hits+misses, "the image of the first ticket was looked up")

	// No label value is an id of a ticket or a customer, or content.
	idsAndContent := []string{first.String(), dup.String(), low.String(), "cust-1", specMarker, subjectMarker, emailMarker, providerMarker}
	for _, text := range []string{apiText, workerText} {
		for _, needle := range idsAndContent {
			require.NotContains(t, text, needle, "/metrics must not hold %q", needle)
		}
	}
	for _, f := range []map[string]*dto.MetricFamily{api, worker} {
		for name, fam := range f {
			if strings.HasPrefix(name, "tt_") {
				require.LessOrEqual(t, len(fam.GetMetric()), 30, "%s: number of series", name)
			}
		}
	}

	h.stopWrk()
	h.stopAPI()

	// Spans.
	names := map[string]int{}
	for _, s := range workerSpans.GetSpans() {
		names[s.Name]++
	}
	for _, want := range []string{"process_ticket", "sanitize_image", "analyze_image", "classify", "llm.call", "policy.evaluate", "finalize", "webhook.deliver"} {
		require.Positive(t, names[want], "worker span %s", want)
	}
	apiNames := map[string]int{}
	for _, s := range apiSpans.GetSpans() {
		apiNames[s.Name]++
	}
	require.Positive(t, apiNames["HTTP POST"], "the API traces its requests")
	for _, spans := range [][]tracetest.SpanStub{apiSpans.GetSpans(), workerSpans.GetSpans()} {
		for _, s := range spans {
			require.NotContains(t, s.Name, specMarker)
			for _, a := range s.Attributes {
				val := a.Value.String()
				for _, needle := range []string{specMarker, subjectMarker, emailMarker, providerMarker, apiKeyValue, intakeTok, reviewerTok, "A-100234", "refund"} {
					require.NotContains(t, val, needle, "span %s attribute %s", s.Name, a.Key)
				}
			}
			for _, e := range s.Events {
				require.Empty(t, e.Attributes, "span %s has event attributes", s.Name)
			}
		}
	}
	// ticket.id of process_ticket is the id of a processed ticket, as the spec lists it.
	var seen []string
	for _, s := range workerSpans.GetSpans() {
		if s.Name == "process_ticket" {
			for _, a := range s.Attributes {
				if string(a.Key) == "ticket.id" {
					seen = append(seen, a.Value.String())
				}
			}
		}
	}
	require.ElementsMatch(t, []string{first.String(), dup.String(), low.String()}, seen)
}

// Covers: EC-112
//
// A provider that is down: the move to the next route is counted with its stage, routes and cause
// (the same cause as the audit record), and the failed attempts are counted by outcome.
func TestTelemetry_FallbackIsCountedWithItsCause(t *testing.T) {
	workerTel, err := telemetry.New(telemetry.Options{})
	require.NoError(t, err)
	h := newLogsRigWith(t, "routing.fake-fallback.json", nil, rigOptions{worker: []WorkerOption{WithWorkerTelemetry(workerTel)}})
	h.startWorker()
	id := h.api.submit(intakeTok, "tel-fb-key-00001", "Order "+subjectMarker, "Where is my order A-100234? "+specMarker, nil)
	h.waitFor(func() bool { return h.jobDone(id) }, "ticket processed")
	h.stopWrk()

	rec := newMetricsRecorder(workerTel)
	f := rec.families(t)

	got, ok := metricValue(f["tt_llm_fallback_total"], map[string]string{
		"stage": "ticket_classify", "from_route": "fake_down.fast.classify", "to_route": "fake_alt.fast.classify", "cause": "unavailable"})
	require.True(t, ok)
	require.InDelta(t, 1, got, 0)
	failed, _ := metricValue(f["tt_llm_calls_total"], map[string]string{
		"stage": "ticket_classify", "provider": "fake_down", "route": "fake_down.fast.classify", "outcome": "overloaded"})
	require.InDelta(t, 3, failed, 0, "retries = 3 on the failing route")
}

type metricsRecorder struct{ tel *telemetry.Telemetry }

func newMetricsRecorder(t *telemetry.Telemetry) metricsRecorder { return metricsRecorder{t} }

func (m metricsRecorder) families(t *testing.T) map[string]*dto.MetricFamily {
	t.Helper()
	srv := httptest.NewServer(m.tel.Handler())
	defer srv.Close()
	return parseMetrics(t, httpGet(t, srv.URL+"/metrics"))
}

package telemetry

import (
	"context"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"

	"github.com/Gwakko/ticket-triage/internal/usecase/port"
)

// routingSHALen is the number of characters of the routing hash kept in tt_routing_info.
const routingSHALen = 12

// Label values that are known in advance; their series exist from the start so that a scrape of a
// fresh process already lists the metric.
var (
	decisionOutcomes = []string{"auto_handle", "needs_human", "needs_approval"}
	jobResults       = []string{"done", "retry", "dead", "cancelled", "lease_lost"}
	cacheResults     = []string{"hit", "miss"}
	reviewPriorities = []string{"critical", "high", "normal", "low"}
	tokenKinds       = [...]string{"input", "output", "cache_read"}
)

// callBuckets are the buckets of tt_llm_call_duration_seconds.
var callBuckets = []float64{0.1, 0.25, 0.5, 1, 2, 4, 8, 15, 30, 60, 120}

// BreakerReading is the state of one circuit breaker at scrape time. State is 0 for closed, 1 for
// half_open and 2 for open.
type BreakerReading struct {
	// Scope is "provider" or "route".
	Scope string
	// Name is the provider instance name or the route id.
	Name  string
	State int
}

// Metrics holds the Prometheus metrics of 03 section 11. It implements port.Metrics for the use
// cases and has methods for the events that only the composition root sees. The labels hold
// configured names (providers, routes, recipients) and fixed vocabularies; an id of a ticket, of a
// customer or any text is never a label value.
type Metrics struct {
	reg *prometheus.Registry

	ticketsReceived *prometheus.CounterVec
	decisions       *prometheus.CounterVec
	decisionReasons *prometheus.CounterVec
	llmCalls        *prometheus.CounterVec
	llmTokens       *prometheus.CounterVec
	llmDuration     *prometheus.HistogramVec
	llmFallback     *prometheus.CounterVec
	verifyFailures  *prometheus.CounterVec
	routingInfo     *prometheus.GaugeVec
	webhookDeliver  *prometheus.CounterVec
	webhookPending  *prometheus.GaugeVec
	imageCache      *prometheus.CounterVec
	jobs            *prometheus.CounterVec
	jobsReady       prometheus.Gauge
	outboxPending   prometheus.Gauge
	reviewsOpen     *prometheus.GaugeVec

	mu       sync.RWMutex
	breakers func() []BreakerReading
}

var _ port.Metrics = (*Metrics)(nil)

func newMetrics() *Metrics {
	counter := func(name, help string, labels ...string) *prometheus.CounterVec {
		return prometheus.NewCounterVec(prometheus.CounterOpts{Name: name, Help: help}, labels)
	}
	gauge := func(name, help string, labels ...string) *prometheus.GaugeVec {
		return prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: name, Help: help}, labels)
	}
	m := &Metrics{
		reg:             prometheus.NewRegistry(),
		ticketsReceived: counter("tt_tickets_received_total", "Tickets accepted by the API.", "channel", "replayed"),
		decisions:       counter("tt_decisions_total", "Decisions by outcome.", "outcome"),
		decisionReasons: counter("tt_decision_reasons_total", "Reasons of the decisions.", "reason"),
		llmCalls:        counter("tt_llm_calls_total", "Attempts of model calls.", "stage", "provider", "route", "outcome"),
		llmTokens:       counter("tt_llm_tokens_total", "Tokens of model calls.", "stage", "provider", "route", "kind"),
		llmDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name: "tt_llm_call_duration_seconds", Help: "Duration of the attempts that reached the provider.", Buckets: callBuckets,
		}, []string{"stage", "provider", "route"}),
		llmFallback:    counter("tt_llm_fallback_total", "Moves to the next route of a chain.", "stage", "from_route", "to_route", "cause"),
		verifyFailures: counter("tt_llm_model_verify_failures_total", "Failed model checks at start.", "provider", "model"),
		routingInfo:    gauge("tt_routing_info", "The loaded routing: always 1.", "routing_version", "routing_sha256"),
		webhookDeliver: counter("tt_webhook_deliveries_total", "Outcomes of webhook delivery attempts.", "recipient", "result"),
		webhookPending: gauge("tt_webhook_pending", "Webhook deliveries waiting to be sent.", "recipient"),
		imageCache:     counter("tt_image_cache_total", "Lookups of the image result cache.", "result"),
		jobs:           counter("tt_jobs_total", "Ends of job attempts.", "result"),
		jobsReady:      prometheus.NewGauge(prometheus.GaugeOpts{Name: "tt_jobs_ready", Help: "Queued jobs that are due."}),
		outboxPending:  prometheus.NewGauge(prometheus.GaugeOpts{Name: "tt_outbox_pending", Help: "Outbox events not published yet."}),
		reviewsOpen:    gauge("tt_reviews_open", "Open review items.", "priority"),
	}
	m.reg.MustRegister(
		m.ticketsReceived, m.decisions, m.decisionReasons, m.llmCalls, m.llmTokens, m.llmDuration, m.llmFallback,
		m.verifyFailures, m.routingInfo, m.webhookDeliver, m.webhookPending, m.imageCache, m.jobs,
		m.jobsReady, m.outboxPending, m.reviewsOpen,
		breakerCollector{m: m},
		collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
	)
	for _, o := range decisionOutcomes {
		m.decisions.WithLabelValues(o)
	}
	for _, r := range jobResults {
		m.jobs.WithLabelValues(r)
	}
	for _, r := range cacheResults {
		m.imageCache.WithLabelValues(r)
	}
	for _, p := range reviewPriorities {
		m.reviewsOpen.WithLabelValues(p)
	}
	return m
}

// TicketReceived implements port.Metrics.
func (m *Metrics) TicketReceived(channel string, replayed bool) {
	m.ticketsReceived.WithLabelValues(channel, boolLabel(replayed)).Inc()
}

// Decision implements port.Metrics.
func (m *Metrics) Decision(outcome string, reasons []string) {
	m.decisions.WithLabelValues(outcome).Inc()
	for _, r := range reasons {
		m.decisionReasons.WithLabelValues(r).Inc()
	}
}

// LLMCall implements port.Metrics.
func (m *Metrics) LLMCall(c port.LLMCallMetric) {
	m.llmCalls.WithLabelValues(c.Stage, c.Provider, c.Route, c.Outcome).Inc()
	for i, n := range [...]int{c.Input, c.Output, c.CacheRead} {
		if n > 0 {
			m.llmTokens.WithLabelValues(c.Stage, c.Provider, c.Route, tokenKinds[i]).Add(float64(n))
		}
	}
	if c.Timed {
		m.llmDuration.WithLabelValues(c.Stage, c.Provider, c.Route).Observe(c.Duration.Seconds())
	}
}

// Fallback implements port.Metrics.
func (m *Metrics) Fallback(stage, fromRoute, toRoute, cause string) {
	m.llmFallback.WithLabelValues(stage, fromRoute, toRoute, cause).Inc()
}

// ImageCache implements port.Metrics.
func (m *Metrics) ImageCache(hit bool) {
	result := "miss"
	if hit {
		result = "hit"
	}
	m.imageCache.WithLabelValues(result).Inc()
}

// Job implements port.Metrics.
func (m *Metrics) Job(result string) { m.jobs.WithLabelValues(result).Inc() }

// WebhookDelivery counts the outcome of a delivery attempt (delivered, retry or dead). It has the
// shape of dispatchwebhooks.Deps.OnResult.
func (m *Metrics) WebhookDelivery(recipient, result string) {
	m.webhookDeliver.WithLabelValues(recipient, result).Inc()
}

// ModelVerifyFailure counts a failed model check of a route.
func (m *Metrics) ModelVerifyFailure(provider, model string) {
	m.verifyFailures.WithLabelValues(provider, model).Inc()
}

// SetRoutingInfo publishes the loaded routing: the version and the first 12 characters of the hash
// of the file.
func (m *Metrics) SetRoutingInfo(version, sha256hex string) {
	m.routingInfo.Reset()
	m.routingInfo.WithLabelValues(version, sha256hex[:min(len(sha256hex), routingSHALen)]).Set(1)
}

func boolLabel(b bool) string {
	if b {
		return "true"
	}
	return "false"
}

// SetBreakerSource sets the function that reads the states of the circuit breakers; it is called
// at every scrape. The guards exist only after the analyzers are built, so the source is set late.
func (m *Metrics) SetBreakerSource(f func() []BreakerReading) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.breakers = f
}

// breakerCollector reads the breaker states when the metrics are scraped.
type breakerCollector struct{ m *Metrics }

var breakerDesc = prometheus.NewDesc("tt_llm_breaker_state",
	"State of a circuit breaker: 0 closed, 1 half_open, 2 open.", []string{"scope", "name"}, nil)

func (breakerCollector) Describe(ch chan<- *prometheus.Desc) { ch <- breakerDesc }

func (c breakerCollector) Collect(ch chan<- prometheus.Metric) {
	c.m.mu.RLock()
	source := c.m.breakers
	c.m.mu.RUnlock()
	if source == nil {
		return
	}
	for _, r := range source() {
		ch <- prometheus.MustNewConstMetric(breakerDesc, prometheus.GaugeValue, float64(r.State), r.Scope, r.Name)
	}
}

// Poller refreshes the gauges that come from the database every Interval (15 s by default).
type Poller struct {
	m        *Metrics
	src      port.StatsSource
	clock    port.Clock
	interval time.Duration
	after    func(time.Duration) <-chan time.Time
	onError  func(error)
	mu       sync.Mutex          // Poll may be called while Run polls
	seen     map[string]struct{} // recipients that had a series, kept at 0 when they have no pending delivery
}

// PollInterval is the period of the polled gauges.
const PollInterval = 15 * time.Second

// PollerOptions customizes NewPoller.
type PollerOptions struct {
	// Interval defaults to PollInterval.
	Interval time.Duration
	// After replaces time.After (tests).
	After func(time.Duration) <-chan time.Time
	// Recipients are the configured webhook recipients: each has a tt_webhook_pending series from
	// the first poll, at 0 while it has nothing pending.
	Recipients []string
	// OnError receives the failure of a poll; the gauges keep their last values. It must not log
	// the error text of the database beyond a code.
	OnError func(error)
}

// NewPoller builds the poller of the gauges tt_jobs_ready, tt_outbox_pending, tt_reviews_open and
// tt_webhook_pending.
func (m *Metrics) NewPoller(src port.StatsSource, clock port.Clock, o PollerOptions) *Poller {
	if o.Interval <= 0 {
		o.Interval = PollInterval
	}
	if o.After == nil {
		o.After = time.After
	}
	p := &Poller{m: m, src: src, clock: clock, interval: o.Interval, after: o.After, onError: o.OnError, seen: map[string]struct{}{}}
	for _, id := range o.Recipients {
		p.seen[id] = struct{}{}
	}
	return p
}

// Poll reads the statistics once and sets the gauges.
func (p *Poller) Poll(ctx context.Context) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	s, err := p.src.QueueStats(ctx, p.clock.Now())
	if err != nil {
		return err
	}
	p.m.jobsReady.Set(float64(s.JobsReady))
	p.m.outboxPending.Set(float64(s.OutboxPending))
	for _, pr := range reviewPriorities {
		p.m.reviewsOpen.WithLabelValues(pr).Set(float64(s.ReviewsOpen[pr]))
	}
	for id := range s.WebhookPending {
		p.seen[id] = struct{}{}
	}
	for id := range p.seen {
		p.m.webhookPending.WithLabelValues(id).Set(float64(s.WebhookPending[id]))
	}
	return nil
}

// Run polls at once and then every interval until ctx is cancelled.
func (p *Poller) Run(ctx context.Context) {
	for {
		if err := p.Poll(ctx); err != nil && ctx.Err() == nil && p.onError != nil {
			p.onError(err)
		}
		select {
		case <-ctx.Done():
			return
		case <-p.after(p.interval):
		}
	}
}

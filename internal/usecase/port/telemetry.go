package port

import (
	"context"
	"time"
)

// Attr is one span attribute. The value is a string, an int or a bool: ticket text, subjects and
// model answers never become attributes (03 section 11).
type Attr struct {
	Key   string
	Value any
}

// StringAttr, IntAttr and BoolAttr build attributes of the three allowed kinds.
func StringAttr(key, value string) Attr    { return Attr{Key: key, Value: value} }
func IntAttr(key string, value int) Attr   { return Attr{Key: key, Value: value} }
func BoolAttr(key string, value bool) Attr { return Attr{Key: key, Value: value} }

// Span is one traced operation.
type Span interface {
	// SetAttributes adds attributes to the span.
	SetAttributes(attrs ...Attr)
	// End finishes the span.
	End()
}

// Tracer starts spans (03 section 11). The span is a child of the span found in ctx.
type Tracer interface {
	Start(ctx context.Context, name string, attrs ...Attr) (context.Context, Span)
}

// LLMCallMetric is one finished attempt of a model call, as the metrics see it. Every field is a
// bounded set of values: route ids, provider instance names and outcome codes, never an id of a
// ticket.
type LLMCallMetric struct {
	Stage    string
	Provider string
	Route    string
	Outcome  string
	// Timed is true for an attempt that reached the provider; only then Duration is observed.
	Timed    bool
	Duration time.Duration
	// Input, Output and CacheRead are the token counts of the attempt.
	Input     int
	Output    int
	CacheRead int
}

// Metrics receives the events behind the Prometheus metrics of 03 section 11 that the use cases
// own. The breaker states, the routing info, the webhook gauges and the queue gauges are read by
// the adapter itself. Implementations are safe for concurrent use.
type Metrics interface {
	// TicketReceived counts an accepted submission (tt_tickets_received_total).
	TicketReceived(channel string, replayed bool)
	// Decision counts a stored decision and each of its reasons (tt_decisions_total,
	// tt_decision_reasons_total).
	Decision(outcome string, reasons []string)
	// LLMCall counts an attempt of a model call (tt_llm_calls_total, tt_llm_tokens_total,
	// tt_llm_call_duration_seconds).
	LLMCall(c LLMCallMetric)
	// Fallback counts a move to the next route of a chain (tt_llm_fallback_total).
	Fallback(stage, fromRoute, toRoute, cause string)
	// ImageCache counts a lookup of the image result cache (tt_image_cache_total).
	ImageCache(hit bool)
	// Job counts the end of a job attempt: done, retry, dead, cancelled or lease_lost
	// (tt_jobs_total).
	Job(result string)
}

// Telemetry is what a use case needs for observability: spans and metrics. A nil value in a Deps
// struct means no telemetry; use OrNop.
type Telemetry interface {
	Tracer
	Metrics
}

type nopSpan struct{}

func (nopSpan) SetAttributes(...Attr) {}
func (nopSpan) End()                  {}

type nopTelemetry struct{}

func (nopTelemetry) Start(ctx context.Context, _ string, _ ...Attr) (context.Context, Span) {
	return ctx, nopSpan{}
}
func (nopTelemetry) TicketReceived(string, bool) {}
func (nopTelemetry) Decision(string, []string)   {}
func (nopTelemetry) LLMCall(LLMCallMetric)       {}
func (nopTelemetry) Fallback(_, _, _, _ string)  {}
func (nopTelemetry) ImageCache(bool)             {}
func (nopTelemetry) Job(string)                  {}

// NopTelemetry records nothing.
func NopTelemetry() Telemetry { return nopTelemetry{} }

// OrNop returns t, or NopTelemetry when t is nil.
func OrNop(t Telemetry) Telemetry {
	if t == nil {
		return nopTelemetry{}
	}
	return t
}

// QueueStats are the counts behind the polled gauges (tt_jobs_ready, tt_outbox_pending,
// tt_reviews_open, tt_webhook_pending).
type QueueStats struct {
	// JobsReady is the number of queued jobs that are due.
	JobsReady int
	// OutboxPending is the number of events not published yet.
	OutboxPending int
	// ReviewsOpen is the number of open review items by priority.
	ReviewsOpen map[string]int
	// WebhookPending is the number of pending webhook deliveries by recipient id.
	WebhookPending map[string]int
}

// StatsSource reads the QueueStats. now is the current time of the caller's Clock.
type StatsSource interface {
	QueueStats(ctx context.Context, now time.Time) (QueueStats, error)
}

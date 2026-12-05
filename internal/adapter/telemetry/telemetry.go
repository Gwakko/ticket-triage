// Package telemetry is the observability adapter: the Prometheus metrics and the OpenTelemetry
// spans of docs/spec/03_pipeline_and_failures.md section 11. It implements port.Telemetry for the
// use cases and serves /metrics. It never records ticket content: span attributes are set only by
// the callers with identifiers, codes and counts, and metric labels come from bounded sets.
package telemetry

import (
	"context"
	"fmt"
	"io"
	"net/http"

	"github.com/prometheus/client_golang/prometheus/promhttp"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/stdout/stdouttrace"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	oteltrace "go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"

	"github.com/Gwakko/ticket-triage/internal/usecase/port"
)

// Exporter names of TT_OTEL_EXPORTER.
const (
	ExporterNone   = "none"
	ExporterStdout = "stdout"
)

const tracerName = "github.com/Gwakko/ticket-triage"

// Options customizes New.
type Options struct {
	// Exporter is "none" (default) or "stdout".
	Exporter string
	// Stdout is where the stdout exporter writes; the process stdout is not assumed here.
	Stdout io.Writer
	// SpanExporter replaces the exporter, spans are exported synchronously (tests).
	SpanExporter sdktrace.SpanExporter
}

// Telemetry is the metrics registry and the tracer of one process.
type Telemetry struct {
	*Metrics
	tracer   oteltrace.Tracer
	shutdown func(context.Context) error
}

var _ port.Telemetry = (*Telemetry)(nil)

// New builds the telemetry of a process. It registers nothing globally.
func New(o Options) (*Telemetry, error) {
	t := &Telemetry{Metrics: newMetrics(), shutdown: func(context.Context) error { return nil }}
	switch {
	case o.SpanExporter != nil:
		tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(o.SpanExporter))
		t.tracer, t.shutdown = tp.Tracer(tracerName), tp.Shutdown
	case o.Exporter == ExporterStdout:
		if o.Stdout == nil {
			return nil, fmt.Errorf("telemetry: the stdout exporter needs a writer")
		}
		exp, err := stdouttrace.New(stdouttrace.WithWriter(o.Stdout))
		if err != nil {
			return nil, fmt.Errorf("telemetry: stdout exporter: %w", err)
		}
		tp := sdktrace.NewTracerProvider(sdktrace.WithBatcher(exp))
		t.tracer, t.shutdown = tp.Tracer(tracerName), tp.Shutdown
	case o.Exporter == ExporterNone || o.Exporter == "":
		t.tracer = noop.NewTracerProvider().Tracer(tracerName)
	default:
		return nil, fmt.Errorf("telemetry: unknown exporter %q", o.Exporter)
	}
	return t, nil
}

// Shutdown flushes the exporter.
func (t *Telemetry) Shutdown(ctx context.Context) error { return t.shutdown(ctx) }

// Handler serves the metrics in the Prometheus text format.
func (t *Telemetry) Handler() http.Handler {
	return promhttp.HandlerFor(t.reg, promhttp.HandlerOpts{})
}

// Start implements port.Tracer.
func (t *Telemetry) Start(ctx context.Context, name string, attrs ...port.Attr) (context.Context, port.Span) {
	ctx, sp := t.tracer.Start(ctx, name, oteltrace.WithAttributes(convert(attrs)...))
	return ctx, span{sp}
}

type span struct{ s oteltrace.Span }

func (s span) SetAttributes(attrs ...port.Attr) { s.s.SetAttributes(convert(attrs)...) }
func (s span) End()                             { s.s.End() }

// convert maps the three allowed attribute kinds; any other value is dropped, so that a caller
// cannot put a structure (and with it content) on a span.
func convert(attrs []port.Attr) []attribute.KeyValue {
	out := make([]attribute.KeyValue, 0, len(attrs))
	for _, a := range attrs {
		switch v := a.Value.(type) {
		case string:
			out = append(out, attribute.String(a.Key, v))
		case int:
			out = append(out, attribute.Int(a.Key, v))
		case bool:
			out = append(out, attribute.Bool(a.Key, v))
		}
	}
	return out
}

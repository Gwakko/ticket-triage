// Package log is the publisher that writes one slog line per event (docs/spec/03_pipeline_and_failures.md
// section 10.1). The line holds identifiers only, never the event data.
package log

import (
	"context"
	"log/slog"

	"github.com/Gwakko/ticket-triage/internal/usecase/port"
)

// Publisher logs events at info level.
type Publisher struct {
	logger *slog.Logger
}

var _ port.Publisher = (*Publisher)(nil)

// New creates a Publisher that writes to logger.
func New(logger *slog.Logger) *Publisher { return &Publisher{logger: logger} }

// Publish writes event_id, event_type and aggregate_id. It never fails.
func (p *Publisher) Publish(ctx context.Context, e port.Event) error {
	p.logger.InfoContext(ctx, "outbox event",
		"event_id", e.ID.String(),
		"event_type", e.Type,
		"aggregate_id", e.TicketID.String(),
	)
	return nil
}

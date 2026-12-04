package log_test

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	logpublisher "github.com/Gwakko/ticket-triage/internal/adapter/publisher/log"
	"github.com/Gwakko/ticket-triage/internal/usecase/port"
)

// 03 section 10.1: one info line with event_id, event_type and aggregate_id; nothing from the data.
func TestPublish_WritesIdentifiersOnly(t *testing.T) {
	var buf bytes.Buffer
	p := logpublisher.New(slog.New(slog.NewJSONHandler(&buf, nil)))
	event := port.Event{
		ID: uuid.New(), Type: "ticket.classified", OccurredAt: time.Date(2026, 12, 4, 9, 0, 0, 0, time.UTC), TicketID: uuid.New(),
		Data: map[string]any{"secret_marker": "customer-visible-text"},
	}

	require.NoError(t, p.Publish(context.Background(), event))

	var line map[string]any
	require.NoError(t, json.Unmarshal(buf.Bytes(), &line))
	require.Equal(t, "INFO", line["level"])
	require.Equal(t, event.ID.String(), line["event_id"])
	require.Equal(t, "ticket.classified", line["event_type"])
	require.Equal(t, event.TicketID.String(), line["aggregate_id"])
	require.NotContains(t, buf.String(), "customer-visible-text")
	require.NotContains(t, buf.String(), "secret_marker")
	require.Equal(t, 1, bytes.Count(buf.Bytes(), []byte("\n")), "one line per event")
}

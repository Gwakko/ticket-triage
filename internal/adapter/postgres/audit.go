package postgres

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/google/uuid"

	"github.com/Gwakko/ticket-triage/internal/adapter/postgres/sqlcgen"
	"github.com/Gwakko/ticket-triage/internal/usecase/port"
)

type auditRepo struct{ q *sqlcgen.Queries }

func (r auditRepo) Append(ctx context.Context, e port.AuditEntry) error {
	details := e.Details
	if details == nil {
		details = map[string]string{}
	}
	encoded, err := json.Marshal(details)
	if err != nil {
		return fmt.Errorf("encode audit details: %w", err)
	}
	return r.q.InsertAuditEntry(ctx, sqlcgen.InsertAuditEntryParams{
		OccurredAt:   e.OccurredAt,
		ActorType:    e.ActorType,
		ActorID:      e.ActorID,
		Action:       e.Action,
		TicketID:     e.TicketID,
		ReviewID:     e.ReviewID,
		AttachmentID: e.AttachmentID,
		Details:      encoded,
	})
}

func (r auditRepo) ListByTicket(ctx context.Context, ticketID uuid.UUID, afterID int64, limit int) ([]port.AuditRecord, error) {
	rows, err := r.q.ListAuditByTicket(ctx, sqlcgen.ListAuditByTicketParams{
		TicketID: &ticketID, AfterID: afterID, RowLimit: int32(limit), //nolint:gosec // bounded by the use case (1..201)
	})
	if err != nil {
		return nil, err
	}
	out := make([]port.AuditRecord, 0, len(rows))
	for _, row := range rows {
		details := map[string]string{}
		if err := json.Unmarshal(row.Details, &details); err != nil {
			return nil, fmt.Errorf("decode audit details %d: %w", row.ID, err)
		}
		out = append(out, port.AuditRecord{ID: row.ID, AuditEntry: port.AuditEntry{
			OccurredAt: row.OccurredAt, ActorType: row.ActorType, ActorID: row.ActorID, Action: row.Action,
			TicketID: row.TicketID, ReviewID: row.ReviewID, AttachmentID: row.AttachmentID, Details: details,
		}})
	}
	return out, nil
}

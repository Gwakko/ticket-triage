package postgres

import (
	"context"
	"encoding/json"
	"fmt"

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

package httpapi

import (
	"context"
	"errors"

	"github.com/Gwakko/ticket-triage/internal/adapter/httpapi/gen"
	"github.com/Gwakko/ticket-triage/internal/domain/apperr"
	"github.com/Gwakko/ticket-triage/internal/usecase/listaudit"
)

// AuditLister is the listaudit use case as seen by the HTTP adapter.
type AuditLister interface {
	Execute(ctx context.Context, in listaudit.Input) (listaudit.Output, error)
}

// ListAudit handles GET /v1/audit (04 section 2.8). The limit is checked here, the cursor by the
// use case.
func (s server) ListAudit(ctx context.Context, req gen.ListAuditRequestObject) (gen.ListAuditResponseObject, error) {
	if s.listAudit == nil {
		return nil, errNotImplemented
	}
	actor, ok := ActorFrom(ctx)
	if !ok {
		return nil, errors.New("list audit: no actor in context")
	}
	in := listaudit.Input{Actor: actor, TicketID: req.Params.TicketId}
	if l := req.Params.Limit; l != nil {
		if *l < 1 || *l > listaudit.MaxLimit {
			return nil, apperr.New(apperr.InvalidParameter, "limit must be between 1 and 200")
		}
		in.Limit = *l
	}
	if c := req.Params.Cursor; c != nil {
		in.Cursor = *c
	}
	out, err := s.listAudit.Execute(ctx, in)
	if err != nil {
		return nil, err
	}
	items := make([]gen.AuditEntry, len(out.Items))
	for i, e := range out.Items {
		items[i] = gen.AuditEntry{
			Id: e.ID, OccurredAt: e.OccurredAt, ActorType: gen.AuditEntryActorType(e.ActorType), ActorId: e.ActorID,
			Action: e.Action, TicketId: e.TicketID, ReviewId: e.ReviewID, AttachmentId: e.AttachmentID, Details: e.Details,
		}
	}
	resp := gen.ListAudit200JSONResponse{Items: items}
	if out.NextCursor != "" {
		resp.NextCursor = &out.NextCursor
	}
	return resp, nil
}

package httpapi

import (
	"context"
	"errors"

	"github.com/Gwakko/ticket-triage/internal/adapter/httpapi/gen"
	"github.com/Gwakko/ticket-triage/internal/domain/ticket"
	"github.com/Gwakko/ticket-triage/internal/usecase/cancelticket"
	"github.com/Gwakko/ticket-triage/internal/usecase/getticket"
)

// TicketGetter is the getticket use case as seen by the HTTP adapter.
type TicketGetter interface {
	Execute(ctx context.Context, in getticket.Input) (getticket.Output, error)
}

// TicketCanceller is the cancelticket use case as seen by the HTTP adapter.
type TicketCanceller interface {
	Execute(ctx context.Context, in cancelticket.Input) (cancelticket.Output, error)
}

// GetTicket handles GET /v1/tickets/{id} (04 section 2.2). Decision, classification and review
// are null until the stages that produce them exist.
func (s server) GetTicket(ctx context.Context, req gen.GetTicketRequestObject) (gen.GetTicketResponseObject, error) {
	if s.get == nil {
		return nil, errNotImplemented
	}
	actor, ok := ActorFrom(ctx)
	if !ok {
		return nil, errors.New("get ticket: no actor in context")
	}
	out, err := s.get.Execute(ctx, getticket.Input{Actor: actor, TicketID: req.Id})
	if err != nil {
		return nil, err
	}
	attachments := make([]gen.Attachment, len(out.Attachments))
	for i, a := range out.Attachments {
		attachments[i] = gen.Attachment{
			AttachmentId: a.ID,
			Ordinal:      a.Ordinal,
			State:        gen.AttachmentState(a.State),
			Filename:     a.Filename,
		}
		if a.FinalVerdict != nil {
			v := gen.AttachmentFinalVerdict(*a.FinalVerdict)
			attachments[i].FinalVerdict = &v
		}
	}
	return gen.GetTicket200JSONResponse(gen.Ticket{
		TicketId:        out.TicketID,
		Status:          gen.TicketStatus(out.Status),
		Channel:         gen.Channel(out.Channel),
		CustomerId:      string(out.CustomerID),
		CreatedAt:       out.CreatedAt,
		DecidedAt:       out.DecidedAt,
		DuplicateOf:     out.DuplicateOf,
		CancelRequested: out.CancelRequested,
		Attachments:     attachments,
	}), nil
}

// CancelTicket handles POST /v1/tickets/{id}/cancel (04 section 2.3): 200 when the ticket is
// cancelled, 202 when the request was recorded for a ticket being processed.
func (s server) CancelTicket(ctx context.Context, req gen.CancelTicketRequestObject) (gen.CancelTicketResponseObject, error) {
	if s.cancel == nil {
		return nil, errNotImplemented
	}
	actor, ok := ActorFrom(ctx)
	if !ok {
		return nil, errors.New("cancel ticket: no actor in context")
	}
	out, err := s.cancel.Execute(ctx, cancelticket.Input{Actor: actor, TicketID: req.Id})
	if err != nil {
		return nil, err
	}
	if out.Status == ticket.StatusCancelled {
		return gen.CancelTicket200JSONResponse{TicketId: out.TicketID, Status: gen.CancelResultStatus(out.Status)}, nil
	}
	return gen.CancelTicket202JSONResponse{
		TicketId:        out.TicketID,
		Status:          gen.CancelRequestedResultStatus(out.Status),
		CancelRequested: gen.CancelRequestedResultCancelRequested(out.CancelRequested),
	}, nil
}

package httpapi

import (
	"context"
	"errors"

	"github.com/Gwakko/ticket-triage/internal/adapter/httpapi/gen"
)

var errNotImplemented = errors.New("not implemented")

// stubs implements every operation by returning errNotImplemented, which the response error
// handler turns into 501 internal_error. Use cases replace them one by one.
type stubs struct{}

var _ gen.StrictServerInterface = stubs{}

func (stubs) SubmitTicket(context.Context, gen.SubmitTicketRequestObject) (gen.SubmitTicketResponseObject, error) {
	return nil, errNotImplemented
}

func (stubs) GetTicket(context.Context, gen.GetTicketRequestObject) (gen.GetTicketResponseObject, error) {
	return nil, errNotImplemented
}

func (stubs) CancelTicket(context.Context, gen.CancelTicketRequestObject) (gen.CancelTicketResponseObject, error) {
	return nil, errNotImplemented
}

func (stubs) ListReviews(context.Context, gen.ListReviewsRequestObject) (gen.ListReviewsResponseObject, error) {
	return nil, errNotImplemented
}

func (stubs) GetReview(context.Context, gen.GetReviewRequestObject) (gen.GetReviewResponseObject, error) {
	return nil, errNotImplemented
}

func (stubs) ResolveReview(context.Context, gen.ResolveReviewRequestObject) (gen.ResolveReviewResponseObject, error) {
	return nil, errNotImplemented
}

func (stubs) GetAttachmentContent(context.Context, gen.GetAttachmentContentRequestObject) (gen.GetAttachmentContentResponseObject, error) {
	return nil, errNotImplemented
}

func (stubs) ListAudit(context.Context, gen.ListAuditRequestObject) (gen.ListAuditResponseObject, error) {
	return nil, errNotImplemented
}

func (stubs) GetRouting(context.Context, gen.GetRoutingRequestObject) (gen.GetRoutingResponseObject, error) {
	return nil, errNotImplemented
}

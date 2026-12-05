package httpapi

import (
	"context"
	"errors"

	"github.com/Gwakko/ticket-triage/internal/adapter/httpapi/gen"
	"github.com/Gwakko/ticket-triage/internal/domain/apperr"
	"github.com/Gwakko/ticket-triage/internal/domain/review"
	"github.com/Gwakko/ticket-triage/internal/usecase/getreview"
	"github.com/Gwakko/ticket-triage/internal/usecase/listreviews"
	"github.com/Gwakko/ticket-triage/internal/usecase/resolvereview"
)

// ReviewLister is the listreviews use case as seen by the HTTP adapter.
type ReviewLister interface {
	Execute(ctx context.Context, in listreviews.Input) (listreviews.Output, error)
}

// ReviewGetter is the getreview use case as seen by the HTTP adapter.
type ReviewGetter interface {
	Execute(ctx context.Context, in getreview.Input) (getreview.Output, error)
}

// ReviewResolver is the resolvereview use case as seen by the HTTP adapter.
type ReviewResolver interface {
	Execute(ctx context.Context, in resolvereview.Input) (resolvereview.Output, error)
}

// ListReviews handles GET /v1/reviews (04 section 2.4). The checks of limit, status and priority
// happen here, before the use case; the cursor is checked by the use case, which owns its format.
func (s server) ListReviews(ctx context.Context, req gen.ListReviewsRequestObject) (gen.ListReviewsResponseObject, error) {
	if s.listReviews == nil {
		return nil, errNotImplemented
	}
	actor, ok := ActorFrom(ctx)
	if !ok {
		return nil, errors.New("list reviews: no actor in context")
	}
	in := listreviews.Input{Actor: actor}
	if p := req.Params.Status; p != nil {
		if !review.Status(*p).Valid() {
			return nil, apperr.New(apperr.InvalidParameter, "status must be open or resolved")
		}
		in.Status = string(*p)
	}
	if p := req.Params.Priority; p != nil {
		if _, err := review.ParsePriority(string(*p)); err != nil {
			return nil, apperr.New(apperr.InvalidParameter, "priority must be critical, high, normal or low")
		}
		in.Priority = string(*p)
	}
	if l := req.Params.Limit; l != nil {
		if *l < 1 || *l > listreviews.MaxLimit {
			return nil, apperr.New(apperr.InvalidParameter, "limit must be between 1 and 100")
		}
		in.Limit = *l
	}
	if c := req.Params.Cursor; c != nil {
		in.Cursor = *c
	}
	out, err := s.listReviews.Execute(ctx, in)
	if err != nil {
		return nil, err
	}
	items := make([]gen.ReviewSummary, len(out.Items))
	for i, it := range out.Items {
		items[i] = gen.ReviewSummary{
			ReviewId: it.ReviewID, TicketId: it.TicketID, Kind: gen.ReviewKind(it.Kind), Priority: gen.Priority(it.Priority),
			Reasons: it.Reasons, Status: gen.ReviewStatus(it.Status), Version: it.Version, CreatedAt: it.CreatedAt,
		}
	}
	resp := gen.ListReviews200JSONResponse{Items: items}
	if out.NextCursor != "" {
		resp.NextCursor = &out.NextCursor
	}
	return resp, nil
}

// GetReview handles GET /v1/reviews/{id} (04 section 2.5).
func (s server) GetReview(ctx context.Context, req gen.GetReviewRequestObject) (gen.GetReviewResponseObject, error) {
	if s.getReview == nil {
		return nil, errNotImplemented
	}
	actor, ok := ActorFrom(ctx)
	if !ok {
		return nil, errors.New("get review: no actor in context")
	}
	out, err := s.getReview.Execute(ctx, getreview.Input{Actor: actor, ReviewID: req.Id})
	if err != nil {
		return nil, err
	}
	return gen.GetReview200JSONResponse(reviewDetailDTO(out)), nil
}

// ResolveReview handles POST /v1/reviews/{id}/resolve (04 section 2.6).
func (s server) ResolveReview(ctx context.Context, req gen.ResolveReviewRequestObject) (gen.ResolveReviewResponseObject, error) {
	if s.resolveReview == nil {
		return nil, errNotImplemented
	}
	actor, ok := ActorFrom(ctx)
	if !ok {
		return nil, errors.New("resolve review: no actor in context")
	}
	if req.Body == nil {
		return nil, apperr.New(apperr.InvalidJSON, "the request body is required")
	}
	b := req.Body
	in := resolvereview.Input{
		Actor: actor, ReviewID: req.Id, IdempotencyKey: req.Params.IdempotencyKey,
		ExpectedVersion: b.ExpectedVersion, Resolution: string(b.Resolution),
	}
	if b.Note != nil {
		in.Note = *b.Note
	}
	if b.Final != nil {
		f := review.LabelsInput{
			Category: string(b.Final.Category), Importance: string(b.Final.Importance), Urgency: string(b.Final.Urgency),
			IsClaim: b.Final.IsClaim, Action: string(b.Final.Action),
		}
		if b.Final.TemplateId != nil {
			t := string(*b.Final.TemplateId)
			f.TemplateID = &t
		}
		in.Final = &f
	}
	if b.AttachmentVerdicts != nil {
		for _, v := range *b.AttachmentVerdicts {
			in.AttachmentVerdicts = append(in.AttachmentVerdicts, resolvereview.VerdictInput{AttachmentID: v.AttachmentId, Verdict: string(v.Verdict)})
		}
	}
	out, err := s.resolveReview.Execute(ctx, in)
	if err != nil {
		return nil, err
	}
	resp := gen.ResolveReview200JSONResponse{Body: reviewDetailDTO(out.Review)}
	if out.Replayed {
		replayed := "true"
		resp.Headers.IdempotentReplayed = &replayed
	}
	return resp, nil
}

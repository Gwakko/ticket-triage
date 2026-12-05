// Package resolvereview implements closing a review item (docs/spec/04_api.md section 2.6 and
// 01_domain_and_schemas.md section 2.6). One transaction locks the item and then its ticket, applies
// review.Resolve, moves the attachments by the verdicts of the reviewer, resolves the ticket and
// writes the audit records and the outbox event.
package resolvereview

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/Gwakko/ticket-triage/internal/domain/apperr"
	"github.com/Gwakko/ticket-triage/internal/domain/attachment"
	"github.com/Gwakko/ticket-triage/internal/domain/review"
	"github.com/Gwakko/ticket-triage/internal/domain/ticket"
	"github.com/Gwakko/ticket-triage/internal/usecase/port"
	"github.com/Gwakko/ticket-triage/internal/usecase/ticketview"
)

// Deps are the collaborators of the use case.
type Deps struct {
	Tx    port.TxRunner
	Clock port.Clock
	IDs   port.IDGen
}

// UseCase closes review items.
type UseCase struct {
	d Deps
}

// New builds the use case.
func New(d Deps) *UseCase { return &UseCase{d: d} }

// VerdictInput is one attachment verdict of a request, not yet checked.
type VerdictInput struct {
	AttachmentID uuid.UUID
	Verdict      string
}

// Input is a request to close an item. Final is nil for an approval.
type Input struct {
	Actor              port.Actor
	ReviewID           uuid.UUID
	IdempotencyKey     string
	ExpectedVersion    int64
	Resolution         string
	Final              *review.LabelsInput
	AttachmentVerdicts []VerdictInput
	Note               string
}

// Output is the representation of the closed item (04 section 2.5). Replayed is true when the item
// was already closed by the same request (same idempotency key and same body).
type Output struct {
	ticketview.Review
	Replayed bool
}

// Execute closes the item.
//
// A closed item answers by the idempotency key (04 section 2.6, step 1): the same key and the same
// body hash give the current representation with Replayed; the same key with another body is
// idempotency_key_reused; another key goes to review.Resolve, which answers review_closed (or
// version_conflict for a request that has not seen the closing).
func (u *UseCase) Execute(ctx context.Context, in Input) (Output, error) {
	if in.Actor.Role != port.RoleReviewer {
		return Output{}, apperr.New(apperr.Forbidden, "the role cannot resolve review items")
	}
	if _, err := ticket.ParseIdempotencyKey(in.IdempotencyKey); err != nil {
		return Output{}, err
	}
	cmd, err := command(in)
	if err != nil {
		return Output{}, err
	}
	var out Output
	err = u.d.Tx.InTx(ctx, func(ctx context.Context, tx port.Tx) error {
		item, err := tx.Reviews.GetForUpdate(ctx, in.ReviewID)
		if errors.Is(err, port.ErrNotFound) {
			return apperr.New(apperr.ReviewNotFound, "review item not found")
		}
		if err != nil {
			return fmt.Errorf("load review: %w", err)
		}
		t, err := tx.Tickets.GetForUpdate(ctx, item.TicketID)
		if err != nil {
			return fmt.Errorf("lock ticket of review %s: %w", item.ID, err)
		}
		if item.Status == review.StatusResolved && item.ResolveIdempotencyKey == in.IdempotencyKey {
			if item.ResolveRequestSHA256 != cmd.RequestSHA256 {
				return apperr.New(apperr.IdempotencyKeyReused, "the idempotency key was used with another request body")
			}
			rv, err := ticketview.BuildReview(ctx, tx, item)
			out = Output{Review: rv, Replayed: true}
			return err
		}
		views, err := tx.Attachments.ListByTicket(ctx, t.ID)
		if err != nil {
			return fmt.Errorf("load attachments: %w", err)
		}
		cmd.Attachments = make([]review.TicketAttachment, len(views))
		states := make(map[uuid.UUID]attachment.State, len(views))
		for i, v := range views {
			cmd.Attachments[i] = review.TicketAttachment{ID: v.ID, State: v.State}
			states[v.ID] = v.State
		}
		proposed := item.Proposed
		now := u.d.Clock.Now()
		if err := item.Resolve(cmd, now); err != nil {
			return err
		}
		if err := u.apply(ctx, tx, &t, item, proposed, states, in.Actor, now); err != nil {
			return err
		}
		rv, err := ticketview.BuildReview(ctx, tx, item)
		out = Output{Review: rv}
		return err
	})
	if err != nil {
		return Output{}, err
	}
	return out, nil
}

// apply stores the closing: the item, the attachment states, the ticket, the audit and the event.
func (u *UseCase) apply(ctx context.Context, tx port.Tx, t *ticket.Ticket, item review.ReviewItem, proposed review.Labels,
	states map[uuid.UUID]attachment.State, actor port.Actor, now time.Time) error {
	if err := tx.Reviews.SaveResolution(ctx, item); err != nil {
		return fmt.Errorf("save resolution: %w", err)
	}
	ticketID, reviewID := t.ID, item.ID
	changed := review.ChangedFields(proposed, *item.Final)
	if err := tx.Audit.Append(ctx, port.AuditEntry{
		OccurredAt: now, ActorType: port.ActorTypeAPIKey, ActorID: actor.KeyName, Action: "review.resolved",
		TicketID: &ticketID, ReviewID: &reviewID,
		Details: map[string]string{
			"resolution": string(*item.Resolution), "final_action": string(item.Final.Action),
			"changed_fields": strings.Join(changed, ","),
		},
	}); err != nil {
		return fmt.Errorf("audit review.resolved: %w", err)
	}
	ids := make([]uuid.UUID, 0, len(item.AttachmentVerdicts))
	for id := range item.AttachmentVerdicts {
		ids = append(ids, id)
	}
	slices.SortFunc(ids, func(a, b uuid.UUID) int { return slices.Compare(a[:], b[:]) })
	for _, id := range ids {
		from, to := states[id], item.AttachmentVerdicts[id].State()
		if from == to {
			continue
		}
		if !attachment.CanTransition(from, to) {
			return fmt.Errorf("attachment %s: transition %s to %s is not allowed", id, from, to)
		}
		ok, err := tx.Attachments.SetReviewState(ctx, id, from, to, now)
		if err != nil {
			return fmt.Errorf("move attachment %s: %w", id, err)
		}
		if !ok {
			return fmt.Errorf("attachment %s is no longer %s", id, from)
		}
		attachmentID := id
		if err := tx.Audit.Append(ctx, port.AuditEntry{
			OccurredAt: now, ActorType: port.ActorTypeAPIKey, ActorID: actor.KeyName, Action: "attachment.verdict_changed",
			TicketID: &ticketID, ReviewID: &reviewID, AttachmentID: &attachmentID,
			Details: map[string]string{"from_state": string(from), "to_state": string(to)},
		}); err != nil {
			return fmt.Errorf("audit attachment.verdict_changed: %w", err)
		}
	}
	if err := t.Resolve(now); err != nil {
		return fmt.Errorf("resolve ticket: %w", err)
	}
	if err := tx.Tickets.UpdateState(ctx, *t); err != nil {
		return fmt.Errorf("save ticket: %w", err)
	}
	eventID, err := u.d.IDs.NewID()
	if err != nil {
		return fmt.Errorf("generate event id: %w", err)
	}
	if err := tx.Outbox.Add(ctx, port.OutboxEvent{
		ID: eventID, Type: "ticket.review_resolved", AggregateID: t.ID, CreatedAt: now,
		Payload: map[string]any{
			"review_id": item.ID.String(), "resolution": string(*item.Resolution),
			"final": finalPayload(*item.Final), "resolved_by": *item.ResolvedBy,
		},
	}); err != nil {
		return fmt.Errorf("add outbox event: %w", err)
	}
	return nil
}

func finalPayload(l review.Labels) map[string]any {
	var tmpl any
	if l.TemplateID != nil {
		tmpl = string(*l.TemplateID)
	}
	return map[string]any{
		"category": string(l.Category), "importance": string(l.Importance), "urgency": string(l.Urgency),
		"is_claim": l.IsClaim, "action": string(l.Action), "template_id": tmpl,
	}
}

// command parses the request into a domain command and computes the hash of its canonical form.
func command(in Input) (review.ResolveCommand, error) {
	cmd := review.ResolveCommand{
		ExpectedVersion: in.ExpectedVersion, Note: in.Note, ResolvedBy: in.Actor.KeyName, IdempotencyKey: in.IdempotencyKey,
	}
	res, err := review.ParseResolution(in.Resolution)
	if err != nil {
		return review.ResolveCommand{}, apperr.New(apperr.ValidationFailed, "invalid resolution",
			apperr.Field{Field: "resolution", Code: review.FieldInvalidEnum})
	}
	cmd.Resolution = res
	if in.Final != nil {
		l, err := review.ParseLabels("final", *in.Final)
		if err != nil {
			return review.ResolveCommand{}, err
		}
		cmd.Final = &l
	}
	for i, v := range in.AttachmentVerdicts {
		verdict, err := review.ParseAttachmentVerdict(v.Verdict)
		if err != nil {
			return review.ResolveCommand{}, apperr.New(apperr.ValidationFailed, "invalid attachment verdict",
				apperr.Field{Field: fmt.Sprintf("attachment_verdicts[%d].verdict", i), Code: review.FieldInvalidEnum})
		}
		cmd.Verdicts = append(cmd.Verdicts, review.VerdictEntry{AttachmentID: v.AttachmentID, Verdict: verdict})
	}
	cmd.RequestSHA256 = requestHash(in)
	return cmd, nil
}

// requestHash is the SHA-256 of the canonical JSON of the request body (04 section 2.6): keys
// sorted, no whitespace, the verdicts ordered by attachment id.
func requestHash(in Input) [32]byte {
	verdicts := make([]map[string]string, 0, len(in.AttachmentVerdicts))
	sorted := slices.Clone(in.AttachmentVerdicts)
	slices.SortFunc(sorted, func(a, b VerdictInput) int { return slices.Compare(a.AttachmentID[:], b.AttachmentID[:]) })
	for _, v := range sorted {
		verdicts = append(verdicts, map[string]string{"attachment_id": v.AttachmentID.String(), "verdict": v.Verdict})
	}
	body := map[string]any{
		"expected_version": in.ExpectedVersion, "resolution": in.Resolution, "note": in.Note,
		"attachment_verdicts": verdicts,
	}
	if in.Final != nil {
		body["final"] = map[string]any{
			"category": in.Final.Category, "importance": in.Final.Importance, "urgency": in.Final.Urgency,
			"is_claim": in.Final.IsClaim, "action": in.Final.Action, "template_id": in.Final.TemplateID,
		}
	}
	raw, err := json.Marshal(body)
	if err != nil { // strings, numbers and booleans cannot fail
		panic(fmt.Sprintf("encode the request body: %v", err))
	}
	return sha256.Sum256(raw)
}

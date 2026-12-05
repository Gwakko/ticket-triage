package resolvereview_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/Gwakko/ticket-triage/internal/domain/apperr"
	"github.com/Gwakko/ticket-triage/internal/domain/attachment"
	"github.com/Gwakko/ticket-triage/internal/domain/classification"
	"github.com/Gwakko/ticket-triage/internal/domain/policy"
	"github.com/Gwakko/ticket-triage/internal/domain/review"
	"github.com/Gwakko/ticket-triage/internal/domain/ticket"
	"github.com/Gwakko/ticket-triage/internal/testkit"
	"github.com/Gwakko/ticket-triage/internal/testkit/memstore"
	"github.com/Gwakko/ticket-triage/internal/usecase/port"
	"github.com/Gwakko/ticket-triage/internal/usecase/resolvereview"
)

var (
	start    = time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
	reviewer = port.Actor{KeyName: "svc-reviewer", Role: port.RoleReviewer}
	intake   = port.Actor{KeyName: "svc-intake", Role: port.RoleIntake}
)

const key = "resolve-key-1"

type rig struct {
	store *memstore.Store
	clock *testkit.FakeClock
	uc    *resolvereview.UseCase
	tk    ticket.Ticket
	item  review.ReviewItem
}

func refund() review.Labels {
	return review.Labels{
		Category: classification.CategoryRefundRequest, Importance: classification.ImportanceMedium,
		Urgency: classification.UrgencyNormal, IsClaim: true, Action: classification.ActionRefund,
	}
}

// newRig stores an in_review ticket with an open needs_approval item that proposes a refund.
func newRig(t *testing.T, kind review.Kind, proposed review.Labels) *rig {
	t.Helper()
	store := memstore.New()
	clock := testkit.NewFakeClock(start.Add(time.Hour))
	tk := store.AddTicket("svc-intake", ticket.StatusInReview, start)
	item := store.AddReview(tk, kind, review.PriorityHigh, proposed, start, policy.ReasonActionRequiresApproval)
	return &rig{
		store: store, clock: clock, tk: tk, item: item,
		uc: resolvereview.New(resolvereview.Deps{Tx: store, Clock: clock, IDs: memstore.IDs{}}),
	}
}

func (r *rig) addAttachment(state attachment.State, ordinal int) uuid.UUID {
	id := uuid.New()
	r.store.AddAttachment(port.AttachmentRecord{Attachment: attachment.Attachment{
		ID: id, TicketID: r.tk.ID, Ordinal: ordinal, Filename: "f.png", State: state,
	}})
	return id
}

func (r *rig) approve() resolvereview.Input {
	return resolvereview.Input{Actor: reviewer, ReviewID: r.item.ID, IdempotencyKey: key, ExpectedVersion: 1, Resolution: "approved"}
}

func override(action, tmpl string) *review.LabelsInput {
	in := &review.LabelsInput{Category: "delivery", Importance: "medium", Urgency: "normal", Action: action}
	if tmpl != "" {
		in.TemplateID = &tmpl
	}
	return in
}

func (r *rig) override() resolvereview.Input {
	in := r.approve()
	in.Resolution = "overridden"
	in.Final = override("reply_template", "order_status")
	return in
}

func (r *rig) audit(action string) []port.AuditEntry {
	var out []port.AuditEntry
	for _, e := range r.store.Audit {
		if e.Action == action {
			out = append(out, e)
		}
	}
	return out
}

func requireCode(t *testing.T, err error, code apperr.Code) {
	t.Helper()
	require.True(t, apperr.Is(err, code), "want %s, got %v", code, err)
}

// untouched asserts a rejected request left no trace.
func (r *rig) untouched(t *testing.T) {
	t.Helper()
	require.Equal(t, review.StatusOpen, r.store.ReviewItem(r.item.ID).Status)
	require.Equal(t, int64(1), r.store.ReviewItem(r.item.ID).Version)
	got, _ := r.store.Ticket(r.tk.ID)
	require.Equal(t, ticket.StatusInReview, got.Status)
	require.Empty(t, r.audit("review.resolved"))
	require.Empty(t, r.store.Outbox)
}

func TestApprovalResolvesTheItemAndTheTicket(t *testing.T) {
	r := newRig(t, review.KindNeedsApproval, refund())

	out, err := r.uc.Execute(context.Background(), r.approve())

	require.NoError(t, err)
	require.False(t, out.Replayed)
	require.Equal(t, review.StatusResolved, out.Item.Status)
	require.Equal(t, int64(2), out.Item.Version)
	require.Equal(t, review.ResolutionApproved, *out.Item.Resolution)
	require.True(t, out.Item.Final.Equal(refund()), "an approval keeps the proposal")
	require.Equal(t, "svc-reviewer", *out.Item.ResolvedBy)
	require.Equal(t, r.clock.Now(), *out.Item.ResolvedAt)
	got, _ := r.store.Ticket(r.tk.ID)
	require.Equal(t, ticket.StatusResolved, got.Status)

	// Audit: one review.resolved by the API key with no changed fields.
	logged := r.audit("review.resolved")
	require.Len(t, logged, 1)
	require.Equal(t, port.ActorTypeAPIKey, logged[0].ActorType)
	require.Equal(t, "svc-reviewer", logged[0].ActorID)
	require.Equal(t, r.item.ID, *logged[0].ReviewID)
	require.Equal(t, r.tk.ID, *logged[0].TicketID)
	require.Equal(t, map[string]string{"resolution": "approved", "final_action": "refund", "changed_fields": ""}, logged[0].Details)

	// Outbox: one ticket.review_resolved with the final labels and the resolver.
	require.Len(t, r.store.Outbox, 1)
	ev := r.store.Outbox[0]
	require.Equal(t, "ticket.review_resolved", ev.Type)
	require.Equal(t, r.tk.ID, ev.AggregateID)
	require.Equal(t, r.item.ID.String(), ev.Payload["review_id"])
	require.Equal(t, "approved", ev.Payload["resolution"])
	require.Equal(t, "svc-reviewer", ev.Payload["resolved_by"])
	require.Equal(t, "refund", ev.Payload["final"].(map[string]any)["action"])
}

func TestAnOverrideStoresTheFinalLabelsAndNamesTheChangedOnes(t *testing.T) {
	r := newRig(t, review.KindNeedsApproval, refund())

	out, err := r.uc.Execute(context.Background(), r.override())

	require.NoError(t, err)
	require.Equal(t, review.ResolutionOverridden, *out.Item.Resolution)
	require.Equal(t, classification.CategoryDelivery, out.Item.Final.Category)
	require.Equal(t, classification.TemplateOrderStatus, *out.Item.Final.TemplateID)
	logged := r.audit("review.resolved")
	require.Equal(t, "category,is_claim,action,template_id", logged[0].Details["changed_fields"])
	require.Equal(t, "reply_template", logged[0].Details["final_action"])
	require.Equal(t, "order_status", r.store.Outbox[0].Payload["final"].(map[string]any)["template_id"])
}

func TestAnItemWithoutAProposalCanBeOverridden(t *testing.T) {
	r := newRig(t, review.KindNeedsHuman, review.Labels{})
	out, err := r.uc.Execute(context.Background(), r.override())
	require.NoError(t, err)
	require.Equal(t, review.StatusResolved, out.Item.Status)
}

func TestApproveNotAllowed(t *testing.T) {
	t.Run("needs_human", func(t *testing.T) {
		r := newRig(t, review.KindNeedsHuman, refund())
		_, err := r.uc.Execute(context.Background(), r.approve())
		requireCode(t, err, apperr.ApproveNotAllowed)
		r.untouched(t)
	})
	for _, action := range []classification.Action{classification.ActionEscalate, classification.ActionNone} {
		t.Run(string(action), func(t *testing.T) {
			l := refund()
			l.Action = action
			r := newRig(t, review.KindNeedsApproval, l)
			_, err := r.uc.Execute(context.Background(), r.approve())
			requireCode(t, err, apperr.ApproveNotAllowed)
			r.untouched(t)
		})
	}
}

func TestInvalidBodiesAreValidationFailedAndChangeNothing(t *testing.T) {
	r := newRig(t, review.KindNeedsApproval, refund())
	approveWithFinal := r.approve()
	approveWithFinal.Final = override("refund", "")
	overrideWithoutFinal := r.approve()
	overrideWithoutFinal.Resolution = "overridden"
	mismatch := r.override()
	mismatch.Final = override("refund", "order_status")
	badEnum := r.override()
	badEnum.Final.Category = "fax"
	badResolution := r.approve()
	badResolution.Resolution = "maybe"
	longNote := r.approve()
	longNote.Note = string(make([]rune, 1001))
	for i := range []rune(longNote.Note) {
		_ = i
	}
	longNote.Note = repeat("x", 1001)

	for name, in := range map[string]resolvereview.Input{
		"approved with final":    approveWithFinal,
		"overridden without":     overrideWithoutFinal,
		"refund with a template": mismatch,
		"unknown category":       badEnum,
		"unknown resolution":     badResolution,
		"note over 1000 runes":   longNote,
		"unknown attachment":     withVerdict(r.override(), uuid.New(), "clear"),
		"unknown verdict value":  withVerdict(r.override(), r.addAttachment(attachment.StateRestricted, 0), "maybe"),
	} {
		_, err := r.uc.Execute(context.Background(), in)
		requireCode(t, err, apperr.ValidationFailed)
		r.untouched(t)
		_ = name
	}
}

func repeat(s string, n int) string {
	out := ""
	for range n {
		out += s
	}
	return out
}

func withVerdict(in resolvereview.Input, id uuid.UUID, verdict string) resolvereview.Input {
	in.AttachmentVerdicts = append(in.AttachmentVerdicts, resolvereview.VerdictInput{AttachmentID: id, Verdict: verdict})
	return in
}

func TestValidationFieldsPointAtTheFinalObject(t *testing.T) {
	r := newRig(t, review.KindNeedsApproval, refund())
	in := r.approve()
	in.Final = override("refund", "")

	_, err := r.uc.Execute(context.Background(), in)

	var ae *apperr.Error
	require.ErrorAs(t, err, &ae)
	require.Equal(t, []apperr.Field{{Field: "final", Code: "must_be_absent"}}, ae.Fields)
}

func TestAttachmentVerdictsMoveTheAttachmentsAndAreAudited(t *testing.T) {
	r := newRig(t, review.KindNeedsHuman, review.Labels{})
	quarantined := r.addAttachment(attachment.StateQuarantined, 0)
	restricted := r.addAttachment(attachment.StateRestricted, 1)
	clear := r.addAttachment(attachment.StateClear, 2)
	pending := r.addAttachment(attachment.StatePending, 3)
	in := r.override()
	in.AttachmentVerdicts = []resolvereview.VerdictInput{
		{AttachmentID: quarantined, Verdict: "clear"},      // EC-63
		{AttachmentID: restricted, Verdict: "quarantined"}, // restricted to quarantined
		{AttachmentID: clear, Verdict: "clear"},            // no change: no audit
	}

	out, err := r.uc.Execute(context.Background(), in)

	require.NoError(t, err)
	require.Equal(t, attachment.StateClear, r.store.AttachmentState(quarantined))
	require.Equal(t, attachment.StateQuarantined, r.store.AttachmentState(restricted))
	require.Equal(t, attachment.StateClear, r.store.AttachmentState(clear))
	require.Equal(t, attachment.StatePending, r.store.AttachmentState(pending))
	changed := r.audit("attachment.verdict_changed")
	require.Len(t, changed, 2, "only a change of state is audited")
	byAttachment := map[uuid.UUID]map[string]string{}
	for _, e := range changed {
		require.Equal(t, port.ActorTypeAPIKey, e.ActorType)
		require.Equal(t, "svc-reviewer", e.ActorID)
		require.Equal(t, r.item.ID, *e.ReviewID)
		byAttachment[*e.AttachmentID] = e.Details
	}
	require.Equal(t, map[string]string{"from_state": "quarantined", "to_state": "clear"}, byAttachment[quarantined])
	require.Equal(t, map[string]string{"from_state": "restricted", "to_state": "quarantined"}, byAttachment[restricted])
	require.Len(t, out.Item.AttachmentVerdicts, 3)
	for _, a := range out.Attachments {
		if a.ID == quarantined {
			require.Equal(t, attachment.StateClear, a.State, "the representation shows the new state")
		}
	}
}

func TestEveryRestrictedOrQuarantinedAttachmentNeedsAVerdict(t *testing.T) {
	r := newRig(t, review.KindNeedsHuman, review.Labels{})
	restricted := r.addAttachment(attachment.StateRestricted, 0)
	r.addAttachment(attachment.StateQuarantined, 1)
	in := r.override()
	in.AttachmentVerdicts = []resolvereview.VerdictInput{{AttachmentID: restricted, Verdict: "clear"}}

	_, err := r.uc.Execute(context.Background(), in)

	requireCode(t, err, apperr.AttachmentVerdictRequired)
	r.untouched(t)
	require.Equal(t, attachment.StateRestricted, r.store.AttachmentState(restricted), "no attachment was moved")
}

func TestAReplayWithTheSameKeyAndBodyReturnsTheRepresentationWithoutNewRecords(t *testing.T) {
	r := newRig(t, review.KindNeedsApproval, refund())
	first, err := r.uc.Execute(context.Background(), r.override())
	require.NoError(t, err)
	auditBefore, outboxBefore := len(r.store.Audit), len(r.store.Outbox)
	r.clock.Advance(time.Hour)

	second, err := r.uc.Execute(context.Background(), r.override())

	require.NoError(t, err)
	require.True(t, second.Replayed)
	require.Equal(t, first.Item, second.Item, "the same stored item, resolved_at is not moved")
	require.Len(t, r.store.Audit, auditBefore, "no second review.resolved")
	require.Len(t, r.store.Outbox, outboxBefore, "no second event")
	require.Len(t, r.audit("review.resolved"), 1)
}

func TestAReplayIgnoresTheOrderOfTheVerdicts(t *testing.T) {
	r := newRig(t, review.KindNeedsHuman, review.Labels{})
	a := r.addAttachment(attachment.StateRestricted, 0)
	b := r.addAttachment(attachment.StateQuarantined, 1)
	in := r.override()
	in.AttachmentVerdicts = []resolvereview.VerdictInput{{AttachmentID: a, Verdict: "clear"}, {AttachmentID: b, Verdict: "clear"}}
	_, err := r.uc.Execute(context.Background(), in)
	require.NoError(t, err)

	in.AttachmentVerdicts = []resolvereview.VerdictInput{{AttachmentID: b, Verdict: "clear"}, {AttachmentID: a, Verdict: "clear"}}
	out, err := r.uc.Execute(context.Background(), in)

	require.NoError(t, err)
	require.True(t, out.Replayed, "the canonical body does not depend on the order of the list")
}

func TestTheSameKeyWithAnotherBodyIsIdempotencyKeyReused(t *testing.T) {
	r := newRig(t, review.KindNeedsApproval, refund())
	_, err := r.uc.Execute(context.Background(), r.approve())
	require.NoError(t, err)
	other := r.override() // same key, other body

	_, err = r.uc.Execute(context.Background(), other)

	requireCode(t, err, apperr.IdempotencyKeyReused)
	require.Equal(t, review.ResolutionApproved, *r.store.ReviewItem(r.item.ID).Resolution, "data unchanged")
}

func TestAnotherKeyOnAClosedItemIsReviewClosedOrVersionConflict(t *testing.T) {
	r := newRig(t, review.KindNeedsApproval, refund())
	_, err := r.uc.Execute(context.Background(), r.approve())
	require.NoError(t, err)
	before := r.store.ReviewItem(r.item.ID)

	in := r.override()
	in.IdempotencyKey = "another-key-1"
	in.ExpectedVersion = 2 // the reviewer has seen the closed item
	_, err = r.uc.Execute(context.Background(), in)
	requireCode(t, err, apperr.ReviewClosed)

	in.ExpectedVersion = 1 // the reviewer lost a race: it still holds the open version
	_, err = r.uc.Execute(context.Background(), in)
	requireCode(t, err, apperr.VersionConflict)

	require.Equal(t, before, r.store.ReviewItem(r.item.ID), "the closed item did not change")
}

func TestAStaleVersionOnAnOpenItemIsVersionConflict(t *testing.T) {
	r := newRig(t, review.KindNeedsApproval, refund())
	in := r.approve()
	in.ExpectedVersion = 5
	_, err := r.uc.Execute(context.Background(), in)
	requireCode(t, err, apperr.VersionConflict)
	r.untouched(t)
}

func TestRequestErrorsBeforeAnyRead(t *testing.T) {
	r := newRig(t, review.KindNeedsApproval, refund())
	in := r.approve()
	in.Actor = intake
	_, err := r.uc.Execute(context.Background(), in)
	requireCode(t, err, apperr.Forbidden)

	in = r.approve()
	in.IdempotencyKey = "short"
	_, err = r.uc.Execute(context.Background(), in)
	requireCode(t, err, apperr.InvalidIdempotencyKey)

	in = r.approve()
	in.ReviewID = uuid.New()
	_, err = r.uc.Execute(context.Background(), in)
	requireCode(t, err, apperr.ReviewNotFound)
	r.untouched(t)
}

func TestAFailureWhileSavingRollsEverythingBack(t *testing.T) {
	r := newRig(t, review.KindNeedsHuman, review.Labels{})
	a := r.addAttachment(attachment.StateQuarantined, 0)
	in := r.override()
	in.AttachmentVerdicts = []resolvereview.VerdictInput{{AttachmentID: a, Verdict: "clear"}}
	// A ticket that is not in review cannot be resolved: the failure comes after the item and the
	// attachment were written, in the same transaction.
	r.tk.Status = ticket.StatusProcessing
	r.store.SetTicket(r.tk)

	_, err := r.uc.Execute(context.Background(), in)

	require.Error(t, err)
	require.Equal(t, review.StatusOpen, r.store.ReviewItem(r.item.ID).Status, "the item is open again")
	require.Equal(t, attachment.StateQuarantined, r.store.AttachmentState(a))
	require.Empty(t, r.audit("review.resolved"))
	require.Empty(t, r.audit("attachment.verdict_changed"))
	require.Empty(t, r.store.Outbox)
}

package review

import (
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/Gwakko/ticket-triage/internal/domain/apperr"
	"github.com/Gwakko/ticket-triage/internal/domain/attachment"
	"github.com/Gwakko/ticket-triage/internal/domain/classification"
)

// MaxNoteRunes is the limit of the reviewer note.
const MaxNoteRunes = 1000

// Field names reported by Resolve.
const (
	fieldFinal             = "final"
	fieldAttachmentVerdict = "attachment_verdicts"
	fieldNote              = "note"
	fieldResolution        = "resolution"
)

// ReviewItem is the queue entry of a ticket; there is one per ticket. Build a new one with NewItem
// and close it with Resolve; the repository fills the fields of a stored one.
type ReviewItem struct {
	ID, TicketID uuid.UUID
	Kind         Kind
	Priority     Priority
	Status       Status
	// Version is 1 at creation and grows by one when the item is closed.
	Version int64
	// Proposed is the snapshot of the proposal; zero when the ticket had no classification.
	Proposed Labels
	// Resolution, Final, ResolvedBy and ResolvedAt are set once the item is resolved. Final equals
	// Proposed after an approval.
	Resolution *Resolution
	Final      *Labels
	// AttachmentVerdicts holds the verdicts of the reviewer by attachment id.
	AttachmentVerdicts map[uuid.UUID]AttachmentVerdict
	ResolvedBy         *string
	ResolvedAt         *time.Time
	Note               string
	// ResolveIdempotencyKey and ResolveRequestSHA256 identify the request that closed the item.
	ResolveIdempotencyKey string
	ResolveRequestSHA256  [32]byte
	CreatedAt             time.Time
}

// NewItem builds an open review item of version 1.
func NewItem(id, ticketID uuid.UUID, kind Kind, priority Priority, proposed Labels, now time.Time) (ReviewItem, error) {
	if !kind.Valid() {
		return ReviewItem{}, fmt.Errorf("review item: invalid kind %q", kind)
	}
	if !priority.Valid() {
		return ReviewItem{}, fmt.Errorf("review item: invalid priority %q", priority)
	}
	return ReviewItem{
		ID: id, TicketID: ticketID, Kind: kind, Priority: priority, Status: StatusOpen, Version: 1,
		Proposed: proposed, CreatedAt: now,
	}, nil
}

// VerdictEntry is one attachment verdict of a request, in request order.
type VerdictEntry struct {
	AttachmentID uuid.UUID
	Verdict      AttachmentVerdict
}

// TicketAttachment is an attachment of the ticket of the item with its current state.
type TicketAttachment struct {
	ID    uuid.UUID
	State attachment.State
}

// ResolveCommand is a request to close an item.
type ResolveCommand struct {
	ExpectedVersion int64
	Resolution      Resolution
	// Final is required for overridden and must be nil for approved.
	Final    *Labels
	Verdicts []VerdictEntry
	Note     string
	// ResolvedBy is the name of the API key.
	ResolvedBy     string
	IdempotencyKey string
	RequestSHA256  [32]byte
	// Attachments are all attachments of the ticket.
	Attachments []TicketAttachment
}

// Resolve closes the item (01 section 2.6). The checks run in this order and the first failure is
// returned as an apperr:
//
//  1. ExpectedVersion differs from Version: version_conflict. A closed item has grown to the next
//     version, so a reviewer who lost a race for the same item gets version_conflict (EC-103),
//     and a late request that knows the current version gets review_closed (rule 2).
//  2. the item is resolved: review_closed.
//  3. approved: only for a needs_approval item whose proposed action is neither escalate nor
//     none (approve_not_allowed), and without final (validation_failed, final: must_be_absent).
//     overridden: needs a complete valid final (validation_failed).
//  4. a verdict names an attachment that is not an attachment of the ticket in clear, restricted
//     or quarantined, or names one twice: validation_failed.
//  5. every restricted or quarantined attachment of the ticket has a verdict:
//     attachment_verdict_required.
//
// On success the item is resolved, its version grows by one and the verdicts are stored. The state
// changes of the attachments are the caller's job (VerdictState gives the target state).
func (r *ReviewItem) Resolve(cmd ResolveCommand, now time.Time) error {
	if cmd.ExpectedVersion != r.Version {
		return apperr.New(apperr.VersionConflict, fmt.Sprintf("expected version %d, current version %d", cmd.ExpectedVersion, r.Version))
	}
	if r.Status == StatusResolved {
		return apperr.New(apperr.ReviewClosed, "the review item is already resolved")
	}
	if !cmd.Resolution.Valid() {
		return apperr.New(apperr.ValidationFailed, "invalid resolution", apperr.Field{Field: fieldResolution, Code: FieldInvalidEnum})
	}
	if utf8.RuneCountInString(strings.TrimSpace(cmd.Note)) > MaxNoteRunes {
		return apperr.New(apperr.ValidationFailed, "the note is too long", apperr.Field{Field: fieldNote, Code: "too_long"})
	}
	final, err := r.finalLabels(cmd)
	if err != nil {
		return err
	}
	verdicts, err := checkVerdicts(cmd)
	if err != nil {
		return err
	}
	resolution, by := cmd.Resolution, cmd.ResolvedBy
	r.Status = StatusResolved
	r.Version++
	r.Resolution = &resolution
	r.Final = &final
	r.AttachmentVerdicts = verdicts
	r.ResolvedBy = &by
	r.ResolvedAt = &now
	r.Note = strings.TrimSpace(cmd.Note)
	r.ResolveIdempotencyKey = cmd.IdempotencyKey
	r.ResolveRequestSHA256 = cmd.RequestSHA256
	return nil
}

// finalLabels applies rule 3 and returns the labels the item ends with.
func (r *ReviewItem) finalLabels(cmd ResolveCommand) (Labels, error) {
	if cmd.Resolution == ResolutionApproved {
		if r.Kind != KindNeedsApproval || r.Proposed.IsZero() ||
			r.Proposed.Action == classification.ActionEscalate || r.Proposed.Action == classification.ActionNone {
			return Labels{}, apperr.New(apperr.ApproveNotAllowed, "this review item cannot be approved, override it")
		}
		if cmd.Final != nil {
			return Labels{}, apperr.New(apperr.ValidationFailed, "final must be absent when approving",
				apperr.Field{Field: fieldFinal, Code: FieldForbidden})
		}
		return r.Proposed, nil
	}
	if cmd.Final == nil {
		return Labels{}, apperr.New(apperr.ValidationFailed, "final is required when overriding",
			apperr.Field{Field: fieldFinal, Code: FieldRequired})
	}
	f := cmd.Final
	var tmpl *string
	if f.TemplateID != nil {
		s := string(*f.TemplateID)
		tmpl = &s
	}
	checked, err := ParseLabels(fieldFinal, LabelsInput{
		Category: string(f.Category), Importance: string(f.Importance), Urgency: string(f.Urgency),
		IsClaim: f.IsClaim, Action: string(f.Action), TemplateID: tmpl,
	})
	if err != nil {
		return Labels{}, err
	}
	return checked, nil
}

// checkVerdicts applies rules 4 and 5 and returns the verdicts by attachment id.
func checkVerdicts(cmd ResolveCommand) (map[uuid.UUID]AttachmentVerdict, error) {
	byID := make(map[uuid.UUID]attachment.State, len(cmd.Attachments))
	for _, a := range cmd.Attachments {
		byID[a.ID] = a.State
	}
	out := make(map[uuid.UUID]AttachmentVerdict, len(cmd.Verdicts))
	for i, v := range cmd.Verdicts {
		field := fmt.Sprintf("%s[%d]", fieldAttachmentVerdict, i)
		state, ok := byID[v.AttachmentID]
		switch {
		case !v.Verdict.Valid():
			return nil, apperr.New(apperr.ValidationFailed, "invalid attachment verdict", apperr.Field{Field: field + ".verdict", Code: FieldInvalidEnum})
		case !ok:
			return nil, apperr.New(apperr.ValidationFailed, "the attachment does not belong to the ticket",
				apperr.Field{Field: field + ".attachment_id", Code: "unknown_attachment"})
		case !slices.Contains([]attachment.State{attachment.StateClear, attachment.StateRestricted, attachment.StateQuarantined}, state):
			return nil, apperr.New(apperr.ValidationFailed, "the attachment cannot get a verdict in its state",
				apperr.Field{Field: field + ".attachment_id", Code: "invalid_state"})
		}
		if _, dup := out[v.AttachmentID]; dup {
			return nil, apperr.New(apperr.ValidationFailed, "the attachment has two verdicts",
				apperr.Field{Field: field + ".attachment_id", Code: "duplicate"})
		}
		out[v.AttachmentID] = v.Verdict
	}
	for _, a := range cmd.Attachments {
		if a.State != attachment.StateRestricted && a.State != attachment.StateQuarantined {
			continue
		}
		if _, ok := out[a.ID]; !ok {
			return nil, apperr.New(apperr.AttachmentVerdictRequired, "every restricted or quarantined attachment needs a verdict",
				apperr.Field{Field: fieldAttachmentVerdict, Code: FieldRequired})
		}
	}
	return out, nil
}

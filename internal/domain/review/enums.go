// Package review holds the review item: the human queue entry of a ticket that the policy did not
// auto-handle, and the rules for closing it (docs/spec/01_domain_and_schemas.md section 2.6).
package review

import (
	"fmt"
	"slices"

	"github.com/Gwakko/ticket-triage/internal/domain/attachment"
	"github.com/Gwakko/ticket-triage/internal/domain/policy"
)

func invalidEnum[T ~string](name, got string, all []T) error {
	return fmt.Errorf("invalid %s %q: must be one of %v", name, got, all)
}

// Kind is the kind of a review item; it equals the outcome of the decision.
type Kind string

// Kind values.
const (
	KindNeedsHuman    Kind = "needs_human"
	KindNeedsApproval Kind = "needs_approval"
)

var kinds = []Kind{KindNeedsHuman, KindNeedsApproval}

// Valid reports whether k is a known kind.
func (k Kind) Valid() bool { return slices.Contains(kinds, k) }

// ParseKind converts a string to a Kind.
func ParseKind(s string) (Kind, error) {
	k := Kind(s)
	if !k.Valid() {
		return "", invalidEnum("kind", s, kinds)
	}
	return k, nil
}

// Priority is the review priority (rank 4, 3, 2, 1). The type is owned by the policy package,
// which computes it; this alias is its name in the review vocabulary.
type Priority = policy.Priority

// Priority values.
const (
	PriorityCritical = policy.PriorityCritical
	PriorityHigh     = policy.PriorityHigh
	PriorityNormal   = policy.PriorityNormal
	PriorityLow      = policy.PriorityLow
)

// ParsePriority converts a string to a Priority.
func ParsePriority(s string) (Priority, error) {
	p := Priority(s)
	if !p.Valid() {
		return "", invalidEnum("priority", s, []Priority{PriorityCritical, PriorityHigh, PriorityNormal, PriorityLow})
	}
	return p, nil
}

// Status is the status of a review item: open becomes resolved, never back.
type Status string

// Status values.
const (
	StatusOpen     Status = "open"
	StatusResolved Status = "resolved"
)

var statuses = []Status{StatusOpen, StatusResolved}

// Valid reports whether s is a known status.
func (s Status) Valid() bool { return slices.Contains(statuses, s) }

// ParseStatus converts a string to a Status.
func ParseStatus(s string) (Status, error) {
	v := Status(s)
	if !v.Valid() {
		return "", invalidEnum("status", s, statuses)
	}
	return v, nil
}

// Resolution is how a reviewer closed an item.
type Resolution string

// Resolution values.
const (
	ResolutionApproved   Resolution = "approved"
	ResolutionOverridden Resolution = "overridden"
)

var resolutions = []Resolution{ResolutionApproved, ResolutionOverridden}

// Valid reports whether r is a known resolution.
func (r Resolution) Valid() bool { return slices.Contains(resolutions, r) }

// ParseResolution converts a string to a Resolution.
func ParseResolution(s string) (Resolution, error) {
	r := Resolution(s)
	if !r.Valid() {
		return "", invalidEnum("resolution", s, resolutions)
	}
	return r, nil
}

// AttachmentVerdict is the decision of a reviewer about one restricted or quarantined attachment.
type AttachmentVerdict string

// AttachmentVerdict values.
const (
	VerdictClear       AttachmentVerdict = "clear"
	VerdictQuarantined AttachmentVerdict = "quarantined"
)

var attachmentVerdicts = []AttachmentVerdict{VerdictClear, VerdictQuarantined}

// Valid reports whether v is a known verdict.
func (v AttachmentVerdict) Valid() bool { return slices.Contains(attachmentVerdicts, v) }

// ParseAttachmentVerdict converts a string to an AttachmentVerdict.
func ParseAttachmentVerdict(s string) (AttachmentVerdict, error) {
	v := AttachmentVerdict(s)
	if !v.Valid() {
		return "", invalidEnum("attachment verdict", s, attachmentVerdicts)
	}
	return v, nil
}

// State is the attachment state a verdict sets.
func (v AttachmentVerdict) State() attachment.State {
	if v == VerdictClear {
		return attachment.StateClear
	}
	return attachment.StateQuarantined
}

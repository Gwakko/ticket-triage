package ticket

import (
	"time"
	"unicode"
	"unicode/utf8"

	"strings"

	"github.com/google/uuid"

	"github.com/Gwakko/ticket-triage/internal/domain/apperr"
)

// Limits from the domain specification.
const (
	MaxSubjectRunes  = 200
	MaxTextRunes     = 50000
	MaxAttachments   = 5
	maxSubmittedByLn = 255
)

// Ticket is the ticket aggregate. Fields are exported for persistence mapping;
// state changes must go through the methods so that invariants hold.
type Ticket struct {
	ID                 uuid.UUID
	CustomerID         CustomerID
	Channel            Channel
	Subject            string
	Text               string
	AttachmentCount    int
	IdempotencyKey     IdempotencyKey
	SubmittedBy        string
	RequestSHA256      [32]byte
	ContentSHA256      [32]byte
	DuplicateOf        *uuid.UUID
	Status             Status
	CancelRequestedAt  *time.Time
	ProcessingDeadline time.Time
	Version            int64
	CreatedAt          time.Time
	UpdatedAt          time.Time
	DecidedAt          *time.Time
}

// NewParams carries the input of NewTicket. Raw strings are validated by NewTicket.
type NewParams struct {
	ID             uuid.UUID
	CustomerID     string
	Channel        string
	Subject        string
	Text           string
	IdempotencyKey string
	SubmittedBy    string
	RequestSHA256  [32]byte
	// AttachmentSHA256 holds the original_sha256 of every attachment; its length is the attachment count.
	AttachmentSHA256 [][32]byte
	// MaxProcessing is the processing time budget (TT_TICKET_MAX_PROCESSING); must be positive.
	MaxProcessing time.Duration
}

// NewTicket validates params and builds a queued ticket created at now (UTC).
// Control characters are removed from subject (except tab) and text (except newline, carriage return, tab).
func NewTicket(p NewParams, now time.Time) (Ticket, error) {
	var fields []apperr.Field
	bad := func(field, code string) { fields = append(fields, apperr.Field{Field: field, Code: code}) }

	if p.ID == uuid.Nil || p.ID.Version() != 7 {
		bad("ticket.id", "invalid_uuid")
	}
	customer, err := ParseCustomerID(p.CustomerID)
	if err != nil {
		bad("ticket.customer_id", "invalid_format")
	}
	channel, err := ParseChannel(p.Channel)
	if err != nil {
		bad("ticket.channel", "invalid_enum")
	}
	key, err := ParseIdempotencyKey(p.IdempotencyKey)
	if err != nil {
		return Ticket{}, err
	}
	if p.SubmittedBy == "" || len(p.SubmittedBy) > maxSubmittedByLn {
		bad("submitted_by", "invalid_length")
	}
	if p.MaxProcessing <= 0 {
		bad("max_processing", "invalid_value")
	}

	subject := stripControl(p.Subject, false)
	text := stripControl(p.Text, true)
	if utf8.RuneCountInString(strings.TrimSpace(subject)) > MaxSubjectRunes {
		bad("ticket.subject", "too_long")
	}
	if len(fields) > 0 {
		return Ticket{}, apperr.New(apperr.ValidationFailed, "ticket is invalid", fields...)
	}

	count := len(p.AttachmentSHA256)
	if count > MaxAttachments {
		return Ticket{}, apperr.New(apperr.TooManyAttachments, "at most 5 attachments are allowed")
	}
	trimmed := strings.TrimSpace(text)
	if utf8.RuneCountInString(trimmed) > MaxTextRunes {
		return Ticket{}, apperr.New(apperr.TextTooLong, "text exceeds 50000 characters")
	}
	if trimmed == "" && count == 0 {
		return Ticket{}, apperr.New(apperr.EmptyTicket, "ticket has neither text nor attachments")
	}

	now = now.UTC()
	return Ticket{
		ID:                 p.ID,
		CustomerID:         customer,
		Channel:            channel,
		Subject:            subject,
		Text:               text,
		AttachmentCount:    count,
		IdempotencyKey:     key,
		SubmittedBy:        p.SubmittedBy,
		RequestSHA256:      p.RequestSHA256,
		ContentSHA256:      ContentSHA256(customer, text, p.AttachmentSHA256),
		Status:             StatusQueued,
		ProcessingDeadline: now.Add(p.MaxProcessing),
		Version:            1,
		CreatedAt:          now,
		UpdatedAt:          now,
	}, nil
}

// Disposition is the finalisation result that decides the next ticket status.
// The use case maps a policy outcome onto it: auto_handle -> AutoHandled,
// needs_human and needs_approval -> InReview.
type Disposition int

// Disposition values.
const (
	AutoHandled Disposition = iota + 1
	InReview
)

// StartProcessing moves queued -> processing (first lease of the job).
func (t *Ticket) StartProcessing(now time.Time) error {
	if err := t.check(StatusProcessing); err != nil {
		return err
	}
	t.apply(StatusProcessing, now)
	return nil
}

// Decide finalises a processing ticket: auto_handled or in_review.
func (t *Ticket) Decide(d Disposition, now time.Time) error {
	var to Status
	switch d {
	case AutoHandled:
		to = StatusAutoHandled
	case InReview:
		to = StatusInReview
	default:
		return apperr.New(apperr.ValidationFailed, "unknown disposition")
	}
	if err := t.check(to); err != nil {
		return err
	}
	t.apply(to, now)
	decided := now.UTC()
	t.DecidedAt = &decided
	return nil
}

// Resolve moves in_review -> resolved (review closed).
func (t *Ticket) Resolve(now time.Time) error {
	if err := t.check(StatusResolved); err != nil {
		return err
	}
	t.apply(StatusResolved, now)
	return nil
}

// RequestCancel records a cancel request on a queued or processing ticket.
// A repeated request is a no-op.
func (t *Ticket) RequestCancel(now time.Time) error {
	if t.Status != StatusQueued && t.Status != StatusProcessing {
		return transitionError(t.Status, "cancel_requested")
	}
	if t.CancelRequestedAt != nil {
		return nil
	}
	at := now.UTC()
	t.CancelRequestedAt = &at
	t.UpdatedAt = at
	t.Version++
	return nil
}

// Cancel moves a queued ticket (client cancel) or a processing ticket with a recorded
// cancel request (worker observed it) to cancelled.
func (t *Ticket) Cancel(now time.Time) error {
	if err := t.check(StatusCancelled); err != nil {
		return err
	}
	if t.Status == StatusProcessing && t.CancelRequestedAt == nil {
		return transitionError(t.Status, "cancelled without a cancel request")
	}
	t.apply(StatusCancelled, now)
	return nil
}

func (t *Ticket) check(to Status) error {
	if !CanTransition(t.Status, to) {
		return transitionError(t.Status, string(to))
	}
	return nil
}

func (t *Ticket) apply(to Status, now time.Time) {
	t.Status = to
	t.UpdatedAt = now.UTC()
	t.Version++
}

func transitionError(from Status, to string) error {
	return apperr.New(apperr.InvalidStateTransition, "ticket cannot move from "+string(from)+" to "+to)
}

func stripControl(s string, allowLineBreaks bool) string {
	return strings.Map(func(r rune) rune {
		if !unicode.IsControl(r) || r == '\t' {
			return r
		}
		if allowLineBreaks && (r == '\n' || r == '\r') {
			return r
		}
		return -1
	}, s)
}

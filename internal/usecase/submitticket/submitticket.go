// Package submitticket implements ticket intake (docs/spec/03_pipeline_and_failures.md section 2):
// validation, idempotency, duplicate detection and the single transaction that stores the ticket,
// its attachments, the processing job, the audit record and the outbox event.
package submitticket

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/Gwakko/ticket-triage/internal/domain/apperr"
	"github.com/Gwakko/ticket-triage/internal/domain/attachment"
	"github.com/Gwakko/ticket-triage/internal/domain/ticket"
	"github.com/Gwakko/ticket-triage/internal/usecase/port"
)

// DuplicateWindow is how far back a ticket with the same content counts as a repeated submission.
const DuplicateWindow = 24 * time.Hour

// MaxAttachmentBytes is the size limit of one attachment (01 section 8): 10 MiB.
const MaxAttachmentBytes = attachment.MaxOriginalSize

// Audit actions and event types written at intake.
const (
	actionReceived          = "ticket.received"
	actionDuplicateDetected = "ticket.duplicate_detected"
	eventReceived           = "ticket.received"
)

// Config holds the settings of the use case.
type Config struct {
	// MaxProcessing is TT_TICKET_MAX_PROCESSING: the processing deadline of a new ticket.
	MaxProcessing time.Duration
	// JobMaxAttempts is TT_JOB_MAX_ATTEMPTS.
	JobMaxAttempts int
}

// Deps are the collaborators of the use case.
type Deps struct {
	Tx     port.TxRunner
	Blobs  port.BlobStore
	Images port.ImageInspector
	Clock  port.Clock
	IDs    port.IDGen
	Logger *slog.Logger
	Config Config
	// Metrics counts the accepted submissions; nil means none.
	Metrics port.Metrics
}

// UseCase accepts tickets.
type UseCase struct {
	d Deps
}

// New builds the use case.
func New(d Deps) *UseCase {
	if d.Logger == nil {
		d.Logger = slog.New(slog.DiscardHandler)
	}
	if d.Metrics == nil {
		d.Metrics = port.NopTelemetry()
	}
	return &UseCase{d: d}
}

// AttachmentInput is one uploaded file.
type AttachmentInput struct {
	Filename          string
	DeclaredMediaType string
	// Data holds the file bytes. When TooLarge is set, Data may be truncated and is not inspected.
	Data []byte
	// TooLarge reports that the file exceeded MaxAttachmentBytes.
	TooLarge bool
}

// Input is the intake request after transport decoding. Strings are raw client values.
type Input struct {
	Actor          port.Actor
	IdempotencyKey string
	CustomerID     string
	Channel        string
	Subject        string
	Text           string
	Attachments    []AttachmentInput
}

// Output is the accepted ticket.
type Output struct {
	TicketID    uuid.UUID
	Status      ticket.Status
	DuplicateOf *uuid.UUID
	CreatedAt   time.Time
	// Replayed is true when the request repeated an earlier one with the same idempotency key.
	Replayed bool
}

// prepared is a validated attachment ready to be stored.
type prepared struct {
	entity attachment.Attachment
	key    string
	data   []byte
}

// Execute validates the request, stores the originals and, in one transaction, the ticket,
// attachments, job, audit and outbox records. Errors are *apperr.Error for client faults and
// storage_unavailable; anything else is an internal failure.
func (u *UseCase) Execute(ctx context.Context, in Input) (Output, error) {
	if _, err := ticket.ParseIdempotencyKey(in.IdempotencyKey); err != nil {
		return Output{}, err
	}
	now := u.d.Clock.Now().UTC()

	ticketID, err := u.d.IDs.NewID()
	if err != nil {
		return Output{}, fmt.Errorf("generate ticket id: %w", err)
	}
	attachmentIDs := make([]uuid.UUID, len(in.Attachments))
	hashes := make([][32]byte, 0, len(in.Attachments))
	for i, a := range in.Attachments {
		if attachmentIDs[i], err = u.d.IDs.NewID(); err != nil {
			return Output{}, fmt.Errorf("generate attachment id: %w", err)
		}
		if i < ticket.MaxAttachments {
			hashes = append(hashes, sha256.Sum256(a.Data))
		}
	}

	filenames := make([]string, len(in.Attachments))
	for i, a := range in.Attachments {
		filenames[i] = cleanFilename(a.Filename)
	}
	request := requestHash(in, hashes, filenames)

	t, err := ticket.NewTicket(ticket.NewParams{
		ID:               ticketID,
		CustomerID:       in.CustomerID,
		Channel:          in.Channel,
		Subject:          in.Subject,
		Text:             in.Text,
		IdempotencyKey:   in.IdempotencyKey,
		SubmittedBy:      in.Actor.KeyName,
		RequestSHA256:    request,
		AttachmentSHA256: hashes,
		MaxProcessing:    u.d.Config.MaxProcessing,
	}, now)
	if err != nil {
		return Output{}, err
	}
	if len(in.Attachments) > ticket.MaxAttachments {
		return Output{}, apperr.New(apperr.TooManyAttachments, "at most 5 attachments are allowed")
	}

	items, err := u.prepare(in, t, attachmentIDs, hashes, filenames)
	if err != nil {
		return Output{}, err
	}

	if err := u.storeOriginals(ctx, items); err != nil {
		return Output{}, err
	}

	out, err := u.commit(ctx, in, t, items, now)
	if err != nil || out.Replayed || out.TicketID != t.ID {
		// The stored originals belong to a ticket that was not created.
		u.removeOriginals(ctx, items)
	}
	if err == nil {
		u.d.Metrics.TicketReceived(in.Channel, out.Replayed)
	}
	return out, err
}

// prepare runs the per-attachment checks of 01 section 8 and builds the entities.
func (u *UseCase) prepare(in Input, t ticket.Ticket, ids []uuid.UUID, hashes [][32]byte, filenames []string) ([]prepared, error) {
	items := make([]prepared, 0, len(in.Attachments))
	for i, a := range in.Attachments {
		field := apperr.Field{Field: "attachments[" + strconv.Itoa(i) + "]"}
		if a.TooLarge || len(a.Data) > MaxAttachmentBytes {
			field.Code = string(apperr.AttachmentTooLarge)
			return nil, apperr.New(apperr.AttachmentTooLarge, "attachment exceeds 10 MiB", field)
		}
		info, err := u.d.Images.Inspect(a.Data)
		if err != nil {
			code, ok := apperr.CodeOf(err)
			if !ok {
				return nil, fmt.Errorf("inspect attachment: %w", err)
			}
			field.Code = string(code)
			return nil, apperr.New(code, "attachment is not acceptable", field)
		}
		declared := a.DeclaredMediaType
		if len(declared) > attachment.MaxDeclaredBytes {
			declared = truncateBytes(declared, attachment.MaxDeclaredBytes)
		}
		entity, err := attachment.New(attachment.NewParams{
			ID:                ids[i],
			TicketID:          t.ID,
			Ordinal:           i,
			Filename:          filenames[i],
			DeclaredMediaType: declared,
			DetectedMediaType: info.MediaType,
			OriginalSHA256:    hashes[i],
			OriginalSize:      int64(len(a.Data)),
			Width:             info.Width,
			Height:            info.Height,
			// Animation of a GIF is established by the worker when it decodes the frames (03 section 3.2).
			Animated: false,
		})
		if err != nil {
			return nil, err
		}
		items = append(items, prepared{entity: entity, key: OriginalBlobKey(ids[i]), data: a.Data})
	}
	return items, nil
}

// OriginalBlobKey is the BlobStore key of an original attachment (01 section 5.1).
func OriginalBlobKey(id uuid.UUID) string { return "original/" + id.String() }

func (u *UseCase) storeOriginals(ctx context.Context, items []prepared) error {
	for i, it := range items {
		if err := u.d.Blobs.Put(ctx, it.key, it.data); err != nil {
			u.d.Logger.Error("store original failed", "attachment_id", it.entity.ID, "error", err)
			u.removeOriginals(ctx, items[:i])
			return apperr.New(apperr.StorageUnavailable, "file storage is unavailable")
		}
	}
	return nil
}

func (u *UseCase) removeOriginals(ctx context.Context, items []prepared) {
	// Cleanup must finish even when the request is cancelled.
	ctx = context.WithoutCancel(ctx)
	for _, it := range items {
		if err := u.d.Blobs.Delete(ctx, it.key); err != nil {
			u.d.Logger.Warn("remove orphan original failed", "attachment_id", it.entity.ID, "error", err)
		}
	}
}

// commit runs the intake transaction; one conflicting concurrent insert is retried once (03 section 2 step 4.4).
func (u *UseCase) commit(ctx context.Context, in Input, t ticket.Ticket, items []prepared, now time.Time) (Output, error) {
	var out Output
	run := func() error {
		out = Output{}
		return u.d.Tx.InTx(ctx, func(ctx context.Context, tx port.Tx) error {
			var err error
			out, err = u.intake(ctx, tx, in, t, items, now)
			return err
		})
	}
	err := run()
	if errors.Is(err, port.ErrIdempotencyConflict) {
		err = run()
	}
	if err != nil {
		return Output{}, err
	}
	return out, nil
}

func (u *UseCase) intake(ctx context.Context, tx port.Tx, in Input, t ticket.Ticket, items []prepared, now time.Time) (Output, error) {
	existing, err := tx.Tickets.FindByIdempotencyKey(ctx, in.Actor.KeyName, t.IdempotencyKey)
	switch {
	case err == nil:
		return u.replay(ctx, tx, in, t, existing, now)
	case !errors.Is(err, port.ErrNotFound):
		return Output{}, err
	}

	dup, err := tx.Tickets.FindDuplicate(ctx, t.CustomerID, t.ContentSHA256, now.Add(-DuplicateWindow))
	if err != nil {
		return Output{}, err
	}
	t.DuplicateOf = dup

	if err := tx.Tickets.Insert(ctx, t); err != nil {
		return Output{}, err
	}
	for _, it := range items {
		if err := tx.Attachments.Insert(ctx, it.entity, it.key, now); err != nil {
			return Output{}, err
		}
	}
	jobID, err := u.d.IDs.NewID()
	if err != nil {
		return Output{}, fmt.Errorf("generate job id: %w", err)
	}
	if err := tx.Jobs.EnqueueProcessTicket(ctx, port.NewJob{
		ID: jobID, TicketID: t.ID, MaxAttempts: u.d.Config.JobMaxAttempts, RunAt: now, CreatedAt: now,
	}); err != nil {
		return Output{}, err
	}

	if err := tx.Audit.Append(ctx, receivedAudit(in.Actor, t, now, false)); err != nil {
		return Output{}, err
	}
	if dup != nil {
		if err := tx.Audit.Append(ctx, port.AuditEntry{
			OccurredAt: now, ActorType: port.ActorTypeSystem, ActorID: port.ActorIDSystem,
			Action: actionDuplicateDetected, TicketID: &t.ID,
			Details: map[string]string{"duplicate_of": dup.String()},
		}); err != nil {
			return Output{}, err
		}
	}

	eventID, err := u.d.IDs.NewID()
	if err != nil {
		return Output{}, fmt.Errorf("generate event id: %w", err)
	}
	var duplicateOf any
	if dup != nil {
		duplicateOf = dup.String()
	}
	if err := tx.Outbox.Add(ctx, port.OutboxEvent{
		ID: eventID, Type: eventReceived, AggregateID: t.ID, CreatedAt: now,
		Payload: map[string]any{
			"channel":          string(t.Channel),
			"attachment_count": t.AttachmentCount,
			"duplicate_of":     duplicateOf,
		},
	}); err != nil {
		return Output{}, err
	}
	return output(t, false), nil
}

// replay answers a repeated request: the same content returns the stored ticket, other content is a conflict.
func (u *UseCase) replay(ctx context.Context, tx port.Tx, in Input, t, existing ticket.Ticket, now time.Time) (Output, error) {
	if existing.RequestSHA256 != t.RequestSHA256 {
		return Output{}, apperr.New(apperr.IdempotencyKeyReused, "the idempotency key was used with different content")
	}
	if err := tx.Audit.Append(ctx, receivedAudit(in.Actor, existing, now, true)); err != nil {
		return Output{}, err
	}
	return output(existing, true), nil
}

func receivedAudit(actor port.Actor, t ticket.Ticket, now time.Time, replayed bool) port.AuditEntry {
	return port.AuditEntry{
		OccurredAt: now, ActorType: port.ActorTypeAPIKey, ActorID: actor.KeyName,
		Action: actionReceived, TicketID: &t.ID,
		Details: map[string]string{
			"channel":              string(t.Channel),
			"attachment_count":     strconv.Itoa(t.AttachmentCount),
			"idempotency_replayed": strconv.FormatBool(replayed),
		},
	}
}

func output(t ticket.Ticket, replayed bool) Output {
	return Output{TicketID: t.ID, Status: t.Status, DuplicateOf: t.DuplicateOf, CreatedAt: t.CreatedAt, Replayed: replayed}
}

// requestHash is RequestSHA256 of 04 section 4.1.
func requestHash(in Input, hashes [][32]byte, filenames []string) [32]byte {
	var b strings.Builder
	b.WriteString("customer_id=" + in.CustomerID + "\n")
	b.WriteString("channel=" + in.Channel + "\n")
	b.WriteString("subject=" + strings.TrimSpace(in.Subject) + "\n")
	b.WriteString("text=" + in.Text + "\n")
	for i, h := range hashes {
		b.WriteString("attachment=" + strconv.Itoa(i) + ":" + hex.EncodeToString(h[:]) + ":" + filenames[i] + "\n")
	}
	return sha256.Sum256([]byte(b.String()))
}

// cleanFilename keeps the base name only, drops control characters and limits the length (01 section 2.2).
func cleanFilename(name string) string {
	if i := strings.LastIndexAny(name, `/\`); i >= 0 {
		name = name[i+1:]
	}
	name = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, name)
	if name == "." || name == ".." {
		return ""
	}
	return truncateBytes(name, attachment.MaxFilenameBytes)
}

// truncateBytes cuts s to at most n bytes on a rune boundary.
func truncateBytes(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

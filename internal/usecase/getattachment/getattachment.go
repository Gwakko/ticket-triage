// Package getattachment serves the sanitized bytes of an attachment to the reviewer role
// (docs/spec/04_api.md section 2.7). Originals are deleted by the worker; only sanitized bytes exist.
package getattachment

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/google/uuid"

	"github.com/Gwakko/ticket-triage/internal/domain/apperr"
	"github.com/Gwakko/ticket-triage/internal/domain/attachment"
	"github.com/Gwakko/ticket-triage/internal/usecase/port"
)

// Deps are the collaborators of the use case. Logger may be nil.
type Deps struct {
	Tx     port.TxRunner
	Blobs  port.BlobStore
	Clock  port.Clock
	Logger *slog.Logger
}

// UseCase serves attachment bytes.
type UseCase struct {
	d Deps
}

// New builds the use case.
func New(d Deps) *UseCase {
	if d.Logger == nil {
		d.Logger = slog.New(slog.DiscardHandler)
	}
	return &UseCase{d: d}
}

// Input is a content request. Reveal must be true to read a quarantined attachment.
type Input struct {
	Actor        port.Actor
	AttachmentID uuid.UUID
	Reveal       bool
}

// Output is the sanitized image.
type Output struct {
	Bytes     []byte
	MediaType attachment.MediaType
}

// Execute returns the bytes by the state of the attachment (04 section 2.7):
//
//	clear, restricted                 the bytes
//	quarantined, no reveal            attachment_quarantined
//	quarantined, reveal               the bytes, after the audit record attachment.revealed
//	pending                           attachment_not_ready
//	rejected, skipped                 attachment_content_unavailable
//
// The audit record of a reveal is written in the transaction that reads the bytes and commits
// before they are returned; when the bytes cannot be read the record is rolled back with the
// transaction (no bytes leave, no reveal is recorded). The intake role gets forbidden in every
// state.
func (u *UseCase) Execute(ctx context.Context, in Input) (Output, error) {
	if in.Actor.Role != port.RoleReviewer {
		return Output{}, apperr.New(apperr.Forbidden, "the role cannot read attachments")
	}
	var out Output
	err := u.d.Tx.InTx(ctx, func(ctx context.Context, tx port.Tx) error {
		rec, err := tx.Attachments.Get(ctx, in.AttachmentID)
		if errors.Is(err, port.ErrNotFound) {
			return apperr.New(apperr.AttachmentNotFound, "attachment not found")
		}
		if err != nil {
			return fmt.Errorf("load attachment: %w", err)
		}
		switch rec.State {
		case attachment.StateClear, attachment.StateRestricted:
		case attachment.StateQuarantined:
			if !in.Reveal {
				return apperr.New(apperr.AttachmentQuarantined, "the attachment is quarantined: reveal is required")
			}
			ticketID, attachmentID := rec.TicketID, rec.ID
			if err := tx.Audit.Append(ctx, port.AuditEntry{
				OccurredAt: u.d.Clock.Now(), ActorType: port.ActorTypeAPIKey, ActorID: in.Actor.KeyName,
				Action: "attachment.revealed", TicketID: &ticketID, AttachmentID: &attachmentID,
				Details: map[string]string{"state": string(rec.State)},
			}); err != nil {
				return fmt.Errorf("audit reveal: %w", err)
			}
		case attachment.StatePending:
			return apperr.New(apperr.AttachmentNotReady, "the attachment is not processed yet")
		default: // rejected, skipped
			return apperr.New(apperr.AttachmentContentUnavailable, "the attachment has no content")
		}
		if rec.SanitizedBlobKey == "" {
			u.d.Logger.Error("attachment has no sanitized file", "attachment_id", rec.ID, "state", string(rec.State))
			return apperr.New(apperr.StorageUnavailable, "the attachment content is missing")
		}
		data, err := u.d.Blobs.Get(ctx, rec.SanitizedBlobKey)
		if err != nil {
			u.d.Logger.Error("read attachment file failed", "attachment_id", rec.ID, "error", err)
			return apperr.New(apperr.StorageUnavailable, "the attachment content cannot be read")
		}
		out = Output{Bytes: data, MediaType: rec.SanitizedMediaType}
		return nil
	})
	if err != nil {
		return Output{}, err
	}
	return out, nil
}

package getattachment_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/Gwakko/ticket-triage/internal/domain/apperr"
	"github.com/Gwakko/ticket-triage/internal/domain/attachment"
	"github.com/Gwakko/ticket-triage/internal/domain/ticket"
	"github.com/Gwakko/ticket-triage/internal/testkit"
	"github.com/Gwakko/ticket-triage/internal/testkit/memstore"
	"github.com/Gwakko/ticket-triage/internal/usecase/getattachment"
	"github.com/Gwakko/ticket-triage/internal/usecase/port"
)

var (
	start    = time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
	reviewer = port.Actor{KeyName: "svc-reviewer", Role: port.RoleReviewer}
	intake   = port.Actor{KeyName: "svc-intake", Role: port.RoleIntake}
)

type blobs struct {
	data map[string][]byte
	err  error
}

func (b *blobs) Put(context.Context, string, []byte) error { return nil }
func (b *blobs) Delete(context.Context, string) error      { return nil }
func (b *blobs) Get(_ context.Context, key string) ([]byte, error) {
	if b.err != nil {
		return nil, b.err
	}
	d, ok := b.data[key]
	if !ok {
		return nil, port.ErrBlobNotFound
	}
	return d, nil
}

type rig struct {
	store *memstore.Store
	blobs *blobs
	uc    *getattachment.UseCase
	tk    ticket.Ticket
}

func newRig() *rig {
	store := memstore.New()
	b := &blobs{data: map[string][]byte{"sanitized/abc": []byte("PNGDATA")}}
	return &rig{
		store: store, blobs: b, tk: store.AddTicket("svc-intake", ticket.StatusInReview, start),
		uc: getattachment.New(getattachment.Deps{Tx: store, Blobs: b, Clock: testkit.NewFakeClock(start)}),
	}
}

func (r *rig) add(state attachment.State, blobKey string) uuid.UUID {
	id := uuid.New()
	r.store.AddAttachment(port.AttachmentRecord{
		Attachment:       attachment.Attachment{ID: id, TicketID: r.tk.ID, State: state, SanitizedMediaType: "image/png"},
		SanitizedBlobKey: blobKey,
	})
	return id
}

func (r *rig) get(id uuid.UUID, reveal bool) (getattachment.Output, error) {
	return r.uc.Execute(context.Background(), getattachment.Input{Actor: reviewer, AttachmentID: id, Reveal: reveal})
}

func TestClearAndRestrictedServeBytesWithoutAReveal(t *testing.T) {
	for _, st := range []attachment.State{attachment.StateClear, attachment.StateRestricted} {
		r := newRig()
		out, err := r.get(r.add(st, "sanitized/abc"), false)
		require.NoError(t, err, st)
		require.Equal(t, []byte("PNGDATA"), out.Bytes)
		require.Equal(t, attachment.MediaType("image/png"), out.MediaType)
		require.Empty(t, r.store.Audit, "reading is not audited")
	}
}

// Covers: EC-52
func TestQuarantinedNeedsReveal(t *testing.T) {
	r := newRig()
	id := r.add(attachment.StateQuarantined, "sanitized/abc")

	_, err := r.get(id, false)
	require.True(t, apperr.Is(err, apperr.AttachmentQuarantined))
	require.Empty(t, r.store.Audit)

	_, err = r.uc.Execute(context.Background(), getattachment.Input{Actor: intake, AttachmentID: id, Reveal: true})
	require.True(t, apperr.Is(err, apperr.Forbidden), "the intake role never reads")
}

// Covers: EC-62
func TestARevealReturnsBytesAndIsAudited(t *testing.T) {
	r := newRig()
	id := r.add(attachment.StateQuarantined, "sanitized/abc")

	out, err := r.get(id, true)

	require.NoError(t, err)
	require.Equal(t, []byte("PNGDATA"), out.Bytes)
	require.Len(t, r.store.Audit, 1)
	e := r.store.Audit[0]
	require.Equal(t, "attachment.revealed", e.Action)
	require.Equal(t, "svc-reviewer", e.ActorID)
	require.Equal(t, port.ActorTypeAPIKey, e.ActorType)
	require.Equal(t, id, *e.AttachmentID)
	require.Equal(t, r.tk.ID, *e.TicketID)
}

func TestARevealWithUnreadableBytesLeavesNoAuditRecord(t *testing.T) {
	r := newRig()
	id := r.add(attachment.StateQuarantined, "sanitized/missing")
	_, err := r.get(id, true)
	require.True(t, apperr.Is(err, apperr.StorageUnavailable))
	require.Empty(t, r.store.Audit, "no bytes left, no reveal is recorded")

	r.blobs.err = errors.New("disk")
	_, err = r.get(r.add(attachment.StateClear, "sanitized/abc"), false)
	require.True(t, apperr.Is(err, apperr.StorageUnavailable))
}

func TestStatesWithoutBytes(t *testing.T) {
	r := newRig()
	_, err := r.get(r.add(attachment.StatePending, ""), false)
	require.True(t, apperr.Is(err, apperr.AttachmentNotReady))
	for _, st := range []attachment.State{attachment.StateRejected, attachment.StateSkipped} {
		_, err = r.get(r.add(st, ""), true)
		require.True(t, apperr.Is(err, apperr.AttachmentContentUnavailable), st)
	}
	_, err = r.get(r.add(attachment.StateClear, ""), false)
	require.True(t, apperr.Is(err, apperr.StorageUnavailable), "a clear attachment without a file")
	_, err = r.get(uuid.New(), false)
	require.True(t, apperr.Is(err, apperr.AttachmentNotFound))
}

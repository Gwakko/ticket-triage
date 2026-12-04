package submitticket_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/Gwakko/ticket-triage/internal/adapter/idgen"
	"github.com/Gwakko/ticket-triage/internal/domain/apperr"
	"github.com/Gwakko/ticket-triage/internal/domain/attachment"
	"github.com/Gwakko/ticket-triage/internal/domain/ticket"
	"github.com/Gwakko/ticket-triage/internal/testkit"
	"github.com/Gwakko/ticket-triage/internal/usecase/port"
	"github.com/Gwakko/ticket-triage/internal/usecase/submitticket"
)

var start = time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)

type sut struct {
	uc     *submitticket.UseCase
	db     *fakeDB
	blobs  *fakeBlobs
	images *fakeImages
	clock  *testkit.FakeClock
}

func newSUT() *sut {
	s := &sut{db: newFakeDB(), blobs: newFakeBlobs(), images: &fakeImages{}, clock: testkit.NewFakeClock(start)}
	s.uc = submitticket.New(submitticket.Deps{
		Tx: s.db, Blobs: s.blobs, Images: s.images, Clock: s.clock, IDs: idgen.UUIDv7{},
		Config: submitticket.Config{MaxProcessing: 2 * time.Hour, JobMaxAttempts: 5},
	})
	return s
}

func input(key, text string, files ...submitticket.AttachmentInput) submitticket.Input {
	return submitticket.Input{
		Actor:          port.Actor{KeyName: "intake-a", Role: port.RoleIntake},
		IdempotencyKey: key,
		CustomerID:     "cust-1",
		Channel:        "email",
		Subject:        "  Where is my order  ",
		Text:           text,
		Attachments:    files,
	}
}

func file(name, data string) submitticket.AttachmentInput {
	return submitticket.AttachmentInput{Filename: name, DeclaredMediaType: "image/png", Data: []byte(data)}
}

func requireCode(t *testing.T, err error, code apperr.Code) *apperr.Error {
	t.Helper()
	require.Error(t, err)
	var ae *apperr.Error
	require.True(t, errors.As(err, &ae), "not an apperr: %v", err)
	require.Equal(t, code, ae.Code)
	return ae
}

func TestExecute_StoresEverythingInOneTransaction(t *testing.T) {
	s := newSUT()
	out, err := s.uc.Execute(context.Background(), input("key-00000001", "Where is my order?", file("a.png", "IMG-one"), file("b.png", "IMG-two")))
	require.NoError(t, err)

	require.False(t, out.Replayed)
	require.Equal(t, ticket.StatusQueued, out.Status)
	require.Nil(t, out.DuplicateOf)
	require.Equal(t, start, out.CreatedAt)
	require.Equal(t, 1, s.db.txCalls, "one transaction for the whole intake")

	require.Len(t, s.db.tickets, 1)
	tk := s.db.tickets[0]
	require.Equal(t, out.TicketID, tk.ID)
	require.Equal(t, "intake-a", tk.SubmittedBy)
	require.Equal(t, 2, tk.AttachmentCount)
	require.Equal(t, start.Add(2*time.Hour), tk.ProcessingDeadline)

	require.Len(t, s.db.attachments, 2)
	for i, st := range s.db.attachments {
		require.Equal(t, tk.ID, st.a.TicketID)
		require.Equal(t, i, st.a.Ordinal)
		require.Equal(t, attachment.StatePending, st.a.State)
		require.Equal(t, "original/"+st.a.ID.String(), st.key)
		require.Contains(t, s.blobs.files, st.key, "original is written to the blob store")
	}

	require.Len(t, s.db.jobs, 1)
	require.Equal(t, port.NewJob{ID: s.db.jobs[0].ID, TicketID: tk.ID, MaxAttempts: 5, RunAt: start, CreatedAt: start}, s.db.jobs[0])

	require.Len(t, s.db.audit, 1)
	au := s.db.audit[0]
	require.Equal(t, "ticket.received", au.Action)
	require.Equal(t, port.ActorTypeAPIKey, au.ActorType)
	require.Equal(t, "intake-a", au.ActorID)
	require.Equal(t, map[string]string{"channel": "email", "attachment_count": "2", "idempotency_replayed": "false"}, au.Details)

	require.Len(t, s.db.outbox, 1)
	ev := s.db.outbox[0]
	require.Equal(t, "ticket.received", ev.Type)
	require.Equal(t, tk.ID, ev.AggregateID)
	require.Equal(t, map[string]any{"channel": "email", "attachment_count": 2, "duplicate_of": nil}, ev.Payload)
}

func TestExecute_ReplayReturnsSameTicketWithoutNewJob(t *testing.T) {
	s := newSUT()
	first, err := s.uc.Execute(context.Background(), input("key-00000001", "hello", file("a.png", "IMG-one")))
	require.NoError(t, err)
	s.clock.Advance(time.Minute)

	again, err := s.uc.Execute(context.Background(), input("key-00000001", "hello", file("a.png", "IMG-one")))
	require.NoError(t, err)

	require.True(t, again.Replayed)
	require.Equal(t, first.TicketID, again.TicketID)
	require.Equal(t, first.CreatedAt, again.CreatedAt)
	require.Len(t, s.db.tickets, 1)
	require.Len(t, s.db.jobs, 1, "a replay never creates a second job")
	require.Len(t, s.db.outbox, 1)
	require.Len(t, s.db.attachments, 1)
	require.Len(t, s.blobs.files, 1, "files written by the replay are removed")
	require.Equal(t, "true", s.db.audit[len(s.db.audit)-1].Details["idempotency_replayed"])
}

func TestExecute_ReplayReportsCurrentStatus(t *testing.T) {
	s := newSUT()
	first, err := s.uc.Execute(context.Background(), input("key-00000001", "hello"))
	require.NoError(t, err)
	s.db.tickets[0].Status = ticket.StatusInReview

	again, err := s.uc.Execute(context.Background(), input("key-00000001", "hello"))
	require.NoError(t, err)
	require.Equal(t, first.TicketID, again.TicketID)
	require.Equal(t, ticket.StatusInReview, again.Status)
}

func TestExecute_SameKeyDifferentContentIsRejected(t *testing.T) {
	s := newSUT()
	_, err := s.uc.Execute(context.Background(), input("key-00000001", "hello", file("a.png", "IMG-one")))
	require.NoError(t, err)

	for name, in := range map[string]submitticket.Input{
		"other text":       input("key-00000001", "other"),
		"other attachment": input("key-00000001", "hello", file("a.png", "IMG-two")),
		"other filename":   input("key-00000001", "hello", file("renamed.png", "IMG-one")),
	} {
		t.Run(name, func(t *testing.T) {
			_, err := s.uc.Execute(context.Background(), in)
			_ = requireCode(t, err, apperr.IdempotencyKeyReused)
		})
	}
	require.Len(t, s.db.tickets, 1)
	require.Len(t, s.db.jobs, 1)
	require.Len(t, s.blobs.files, 1, "files of rejected requests are removed")
}

func TestExecute_KeysOfDifferentAPIKeysDoNotCollide(t *testing.T) {
	s := newSUT()
	a := input("key-00000001", "hello")
	b := input("key-00000001", "hello")
	b.Actor.KeyName = "intake-b"

	outA, err := s.uc.Execute(context.Background(), a)
	require.NoError(t, err)
	outB, err := s.uc.Execute(context.Background(), b)
	require.NoError(t, err)
	require.NotEqual(t, outA.TicketID, outB.TicketID)
	require.False(t, outB.Replayed)
	require.Len(t, s.db.jobs, 2)
}

func TestExecute_ConcurrentInsertConflictIsRetriedOnce(t *testing.T) {
	s := newSUT()
	first, err := s.uc.Execute(context.Background(), input("key-00000001", "hello"))
	require.NoError(t, err)

	// The lookup of the next call misses the committed row, the insert hits the unique index.
	s.db.hideLookups = 1
	txBefore := s.db.txCalls
	again, err := s.uc.Execute(context.Background(), input("key-00000001", "hello"))
	require.NoError(t, err)

	require.Equal(t, 2, s.db.txCalls-txBefore, "the conflicting transaction is retried in a new one")
	require.True(t, again.Replayed)
	require.Equal(t, first.TicketID, again.TicketID)
	require.Len(t, s.db.tickets, 1)
	require.Len(t, s.db.jobs, 1)
}

func TestExecute_PersistentConflictIsNotRetriedForever(t *testing.T) {
	s := newSUT()
	_, err := s.uc.Execute(context.Background(), input("key-00000001", "hello"))
	require.NoError(t, err)

	s.db.hideLookups = 2
	txBefore := s.db.txCalls
	_, err = s.uc.Execute(context.Background(), input("key-00000001", "hello"))
	require.ErrorIs(t, err, port.ErrIdempotencyConflict)
	require.Equal(t, 2, s.db.txCalls-txBefore)
}

func TestExecute_FailureInTransactionLeavesNothingAndRemovesFiles(t *testing.T) {
	s := newSUT()
	s.db.failAuditAfter = 0 // the very first audit append fails, after ticket, attachments and job were written

	_, err := s.uc.Execute(context.Background(), input("key-00000001", "hello", file("a.png", "IMG-one")))
	require.Error(t, err)

	require.Empty(t, s.db.tickets)
	require.Empty(t, s.db.attachments)
	require.Empty(t, s.db.jobs)
	require.Empty(t, s.db.outbox)
	require.Empty(t, s.db.audit)
	require.Empty(t, s.blobs.files)
}

func TestExecute_StorageFailureStopsBeforeTheDatabase(t *testing.T) {
	s := newSUT()
	s.blobs.failPutAt = 2 // the second file fails; the first must be cleaned up

	_, err := s.uc.Execute(context.Background(), input("key-00000001", "hello", file("a.png", "IMG-one"), file("b.png", "IMG-two")))
	_ = requireCode(t, err, apperr.StorageUnavailable)
	require.Zero(t, s.db.txCalls)
	require.Empty(t, s.blobs.files)
}

func TestExecute_DuplicateByContentWithin24Hours(t *testing.T) {
	s := newSUT()
	first, err := s.uc.Execute(context.Background(), input("key-00000001", "Where is my ORDER?", file("a.png", "IMG-one")))
	require.NoError(t, err)

	s.clock.Advance(24 * time.Hour) // exactly on the window edge: still a duplicate
	// Different case and spacing, another filename, the same bytes.
	second, err := s.uc.Execute(context.Background(), input("key-00000002", "  where is   my order?  ", file("other.png", "IMG-one")))
	require.NoError(t, err)

	require.NotEqual(t, first.TicketID, second.TicketID)
	require.NotNil(t, second.DuplicateOf)
	require.Equal(t, first.TicketID, *second.DuplicateOf)
	require.Len(t, s.db.jobs, 2, "a duplicate is still processed")

	var dupAudit *port.AuditEntry
	for i, e := range s.db.audit {
		if e.Action == "ticket.duplicate_detected" {
			dupAudit = &s.db.audit[i]
		}
	}
	require.NotNil(t, dupAudit)
	require.Equal(t, port.ActorTypeSystem, dupAudit.ActorType)
	require.Equal(t, map[string]string{"duplicate_of": first.TicketID.String()}, dupAudit.Details)
	require.Equal(t, first.TicketID.String(), s.db.outbox[1].Payload["duplicate_of"])
}

func TestExecute_NoDuplicateAfterTheWindowOrForAnotherCustomer(t *testing.T) {
	s := newSUT()
	_, err := s.uc.Execute(context.Background(), input("key-00000001", "same text"))
	require.NoError(t, err)

	other := input("key-00000002", "same text")
	other.CustomerID = "cust-2"
	out, err := s.uc.Execute(context.Background(), other)
	require.NoError(t, err)
	require.Nil(t, out.DuplicateOf)

	s.clock.Advance(24*time.Hour + time.Minute)
	late, err := s.uc.Execute(context.Background(), input("key-00000003", "same text"))
	require.NoError(t, err)
	require.Nil(t, late.DuplicateOf)
}

func TestExecute_ValidationOrder(t *testing.T) {
	long := strings.Repeat("я", ticket.MaxTextRunes+1)
	six := []submitticket.AttachmentInput{
		file("1", "IMG"), file("2", "IMG"), file("3", "IMG"), file("4", "IMG"), file("5", "IMG"), file("6", "IMG"),
	}
	tests := []struct {
		name string
		in   submitticket.Input
		want apperr.Code
	}{
		{"bad key", input("abc", "x"), apperr.InvalidIdempotencyKey},
		{"bad fields", func() submitticket.Input {
			in := input("key-00000001", "x")
			in.Channel = "fax"
			return in
		}(), apperr.ValidationFailed},
		{"text too long before attachment checks", input("key-00000001", long, file("h", "HEIC")), apperr.TextTooLong},
		{"empty ticket", input("key-00000001", " \n\t "), apperr.EmptyTicket},
		{"too many before per-file checks", input("key-00000001", "x", six...), apperr.TooManyAttachments},
		{"text too long before too many", input("key-00000001", long, six...), apperr.TextTooLong},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newSUT()
			_, err := s.uc.Execute(context.Background(), tt.in)
			_ = requireCode(t, err, tt.want)
			require.Zero(t, s.db.txCalls)
			require.Empty(t, s.blobs.files)
			require.Zero(t, s.images.calls, "no file is inspected when a request-level check fails")
		})
	}
}

func TestExecute_FieldErrorsListEveryInvalidField(t *testing.T) {
	s := newSUT()
	in := input("key-00000001", "x")
	in.Channel = "fax"
	in.CustomerID = "bad id"
	_, err := s.uc.Execute(context.Background(), in)
	ae := requireCode(t, err, apperr.ValidationFailed)
	require.ElementsMatch(t, []apperr.Field{
		{Field: "ticket.channel", Code: "invalid_enum"},
		{Field: "ticket.customer_id", Code: "invalid_format"},
	}, ae.Fields)
}

func TestExecute_AttachmentErrorsPointAtTheIndex(t *testing.T) {
	tests := []struct {
		name  string
		files []submitticket.AttachmentInput
		want  apperr.Code
		field string
	}{
		{"unsupported type", []submitticket.AttachmentInput{file("ok.png", "IMG"), file("photo.jpg", "HEIC")}, apperr.UnsupportedMediaType, "attachments[1]"},
		{"unreadable header", []submitticket.AttachmentInput{file("x.png", "BROKEN")}, apperr.InvalidImage, "attachments[0]"},
		{"dimensions", []submitticket.AttachmentInput{file("ok.png", "IMG"), file("ok2.png", "IMG"), file("x.png", "HUGE")}, apperr.ImageDimensionsExceeded, "attachments[2]"},
		{"too large", []submitticket.AttachmentInput{{Filename: "big.png", Data: []byte("IMG"), TooLarge: true}}, apperr.AttachmentTooLarge, "attachments[0]"},
		{"first failure wins", []submitticket.AttachmentInput{file("a", "HEIC"), file("b", "BROKEN")}, apperr.UnsupportedMediaType, "attachments[0]"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newSUT()
			_, err := s.uc.Execute(context.Background(), input("key-00000001", "x", tt.files...))
			ae := requireCode(t, err, tt.want)
			require.Equal(t, []apperr.Field{{Field: tt.field, Code: string(tt.want)}}, ae.Fields)
			require.Zero(t, s.db.txCalls)
			require.Empty(t, s.blobs.files, "nothing is stored when an attachment is rejected")
		})
	}
}

func TestExecute_BlankTextWithAttachmentIsAccepted(t *testing.T) {
	s := newSUT()
	out, err := s.uc.Execute(context.Background(), input("key-00000001", " \n\n ", file("a.png", "IMG")))
	require.NoError(t, err)
	require.Equal(t, ticket.StatusQueued, out.Status)
}

func TestExecute_TextAtTheLimitIsAccepted(t *testing.T) {
	s := newSUT()
	_, err := s.uc.Execute(context.Background(), input("key-00000001", strings.Repeat("я", ticket.MaxTextRunes)))
	require.NoError(t, err)
}

func TestExecute_RequestHashFollowsTheCanonicalForm(t *testing.T) {
	s := newSUT()
	data := "IMG-one"
	_, err := s.uc.Execute(context.Background(), input("key-00000001", " body\n", file("dir/a.png", data)))
	require.NoError(t, err)

	sum := sha256.Sum256([]byte(data))
	canonical := "customer_id=cust-1\nchannel=email\nsubject=Where is my order\ntext= body\n\n" +
		"attachment=0:" + hex.EncodeToString(sum[:]) + ":a.png\n"
	want := sha256.Sum256([]byte(canonical))
	require.Equal(t, want, s.db.tickets[0].RequestSHA256, "04 section 4.1: subject is trimmed, text and filename base name as stored")
}

func TestExecute_StoresDeclaredAndDetectedMediaTypeAndFilename(t *testing.T) {
	s := newSUT()
	long := strings.Repeat("x", 300) + ".png"
	f := submitticket.AttachmentInput{Filename: `C:\photos\` + long, DeclaredMediaType: "image/jpeg", Data: []byte("IMG-one")}
	_, err := s.uc.Execute(context.Background(), input("key-00000001", "x", f))
	require.NoError(t, err)

	a := s.db.attachments[0].a
	require.Equal(t, "image/jpeg", a.DeclaredMediaType)
	require.Equal(t, attachment.MediaPNG, a.DetectedMediaType)
	require.LessOrEqual(t, len(a.Filename), attachment.MaxFilenameBytes)
	require.NotContains(t, a.Filename, `\`)
	require.Equal(t, 100, a.Width)
	require.Equal(t, 50, a.Height)
	require.Equal(t, int64(len("IMG-one")), a.OriginalSize)
}

func TestExecute_LongDeclaredTypeIsTruncated(t *testing.T) {
	s := newSUT()
	f := submitticket.AttachmentInput{Filename: "a.png", DeclaredMediaType: strings.Repeat("a", 150), Data: []byte("IMG-one")}
	_, err := s.uc.Execute(context.Background(), input("key-00000001", "x", f))
	require.NoError(t, err)
	require.Len(t, s.db.attachments[0].a.DeclaredMediaType, attachment.MaxDeclaredBytes)
}

func TestExecute_UsesTheClockForAllTimes(t *testing.T) {
	s := newSUT()
	s.clock.Advance(90 * time.Minute)
	out, err := s.uc.Execute(context.Background(), input("key-00000001", "x"))
	require.NoError(t, err)
	now := start.Add(90 * time.Minute)
	require.Equal(t, now, out.CreatedAt)
	require.Equal(t, now, s.db.audit[0].OccurredAt)
	require.Equal(t, now, s.db.outbox[0].CreatedAt)
	require.Equal(t, now, s.db.jobs[0].RunAt)
}

func TestOriginalBlobKey(t *testing.T) {
	id := uuid.MustParse("0193a1d2-7c4e-7b8a-9f00-2c1e5a6b7d80")
	require.Equal(t, "original/0193a1d2-7c4e-7b8a-9f00-2c1e5a6b7d80", submitticket.OriginalBlobKey(id))
}

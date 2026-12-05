package submitticket_test

import (
	"bytes"
	"context"
	"errors"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/Gwakko/ticket-triage/internal/domain/apperr"
	"github.com/Gwakko/ticket-triage/internal/domain/attachment"
	"github.com/Gwakko/ticket-triage/internal/domain/ticket"
	"github.com/Gwakko/ticket-triage/internal/usecase/port"
)

// fakeDB is an in-memory transactional store: a failed transaction restores the snapshot.
type fakeDB struct {
	mu          sync.Mutex
	tickets     []ticket.Ticket
	attachments []storedAttachment
	jobs        []port.NewJob
	outbox      []port.OutboxEvent
	audit       []port.AuditEntry

	txCalls int
	// hideLookups makes the next n idempotency lookups answer "not found" even when the row exists,
	// which simulates a concurrent request that commits between the lookup and the insert.
	hideLookups int
	// failAuditAfter makes Audit.Append fail once that many entries were appended in the transaction (-1: never).
	failAuditAfter int
}

type storedAttachment struct {
	a   attachment.Attachment
	key string
}

func newFakeDB() *fakeDB { return &fakeDB{failAuditAfter: -1} }

func (db *fakeDB) InTx(ctx context.Context, fn func(context.Context, port.Tx) error) error {
	db.mu.Lock()
	defer db.mu.Unlock()
	db.txCalls++
	snap := struct {
		tickets     []ticket.Ticket
		attachments []storedAttachment
		jobs        []port.NewJob
		outbox      []port.OutboxEvent
		audit       []port.AuditEntry
	}{
		append([]ticket.Ticket(nil), db.tickets...),
		append([]storedAttachment(nil), db.attachments...),
		append([]port.NewJob(nil), db.jobs...),
		append([]port.OutboxEvent(nil), db.outbox...),
		append([]port.AuditEntry(nil), db.audit...),
	}
	auditAtStart := len(db.audit)

	tx := port.Tx{
		Tickets:     &fakeTickets{db: db},
		Attachments: &fakeAttachments{db: db},
		Jobs:        &fakeJobs{db: db},
		Outbox:      &fakeOutbox{db: db},
		Audit:       &fakeAudit{db: db, start: auditAtStart},
	}
	if err := fn(ctx, tx); err != nil {
		db.tickets, db.attachments, db.jobs, db.outbox, db.audit =
			snap.tickets, snap.attachments, snap.jobs, snap.outbox, snap.audit
		return err
	}
	return nil
}

// fakeTickets, fakeAttachments and fakeOutbox embed their port: submitticket calls only the
// methods implemented below.
type fakeTickets struct {
	port.TicketRepo
	db *fakeDB
}

func (r *fakeTickets) FindByIdempotencyKey(_ context.Context, by string, key ticket.IdempotencyKey) (ticket.Ticket, error) {
	if r.db.hideLookups > 0 {
		r.db.hideLookups--
		return ticket.Ticket{}, port.ErrNotFound
	}
	for _, t := range r.db.tickets {
		if t.SubmittedBy == by && t.IdempotencyKey == key {
			return t, nil
		}
	}
	return ticket.Ticket{}, port.ErrNotFound
}

func (r *fakeTickets) FindDuplicate(_ context.Context, c ticket.CustomerID, h [32]byte, since time.Time) (*uuid.UUID, error) {
	var best *ticket.Ticket
	for i, t := range r.db.tickets {
		if t.CustomerID == c && t.ContentSHA256 == h && !t.CreatedAt.Before(since) {
			if best == nil || t.CreatedAt.Before(best.CreatedAt) {
				best = &r.db.tickets[i]
			}
		}
	}
	if best == nil {
		return nil, nil
	}
	id := best.ID
	return &id, nil
}

func (r *fakeTickets) Insert(_ context.Context, t ticket.Ticket) error {
	for _, e := range r.db.tickets {
		if e.SubmittedBy == t.SubmittedBy && e.IdempotencyKey == t.IdempotencyKey {
			return port.ErrIdempotencyConflict
		}
	}
	r.db.tickets = append(r.db.tickets, t)
	return nil
}

type fakeAttachments struct {
	port.AttachmentRepo
	db *fakeDB
}

func (r *fakeAttachments) Insert(_ context.Context, a attachment.Attachment, key string, _ time.Time) error {
	r.db.attachments = append(r.db.attachments, storedAttachment{a, key})
	return nil
}

// fakeJobs implements enqueueing only; the embedded nil JobQueue is never called by submitticket.
type fakeJobs struct {
	port.JobQueue
	db *fakeDB
}

func (r *fakeJobs) CancelQueuedForTicket(context.Context, uuid.UUID, time.Time) (bool, error) {
	panic("not used by submitticket")
}

func (r *fakeJobs) HoldsLease(context.Context, uuid.UUID, uuid.UUID) (bool, error) {
	panic("not used by submitticket")
}

func (r *fakeJobs) CancelLeased(context.Context, uuid.UUID, uuid.UUID, time.Time) (bool, error) {
	panic("not used by submitticket")
}

func (r *fakeJobs) CompleteWithCode(context.Context, uuid.UUID, uuid.UUID, time.Time, string) (bool, error) {
	panic("not used by submitticket")
}

func (r *fakeJobs) EnqueueProcessTicket(_ context.Context, j port.NewJob) error {
	r.db.jobs = append(r.db.jobs, j)
	return nil
}

type fakeOutbox struct {
	port.OutboxRepo
	db *fakeDB
}

func (r *fakeOutbox) Add(_ context.Context, e port.OutboxEvent) error {
	r.db.outbox = append(r.db.outbox, e)
	return nil
}

type fakeAudit struct {
	db    *fakeDB
	start int
}

func (r *fakeAudit) Append(_ context.Context, e port.AuditEntry) error {
	if r.db.failAuditAfter >= 0 && len(r.db.audit)-r.start >= r.db.failAuditAfter {
		return errors.New("audit insert failed")
	}
	r.db.audit = append(r.db.audit, e)
	return nil
}

// fakeBlobs is an in-memory BlobStore.
type fakeBlobs struct {
	mu      sync.Mutex
	files   map[string][]byte
	failPut bool
	// failPutAt fails the Put of the n-th file (1-based) when non-zero.
	failPutAt int
	puts      int
}

func newFakeBlobs() *fakeBlobs { return &fakeBlobs{files: map[string][]byte{}} }

func (b *fakeBlobs) Put(_ context.Context, key string, data []byte) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.puts++
	if b.failPut || (b.failPutAt != 0 && b.puts == b.failPutAt) {
		return errors.New("disk full")
	}
	b.files[key] = append([]byte(nil), data...)
	return nil
}

func (b *fakeBlobs) Get(_ context.Context, key string) ([]byte, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	d, ok := b.files[key]
	if !ok {
		return nil, port.ErrBlobNotFound
	}
	return d, nil
}

func (b *fakeBlobs) Delete(_ context.Context, key string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.files, key)
	return nil
}

// fakeImages classifies uploads by their first bytes: "IMG" is a valid 100x50 PNG, "HEIC" an
// unsupported type, "BROKEN" an unreadable header, "HUGE" oversized dimensions.
type fakeImages struct{ calls int }

func (f *fakeImages) Inspect(data []byte) (port.ImageInfo, error) {
	f.calls++
	switch {
	case bytes.HasPrefix(data, []byte("IMG")):
		return port.ImageInfo{MediaType: attachment.MediaPNG, Width: 100, Height: 50}, nil
	case bytes.HasPrefix(data, []byte("HEIC")):
		return port.ImageInfo{}, apperr.New(apperr.UnsupportedMediaType, "x")
	case bytes.HasPrefix(data, []byte("BROKEN")):
		return port.ImageInfo{}, apperr.New(apperr.InvalidImage, "x")
	case bytes.HasPrefix(data, []byte("HUGE")):
		return port.ImageInfo{}, apperr.New(apperr.ImageDimensionsExceeded, "x")
	}
	return port.ImageInfo{}, errors.New("unexpected test data")
}

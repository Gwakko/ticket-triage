// Package memstore is an in-memory port.TxRunner for unit tests of use cases. A transaction that
// returns an error is rolled back to the snapshot taken at its start. Only the repository methods
// that use cases of M2.5 call are implemented; the others panic through the embedded nil port.
package memstore

import (
	"context"
	"slices"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/Gwakko/ticket-triage/internal/domain/ticket"
	"github.com/Gwakko/ticket-triage/internal/usecase/port"
)

// Job is a queue job as the store keeps it.
type Job struct {
	ID       uuid.UUID
	TicketID uuid.UUID
	Status   string
}

// OutboxRow is an outbox event with its publication state.
type OutboxRow struct {
	port.OutboxEvent
	Attempts      int
	NextAttemptAt time.Time
	PublishedAt   *time.Time
	LastError     string
}

// Store holds the data. Exported slices may be read by tests after the code under test finished.
type Store struct {
	mu          sync.Mutex
	Tickets     []ticket.Ticket
	Attachments map[uuid.UUID][]port.AttachmentView // by ticket id
	Jobs        []Job
	Outbox      []OutboxRow
	Audit       []port.AuditEntry

	// FailMarkPublished, when set, is returned once by the next MarkPublished call (then cleared).
	FailMarkPublished error
	// Txs counts started transactions.
	Txs int
}

var _ port.TxRunner = (*Store)(nil)

// New creates an empty store.
func New() *Store { return &Store{Attachments: map[uuid.UUID][]port.AttachmentView{}} }

type snapshot struct {
	tickets []ticket.Ticket
	jobs    []Job
	outbox  []OutboxRow
	audit   []port.AuditEntry
}

// InTx runs fn; on error the data returns to its state before fn.
func (s *Store) InTx(ctx context.Context, fn func(context.Context, port.Tx) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.Txs++
	snap := snapshot{
		tickets: slices.Clone(s.Tickets),
		jobs:    slices.Clone(s.Jobs),
		outbox:  cloneOutbox(s.Outbox),
		audit:   slices.Clone(s.Audit),
	}
	err := fn(ctx, port.Tx{
		Tickets:     &tickets{s: s},
		Attachments: &attachments{s: s},
		Jobs:        &jobs{s: s},
		Outbox:      &outbox{s: s},
		Audit:       &audit{s: s},
	})
	if err != nil {
		s.Tickets, s.Jobs, s.Outbox, s.Audit = snap.tickets, snap.jobs, snap.outbox, snap.audit
	}
	return err
}

func cloneOutbox(rows []OutboxRow) []OutboxRow {
	out := slices.Clone(rows)
	for i := range out {
		if out[i].PublishedAt != nil {
			t := *out[i].PublishedAt
			out[i].PublishedAt = &t
		}
	}
	return out
}

// Ticket returns the stored ticket.
func (s *Store) Ticket(id uuid.UUID) (ticket.Ticket, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, t := range s.Tickets {
		if t.ID == id {
			return t, true
		}
	}
	return ticket.Ticket{}, false
}

type tickets struct {
	port.TicketRepo
	s *Store
}

func (r *tickets) Insert(_ context.Context, t ticket.Ticket) error {
	r.s.Tickets = append(r.s.Tickets, t)
	return nil
}

func (r *tickets) Get(_ context.Context, id uuid.UUID) (ticket.Ticket, error) {
	for _, t := range r.s.Tickets {
		if t.ID == id {
			return t, nil
		}
	}
	return ticket.Ticket{}, port.ErrNotFound
}

// GetForUpdate is Get: the store runs one transaction at a time.
func (r *tickets) GetForUpdate(ctx context.Context, id uuid.UUID) (ticket.Ticket, error) {
	return r.Get(ctx, id)
}

func (r *tickets) UpdateState(_ context.Context, t ticket.Ticket) error {
	for i := range r.s.Tickets {
		if r.s.Tickets[i].ID == t.ID {
			r.s.Tickets[i] = t
			return nil
		}
	}
	return port.ErrNotFound
}

type attachments struct {
	port.AttachmentRepo
	s *Store
}

func (r *attachments) ListByTicket(_ context.Context, id uuid.UUID) ([]port.AttachmentView, error) {
	return slices.Clone(r.s.Attachments[id]), nil
}

type jobs struct {
	port.JobRepo
	s *Store
}

func (r *jobs) EnqueueProcessTicket(_ context.Context, j port.NewJob) error {
	r.s.Jobs = append(r.s.Jobs, Job{ID: j.ID, TicketID: j.TicketID, Status: "queued"})
	return nil
}

func (r *jobs) CancelQueuedForTicket(_ context.Context, id uuid.UUID, _ time.Time) (bool, error) {
	found := false
	for i := range r.s.Jobs {
		if r.s.Jobs[i].TicketID == id && r.s.Jobs[i].Status == "queued" {
			r.s.Jobs[i].Status = "cancelled"
			found = true
		}
	}
	return found, nil
}

type outbox struct {
	port.OutboxRepo
	s *Store
}

func (r *outbox) Add(_ context.Context, e port.OutboxEvent) error {
	r.s.Outbox = append(r.s.Outbox, OutboxRow{OutboxEvent: e, NextAttemptAt: e.CreatedAt})
	return nil
}

func (r *outbox) LockPending(_ context.Context, now time.Time, limit int) ([]port.PendingEvent, error) {
	var due []OutboxRow
	for _, row := range r.s.Outbox {
		if row.PublishedAt == nil && !row.NextAttemptAt.After(now) {
			due = append(due, row)
		}
	}
	slices.SortStableFunc(due, func(a, b OutboxRow) int {
		if c := a.CreatedAt.Compare(b.CreatedAt); c != 0 {
			return c
		}
		return slices.Compare(a.ID[:], b.ID[:])
	})
	if len(due) > limit {
		due = due[:limit]
	}
	events := make([]port.PendingEvent, len(due))
	for i, row := range due {
		events[i] = port.PendingEvent{OutboxEvent: row.OutboxEvent, Attempts: row.Attempts}
	}
	return events, nil
}

func (r *outbox) MarkPublished(_ context.Context, id uuid.UUID, now time.Time) error {
	if err := r.s.FailMarkPublished; err != nil {
		r.s.FailMarkPublished = nil
		return err
	}
	for i := range r.s.Outbox {
		if r.s.Outbox[i].ID == id {
			at := now
			r.s.Outbox[i].PublishedAt = &at
			return nil
		}
	}
	return port.ErrNotFound
}

func (r *outbox) MarkFailed(_ context.Context, id uuid.UUID, attempts int, next time.Time, lastError string) error {
	for i := range r.s.Outbox {
		if r.s.Outbox[i].ID == id {
			r.s.Outbox[i].Attempts = attempts
			r.s.Outbox[i].NextAttemptAt = next
			r.s.Outbox[i].LastError = lastError
			return nil
		}
	}
	return port.ErrNotFound
}

type audit struct {
	port.AuditRepo
	s *Store
}

func (r *audit) Append(_ context.Context, e port.AuditEntry) error {
	r.s.Audit = append(r.s.Audit, e)
	return nil
}

// IDs is a port.IDGen that returns UUIDv7 values.
type IDs struct{}

// NewID returns a new UUIDv7.
func (IDs) NewID() (uuid.UUID, error) { return uuid.NewV7() }

// AddTicket stores a valid ticket submitted by submittedBy at now and forces its status (and the
// cancel request time when status is processing with requested set). It also stores a queued job
// when the status is queued.
func (s *Store) AddTicket(submittedBy string, status ticket.Status, now time.Time) ticket.Ticket {
	s.mu.Lock()
	defer s.mu.Unlock()
	id, err := uuid.NewV7()
	if err != nil {
		panic(err)
	}
	t, err := ticket.NewTicket(ticket.NewParams{
		ID: id, CustomerID: "cust-1", Channel: "email", Text: "text of a test ticket",
		IdempotencyKey: "key-" + id.String(), SubmittedBy: submittedBy, MaxProcessing: 2 * time.Hour,
	}, now)
	if err != nil {
		panic(err)
	}
	t.Status = status
	s.Tickets = append(s.Tickets, t)
	if status == ticket.StatusQueued {
		jobID, _ := uuid.NewV7()
		s.Jobs = append(s.Jobs, Job{ID: jobID, TicketID: t.ID, Status: "queued"})
	}
	return t
}

// SetTicket replaces the stored ticket with the same id (for example to set CancelRequestedAt).
func (s *Store) SetTicket(t ticket.Ticket) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.Tickets {
		if s.Tickets[i].ID == t.ID {
			s.Tickets[i] = t
			return
		}
	}
	panic("memstore: unknown ticket")
}

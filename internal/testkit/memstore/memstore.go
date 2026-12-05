// Package memstore is an in-memory port.TxRunner for unit tests of use cases. A transaction that
// returns an error is rolled back to the snapshot taken at its start. Only the repository methods
// that use cases of M2.5 call are implemented; the others panic through the embedded nil port.
package memstore

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/Gwakko/ticket-triage/internal/domain/classification"
	"github.com/Gwakko/ticket-triage/internal/domain/review"
	"github.com/Gwakko/ticket-triage/internal/domain/ticket"
	"github.com/Gwakko/ticket-triage/internal/usecase/port"
)

// Job is a queue job as the store keeps it.
type Job struct {
	ID       uuid.UUID
	TicketID uuid.UUID
	Status   string
	// LeaseToken is the token of the lease holding the job (status running).
	LeaseToken    uuid.UUID
	LastErrorCode string
}

// ClassificationRow is a saved classification with its ticket.
type ClassificationRow struct {
	TicketID uuid.UUID
	port.StoredClassification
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

	Classifications []ClassificationRow
	LLMCalls        []port.LLMCall
	Decisions       []port.NewDecision
	Reviews         []port.NewReviewItem
	// ReviewItems are the review items as the read side sees them (the Reviews rows converted, then
	// closed by SaveResolution).
	ReviewItems []review.ReviewItem
	// Records are the attachments with the keys of their files (AddAttachment).
	Records []port.AttachmentRecord
	// ImageLevels are the stored image results of the attachments.
	ImageLevels []port.StoredImageLevel
	imageCache  []imageCacheRow
	// Webhooks are the webhook deliveries and DeadLetters their dead letters.
	Webhooks    []WebhookRow
	DeadLetters []port.DeadLetter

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
	classes []ClassificationRow
	calls   []port.LLMCall
	decs    []port.NewDecision
	reviews []port.NewReviewItem
	items   []review.ReviewItem
	records []port.AttachmentRecord
	views   map[uuid.UUID][]port.AttachmentView
	hooks   []WebhookRow
	dead    []port.DeadLetter
	levels  []port.StoredImageLevel
	cache   []imageCacheRow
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
		classes: slices.Clone(s.Classifications),
		calls:   slices.Clone(s.LLMCalls),
		decs:    slices.Clone(s.Decisions),
		reviews: slices.Clone(s.Reviews),
		items:   slices.Clone(s.ReviewItems),
		records: slices.Clone(s.Records),
		views:   cloneViews(s.Attachments),
		hooks:   slices.Clone(s.Webhooks),
		dead:    slices.Clone(s.DeadLetters),
		levels:  slices.Clone(s.ImageLevels),
		cache:   slices.Clone(s.imageCache),
	}
	err := fn(ctx, port.Tx{
		Tickets:     &tickets{s: s},
		Attachments: &attachments{s: s},
		Jobs:        &jobs{s: s},
		Outbox:      &outbox{s: s},
		Audit:       &audit{s: s},
		AuditLog:    &audit{s: s},

		Classifications: &classifications{s: s},
		LLMCalls:        &llmCalls{s: s},
		Decisions:       &decisions{s: s},
		Reviews:         &reviews{s: s},
		ImageAnalyses:   &imageLevels{s: s},
		Webhooks:        &webhooks{s: s},
	})
	if err != nil {
		s.Tickets, s.Jobs, s.Outbox, s.Audit = snap.tickets, snap.jobs, snap.outbox, snap.audit
		s.Classifications, s.LLMCalls = snap.classes, snap.calls
		s.Decisions, s.Reviews = snap.decs, snap.reviews
		s.ReviewItems, s.Records, s.Attachments = snap.items, snap.records, snap.views
		s.Webhooks, s.DeadLetters = snap.hooks, snap.dead
		s.ImageLevels, s.imageCache = snap.levels, snap.cache
	}
	return err
}

func cloneViews(m map[uuid.UUID][]port.AttachmentView) map[uuid.UUID][]port.AttachmentView {
	out := make(map[uuid.UUID][]port.AttachmentView, len(m))
	for k, v := range m {
		out[k] = slices.Clone(v)
	}
	return out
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

// HoldsLease reports whether the job runs under the token.
func (r *jobs) HoldsLease(_ context.Context, id, token uuid.UUID) (bool, error) {
	for _, j := range r.s.Jobs {
		if j.ID == id {
			return j.Status == "running" && j.LeaseToken == token, nil
		}
	}
	return false, nil
}

func (r *jobs) setStatus(id, token uuid.UUID, status, code string) bool {
	for i := range r.s.Jobs {
		j := &r.s.Jobs[i]
		if j.ID == id && j.Status == "running" && j.LeaseToken == token {
			j.Status = status
			if code != "" {
				j.LastErrorCode = code
			}
			return true
		}
	}
	return false
}

func (r *jobs) CancelLeased(_ context.Context, id, token uuid.UUID, _ time.Time) (bool, error) {
	return r.setStatus(id, token, "cancelled", ""), nil
}

func (r *jobs) Complete(_ context.Context, id, token uuid.UUID, _ time.Time) (bool, error) {
	return r.setStatus(id, token, "done", ""), nil
}

func (r *jobs) CompleteWithCode(_ context.Context, id, token uuid.UUID, _ time.Time, code string) (bool, error) {
	return r.setStatus(id, token, "done", code), nil
}

func (r *jobs) MarkDead(_ context.Context, id, token uuid.UUID, _ time.Time, code string) (bool, error) {
	return r.setStatus(id, token, "dead", code), nil
}

type classifications struct{ s *Store }

func (r *classifications) ListForTicket(_ context.Context, id uuid.UUID, prompt, schema string) ([]port.StoredClassification, error) {
	var out []port.StoredClassification
	for _, row := range r.s.Classifications {
		m := row.Classification.Meta
		if row.TicketID == id && m.PromptVersion == prompt && m.SchemaVersion == schema {
			out = append(out, row.StoredClassification)
		}
	}
	slices.SortStableFunc(out, func(a, b port.StoredClassification) int {
		return strings.Compare(string(a.Classification.Meta.Tier), string(b.Classification.Meta.Tier))
	})
	return out, nil
}

func (r *classifications) Insert(_ context.Context, c port.NewClassification) (bool, error) {
	m := c.Classification.Meta
	for _, row := range r.s.Classifications {
		o := row.Classification.Meta
		if row.TicketID == c.TicketID && o.Tier == m.Tier && o.PromptVersion == m.PromptVersion && o.SchemaVersion == m.SchemaVersion {
			return false, nil
		}
	}
	r.s.Classifications = append(r.s.Classifications, ClassificationRow{
		TicketID: c.TicketID,
		StoredClassification: port.StoredClassification{
			ID: c.ID, CopiedFrom: c.CopiedFrom, Classification: c.Classification, CreatedAt: c.CreatedAt,
		},
	})
	return true, nil
}

type llmCalls struct{ s *Store }

func (r *llmCalls) Insert(_ context.Context, c port.LLMCall) error {
	r.s.LLMCalls = append(r.s.LLMCalls, c)
	return nil
}

func (r *llmCalls) UsedTokens(_ context.Context, id uuid.UUID) (int, error) {
	n := 0
	for _, c := range r.s.LLMCalls {
		if c.TicketID == id {
			n += c.InputTokens + c.OutputTokens
		}
	}
	return n, nil
}

// ErrDuplicateDecision is returned by a second decision insert for one ticket (the unique key of
// decisions.ticket_id, 03 section 8.2).
var ErrDuplicateDecision = errors.New("memstore: duplicate decision for the ticket")

type decisions struct{ s *Store }

func (r *decisions) Insert(_ context.Context, d port.NewDecision) error {
	for _, o := range r.s.Decisions {
		if o.TicketID == d.TicketID {
			return ErrDuplicateDecision
		}
	}
	r.s.Decisions = append(r.s.Decisions, d)
	return nil
}

type reviews struct{ s *Store }

func (r *reviews) Insert(_ context.Context, item port.NewReviewItem) error {
	for _, o := range r.s.Reviews {
		if o.TicketID == item.TicketID {
			return errors.New("memstore: duplicate review item for the ticket")
		}
	}
	r.s.Reviews = append(r.s.Reviews, item)
	labels := review.Labels{Category: classification.Category(item.Proposed.Category), IsClaim: item.Proposed.IsClaim,
		Importance: classification.Importance(item.Proposed.Importance), Urgency: classification.Urgency(item.Proposed.Urgency),
		Action: classification.Action(item.Proposed.Action)}
	if item.Proposed.TemplateID != nil {
		t := classification.TemplateID(*item.Proposed.TemplateID)
		labels.TemplateID = &t
	}
	r.s.ReviewItems = append(r.s.ReviewItems, review.ReviewItem{
		ID: item.ID, TicketID: item.TicketID, Kind: review.Kind(item.Kind), Priority: review.Priority(item.Priority),
		Status: review.StatusOpen, Version: 1, Proposed: labels, CreatedAt: item.CreatedAt,
	})
	return nil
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

// LeaseJob puts the queued job of the ticket under the lease token, as a worker would, and
// returns it (attempts and max attempts are the caller's to describe in port.LeasedJob).
func (s *Store) LeaseJob(ticketID, token uuid.UUID) Job {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.Jobs {
		if s.Jobs[i].TicketID == ticketID && s.Jobs[i].Status == "queued" {
			s.Jobs[i].Status, s.Jobs[i].LeaseToken = "running", token
			return s.Jobs[i]
		}
	}
	panic("memstore: no queued job for the ticket")
}

// SetLeaseToken replaces the lease token of the running job of the ticket: another worker took
// the job over.
func (s *Store) SetLeaseToken(ticketID, token uuid.UUID) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.Jobs {
		if s.Jobs[i].TicketID == ticketID && s.Jobs[i].Status == "running" {
			s.Jobs[i].LeaseToken = token
			return
		}
	}
	panic("memstore: no running job for the ticket")
}

// JobOf returns the job of the ticket.
func (s *Store) JobOf(ticketID uuid.UUID) Job {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, j := range s.Jobs {
		if j.TicketID == ticketID {
			return j
		}
	}
	panic("memstore: no job for the ticket")
}

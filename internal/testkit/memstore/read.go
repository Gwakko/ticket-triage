package memstore

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/Gwakko/ticket-triage/internal/domain/attachment"
	"github.com/Gwakko/ticket-triage/internal/domain/classification"
	"github.com/Gwakko/ticket-triage/internal/domain/policy"
	"github.com/Gwakko/ticket-triage/internal/domain/review"
	"github.com/Gwakko/ticket-triage/internal/usecase/port"
)

// The read side of the repositories (M7.1). Everything here is only as ordered and filtered as the
// ports promise; the SQL of the real repositories is covered by integration tests.

// AddAttachment stores an attachment record (and its view for ticket reads).
func (s *Store) AddAttachment(rec port.AttachmentRecord) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.Records = append(s.Records, rec)
	s.Attachments[rec.TicketID] = append(s.Attachments[rec.TicketID], port.AttachmentView{
		ID: rec.ID, Ordinal: rec.Ordinal, Filename: rec.Filename, State: rec.State, FinalVerdict: rec.FinalVerdict,
	})
}

// AttachmentState returns the state of the stored attachment.
func (s *Store) AttachmentState(id uuid.UUID) attachment.State {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, r := range s.Records {
		if r.ID == id {
			return r.State
		}
	}
	panic("memstore: unknown attachment")
}

// ReviewItem returns the stored review item.
func (s *Store) ReviewItem(id uuid.UUID) review.ReviewItem {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, r := range s.ReviewItems {
		if r.ID == id {
			return r
		}
	}
	panic("memstore: unknown review item")
}

func (r *attachments) Get(_ context.Context, id uuid.UUID) (port.AttachmentRecord, error) {
	for _, rec := range r.s.Records {
		if rec.ID == id {
			return rec, nil
		}
	}
	return port.AttachmentRecord{}, port.ErrNotFound
}

func (r *attachments) ListRecords(_ context.Context, ticketID uuid.UUID) ([]port.AttachmentRecord, error) {
	var out []port.AttachmentRecord
	for _, rec := range r.s.Records {
		if rec.TicketID == ticketID {
			out = append(out, rec)
		}
	}
	slices.SortFunc(out, func(a, b port.AttachmentRecord) int { return a.Ordinal - b.Ordinal })
	return out, nil
}

func (r *attachments) SetReviewState(_ context.Context, id uuid.UUID, from, to attachment.State, _ time.Time) (bool, error) {
	for i := range r.s.Records {
		if r.s.Records[i].ID != id || r.s.Records[i].State != from {
			continue
		}
		r.s.Records[i].State = to
		views := r.s.Attachments[r.s.Records[i].TicketID]
		for j := range views {
			if views[j].ID == id {
				views[j].State = to
			}
		}
		return true, nil
	}
	return false, nil
}

func (r *decisions) GetByTicket(_ context.Context, id uuid.UUID) (policy.Decision, error) {
	for _, d := range r.s.Decisions {
		if d.TicketID == id {
			return d.Decision, nil
		}
	}
	return policy.Decision{}, port.ErrNotFound
}

func (r *classifications) ListAll(_ context.Context, id uuid.UUID) ([]port.StoredClassification, error) {
	newest := map[string]port.StoredClassification{}
	for _, row := range r.s.Classifications {
		tier := string(row.Classification.Meta.Tier)
		if row.TicketID == id && (newest[tier].ID == uuid.Nil || row.CreatedAt.After(newest[tier].CreatedAt)) {
			newest[tier] = row.StoredClassification
		}
	}
	var out []port.StoredClassification
	for _, c := range newest {
		out = append(out, c)
	}
	slices.SortFunc(out, func(a, b port.StoredClassification) int {
		return strings.Compare(string(a.Classification.Meta.Tier), string(b.Classification.Meta.Tier))
	})
	return out, nil
}

// RoutingVersionsSince groups the calls by routing version.
func (r *llmCalls) RoutingVersionsSince(_ context.Context, since time.Time) ([]port.RoutingVersionUse, error) {
	byVersion := map[string]*port.RoutingVersionUse{}
	for _, c := range r.s.LLMCalls {
		if c.CreatedAt.Before(since) {
			continue
		}
		u := byVersion[c.RoutingVersion]
		if u == nil {
			u = &port.RoutingVersionUse{RoutingVersion: c.RoutingVersion}
			byVersion[c.RoutingVersion] = u
		}
		u.Calls++
		if c.CreatedAt.After(u.LastCallAt) {
			u.LastCallAt = c.CreatedAt
		}
	}
	var out []port.RoutingVersionUse
	for _, u := range byVersion {
		out = append(out, *u)
	}
	slices.SortFunc(out, func(a, b port.RoutingVersionUse) int {
		if c := b.LastCallAt.Compare(a.LastCallAt); c != 0 {
			return c
		}
		return strings.Compare(a.RoutingVersion, b.RoutingVersion)
	})
	return out, nil
}

// ListByTicket returns the audit entries of the ticket; the id of an entry is its position (from 1).
func (r *audit) ListByTicket(_ context.Context, id uuid.UUID, after int64, limit int) ([]port.AuditRecord, error) {
	var out []port.AuditRecord
	for i, e := range r.s.Audit {
		rid := int64(i + 1)
		if e.TicketID != nil && *e.TicketID == id && rid > after && len(out) < limit {
			out = append(out, port.AuditRecord{ID: rid, AuditEntry: e})
		}
	}
	return out, nil
}

type imageLevels struct {
	port.ImageAnalysisRepo
	s *Store
}

func (r *imageLevels) ListAllLevels(_ context.Context, ticketID uuid.UUID) ([]port.StoredImageLevel, error) {
	ids := map[uuid.UUID]int{}
	for _, rec := range r.s.Records {
		if rec.TicketID == ticketID {
			ids[rec.ID] = rec.Ordinal
		}
	}
	var out []port.StoredImageLevel
	for _, l := range r.s.ImageLevels {
		if _, ok := ids[l.AttachmentID]; ok {
			out = append(out, l)
		}
	}
	slices.SortStableFunc(out, func(a, b port.StoredImageLevel) int {
		if c := ids[a.AttachmentID] - ids[b.AttachmentID]; c != 0 {
			return c
		}
		return strings.Compare(string(a.Tier), string(b.Tier))
	})
	return out, nil
}

func (r *reviews) find(match func(review.ReviewItem) bool) (review.ReviewItem, error) {
	for _, it := range r.s.ReviewItems {
		if match(it) {
			return it, nil
		}
	}
	return review.ReviewItem{}, port.ErrNotFound
}

func (r *reviews) Get(_ context.Context, id uuid.UUID) (review.ReviewItem, error) {
	return r.find(func(it review.ReviewItem) bool { return it.ID == id })
}

// GetForUpdate is Get: the store runs one transaction at a time.
func (r *reviews) GetForUpdate(ctx context.Context, id uuid.UUID) (review.ReviewItem, error) {
	return r.Get(ctx, id)
}

func (r *reviews) GetByTicket(_ context.Context, id uuid.UUID) (review.ReviewItem, error) {
	return r.find(func(it review.ReviewItem) bool { return it.TicketID == id })
}

func (r *reviews) SaveResolution(_ context.Context, item review.ReviewItem) error {
	for i := range r.s.ReviewItems {
		if r.s.ReviewItems[i].ID == item.ID && r.s.ReviewItems[i].Status == review.StatusOpen {
			r.s.ReviewItems[i] = item
			return nil
		}
	}
	return port.ErrNotFound
}

// List returns the rows in the order of the queue, filtered and cut as the repository does.
func (r *reviews) List(_ context.Context, q port.ReviewQuery) ([]port.ReviewSummary, error) {
	var rows []review.ReviewItem
	for _, it := range r.s.ReviewItems {
		if it.Status == q.Status && (q.Priority == nil || it.Priority == *q.Priority) {
			rows = append(rows, it)
		}
	}
	less := func(a, b review.ReviewItem) int { // queue order
		if q.Status == review.StatusResolved {
			if c := b.ResolvedAt.Compare(*a.ResolvedAt); c != 0 {
				return c
			}
			return slices.Compare(b.ID[:], a.ID[:])
		}
		if c := b.Priority.Rank() - a.Priority.Rank(); c != 0 {
			return c
		}
		if c := a.CreatedAt.Compare(b.CreatedAt); c != 0 {
			return c
		}
		return slices.Compare(a.ID[:], b.ID[:])
	}
	slices.SortFunc(rows, less)
	var out []port.ReviewSummary
	for _, it := range rows {
		if q.After != nil {
			key := review.ReviewItem{ID: q.After.ID, Priority: rankPriority(q.After.Rank), CreatedAt: q.After.At, ResolvedAt: &q.After.At}
			if less(it, key) <= 0 {
				continue
			}
		}
		if len(out) == q.Limit {
			break
		}
		out = append(out, port.ReviewSummary{ReviewItem: it, Reasons: r.reasons(it.TicketID)})
	}
	return out, nil
}

func (r *reviews) reasons(ticketID uuid.UUID) []string {
	for _, d := range r.s.Decisions {
		if d.TicketID == ticketID {
			out := make([]string, len(d.Decision.Reasons))
			for i, c := range d.Decision.Reasons {
				out[i] = string(c)
			}
			return out
		}
	}
	return nil
}

func rankPriority(rank int) review.Priority {
	for _, p := range []review.Priority{review.PriorityCritical, review.PriorityHigh, review.PriorityNormal, review.PriorityLow} {
		if p.Rank() == rank {
			return p
		}
	}
	return review.PriorityLow
}

func portStored(id uuid.UUID, c classification.Classification, at time.Time) port.StoredClassification {
	return port.StoredClassification{ID: id, Classification: c, CreatedAt: at}
}

func newDecision(id, ticketID uuid.UUID, d policy.Decision, at time.Time) port.NewDecision {
	return port.NewDecision{ID: id, TicketID: ticketID, Decision: d, CreatedAt: at}
}

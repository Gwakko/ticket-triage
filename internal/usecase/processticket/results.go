package processticket

import (
	"context"
	"fmt"

	"github.com/Gwakko/ticket-triage/internal/domain/classification"
	"github.com/Gwakko/ticket-triage/internal/domain/resultmeta"
	"github.com/Gwakko/ticket-triage/internal/domain/ticket"
	"github.com/Gwakko/ticket-triage/internal/prompts"
	"github.com/Gwakko/ticket-triage/internal/usecase/port"
	"github.com/Gwakko/ticket-triage/internal/usecase/triage"
)

// inputs are the stored facts the classification step starts from.
type inputs struct {
	// fast and strong are the classifications already saved for the current prompt and schema
	// versions (own or copied), whatever route produced them (03 sections 4.4, 6.12).
	fast, strong *classification.Classification
	// usedTokens is the sum of the tokens of all llm_calls of the ticket (03 section 6.5).
	usedTokens int
}

// loadInputs reads the saved classifications and the used tokens. A duplicate ticket whose source
// already has classifications for the current versions gets copies of them (03 section 4.4,
// copied_from, no call); a source without them is classified normally.
func (h *Handler) loadInputs(ctx context.Context, job port.LeasedJob, t ticket.Ticket) (inputs, error) {
	var (
		own    []port.StoredClassification
		source []port.StoredClassification
		used   int
	)
	err := h.d.Tx.InTx(ctx, func(ctx context.Context, tx port.Tx) error {
		var err error
		prompt, schema := prompts.ClassifyVersion, prompts.ClassificationSchemaName
		if own, err = tx.Classifications.ListForTicket(ctx, t.ID, prompt, schema); err != nil {
			return fmt.Errorf("list classifications: %w", err)
		}
		if used, err = tx.LLMCalls.UsedTokens(ctx, t.ID); err != nil {
			return fmt.Errorf("sum llm tokens: %w", err)
		}
		if t.DuplicateOf != nil && tierOf(own, resultmeta.TierFast) == nil {
			if source, err = tx.Classifications.ListForTicket(ctx, *t.DuplicateOf, prompt, schema); err != nil {
				return fmt.Errorf("list source classifications: %w", err)
			}
		}
		return nil
	})
	if err != nil {
		return inputs{}, err
	}

	if src := tierOf(source, resultmeta.TierFast); src != nil {
		own, err = h.copyFrom(ctx, job, t, source)
		if err != nil {
			return inputs{}, err
		}
	}
	in := inputs{usedTokens: used}
	if s := tierOf(own, resultmeta.TierFast); s != nil {
		in.fast = &s.Classification
	}
	if s := tierOf(own, resultmeta.TierStrong); s != nil {
		in.strong = &s.Classification
	}
	return in, nil
}

func tierOf(list []port.StoredClassification, tier resultmeta.Tier) *port.StoredClassification {
	for i := range list {
		if list[i].Classification.Meta.Tier == tier {
			return &list[i]
		}
	}
	return nil
}

// copyFrom copies the classifications of the source ticket, in one fenced transaction. Rows
// another run already saved are kept (ON CONFLICT DO NOTHING); the ticket's own rows are returned.
func (h *Handler) copyFrom(ctx context.Context, job port.LeasedJob, t ticket.Ticket, source []port.StoredClassification) ([]port.StoredClassification, error) {
	var own []port.StoredClassification
	err := h.d.Tx.InTx(ctx, func(ctx context.Context, tx port.Tx) error {
		if err := h.fence(ctx, tx, job); err != nil {
			return err
		}
		now := h.d.Clock.Now().UTC()
		for _, s := range source {
			id, err := h.d.IDs.NewID()
			if err != nil {
				return fmt.Errorf("generate classification id: %w", err)
			}
			from := s.ID
			if err := h.insertClassification(ctx, tx, port.NewClassification{
				ID: id, TicketID: t.ID, Classification: s.Classification, CopiedFrom: &from, CreatedAt: now,
			}); err != nil {
				return err
			}
		}
		prompt, schema := prompts.ClassifyVersion, prompts.ClassificationSchemaName
		var err error
		own, err = tx.Classifications.ListForTicket(ctx, t.ID, prompt, schema)
		if err != nil {
			return fmt.Errorf("list classifications: %w", err)
		}
		return nil
	})
	return own, err
}

// insertClassification saves a classification (the meta, including the route and routing version,
// comes along) and appends the audit record ticket.classified when the row was new.
func (h *Handler) insertClassification(ctx context.Context, tx port.Tx, c port.NewClassification) error {
	inserted, err := tx.Classifications.Insert(ctx, c)
	if err != nil {
		return fmt.Errorf("save classification: %w", err)
	}
	if !inserted {
		return nil
	}
	m := c.Classification.Meta
	details := map[string]string{
		"tier": string(m.Tier), "provider": m.Provider, "model_id": m.ModelID, "route_id": string(m.RouteID),
		"routing_version": m.RoutingVersion, "fallback_depth": fmt.Sprint(m.FallbackDepth),
		"prompt_version": m.PromptVersion, "schema_version": m.SchemaVersion,
	}
	if c.CopiedFrom != nil {
		details["copied_from"] = c.CopiedFrom.String()
	}
	return h.audit(ctx, tx, c.CreatedAt, actionClassified, c.TicketID, details)
}

// save stores the results of the step and completes the job in one transaction. The job row is
// locked first and Complete is fenced by the lease token: when the lease was taken over the
// transaction rolls back and nothing is written (03 section 5.2). When cancellation was requested
// meanwhile, the results of the calls that were made are kept and the ticket is cancelled instead
// (03 section 8.3, "on finalization").
func (h *Handler) save(ctx context.Context, job port.LeasedJob, res triage.ClassifyResult, in inputs) error {
	return h.d.Tx.InTx(ctx, func(ctx context.Context, tx port.Tx) error {
		if err := h.fence(ctx, tx, job); err != nil {
			return err
		}
		now := h.d.Clock.Now().UTC()
		t, err := tx.Tickets.GetForUpdate(ctx, job.TicketID)
		if err != nil {
			return fmt.Errorf("load ticket: %w", err)
		}
		for _, c := range []*classification.Classification{res.Fast, res.Strong} {
			if c == nil || c == in.fast || c == in.strong {
				continue // absent or already saved (own or copied)
			}
			id, err := h.d.IDs.NewID()
			if err != nil {
				return fmt.Errorf("generate classification id: %w", err)
			}
			if err := h.insertClassification(ctx, tx, port.NewClassification{
				ID: id, TicketID: t.ID, Classification: *c, CreatedAt: now,
			}); err != nil {
				return err
			}
		}
		if t.CancelRequestedAt != nil || t.Status == ticket.StatusCancelled {
			return h.cancelInTx(ctx, tx, job, t, now)
		}
		if t.Status != ticket.StatusProcessing {
			return h.unexpectedStatus(t)
		}
		ok, err := tx.Jobs.Complete(ctx, job.ID, job.LeaseToken, now)
		if err != nil {
			return fmt.Errorf("complete job: %w", err)
		}
		if !ok {
			return errLeaseLost
		}
		return nil
	})
}

// unexpectedStatus is the defensive branch of 03 section 8.1 step 2: the transaction is rolled
// back and the job is retried (and ends dead when it keeps happening).
func (h *Handler) unexpectedStatus(t ticket.Ticket) error {
	h.d.Logger.Error("unexpected ticket status at the end of processing",
		"ticket_id", t.ID.String(), "status", string(t.Status), "code", CodeUnexpectedTicketSts)
	return fmt.Errorf("%s: %s", CodeUnexpectedTicketSts, t.Status)
}

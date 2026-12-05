package processticket

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/Gwakko/ticket-triage/internal/domain/attachment"
	"github.com/Gwakko/ticket-triage/internal/domain/classification"
	"github.com/Gwakko/ticket-triage/internal/domain/policy"
	"github.com/Gwakko/ticket-triage/internal/domain/resultmeta"
	"github.com/Gwakko/ticket-triage/internal/domain/ticket"
	"github.com/Gwakko/ticket-triage/internal/prompts"
	"github.com/Gwakko/ticket-triage/internal/usecase/port"
	"github.com/Gwakko/ticket-triage/internal/usecase/routing"
	"github.com/Gwakko/ticket-triage/internal/usecase/triage"
	"github.com/Gwakko/ticket-triage/internal/usecase/triage/prepare"
)

// Audit actions and outbox events of the finalization (01 section 5.6, 04 section 6).
const (
	actionDecided     = "ticket.decided"
	actionReviewOpen  = "review.opened"
	eventClassified   = "ticket.classified"
	eventAutoHandled  = "ticket.auto_handled"
	eventReviewOpened = "ticket.review_opened"
)

// jobEnd says how the finalization ends the job.
type jobEnd struct {
	// dead is the terminal code when the job ends dead (03 section 5.4); empty for a job that is done.
	dead string
	// failure is the code of a failed step recorded on a job that is done with a decision.
	failure string
}

// finalFacts are the results and facts the policy decides on.
type finalFacts struct {
	fast, strong     *classification.Classification
	failure          *policy.FailureCode
	escalationFailed bool
	text             triage.TextFacts
	attachments      []policy.AttachmentFacts
	// plan is what the finalization writes to the attachments (03 section 8.1 step 3).
	plan []attachmentFinal
	end  jobEnd
}

// attachmentFacts reads the attachments of the ticket as the policy sees them. Image analysis is
// not part of the pipeline yet (M6): an attachment carries its stored state only, so only a
// rejected attachment influences the decision (rule H-15).
func attachmentFacts(ctx context.Context, tx port.Tx, ticketID uuid.UUID) ([]policy.AttachmentFacts, error) {
	views, err := tx.Attachments.ListByTicket(ctx, ticketID)
	if err != nil {
		return nil, fmt.Errorf("list attachments: %w", err)
	}
	out := make([]policy.AttachmentFacts, len(views))
	for i, v := range views {
		out[i] = policy.AttachmentFacts{State: v.State}
	}
	return out, nil
}

// textEmpty reports the policy fact TextEmpty: the text is empty after trimming (02 section 1).
func textEmpty(t ticket.Ticket) bool { return strings.TrimSpace(t.Text) == "" }

// knownInput is what the ticket itself tells the policy before any result exists; the escalation
// decider extends it with the facts of the prepared text.
func knownInput(t ticket.Ticket, atts []policy.AttachmentFacts) policy.Input {
	return policy.Input{Attachments: atts, TextEmpty: textEmpty(t), RepeatSubmission: t.DuplicateOf != nil}
}

// finalizeInTx is S6 and S7 of 03 section 8.1 inside the caller's transaction, after the caller
// fenced the lease and locked the ticket and found it neither cancelled nor cancel-requested: the
// policy decision, the decision row, the review item, the ticket status, the audit records, the
// outbox events and the end of the job. In a branch of the finalization exactly one decision is
// written (decisions.ticket_id is unique).
//
// out receives how the job ended and the decision; the caller reports it after the commit.
func (h *Handler) finalizeInTx(ctx context.Context, tx port.Tx, job port.LeasedJob, t ticket.Ticket, f finalFacts, out *jobOutcome) error {
	ctx, sp := h.d.Telemetry.Start(ctx, "finalize")
	defer sp.End()
	now := h.d.Clock.Now().UTC()
	in := knownInput(t, f.attachments)
	in.Fast, in.Strong, in.ClassifyFailure, in.EscalationFailed = f.fast, f.strong, f.failure, f.escalationFailed
	in.TextTruncated, in.InjectionHeuristic = f.text.Truncated, f.text.InjectionHeuristic
	_, pspan := h.d.Telemetry.Start(ctx, "policy.evaluate")
	d := policy.Evaluate(in, h.d.Policy)
	if f.end.dead != "" {
		d = terminalDecision(d, f.end.dead)
	}
	pspan.SetAttributes(port.StringAttr("outcome", string(d.Outcome)), port.IntAttr("reasons", len(d.Reasons)))
	pspan.End()

	decisionID, err := h.d.IDs.NewID()
	if err != nil {
		return fmt.Errorf("generate decision id: %w", err)
	}
	if err := h.applyPlan(ctx, tx, t, now, f.plan); err != nil {
		return err
	}
	if err := tx.Decisions.Insert(ctx, port.NewDecision{ID: decisionID, TicketID: t.ID, Decision: d, CreatedAt: now}); err != nil {
		return fmt.Errorf("insert decision: %w", err)
	}

	var labels *policy.Labels
	if f.fast != nil && f.failure == nil {
		l := policy.EffectiveLabels(f.fast, f.strong)
		labels = &l
	}
	var reviewID uuid.UUID
	if d.Outcome != policy.OutcomeAutoHandle {
		if reviewID, err = h.openReview(ctx, tx, t, d, labels, now); err != nil {
			return err
		}
	}

	if t.Status == ticket.StatusQueued {
		// Terminal finalization before the first processing step (03 section 5.1 items 2 and 3).
		if err := t.StartProcessing(now); err != nil {
			return err
		}
	}
	disposition := ticket.InReview
	if d.Outcome == policy.OutcomeAutoHandle {
		disposition = ticket.AutoHandled
	}
	if err := t.Decide(disposition, now); err != nil {
		return err
	}
	if err := tx.Tickets.UpdateState(ctx, t); err != nil {
		return fmt.Errorf("store ticket: %w", err)
	}
	if err := h.audit(ctx, tx, now, actionDecided, t.ID, decidedDetails(d)); err != nil {
		return err
	}

	if labels != nil {
		if err := h.addEvent(ctx, tx, now, eventClassified, t.ID, classifiedPayload(*labels)); err != nil {
			return err
		}
	}
	if d.Outcome == policy.OutcomeAutoHandle {
		err = h.addEvent(ctx, tx, now, eventAutoHandled, t.ID, map[string]any{
			"category": labelString(labels, func(l policy.Labels) string { return string(l.Category) }),
			"action":   string(d.Action), "template_id": templateOf(d.TemplateID),
			"primary_language": labelString(labels, func(l policy.Labels) string { return string(l.PrimaryLanguage) }),
			"policy_version":   d.PolicyVersion, "routing_versions": nonNilStrings(d.RoutingVersions),
		})
	} else {
		err = h.addEvent(ctx, tx, now, eventReviewOpened, t.ID, map[string]any{
			"review_id": reviewID.String(), "kind": string(d.Outcome), "priority": string(*d.Priority),
			"reasons": reasonStrings(d.Reasons), "policy_version": d.PolicyVersion,
			"routing_versions": nonNilStrings(d.RoutingVersions),
		})
	}
	if err != nil {
		return err
	}
	for _, a := range f.plan {
		if a.write && a.facts.State == attachment.StateQuarantined {
			if err := h.addEvent(ctx, tx, now, eventAttachmentQuarant, t.ID, map[string]any{
				"attachment_id": a.id.String(), "reasons": imageReasons(d),
			}); err != nil {
				return err
			}
		}
	}
	if err := h.endJob(ctx, tx, job, now, f.end); err != nil {
		return err
	}
	out.decision = &d
	out.result = resultDone
	if f.end.dead != "" {
		out.result = resultDead
	}
	return nil
}

// openReview stores the open review item (version 1) of a needs_human or needs_approval decision
// and the audit record review.opened.
func (h *Handler) openReview(ctx context.Context, tx port.Tx, t ticket.Ticket, d policy.Decision, l *policy.Labels, now time.Time) (uuid.UUID, error) {
	id, err := h.d.IDs.NewID()
	if err != nil {
		return uuid.Nil, fmt.Errorf("generate review id: %w", err)
	}
	proposed := port.ReviewLabels{Action: string(d.Action)}
	if d.TemplateID != nil {
		s := string(*d.TemplateID)
		proposed.TemplateID = &s
	}
	if l != nil {
		proposed.Category, proposed.Importance, proposed.Urgency = string(l.Category), string(l.Importance), string(l.Urgency)
		proposed.IsClaim = l.IsClaim
	}
	if err := tx.Reviews.Insert(ctx, port.NewReviewItem{
		ID: id, TicketID: t.ID, Kind: d.Outcome, Priority: *d.Priority, Proposed: proposed, CreatedAt: now,
	}); err != nil {
		return uuid.Nil, fmt.Errorf("insert review item: %w", err)
	}
	ticketID := t.ID
	if err := tx.Audit.Append(ctx, port.AuditEntry{
		OccurredAt: now, ActorType: port.ActorTypeSystem, ActorID: port.ActorIDSystem, Action: actionReviewOpen,
		TicketID: &ticketID, ReviewID: &id,
		Details: map[string]string{"kind": string(d.Outcome), "priority": string(*d.Priority)},
	}); err != nil {
		return uuid.Nil, fmt.Errorf("append audit: %w", err)
	}
	return id, nil
}

// endJob ends the job under the lease token: done, done with the code of a failed step, or dead.
func (h *Handler) endJob(ctx context.Context, tx port.Tx, job port.LeasedJob, now time.Time, end jobEnd) error {
	var (
		ok  bool
		err error
	)
	switch {
	case end.dead != "":
		ok, err = tx.Jobs.MarkDead(ctx, job.ID, job.LeaseToken, now, end.dead)
	case end.failure != "":
		ok, err = tx.Jobs.CompleteWithCode(ctx, job.ID, job.LeaseToken, now, end.failure)
	default:
		ok, err = tx.Jobs.Complete(ctx, job.ID, job.LeaseToken, now)
	}
	if err != nil {
		return fmt.Errorf("end job: %w", err)
	}
	if !ok {
		return errLeaseLost
	}
	return nil
}

func (h *Handler) addEvent(ctx context.Context, tx port.Tx, now time.Time, typ string, ticketID uuid.UUID, payload map[string]any) error {
	id, err := h.d.IDs.NewID()
	if err != nil {
		return fmt.Errorf("generate event id: %w", err)
	}
	if err := tx.Outbox.Add(ctx, port.OutboxEvent{ID: id, Type: typ, AggregateID: ticketID, Payload: payload, CreatedAt: now}); err != nil {
		return fmt.Errorf("add outbox event: %w", err)
	}
	return nil
}

// decidedDetails are the details of the audit record ticket.decided (01 section 5.6).
func decidedDetails(d policy.Decision) map[string]string {
	out := map[string]string{
		"outcome": string(d.Outcome), "reasons": strings.Join(reasonStrings(d.Reasons), ","),
		"policy_version": d.PolicyVersion, "routing_versions": strings.Join(d.RoutingVersions, ","),
		"action": string(d.Action),
	}
	if d.Priority != nil {
		out["priority"] = string(*d.Priority)
	}
	if d.ThresholdRoute != nil {
		out["threshold_route"] = string(*d.ThresholdRoute)
	}
	if d.TemplateID != nil {
		out["template_id"] = string(*d.TemplateID)
	}
	return out
}

// classifiedPayload is the data of ticket.classified (04 section 6): the effective labels and the
// meta of the result they come from. It never holds ticket text.
func classifiedPayload(l policy.Labels) map[string]any {
	m := l.Meta
	return map[string]any{
		"category": string(l.Category), "importance": string(l.Importance), "urgency": string(l.Urgency),
		"is_claim": l.IsClaim, "action": string(l.Action), "template_id": templateOf(l.TemplateID),
		"primary_language": string(l.PrimaryLanguage),
		"tier":             string(m.Tier), "provider": m.Provider, "model_id": m.ModelID, "route_id": string(m.RouteID),
		"routing_version": m.RoutingVersion, "fallback_depth": m.FallbackDepth,
		"prompt_version": m.PromptVersion, "schema_version": m.SchemaVersion,
	}
}

func templateOf(id *classification.TemplateID) any {
	if id == nil {
		return nil
	}
	return string(*id)
}

func labelString(l *policy.Labels, get func(policy.Labels) string) string {
	if l == nil {
		return ""
	}
	return get(*l)
}

func reasonStrings(reasons []policy.ReasonCode) []string {
	out := make([]string, len(reasons))
	for i, r := range reasons {
		out[i] = string(r)
	}
	return out
}

func nonNilStrings(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

// failureFor maps a terminal job code (03 section 5.4) to the failure code of the missing results.
func failureFor(code string) policy.FailureCode {
	switch code {
	case CodeLLMUnavailable:
		return policy.FailureLLMUnavailable
	case CodeProcessingTimeout:
		return policy.FailureProcessingTimeout
	default:
		return policy.FailureProcessingFailed
	}
}

// textFacts recomputes the facts of the prepared text for a finalization that did not run the step
// (the terminal finalization). Masking and the detector are deterministic and have no side effects.
func (h *Handler) textFacts(t ticket.Ticket) triage.TextFacts {
	p := prepare.Prepare(h.d.Triage.Masker, h.d.Triage.Injection,
		prepare.Input{Subject: t.Subject, Text: t.Text}, h.d.Triage.Config.MaxTextRunes)
	return triage.TextFacts{Truncated: p.TextTruncated, InjectionHeuristic: len(p.InjectionGroups) > 0}
}

// terminalInTx is the terminal finalization of 03 section 5.4 inside the caller's transaction
// (lease fenced, ticket locked, no cancel request): S6 and S7 on the results that are saved, no
// LLM call. A missing classification becomes the failure code of the reason of the termination; a
// saved fast result whose escalation was due and is missing counts as a failed escalation. The job
// ends dead with the code and the audit record job.dead.
func (h *Handler) terminalInTx(ctx context.Context, tx port.Tx, job port.LeasedJob, t ticket.Ticket, code string, out *jobOutcome) error {
	stored, err := tx.Classifications.ListForTicket(ctx, t.ID, prompts.ClassifyVersion, prompts.ClassificationSchemaName)
	if err != nil {
		return fmt.Errorf("list classifications: %w", err)
	}
	plan, err := h.storedPlan(ctx, tx, t, code)
	if err != nil {
		return err
	}
	atts := factsOf(plan)
	f := finalFacts{attachments: atts, plan: plan, text: h.textFacts(t), end: jobEnd{dead: code}}
	if s := tierOf(stored, resultmeta.TierFast); s == nil {
		failure := failureFor(code)
		f.failure = &failure
	} else {
		f.fast = &s.Classification
		if st := tierOf(stored, resultmeta.TierStrong); st != nil {
			f.strong = &st.Classification
		} else {
			due := triage.PolicyEscalation(h.d.Policy, knownInput(t, atts))
			f.escalationFailed = due(s.Classification, f.text, h.d.Triage.Routing.StageConfigured(routing.StageTicketEscalate))
		}
	}
	return h.finalizeInTx(ctx, tx, job, t, f, out)
}

// terminalDecision enforces 03 section 5.4: the decision of a terminal finalization is always
// needs_human, and the code of the terminal case is among its reasons. A decision the policy made
// as auto_handle or needs_approval from complete results is raised to needs_human with the code
// added; the priority is recomputed from the final reasons (02 section 7).
func terminalDecision(d policy.Decision, code string) policy.Decision {
	reason := policy.ReasonCode(failureFor(code))
	if d.Outcome == policy.OutcomeNeedsHuman && slices.Contains(d.Reasons, reason) {
		return d
	}
	d.Outcome = policy.OutcomeNeedsHuman
	d.Reasons = append(slices.Clone(d.Reasons), reason)
	slices.Sort(d.Reasons)
	d.Reasons = slices.Compact(d.Reasons)
	d.Priority = policy.PriorityFor(d.Outcome, nil, d.Reasons)
	return d
}

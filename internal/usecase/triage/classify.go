package triage

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/google/uuid"

	"github.com/Gwakko/ticket-triage/internal/domain/classification"
	"github.com/Gwakko/ticket-triage/internal/domain/policy"
	"github.com/Gwakko/ticket-triage/internal/domain/resultmeta"
	"github.com/Gwakko/ticket-triage/internal/prompts"
	"github.com/Gwakko/ticket-triage/internal/usecase/port"
	"github.com/Gwakko/ticket-triage/internal/usecase/routing"
	"github.com/Gwakko/ticket-triage/internal/usecase/triage/prepare"
	"github.com/Gwakko/ticket-triage/internal/usecase/triage/validate"
)

// ImageSummary is the attachment block of the classification message (01 section 4).
type ImageSummary = prepare.ImageSummary

// Config holds the settings of the classification step.
type Config struct {
	// MaxTextRunes is TT_LLM_MAX_TEXT_RUNES; 0 means the default of 12 000.
	MaxTextRunes int
	// EscalationEnabled is escalation.enabled of the policy (02 section 6): it lets the primary
	// route of ticket_escalate serve as the next candidate after two invalid answers (03 section 6.4).
	EscalationEnabled bool
}

// TextFacts are the facts about the ticket text that the step computes while preparing it (03
// section 4.3) and the policy needs to know whether the fast result can still change the outcome.
type TextFacts struct {
	// Truncated: the text was cut before it was sent.
	Truncated bool
	// InjectionHeuristic: the local detector matched the original text.
	InjectionHeuristic bool
}

// EscalationDecider decides whether the classification of the fast tier must be repeated by the
// strong tier (02 section 4.1). stageConfigured tells whether ticket_escalate is set in the routing.
// PolicyEscalation builds the decider of the product from policy.ShouldEscalateClassification.
type EscalationDecider func(fast classification.Classification, facts TextFacts, stageConfigured bool) bool

// NeverEscalate is the decider of a step that must not escalate (the default of NewClassifier).
func NeverEscalate(classification.Classification, TextFacts, bool) bool { return false }

// PolicyEscalation returns the decider of 02 section 4.1. known carries what the caller already
// knows about the ticket (text emptiness, repeat submission, attachment facts); the step adds the
// facts of the text it prepared. The fast-only decision is evaluated with the same policy as the
// final one, so that a result whose outcome is known in advance does not cost a call of the
// strong model.
func PolicyEscalation(cfg policy.Config, known policy.Input) EscalationDecider {
	return func(fast classification.Classification, facts TextFacts, stageConfigured bool) bool {
		in := known
		in.Fast, in.Strong, in.ClassifyFailure, in.EscalationFailed = &fast, nil, nil, false
		in.TextTruncated = in.TextTruncated || facts.Truncated
		in.InjectionHeuristic = in.InjectionHeuristic || facts.InjectionHeuristic
		return policy.ShouldEscalateClassification(policy.Evaluate(in, cfg), fast, cfg, stageConfigured)
	}
}

// Deps are the collaborators of the classification step.
type Deps struct {
	Registry  port.AnalyzerRegistry
	Routing   routing.Config
	Masker    port.Masker
	Injection port.InjectionDetector
	Clock     port.Clock
	// Audit receives llm.fallback_used. The caller binds it to its own short transaction.
	Audit  port.AuditRepo
	Logger *slog.Logger
	Config Config
	// ShouldEscalate defaults to NeverEscalate; the product passes PolicyEscalation.
	ShouldEscalate EscalationDecider
	// Telemetry receives the spans and metrics of the step; nil means none.
	Telemetry port.Telemetry
}

// Classifier runs the classification step (03 sections 4.3, 4.4, 6.4, 6.5, 6.10).
type Classifier struct {
	d Deps
}

// NewClassifier validates the dependencies and builds the step.
func NewClassifier(d Deps) (*Classifier, error) {
	switch {
	case d.Registry == nil:
		return nil, errors.New("triage: registry is required")
	case d.Masker == nil:
		return nil, errors.New("triage: masker is required")
	case d.Injection == nil:
		return nil, errors.New("triage: injection detector is required")
	case d.Clock == nil:
		return nil, errors.New("triage: clock is required")
	case !d.Routing.StageConfigured(routing.StageTicketClassify):
		return nil, errors.New("triage: stage ticket_classify is not configured")
	}
	if d.Logger == nil {
		d.Logger = slog.New(slog.DiscardHandler)
	}
	if d.ShouldEscalate == nil {
		d.ShouldEscalate = NeverEscalate
	}
	d.Telemetry = port.OrNop(d.Telemetry)
	return &Classifier{d: d}, nil
}

// ClassifyInput is one ticket to classify.
type ClassifyInput struct {
	TicketID uuid.UUID
	// Channel is the ticket channel ("email", "chat", ...).
	Channel string
	// Subject and Text are the original ticket texts; they are masked here.
	Subject string
	Text    string
	// AttachmentCount is the number of attachments of the ticket (the attribute of the meta tag).
	AttachmentCount int
	// Images are the summaries of the attachments that are passed to the model, by position.
	Images []ImageSummary
	// Budget is the token budget of the ticket; nil means unlimited.
	Budget port.BudgetMeter
	// StoredFast and StoredStrong are classifications already saved for the current prompt and
	// schema versions: no call is made for a tier that has one, whatever route produced it (03
	// section 4.4, 6.12).
	StoredFast   *classification.Classification
	StoredStrong *classification.Classification
	// OnCall, when set, receives every llm_calls row as soon as the attempt is final. An error
	// stops the step.
	OnCall func(ctx context.Context, rec CallRecord) error
}

// unlimited is the meter used when the caller gives none.
type unlimited struct{}

func (unlimited) Allow(int) bool { return true }
func (unlimited) Spend(int)      {}
func (unlimited) Used() int      { return 0 }

// Classify prepares the text, builds the message and runs the fast classification and, when the
// decider asks for it, the escalation. The result is filled also when an error is returned (the
// rows made so far are in Calls). Errors: *RetryError, ErrCancelled, recorder and audit failures.
func (c *Classifier) Classify(ctx context.Context, in ClassifyInput) (ClassifyResult, error) {
	ctx, sp := c.d.Telemetry.Start(ctx, "classify", port.IntAttr("attachments", in.AttachmentCount))
	defer sp.End()
	prep := prepare.Prepare(c.d.Masker, c.d.Injection,
		prepare.Input{Subject: in.Subject, Text: in.Text, Images: in.Images}, c.d.Config.MaxTextRunes)
	res := ClassifyResult{TextTruncated: prep.TextTruncated, InjectionGroups: prep.InjectionGroups}

	cctx := validate.ClassificationContext{MaskedText: prep.Subject + "\n" + prep.Text}
	for _, im := range prep.Images {
		if im.Kind == prepare.KindDescribed {
			cctx.Images = append(cctx.Images, validate.ImageSummaryText{VisibleText: im.VisibleText})
		}
	}
	msg := prepare.Message(in.Channel, in.AttachmentCount, prep)

	budget := in.Budget
	if budget == nil {
		budget = unlimited{}
	}
	r := &runner{e: engine{Routing: c.d.Routing, Clock: c.d.Clock, Audit: c.d.Audit, EscalationEnabled: c.d.Config.EscalationEnabled, Tel: c.d.Telemetry}, budget: budget, onCall: in.OnCall, calls: &res.Calls, log: c.d.Logger.With(
		slog.String("ticket_id", in.TicketID.String()))}

	spec := func(tier resultmeta.Tier, stage, escalate routing.Stage) stepSpec[classification.Classification] {
		return stepSpec[classification.Classification]{
			ticketID: in.TicketID, step: StepClassify, tier: tier, stage: stage, escalate: escalate,
			prompt: prompts.Classify(), userText: msg,
			invoke: func(ctx context.Context, route routing.Route, req port.TextRequest) (port.ModelResponse, error) {
				a, err := c.d.Registry.Text(route.ID)
				if err != nil {
					return port.ModelResponse{}, err
				}
				return a.AnalyzeText(ctx, req)
			},
			validate: func(resp port.ModelResponse, meta resultmeta.ResultMeta) (classification.Classification, validate.Report, *validate.Failure) {
				return validate.Classification(resp, cctx, meta)
			},
		}
	}

	if in.StoredFast != nil {
		res.Fast = in.StoredFast
	} else {
		out, err := runSequence(ctx, r, spec(resultmeta.TierFast, routing.StageTicketClassify, routing.StageTicketEscalate))
		if err != nil {
			return res, err
		}
		if !out.ok {
			res.Failure = out.failure
			return res, nil
		}
		res.Fast = &out.value
	}

	if in.StoredStrong != nil {
		res.Strong = in.StoredStrong
		return res, nil
	}
	stageConfigured := c.d.Routing.StageConfigured(routing.StageTicketEscalate)
	facts := TextFacts{Truncated: prep.TextTruncated, InjectionHeuristic: res.InjectionHeuristic()}
	if !stageConfigured || !c.d.ShouldEscalate(*res.Fast, facts, stageConfigured) {
		return res, nil
	}

	if err := r.escalated(ctx, in.TicketID, StepClassify, triggerLowConf); err != nil {
		return res, err
	}
	out, err := runSequence(ctx, r, spec(resultmeta.TierStrong, routing.StageTicketEscalate, ""))
	var retry *RetryError
	switch {
	case errors.As(err, &retry):
		// 02 section 4.1: an unavailable strong tier is an escalation failure, not a job retry; the
		// valid fast result is kept.
		res.EscalationFailed = true
		return res, nil
	case err != nil:
		return res, fmt.Errorf("escalation: %w", err)
	case !out.ok:
		res.EscalationFailed = true
		return res, nil
	}
	res.Strong = &out.value
	return res, nil
}

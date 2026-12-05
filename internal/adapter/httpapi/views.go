package httpapi

import (
	"slices"

	"github.com/Gwakko/ticket-triage/internal/adapter/httpapi/gen"
	"github.com/Gwakko/ticket-triage/internal/domain/policy"
	"github.com/Gwakko/ticket-triage/internal/domain/resultmeta"
	"github.com/Gwakko/ticket-triage/internal/domain/review"
	"github.com/Gwakko/ticket-triage/internal/usecase/ticketview"
)

// The functions of this file copy use case results into the generated response types.

func classificationDTO(c ticketview.Classification) gen.Classification {
	return gen.Classification{
		Tier: gen.ClassificationTier(c.Meta.Tier), Provider: c.Meta.Provider, ModelId: c.Meta.ModelID,
		RouteId: string(c.Meta.RouteID), RoutingVersion: c.Meta.RoutingVersion, FallbackDepth: c.Meta.FallbackDepth,
		PromptVersion: c.Meta.PromptVersion, SchemaVersion: c.Meta.SchemaVersion,
		Category: gen.Category(c.Category), Importance: gen.Importance(c.Importance), Urgency: gen.Urgency(c.Urgency),
		IsClaim: c.IsClaim, Sentiment: gen.Sentiment(c.Sentiment), PrimaryLanguage: string(c.PrimaryLanguage),
		Product: c.Product, OrderRefs: c.OrderRefs,
		Confidence: gen.Confidence{Category: c.Confidence.Category, Importance: c.Confidence.Importance, Action: c.Confidence.Action},
		Reason:     c.Reason,
	}
}

func classificationPtr(c *ticketview.Classification) *gen.Classification {
	if c == nil {
		return nil
	}
	out := classificationDTO(*c)
	return &out
}

func decisionDTO(d *policy.Decision) *gen.Decision {
	if d == nil {
		return nil
	}
	out := &gen.Decision{
		Outcome: gen.DecisionOutcome(d.Outcome), Reasons: make([]string, len(d.Reasons)), Action: string(d.Action),
		PolicyVersion: d.PolicyVersion,
	}
	for i, r := range d.Reasons {
		out.Reasons[i] = string(r)
	}
	if d.Priority != nil {
		p := gen.DecisionPriority(*d.Priority)
		out.Priority = &p
	}
	if d.TemplateID != nil {
		t := string(*d.TemplateID)
		out.TemplateId = &t
	}
	if d.ThresholdRoute != nil {
		t := string(*d.ThresholdRoute)
		out.ThresholdRoute = &t
	}
	versions := slices.Clone(d.RoutingVersions)
	if versions == nil {
		versions = []string{}
	}
	out.RoutingVersions = &versions
	return out
}

func metaFields(m resultmeta.ResultMeta) (provider, model, route, routingVersion, prompt string, depth int) {
	return m.Provider, m.ModelID, string(m.RouteID), m.RoutingVersion, m.PromptVersion, m.FallbackDepth
}

func analysisDTO(a *ticketview.Analysis) *gen.ImageAnalysis {
	if a == nil {
		return nil
	}
	provider, model, route, rv, prompt, depth := metaFields(a.Meta)
	out := &gen.ImageAnalysis{
		ContentType: gen.ImageContentType(a.ContentType), Description: a.Description, VisibleText: a.VisibleText,
		AdultContent: gen.AdultVerdict(a.AdultContent), AdultConfidence: a.AdultConfidence,
		MinorIndicator: gen.MinorIndicator(a.MinorIndicator), SensitiveFlags: make([]gen.SensitiveFlag, len(a.SensitiveFlags)),
		Provider: provider, ModelId: model, RouteId: route, RoutingVersion: rv, PromptVersion: prompt, FallbackDepth: depth,
	}
	for i, f := range a.SensitiveFlags {
		out.SensitiveFlags[i] = gen.SensitiveFlag(f)
	}
	if a.AdultCheck != nil {
		provider, model, route, rv, prompt, depth := metaFields(a.AdultCheck.Meta)
		out.AdultCheck = &gen.AdultCheck{
			AdultContent: gen.AdultVerdict(a.AdultCheck.AdultContent), AdultConfidence: a.AdultCheck.AdultConfidence,
			MinorIndicator: gen.MinorIndicator(a.AdultCheck.MinorIndicator),
			Provider:       provider, ModelId: model, RouteId: route, RoutingVersion: rv, PromptVersion: prompt, FallbackDepth: depth,
		}
	}
	return out
}

func attachmentsDTO(in []ticketview.Attachment) []gen.Attachment {
	out := make([]gen.Attachment, len(in))
	for i, a := range in {
		out[i] = gen.Attachment{AttachmentId: a.ID, Ordinal: a.Ordinal, State: gen.AttachmentState(a.State), Filename: a.Filename}
		if a.FinalVerdict != nil {
			v := gen.AttachmentFinalVerdict(*a.FinalVerdict)
			out[i].FinalVerdict = &v
		}
		out[i].Analysis = analysisDTO(a.Analysis)
	}
	return out
}

func reviewRefDTO(r *ticketview.Ref) *gen.ReviewRef {
	if r == nil {
		return nil
	}
	return &gen.ReviewRef{ReviewId: r.ID, Status: gen.ReviewStatus(r.Status)}
}

func labelsDTO(l review.Labels) gen.Labels {
	out := gen.Labels{
		Category: gen.Category(l.Category), Importance: gen.Importance(l.Importance), Urgency: gen.Urgency(l.Urgency),
		IsClaim: l.IsClaim, Action: gen.Action(l.Action),
	}
	if l.TemplateID != nil {
		t := gen.LabelsTemplateId(*l.TemplateID)
		out.TemplateId = &t
	}
	return out
}

func labelsPtr(l *review.Labels) *gen.Labels {
	if l == nil {
		return nil
	}
	out := labelsDTO(*l)
	return &out
}

func reviewDetailDTO(r ticketview.Review) gen.ReviewDetail {
	item := r.Item
	out := gen.ReviewDetail{
		ReviewId: item.ID, TicketId: item.TicketID, Kind: gen.ReviewKind(item.Kind), Priority: gen.Priority(item.Priority),
		Reasons: r.Reasons, Status: gen.ReviewStatus(item.Status), Version: item.Version, CreatedAt: item.CreatedAt,
		Final: labelsPtr(item.Final), ResolvedBy: item.ResolvedBy, ResolvedAt: item.ResolvedAt, Note: item.Note,
		Ticket: gen.ReviewTicket{
			Subject: r.Ticket.Subject, Text: r.Ticket.Text, Channel: gen.Channel(r.Ticket.Channel),
			CustomerId: string(r.Ticket.CustomerID), CreatedAt: r.Ticket.CreatedAt, DuplicateOf: r.Ticket.DuplicateOf,
		},
		Classifications: make([]gen.Classification, len(r.Classifications)),
		Attachments:     attachmentsDTO(r.Attachments),
		Decision:        decisionDTO(r.Decision),
	}
	if !item.Proposed.IsZero() {
		out.Proposed = labelsPtr(&item.Proposed)
	}
	if item.Resolution != nil {
		res := gen.ReviewDetailResolution(*item.Resolution)
		out.Resolution = &res
	}
	for i, c := range r.Classifications {
		out.Classifications[i] = classificationDTO(c)
	}
	if item.Status == review.StatusResolved {
		verdicts := make([]gen.AttachmentVerdict, 0, len(item.AttachmentVerdicts))
		for id, v := range item.AttachmentVerdicts {
			verdicts = append(verdicts, gen.AttachmentVerdict{AttachmentId: id, Verdict: gen.AttachmentVerdictVerdict(v)})
		}
		slices.SortFunc(verdicts, func(a, b gen.AttachmentVerdict) int { return slices.Compare(a.AttachmentId[:], b.AttachmentId[:]) })
		out.AttachmentVerdicts = &verdicts
	}
	return out
}

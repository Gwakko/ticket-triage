// Package ticketview builds the read models of a ticket and of a review item that several use
// cases return: the decision, the classification, the attachments with their image analyses and
// the review reference, shaped for the role of the caller (docs/spec/04_api.md sections 2.2, 2.5 and
// 5). It works inside a transaction the caller owns and writes nothing.
package ticketview

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/Gwakko/ticket-triage/internal/domain/attachment"
	"github.com/Gwakko/ticket-triage/internal/domain/classification"
	"github.com/Gwakko/ticket-triage/internal/domain/imageanalysis"
	"github.com/Gwakko/ticket-triage/internal/domain/policy"
	"github.com/Gwakko/ticket-triage/internal/domain/resultmeta"
	"github.com/Gwakko/ticket-triage/internal/domain/review"
	"github.com/Gwakko/ticket-triage/internal/domain/ticket"
	"github.com/Gwakko/ticket-triage/internal/usecase/port"
)

// Classification is a classification as an API shows it (04 section 2.2). Reason is set for the
// reviewer role only.
type Classification struct {
	Meta            resultmeta.ResultMeta
	Category        classification.Category
	Importance      classification.Importance
	Urgency         classification.Urgency
	IsClaim         bool
	Sentiment       classification.Sentiment
	PrimaryLanguage classification.LanguageCode
	Product         *string
	OrderRefs       []string
	Confidence      classification.Confidence
	Reason          *string
}

// AdultCheck is the result of the image_adult_check stage inside an analysis.
type AdultCheck struct {
	AdultContent    imageanalysis.AdultVerdict
	AdultConfidence float64
	MinorIndicator  imageanalysis.MinorIndicator
	Meta            resultmeta.ResultMeta
}

// Analysis is the image analysis shown to the reviewer role; VisibleText is the masked text.
type Analysis struct {
	ContentType     imageanalysis.ContentType
	Description     string
	VisibleText     string
	AdultContent    imageanalysis.AdultVerdict
	AdultConfidence float64
	MinorIndicator  imageanalysis.MinorIndicator
	SensitiveFlags  []imageanalysis.SensitiveFlag
	Meta            resultmeta.ResultMeta
	AdultCheck      *AdultCheck
}

// Attachment is one attachment as shown to the caller. Filename, FinalVerdict and Analysis are
// filled for the reviewer role only.
type Attachment struct {
	ID           uuid.UUID
	Ordinal      int
	State        attachment.State
	Filename     *string
	FinalVerdict *attachment.Verdict
	Analysis     *Analysis
}

// Ref points at the review item of a ticket.
type Ref struct {
	ID     uuid.UUID
	Status review.Status
}

// Result is what is known about the outcome of a ticket. Decision, Classification and Review are
// nil until they exist.
type Result struct {
	Decision *policy.Decision
	// Classification is the effective classification (02 section 1.1).
	Classification *Classification
	Attachments    []Attachment
	Review         *Ref
}

// Build reads the result of the ticket for a role.
func Build(ctx context.Context, tx port.Tx, t ticket.Ticket, reviewer bool) (Result, error) {
	var out Result
	d, err := tx.Decisions.GetByTicket(ctx, t.ID)
	switch {
	case err == nil:
		out.Decision = &d
	case !errors.Is(err, port.ErrNotFound):
		return Result{}, fmt.Errorf("load decision: %w", err)
	}
	stored, err := tx.Classifications.ListAll(ctx, t.ID)
	if err != nil {
		return Result{}, fmt.Errorf("load classifications: %w", err)
	}
	out.Classification = effective(stored, reviewer)
	out.Attachments, err = attachments(ctx, tx, t.ID, reviewer)
	if err != nil {
		return Result{}, err
	}
	r, err := tx.Reviews.GetByTicket(ctx, t.ID)
	switch {
	case err == nil:
		out.Review = &Ref{ID: r.ID, Status: r.Status}
	case !errors.Is(err, port.ErrNotFound):
		return Result{}, fmt.Errorf("load review: %w", err)
	}
	return out, nil
}

// effective merges the stored tiers by the rules of 02 section 1.1 for what an API shows: the
// labels, the confidence and the meta come from the strong result when there is one; importance and
// urgency are the maximum of both tiers and is_claim is their OR.
func effective(stored []port.StoredClassification, reviewer bool) *Classification {
	var fast, strong *classification.Classification
	for i := range stored {
		c := stored[i].Classification
		switch c.Meta.Tier {
		case resultmeta.TierFast:
			fast = &c
		case resultmeta.TierStrong:
			strong = &c
		}
	}
	if fast == nil && strong == nil {
		return nil
	}
	if fast == nil { // a strong result without a fast one cannot happen; show it as it is
		return present(*strong, reviewer)
	}
	labels := policy.EffectiveLabels(fast, strong)
	base := fast
	if strong != nil {
		base = strong
	}
	merged := *base
	merged.Importance, merged.Urgency, merged.IsClaim = labels.Importance, labels.Urgency, labels.IsClaim
	return present(merged, reviewer)
}

// present shows a classification; the reason of the model is for the reviewer only.
func present(c classification.Classification, reviewer bool) *Classification {
	out := &Classification{
		Meta: c.Meta, Category: c.Category, Importance: c.Importance, Urgency: c.Urgency, IsClaim: c.IsClaim,
		Sentiment: c.Sentiment, PrimaryLanguage: c.PrimaryLanguage, Product: c.Product, OrderRefs: c.OrderRefs,
		Confidence: c.Confidence,
	}
	if out.OrderRefs == nil {
		out.OrderRefs = []string{}
	}
	if reviewer {
		reason := c.Reason
		out.Reason = &reason
	}
	return out
}

// Tiers returns every stored tier of the ticket, fast before strong, each as an API shows it to
// the reviewer role (04 section 2.5, classifications).
func Tiers(ctx context.Context, tx port.Tx, ticketID uuid.UUID) ([]Classification, error) {
	stored, err := tx.Classifications.ListAll(ctx, ticketID)
	if err != nil {
		return nil, fmt.Errorf("load classifications: %w", err)
	}
	out := make([]Classification, 0, len(stored))
	for _, s := range stored {
		out = append(out, *present(s.Classification, true))
	}
	return out, nil
}

func attachments(ctx context.Context, tx port.Tx, ticketID uuid.UUID, reviewer bool) ([]Attachment, error) {
	views, err := tx.Attachments.ListByTicket(ctx, ticketID)
	if err != nil {
		return nil, fmt.Errorf("load attachments: %w", err)
	}
	var levels map[uuid.UUID][]port.StoredImageLevel
	if reviewer {
		all, err := tx.ImageAnalyses.ListAllLevels(ctx, ticketID)
		if err != nil {
			return nil, fmt.Errorf("load image analyses: %w", err)
		}
		levels = map[uuid.UUID][]port.StoredImageLevel{}
		for _, l := range all {
			levels[l.AttachmentID] = append(levels[l.AttachmentID], l)
		}
	}
	out := make([]Attachment, 0, len(views))
	for _, v := range views {
		a := Attachment{ID: v.ID, Ordinal: v.Ordinal, State: v.State}
		if reviewer {
			name := v.Filename
			a.Filename = &name
			a.FinalVerdict = v.FinalVerdict
			a.Analysis = analysisOf(levels[v.ID])
		}
		out = append(out, a)
	}
	return out, nil
}

// analysisOf shows the analysis of the strongest level that has one, with the adult check nested.
func analysisOf(levels []port.StoredImageLevel) *Analysis {
	var fast, strong *imageanalysis.ImageAnalysis
	var adult *imageanalysis.AdultCheck
	for _, l := range levels {
		switch {
		case l.AdultCheck != nil:
			adult = l.AdultCheck
		case l.Analysis != nil && l.Tier == resultmeta.TierStrong:
			strong = l.Analysis
		case l.Analysis != nil:
			fast = l.Analysis
		}
	}
	base := strong
	if base == nil {
		base = fast
	}
	if base == nil {
		return nil
	}
	out := &Analysis{
		ContentType: base.ContentType, Description: base.Description, VisibleText: base.VisibleText,
		AdultContent: base.AdultContent, AdultConfidence: base.AdultConfidence, MinorIndicator: base.MinorIndicator,
		SensitiveFlags: base.SensitiveFlags, Meta: base.Meta.ResultMeta,
	}
	if out.SensitiveFlags == nil {
		out.SensitiveFlags = []imageanalysis.SensitiveFlag{}
	}
	if adult != nil {
		out.AdultCheck = &AdultCheck{
			AdultContent: adult.AdultContent, AdultConfidence: adult.AdultConfidence,
			MinorIndicator: adult.MinorIndicator, Meta: adult.Meta.ResultMeta,
		}
	}
	return out
}

// TicketInfo is the ticket part of the review detail: the original, unmasked text.
type TicketInfo struct {
	Subject     string
	Text        string
	Channel     ticket.Channel
	CustomerID  ticket.CustomerID
	CreatedAt   time.Time
	DuplicateOf *uuid.UUID
}

// Review is the full review item as the reviewer sees it (04 section 2.5).
type Review struct {
	Item    review.ReviewItem
	Reasons []string
	Ticket  TicketInfo
	// Classifications are all tiers, fast before strong.
	Classifications []Classification
	Attachments     []Attachment
	Decision        *policy.Decision
}

// BuildReview reads the full representation of an item. The ticket row is read without a lock.
func BuildReview(ctx context.Context, tx port.Tx, item review.ReviewItem) (Review, error) {
	t, err := tx.Tickets.Get(ctx, item.TicketID)
	if err != nil {
		return Review{}, fmt.Errorf("load ticket of review %s: %w", item.ID, err)
	}
	res, err := Build(ctx, tx, t, true)
	if err != nil {
		return Review{}, err
	}
	tiers, err := Tiers(ctx, tx, t.ID)
	if err != nil {
		return Review{}, err
	}
	out := Review{
		Item: item,
		Ticket: TicketInfo{
			Subject: t.Subject, Text: t.Text, Channel: t.Channel, CustomerID: t.CustomerID,
			CreatedAt: t.CreatedAt, DuplicateOf: t.DuplicateOf,
		},
		Classifications: tiers, Attachments: res.Attachments, Decision: res.Decision, Reasons: []string{},
	}
	if res.Decision != nil {
		for _, c := range res.Decision.Reasons {
			out.Reasons = append(out.Reasons, string(c))
		}
	}
	return out, nil
}

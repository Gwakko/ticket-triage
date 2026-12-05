// Package images holds the pure parts of the image analysis step (03 section 4.1): the verdict and
// the state of an attachment from the results of its levels, the attachment block of the
// classification message (01 section 4), masking of the visible text and relabelling of a cached
// result. Nothing here performs input or output.
package images

import (
	"fmt"
	"unicode/utf8"

	"github.com/Gwakko/ticket-triage/internal/domain/attachment"
	"github.com/Gwakko/ticket-triage/internal/domain/imageanalysis"
	"github.com/Gwakko/ticket-triage/internal/domain/policy"
	"github.com/Gwakko/ticket-triage/internal/domain/resultmeta"
	"github.com/Gwakko/ticket-triage/internal/usecase/port"
	"github.com/Gwakko/ticket-triage/internal/usecase/triage/prepare"
)

// Assessment is the outcome of the image step for one attachment.
type Assessment struct {
	// Verdict is the final verdict with the facts of every level (02 section 5.1); the zero value
	// for an attachment that was not analyzed (rejected, skipped).
	Verdict policy.ImageVerdict
	// Facts are the policy facts of the attachment; Facts.State is State.
	Facts policy.AttachmentFacts
	// State is the state the attachment gets (02 sections 5.2 and 5.3): clear, restricted or
	// quarantined for an analyzed one; rejected and skipped are returned as they came.
	State attachment.State
}

// Assess combines the levels of an attachment into its verdict and state. state is the state the
// attachment has before the analysis: rejected and skipped attachments are final and not analyzed.
// animated is the Animated flag of the attachment (02 section 5.3, H-11).
func Assess(levels policy.ImageLevels, state attachment.State, animated bool, cfg policy.Config) Assessment {
	if state.Final() {
		return Assessment{State: state, Facts: policy.AttachmentFacts{State: state}}
	}
	verdict := policy.FinalVerdict(levels, cfg)
	facts := verdict.Facts(attachment.StatePending, animated)
	state = policy.AttachmentStateFor(facts)
	facts.State = state
	return Assessment{Verdict: verdict, Facts: facts, State: state}
}

// Summary is the block of one attachment for the classification message (01 section 4, 02 section
// 5.2): a described block for a clear or restricted attachment with a verdict, withheld for a
// quarantined one, unprocessable for a rejected one and for a restricted one with no verdict. A
// skipped attachment is not passed (false). described is the analysis whose description and
// visible text are shown (the visible text is already masked); index is the 1-based position of
// the attachment in the ticket.
func Summary(index int, a Assessment, described *imageanalysis.ImageAnalysis) (prepare.ImageSummary, bool) {
	switch a.State {
	case attachment.StateSkipped:
		return prepare.ImageSummary{}, false
	case attachment.StateRejected:
		return prepare.ImageSummary{Index: index, Kind: prepare.KindUnprocessable}, true
	case attachment.StateQuarantined:
		return prepare.ImageSummary{Index: index, Kind: prepare.KindWithheld}, true
	}
	if a.Facts.FinalVerdict == nil || described == nil {
		return prepare.ImageSummary{Index: index, Kind: prepare.KindUnprocessable}, true
	}
	return prepare.ImageSummary{
		Index: index, Kind: prepare.KindDescribed, ContentType: described.ContentType,
		Adult: *a.Facts.FinalVerdict, Description: described.Description, VisibleText: described.VisibleText,
	}, true
}

// MaskVisibleText masks the visible text of an analysis with the masker of the ticket texts (03
// section 4.1 step 4): only the masked text is stored and shown to the classifier. The masking of
// one image is independent of the others, because the stored result is shared by every ticket with
// the same image. A masked text that grew over the limit is cut at the limit and marked truncated.
func MaskVisibleText(m port.Masker, a imageanalysis.ImageAnalysis) (imageanalysis.ImageAnalysis, error) {
	if a.VisibleText == "" {
		return a, nil
	}
	masked := m.Mask([]string{a.VisibleText})
	if len(masked) != 1 {
		return imageanalysis.ImageAnalysis{}, fmt.Errorf("masker returned %d texts for 1", len(masked))
	}
	f := a.Fields
	f.VisibleText = masked[0]
	if utf8.RuneCountInString(f.VisibleText) > imageanalysis.MaxVisibleTextRunes {
		f.VisibleText = string([]rune(f.VisibleText)[:imageanalysis.MaxVisibleTextRunes])
		f.VisibleTextTruncated = true
	}
	out, err := imageanalysis.New(f, a.Meta)
	if err != nil {
		return imageanalysis.ImageAnalysis{}, fmt.Errorf("masked analysis: %w", err)
	}
	return out, nil
}

// RelabelAnalysis gives a cached analysis the identity of the route of the current plan that hit
// the cache (01 section 5.2, attachment_analyses.route_id): tier, route, provider, routing version
// and fallback depth come from to; the model, the prompt, the schema, the sanitizer version and the
// fingerprint stay those of the stored result.
func RelabelAnalysis(a imageanalysis.ImageAnalysis, to resultmeta.ResultMeta) (imageanalysis.ImageAnalysis, error) {
	out, err := imageanalysis.New(a.Fields, relabel(a.Meta, to))
	if err != nil {
		return imageanalysis.ImageAnalysis{}, fmt.Errorf("relabel cached analysis: %w", err)
	}
	return out, nil
}

// RelabelAdultCheck is RelabelAnalysis for a cached adult check.
func RelabelAdultCheck(a imageanalysis.AdultCheck, to resultmeta.ResultMeta) (imageanalysis.AdultCheck, error) {
	out, err := imageanalysis.NewAdultCheck(a.AdultCheckFields, relabel(a.Meta, to))
	if err != nil {
		return imageanalysis.AdultCheck{}, fmt.Errorf("relabel cached adult check: %w", err)
	}
	return out, nil
}

func relabel(m imageanalysis.Meta, to resultmeta.ResultMeta) imageanalysis.Meta {
	m.Tier, m.RouteID, m.Provider = to.Tier, to.RouteID, to.Provider
	m.RoutingVersion, m.FallbackDepth = to.RoutingVersion, to.FallbackDepth
	return m
}

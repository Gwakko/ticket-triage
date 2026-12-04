package validate

import (
	"slices"
	"strings"

	"github.com/Gwakko/ticket-triage/internal/domain/classification"
	"github.com/Gwakko/ticket-triage/internal/domain/resultmeta"
	"github.com/Gwakko/ticket-triage/internal/prompts"
	"github.com/Gwakko/ticket-triage/internal/usecase/port"
)

// ClassificationContext is what the classification call was given; L3 checks the answer against it.
type ClassificationContext struct {
	// MaskedText is the masked ticket text (subject and body) sent to the model.
	MaskedText string
	// Images holds one entry per image summary block sent (a block with content_type). Withheld,
	// unprocessable and skipped attachments are not listed. No entries means "no image summaries".
	Images []ImageSummaryText
}

// ImageSummaryText is the part of an image summary that order references may be found in.
type ImageSummaryText struct {
	// VisibleText is the masked visible text of the summary.
	VisibleText string
}

// Classification applies 01 section 7 (L0-L3) to a classification response and builds the
// value object. meta is the result meta the caller composed for the attempt.
func Classification(
	resp port.ModelResponse, in ClassificationContext, meta resultmeta.ResultMeta,
) (classification.Classification, Report, *Failure) {
	var report Report
	obj, fail := decode(resp, prompts.Classify())
	if fail != nil {
		return classification.Classification{}, report, fail
	}
	f, fail := classificationFields(obj)
	if fail != nil {
		return classification.Classification{}, report, fail
	}
	sanitizeClassification(&f, in, &report)
	c, err := classification.New(f, meta)
	if err != nil {
		return classification.Classification{}, report, outOfRange("")
	}
	return c, report, nil
}

// classificationFields runs L2 over a schema-valid object.
func classificationFields(obj map[string]any) (classification.Fields, *Failure) {
	conf, _ := obj["confidence"].(map[string]any)
	f := classification.Fields{
		PrimaryLanguage:          classification.LanguageCode(str(obj, "primary_language")),
		MixedLanguage:            boolean(obj, "mixed_language"),
		Category:                 classification.Category(str(obj, "category")),
		Sentiment:                classification.Sentiment(str(obj, "sentiment")),
		Importance:               classification.Importance(str(obj, "importance")),
		Urgency:                  classification.Urgency(str(obj, "urgency")),
		IsClaim:                  boolean(obj, "is_claim"),
		LegalThreat:              boolean(obj, "legal_threat"),
		SafetyRisk:               boolean(obj, "safety_risk"),
		Sarcasm:                  boolean(obj, "sarcasm"),
		PromptInjectionSuspected: boolean(obj, "prompt_injection_suspected"),
		Action:                   classification.Action(str(obj, "suggested_action")),
		ImageTextConsistency:     classification.Consistency(str(obj, "image_text_consistency")),
		Confidence: classification.Confidence{
			Category:   number(conf["category"]),
			Importance: number(conf["importance"]),
			Action:     number(conf["action"]),
		},
	}
	for _, c := range []struct {
		path string
		v    float64
	}{
		{"/confidence/category", f.Confidence.Category},
		{"/confidence/importance", f.Confidence.Importance},
		{"/confidence/action", f.Confidence.Action},
	} {
		if !inUnitRange(c.v) {
			return f, outOfRange(c.path)
		}
	}
	reason, ok := trimReason(str(obj, "reason"))
	if !ok {
		return f, outOfRange("/reason")
	}
	f.Reason = reason

	if s, isStr := obj["product"].(string); isStr {
		p := strings.TrimSpace(s)
		switch {
		case p == "":
		case runes(p) > maxProductRunes:
			return f, outOfRange("/product")
		default:
			f.Product = &p
		}
	}

	refs := dedupe(trimAll(strings1(obj, "order_refs")))
	if len(refs) > maxOrderRefs {
		return f, outOfRange("/order_refs")
	}
	for _, r := range refs {
		if !classification.ValidOrderRef(r) {
			return f, outOfRange("/order_refs")
		}
	}
	f.OrderRefs = refs

	if s, isStr := obj["template_id"].(string); isStr {
		t := classification.TemplateID(s)
		f.TemplateID = &t
	}
	if f.Action == classification.ActionReplyTemplate && f.TemplateID == nil {
		return f, invalid(CodeMissingTemplate, "/template_id")
	}
	return f, nil
}

// sanitizeClassification applies the semantic fixes L3 (01 section 7.3).
func sanitizeClassification(f *classification.Fields, in ClassificationContext, report *Report) {
	haystack := strings.ToLower(in.MaskedText)
	for _, img := range in.Images {
		haystack += "\n" + strings.ToLower(img.VisibleText)
	}
	kept := make([]string, 0, len(f.OrderRefs))
	for _, r := range f.OrderRefs {
		if strings.Contains(haystack, strings.ToLower(r)) {
			kept = append(kept, r)
		}
	}
	if len(kept) != len(f.OrderRefs) {
		f.OrderRefs = kept
		f.SanitizedFields = append(f.SanitizedFields, classification.FieldOrderRefs)
	}
	if f.TemplateID != nil && f.Action != classification.ActionReplyTemplate {
		f.TemplateID = nil
		f.SanitizedFields = append(f.SanitizedFields, classification.FieldTemplateID)
	}
	if len(in.Images) == 0 && f.ImageTextConsistency != classification.ConsistencyNotApplicable {
		f.ImageTextConsistency = classification.ConsistencyNotApplicable
		report.Normalized = append(report.Normalized, "image_text_consistency")
	}
	slices.Sort(f.SanitizedFields)
}

func trimAll(in []string) []string {
	out := make([]string, len(in))
	for i, s := range in {
		out[i] = strings.TrimSpace(s)
	}
	return out
}

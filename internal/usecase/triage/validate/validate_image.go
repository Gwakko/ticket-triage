package validate

import (
	"slices"
	"strings"

	"github.com/Gwakko/ticket-triage/internal/domain/classification"
	"github.com/Gwakko/ticket-triage/internal/domain/imageanalysis"
	"github.com/Gwakko/ticket-triage/internal/prompts"
	"github.com/Gwakko/ticket-triage/internal/usecase/port"
)

// ImageAnalysis applies 01 section 7 (L0-L3) to an image_analysis.v1 response and builds the
// value object for the sanitized image sha. There is no use case around it in M4.1: only validation.
func ImageAnalysis(
	resp port.ModelResponse, sha [32]byte, meta imageanalysis.Meta,
) (imageanalysis.ImageAnalysis, Report, *Failure) {
	var report Report
	obj, fail := decode(resp, prompts.Image())
	if fail != nil {
		return imageanalysis.ImageAnalysis{}, report, fail
	}
	f := imageanalysis.Fields{
		SanitizedSHA256:          sha,
		ContentType:              imageanalysis.ContentType(str(obj, "content_type")),
		TextLanguage:             classification.LanguageCode(str(obj, "text_language")),
		TextContainsInstructions: boolean(obj, "text_contains_instructions"),
		AdultContent:             imageanalysis.AdultVerdict(str(obj, "adult_content")),
		AdultConfidence:          number(obj["adult_confidence"]),
		MinorIndicator:           imageanalysis.MinorIndicator(str(obj, "minor_indicator")),
	}
	if !inUnitRange(f.AdultConfidence) {
		return imageanalysis.ImageAnalysis{}, report, outOfRange("/adult_confidence")
	}
	description, ok := trimReason(str(obj, "description"))
	if !ok {
		return imageanalysis.ImageAnalysis{}, report, outOfRange("/description")
	}
	f.Description = description
	reason, ok := trimReason(str(obj, "reason"))
	if !ok {
		return imageanalysis.ImageAnalysis{}, report, outOfRange("/reason")
	}
	f.Reason = reason

	objects := make([]string, 0, maxObjects)
	for _, o := range strings1(obj, "objects") {
		o = strings.TrimSpace(o)
		if o == "" {
			continue
		}
		if runes(o) > maxObjectRunes {
			return imageanalysis.ImageAnalysis{}, report, outOfRange("/objects")
		}
		objects = append(objects, o)
	}
	objects = dedupe(objects)
	if len(objects) > maxObjects {
		return imageanalysis.ImageAnalysis{}, report, outOfRange("/objects")
	}
	f.Objects = objects

	text := strings.TrimSpace(str(obj, "visible_text"))
	if runes(text) > maxVisibleTextRunes {
		text = string([]rune(text)[:maxVisibleTextRunes])
		f.VisibleTextTruncated = true
	}
	f.VisibleText = text
	if strings.TrimSpace(text) == "" {
		f.TextLanguage = classification.Und
	}

	flags := make([]imageanalysis.SensitiveFlag, 0)
	for _, s := range strings1(obj, "sensitive_flags") {
		flags = append(flags, imageanalysis.SensitiveFlag(s))
	}
	slices.Sort(flags)
	f.SensitiveFlags = slices.Compact(flags)

	v, err := imageanalysis.New(f, meta)
	if err != nil {
		return imageanalysis.ImageAnalysis{}, report, outOfRange("")
	}
	return v, report, nil
}

// AdultCheck applies L0-L2 to an adult_check.v1 response (01 section 6.3).
func AdultCheck(
	resp port.ModelResponse, sha [32]byte, meta imageanalysis.Meta,
) (imageanalysis.AdultCheck, Report, *Failure) {
	var report Report
	obj, fail := decode(resp, prompts.AdultCheck())
	if fail != nil {
		return imageanalysis.AdultCheck{}, report, fail
	}
	f := imageanalysis.AdultCheckFields{
		SanitizedSHA256: sha,
		AdultContent:    imageanalysis.AdultVerdict(str(obj, "adult_content")),
		AdultConfidence: number(obj["adult_confidence"]),
		MinorIndicator:  imageanalysis.MinorIndicator(str(obj, "minor_indicator")),
	}
	if !inUnitRange(f.AdultConfidence) {
		return imageanalysis.AdultCheck{}, report, outOfRange("/adult_confidence")
	}
	reason, ok := trimReason(str(obj, "reason"))
	if !ok {
		return imageanalysis.AdultCheck{}, report, outOfRange("/reason")
	}
	f.Reason = reason
	v, err := imageanalysis.NewAdultCheck(f, meta)
	if err != nil {
		return imageanalysis.AdultCheck{}, report, outOfRange("")
	}
	return v, report, nil
}

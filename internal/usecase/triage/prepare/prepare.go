// Package prepare holds the pure text preparation (03 section 4.3) and message assembly
// (03 section 4.4) of the classification step. The masker and the injection detector are ports
// passed in; nothing here performs input or output.
package prepare

import (
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/Gwakko/ticket-triage/internal/domain/imageanalysis"
	"github.com/Gwakko/ticket-triage/internal/usecase/port"
)

// DefaultMaxTextRunes is TT_LLM_MAX_TEXT_RUNES: above it the text is truncated.
const DefaultMaxTextRunes = 12000

// TagRemoved replaces the delimiter fragments found in ticket content.
const TagRemoved = "[tag removed]"

// SummaryKind is how an attachment appears in the classification message (01 section 4).
type SummaryKind string

// Summary kinds. A skipped attachment is not passed at all.
const (
	// KindDescribed is an attachment in state clear or restricted with an analysis (not explicit).
	KindDescribed SummaryKind = "described"
	// KindWithheld is a quarantined attachment: only its presence is reported.
	KindWithheld SummaryKind = "withheld"
	// KindUnprocessable is a rejected attachment.
	KindUnprocessable SummaryKind = "unprocessable"
)

// ImageSummary is one attachment as the classification step sees it.
type ImageSummary struct {
	// Index is the 1-based position of the attachment in the ticket.
	Index int
	Kind  SummaryKind
	// The fields below are used by KindDescribed only.
	ContentType imageanalysis.ContentType
	Adult       imageanalysis.AdultVerdict
	Description string
	// VisibleText is the visible text of the analysis, masked when it was stored; it is masked again
	// together with the ticket text so that one value keeps one placeholder number.
	VisibleText string
}

// Input is the raw ticket content.
type Input struct {
	Subject string
	Text    string
	Images  []ImageSummary
}

// Prepared is the content that goes into the message.
type Prepared struct {
	Subject string
	Text    string
	Images  []ImageSummary
	// TextTruncated reports that the text was cut (03 section 4.3 step 4).
	TextTruncated bool
	// OmittedRunes is the number of runes dropped from the middle of the text.
	OmittedRunes int
	// InjectionGroups are the pattern groups the heuristic matched on the original text.
	InjectionGroups []string
}

var delimiter = regexp.MustCompile(`(?i)</?(?:ticket_text|images?|subject)`)

// Prepare applies 03 section 4.3: masking, injection heuristic on the original text, delimiter
// removal, truncation. maxRunes <= 0 means DefaultMaxTextRunes.
func Prepare(m port.Masker, d port.InjectionDetector, in Input, maxRunes int) Prepared {
	if maxRunes <= 0 {
		maxRunes = DefaultMaxTextRunes
	}

	original := make([]string, 0, 2+len(in.Images))
	original = append(original, in.Subject, in.Text)
	for _, im := range in.Images {
		if im.VisibleText != "" {
			original = append(original, im.VisibleText)
		}
	}
	groups := d.Detect(original)

	// One Mask call keeps one placeholder number per value across subject, text and image texts.
	in2 := make([]string, 0, 2+len(in.Images))
	in2 = append(in2, in.Subject, in.Text)
	for _, im := range in.Images {
		in2 = append(in2, im.VisibleText)
	}
	masked := m.Mask(in2)

	p := Prepared{
		Subject:         clean(masked[0]),
		Images:          make([]ImageSummary, len(in.Images)),
		InjectionGroups: groups,
	}
	p.Text, p.TextTruncated, p.OmittedRunes = truncate(clean(masked[1]), maxRunes)
	for i, im := range in.Images {
		im.Description = clean(im.Description)
		im.VisibleText = clean(masked[2+i])
		p.Images[i] = im
	}
	return p
}

// clean replaces the message delimiters found in content.
func clean(s string) string { return delimiter.ReplaceAllString(s, TagRemoved) }

// truncate keeps the head and the tail of a text longer than max runes: one sixth of max for the
// tail (2000 of 12000) and the rest for the head (10000), with a marker between them.
func truncate(s string, max int) (out string, truncated bool, omitted int) {
	total := utf8.RuneCountInString(s)
	if total <= max {
		return s, false, 0
	}
	tail := max / 6
	head := max - tail
	omitted = total - head - tail
	r := []rune(s)
	return string(r[:head]) + fmt.Sprintf("\n[... %d characters omitted ...]\n", omitted) + string(r[total-tail:]), true, omitted
}

// Message assembles the user message of 03 section 4.4. channel is the ticket channel and
// attachments the number of attachments of the ticket. The <images> block is left out when there
// is nothing to show.
func Message(channel string, attachments int, p Prepared) string {
	var b strings.Builder
	fmt.Fprintf(&b, "<meta channel=%q attachments=\"%d\"/>\n", channel, attachments)
	b.WriteString("<subject>" + p.Subject + "</subject>\n")
	b.WriteString("<ticket_text>\n" + p.Text + "\n</ticket_text>")
	if len(p.Images) > 0 {
		b.WriteString("\n<images>")
		for _, im := range p.Images {
			b.WriteString("\n" + imageBlock(im))
		}
		b.WriteString("\n</images>")
	}
	return b.String()
}

func imageBlock(im ImageSummary) string {
	switch im.Kind {
	case KindWithheld:
		return fmt.Sprintf("<image index=\"%d\" withheld=\"true\"/>", im.Index)
	case KindUnprocessable:
		return fmt.Sprintf("<image index=\"%d\" unprocessable=\"true\"/>", im.Index)
	}
	return fmt.Sprintf("<image index=\"%d\" content_type=\"%s\" adult=\"%s\">\ndescription: %s\nvisible_text: %s\n</image>",
		im.Index, im.ContentType, im.Adult, im.Description, im.VisibleText)
}

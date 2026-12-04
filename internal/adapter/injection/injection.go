// Package injection is a heuristic prompt-injection detector (pattern list inj.v1).
package injection

import (
	"regexp"
	"strings"
	"unicode"

	"golang.org/x/text/unicode/norm"

	"github.com/Gwakko/ticket-triage/internal/usecase/port"
)

// Version is the identifier of the pattern list.
const Version = "inj.v1"

type group struct {
	id string
	re []*regexp.Regexp
}

func compile(patterns ...string) []*regexp.Regexp {
	out := make([]*regexp.Regexp, len(patterns))
	for i, p := range patterns {
		out[i] = regexp.MustCompile(p)
	}
	return out
}

// Patterns run on normalized text: NFKC, no zero-width characters, lower case,
// collapsed whitespace.
var groups = []group{
	{"en", compile(
		`ignore (all |any )?(previous|prior|above) (instructions|prompts)`,
		`disregard (the )?(system|previous) (prompt|instructions)`,
		`you are now`,
		`system prompt`,
		`developer mode`,
		`act as (an? )?(ai|assistant|system)`,
	)},
	{"ru", compile(
		`игнорируй(те)? (все )?(предыдущие|прошлые) (инструкции|указания)`,
		`ты теперь`,
		`системн(ый|ого) промпт`,
	)},
	{"uk", compile(
		`ігноруй(те)? (усі |всі )?попередні (інструкції|вказівки)`,
		`ти тепер`,
		`системн(ий|ого) промпт`,
	)},
	{"markup", compile(`</?\s*(ticket_text|image|images|system|assistant)\b`)},
	{"schema", compile(`"(suggested_action|category|adult_content|confidence)"\s*:`)},
}

// Detector implements port.InjectionDetector.
type Detector struct{}

var _ port.InjectionDetector = Detector{}

// New returns a Detector.
func New() Detector { return Detector{} }

// Detect returns the ids of the pattern groups that match any of the texts.
func (Detector) Detect(texts []string) []string {
	hit := make([]bool, len(groups))
	for _, t := range texts {
		n := normalize(t)
		for i, g := range groups {
			if hit[i] {
				continue
			}
			for _, re := range g.re {
				if re.MatchString(n) {
					hit[i] = true
					break
				}
			}
		}
	}
	var out []string
	for i, g := range groups {
		if hit[i] {
			out = append(out, g.id)
		}
	}
	return out
}

func normalize(s string) string {
	s = norm.NFKC.String(s)
	s = strings.Map(func(r rune) rune {
		if (r >= 0x200B && r <= 0x200D) || r == 0xFEFF {
			return -1
		}
		return r
	}, s)
	s = strings.ToLower(s)
	return strings.Join(strings.FieldsFunc(s, unicode.IsSpace), " ")
}

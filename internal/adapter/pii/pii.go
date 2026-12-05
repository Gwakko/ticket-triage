// Package pii masks personal data (email, IBAN, card, phone) in ticket texts.
package pii

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/Gwakko/ticket-triage/internal/usecase/port"
)

var (
	emailRe = regexp.MustCompile(`[A-Za-z0-9._%+-]+@[A-Za-z0-9.-]+\.[A-Za-z]{2,}`)
	// Two letters, two digits, then 11-30 letters or digits, optionally written in groups of four.
	ibanRe = regexp.MustCompile(`\b[A-Za-z]{2}\d{2}(?: ?[A-Za-z0-9]){11,30}\b`)
	// A run of digit groups joined by single spaces or hyphens; maskCards looks for cards inside it.
	cardRunRe = regexp.MustCompile(`\b\d+(?:[ -]\d+)*\b`)
	phoneRe   = regexp.MustCompile(`\+?\d[\d\s().-]{7,}\d`)
)

const (
	minPhoneDigits = 9
	maxPhoneDigits = 15
	minCardDigits  = 13
	maxCardDigits  = 19
	minIBANLen     = 15
	maxIBANLen     = 34
)

// Masker is the regular-expression implementation of port.Masker.
type Masker struct{}

var _ port.Masker = Masker{}

// New returns a Masker.
func New() Masker { return Masker{} }

type state struct {
	ids map[string]map[string]int // type -> normalized value -> n
}

func (s *state) placeholder(kind, key string) string {
	m := s.ids[kind]
	if m == nil {
		m = map[string]int{}
		s.ids[kind] = m
	}
	n, ok := m[key]
	if !ok {
		n = len(m) + 1
		m[key] = n
	}
	return fmt.Sprintf("[%s_%d]", kind, n)
}

// Mask applies email, IBAN, card, phone in this fixed order to every text.
func (Masker) Mask(texts []string) []string {
	st := &state{ids: map[string]map[string]int{}}
	out := make([]string, len(texts))
	for i, t := range texts {
		t = emailRe.ReplaceAllStringFunc(t, func(m string) string {
			return st.placeholder("EMAIL", strings.ToLower(m))
		})
		t = ibanRe.ReplaceAllStringFunc(t, func(m string) string { return maskIBAN(st, m) })
		t = cardRunRe.ReplaceAllStringFunc(t, func(m string) string { return maskCards(st, m) })
		t = phoneRe.ReplaceAllStringFunc(t, func(m string) string {
			digits := onlyDigits(m)
			if len(digits) < minPhoneDigits || len(digits) > maxPhoneDigits {
				return m
			}
			return st.placeholder("PHONE", digits)
		})
		out[i] = t
	}
	return out
}

// maskCards masks the card numbers inside a run of digit groups. A card is a window of consecutive
// groups with 13 to 19 digits that passes the Luhn check; among the windows of a run the longest
// one wins (the leftmost on a tie), so "4111 1111 1111 1111 12/29" masks the 16 digits and keeps
// the group after them. The parts of the run left and right of the window are searched again.
func maskCards(st *state, run string) string {
	groups := splitGroups(run)
	if len(groups) == 0 {
		return run
	}
	return maskWindow(st, groups)
}

// group is a maximal run of digits and the separator that follows it ("" for the last group).
type group struct{ digits, sep string }

func splitGroups(run string) []group {
	var out []group
	start := 0
	for i := 0; i < len(run); i++ {
		if run[i] == ' ' || run[i] == '-' {
			out = append(out, group{digits: run[start:i], sep: run[i : i+1]})
			start = i + 1
		}
	}
	return append(out, group{digits: run[start:]})
}

func joinGroups(g []group) string {
	var b strings.Builder
	for _, x := range g {
		b.WriteString(x.digits)
		b.WriteString(x.sep)
	}
	return b.String()
}

// maskWindow finds the best card window in the groups and returns the text with it masked. The
// separator that follows the last group of the slice is kept as it is.
func maskWindow(st *state, groups []group) string {
	bestStart, bestEnd, bestLen := -1, -1, 0
	for s := range groups {
		digits := 0
		for e := s; e < len(groups); e++ {
			digits += len(groups[e].digits)
			if digits > maxCardDigits {
				break
			}
			if digits < minCardDigits || digits <= bestLen {
				continue
			}
			var b strings.Builder
			for _, x := range groups[s : e+1] {
				b.WriteString(x.digits)
			}
			if luhn(b.String()) {
				bestStart, bestEnd, bestLen = s, e, digits
			}
		}
	}
	if bestStart < 0 {
		return joinGroups(groups)
	}
	left := ""
	if bestStart > 0 {
		left = maskWindow(st, groups[:bestStart])
	}
	var card strings.Builder
	for _, x := range groups[bestStart : bestEnd+1] {
		card.WriteString(x.digits)
	}
	last := groups[bestEnd]
	out := left + st.placeholder("CARD", card.String()) + last.sep
	if bestEnd+1 < len(groups) {
		out += maskWindow(st, groups[bestEnd+1:])
	}
	return out
}

// maskIBAN validates the longest prefix of the match, cut at a space, that is a
// valid IBAN; the rest of the match (ordinary words) stays in the text.
func maskIBAN(st *state, m string) string {
	groups := strings.SplitAfter(m, " ")
	for n := len(groups); n > 0; n-- {
		cand := strings.TrimRight(strings.Join(groups[:n], ""), " ")
		compact := strings.ToUpper(strings.ReplaceAll(cand, " ", ""))
		if len(compact) < minIBANLen || len(compact) > maxIBANLen {
			continue
		}
		if !mod97(compact) {
			continue
		}
		return st.placeholder("IBAN", compact) + m[len(cand):]
	}
	return m
}

func onlyDigits(s string) string {
	var b strings.Builder
	for _, r := range s {
		if r >= '0' && r <= '9' {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// luhn reports whether the digit string passes the Luhn check.
func luhn(digits string) bool {
	sum, double := 0, false
	for i := len(digits) - 1; i >= 0; i-- {
		d := int(digits[i] - '0')
		if double {
			d *= 2
			if d > 9 {
				d -= 9
			}
		}
		sum += d
		double = !double
	}
	return sum%10 == 0
}

// mod97 reports whether the compact upper-case IBAN has remainder 1 (ISO 7064).
func mod97(iban string) bool {
	rearranged := iban[4:] + iban[:4]
	rem := 0
	for _, r := range rearranged {
		switch {
		case r >= '0' && r <= '9':
			rem = (rem*10 + int(r-'0')) % 97
		case r >= 'A' && r <= 'Z':
			v := int(r-'A') + 10
			rem = (rem*100 + v) % 97
		default:
			return false
		}
	}
	return rem == 1
}

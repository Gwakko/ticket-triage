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
	ibanRe  = regexp.MustCompile(`\b[A-Za-z]{2}\d{2}(?: ?[A-Za-z0-9]){11,30}\b`)
	cardRe  = regexp.MustCompile(`\b\d(?:[ -]?\d){12,18}\b`)
	phoneRe = regexp.MustCompile(`\+?\d[\d\s().-]{7,}\d`)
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
		t = cardRe.ReplaceAllStringFunc(t, func(m string) string {
			digits := onlyDigits(m)
			if len(digits) < minCardDigits || len(digits) > maxCardDigits || !luhn(digits) {
				return m
			}
			return st.placeholder("CARD", digits)
		})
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

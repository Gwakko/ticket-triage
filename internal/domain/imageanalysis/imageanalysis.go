package imageanalysis

import (
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/Gwakko/ticket-triage/internal/domain/classification"
	"github.com/Gwakko/ticket-triage/internal/domain/resultmeta"
)

// Limits from the domain specification (01 section 2.4).
const (
	MaxDescriptionRunes = 300
	MaxObjects          = 10
	MaxObjectRunes      = 40
	MaxVisibleTextRunes = 2000
	MaxReasonRunes      = 300
)

// ErrInvalid is wrapped by every constructor error.
var ErrInvalid = errors.New("invalid image result")

// Meta is the result meta of an image result: the common meta plus the sanitizer version and the
// fingerprint of the route that produced it (the cache key parts of 01 section 5.2).
type Meta struct {
	resultmeta.ResultMeta
	SanitizerVersion string
	RouteFingerprint [32]byte
}

// Fields are the values of an image analysis before its invariants are checked.
type Fields struct {
	SanitizedSHA256          [32]byte
	ContentType              ContentType
	Description              string
	Objects                  []string
	VisibleText              string
	VisibleTextTruncated     bool
	TextLanguage             classification.LanguageCode
	TextContainsInstructions bool
	AdultContent             AdultVerdict
	AdultConfidence          float64
	MinorIndicator           MinorIndicator
	SensitiveFlags           []SensitiveFlag
	Reason                   string
}

// ImageAnalysis is the validated result of the image_analyze and image_escalate stages. Build it
// with New.
type ImageAnalysis struct {
	Fields
	Meta Meta
}

// New checks every invariant of 01 section 2.4.
func New(f Fields, meta Meta) (ImageAnalysis, error) {
	if err := checkAnalysis(f, meta); err != nil {
		return ImageAnalysis{}, fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	f.Objects = slices.Clone(f.Objects)
	f.SensitiveFlags = slices.Clone(f.SensitiveFlags)
	return ImageAnalysis{Fields: f, Meta: meta}, nil
}

func checkAnalysis(f Fields, meta Meta) error {
	if !f.ContentType.Valid() {
		return fmt.Errorf("content type %q", f.ContentType)
	}
	if err := checkRunes("description", f.Description, 1, MaxDescriptionRunes); err != nil {
		return err
	}
	if len(f.Objects) > MaxObjects {
		return fmt.Errorf("objects: at most %d, got %d", MaxObjects, len(f.Objects))
	}
	for i, o := range f.Objects {
		if err := checkRunes(fmt.Sprintf("object %d", i), o, 1, MaxObjectRunes); err != nil {
			return err
		}
		if slices.Contains(f.Objects[:i], o) {
			return fmt.Errorf("object %d is a duplicate", i)
		}
	}
	if err := checkRunes("visible text", f.VisibleText, 0, MaxVisibleTextRunes); err != nil {
		return err
	}
	if !f.TextLanguage.Valid() {
		return fmt.Errorf("text language %q", f.TextLanguage)
	}
	if strings.TrimSpace(f.VisibleText) == "" && f.TextLanguage != classification.Und {
		return fmt.Errorf("text language must be %s when visible text is empty", classification.Und)
	}
	if err := checkAdult(f.AdultContent, f.AdultConfidence, f.MinorIndicator); err != nil {
		return err
	}
	for i, fl := range f.SensitiveFlags {
		if !fl.Valid() {
			return fmt.Errorf("sensitive flag %q", fl)
		}
		if i > 0 && f.SensitiveFlags[i-1] >= fl {
			return errors.New("sensitive flags must be unique and sorted")
		}
	}
	if err := checkRunes("reason", f.Reason, 1, MaxReasonRunes); err != nil {
		return err
	}
	return checkMeta(meta, TierFast, TierStrong)
}

// AdultCheckFields are the values of an adult check before its invariants are checked.
type AdultCheckFields struct {
	SanitizedSHA256 [32]byte
	AdultContent    AdultVerdict
	AdultConfidence float64
	MinorIndicator  MinorIndicator
	Reason          string
}

// AdultCheck is the validated result of the image_adult_check stage. Build it with NewAdultCheck.
type AdultCheck struct {
	AdultCheckFields
	Meta Meta
}

// NewAdultCheck checks the invariants of an adult check (01 section 2.4, last paragraph).
func NewAdultCheck(f AdultCheckFields, meta Meta) (AdultCheck, error) {
	err := checkAdult(f.AdultContent, f.AdultConfidence, f.MinorIndicator)
	if err == nil {
		err = checkRunes("reason", f.Reason, 1, MaxReasonRunes)
	}
	if err == nil {
		err = checkMeta(meta, TierAdultCheck)
	}
	if err != nil {
		return AdultCheck{}, fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	return AdultCheck{AdultCheckFields: f, Meta: meta}, nil
}

func checkAdult(v AdultVerdict, conf float64, m MinorIndicator) error {
	switch {
	case !v.Valid():
		return fmt.Errorf("adult content %q", v)
	case math.IsNaN(conf) || math.IsInf(conf, 0) || conf < 0 || conf > 1:
		return errors.New("adult confidence must be finite and within [0, 1]")
	case !m.Valid():
		return fmt.Errorf("minor indicator %q", m)
	}
	return nil
}

func checkMeta(meta Meta, tiers ...Tier) error {
	if err := meta.Validate(); err != nil {
		return err
	}
	if !slices.Contains(tiers, meta.Tier) {
		return fmt.Errorf("meta tier %q is not allowed for this result", meta.Tier)
	}
	if meta.SanitizerVersion == "" {
		return errors.New("sanitizer version is empty")
	}
	return nil
}

func checkRunes(name, s string, lo, hi int) error {
	if n := utf8.RuneCountInString(strings.TrimSpace(s)); n < lo || n > hi {
		return fmt.Errorf("%s must be %d-%d runes, got %d", name, lo, hi, n)
	}
	return nil
}

package classification

import (
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/Gwakko/ticket-triage/internal/domain/resultmeta"
)

// Limits from the domain specification (01 section 2.3).
const (
	MaxProductRunes = 64
	MaxOrderRefs    = 10
	MinOrderRefLen  = 3
	MaxOrderRefLen  = 32
	MaxReasonRunes  = 300
)

// Names of the fields the semantic fixes (L3) may change; the values of Classification.SanitizedFields.
const (
	FieldOrderRefs  = "order_refs"
	FieldTemplateID = "template_id"
)

// ErrInvalid is wrapped by every constructor error.
var ErrInvalid = errors.New("invalid classification")

// Confidence holds the model confidence values, each finite and within [0, 1].
type Confidence struct {
	Category   float64
	Importance float64
	Action     float64
}

// Fields are the values of a classification before its invariants are checked.
type Fields struct {
	PrimaryLanguage          LanguageCode
	MixedLanguage            bool
	Category                 Category
	Product                  *string
	Sentiment                Sentiment
	Importance               Importance
	Urgency                  Urgency
	IsClaim                  bool
	LegalThreat              bool
	SafetyRisk               bool
	Sarcasm                  bool
	PromptInjectionSuspected bool
	OrderRefs                []string
	Action                   Action
	TemplateID               *TemplateID
	ImageTextConsistency     Consistency
	Confidence               Confidence
	Reason                   string
	SanitizedFields          []string
}

// Classification is the validated result of the classification step. Build it with New.
type Classification struct {
	Fields
	Meta resultmeta.ResultMeta
}

// New checks every invariant of 01 section 2.3 and returns the value object. Whether each order
// reference occurs in the masked text or in the image texts is a semantic check of the validation
// layer (01 section 7.3), which needs the text; the constructor checks the format and uniqueness.
func New(f Fields, meta resultmeta.ResultMeta) (Classification, error) {
	if err := check(f, meta); err != nil {
		return Classification{}, fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	f.OrderRefs = slices.Clone(f.OrderRefs)
	f.SanitizedFields = slices.Clone(f.SanitizedFields)
	if f.Product != nil {
		p := *f.Product
		f.Product = &p
	}
	if f.TemplateID != nil {
		t := *f.TemplateID
		f.TemplateID = &t
	}
	return Classification{Fields: f, Meta: meta}, nil
}

func check(f Fields, meta resultmeta.ResultMeta) error {
	switch {
	case !f.PrimaryLanguage.Valid():
		return fmt.Errorf("primary language %q", f.PrimaryLanguage)
	case !f.Category.Valid():
		return fmt.Errorf("category %q", f.Category)
	case !f.Sentiment.Valid():
		return fmt.Errorf("sentiment %q", f.Sentiment)
	case !f.Importance.Valid():
		return fmt.Errorf("importance %q", f.Importance)
	case !f.Urgency.Valid():
		return fmt.Errorf("urgency %q", f.Urgency)
	case !f.Action.Valid():
		return fmt.Errorf("action %q", f.Action)
	case !f.ImageTextConsistency.Valid():
		return fmt.Errorf("image text consistency %q", f.ImageTextConsistency)
	}
	if f.Product != nil {
		if n := utf8.RuneCountInString(strings.TrimSpace(*f.Product)); n < 1 || n > MaxProductRunes {
			return fmt.Errorf("product must be 1-%d runes, got %d", MaxProductRunes, n)
		}
	}
	if err := checkOrderRefs(f.OrderRefs); err != nil {
		return err
	}
	if f.TemplateID != nil && !f.TemplateID.Valid() {
		return fmt.Errorf("template id %q", *f.TemplateID)
	}
	if (f.TemplateID != nil) != f.Action.RequiresTemplate() {
		return fmt.Errorf("template id must be set if and only if action is %s", ActionReplyTemplate)
	}
	for name, v := range map[string]float64{
		"category": f.Confidence.Category, "importance": f.Confidence.Importance, "action": f.Confidence.Action,
	} {
		if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 || v > 1 {
			return fmt.Errorf("confidence %s must be finite and within [0, 1]", name)
		}
	}
	if n := utf8.RuneCountInString(strings.TrimSpace(f.Reason)); n < 1 || n > MaxReasonRunes {
		return fmt.Errorf("reason must be 1-%d runes, got %d", MaxReasonRunes, n)
	}
	for _, s := range f.SanitizedFields {
		if s != FieldOrderRefs && s != FieldTemplateID {
			return fmt.Errorf("sanitized field %q", s)
		}
	}
	if err := meta.Validate(); err != nil {
		return err
	}
	if meta.Tier != TierFast && meta.Tier != TierStrong {
		return fmt.Errorf("meta tier %q: a classification is fast or strong", meta.Tier)
	}
	return nil
}

func checkOrderRefs(refs []string) error {
	if len(refs) > MaxOrderRefs {
		return fmt.Errorf("order refs: at most %d, got %d", MaxOrderRefs, len(refs))
	}
	for i, r := range refs {
		if !ValidOrderRef(r) {
			return fmt.Errorf("order ref %d has an invalid format", i)
		}
		if slices.Contains(refs[:i], r) {
			return fmt.Errorf("order ref %d is a duplicate", i)
		}
	}
	return nil
}

// ValidOrderRef reports whether s matches ^[A-Za-z0-9-]{3,32}$.
func ValidOrderRef(s string) bool {
	if len(s) < MinOrderRefLen || len(s) > MaxOrderRefLen {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') && c != '-' {
			return false
		}
	}
	return true
}

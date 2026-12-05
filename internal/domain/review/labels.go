package review

import (
	"slices"

	"github.com/Gwakko/ticket-triage/internal/domain/apperr"
	"github.com/Gwakko/ticket-triage/internal/domain/classification"
)

// Labels are the labels a review item proposes and a reviewer finalizes (04 section 7). The zero
// value means "no labels": the ticket had no classification when the item was opened.
type Labels struct {
	Category   classification.Category
	Importance classification.Importance
	Urgency    classification.Urgency
	IsClaim    bool
	Action     classification.Action
	TemplateID *classification.TemplateID
}

// IsZero reports whether the labels are absent.
func (l Labels) IsZero() bool { return l.Category == "" && l.Action == "" }

// Equal reports whether two label sets are the same.
func (l Labels) Equal(o Labels) bool {
	if l.TemplateID == nil != (o.TemplateID == nil) || (l.TemplateID != nil && *l.TemplateID != *o.TemplateID) {
		return false
	}
	return l.Category == o.Category && l.Importance == o.Importance && l.Urgency == o.Urgency &&
		l.IsClaim == o.IsClaim && l.Action == o.Action
}

// LabelsInput are labels as they arrive from a client: plain strings, not yet checked.
type LabelsInput struct {
	Category   string
	Importance string
	Urgency    string
	IsClaim    bool
	Action     string
	TemplateID *string
}

// Field error codes of ParseLabels.
const (
	FieldInvalidEnum = "invalid_enum"
	FieldRequired    = "required"
	FieldForbidden   = "must_be_absent"
)

// ParseLabels checks every value and the consistency of template_id with action (01 section 2.6,
// rule 4: template_id is set if and only if action is reply_template). It returns a
// validation_failed error listing every bad field as <prefix>.<name>.
func ParseLabels(prefix string, in LabelsInput) (Labels, error) {
	var (
		l      Labels
		fields []apperr.Field
		bad    = func(name, code string) { fields = append(fields, apperr.Field{Field: prefix + "." + name, Code: code}) }
	)
	if c, err := classification.ParseCategory(in.Category); err != nil {
		bad("category", FieldInvalidEnum)
	} else {
		l.Category = c
	}
	if v, err := classification.ParseImportance(in.Importance); err != nil {
		bad("importance", FieldInvalidEnum)
	} else {
		l.Importance = v
	}
	if v, err := classification.ParseUrgency(in.Urgency); err != nil {
		bad("urgency", FieldInvalidEnum)
	} else {
		l.Urgency = v
	}
	l.IsClaim = in.IsClaim
	actionOK := false
	if a, err := classification.ParseAction(in.Action); err != nil {
		bad("action", FieldInvalidEnum)
	} else {
		l.Action, actionOK = a, true
	}
	templateOK := true
	if in.TemplateID != nil {
		if t, err := classification.ParseTemplateID(*in.TemplateID); err != nil {
			bad("template_id", FieldInvalidEnum)
			templateOK = false
		} else {
			l.TemplateID = &t
		}
	}
	if actionOK && templateOK {
		switch {
		case l.Action.RequiresTemplate() && l.TemplateID == nil:
			bad("template_id", FieldRequired)
		case !l.Action.RequiresTemplate() && l.TemplateID != nil:
			bad("template_id", FieldForbidden)
		}
	}
	if len(fields) > 0 {
		return Labels{}, apperr.New(apperr.ValidationFailed, "the labels are invalid", fields...)
	}
	return l, nil
}

// ChangedFields lists, in a fixed order, the names of the labels of final that differ from
// proposed. With no proposal every label that has a value counts as changed.
func ChangedFields(proposed, final Labels) []string {
	var out []string
	if proposed.Category != final.Category {
		out = append(out, "category")
	}
	if proposed.Importance != final.Importance {
		out = append(out, "importance")
	}
	if proposed.Urgency != final.Urgency {
		out = append(out, "urgency")
	}
	if proposed.IsClaim != final.IsClaim {
		out = append(out, "is_claim")
	}
	if proposed.Action != final.Action {
		out = append(out, "action")
	}
	if (proposed.TemplateID == nil) != (final.TemplateID == nil) ||
		(proposed.TemplateID != nil && *proposed.TemplateID != *final.TemplateID) {
		out = append(out, "template_id")
	}
	return slices.Clip(out)
}

package attachment

import (
	"strings"
	"unicode"

	"github.com/google/uuid"

	"github.com/Gwakko/ticket-triage/internal/domain/apperr"
)

// Limits from the domain specification.
const (
	MaxOrdinal        = 4
	MaxFilenameBytes  = 255
	MaxDeclaredBytes  = 100
	MaxOriginalSize   = 10 << 20
	MaxSide           = 12000
	MaxPixels         = 40_000_000
	MinAnalyzableSide = 16
)

// Attachment is an image attached to a ticket. Fields are exported for persistence mapping;
// state changes must go through the methods.
type Attachment struct {
	ID                uuid.UUID
	TicketID          uuid.UUID
	Ordinal           int
	Filename          string
	DeclaredMediaType string
	DetectedMediaType MediaType
	OriginalSHA256    [32]byte
	OriginalSize      int64
	Width             int
	Height            int
	Animated          bool

	// Sanitized data; set when State is clear, restricted or quarantined.
	SanitizedSHA256    [32]byte
	SanitizedMediaType MediaType
	SanitizedWidth     int
	SanitizedHeight    int
	SanitizedSize      int64
	SanitizerVersion   string

	State        State
	RejectCode   *RejectCode
	SkipCode     *SkipCode
	FinalVerdict *Verdict
}

// NewParams carries the input of New.
type NewParams struct {
	ID                uuid.UUID
	TicketID          uuid.UUID
	Ordinal           int
	Filename          string
	DeclaredMediaType string
	DetectedMediaType MediaType
	OriginalSHA256    [32]byte
	OriginalSize      int64
	Width             int
	Height            int
	Animated          bool
}

// Sanitized describes the re-encoded copy produced by the image sanitizer.
type Sanitized struct {
	SHA256    [32]byte
	MediaType MediaType
	Width     int
	Height    int
	Size      int64
	Version   string
}

// New validates params and builds a pending attachment.
func New(p NewParams) (Attachment, error) {
	var fields []apperr.Field
	bad := func(field, code string) { fields = append(fields, apperr.Field{Field: field, Code: code}) }

	if p.ID == uuid.Nil || p.ID.Version() != 7 {
		bad("id", "invalid_uuid")
	}
	if p.TicketID == uuid.Nil || p.TicketID.Version() != 7 {
		bad("ticket_id", "invalid_uuid")
	}
	if p.Ordinal < 0 || p.Ordinal > MaxOrdinal {
		bad("ordinal", "out_of_range")
	}
	if !validFilename(p.Filename) {
		bad("filename", "invalid_format")
	}
	if len(p.DeclaredMediaType) > MaxDeclaredBytes {
		bad("declared_media_type", "too_long")
	}
	if !p.DetectedMediaType.Valid() {
		bad("detected_media_type", "invalid_enum")
	}
	if p.OriginalSize < 1 || p.OriginalSize > MaxOriginalSize {
		bad("original_size", "out_of_range")
	}
	if p.Width < 1 || p.Width > MaxSide || p.Height < 1 || p.Height > MaxSide ||
		int64(p.Width)*int64(p.Height) > MaxPixels {
		bad("dimensions", "out_of_range")
	}
	if len(fields) > 0 {
		return Attachment{}, apperr.New(apperr.ValidationFailed, "attachment is invalid", fields...)
	}
	return Attachment{
		ID: p.ID, TicketID: p.TicketID, Ordinal: p.Ordinal, Filename: p.Filename,
		DeclaredMediaType: p.DeclaredMediaType, DetectedMediaType: p.DetectedMediaType,
		OriginalSHA256: p.OriginalSHA256, OriginalSize: p.OriginalSize,
		Width: p.Width, Height: p.Height, Animated: p.Animated,
		State: StatePending,
	}, nil
}

// Reject moves pending -> rejected with a reject code.
func (a *Attachment) Reject(code RejectCode) error {
	if !code.Valid() {
		return apperr.New(apperr.ValidationFailed, "unknown reject code")
	}
	if err := a.check(StateRejected); err != nil {
		return err
	}
	a.State = StateRejected
	a.RejectCode = &code
	return nil
}

// Skip moves pending -> skipped when a side is below the analyzable minimum.
func (a *Attachment) Skip(code SkipCode) error {
	if !code.Valid() {
		return apperr.New(apperr.ValidationFailed, "unknown skip code")
	}
	if a.Width >= MinAnalyzableSide && a.Height >= MinAnalyzableSide {
		return apperr.New(apperr.InvalidStateTransition, "attachment is large enough to be analyzed")
	}
	if err := a.check(StateSkipped); err != nil {
		return err
	}
	a.State = StateSkipped
	a.SkipCode = &code
	return nil
}

// SetSanitized records the sanitizer output on a pending attachment.
func (a *Attachment) SetSanitized(s Sanitized) error {
	if a.State != StatePending {
		return apperr.New(apperr.InvalidStateTransition, "sanitized data can be set only on a pending attachment")
	}
	if (s.MediaType != MediaJPEG && s.MediaType != MediaPNG) || s.Width < 1 || s.Height < 1 ||
		s.Size < 1 || s.Version == "" {
		return apperr.New(apperr.ValidationFailed, "sanitized data is invalid")
	}
	a.SanitizedSHA256, a.SanitizedMediaType = s.SHA256, s.MediaType
	a.SanitizedWidth, a.SanitizedHeight, a.SanitizedSize = s.Width, s.Height, s.Size
	a.SanitizerVersion = s.Version
	return nil
}

// Clear moves pending -> clear with the final verdict (worker).
func (a *Attachment) Clear(v Verdict) error { return a.finalize(StateClear, v) }

// Restrict moves pending -> restricted with the final verdict (worker).
func (a *Attachment) Restrict(v Verdict) error { return a.finalize(StateRestricted, v) }

// Quarantine moves pending -> quarantined with the final verdict (worker).
func (a *Attachment) Quarantine(v Verdict) error { return a.finalize(StateQuarantined, v) }

// ReviewTo applies a reviewer verdict: target is StateClear or StateQuarantined.
// Allowed: restricted|quarantined -> clear and clear|restricted -> quarantined.
func (a *Attachment) ReviewTo(target State) error {
	if target != StateClear && target != StateQuarantined {
		return apperr.New(apperr.InvalidStateTransition, "review can only set clear or quarantined")
	}
	if a.State == StatePending {
		return apperr.New(apperr.InvalidStateTransition, "pending attachment cannot be reviewed")
	}
	if err := a.check(target); err != nil {
		return err
	}
	a.State = target
	return nil
}

func (a *Attachment) finalize(to State, v Verdict) error {
	if !v.Valid() {
		return apperr.New(apperr.ValidationFailed, "unknown verdict")
	}
	if a.State != StatePending {
		return apperr.New(apperr.InvalidStateTransition,
			"worker finalisation requires a pending attachment, not "+string(a.State))
	}
	if err := a.check(to); err != nil {
		return err
	}
	if a.SanitizerVersion == "" {
		return apperr.New(apperr.InvalidStateTransition, "sanitized data must be set before finalising")
	}
	a.State = to
	a.FinalVerdict = &v
	return nil
}

func (a *Attachment) check(to State) error {
	if !CanTransition(a.State, to) {
		return apperr.New(apperr.InvalidStateTransition,
			"attachment cannot move from "+string(a.State)+" to "+string(to))
	}
	return nil
}

func validFilename(s string) bool {
	if len(s) > MaxFilenameBytes || s == "." || s == ".." {
		return false
	}
	if strings.ContainsAny(s, `/\`) {
		return false
	}
	for _, r := range s {
		if unicode.IsControl(r) {
			return false
		}
	}
	return true
}

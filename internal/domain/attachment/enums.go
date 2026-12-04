// Package attachment holds the image attachment entity and its state machine.
package attachment

import (
	"slices"
	"strings"

	"github.com/Gwakko/ticket-triage/internal/domain/apperr"
)

// MediaType is a detected (signature-based) image media type.
type MediaType string

// MediaType values.
const (
	MediaJPEG MediaType = "image/jpeg"
	MediaPNG  MediaType = "image/png"
	MediaGIF  MediaType = "image/gif"
	MediaWebP MediaType = "image/webp"
)

var mediaTypes = []MediaType{MediaJPEG, MediaPNG, MediaGIF, MediaWebP}

// Valid reports whether m is a supported media type.
func (m MediaType) Valid() bool { return slices.Contains(mediaTypes, m) }

// ParseMediaType converts a string to a MediaType.
func ParseMediaType(s string) (MediaType, error) {
	v := MediaType(s)
	if !v.Valid() {
		return "", invalidEnum("media_type", s, mediaTypes)
	}
	return v, nil
}

// State is the processing state of an attachment.
type State string

// State values.
const (
	StatePending     State = "pending"
	StateClear       State = "clear"
	StateRestricted  State = "restricted"
	StateQuarantined State = "quarantined"
	StateRejected    State = "rejected"
	StateSkipped     State = "skipped"
)

var states = []State{StatePending, StateClear, StateRestricted, StateQuarantined, StateRejected, StateSkipped}

// Valid reports whether s is a known state.
func (s State) Valid() bool { return slices.Contains(states, s) }

// ParseState converts a string to a State.
func ParseState(s string) (State, error) {
	v := State(s)
	if !v.Valid() {
		return "", invalidEnum("state", s, states)
	}
	return v, nil
}

// Final reports whether no transition leaves s.
func (s State) Final() bool { return s == StateRejected || s == StateSkipped }

// CanTransition reports whether the state graph allows moving from one state to another.
func CanTransition(from, to State) bool {
	switch from {
	case StatePending:
		return to == StateRejected || to == StateSkipped || to == StateClear ||
			to == StateRestricted || to == StateQuarantined
	case StateRestricted:
		return to == StateClear || to == StateQuarantined
	case StateQuarantined:
		return to == StateClear
	case StateClear:
		return to == StateQuarantined
	default:
		return false
	}
}

// RejectCode explains why an attachment was rejected.
type RejectCode string

// RejectCode values.
const (
	RejectDecodeFailed         RejectCode = "decode_failed"
	RejectTooLargeAfterProcess RejectCode = "too_large_after_processing"
	RejectProcessingFailed     RejectCode = "processing_failed"
)

var rejectCodes = []RejectCode{RejectDecodeFailed, RejectTooLargeAfterProcess, RejectProcessingFailed}

// Valid reports whether c is a known reject code.
func (c RejectCode) Valid() bool { return slices.Contains(rejectCodes, c) }

// ParseRejectCode converts a string to a RejectCode.
func ParseRejectCode(s string) (RejectCode, error) {
	v := RejectCode(s)
	if !v.Valid() {
		return "", invalidEnum("reject_code", s, rejectCodes)
	}
	return v, nil
}

// SkipCode explains why an attachment was skipped.
type SkipCode string

// SkipCode values.
const SkipImageTooSmall SkipCode = "image_too_small"

var skipCodes = []SkipCode{SkipImageTooSmall}

// Valid reports whether c is a known skip code.
func (c SkipCode) Valid() bool { return slices.Contains(skipCodes, c) }

// ParseSkipCode converts a string to a SkipCode.
func ParseSkipCode(s string) (SkipCode, error) {
	v := SkipCode(s)
	if !v.Valid() {
		return "", invalidEnum("skip_code", s, skipCodes)
	}
	return v, nil
}

// Verdict is the final adult-content verdict of an attachment, ordered by strictness.
// It mirrors the adult verdict values of the image analysis (see the specification, 01 section 1).
type Verdict string

// Verdict values.
const (
	VerdictSafe       Verdict = "safe"
	VerdictSuggestive Verdict = "suggestive"
	VerdictUncertain  Verdict = "uncertain"
	VerdictExplicit   Verdict = "explicit"
)

var verdicts = []Verdict{VerdictSafe, VerdictSuggestive, VerdictUncertain, VerdictExplicit}

// Valid reports whether v is a known verdict.
func (v Verdict) Valid() bool { return slices.Contains(verdicts, v) }

// ParseVerdict converts a string to a Verdict.
func ParseVerdict(s string) (Verdict, error) {
	v := Verdict(s)
	if !v.Valid() {
		return "", invalidEnum("verdict", s, verdicts)
	}
	return v, nil
}

func invalidEnum[T ~string](name, got string, allowed []T) error {
	names := make([]string, len(allowed))
	for i, a := range allowed {
		names[i] = string(a)
	}
	return apperr.New(apperr.ValidationFailed, name+" is not one of "+strings.Join(names, ", "),
		apperr.Field{Field: name, Code: "invalid_enum"})
}

// Package imageanalysis holds the value objects of the image steps: the content analysis and the
// independent adult-content check.
package imageanalysis

import (
	"fmt"
	"slices"

	"github.com/Gwakko/ticket-triage/internal/domain/resultmeta"
)

func invalidEnum[T ~string](name, got string, all []T) error {
	return fmt.Errorf("invalid %s %q: want one of %v", name, got, all)
}

// Tier is the level of an image result: fast (image_analyze), strong (image_escalate) or
// adult_check (image_adult_check). It is the same type as the result meta tier.
type Tier = resultmeta.Tier

// Tier values of an image result.
const (
	TierFast       = resultmeta.TierFast
	TierStrong     = resultmeta.TierStrong
	TierAdultCheck = resultmeta.TierAdultCheck
)

// ContentType is what the image shows, at the level of the kind of picture.
type ContentType string

// ContentType values.
const (
	ContentPhoto             ContentType = "photo"
	ContentScreenshot        ContentType = "screenshot"
	ContentDocument          ContentType = "document"
	ContentIllustration      ContentType = "illustration"
	ContentBlankOrUnreadable ContentType = "blank_or_unreadable"
	ContentOther             ContentType = "other"
)

var contentTypes = []ContentType{
	ContentPhoto, ContentScreenshot, ContentDocument, ContentIllustration, ContentBlankOrUnreadable, ContentOther,
}

// Valid reports whether c is a known content type.
func (c ContentType) Valid() bool { return slices.Contains(contentTypes, c) }

// ParseContentType converts a string to a ContentType.
func ParseContentType(s string) (ContentType, error) {
	v := ContentType(s)
	if !v.Valid() {
		return "", invalidEnum("content_type", s, contentTypes)
	}
	return v, nil
}

// AdultVerdict is the adult-content verdict (ordered by strictness: safe < suggestive < uncertain < explicit).
type AdultVerdict string

// AdultVerdict values.
const (
	AdultSafe       AdultVerdict = "safe"
	AdultSuggestive AdultVerdict = "suggestive"
	AdultUncertain  AdultVerdict = "uncertain"
	AdultExplicit   AdultVerdict = "explicit"
)

var adultVerdicts = []AdultVerdict{AdultSafe, AdultSuggestive, AdultUncertain, AdultExplicit}

// Valid reports whether v is a known verdict.
func (v AdultVerdict) Valid() bool { return slices.Contains(adultVerdicts, v) }

// Rank returns the position in the strictness order (safe = 1 ... explicit = 4), 0 for an unknown value.
func (v AdultVerdict) Rank() int { return slices.Index(adultVerdicts, v) + 1 }

// ParseAdultVerdict converts a string to an AdultVerdict.
func ParseAdultVerdict(s string) (AdultVerdict, error) {
	v := AdultVerdict(s)
	if !v.Valid() {
		return "", invalidEnum("adult_content", s, adultVerdicts)
	}
	return v, nil
}

// MinorIndicator tells whether the image may show a person under 18.
type MinorIndicator string

// MinorIndicator values.
const (
	MinorNone     MinorIndicator = "none"
	MinorPossible MinorIndicator = "possible"
)

var minorIndicators = []MinorIndicator{MinorNone, MinorPossible}

// Valid reports whether m is a known value.
func (m MinorIndicator) Valid() bool { return slices.Contains(minorIndicators, m) }

// ParseMinorIndicator converts a string to a MinorIndicator.
func ParseMinorIndicator(s string) (MinorIndicator, error) {
	v := MinorIndicator(s)
	if !v.Valid() {
		return "", invalidEnum("minor_indicator", s, minorIndicators)
	}
	return v, nil
}

// SensitiveFlag marks sensitive content visible on the image.
type SensitiveFlag string

// SensitiveFlag values.
const (
	FlagViolence         SensitiveFlag = "violence"
	FlagWeapon           SensitiveFlag = "weapon"
	FlagSelfHarm         SensitiveFlag = "self_harm"
	FlagIdentityDocument SensitiveFlag = "identity_document"
	FlagPaymentCard      SensitiveFlag = "payment_card"
)

var sensitiveFlags = []SensitiveFlag{
	FlagViolence, FlagWeapon, FlagSelfHarm, FlagIdentityDocument, FlagPaymentCard,
}

// Valid reports whether f is a known flag.
func (f SensitiveFlag) Valid() bool { return slices.Contains(sensitiveFlags, f) }

// ParseSensitiveFlag converts a string to a SensitiveFlag.
func ParseSensitiveFlag(s string) (SensitiveFlag, error) {
	v := SensitiveFlag(s)
	if !v.Valid() {
		return "", invalidEnum("sensitive_flag", s, sensitiveFlags)
	}
	return v, nil
}

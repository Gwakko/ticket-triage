// Package ticket holds the ticket aggregate: its value types, invariants and status transitions.
package ticket

import (
	"slices"
	"strings"

	"github.com/Gwakko/ticket-triage/internal/domain/apperr"
)

// Channel is the channel a ticket arrived through.
type Channel string

// Channel values.
const (
	ChannelEmail     Channel = "email"
	ChannelChat      Channel = "chat"
	ChannelWebForm   Channel = "web_form"
	ChannelMobileApp Channel = "mobile_app"
)

var channels = []Channel{ChannelEmail, ChannelChat, ChannelWebForm, ChannelMobileApp}

// Valid reports whether c is a known channel.
func (c Channel) Valid() bool { return slices.Contains(channels, c) }

// ParseChannel converts a string to a Channel.
func ParseChannel(s string) (Channel, error) {
	c := Channel(s)
	if !c.Valid() {
		return "", invalidEnum("channel", s, channels)
	}
	return c, nil
}

// Status is the lifecycle status of a ticket.
type Status string

// Status values.
const (
	StatusQueued      Status = "queued"
	StatusProcessing  Status = "processing"
	StatusAutoHandled Status = "auto_handled"
	StatusInReview    Status = "in_review"
	StatusResolved    Status = "resolved"
	StatusCancelled   Status = "cancelled"
)

var statuses = []Status{
	StatusQueued, StatusProcessing, StatusAutoHandled, StatusInReview, StatusResolved, StatusCancelled,
}

// Valid reports whether s is a known status.
func (s Status) Valid() bool { return slices.Contains(statuses, s) }

// Terminal reports whether no transition leaves s.
func (s Status) Terminal() bool {
	return s == StatusAutoHandled || s == StatusResolved || s == StatusCancelled
}

// ParseStatus converts a string to a Status.
func ParseStatus(s string) (Status, error) {
	v := Status(s)
	if !v.Valid() {
		return "", invalidEnum("status", s, statuses)
	}
	return v, nil
}

// CanTransition reports whether the status graph allows moving from one status to another.
func CanTransition(from, to Status) bool {
	switch from {
	case StatusQueued:
		return to == StatusProcessing || to == StatusCancelled
	case StatusProcessing:
		return to == StatusAutoHandled || to == StatusInReview || to == StatusCancelled
	case StatusInReview:
		return to == StatusResolved
	default:
		return false
	}
}

func invalidEnum[T ~string](name, got string, allowed []T) error {
	names := make([]string, len(allowed))
	for i, a := range allowed {
		names[i] = string(a)
	}
	return apperr.New(apperr.ValidationFailed,
		name+": "+quote(got)+" is not one of "+strings.Join(names, ", "),
		apperr.Field{Field: name, Code: "invalid_enum"})
}

func quote(s string) string {
	const limit = 40
	r := []rune(s)
	if len(r) > limit {
		s = string(r[:limit]) + "..."
	}
	return "\"" + s + "\""
}

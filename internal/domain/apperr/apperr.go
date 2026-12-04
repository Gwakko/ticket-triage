// Package apperr defines the application error type shared by all layers.
// Codes follow the catalogue in the API specification; mapping to HTTP statuses
// is the responsibility of the HTTP adapter only.
package apperr

import (
	"errors"
	"strings"
)

// Code is a stable machine-readable error code.
type Code string

// Error codes. The first group is raised by the domain; the rest is the external catalogue.
const (
	InvalidStateTransition Code = "invalid_state_transition"

	InvalidJSON                  Code = "invalid_json"
	MissingIdempotencyKey        Code = "missing_idempotency_key"
	InvalidIdempotencyKey        Code = "invalid_idempotency_key"
	InvalidCursor                Code = "invalid_cursor"
	InvalidParameter             Code = "invalid_parameter"
	Unauthenticated              Code = "unauthenticated"
	Forbidden                    Code = "forbidden"
	AttachmentQuarantined        Code = "attachment_quarantined"
	TicketNotFound               Code = "ticket_not_found"
	ReviewNotFound               Code = "review_not_found"
	AttachmentNotFound           Code = "attachment_not_found"
	AttachmentContentUnavailable Code = "attachment_content_unavailable"
	TicketNotCancellable         Code = "ticket_not_cancellable"
	ReviewClosed                 Code = "review_closed"
	VersionConflict              Code = "version_conflict"
	AttachmentNotReady           Code = "attachment_not_ready"
	MethodNotAllowed             Code = "method_not_allowed"
	RequestTooLarge              Code = "request_too_large"
	AttachmentTooLarge           Code = "attachment_too_large"
	UnsupportedContentType       Code = "unsupported_content_type"
	ValidationFailed             Code = "validation_failed"
	TextTooLong                  Code = "text_too_long"
	EmptyTicket                  Code = "empty_ticket"
	TooManyAttachments           Code = "too_many_attachments"
	UnsupportedMediaType         Code = "unsupported_media_type"
	InvalidImage                 Code = "invalid_image"
	ImageDimensionsExceeded      Code = "image_dimensions_exceeded"
	IdempotencyKeyReused         Code = "idempotency_key_reused"
	ApproveNotAllowed            Code = "approve_not_allowed"
	AttachmentVerdictRequired    Code = "attachment_verdict_required"
	DBUnavailable                Code = "db_unavailable"
	StorageUnavailable           Code = "storage_unavailable"
	InternalError                Code = "internal_error"
)

// Field describes a single invalid input field.
type Field struct {
	Field string
	Code  string
}

// Error is the application error: a code, a human-readable message and optional field details.
type Error struct {
	Code    Code
	Message string
	Fields  []Field
}

// New builds an Error.
func New(code Code, message string, fields ...Field) *Error {
	return &Error{Code: code, Message: message, Fields: fields}
}

// Error implements the error interface.
func (e *Error) Error() string {
	var b strings.Builder
	b.WriteString(string(e.Code))
	if e.Message != "" {
		b.WriteString(": ")
		b.WriteString(e.Message)
	}
	return b.String()
}

// CodeOf returns the code of the first Error found in the chain of err.
func CodeOf(err error) (Code, bool) {
	var ae *Error
	if errors.As(err, &ae) {
		return ae.Code, true
	}
	return "", false
}

// Is reports whether err carries the given code.
func Is(err error, code Code) bool {
	c, ok := CodeOf(err)
	return ok && c == code
}

package httpapi

import (
	"encoding/json"
	"net/http"
	"slices"
)

// Code is a machine-readable error code of docs/spec/04_api.md section 3.
type Code string

// Error codes. The set and the HTTP statuses are exactly the table of 04_api.md section 3.
const (
	CodeInvalidJSON                  Code = "invalid_json"
	CodeMissingIdempotencyKey        Code = "missing_idempotency_key"
	CodeInvalidIdempotencyKey        Code = "invalid_idempotency_key"
	CodeInvalidCursor                Code = "invalid_cursor"
	CodeInvalidParameter             Code = "invalid_parameter"
	CodeUnauthenticated              Code = "unauthenticated"
	CodeForbidden                    Code = "forbidden"
	CodeAttachmentQuarantined        Code = "attachment_quarantined"
	CodeTicketNotFound               Code = "ticket_not_found"
	CodeReviewNotFound               Code = "review_not_found"
	CodeAttachmentNotFound           Code = "attachment_not_found"
	CodeAttachmentContentUnavailable Code = "attachment_content_unavailable"
	CodeTicketNotCancellable         Code = "ticket_not_cancellable"
	CodeReviewClosed                 Code = "review_closed"
	CodeVersionConflict              Code = "version_conflict"
	CodeAttachmentNotReady           Code = "attachment_not_ready"
	CodeMethodNotAllowed             Code = "method_not_allowed"
	CodeRequestTooLarge              Code = "request_too_large"
	CodeAttachmentTooLarge           Code = "attachment_too_large"
	CodeUnsupportedContentType       Code = "unsupported_content_type"
	CodeValidationFailed             Code = "validation_failed"
	CodeTextTooLong                  Code = "text_too_long"
	CodeEmptyTicket                  Code = "empty_ticket"
	CodeTooManyAttachments           Code = "too_many_attachments"
	CodeUnsupportedMediaType         Code = "unsupported_media_type"
	CodeInvalidImage                 Code = "invalid_image"
	CodeImageDimensionsExceeded      Code = "image_dimensions_exceeded"
	CodeIdempotencyKeyReused         Code = "idempotency_key_reused"
	CodeApproveNotAllowed            Code = "approve_not_allowed"
	CodeAttachmentVerdictRequired    Code = "attachment_verdict_required"
	CodeDBUnavailable                Code = "db_unavailable"
	CodeStorageUnavailable           Code = "storage_unavailable"
	CodeInternalError                Code = "internal_error"
)

var statusByCode = map[Code]int{
	CodeInvalidJSON:                  http.StatusBadRequest,
	CodeMissingIdempotencyKey:        http.StatusBadRequest,
	CodeInvalidIdempotencyKey:        http.StatusBadRequest,
	CodeInvalidCursor:                http.StatusBadRequest,
	CodeInvalidParameter:             http.StatusBadRequest,
	CodeUnauthenticated:              http.StatusUnauthorized,
	CodeForbidden:                    http.StatusForbidden,
	CodeAttachmentQuarantined:        http.StatusForbidden,
	CodeTicketNotFound:               http.StatusNotFound,
	CodeReviewNotFound:               http.StatusNotFound,
	CodeAttachmentNotFound:           http.StatusNotFound,
	CodeAttachmentContentUnavailable: http.StatusNotFound,
	CodeTicketNotCancellable:         http.StatusConflict,
	CodeReviewClosed:                 http.StatusConflict,
	CodeVersionConflict:              http.StatusConflict,
	CodeAttachmentNotReady:           http.StatusConflict,
	CodeMethodNotAllowed:             http.StatusMethodNotAllowed,
	CodeRequestTooLarge:              http.StatusRequestEntityTooLarge,
	CodeAttachmentTooLarge:           http.StatusRequestEntityTooLarge,
	CodeUnsupportedContentType:       http.StatusUnsupportedMediaType,
	CodeValidationFailed:             http.StatusUnprocessableEntity,
	CodeTextTooLong:                  http.StatusUnprocessableEntity,
	CodeEmptyTicket:                  http.StatusUnprocessableEntity,
	CodeTooManyAttachments:           http.StatusUnprocessableEntity,
	CodeUnsupportedMediaType:         http.StatusUnprocessableEntity,
	CodeInvalidImage:                 http.StatusUnprocessableEntity,
	CodeImageDimensionsExceeded:      http.StatusUnprocessableEntity,
	CodeIdempotencyKeyReused:         http.StatusUnprocessableEntity,
	CodeApproveNotAllowed:            http.StatusUnprocessableEntity,
	CodeAttachmentVerdictRequired:    http.StatusUnprocessableEntity,
	CodeDBUnavailable:                http.StatusServiceUnavailable,
	CodeStorageUnavailable:           http.StatusServiceUnavailable,
	CodeInternalError:                http.StatusInternalServerError,
}

// Status returns the HTTP status of the code, or 500 for an unknown code.
func (c Code) Status() int {
	if s, ok := statusByCode[c]; ok {
		return s
	}
	return http.StatusInternalServerError
}

// Codes returns every known error code, sorted.
func Codes() []Code {
	codes := make([]Code, 0, len(statusByCode))
	for c := range statusByCode {
		codes = append(codes, c)
	}
	slices.Sort(codes)
	return codes
}

// FieldError points at one invalid field of a request.
type FieldError struct {
	Field string `json:"field"`
	Code  string `json:"code"`
}

// Problem is an RFC 9457 problem document.
type Problem struct {
	Type      string       `json:"type"`
	Title     string       `json:"title"`
	Status    int          `json:"status"`
	Code      Code         `json:"code"`
	Detail    string       `json:"detail,omitempty"`
	Fields    []FieldError `json:"fields,omitempty"`
	RequestID string       `json:"request_id"`
}

// WriteProblem writes a problem+json response with the status of the code.
func WriteProblem(w http.ResponseWriter, r *http.Request, code Code, detail string, fields ...FieldError) {
	writeProblemStatus(w, r, code.Status(), code, detail, fields...)
}

func writeProblemStatus(w http.ResponseWriter, r *http.Request, status int, code Code, detail string, fields ...FieldError) {
	p := Problem{
		Type:      "about:blank",
		Title:     http.StatusText(status),
		Status:    status,
		Code:      code,
		Detail:    detail,
		Fields:    fields,
		RequestID: RequestIDFrom(r.Context()),
	}
	w.Header().Set("Content-Type", "application/problem+json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(p)
}

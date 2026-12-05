package httpapi

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"regexp"

	"github.com/Gwakko/ticket-triage/internal/adapter/httpapi/gen"
)

// resolvePattern is the mux pattern of the resolve operation.
const resolvePattern = "POST /v1/reviews/{id}/resolve"

// maxResolveBodyBytes bounds the body of a resolve request: a note of 1000 runes, five labels and
// verdicts are far below it.
const maxResolveBodyBytes = 1 << 20

var unknownField = regexp.MustCompile(`unknown field "([^"]*)"`)

// checkResolveBody applies the two checks of the resolve body that the generated binding does not
// make: the content type must be application/json (415 unsupported_content_type) and the body must
// not carry fields the schema does not know (422 validation_failed, additionalProperties: false).
// Malformed JSON is left to the generated binding (400 invalid_json). On success the body is
// restored for the next handler.
func checkResolveBody(w http.ResponseWriter, r *http.Request) bool {
	if mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || mt != "application/json" {
		WriteProblem(w, r, CodeUnsupportedContentType, "the request must be application/json")
		return false
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxResolveBodyBytes))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			WriteProblem(w, r, CodeRequestTooLarge, "")
		} else {
			WriteProblem(w, r, CodeInvalidJSON, "")
		}
		return false
	}
	r.Body = io.NopCloser(bytes.NewReader(raw))
	r.ContentLength = int64(len(raw))
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var probe gen.ResolveRequest
	if err := dec.Decode(&probe); err != nil {
		if m := unknownField.FindStringSubmatch(err.Error()); m != nil {
			WriteProblem(w, r, CodeValidationFailed, "unknown field "+m[1], FieldError{Field: m[1], Code: "unknown_field"})
			return false
		}
	}
	return true
}

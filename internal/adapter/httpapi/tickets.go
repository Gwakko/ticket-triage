package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"strings"

	"github.com/Gwakko/ticket-triage/internal/adapter/httpapi/gen"
	"github.com/Gwakko/ticket-triage/internal/domain/apperr"
	"github.com/Gwakko/ticket-triage/internal/domain/ticket"
	"github.com/Gwakko/ticket-triage/internal/usecase/submitticket"
)

// maxTicketPartBytes bounds the JSON part of a submit request: 50 000 runes of text take at most
// 200 000 bytes in UTF-8, the other fields are short.
const maxTicketPartBytes = 1 << 20

// TicketSubmitter is the submitticket use case as seen by the HTTP adapter.
type TicketSubmitter interface {
	Execute(ctx context.Context, in submitticket.Input) (submitticket.Output, error)
}

// server implements every operation; one whose use case is nil answers 501.
type server struct {
	submit TicketSubmitter
	get    TicketGetter
	cancel TicketCanceller

	listReviews   ReviewLister
	getReview     ReviewGetter
	resolveReview ReviewResolver
	getAttachment AttachmentReader
	listAudit     AuditLister
	getRouting    RoutingReader
}

var _ gen.StrictServerInterface = server{}

// ticketInput is the JSON part "ticket". Pointers tell absent fields from empty ones.
type ticketInput struct {
	CustomerID *string `json:"customer_id"`
	Channel    *string `json:"channel"`
	Subject    *string `json:"subject"`
	Text       *string `json:"text"`
}

// SubmitTicket handles POST /v1/tickets (04 section 2.1).
func (s server) SubmitTicket(ctx context.Context, req gen.SubmitTicketRequestObject) (gen.SubmitTicketResponseObject, error) {
	if s.submit == nil {
		return nil, errNotImplemented
	}
	actor, ok := ActorFrom(ctx)
	if !ok {
		return nil, errors.New("submit ticket: no actor in context")
	}
	// The key is validated before the body is read: it is the second check of 04 section 2.1.
	if _, err := ticket.ParseIdempotencyKey(req.Params.IdempotencyKey); err != nil {
		return nil, err
	}

	parsed, err := readSubmitBody(req.Body)
	if err != nil {
		return nil, err
	}
	out, err := s.submit.Execute(ctx, submitticket.Input{
		Actor:          actor,
		IdempotencyKey: req.Params.IdempotencyKey,
		CustomerID:     *parsed.ticket.CustomerID,
		Channel:        *parsed.ticket.Channel,
		Subject:        deref(parsed.ticket.Subject),
		Text:           *parsed.ticket.Text,
		Attachments:    parsed.attachments,
	})
	if err != nil {
		return nil, err
	}

	resp := gen.SubmitTicket202JSONResponse{Body: gen.TicketAccepted{
		TicketId:    out.TicketID,
		Status:      gen.TicketStatus(out.Status),
		DuplicateOf: out.DuplicateOf,
		CreatedAt:   out.CreatedAt,
	}}
	if out.Replayed {
		replayed := "true"
		resp.Headers.IdempotentReplayed = &replayed
	}
	return resp, nil
}

type submitBody struct {
	ticket      ticketInput
	attachments []submitticket.AttachmentInput
}

// readSubmitBody reads every part of the multipart body. Attachments beyond the sixth are counted
// but their bytes are discarded: the use case rejects more than five before it looks at any file.
func readSubmitBody(mr *multipart.Reader) (submitBody, error) {
	var (
		body    submitBody
		gotPart bool
	)
	for {
		part, err := mr.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return submitBody{}, multipartError(err)
		}
		switch part.FormName() {
		case "ticket":
			if gotPart {
				return submitBody{}, apperr.New(apperr.ValidationFailed, "the ticket part must appear exactly once",
					apperr.Field{Field: "ticket", Code: "duplicate"})
			}
			gotPart = true
			if err := decodeTicketPart(part, &body.ticket); err != nil {
				return submitBody{}, err
			}
		case "attachments":
			att, err := readAttachment(part, len(body.attachments))
			if err != nil {
				return submitBody{}, err
			}
			body.attachments = append(body.attachments, att)
		default:
			if _, err := io.Copy(io.Discard, part); err != nil {
				return submitBody{}, multipartError(err)
			}
		}
	}
	if !gotPart {
		return submitBody{}, apperr.New(apperr.ValidationFailed, "the ticket part is required",
			apperr.Field{Field: "ticket", Code: "required"})
	}
	if err := checkRequired(body.ticket); err != nil {
		return submitBody{}, err
	}
	return body, nil
}

func decodeTicketPart(part *multipart.Part, dst *ticketInput) error {
	if ct := part.Header.Get("Content-Type"); ct != "" {
		mt, _, err := mime.ParseMediaType(ct)
		if err != nil || mt != "application/json" {
			return apperr.New(apperr.UnsupportedContentType, "the ticket part must be application/json")
		}
	}
	data, err := io.ReadAll(io.LimitReader(part, maxTicketPartBytes+1))
	if err != nil {
		return multipartError(err)
	}
	if len(data) > maxTicketPartBytes {
		return apperr.New(apperr.RequestTooLarge, "the ticket part is too large")
	}

	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return jsonError(err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return apperr.New(apperr.InvalidJSON, "the ticket part contains data after the JSON value")
	}
	return nil
}

// jsonError maps decoder errors: unknown fields and wrong types are field errors (422),
// everything else is malformed JSON (400).
func jsonError(err error) error {
	var typeErr *json.UnmarshalTypeError
	switch {
	case errors.As(err, &typeErr) && typeErr.Field != "":
		return apperr.New(apperr.ValidationFailed, "ticket."+typeErr.Field+": must be a string",
			apperr.Field{Field: "ticket." + typeErr.Field, Code: "invalid_type"})
	case strings.HasPrefix(err.Error(), "json: unknown field "):
		name := strings.Trim(strings.TrimPrefix(err.Error(), "json: unknown field "), `"`)
		return apperr.New(apperr.ValidationFailed, "ticket."+name+": unknown field",
			apperr.Field{Field: "ticket." + name, Code: "unknown_field"})
	default:
		return apperr.New(apperr.InvalidJSON, "the ticket part is not valid JSON")
	}
}

func checkRequired(in ticketInput) error {
	var fields []apperr.Field
	if in.CustomerID == nil {
		fields = append(fields, apperr.Field{Field: "ticket.customer_id", Code: "required"})
	}
	if in.Channel == nil {
		fields = append(fields, apperr.Field{Field: "ticket.channel", Code: "required"})
	}
	if in.Text == nil {
		fields = append(fields, apperr.Field{Field: "ticket.text", Code: "required"})
	}
	if len(fields) == 0 {
		return nil
	}
	return apperr.New(apperr.ValidationFailed, "required fields are missing", fields...)
}

// readAttachment reads one file part. A file over the limit is flagged and its rest discarded;
// files beyond the first five are not buffered.
func readAttachment(part *multipart.Part, index int) (submitticket.AttachmentInput, error) {
	att := submitticket.AttachmentInput{
		Filename:          part.FileName(),
		DeclaredMediaType: part.Header.Get("Content-Type"),
	}
	if index >= ticket.MaxAttachments {
		if _, err := io.Copy(io.Discard, part); err != nil {
			return att, multipartError(err)
		}
		return att, nil
	}
	data, err := io.ReadAll(io.LimitReader(part, submitticket.MaxAttachmentBytes+1))
	if err != nil {
		return att, multipartError(err)
	}
	if len(data) > submitticket.MaxAttachmentBytes {
		att.TooLarge = true
		if _, err := io.Copy(io.Discard, part); err != nil {
			return att, multipartError(err)
		}
		data = data[:0]
	}
	att.Data = data
	return att, nil
}

// multipartError keeps size-limit errors (413 by the response error handler) and turns any
// other parsing failure into invalid_json (the closest code of 04 section 3 for a broken body).
func multipartError(err error) error {
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		return err
	}
	return apperr.New(apperr.InvalidJSON, "the multipart body is malformed")
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

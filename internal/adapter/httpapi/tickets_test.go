package httpapi_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/Gwakko/ticket-triage/internal/adapter/httpapi"
	"github.com/Gwakko/ticket-triage/internal/domain/apperr"
	"github.com/Gwakko/ticket-triage/internal/domain/ticket"
	"github.com/Gwakko/ticket-triage/internal/usecase/submitticket"
)

type fakeSubmitter struct {
	got submitticket.Input
	out submitticket.Output
	err error
}

func (f *fakeSubmitter) Execute(_ context.Context, in submitticket.Input) (submitticket.Output, error) {
	f.got = in
	return f.out, f.err
}

func submitHandler(f *fakeSubmitter) http.Handler {
	return httpapi.NewHandler(httpapi.Deps{Logger: discardLogger(), IDs: fixedIDs{}, Keys: testKeys(), Submit: f})
}

func multipartBody(t *testing.T, ticketJSON string, files map[string][]byte, order []string) (*bytes.Buffer, string) {
	t.Helper()
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	h := textproto.MIMEHeader{}
	h.Set("Content-Disposition", `form-data; name="ticket"`)
	h.Set("Content-Type", "application/json")
	pw, err := w.CreatePart(h)
	require.NoError(t, err)
	_, _ = pw.Write([]byte(ticketJSON))
	for _, name := range order {
		fh := textproto.MIMEHeader{}
		fh.Set("Content-Disposition", fmt.Sprintf(`form-data; name="attachments"; filename=%q`, name))
		fh.Set("Content-Type", "image/png")
		fw, err := w.CreatePart(fh)
		require.NoError(t, err)
		_, _ = fw.Write(files[name])
	}
	require.NoError(t, w.Close())
	return &buf, w.FormDataContentType()
}

func TestSubmitHandler_PassesTheRequestToTheUseCaseAndRendersTheReplayHeader(t *testing.T) {
	id := uuid.MustParse("0193a1d2-7c4e-7b8a-9f00-2c1e5a6b7d80")
	created := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
	f := &fakeSubmitter{out: submitticket.Output{TicketID: id, Status: ticket.StatusProcessing, CreatedAt: created, Replayed: true}}
	body, ct := multipartBody(t, `{"customer_id":"c-1","channel":"chat","subject":"S","text":"T"}`,
		map[string][]byte{"a.png": []byte("one"), "b.png": []byte("two")}, []string{"a.png", "b.png"})

	rec := do(submitHandler(f), http.MethodPost, "/v1/tickets", intakeToken,
		map[string]string{"Content-Type": ct, "Idempotency-Key": "key-00000001"}, body)

	require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
	require.Equal(t, "true", rec.Header().Get("Idempotent-Replayed"))
	var got map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
	require.Equal(t, map[string]any{
		"ticket_id": id.String(), "status": "processing", "duplicate_of": nil, "created_at": "2026-12-03T10:00:00Z",
	}, got)

	require.Equal(t, "svc-intake", f.got.Actor.KeyName)
	require.Equal(t, "key-00000001", f.got.IdempotencyKey)
	require.Equal(t, "c-1", f.got.CustomerID)
	require.Equal(t, "chat", f.got.Channel)
	require.Equal(t, "S", f.got.Subject)
	require.Equal(t, "T", f.got.Text)
	require.Len(t, f.got.Attachments, 2)
	require.Equal(t, "a.png", f.got.Attachments[0].Filename)
	require.Equal(t, "image/png", f.got.Attachments[0].DeclaredMediaType)
	require.Equal(t, []byte("two"), f.got.Attachments[1].Data)
}

func TestSubmitHandler_FirstAcceptanceHasNoReplayHeaderAndKeepsDuplicateOf(t *testing.T) {
	dup := uuid.MustParse("0193a1d2-7c4e-7b8a-9f00-2c1e5a6b7d81")
	f := &fakeSubmitter{out: submitticket.Output{TicketID: uuid.New(), Status: ticket.StatusQueued, DuplicateOf: &dup}}
	body, ct := multipartBody(t, `{"customer_id":"c-1","channel":"chat","text":"T"}`, nil, nil)

	rec := do(submitHandler(f), http.MethodPost, "/v1/tickets", intakeToken,
		map[string]string{"Content-Type": ct, "Idempotency-Key": "key-00000001"}, body)
	require.Equal(t, http.StatusAccepted, rec.Code)
	_, present := rec.Header()["Idempotent-Replayed"]
	require.False(t, present)
	require.Contains(t, rec.Body.String(), dup.String())
	require.Empty(t, f.got.Subject, "an absent subject is an empty string")
}

func TestSubmitHandler_FlagsFilesOverTheLimitAndSkipsBytesBeyondTheFifth(t *testing.T) {
	f := &fakeSubmitter{err: apperr.New(apperr.TooManyAttachments, "x")}
	files := map[string][]byte{}
	var order []string
	for i := 0; i < 7; i++ {
		name := fmt.Sprintf("%d.png", i)
		files[name] = []byte("data")
		order = append(order, name)
	}
	files["0.png"] = bytes.Repeat([]byte{1}, submitticket.MaxAttachmentBytes+10)
	body, ct := multipartBody(t, `{"customer_id":"c-1","channel":"chat","text":"T"}`, files, order)

	rec := do(submitHandler(f), http.MethodPost, "/v1/tickets", intakeToken,
		map[string]string{"Content-Type": ct, "Idempotency-Key": "key-00000001"}, body)
	require.Equal(t, http.StatusUnprocessableEntity, rec.Code)
	require.Len(t, f.got.Attachments, 7)
	require.True(t, f.got.Attachments[0].TooLarge)
	require.Empty(t, f.got.Attachments[0].Data)
	require.Equal(t, []byte("data"), f.got.Attachments[4].Data)
	require.Empty(t, f.got.Attachments[5].Data, "bytes beyond the fifth file are not buffered")
}

func TestSubmitHandler_MapsUseCaseErrors(t *testing.T) {
	tests := []struct {
		name   string
		err    error
		status int
		code   string
	}{
		{"reused", apperr.New(apperr.IdempotencyKeyReused, "m"), http.StatusUnprocessableEntity, "idempotency_key_reused"},
		{"storage", apperr.New(apperr.StorageUnavailable, "m"), http.StatusServiceUnavailable, "storage_unavailable"},
		{"db", apperr.New(apperr.DBUnavailable, "m"), http.StatusServiceUnavailable, "db_unavailable"},
		{"domain code outside the catalogue", apperr.New(apperr.InvalidStateTransition, "m"), http.StatusInternalServerError, "internal_error"},
		{"unknown error", fmt.Errorf("secret detail"), http.StatusInternalServerError, "internal_error"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			body, ct := multipartBody(t, `{"customer_id":"c-1","channel":"chat","text":"T"}`, nil, nil)
			rec := do(submitHandler(&fakeSubmitter{err: tt.err}), http.MethodPost, "/v1/tickets", intakeToken,
				map[string]string{"Content-Type": ct, "Idempotency-Key": "key-00000001"}, body)
			require.Equal(t, tt.status, rec.Code)
			p := decodeProblem(t, rec)
			require.Equal(t, tt.code, p.Code)
			require.NotContains(t, rec.Body.String(), "secret detail", "internal details never reach the client")
		})
	}
}

func TestSubmitHandler_InvalidKeyDoesNotReachTheUseCase(t *testing.T) {
	f := &fakeSubmitter{}
	body, ct := multipartBody(t, `{"customer_id":"c-1","channel":"chat","text":"T"}`, nil, nil)
	rec := do(submitHandler(f), http.MethodPost, "/v1/tickets", intakeToken,
		map[string]string{"Content-Type": ct, "Idempotency-Key": "short"}, body)
	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Equal(t, "invalid_idempotency_key", decodeProblem(t, rec).Code)
	require.Empty(t, f.got.IdempotencyKey)
}

func TestSubmitHandler_NonMultipartBodyIs415(t *testing.T) {
	rec := do(submitHandler(&fakeSubmitter{}), http.MethodPost, "/v1/tickets", intakeToken,
		map[string]string{"Content-Type": "application/json", "Idempotency-Key": "key-00000001"}, strings.NewReader("{}"))
	require.Equal(t, http.StatusUnsupportedMediaType, rec.Code)
	require.Equal(t, "unsupported_content_type", decodeProblem(t, rec).Code)
}

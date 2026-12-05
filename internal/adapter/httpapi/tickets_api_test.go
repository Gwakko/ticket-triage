//go:build integration

package httpapi_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"image"
	"image/jpeg"
	"image/png"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	blobfs "github.com/Gwakko/ticket-triage/internal/adapter/blobstore/fs"
	"github.com/Gwakko/ticket-triage/internal/adapter/httpapi"
	"github.com/Gwakko/ticket-triage/internal/adapter/idgen"
	"github.com/Gwakko/ticket-triage/internal/adapter/imaging"
	"github.com/Gwakko/ticket-triage/internal/adapter/postgres"
	"github.com/Gwakko/ticket-triage/internal/app"
	"github.com/Gwakko/ticket-triage/internal/config"
	"github.com/Gwakko/ticket-triage/internal/testkit"
	"github.com/Gwakko/ticket-triage/internal/usecase/cancelticket"
	"github.com/Gwakko/ticket-triage/internal/usecase/getattachment"
	"github.com/Gwakko/ticket-triage/internal/usecase/getreview"
	"github.com/Gwakko/ticket-triage/internal/usecase/getrouting"
	"github.com/Gwakko/ticket-triage/internal/usecase/getticket"
	"github.com/Gwakko/ticket-triage/internal/usecase/listaudit"
	"github.com/Gwakko/ticket-triage/internal/usecase/listreviews"
	"github.com/Gwakko/ticket-triage/internal/usecase/port"
	"github.com/Gwakko/ticket-triage/internal/usecase/resolvereview"
	"github.com/Gwakko/ticket-triage/internal/usecase/submitticket"
)

func TestMain(m *testing.M) { testkit.Main(m) }

const (
	otherIntakeToken = "test-other-intake-token"
	idemKey          = "key-00000001"
)

type env struct {
	h       http.Handler
	pool    *pgxpool.Pool
	url     string
	clock   *testkit.FakeClock
	blobDir string
	// routingFile is the file of config/ the worker and the routing endpoint use.
	routingFile string
}

func newEnv(t *testing.T) *env { return newEnvRouting(t, "routing.fake.json") }

// newEnvRouting builds the API on a fresh database and the routing file of config/.
func newEnvRouting(t *testing.T, routingFile string) *env {
	t.Helper()
	url := testkit.NewDBURL(t)
	pool, err := pgxpool.New(context.Background(), url)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	dir := t.TempDir()
	blobs, err := blobfs.New(dir)
	require.NoError(t, err)
	clock := testkit.NewFakeClock(time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC))
	uc := submitticket.New(submitticket.Deps{
		Tx: postgres.NewStore(pool), Blobs: blobs, Images: imaging.Inspector{}, Clock: clock, IDs: idgen.UUIDv7{},
		Config: submitticket.Config{MaxProcessing: 2 * time.Hour, JobMaxAttempts: 5},
	})
	keys := append(testKeys(), httpapi.APIKey{Name: "svc-intake-b", Role: port.RoleIntake, SHA256: sha256.Sum256([]byte(otherIntakeToken))})
	store := postgres.NewStore(pool)
	root := filepath.Join("..", "..", "..", "config")
	rc, err := app.LoadRouting(config.Config{RoutingFile: filepath.Join(root, routingFile)})
	require.NoError(t, err)
	pc, err := app.LoadPolicy(config.Config{PolicyFile: filepath.Join(root, "policy.json")})
	require.NoError(t, err)
	h := httpapi.NewHandler(httpapi.Deps{
		Logger: discardLogger(), IDs: idgen.UUIDv7{}, Keys: keys, Submit: uc,
		Get:           getticket.New(getticket.Deps{Tx: store}),
		Cancel:        cancelticket.New(cancelticket.Deps{Tx: store, Clock: clock, IDs: idgen.UUIDv7{}}),
		ListReviews:   listreviews.New(listreviews.Deps{Tx: store}),
		GetReview:     getreview.New(getreview.Deps{Tx: store}),
		ResolveReview: resolvereview.New(resolvereview.Deps{Tx: store, Clock: clock, IDs: idgen.UUIDv7{}}),
		GetAttachment: getattachment.New(getattachment.Deps{Tx: store, Blobs: blobs, Clock: clock}),
		ListAudit:     listaudit.New(listaudit.Deps{Tx: store}),
		GetRouting:    getrouting.New(getrouting.Deps{Tx: store, Clock: clock, Routing: rc, Policy: pc, LoadedAt: clock.Now()}),
		Ready:         func(ctx context.Context) error { return pool.Ping(ctx) },
	})
	return &env{h: h, pool: pool, url: url, clock: clock, blobDir: dir, routingFile: routingFile}
}

// multipartPart describes one part of a submit request.
type multipartPart struct {
	name        string
	filename    string
	contentType string
	data        []byte
}

func ticketPart(v any) multipartPart {
	var data []byte
	switch x := v.(type) {
	case string:
		data = []byte(x)
	default:
		var err error
		data, err = json.Marshal(v)
		if err != nil {
			panic(err)
		}
	}
	return multipartPart{name: "ticket", contentType: "application/json", data: data}
}

func filePart(filename, contentType string, data []byte) multipartPart {
	return multipartPart{name: "attachments", filename: filename, contentType: contentType, data: data}
}

func validTicket(text string) map[string]any {
	return map[string]any{"customer_id": "cust-1", "channel": "email", "subject": "Order", "text": text}
}

func buildMultipart(t *testing.T, parts ...multipartPart) (body []byte, contentType string) {
	t.Helper()
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	for _, p := range parts {
		h := textproto.MIMEHeader{}
		disp := fmt.Sprintf(`form-data; name=%q`, p.name)
		if p.filename != "" {
			disp += fmt.Sprintf(`; filename=%q`, p.filename)
		}
		h.Set("Content-Disposition", disp)
		if p.contentType != "" {
			h.Set("Content-Type", p.contentType)
		}
		pw, err := w.CreatePart(h)
		require.NoError(t, err)
		_, err = pw.Write(p.data)
		require.NoError(t, err)
	}
	require.NoError(t, w.Close())
	return buf.Bytes(), w.FormDataContentType()
}

func (e *env) submit(t *testing.T, token, key string, parts ...multipartPart) *httptest.ResponseRecorder {
	t.Helper()
	body, ct := buildMultipart(t, parts...)
	headers := map[string]string{"Content-Type": ct}
	if key != "" {
		headers["Idempotency-Key"] = key
	}
	return do(e.h, http.MethodPost, "/v1/tickets", token, headers, bytes.NewReader(body))
}

type accepted struct {
	TicketID    uuid.UUID  `json:"ticket_id"`
	Status      string     `json:"status"`
	DuplicateOf *uuid.UUID `json:"duplicate_of"`
	CreatedAt   time.Time  `json:"created_at"`
}

func decodeAccepted(t *testing.T, rec *httptest.ResponseRecorder) accepted {
	t.Helper()
	require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
	require.Contains(t, rec.Header().Get("Content-Type"), "application/json")
	var a accepted
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &a))
	return a
}

type problemWithFields struct {
	Code   string `json:"code"`
	Status int    `json:"status"`
	Fields []struct {
		Field string `json:"field"`
		Code  string `json:"code"`
	} `json:"fields"`
}

func decodeFields(t *testing.T, rec *httptest.ResponseRecorder) problemWithFields {
	t.Helper()
	decodeProblem(t, rec) // content type, status echo, request id
	var p problemWithFields
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &p))
	return p
}

func (e *env) count(t *testing.T, query string, args ...any) int {
	t.Helper()
	var n int
	require.NoError(t, e.pool.QueryRow(context.Background(), query, args...).Scan(&n))
	return n
}

func pngBytes(t *testing.T, w, h int) []byte {
	t.Helper()
	var b bytes.Buffer
	require.NoError(t, png.Encode(&b, image.NewGray(image.Rect(0, 0, w, h))))
	return b.Bytes()
}

func jpegBytes(t *testing.T, w, h int) []byte {
	t.Helper()
	var b bytes.Buffer
	require.NoError(t, jpeg.Encode(&b, image.NewGray(image.Rect(0, 0, w, h)), nil))
	return b.Bytes()
}

// Covers: EC-01
func TestSubmitAPI_ReplayReturnsTheSameTicketAndCreatesNoSecondJob(t *testing.T) {
	e := newEnv(t)
	parts := []multipartPart{ticketPart(validTicket("Where is my order?")), filePart("a.png", "image/png", pngBytes(t, 20, 20))}

	first := e.submit(t, intakeToken, idemKey, parts...)
	a := decodeAccepted(t, first)
	require.Equal(t, "queued", a.Status)
	require.Nil(t, a.DuplicateOf)
	require.Empty(t, first.Header().Get("Idempotent-Replayed"))
	require.Equal(t, uuid.Version(7), a.TicketID.Version())

	second := e.submit(t, intakeToken, idemKey, parts...)
	b := decodeAccepted(t, second)
	require.Equal(t, "true", second.Header().Get("Idempotent-Replayed"))
	require.Equal(t, a.TicketID, b.TicketID)
	require.Equal(t, a.CreatedAt, b.CreatedAt)

	require.Equal(t, 1, e.count(t, `SELECT count(*) FROM tickets`))
	require.Equal(t, 1, e.count(t, `SELECT count(*) FROM jobs`))
	require.Equal(t, 1, e.count(t, `SELECT count(*) FROM outbox`))
	entries, err := os.ReadDir(filepath.Join(e.blobDir, "original"))
	require.NoError(t, err)
	require.Len(t, entries, 1, "the files of the replay were removed")
}

// Covers: EC-02
func TestSubmitAPI_SameKeyDifferentContentIs422(t *testing.T) {
	e := newEnv(t)
	decodeAccepted(t, e.submit(t, intakeToken, idemKey, ticketPart(validTicket("first"))))

	rec := e.submit(t, intakeToken, idemKey, ticketPart(validTicket("second")))
	require.Equal(t, http.StatusUnprocessableEntity, rec.Code)
	require.Equal(t, "idempotency_key_reused", decodeProblem(t, rec).Code)
	require.Equal(t, 1, e.count(t, `SELECT count(*) FROM tickets`))
	require.Equal(t, 1, e.count(t, `SELECT count(*) FROM jobs`))
}

// Covers: EC-04
func TestSubmitAPI_SameKeyFromDifferentAPIKeysCreatesTwoTickets(t *testing.T) {
	e := newEnv(t)
	body := ticketPart(validTicket("hello"))
	a := decodeAccepted(t, e.submit(t, intakeToken, "k-00000001", body))
	rec := e.submit(t, otherIntakeToken, "k-00000001", body)
	b := decodeAccepted(t, rec)

	require.NotEqual(t, a.TicketID, b.TicketID)
	require.Empty(t, rec.Header().Get("Idempotent-Replayed"))
	require.Equal(t, 2, e.count(t, `SELECT count(*) FROM tickets`))
	require.Equal(t, 1, e.count(t, `SELECT count(*) FROM tickets WHERE submitted_by = 'svc-intake'`))
	require.Equal(t, 1, e.count(t, `SELECT count(*) FROM tickets WHERE submitted_by = 'svc-intake-b'`))
}

// Covers: EC-08
func TestSubmitAPI_EmptyTicketIs422(t *testing.T) {
	e := newEnv(t)
	for name, text := range map[string]string{"empty": "", "blank": " \n\t "} {
		t.Run(name, func(t *testing.T) {
			rec := e.submit(t, intakeToken, idemKey, ticketPart(validTicket(text)))
			require.Equal(t, http.StatusUnprocessableEntity, rec.Code)
			require.Equal(t, "empty_ticket", decodeProblem(t, rec).Code)
		})
	}
	require.Zero(t, e.count(t, `SELECT count(*) FROM tickets`))
}

func TestSubmitAPI_BlankTextWithAnAttachmentIsAccepted(t *testing.T) {
	e := newEnv(t)
	rec := e.submit(t, intakeToken, idemKey, ticketPart(validTicket(" \n\n ")), filePart("a.png", "image/png", pngBytes(t, 20, 20)))
	decodeAccepted(t, rec)
	require.Equal(t, 1, e.count(t, `SELECT count(*) FROM tickets WHERE attachment_count = 1`))
}

// Covers: EC-10
func TestSubmitAPI_TextLengthBoundaryCountsRunes(t *testing.T) {
	e := newEnv(t)
	atLimit := strings.Repeat("я", 50000)
	decodeAccepted(t, e.submit(t, intakeToken, "key-limit-0001", ticketPart(validTicket(atLimit))))

	rec := e.submit(t, intakeToken, "key-limit-0002", ticketPart(validTicket(atLimit+"я")))
	require.Equal(t, http.StatusUnprocessableEntity, rec.Code)
	require.Equal(t, "text_too_long", decodeProblem(t, rec).Code)
	require.Equal(t, 1, e.count(t, `SELECT count(*) FROM tickets`))
}

// Covers: EC-13
func TestSubmitAPI_UnknownFieldIs422WithFieldPath(t *testing.T) {
	e := newEnv(t)
	in := validTicket("hello")
	in["priority"] = "high"
	rec := e.submit(t, intakeToken, idemKey, ticketPart(in))

	require.Equal(t, http.StatusUnprocessableEntity, rec.Code)
	p := decodeFields(t, rec)
	require.Equal(t, "validation_failed", p.Code)
	require.Len(t, p.Fields, 1)
	require.Equal(t, "ticket.priority", p.Fields[0].Field)
	require.Zero(t, e.count(t, `SELECT count(*) FROM tickets`))
}

// Covers: EC-14
func TestSubmitAPI_IdempotencyKeyIsRequiredAndChecked(t *testing.T) {
	e := newEnv(t)
	part := ticketPart(validTicket("hello"))

	rec := e.submit(t, intakeToken, "", part)
	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Equal(t, "missing_idempotency_key", decodeProblem(t, rec).Code)

	for _, bad := range []string{"abc", strings.Repeat("a", 129), "key with space", "ключ-00000001"} {
		rec = e.submit(t, intakeToken, bad, part)
		require.Equal(t, http.StatusBadRequest, rec.Code, bad)
		require.Equal(t, "invalid_idempotency_key", decodeProblem(t, rec).Code, bad)
	}
	for _, good := range []string{"abcdefgh", strings.Repeat("a", 128), "A.b_c:d-1234"} {
		decodeAccepted(t, e.submit(t, intakeToken, good, part))
	}
}

func TestSubmitAPI_KeyIsCheckedBeforeTheTicketPart(t *testing.T) {
	e := newEnv(t)
	rec := e.submit(t, intakeToken, "abc", ticketPart("{not json"))
	require.Equal(t, "invalid_idempotency_key", decodeProblem(t, rec).Code)
}

// Covers: EC-15
func TestSubmitAPI_InvalidFieldsAreAllReported(t *testing.T) {
	e := newEnv(t)
	in := validTicket("hello")
	in["channel"] = "fax"
	in["customer_id"] = "bad id"
	rec := e.submit(t, intakeToken, idemKey, ticketPart(in))

	require.Equal(t, http.StatusUnprocessableEntity, rec.Code)
	p := decodeFields(t, rec)
	require.Equal(t, "validation_failed", p.Code)
	got := map[string]string{}
	for _, f := range p.Fields {
		got[f.Field] = f.Code
	}
	require.Equal(t, map[string]string{"ticket.channel": "invalid_enum", "ticket.customer_id": "invalid_format"}, got)
}

func TestSubmitAPI_MissingRequiredFieldsAndWrongTypes(t *testing.T) {
	e := newEnv(t)
	rec := e.submit(t, intakeToken, idemKey, ticketPart(map[string]any{"channel": "email"}))
	require.Equal(t, http.StatusUnprocessableEntity, rec.Code)
	p := decodeFields(t, rec)
	require.Equal(t, "validation_failed", p.Code)
	var names []string
	for _, f := range p.Fields {
		names = append(names, f.Field)
		require.Equal(t, "required", f.Code)
	}
	require.ElementsMatch(t, []string{"ticket.customer_id", "ticket.text"}, names)

	rec = e.submit(t, intakeToken, idemKey, ticketPart(`{"customer_id":"c","channel":"email","text":42}`))
	require.Equal(t, http.StatusUnprocessableEntity, rec.Code)
	p = decodeFields(t, rec)
	require.Equal(t, "ticket.text", p.Fields[0].Field)
	require.Equal(t, "invalid_type", p.Fields[0].Code)
}

func TestSubmitAPI_SubjectTooLongIsAFieldError(t *testing.T) {
	e := newEnv(t)
	in := validTicket("hello")
	in["subject"] = strings.Repeat("x", 201)
	rec := e.submit(t, intakeToken, idemKey, ticketPart(in))
	require.Equal(t, http.StatusUnprocessableEntity, rec.Code)
	require.Equal(t, "ticket.subject", decodeFields(t, rec).Fields[0].Field)
}

func TestSubmitAPI_MalformedTicketPartIs400(t *testing.T) {
	e := newEnv(t)
	for name, raw := range map[string]string{
		"not json":       "{not json",
		"truncated":      `{"customer_id":"c"`,
		"trailing data":  `{"customer_id":"c","channel":"email","text":"x"} {}`,
		"not an object":  `[1,2]`,
		"empty document": ``,
	} {
		t.Run(name, func(t *testing.T) {
			rec := e.submit(t, intakeToken, idemKey, ticketPart(raw))
			require.Equal(t, http.StatusBadRequest, rec.Code)
			require.Equal(t, "invalid_json", decodeProblem(t, rec).Code)
		})
	}
}

func TestSubmitAPI_TicketPartMustBePresentOnceAndJSON(t *testing.T) {
	e := newEnv(t)

	rec := e.submit(t, intakeToken, idemKey, filePart("a.png", "image/png", pngBytes(t, 20, 20)))
	require.Equal(t, http.StatusUnprocessableEntity, rec.Code)
	require.Equal(t, "ticket", decodeFields(t, rec).Fields[0].Field)

	part := ticketPart(validTicket("x"))
	rec = e.submit(t, intakeToken, idemKey, part, part)
	require.Equal(t, http.StatusUnprocessableEntity, rec.Code)

	part.contentType = "text/plain"
	rec = e.submit(t, intakeToken, idemKey, part)
	require.Equal(t, http.StatusUnsupportedMediaType, rec.Code)
	require.Equal(t, "unsupported_content_type", decodeProblem(t, rec).Code)
}

func TestSubmitAPI_NonMultipartContentTypeIs415(t *testing.T) {
	e := newEnv(t)
	for _, ct := range []string{"application/json", "text/plain", "multipart/form-data"} {
		rec := do(e.h, http.MethodPost, "/v1/tickets", intakeToken,
			map[string]string{"Content-Type": ct, "Idempotency-Key": idemKey}, strings.NewReader(`{"text":"x"}`))
		require.Equal(t, http.StatusUnsupportedMediaType, rec.Code, ct)
		require.Equal(t, "unsupported_content_type", decodeProblem(t, rec).Code, ct)
	}
}

func TestSubmitAPI_RequestOver26MiBIs413(t *testing.T) {
	e := newEnv(t)
	body, ct := buildMultipart(t, ticketPart(validTicket("x")), filePart("a.bin", "image/png", bytes.Repeat([]byte{1}, httpapi.MaxRequestBytes)))
	rec := do(e.h, http.MethodPost, "/v1/tickets", intakeToken,
		map[string]string{"Content-Type": ct, "Idempotency-Key": idemKey}, bytes.NewReader(body))
	require.Equal(t, http.StatusRequestEntityTooLarge, rec.Code)
	require.Equal(t, "request_too_large", decodeProblem(t, rec).Code)
}

// Covers: EC-34
func TestSubmitAPI_AttachmentOver10MiBIs413(t *testing.T) {
	e := newEnv(t)
	big := append([]byte("\x89PNG\r\n\x1a\n"), make([]byte, 12<<20)...)
	rec := e.submit(t, intakeToken, idemKey, ticketPart(validTicket("x")), filePart("big.png", "image/png", big))

	require.Equal(t, http.StatusRequestEntityTooLarge, rec.Code)
	p := decodeFields(t, rec)
	require.Equal(t, "attachment_too_large", p.Code)
	require.Equal(t, "attachments[0]", p.Fields[0].Field)
	require.Zero(t, e.count(t, `SELECT count(*) FROM tickets`))
}

func TestSubmitAPI_AttachmentAtExactly10MiBIsNotTooLarge(t *testing.T) {
	e := newEnv(t)
	// A valid PNG header followed by padding up to exactly 10 MiB: the size check passes, the file is a PNG.
	data := append(pngBytes(t, 20, 20), make([]byte, 10<<20)...)[:10<<20]
	decodeAccepted(t, e.submit(t, intakeToken, idemKey, ticketPart(validTicket("x")), filePart("edge.png", "image/png", data)))
}

// Covers: EC-37
func TestSubmitAPI_UnsupportedFormatsAreRejectedWithTheIndex(t *testing.T) {
	e := newEnv(t)
	samples := map[string][]byte{
		"heic": append([]byte{0, 0, 0, 0x18}, []byte("ftypheic")...),
		"bmp":  append([]byte("BM"), make([]byte, 64)...),
		"pdf":  []byte("%PDF-1.7\n1 0 obj\n"),
		"svg":  []byte(`<svg xmlns="http://www.w3.org/2000/svg"/>`),
	}
	for name, data := range samples {
		t.Run(name, func(t *testing.T) {
			rec := e.submit(t, intakeToken, idemKey, ticketPart(validTicket("x")),
				filePart("ok.png", "image/png", pngBytes(t, 20, 20)),
				filePart("photo.jpg", "image/jpeg", data))
			require.Equal(t, http.StatusUnprocessableEntity, rec.Code)
			p := decodeFields(t, rec)
			require.Equal(t, "unsupported_media_type", p.Code)
			require.Equal(t, "attachments[1]", p.Fields[0].Field)
		})
	}
	require.Zero(t, e.count(t, `SELECT count(*) FROM tickets`))
}

// Covers: EC-38
func TestSubmitAPI_DetectedTypeComesFromTheBytesNotTheDeclaredType(t *testing.T) {
	e := newEnv(t)
	a := decodeAccepted(t, e.submit(t, intakeToken, idemKey, ticketPart(validTicket("x")),
		filePart("photo.png", "image/png", jpegBytes(t, 24, 12))))

	var declared, detected string
	var w, h int
	require.NoError(t, e.pool.QueryRow(context.Background(),
		`SELECT declared_media_type, detected_media_type, width, height FROM attachments WHERE ticket_id = $1`, a.TicketID).
		Scan(&declared, &detected, &w, &h))
	require.Equal(t, "image/png", declared)
	require.Equal(t, "image/jpeg", detected)
	require.Equal(t, 24, w)
	require.Equal(t, 12, h)
}

// Covers: EC-41
func TestSubmitAPI_AnimatedWebPIsRejected(t *testing.T) {
	e := newEnv(t)
	// RIFF header, VP8X chunk with the animation flag (bit 1 of the flags byte), canvas 16x16.
	animated := []byte("RIFF\x16\x00\x00\x00WEBPVP8X\x0a\x00\x00\x00\x02\x00\x00\x00\x0f\x00\x00\x0f\x00\x00")
	rec := e.submit(t, intakeToken, idemKey, ticketPart(validTicket("x")), filePart("a.webp", "image/webp", animated))

	require.Equal(t, http.StatusUnprocessableEntity, rec.Code)
	p := decodeFields(t, rec)
	require.Equal(t, "unsupported_media_type", p.Code)
	require.Equal(t, "attachments[0]", p.Fields[0].Field)
}

func TestSubmitAPI_ImageHeaderProblemsMapToTheirCodes(t *testing.T) {
	e := newEnv(t)
	rec := e.submit(t, intakeToken, idemKey, ticketPart(validTicket("x")), filePart("a.png", "image/png", pngBytes(t, 12001, 1)))
	require.Equal(t, http.StatusUnprocessableEntity, rec.Code)
	require.Equal(t, "image_dimensions_exceeded", decodeFields(t, rec).Code)

	rec = e.submit(t, intakeToken, idemKey, ticketPart(validTicket("x")), filePart("a.png", "image/png", pngBytes(t, 20, 20)[:20]))
	require.Equal(t, http.StatusUnprocessableEntity, rec.Code)
	require.Equal(t, "invalid_image", decodeFields(t, rec).Code)
}

// Covers: EC-46
func TestSubmitAPI_SixAttachmentsIs422(t *testing.T) {
	e := newEnv(t)
	parts := []multipartPart{ticketPart(validTicket("x"))}
	for i := 0; i < 6; i++ {
		parts = append(parts, filePart(fmt.Sprintf("%d.png", i), "image/png", pngBytes(t, 20, 20)))
	}
	rec := e.submit(t, intakeToken, idemKey, parts...)
	require.Equal(t, http.StatusUnprocessableEntity, rec.Code)
	require.Equal(t, "too_many_attachments", decodeProblem(t, rec).Code)
	require.Zero(t, e.count(t, `SELECT count(*) FROM tickets`))

	// Five are fine.
	decodeAccepted(t, e.submit(t, intakeToken, "key-five-0001", parts[:6]...))
}

func TestSubmitAPI_ReviewerCannotSubmitAndRequestIDIsReturned(t *testing.T) {
	e := newEnv(t)
	rec := e.submit(t, reviewerToken, idemKey, ticketPart(validTicket("x")))
	require.Equal(t, http.StatusForbidden, rec.Code)

	rec = e.submit(t, intakeToken, idemKey, ticketPart(validTicket("x")))
	require.NotEmpty(t, rec.Header().Get("X-Request-Id"))
}

func TestSubmitAPI_DuplicateByContentIsLinked(t *testing.T) {
	e := newEnv(t)
	first := decodeAccepted(t, e.submit(t, intakeToken, "key-00000001", ticketPart(validTicket("Where is my order?"))))
	second := decodeAccepted(t, e.submit(t, intakeToken, "key-00000002", ticketPart(validTicket("  where is MY order? "))))

	require.NotNil(t, second.DuplicateOf)
	require.Equal(t, first.TicketID, *second.DuplicateOf)
	require.Equal(t, 2, e.count(t, `SELECT count(*) FROM jobs`), "a duplicate is processed like any ticket")
}

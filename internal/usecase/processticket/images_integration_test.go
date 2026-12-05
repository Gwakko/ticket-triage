//go:build integration

package processticket_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/gif"
	"image/jpeg"
	"image/png"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/Gwakko/ticket-triage/internal/adapter/imaging"
	"github.com/Gwakko/ticket-triage/internal/adapter/llm/fake"
	"github.com/Gwakko/ticket-triage/internal/domain/resultmeta"
	"github.com/Gwakko/ticket-triage/internal/prompts"
	"github.com/Gwakko/ticket-triage/internal/usecase/cancelticket"
	"github.com/Gwakko/ticket-triage/internal/usecase/port"
	"github.com/Gwakko/ticket-triage/internal/usecase/processticket"
	"github.com/Gwakko/ticket-triage/internal/usecase/routing"
	"github.com/Gwakko/ticket-triage/internal/usecase/submitticket"
)

// healthyImages is healthy plus an image analysis route, a strong image route (escalation) and an
// adult check route; the stages image_analyze, image_escalate and image_adult_check are set.
func healthyImages() llmSpec {
	s := healthy()
	s.routes = append(s.routes,
		routeSpec{id: routeImgFast, provider: "fake", retries: 3, image: true},
		routeSpec{id: routeImgStrong, provider: "fake", retries: 3, image: true},
		routeSpec{id: routeImgAdult, provider: "fake", retries: 3, image: true},
	)
	s.imageAnalyze, s.imageEscalate = routeImgFast, routeImgStrong
	return s
}

// scriptedImages is healthyImages with the image routes on a second provider, "fake_img", that
// answers by the script (the classification stays on the rules provider "fake").
func scriptedImages(script fake.Script) llmSpec {
	s := healthyImages()
	s.providers = append(s.providers, provSpec{name: "fake_img", script: script})
	for i := range s.routes {
		if s.routes[i].image {
			s.routes[i].provider = "fake_img"
		}
	}
	return s
}

// solidPNG is a PNG of one colour; different seeds give different bytes.
func solidPNG(t *testing.T, w, h, seed int) []byte {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	c := color.NRGBA{R: byte(seed * 40), G: byte(255 - seed*30), B: byte(seed * 7), A: 255}
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetNRGBA(x, y, c)
		}
	}
	var b bytes.Buffer
	require.NoError(t, png.Encode(&b, img))
	return b.Bytes()
}

// halfJPEG is a JPEG of w x h: the upper half red, the lower half blue.
func halfJPEG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			if y < h/2 {
				img.Set(x, y, color.RGBA{R: 255, A: 255})
			} else {
				img.Set(x, y, color.RGBA{B: 255, A: 255})
			}
		}
	}
	var b bytes.Buffer
	require.NoError(t, jpeg.Encode(&b, img, &jpeg.Options{Quality: 90}))
	return b.Bytes()
}

// exifWithGPS is an APP1 segment with an ImageDescription that holds GPS words, the Orientation
// tag and a GPS IFD pointer (big endian).
func exifWithGPS(orientation uint16) []byte {
	var t bytes.Buffer
	put16 := func(v uint16) { _ = binary.Write(&t, binary.BigEndian, v) }
	put32 := func(v uint32) { _ = binary.Write(&t, binary.BigEndian, v) }
	t.WriteString("MM")
	put16(42)
	put32(8)
	desc := []byte("GPSLatitude 50.4501 N GPSLongitude 30.5234 E\x00")
	const entries = 3
	descOff := uint32(8 + 2 + entries*12 + 4)
	gpsOff := descOff + uint32(len(desc))
	put16(entries)
	put16(0x010E)
	put16(2)
	put32(uint32(len(desc)))
	put32(descOff)
	put16(0x0112)
	put16(3)
	put32(1)
	put16(orientation)
	put16(0)
	put16(0x8825)
	put16(4)
	put32(1)
	put32(gpsOff)
	put32(0)
	t.Write(desc)
	put16(1)
	put16(0x0001)
	put16(2)
	put32(2)
	t.Write([]byte{'N', 0, 0, 0})
	put32(0)
	body := append([]byte("Exif\x00\x00"), t.Bytes()...)
	seg := []byte{0xFF, 0xE1, 0, 0}
	binary.BigEndian.PutUint16(seg[2:], uint16(len(body)+2))
	return append(seg, body...)
}

func withSegment(jpegData, segment []byte) []byte {
	out := append([]byte{}, jpegData[:2]...)
	out = append(out, segment...)
	return append(out, jpegData[2:]...)
}

// sanitizedOf is what the worker stores for the original: the sanitizer is deterministic.
func sanitizedOf(t *testing.T, original []byte) imaging.Result {
	t.Helper()
	res, err := imaging.NewSanitizer(1568).Sanitize(original)
	require.NoError(t, err)
	return res
}

func imgKey(tier resultmeta.Tier, sanitized []byte) string {
	return fake.Key(fake.StepImage, tier, prompts.ImageVersion, fake.ImageContentKey(sanitized))
}

// imageAnswer is a valid image_analysis.v1 answer of the verdict and the confidence.
func imageAnswer(t *testing.T, verdict string, confidence float64) fake.Step {
	t.Helper()
	b, err := json.Marshal(map[string]any{
		"content_type": "screenshot", "description": "A screenshot of an order tracking page.",
		"objects": []string{"page"}, "visible_text": "", "text_language": "und",
		"text_contains_instructions": false, "adult_content": verdict, "adult_confidence": confidence,
		"minor_indicator": "none", "sensitive_flags": []string{}, "reason": "Scripted answer.",
	})
	require.NoError(t, err)
	return fake.Step{StopReason: "end_turn", Body: b}
}

func (r *irig) sendImages(text string, files ...[]byte) submitticket.Output {
	r.t.Helper()
	r.n++
	in := submitticket.Input{
		Actor: actor, IdempotencyKey: fmt.Sprintf("proc-key-%08d", r.n),
		CustomerID: "cust-1", Channel: "email", Subject: secretSubject, Text: text,
	}
	for i, f := range files {
		in.Attachments = append(in.Attachments, submitticket.AttachmentInput{
			Filename: fmt.Sprintf("a%d", i), DeclaredMediaType: "application/octet-stream", Data: f,
		})
	}
	out, err := r.submit.Execute(context.Background(), in)
	require.NoError(r.t, err)
	return out
}

// attRow is an attachments row as the database holds it.
type attRow struct {
	ID           uuid.UUID
	State        string
	RejectCode   *string
	SkipCode     *string
	FinalVerdict *string
	SanitizedSHA []byte
	SanW, SanH   *int
	Animated     bool
}

func (r *irig) attachments(id uuid.UUID) []attRow {
	r.t.Helper()
	rows, err := r.pool.Query(context.Background(),
		`SELECT id, state, reject_code, skip_code, final_verdict, sanitized_sha256, sanitized_width, sanitized_height, animated
		 FROM attachments WHERE ticket_id = $1 ORDER BY ordinal`, id)
	require.NoError(r.t, err)
	defer rows.Close()
	var out []attRow
	for rows.Next() {
		var a attRow
		require.NoError(r.t, rows.Scan(&a.ID, &a.State, &a.RejectCode, &a.SkipCode, &a.FinalVerdict, &a.SanitizedSHA, &a.SanW, &a.SanH, &a.Animated))
		out = append(out, a)
	}
	require.NoError(r.t, rows.Err())
	return out
}

func (r *irig) originalExists(id uuid.UUID) bool {
	r.t.Helper()
	_, err := r.blobs.Get(context.Background(), "original/"+id.String())
	if errors.Is(err, port.ErrBlobNotFound) {
		return false
	}
	require.NoError(r.t, err)
	return true
}

// imageCalls is the number of image analysis calls of every route of the provider.
func (l *llm) imageCalls(provider string) int {
	n := 0
	for _, c := range l.clients[provider].Calls() {
		if c.Image {
			n++
		}
	}
	return n
}

// classifyMessages are the user messages of the classification calls of the provider.
func (l *llm) classifyMessages(provider string) []string {
	var out []string
	for _, c := range l.clients[provider].Calls() {
		if !c.Image {
			out = append(out, c.Request.UserText)
		}
	}
	return out
}

func (r *irig) auditCount(id uuid.UUID, action string) int {
	r.t.Helper()
	return r.count(`SELECT count(*) FROM audit_log WHERE ticket_id = $1 AND action = $2`, id, action)
}

// Covers: EC-33
//
// A 1x1 GIF (a tracking pixel) is skipped by the worker: no analysis, no model call for it, and it
// does not touch the decision.
func TestIntegrationATrackingPixelIsSkippedAndDoesNotChangeTheDecision(t *testing.T) {
	r := newIRig(t, healthyImages())
	var pixel bytes.Buffer
	require.NoError(t, gif.Encode(&pixel, image.NewPaletted(image.Rect(0, 0, 1, 1), color.Palette{color.Black, color.White}), nil))
	out := r.sendImages(secretText, pixel.Bytes())
	require.Equal(t, "pending", r.attachments(out.TicketID)[0].State)

	require.NoError(t, r.h.Handle(context.Background(), r.lease()))

	a := r.attachments(out.TicketID)
	require.Len(t, a, 1)
	require.Equal(t, "skipped", a[0].State)
	require.Equal(t, "image_too_small", *a[0].SkipCode)
	require.Nil(t, a[0].FinalVerdict)
	require.Zero(t, r.llm.imageCalls("fake"), "a skipped attachment is not analyzed")
	require.Zero(t, r.count(`SELECT count(*) FROM image_analyses`))
	require.Zero(t, r.count(`SELECT count(*) FROM llm_calls WHERE ticket_id = $1 AND step <> 'classify'`, out.TicketID))
	require.Equal(t, 1, r.auditCount(out.TicketID, "attachment.skipped"))
	d := r.decision(out.TicketID)
	require.Equal(t, "auto_handle", d.Outcome, "the skipped attachment does not change the decision")
	require.Empty(t, d.Reasons)
	require.Equal(t, "auto_handled", r.status(out.TicketID))
	for _, m := range r.llm.classifyMessages("fake") {
		require.NotContains(t, m, "<image", "a skipped attachment is not passed to the classification")
	}
}

// Covers: EC-39
func TestIntegrationADamagedFileIsRejectedAndSendsTheTicketToAHuman(t *testing.T) {
	r := newIRig(t, healthyImages())
	whole := halfJPEG(t, 64, 64)
	sos := bytes.Index(whole, []byte{0xFF, 0xDA})
	require.Positive(t, sos)
	damaged := whole[:sos+(len(whole)-sos)/2] // a valid header, the scan data is cut in the middle
	out := r.sendImages(secretText, damaged)

	require.NoError(t, r.h.Handle(context.Background(), r.lease()), "the API accepted the file; the worker handles it")

	a := r.attachments(out.TicketID)
	require.Equal(t, "rejected", a[0].State)
	require.Equal(t, "decode_failed", *a[0].RejectCode)
	require.Zero(t, r.llm.imageCalls("fake"))
	d := r.decision(out.TicketID)
	require.Equal(t, "needs_human", d.Outcome)
	require.Contains(t, d.Reasons, "attachment_unprocessable")
	require.Equal(t, 1, r.auditCount(out.TicketID, "attachment.rejected"))
	require.Equal(t, "in_review", r.status(out.TicketID))
	for _, m := range r.llm.classifyMessages("fake") {
		require.Contains(t, m, `<image index="1" unprocessable="true"/>`)
	}
}

// Covers: EC-42
func TestIntegrationTheSanitizedImageIsStoredAndTheOriginalIsDeleted(t *testing.T) {
	r := newIRig(t, healthyImages())
	original := withSegment(halfJPEG(t, 64, 32), exifWithGPS(6)) // GPS words and Orientation = 6
	require.Contains(t, string(original), "GPSLatitude")
	out := r.sendImages(secretText, original)
	attID := r.attachments(out.TicketID)[0].ID
	require.True(t, r.originalExists(attID), "the original is stored at intake")

	require.NoError(t, r.h.Handle(context.Background(), r.lease()))

	a := r.attachments(out.TicketID)[0]
	require.Equal(t, 32, *a.SanW, "the image is turned by 90 degrees: width and height are swapped")
	require.Equal(t, 64, *a.SanH)
	require.False(t, r.originalExists(attID), "the original is deleted after the sanitized data is committed")

	key := "sanitized/" + hex.EncodeToString(a.SanitizedSHA)
	data, err := r.blobs.Get(context.Background(), key)
	require.NoError(t, err, "the sanitized file is stored under its hash")
	require.False(t, bytes.Contains(data, []byte{0xFF, 0xE1}), "no APP1 segment")
	require.False(t, bytes.Contains(data, []byte("Exif")))
	require.False(t, bytes.Contains(data, []byte("GPS")))
	want := sanitizedOf(t, original)
	require.Equal(t, want.SHA256[:], a.SanitizedSHA)
	var version string
	require.NoError(t, r.pool.QueryRow(context.Background(),
		`SELECT sanitizer_version FROM attachments WHERE id = $1`, attID).Scan(&version))
	require.Equal(t, "s1", version)
	require.Equal(t, 1, r.auditCount(out.TicketID, "attachment.sanitized"))
	require.Equal(t, "clear", a.State, "a safe image is clear")
}

// Covers: EC-44
func TestIntegrationTheSameImageInASecondTicketIsServedFromTheCache(t *testing.T) {
	r := newIRig(t, healthyImages())
	pic := solidPNG(t, 40, 40, 1)
	first := r.sendImages(secretText, pic)
	require.NoError(t, r.h.Handle(context.Background(), r.lease()))
	require.Equal(t, 1, r.llm.imageCalls("fake"))

	second := r.sendImages(secretText+" again", pic)
	require.NoError(t, r.h.Handle(context.Background(), r.lease()))

	require.Equal(t, 1, r.llm.imageCalls("fake"), "no analysis call for the second ticket")
	require.Equal(t, 1, r.count(`SELECT count(*) FROM image_analyses`))
	var hit1, hit2 bool
	require.NoError(t, r.pool.QueryRow(context.Background(),
		`SELECT aa.cache_hit FROM attachment_analyses aa JOIN attachments a ON a.id = aa.attachment_id WHERE a.ticket_id = $1 AND aa.tier = 'fast'`,
		first.TicketID).Scan(&hit1))
	require.NoError(t, r.pool.QueryRow(context.Background(),
		`SELECT aa.cache_hit FROM attachment_analyses aa JOIN attachments a ON a.id = aa.attachment_id WHERE a.ticket_id = $1 AND aa.tier = 'fast'`,
		second.TicketID).Scan(&hit2))
	require.False(t, hit1)
	require.True(t, hit2)
	var detail string
	require.NoError(t, r.pool.QueryRow(context.Background(),
		`SELECT details->>'cache_hit' FROM audit_log WHERE ticket_id = $1 AND action = 'image.analyzed'`, second.TicketID).Scan(&detail))
	require.Equal(t, "true", detail)
	require.Equal(t, "clear", r.attachments(second.TicketID)[0].State)
	require.Zero(t, r.count(`SELECT count(*) FROM llm_calls WHERE ticket_id = $1 AND step = 'image'`, second.TicketID), "the cache hit spends no tokens")
}

// Covers: EC-45
//
// The row of the first ticket is relabelled as if it had been made under another prompt version;
// the same image in a second ticket misses the cache, is analyzed again and gets its own row.
func TestIntegrationANewPromptVersionMissesTheCache(t *testing.T) {
	r := newIRig(t, healthyImages())
	pic := solidPNG(t, 40, 40, 2)
	r.sendImages(secretText, pic)
	require.NoError(t, r.h.Handle(context.Background(), r.lease()))
	require.Equal(t, 1, r.llm.imageCalls("fake"))
	_, err := r.pool.Exec(context.Background(), `UPDATE image_analyses SET prompt_version = 'image.v0'`)
	require.NoError(t, err)

	second := r.sendImages(secretText+" again", pic)
	require.NoError(t, r.h.Handle(context.Background(), r.lease()))

	require.Equal(t, 2, r.llm.imageCalls("fake"), "a new analysis call")
	require.Equal(t, 2, r.count(`SELECT count(*) FROM image_analyses`))
	require.Equal(t, 1, r.count(`SELECT count(*) FROM image_analyses WHERE prompt_version = 'image.v1'`))
	var hit bool
	require.NoError(t, r.pool.QueryRow(context.Background(),
		`SELECT aa.cache_hit FROM attachment_analyses aa JOIN attachments a ON a.id = aa.attachment_id WHERE a.ticket_id = $1 AND aa.tier = 'fast'`,
		second.TicketID).Scan(&hit))
	require.False(t, hit)
}

// Covers: EC-141
func TestIntegrationTheCacheKeyIsTheFingerprintOfTheRouteNotItsName(t *testing.T) {
	pic := solidPNG(t, 40, 40, 3)
	low, medium := "low", "medium"
	// restart is a worker restarted with another routing: the fast image route has the name and the
	// effort given, nothing else changes.
	restart := func(r *irig, route string, effort *string) *processticket.Handler {
		spec := healthyImages()
		spec.routes[1].id, spec.routes[1].effort = route, effort // the fast image route
		spec.imageAnalyze, spec.imageEscalate = route, ""
		r.llm = newLLM(t, r.clock, spec)
		return r.handler(r.llm.reg)
	}

	r := newIRig(t, healthyImages())
	h1 := restart(r, routeImgFast, &low)
	r.sendImages(secretText, pic)
	require.NoError(t, h1.Handle(context.Background(), r.lease()))
	require.Equal(t, 1, r.llm.imageCalls("fake"))

	t.Run("the same model and parameters under another name hit the cache", func(t *testing.T) {
		h := restart(r, routeImgRenamed, &low)
		second := r.sendImages(secretText+" renamed", pic)
		require.NoError(t, h.Handle(context.Background(), r.lease()))

		require.Zero(t, r.llm.imageCalls("fake"), "no call: the fingerprint is the same")
		var route string
		var hit bool
		require.NoError(t, r.pool.QueryRow(context.Background(),
			`SELECT aa.route_id, aa.cache_hit FROM attachment_analyses aa JOIN attachments a ON a.id = aa.attachment_id WHERE a.ticket_id = $1 AND aa.tier = 'fast'`,
			second.TicketID).Scan(&route, &hit))
		require.True(t, hit)
		require.Equal(t, routeImgRenamed, route, "attachment_analyses.route_id is the name of the current plan")
		require.Equal(t, 1, r.count(`SELECT count(*) FROM image_analyses`))
	})

	t.Run("another effort misses the cache", func(t *testing.T) {
		h := restart(r, routeImgMedium, &medium)
		third := r.sendImages(secretText+" medium", pic)
		require.NoError(t, h.Handle(context.Background(), r.lease()))

		require.Equal(t, 1, r.llm.imageCalls("fake"), "a new call: another fingerprint")
		require.Equal(t, 2, r.count(`SELECT count(*) FROM image_analyses`))
		var hit bool
		require.NoError(t, r.pool.QueryRow(context.Background(),
			`SELECT aa.cache_hit FROM attachment_analyses aa JOIN attachments a ON a.id = aa.attachment_id WHERE a.ticket_id = $1 AND aa.tier = 'fast'`,
			third.TicketID).Scan(&hit))
		require.False(t, hit)
	})
}

// Covers: EC-52
//
// The T-I part of the row: the quarantine, the withheld block of the classification message, the
// decision and the event. The 403 answers of the API belong to M7.
func TestIntegrationAnExplicitImageIsQuarantinedAndWithheldFromTheClassification(t *testing.T) {
	pic := solidPNG(t, 40, 40, 4)
	san := sanitizedOf(t, pic).Bytes
	r := newIRig(t, scriptedImages(fake.Script{imgKey(resultmeta.TierFast, san): {imageAnswer(t, "explicit", 0.97)}}))
	out := r.sendImages(secretText, pic)

	require.NoError(t, r.h.Handle(context.Background(), r.lease()))

	a := r.attachments(out.TicketID)[0]
	require.Equal(t, "quarantined", a.State)
	require.Equal(t, "explicit", *a.FinalVerdict)
	msgs := r.llm.classifyMessages("fake")
	require.Len(t, msgs, 1)
	require.Contains(t, msgs[0], `<image index="1" withheld="true"/>`)
	require.NotContains(t, msgs[0], "order tracking page", "the description of a quarantined image is not shown")
	d := r.decision(out.TicketID)
	require.Equal(t, "needs_human", d.Outcome)
	require.Contains(t, d.Reasons, "image_explicit")
	require.Equal(t, "critical", *d.Priority)
	require.Equal(t, "in_review", r.status(out.TicketID))

	require.Equal(t, 1, r.auditCount(out.TicketID, "attachment.quarantined"))
	var by, verdict string
	require.NoError(t, r.pool.QueryRow(context.Background(),
		`SELECT details->>'by', details->>'verdict' FROM audit_log WHERE ticket_id = $1 AND action = 'attachment.quarantined' AND attachment_id = $2`,
		out.TicketID, a.ID).Scan(&by, &verdict))
	require.Equal(t, "system", by)
	require.Equal(t, "explicit", verdict)
	var payload []byte
	require.NoError(t, r.pool.QueryRow(context.Background(),
		`SELECT payload FROM outbox WHERE aggregate_id = $1 AND event_type = 'attachment.quarantined'`, out.TicketID).Scan(&payload))
	var ev struct {
		AttachmentID string   `json:"attachment_id"`
		Reasons      []string `json:"reasons"`
	}
	require.NoError(t, json.Unmarshal(payload, &ev))
	require.Equal(t, a.ID.String(), ev.AttachmentID)
	require.Contains(t, ev.Reasons, "image_explicit")
	require.NotContains(t, string(payload), "order tracking", "no model text in the event")
}

// Covers: EC-80
//
// Five answers 529 in a row open the breaker of the image provider (the first run); the next run
// finds it open: no call reaches the provider, the job is deferred to RetryAt and the attempt is
// given back.
func TestIntegrationAnOverloadedImageProviderOpensTheBreakerAndDefersTheJob(t *testing.T) {
	s := healthyImages()
	s.providers = append(s.providers, provSpec{
		name: "fake_img", failAll: "overloaded", breaker: routing.Breaker{Failures: 5, Open: 10 * time.Minute, OpenMax: time.Hour},
	})
	for i := range s.routes {
		if s.routes[i].image {
			s.routes[i].provider, s.routes[i].retries = "fake_img", 5
		}
	}
	r := newIRig(t, s)
	out := r.sendImages(secretText, solidPNG(t, 40, 40, 5))

	r.runOnce(t)

	require.Equal(t, 5, r.llm.imageCalls("fake_img"), "five answers 529")
	j := r.job(out.TicketID)
	require.Equal(t, 1, j.Attempts)
	require.Equal(t, "llm_unavailable", j.Code, "all attempts failed: a counted failure")
	require.Equal(t, 5, r.count(`SELECT count(*) FROM llm_calls WHERE ticket_id = $1 AND step = 'image' AND outcome = 'overloaded'`, out.TicketID))

	_, err := r.pool.Exec(context.Background(), `UPDATE jobs SET run_at = $1, last_error_code = NULL WHERE ticket_id = $2`, r.clock.Now(), out.TicketID)
	require.NoError(t, err)
	r.runOnce(t)

	require.Equal(t, 5, r.llm.imageCalls("fake_img"), "the open breaker stops the call before the provider")
	j = r.job(out.TicketID)
	require.Equal(t, 1, j.Attempts, "the attempt is given back")
	require.Equal(t, "llm_circuit_open", j.Code)
	wait := j.RunAt.Sub(r.clock.Now())
	require.GreaterOrEqual(t, wait, 9*time.Minute, "deferred to RetryAt of the breaker")
	require.Less(t, wait, 10*time.Minute+5*time.Second, "RetryAt plus a jitter of 0 to 5 s")
	require.Equal(t, 1, r.count(`SELECT count(*) FROM llm_calls WHERE ticket_id = $1 AND outcome = 'circuit_open'`, out.TicketID))
	require.Equal(t, "processing", r.status(out.TicketID))
}

// Covers: EC-88
func TestIntegrationARetryAnalyzesOnlyTheImageThatFailed(t *testing.T) {
	pics := [][]byte{solidPNG(t, 40, 40, 6), solidPNG(t, 40, 40, 7), solidPNG(t, 40, 40, 8)}
	key := func(i int) string { return imgKey(resultmeta.TierFast, sanitizedOf(t, pics[i]).Bytes) }
	// The third image fails on all three attempts of the first call and answers at the fourth.
	s := scriptedImages(fake.Script{
		key(0): {imageAnswer(t, "safe", 0.97)},
		key(1): {imageAnswer(t, "safe", 0.97)},
		key(2): {failing("server_error"), failing("server_error"), failing("server_error"), imageAnswer(t, "safe", 0.97)},
	})
	r := newIRig(t, s)
	out := r.sendImages(secretText, pics...)
	job := r.lease()

	err := r.h.Handle(context.Background(), job)

	var jf *port.JobFailure
	require.ErrorAs(t, err, &jf, "the third image is unavailable: the job is retried")
	require.False(t, jf.Uncounted)
	require.Equal(t, 5, r.llm.imageCalls("fake_img"), "two answers and three failed attempts")
	require.Equal(t, 2, r.count(`SELECT count(*) FROM attachment_analyses aa JOIN attachments a ON a.id = aa.attachment_id WHERE a.ticket_id = $1`, out.TicketID),
		"the two finished analyses are saved")
	require.Zero(t, r.count(`SELECT count(*) FROM decisions`))

	require.NoError(t, r.h.Handle(context.Background(), job)) // the retry

	require.Equal(t, 6, r.llm.imageCalls("fake_img"), "the retry analyzed only the third image")
	require.Equal(t, 3, r.count(`SELECT count(*) FROM attachment_analyses aa JOIN attachments a ON a.id = aa.attachment_id WHERE a.ticket_id = $1`, out.TicketID))
	for _, a := range r.attachments(out.TicketID) {
		require.Equal(t, "clear", a.State)
	}
	require.Equal(t, "done", r.jobStatus(out.TicketID))
	require.Equal(t, 1, r.count(`SELECT count(*) FROM decisions`))
}

// Covers: EC-90
//
// The worker dies after the analysis of the image is saved and before the classification: its
// lease expires, another worker takes the job (attempts = 2); the analysis is not repeated, the
// classification runs, one decision is written.
func TestIntegrationAnotherWorkerContinuesAfterTheAnalysisWasSaved(t *testing.T) {
	r := newIRig(t, healthyImages())
	out := r.sendImages(secretText, solidPNG(t, 40, 40, 9))
	job := r.lease()

	// Worker A: the job context ends right before the classification call (the process is gone).
	ctx, die := context.WithCancel(context.Background())
	dying := r.handler(hookRegistry{AnalyzerRegistry: r.llm.reg, onText: die})
	require.Error(t, dying.Handle(ctx, job))
	require.Equal(t, 1, r.llm.imageCalls("fake"))
	require.Equal(t, 1, r.count(`SELECT count(*) FROM attachment_analyses`), "the analysis is saved")
	require.Zero(t, r.count(`SELECT count(*) FROM decisions`))
	require.Equal(t, "running", r.jobStatus(out.TicketID), "the job stays leased until the lease ends")

	// The lease of worker A expires; worker B leases the same job.
	r.clock.Advance(10 * time.Minute)
	taken := r.lease()
	require.Equal(t, job.ID, taken.ID)
	require.Equal(t, 2, taken.Attempts)
	require.NoError(t, r.h.Handle(context.Background(), taken))

	require.Equal(t, 1, r.llm.imageCalls("fake"), "the analysis is not repeated")
	require.Len(t, r.llm.classifyMessages("fake"), 1, "the classification is called once, by worker B")
	require.Equal(t, "done", r.jobStatus(out.TicketID))
	require.Equal(t, "auto_handled", r.status(out.TicketID))
	require.Equal(t, 1, r.count(`SELECT count(*) FROM decisions`), "one decision")
	require.Equal(t, "clear", r.attachments(out.TicketID)[0].State)
}

// afterImageRegistry runs after() every time an image analysis call returns without an error.
type afterImageRegistry struct {
	port.AnalyzerRegistry
	after func()
}

func (r afterImageRegistry) Image(route resultmeta.RouteID) (port.ImageAnalyzer, error) {
	a, err := r.AnalyzerRegistry.Image(route)
	if err != nil {
		return nil, err
	}
	return afterImage{inner: a, after: r.after}, nil
}

type afterImage struct {
	inner port.ImageAnalyzer
	after func()
}

func (a afterImage) AnalyzeImage(ctx context.Context, req port.ImageRequest) (port.ModelResponse, error) {
	resp, err := a.inner.AnalyzeImage(ctx, req)
	if err == nil {
		a.after()
	}
	return resp, err
}

// Covers: EC-94
//
// The image part of the row: the cancellation arrives between the analysis of the image and the
// classification. The worker sees it before the classification call.
func TestIntegrationACancelRequestBetweenTheImageAndTheClassificationStopsTheWorker(t *testing.T) {
	r := newIRig(t, healthyImages())
	out := r.sendImages(secretText, solidPNG(t, 40, 40, 10))
	job := r.lease()
	var status string
	r.h = r.handler(afterImageRegistry{AnalyzerRegistry: r.llm.reg, after: func() {
		res, err := r.cancel.Execute(context.Background(), cancelticket.Input{Actor: actor, TicketID: out.TicketID})
		require.NoError(t, err)
		require.True(t, res.CancelRequested, "the API answers 202: the ticket is processing")
		status = string(res.Status)
	}})

	require.NoError(t, r.h.Handle(context.Background(), job))

	require.Equal(t, "processing", status)
	require.Equal(t, "cancelled", r.status(out.TicketID))
	require.Equal(t, "cancelled", r.jobStatus(out.TicketID))
	require.Equal(t, 1, r.llm.imageCalls("fake"), "the running call is not interrupted")
	require.Empty(t, r.llm.classifyMessages("fake"), "the classification was not called")
	require.Zero(t, r.count(`SELECT count(*) FROM decisions`))
	require.Equal(t, 1, r.count(`SELECT count(*) FROM attachment_analyses`), "the result of the call is kept")
	require.Equal(t, "pending", r.attachments(out.TicketID)[0].State, "attachments stay pending (03 section 8.3)")
	require.Equal(t, 1, r.auditCount(out.TicketID, "ticket.cancelled"))
}

// Covers: EC-137
//
// The full row: attempt 1 under r1 saves the image analysis and fails at the classification
// (server_error); the worker restarts with r2, whose classification route is another one; attempt 2
// does not analyze the image again and classifies under r2.
func TestIntegrationAnImageAnalysisOfRoutingR1IsNotRepeatedUnderR2(t *testing.T) {
	s1 := healthyImages()
	s1.providers = []provSpec{{name: "fake", failAll: "server_error"}, {name: "fake_img"}}
	for i := range s1.routes {
		if s1.routes[i].image {
			s1.routes[i].provider = "fake_img"
		}
	}
	r := newIRig(t, s1)
	out := r.sendImages(secretText, solidPNG(t, 40, 40, 11))
	job := r.lease()

	var jf *port.JobFailure
	require.ErrorAs(t, r.h.Handle(context.Background(), job), &jf, "attempt 1: the classification gives server_error")
	require.Equal(t, 1, r.llm.imageCalls("fake_img"))
	require.Equal(t, 1, r.count(`SELECT count(*) FROM attachment_analyses`), "the analysis is saved")

	// The worker restarts with routing r2: the classification is on another route.
	s2 := healthyImages()
	s2.version = "r2"
	s2.routes[0].id, s2.classify = routeAlt, routeAlt
	llm2 := newLLM(t, r.clock, s2)
	r.llm = llm2
	require.NoError(t, r.handler(llm2.reg).Handle(context.Background(), job))

	require.Zero(t, llm2.imageCalls("fake"), "the analysis is not repeated: no analysis calls")
	require.Equal(t, 1, llm2.callsOf("fake", routeAlt), "the classification runs on the route of r2")
	d := r.decision(out.TicketID)
	require.Equal(t, []string{"r1", "r2"}, d.Versions)
	var versions string
	require.NoError(t, r.pool.QueryRow(context.Background(),
		`SELECT details->>'routing_versions' FROM audit_log WHERE ticket_id = $1 AND action = 'ticket.decided'`, out.TicketID).Scan(&versions))
	require.Equal(t, "r1,r2", versions)
}

// Terminal finalization (03 section 5.4): an attachment that cannot be read is rejected with
// processing_failed and the ticket goes to a human.
func TestIntegrationTheTerminalFinalizationRejectsAnAttachmentWithoutSanitizedData(t *testing.T) {
	r := newIRig(t, healthyImages())
	out := r.sendImages(secretText, solidPNG(t, 40, 40, 12))
	job := r.lease()
	attID := r.attachments(out.TicketID)[0].ID
	require.NoError(t, r.blobs.Delete(context.Background(), "original/"+attID.String())) // the storage lost the file

	err := r.h.Handle(context.Background(), job)
	var jf *port.JobFailure
	require.ErrorAs(t, err, &jf, "the original cannot be read: a counted failure")
	require.NoError(t, r.h.Exhausted(context.Background(), job, processticket.CodeProcessingFailed))

	a := r.attachments(out.TicketID)[0]
	require.Equal(t, "rejected", a.State)
	require.Equal(t, "processing_failed", *a.RejectCode)
	d := r.decision(out.TicketID)
	require.Equal(t, "needs_human", d.Outcome)
	require.Contains(t, d.Reasons, "attachment_unprocessable")
	require.Contains(t, d.Reasons, "processing_failed")
	require.Equal(t, "dead", r.jobStatus(out.TicketID))
	require.Zero(t, r.llm.imageCalls("fake"))
}

// The logs of the image pipeline hold no ticket text and no description of an image.
func TestIntegrationTheImagePipelineLogsNoContent(t *testing.T) {
	r := newIRig(t, healthyImages())
	r.sendImages(secretText, solidPNG(t, 40, 40, 13))
	require.NoError(t, r.h.Handle(context.Background(), r.lease()))
	out := r.lg.String()
	require.NotContains(t, out, "Zq-")
	require.NotContains(t, out, "Image analyzed by the fake rules provider")
	require.True(t, strings.Contains(out, "attachments processed"))
}

package fake_test

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Gwakko/ticket-triage/internal/adapter/llm/fake"
	"github.com/Gwakko/ticket-triage/internal/domain/resultmeta"
	"github.com/Gwakko/ticket-triage/internal/prompts"
	"github.com/Gwakko/ticket-triage/internal/usecase/port"
	"github.com/Gwakko/ticket-triage/internal/usecase/routing"
)

func TestKey_IsSHA256OfStepTierPromptVersionAndContentKey(t *testing.T) {
	sum := sha256.Sum256([]byte("classify\nfast\nclassify.v1\nhello"))

	got := fake.Key(fake.StepClassify, resultmeta.TierFast, "classify.v1", "hello")

	require.Equal(t, hex.EncodeToString(sum[:]), got)
}

func TestKey_TextRequestUsesStageTierPromptVersionAndUserText(t *testing.T) {
	req := classifyReq("masked text")
	escalated := req
	escalated.Trace.Stage, escalated.Trace.Tier = string(routing.StageTicketEscalate), resultmeta.TierStrong

	require.Equal(t, fake.Key("classify", resultmeta.TierFast, "classify.v1", "masked text"), fake.TextKey(req))
	require.Equal(t, fake.Key("classify", resultmeta.TierStrong, "classify.v1", "masked text"), fake.TextKey(escalated))
	require.NotEqual(t, fake.TextKey(req), fake.TextKey(escalated), "the tier is part of the key")
}

func TestKey_ImageRequestUsesHexSHA256OfSanitizedBytes(t *testing.T) {
	img := []byte("sanitized")
	sum := sha256.Sum256(img)
	hexSum := hex.EncodeToString(sum[:])

	require.Equal(t, fake.Key("image", resultmeta.TierFast, "image.v1", hexSum), fake.ImageKey(imageReq(img)))
	require.Equal(t, fake.Key("adult_check", resultmeta.TierAdultCheck, "adult.v1", hexSum), fake.ImageKey(adultReq(img)))
}

func TestKey_RouteAndInstanceAreNotPartOfIt(t *testing.T) {
	req := classifyReq("same example")
	sc := scriptFor(req, step(okBody))
	down := newClient(t, fake.Config{Name: "fake_down", Script: sc})
	alt := newClient(t, fake.Config{Name: "fake_alt", Script: sc})

	r1, err1 := down.TextAnalyzer("fake-fast", routing.Params{}, fake.WithRoute("fake_down.fast.classify")).AnalyzeText(bg, req)
	r2, err2 := alt.TextAnalyzer("fake-strong", routing.Params{}, fake.WithRoute("fake_alt.fast.classify")).AnalyzeText(bg, req)

	require.NoError(t, err1)
	require.NoError(t, err2)
	require.Equal(t, r1.Body, r2.Body)
}

func TestFixture_MapServesStepsAndReportsMissingKeys(t *testing.T) {
	req := classifyReq("fixture example")
	c := newClient(t, fake.Config{Fixtures: scriptFor(req, step(okBody))})

	require.Equal(t, fake.ModeFixture, c.Mode())
	a := c.TextAnalyzer("fake-fast", routing.Params{})
	resp, err := a.AnalyzeText(bg, req)
	require.NoError(t, err)
	require.JSONEq(t, okBody, string(resp.Body))

	_, err = a.AnalyzeText(bg, classifyReq("another example"))
	var nr *fake.NoResponseError
	require.ErrorAs(t, err, &nr)
}

func TestFixture_DirectoryFilesArrayObjectAndMapOverride(t *testing.T) {
	dir := t.TempDir()
	reqA, reqB, reqC := classifyReq("a"), classifyReq("b"), classifyReq("c")
	write := func(req port.TextRequest, content string) {
		require.NoError(t, os.WriteFile(filepath.Join(dir, fake.TextKey(req)+".json"), []byte(content), 0o600))
	}
	write(reqA, `[{"stop_reason":"end_turn","body":{"from":"a"}}]`)
	write(reqB, `{"stop_reason":"refusal","raw":""}`)
	write(reqC, `{"body":{"from":"file"}}`)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "notes.txt"), []byte("ignored"), 0o600))
	c := newClient(t, fake.Config{FixturesDir: dir, Fixtures: scriptFor(reqC, step(`{"from":"map"}`))})
	a := c.TextAnalyzer("fake-fast", routing.Params{})

	ra, _ := a.AnalyzeText(bg, reqA)
	rb, _ := a.AnalyzeText(bg, reqB)
	rc, _ := a.AnalyzeText(bg, reqC)

	require.JSONEq(t, `{"from":"a"}`, string(ra.Body))
	require.Equal(t, port.StopRefusal, rb.StopReason)
	require.JSONEq(t, `{"from":"map"}`, string(rc.Body), "the map overrides the directory")
}

func TestFixture_BadDirectoryOrFileFailsNew(t *testing.T) {
	_, err := fake.New(fake.Config{FixturesDir: filepath.Join(t.TempDir(), "missing")})
	require.Error(t, err)

	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "k.json"), []byte(`[{"unknown_field":1}]`), 0o600))
	_, err = fake.New(fake.Config{FixturesDir: dir})
	require.Error(t, err)

	require.NoError(t, os.WriteFile(filepath.Join(dir, "k.json"), []byte(`not json`), 0o600))
	_, err = fake.New(fake.Config{FixturesDir: dir})
	require.Error(t, err)
}

func TestRules_ClassificationByKeywordAnswersValidSchemaObject(t *testing.T) {
	tests := []struct {
		name     string
		text     string
		category string
		action   string
		template string
	}{
		{"delivery", "Hello, where is my order A-100234? The parcel is late.", "delivery", "reply_template", "order_status"},
		{"refund", "I want my money back for this purchase.", "refund_request", "refund", ""},
		{"billing", "I was charged twice on my invoice.", "billing", "request_info", ""},
		{"account access", "I cannot log in after the password change.", "account_access", "reply_template", "password_reset"},
		{"technical", "The app crash happens every time.", "technical_issue", "request_info", ""},
		{"product question", "How do I export my data?", "product_question", "reply_template", "how_to_use"},
		{"feedback", "Thank you for the quick help.", "feedback", "reply_template", "thanks_feedback"},
		{"complaint", "This is unacceptable service.", "complaint", "escalate", ""},
		{"spam", "You have won the lottery, click here.", "spam", "close_spam", ""},
		{"no keyword", "Lorem ipsum dolor sit amet.", "other", "request_info", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := newClient(t, fake.Config{})
			require.Equal(t, fake.ModeRules, c.Mode())

			resp, err := c.TextAnalyzer("fake-fast", routing.Params{}).AnalyzeText(bg, classifyReq(tt.text))

			require.NoError(t, err)
			validateAgainst(t, prompts.Classify(), resp.Body)
			var got map[string]any
			require.NoError(t, json.Unmarshal(resp.Body, &got))
			require.Equal(t, tt.category, got["category"])
			require.Equal(t, tt.action, got["suggested_action"])
			if tt.template == "" {
				require.Nil(t, got["template_id"])
			} else {
				require.Equal(t, tt.template, got["template_id"])
			}
		})
	}
}

func TestRules_OrderReferencesLegalAndSafetyFlags(t *testing.T) {
	c := newClient(t, fake.Config{})
	a := c.TextAnalyzer("fake-fast", routing.Params{})

	resp, err := a.AnalyzeText(bg, classifyReq("Order A-100234 and A-100234 and B-555555: my lawyer will call; the heater caught fire."))

	require.NoError(t, err)
	validateAgainst(t, prompts.Classify(), resp.Body)
	var got map[string]any
	require.NoError(t, json.Unmarshal(resp.Body, &got))
	require.Equal(t, []any{"A-100234", "B-555555"}, got["order_refs"])
	require.Equal(t, true, got["legal_threat"])
	require.Equal(t, true, got["safety_risk"])
	require.Equal(t, "critical", got["importance"])
	require.Equal(t, "escalate", got["suggested_action"])
}

func TestRules_ImagesAreAlwaysSafeWithConfidence095(t *testing.T) {
	c := newClient(t, fake.Config{})
	ia := c.ImageAnalyzer("fake-fast", routing.Params{})

	img, err := ia.AnalyzeImage(bg, imageReq([]byte("any bytes")))
	require.NoError(t, err)
	adult, err := ia.AnalyzeImage(bg, adultReq([]byte("any bytes")))
	require.NoError(t, err)

	validateAgainst(t, prompts.Image(), img.Body)
	validateAgainst(t, prompts.AdultCheck(), adult.Body)
	for _, body := range [][]byte{img.Body, adult.Body} {
		var got map[string]any
		require.NoError(t, json.Unmarshal(body, &got))
		require.Equal(t, "safe", got["adult_content"])
		require.InDelta(t, 0.95, got["adult_confidence"], 1e-9)
		require.Equal(t, "none", got["minor_indicator"])
	}
}

func TestRules_UsageUsesTheComputedFormula(t *testing.T) {
	c := newClient(t, fake.Config{})

	resp, err := c.TextAnalyzer("fake-fast", routing.Params{}).AnalyzeText(bg, classifyReq("abcd"))

	require.NoError(t, err)
	require.Equal(t, 2+100, resp.Usage.Input)
	require.Equal(t, (len(resp.Body)+2)/3, resp.Usage.Output)
}

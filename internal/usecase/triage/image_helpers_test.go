package triage_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"strconv"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/Gwakko/ticket-triage/internal/adapter/llm/fake"
	"github.com/Gwakko/ticket-triage/internal/domain/attachment"
	"github.com/Gwakko/ticket-triage/internal/domain/classification"
	"github.com/Gwakko/ticket-triage/internal/domain/imageanalysis"
	"github.com/Gwakko/ticket-triage/internal/domain/policy"
	"github.com/Gwakko/ticket-triage/internal/domain/resultmeta"
	"github.com/Gwakko/ticket-triage/internal/prompts"
	"github.com/Gwakko/ticket-triage/internal/usecase/port"
	"github.com/Gwakko/ticket-triage/internal/usecase/routing"
	"github.com/Gwakko/ticket-triage/internal/usecase/triage"
	"github.com/Gwakko/ticket-triage/internal/usecase/triage/validate"
)

// Routes of the image tests (the classify routes are routeFast and routeStrong).
const (
	imgFast   = "fake.fast.image"
	imgStrong = "fake.strong.image"
	imgAdult  = "fake.check.image"
	imgAlt    = "fake_alt.fast.image"
)

// syncBuffer is a log sink that the race detector accepts.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// imagePolicy is the policy of 02 section 6 for the routes of the tests.
func imagePolicy() policy.Config {
	auto := policy.Thresholds{Category: 0.85, Action: 0.85, Importance: 0.80}
	approval := policy.Thresholds{Category: 0.70, Action: 0.70, Importance: 0.60}
	text := policy.Route{Kind: policy.RouteText, AutoAllowed: true, Calibration: "fixtures", Auto: auto, Approval: approval}
	image := policy.Route{Kind: policy.RouteImage, Calibration: "fixtures", SafeMinConfidence: 0.90}
	return policy.Config{
		PolicyVersion: "p1",
		AutoLanguages: []classification.LanguageCode{"en", "uk", "ru"},
		Routes: map[resultmeta.RouteID]policy.Route{
			routeFast: text, routeStrong: text,
			imgFast: image, imgStrong: image, imgAdult: image, imgAlt: image,
		},
		EscalationEnabled: true,
		AutoCategories: []classification.Category{
			classification.CategoryDelivery, classification.CategoryAccountAccess,
			classification.CategoryProductQuery, classification.CategoryFeedback,
		},
		HumanCategories: []classification.Category{classification.CategoryOther},
		AutoActions:     []classification.Action{classification.ActionReplyTemplate, classification.ActionRequestInfo},
		ApprovalActions: []classification.Action{classification.ActionRefund, classification.ActionCloseSpam},
		HumanActions:    []classification.Action{classification.ActionEscalate, classification.ActionNone},
		Templates: map[classification.TemplateID][]classification.Category{
			classification.TemplateOrderStatus: {classification.CategoryDelivery},
		},
	}
}

// imageSpec is the default fake routing with the image stages image_analyze and image_escalate on
// the provider "fake"; image_adult_check is off (the route imgAdult exists).
func imageSpec(script fake.Script) spec {
	s := defaultSpec(script)
	s.routes = append(s.routes,
		routeSpec{id: imgFast, provider: "fake", maxTokens: 4096, retries: 3},
		routeSpec{id: imgStrong, provider: "fake", model: "fake-strong", maxTokens: 4096, retries: 3},
		routeSpec{id: imgAdult, provider: "fake", model: "fake-check", maxTokens: 4096, retries: 3},
	)
	s.imageAnalyze, s.imageEscalate = imgFast, imgStrong
	return s
}

// pic is the sanitized bytes of the n-th test image; the fake never decodes them.
func pic(n int) []byte { return []byte("sanitized-image-" + strconv.Itoa(n)) }

// imageKey is the fake response key of an image or adult_check call.
func imageKey(step string, tier resultmeta.Tier, prompt string, data []byte) string {
	return fake.Key(step, tier, prompt, fake.ImageContentKey(data))
}

func fastImageKey(data []byte) string {
	return imageKey(fake.StepImage, resultmeta.TierFast, prompts.ImageVersion, data)
}

func strongImageKey(data []byte) string {
	return imageKey(fake.StepImage, resultmeta.TierStrong, prompts.ImageVersion, data)
}

func adultKey(data []byte) string {
	return imageKey(fake.StepAdultCheck, resultmeta.TierAdultCheck, prompts.AdultVersion, data)
}

// imgBody is a valid image_analysis.v1 answer: a harmless screenshot, safe with 0.97.
func imgBody(t *testing.T, fn func(m map[string]any)) json.RawMessage {
	t.Helper()
	m := map[string]any{
		"content_type": "screenshot", "description": "A screenshot of an order tracking page.",
		"objects": []string{"page"}, "visible_text": "", "text_language": "und",
		"text_contains_instructions": false, "adult_content": "safe", "adult_confidence": 0.97,
		"minor_indicator": "none", "sensitive_flags": []string{}, "reason": "Ordinary screenshot.",
	}
	if fn != nil {
		fn(m)
	}
	b, err := json.Marshal(m)
	require.NoError(t, err)
	return b
}

// imgStep is a response step with an image answer of the verdict and the confidence.
func imgStep(t *testing.T, verdict string, confidence float64) fake.Step {
	return fake.Step{StopReason: "end_turn", Body: imgBody(t, func(m map[string]any) {
		m["adult_content"], m["adult_confidence"] = verdict, confidence
	})}
}

// adultStep is a response step with an adult_check answer.
func adultStep(t *testing.T, verdict string, confidence float64) fake.Step {
	b, err := json.Marshal(map[string]any{
		"adult_content": verdict, "adult_confidence": confidence, "minor_indicator": "none", "reason": "Independent check.",
	})
	require.NoError(t, err)
	return fake.Step{StopReason: "end_turn", Body: b}
}

func refusalStep() fake.Step { return fake.Step{StopReason: "refusal"} }

// att is a pending attachment with the n-th test image (Ordinal n-1).
func att(n int) triage.ImageAttachment { return attBytes(n, pic(n)) }

func attBytes(ordinal1 int, data []byte) triage.ImageAttachment {
	return triage.ImageAttachment{
		ID: uuid.New(), Ordinal: ordinal1 - 1, State: attachment.StatePending,
		SanitizedSHA256: sha256.Sum256(data), SanitizerVersion: "s1", MediaType: attachment.MediaJPEG,
		Width: 64, Height: 64,
		Load: func(context.Context) ([]byte, error) { return data, nil },
	}
}

// analyze runs the image step on the attachments with a roomy budget.
func (h *harness) analyze(atts ...triage.ImageAttachment) (triage.ImageStepResult, error) {
	h.t.Helper()
	return h.img.Analyze(context.Background(), triage.ImageStepInput{
		TicketID: uuid.New(), Attachments: atts, Budget: triage.NewTokenBudget(1_000_000, 0),
	})
}

func (h *harness) mustAnalyze(atts ...triage.ImageAttachment) triage.ImageStepResult {
	h.t.Helper()
	res, err := h.analyze(atts...)
	require.NoError(h.t, err)
	return res
}

// validClassification is a clean classification of the ticket text that auto-handles by itself.
func validClassification(t *testing.T) *classification.Classification {
	t.Helper()
	c, _, fail := validate.Classification(
		port.ModelResponse{Body: []byte(classBody(t, nil)), StopReason: port.StopEndTurn, Provider: "fake"},
		validate.ClassificationContext{MaskedText: subject + "\n" + ticketText},
		resultmeta.ResultMeta{
			Tier: resultmeta.TierFast, RouteID: routeFast, Provider: "fake", ModelID: "fake-fast",
			PromptVersion: prompts.ClassifyVersion, SchemaVersion: prompts.ClassificationSchemaName, RoutingVersion: "r1",
		})
	require.Nil(t, fail)
	return &c
}

// decide runs the policy on a clean classification and the attachments of the result.
func (h *harness) decide(res triage.ImageStepResult) policy.Decision {
	h.t.Helper()
	return policy.Evaluate(policy.Input{Fast: validClassification(h.t), Attachments: res.Facts()}, h.policy)
}

// imageCalls returns every call recorded by the providers, by route.
func (h *harness) imageCalls(provider, route string) []fake.Call { return h.callsOf(provider, route) }

func (h *harness) totalCalls() int {
	n := 0
	for _, c := range h.clients {
		n += len(c.Calls())
	}
	return n
}

// memCache is an in-memory port.ImageAnalysisCache that counts lookups.
type memCache struct {
	mu       sync.Mutex
	analyses map[port.ImageCacheKey]imageanalysis.ImageAnalysis
	checks   map[port.ImageCacheKey]imageanalysis.AdultCheck
	lookups  int
}

func newMemCache() *memCache {
	return &memCache{
		analyses: map[port.ImageCacheKey]imageanalysis.ImageAnalysis{},
		checks:   map[port.ImageCacheKey]imageanalysis.AdultCheck{},
	}
}

func (c *memCache) FindAnalysis(_ context.Context, k port.ImageCacheKey) (imageanalysis.ImageAnalysis, bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.lookups++
	a, ok := c.analyses[k]
	return a, ok, nil
}

func (c *memCache) FindAdultCheck(_ context.Context, k port.ImageCacheKey) (imageanalysis.AdultCheck, bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.lookups++
	a, ok := c.checks[k]
	return a, ok, nil
}

// store keeps a result under the key of its own meta, like the table image_analyses does.
func (c *memCache) store(res triage.ImageLevelResult, sha [32]byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	switch {
	case res.Analysis != nil:
		m := res.Analysis.Meta
		c.analyses[port.ImageCacheKey{SanitizedSHA256: sha, RouteFingerprint: m.RouteFingerprint,
			PromptVersion: m.PromptVersion, SchemaVersion: m.SchemaVersion, SanitizerVersion: m.SanitizerVersion}] = *res.Analysis
	case res.AdultCheck != nil:
		m := res.AdultCheck.Meta
		c.checks[port.ImageCacheKey{SanitizedSHA256: sha, RouteFingerprint: m.RouteFingerprint,
			PromptVersion: m.PromptVersion, SchemaVersion: m.SchemaVersion, SanitizerVersion: m.SanitizerVersion}] = *res.AdultCheck
	}
}

// routeOf is the configured route of the id.
func (h *harness) routeOf(id string) routing.Route { return h.rc.Routes[routing.RouteID(id)] }

// analysisFor is a valid analysis with the description, as the step would build it.
func analysisFor(t *testing.T, route resultmeta.RouteID, tier resultmeta.Tier, description string) imageanalysis.ImageAnalysis {
	t.Helper()
	body := imgBody(t, func(m map[string]any) { m["description"] = description })
	a, _, fail := validate.ImageAnalysis(port.ModelResponse{Body: body, StopReason: port.StopEndTurn, Provider: "fake"}, [32]byte{1},
		imageanalysis.Meta{
			ResultMeta: resultmeta.ResultMeta{
				Tier: tier, RouteID: route, Provider: "fake", ModelID: "fake-alt", PromptVersion: prompts.ImageVersion,
				SchemaVersion: prompts.ImageAnalysisSchemaName, RoutingVersion: "r1",
			},
			SanitizerVersion: "s1",
		})
	require.Nil(t, fail)
	return a
}

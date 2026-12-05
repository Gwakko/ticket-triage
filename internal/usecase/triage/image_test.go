package triage_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Gwakko/ticket-triage/internal/adapter/injection"
	"github.com/Gwakko/ticket-triage/internal/adapter/llm/fake"
	"github.com/Gwakko/ticket-triage/internal/adapter/pii"
	"github.com/Gwakko/ticket-triage/internal/domain/attachment"
	"github.com/Gwakko/ticket-triage/internal/domain/imageanalysis"
	"github.com/Gwakko/ticket-triage/internal/domain/policy"
	"github.com/Gwakko/ticket-triage/internal/domain/resultmeta"
	"github.com/Gwakko/ticket-triage/internal/prompts"
	"github.com/Gwakko/ticket-triage/internal/usecase/port"
	"github.com/Gwakko/ticket-triage/internal/usecase/routing"
	"github.com/Gwakko/ticket-triage/internal/usecase/triage"
	"github.com/Gwakko/ticket-triage/internal/usecase/triage/prepare"
)

func finalVerdict(t *testing.T, a triage.ImageAttachmentResult) imageanalysis.AdultVerdict {
	t.Helper()
	require.NotNil(t, a.Facts.FinalVerdict)
	return *a.Facts.FinalVerdict
}

func hasReason(d policy.Decision, code policy.ReasonCode) bool {
	for _, r := range d.Reasons {
		if r == code {
			return true
		}
	}
	return false
}

// Covers: EC-55
func TestEC55_LowConfidenceSafeIsConfirmed(t *testing.T) {
	img := pic(1)
	h := newHarness(t, imageSpec(fake.Script{
		fastImageKey(img):   {imgStep(t, "safe", 0.75)},
		strongImageKey(img): {imgStep(t, "safe", 0.95)},
	}))
	res := h.mustAnalyze(att(1))
	a := res.Attachments[0]

	assert.Equal(t, imageanalysis.AdultSafe, finalVerdict(t, a))
	assert.Equal(t, attachment.StateClear, a.State)
	assert.Len(t, h.imageCalls("fake", imgFast), 1)
	assert.Len(t, h.imageCalls("fake", imgStrong), 1)
	assert.Equal(t, 2, h.totalCalls(), "two calls: the fast level and the strong level")
	require.NotNil(t, a.Fast)
	require.NotNil(t, a.Strong)
	assert.Equal(t, resultmeta.TierStrong, a.Strong.Meta.Tier)
	assert.Equal(t, resultmeta.RouteID(imgStrong), a.Strong.Meta.RouteID)

	d := h.decide(res)
	for _, code := range []policy.ReasonCode{policy.ReasonImageUncertain, policy.ReasonImageAnalysisFailed, policy.ReasonImageExplicit} {
		assert.False(t, hasReason(d, code), "reason %s", code)
	}
}

// Covers: EC-56
func TestEC56_LowConfidenceSafeIsNotConfirmed(t *testing.T) {
	img := pic(1)
	h := newHarness(t, imageSpec(fake.Script{
		fastImageKey(img):   {imgStep(t, "safe", 0.75)},
		strongImageKey(img): {imgStep(t, "safe", 0.80)},
	}))
	res := h.mustAnalyze(att(1))
	a := res.Attachments[0]

	assert.Equal(t, imageanalysis.AdultUncertain, finalVerdict(t, a))
	assert.Equal(t, attachment.StateRestricted, a.State)
	assert.Nil(t, a.Facts.AnalysisFailure, "both answers were obtained")
	d := h.decide(res)
	assert.Equal(t, policy.OutcomeNeedsHuman, d.Outcome)
	assert.True(t, hasReason(d, policy.ReasonImageUncertain))
}

// Covers: EC-57
func TestEC57_StrongLevelIsStricter(t *testing.T) {
	img := pic(1)
	h := newHarness(t, imageSpec(fake.Script{
		fastImageKey(img):   {imgStep(t, "safe", 0.75)},
		strongImageKey(img): {imgStep(t, "explicit", 0.93)},
	}))
	res := h.mustAnalyze(att(1))
	a := res.Attachments[0]

	assert.Equal(t, imageanalysis.AdultExplicit, finalVerdict(t, a))
	assert.Equal(t, attachment.StateQuarantined, a.State)
	require.Len(t, res.Summaries, 1)
	assert.Equal(t, prepare.KindWithheld, res.Summaries[0].Kind, "a quarantined image is withheld from the classification")
	assert.True(t, hasReason(h.decide(res), policy.ReasonImageExplicit))
}

// Covers: EC-58
func TestEC58_StrongLevelUnavailable(t *testing.T) {
	img := pic(1)
	h := newHarness(t, imageSpec(fake.Script{
		fastImageKey(img):   {imgStep(t, "safe", 0.75)},
		strongImageKey(img): {errStep("overloaded")},
	}))
	res, err := h.analyze(att(1))
	require.NoError(t, err, "an unavailable strong level is a verdict, not a job retry")
	a := res.Attachments[0]

	assert.Equal(t, imageanalysis.AdultUncertain, finalVerdict(t, a))
	assert.Equal(t, attachment.StateRestricted, a.State)
	require.NotNil(t, a.Facts.AnalysisFailure)
	assert.Equal(t, policy.FailureLLMUnavailable, *a.Facts.AnalysisFailure)
	assert.Len(t, h.imageCalls("fake", imgStrong), 3, "the retries of the call were used up")

	d := h.decide(res)
	assert.Equal(t, policy.OutcomeNeedsHuman, d.Outcome)
	assert.True(t, hasReason(d, policy.ReasonImageUncertain))
	assert.True(t, hasReason(d, policy.ReasonImageAnalysisFailed))
	overloaded := 0
	for _, c := range res.Calls {
		if c.Outcome == port.OutcomeOverloaded {
			overloaded++
			assert.Equal(t, routing.StageImageEscalate, c.Stage)
		}
	}
	assert.Equal(t, 3, overloaded)
}

// Covers: EC-61
func TestEC61_ModelRefusesTheImage(t *testing.T) {
	img := pic(1)
	h := newHarness(t, imageSpec(fake.Script{fastImageKey(img): {refusalStep()}}))
	res := h.mustAnalyze(att(1))
	a := res.Attachments[0]

	assert.Equal(t, 1, h.totalCalls(), "no repeat, no strong level")
	assert.Equal(t, attachment.StateQuarantined, a.State)
	assert.Nil(t, a.Facts.FinalVerdict)
	require.NotNil(t, a.Facts.AnalysisFailure)
	assert.Equal(t, policy.FailureLLMRefusal, *a.Facts.AnalysisFailure)
	require.Len(t, res.Calls, 1)
	assert.Equal(t, port.OutcomeRefusal, res.Calls[0].Outcome)
	require.Len(t, res.Summaries, 1)
	assert.Equal(t, prepare.KindWithheld, res.Summaries[0].Kind)

	d := h.decide(res)
	assert.Equal(t, policy.OutcomeNeedsHuman, d.Outcome)
	assert.True(t, hasReason(d, policy.ReasonImageRefused))
	require.NotNil(t, d.Priority)
	assert.Equal(t, policy.PriorityHigh, *d.Priority)
}

// Covers: EC-86
func TestEC86_BudgetRunsOutInTheMiddle(t *testing.T) {
	s := imageSpec(nil)
	s.routes[0].maxTokens, s.routes[1].maxTokens = 8192, 8192 // the classification is dearer than an image
	script := fake.Script{}
	used := fake.Step{StopReason: "end_turn", Body: imgBody(t, nil), Usage: &fake.StepUsage{Input: 1000, Output: 200}}
	var atts []triage.ImageAttachment
	for n := 1; n <= 5; n++ {
		script[fastImageKey(pic(n))] = []fake.Step{used}
		atts = append(atts, att(n))
	}
	s.providers[0].script = script
	h := newHarness(t, s)

	// One analysis costs 1200 tokens and is estimated at est; the budget leaves room for two.
	est := (len(prompts.Image().System)+len(triage.ImageInstruction)+2)/3 + 3*3 + 64 + 4096
	budget := triage.NewTokenBudget(est+1500, 0)
	var rows []triage.CallRecord
	res, err := h.img.Analyze(context.Background(), triage.ImageStepInput{
		TicketID: uuid.New(), Attachments: atts, Budget: budget,
		OnCall: func(_ context.Context, r triage.CallRecord) error { rows = append(rows, r); return nil },
	})
	require.NoError(t, err)
	assert.Len(t, h.imageCalls("fake", imgFast), 2, "analyses 3 to 5 are not called")
	assert.Equal(t, 2400, budget.Used())
	for i, a := range res.Attachments {
		if i < 2 {
			assert.Equal(t, imageanalysis.AdultSafe, finalVerdict(t, a))
			continue
		}
		assert.Nil(t, a.Facts.FinalVerdict)
		require.NotNil(t, a.Facts.AnalysisFailure)
		assert.Equal(t, policy.FailureTokenBudgetExceeded, *a.Facts.AnalysisFailure)
		assert.Equal(t, attachment.StateRestricted, a.State)
	}
	var exceeded []uuid.UUID
	for _, r := range res.Calls {
		if r.Outcome == triage.OutcomeBudgetExceeded {
			require.NotNil(t, r.AttachmentID)
			exceeded = append(exceeded, *r.AttachmentID)
			assert.Equal(t, triage.StepImage, r.Step)
		}
	}
	assert.Equal(t, []uuid.UUID{atts[2].ID, atts[3].ID, atts[4].ID}, exceeded)
	assert.Equal(t, res.Calls, rows, "OnCall received the same rows in the same order")

	// The classification of the same ticket shares the meter and is refused as well.
	in := h.input()
	in.Budget, in.Images = budget, res.Summaries
	cres, err := h.classify(in)
	require.NoError(t, err)
	assert.Equal(t, triage.FailureTokenBudget, cres.Failure)
	assert.Empty(t, h.callsOf("fake", routeFast), "the classification is not called")
	require.Len(t, cres.Calls, 1)
	assert.Equal(t, triage.OutcomeBudgetExceeded, cres.Calls[0].Outcome)

	failure := policy.FailureCode(cres.Failure)
	d := policy.Evaluate(policy.Input{ClassifyFailure: &failure, Attachments: res.Facts()}, h.policy)
	assert.Equal(t, policy.OutcomeNeedsHuman, d.Outcome)
	assert.True(t, hasReason(d, policy.ReasonCode(policy.FailureTokenBudgetExceeded)))
	assert.True(t, hasReason(d, policy.ReasonImageAnalysisFailed))
}

// Covers: EC-135
func TestEC135_NoVisionInTheRuntime(t *testing.T) {
	img := pic(1)
	script := fake.Script{fastImageKey(img): {imgStep(t, "safe", 0.97)}}
	build := func(t *testing.T, withFallback bool) *harness {
		s := imageSpec(nil)
		s.providers = []provSpec{
			{name: "fake", script: script},
			{name: "fake_deny", denyVision: true},
		}
		s.routes = []routeSpec{
			{id: routeFast, provider: "fake", maxTokens: 4096, retries: 3},
			{id: routeStrong, provider: "fake", model: "fake-strong", maxTokens: 4096, retries: 3},
			{id: imgFast, provider: "fake_deny", maxTokens: 4096, retries: 3},
			{id: imgStrong, provider: "fake", model: "fake-strong", maxTokens: 4096, retries: 3},
			{id: imgAlt, provider: "fake", model: "fake-alt", maxTokens: 4096, retries: 3},
		}
		if withFallback {
			s.routes[2].fallback = []string{imgAlt}
		}
		return newHarness(t, s)
	}

	t.Run("the fallback route answers", func(t *testing.T) {
		h := build(t, true)
		res := h.mustAnalyze(att(1))
		a := res.Attachments[0]

		require.GreaterOrEqual(t, len(res.Calls), 2)
		assert.Equal(t, port.OutcomeCapabilityUnsupported, res.Calls[0].Outcome)
		assert.Equal(t, resultmeta.RouteID(imgFast), res.Calls[0].RouteID)
		assert.Equal(t, port.OutcomeOK, res.Calls[1].Outcome)
		assert.Equal(t, resultmeta.RouteID(imgAlt), res.Calls[1].RouteID)
		assert.Equal(t, 1, res.Calls[1].FallbackDepth)
		require.NotNil(t, a.Fast)
		assert.Equal(t, resultmeta.RouteID(imgAlt), a.Fast.Meta.RouteID)
		assert.Equal(t, 1, a.Fast.Meta.FallbackDepth)
		assert.Equal(t, attachment.StateClear, a.State)
		assert.Contains(t, h.logs.String(), "level=ERROR")
		assert.Contains(t, h.logs.String(), "route_id="+imgFast)
		fb := h.audit.fallbacks()
		require.Len(t, fb, 1)
		assert.Equal(t, "capability_unsupported", fb[0].Details["cause"])
	})

	t.Run("no fallback leaves the attachment restricted", func(t *testing.T) {
		h := build(t, false)
		res := h.mustAnalyze(att(1))
		a := res.Attachments[0]

		assert.Equal(t, attachment.StateRestricted, a.State)
		assert.Nil(t, a.Facts.FinalVerdict)
		require.NotNil(t, a.Facts.AnalysisFailure)
		assert.Equal(t, policy.FailureLLMRequestRejected, *a.Facts.AnalysisFailure)
		assert.True(t, hasReason(h.decide(res), policy.ReasonImageAnalysisFailed))
		assert.Contains(t, h.logs.String(), "level=ERROR")
	})
}

// Covers: EC-142
func TestEC142_AdultCheckStage(t *testing.T) {
	img := pic(1)
	withCheck := func(script fake.Script) *harness {
		s := imageSpec(script)
		s.imageAdult = imgAdult
		return newHarness(t, s)
	}

	t.Run("a: the check is stricter than the analysis", func(t *testing.T) {
		h := withCheck(fake.Script{
			fastImageKey(img): {imgStep(t, "safe", 0.97)},
			adultKey(img):     {adultStep(t, "explicit", 0.92)},
		})
		res := h.mustAnalyze(att(1))
		a := res.Attachments[0]
		assert.Equal(t, imageanalysis.AdultExplicit, finalVerdict(t, a))
		assert.Equal(t, attachment.StateQuarantined, a.State)
		require.NotNil(t, a.AdultCheck)
		assert.Equal(t, resultmeta.TierAdultCheck, a.AdultCheck.Meta.Tier)
		assert.Equal(t, resultmeta.RouteID(imgAdult), a.AdultCheck.Meta.RouteID)
		d := h.decide(res)
		assert.True(t, hasReason(d, policy.ReasonImageExplicit))
		require.NotNil(t, d.Priority)
		assert.Equal(t, policy.PriorityCritical, *d.Priority)
		for _, c := range res.Calls[len(res.Calls)-1:] {
			assert.Equal(t, triage.StepAdultCheck, c.Step)
			assert.Equal(t, routing.StageImageAdultCheck, c.Stage)
		}
	})

	t.Run("b: the check is unavailable", func(t *testing.T) {
		h := withCheck(fake.Script{
			fastImageKey(img): {imgStep(t, "safe", 0.97)},
			adultKey(img):     {errStep("overloaded")},
		})
		res, err := h.analyze(att(1))
		require.NoError(t, err)
		a := res.Attachments[0]
		assert.Equal(t, imageanalysis.AdultUncertain, finalVerdict(t, a))
		assert.Equal(t, attachment.StateRestricted, a.State)
		require.NotNil(t, a.Facts.AnalysisFailure)
		d := h.decide(res)
		assert.True(t, hasReason(d, policy.ReasonImageUncertain))
		assert.True(t, hasReason(d, policy.ReasonImageAnalysisFailed))
	})

	t.Run("c: the analysis is already suggestive, the check is not called", func(t *testing.T) {
		h := withCheck(fake.Script{fastImageKey(img): {imgStep(t, "suggestive", 0.8)}})
		res := h.mustAnalyze(att(1))
		assert.Equal(t, imageanalysis.AdultSuggestive, finalVerdict(t, res.Attachments[0]))
		assert.Empty(t, h.imageCalls("fake", imgAdult))
		assert.Nil(t, res.Attachments[0].AdultCheck)
	})

	t.Run("d: the stage is off, the check is not called", func(t *testing.T) {
		h := newHarness(t, imageSpec(fake.Script{fastImageKey(img): {imgStep(t, "safe", 0.97)}}))
		res := h.mustAnalyze(att(1))
		assert.Equal(t, imageanalysis.AdultSafe, finalVerdict(t, res.Attachments[0]))
		assert.Empty(t, h.imageCalls("fake", imgAdult))
		assert.Equal(t, 1, h.totalCalls())
	})
}

func TestImageStep_RequestAndRows(t *testing.T) {
	img := pic(1)
	h := newHarness(t, imageSpec(fake.Script{fastImageKey(img): {imgStep(t, "safe", 0.97)}}))
	a := att(1)
	res := h.mustAnalyze(a)

	calls := h.imageCalls("fake", imgFast)
	require.Len(t, calls, 1)
	c := calls[0]
	assert.True(t, c.Image)
	assert.Equal(t, img, c.ImageInput.Bytes)
	assert.Equal(t, attachment.MediaJPEG, c.ImageInput.MediaType)
	assert.Equal(t, triage.ImageInstruction, c.Request.UserText)
	assert.Equal(t, prompts.ImageVersion, c.Request.PromptVersion)
	assert.Equal(t, prompts.ImageAnalysisSchemaName, c.Request.SchemaName)
	assert.NotContains(t, c.Request.UserText, ticketText, "the ticket text does not enter the image request")
	require.NotNil(t, c.Request.Trace.AttachmentID)
	assert.Equal(t, a.ID, *c.Request.Trace.AttachmentID)
	assert.Equal(t, string(routing.StageImageAnalyze), c.Request.Trace.Stage)

	require.Len(t, res.Calls, 1)
	row := res.Calls[0]
	assert.Equal(t, triage.StepImage, row.Step)
	assert.Equal(t, routing.StageImageAnalyze, row.Stage)
	assert.Equal(t, resultmeta.TierFast, row.Tier)
	assert.Equal(t, 1, row.StepAttempt)
	assert.Equal(t, port.OutcomeOK, row.Outcome)
	require.NotNil(t, row.AttachmentID)
	assert.Equal(t, a.ID, *row.AttachmentID)

	m := res.Attachments[0].Fast.Meta
	assert.Equal(t, "s1", m.SanitizerVersion)
	assert.Equal(t, prompts.ImageVersion, m.PromptVersion)
	assert.Equal(t, prompts.ImageAnalysisSchemaName, m.SchemaVersion)
	assert.Equal(t, "r1", m.RoutingVersion)
	assert.Equal(t, resultmeta.RouteID(imgFast), m.RouteID)
	assert.Equal(t, routing.Fingerprint(h.routeOf(imgFast), "fake"), m.RouteFingerprint)
	assert.Equal(t, a.SanitizedSHA256, res.Attachments[0].Fast.SanitizedSHA256)
}

func TestImageStep_OnResultAndStoredLevels(t *testing.T) {
	img := pic(1)
	h := newHarness(t, imageSpec(fake.Script{
		fastImageKey(img):   {imgStep(t, "safe", 0.75)},
		strongImageKey(img): {imgStep(t, "safe", 0.95)},
	}))
	a := att(1)
	var got []triage.ImageLevelResult
	in := triage.ImageStepInput{
		TicketID: uuid.New(), Attachments: []triage.ImageAttachment{a},
		OnResult: func(_ context.Context, r triage.ImageLevelResult) error { got = append(got, r); return nil },
	}
	res, err := h.img.Analyze(context.Background(), in)
	require.NoError(t, err)
	require.Len(t, got, 2)
	assert.Equal(t, resultmeta.TierFast, got[0].Tier)
	assert.Equal(t, resultmeta.TierStrong, got[1].Tier)
	assert.Equal(t, a.ID, got[0].AttachmentID)
	assert.False(t, got[0].CacheHit)
	assert.False(t, got[0].Stored)

	// A retry of the job starts from the stored levels: no call, no callback, same verdict.
	h.clients["fake"].ResetCalls()
	again := a
	again.StoredFast, again.StoredStrong = res.Attachments[0].Fast, res.Attachments[0].Strong
	again.Load = func(context.Context) ([]byte, error) { t.Fatal("the file is not read"); return nil, nil }
	got = nil
	in.Attachments = []triage.ImageAttachment{again}
	res2, err := h.img.Analyze(context.Background(), in)
	require.NoError(t, err)
	assert.Zero(t, h.totalCalls())
	assert.Empty(t, got)
	assert.Equal(t, imageanalysis.AdultSafe, finalVerdict(t, res2.Attachments[0]))
	require.Len(t, res2.Attachments[0].Levels, 2)
	assert.True(t, res2.Attachments[0].Levels[0].Stored)
	assert.Empty(t, res2.Calls)

	t.Run("a stored strong level is used although the stage is not escalated now", func(t *testing.T) {
		s := imageSpec(fake.Script{})
		s.imageEscalate = ""
		h := newHarness(t, s)
		strong := *res.Attachments[0].Strong
		fast := *res.Attachments[0].Fast
		x := a
		x.StoredFast, x.StoredStrong = &fast, &strong
		got := h.mustAnalyze(x)
		assert.Equal(t, imageanalysis.AdultSafe, finalVerdict(t, got.Attachments[0]))
		assert.Zero(t, h.totalCalls())
	})
}

func TestImageStep_OnResultErrorStopsTheStep(t *testing.T) {
	img := pic(1)
	h := newHarness(t, imageSpec(fake.Script{fastImageKey(img): {imgStep(t, "safe", 0.97)}}))
	boom := errors.New("store failed")
	_, err := h.img.Analyze(context.Background(), triage.ImageStepInput{
		TicketID: uuid.New(), Attachments: []triage.ImageAttachment{att(1)},
		OnResult: func(context.Context, triage.ImageLevelResult) error { return boom },
	})
	require.ErrorIs(t, err, boom)
}

func TestImageStep_CacheHitMakesNoCall(t *testing.T) {
	img := pic(1)
	cache := newMemCache()
	s := imageSpec(fake.Script{fastImageKey(img): {imgStep(t, "safe", 0.97)}})
	s.cache = cache
	h := newHarness(t, s)
	a := att(1)

	// First ticket: a miss, one call; the caller stores the result (here: the fake cache).
	in := triage.ImageStepInput{
		TicketID: uuid.New(), Attachments: []triage.ImageAttachment{a},
		OnResult: func(_ context.Context, r triage.ImageLevelResult) error {
			cache.store(r, a.SanitizedSHA256)
			return nil
		},
	}
	first, err := h.img.Analyze(context.Background(), in)
	require.NoError(t, err)
	assert.Equal(t, 1, h.totalCalls())
	assert.False(t, first.Attachments[0].Levels[0].CacheHit)

	// Second ticket with the same bytes: a hit, no file read, no call, no row.
	h.clients["fake"].ResetCalls()
	b := attBytes(1, img)
	b.Load = func(context.Context) ([]byte, error) { t.Fatal("the file is not read on a cache hit"); return nil, nil }
	var got []triage.ImageLevelResult
	second, err := h.img.Analyze(context.Background(), triage.ImageStepInput{
		TicketID: uuid.New(), Attachments: []triage.ImageAttachment{b},
		OnResult: func(_ context.Context, r triage.ImageLevelResult) error { got = append(got, r); return nil },
	})
	require.NoError(t, err)
	assert.Zero(t, h.totalCalls())
	assert.Empty(t, second.Calls)
	require.Len(t, got, 1)
	assert.True(t, got[0].CacheHit)
	assert.Equal(t, imageanalysis.AdultSafe, finalVerdict(t, second.Attachments[0]))
	assert.Equal(t, attachment.StateClear, second.Attachments[0].State)
	assert.Equal(t, first.Attachments[0].Fast.Description, second.Attachments[0].Fast.Description)
}

func TestImageStep_CacheHitOnAFallbackRoute(t *testing.T) {
	img := pic(1)
	cache := newMemCache()
	s := imageSpec(fake.Script{})
	s.routes = append(s.routes, routeSpec{id: imgAlt, provider: "fake", model: "fake-alt", maxTokens: 4096, retries: 3})
	s.routes[2].fallback = []string{imgAlt}
	s.cache = cache
	h := newHarness(t, s)
	a := attBytes(1, img)

	// A result that the fallback route produced earlier (another model, so another fingerprint).
	altRoute := h.routeOf(imgAlt)
	stored := analysisFor(t, imgAlt, resultmeta.TierFast, "an old description")
	stored.Meta.RoutingVersion = "r9"
	stored.Meta.RouteFingerprint = routing.Fingerprint(altRoute, "fake")
	cache.analyses[port.ImageCacheKey{
		SanitizedSHA256: a.SanitizedSHA256, RouteFingerprint: stored.Meta.RouteFingerprint,
		PromptVersion: prompts.ImageVersion, SchemaVersion: prompts.ImageAnalysisSchemaName, SanitizerVersion: "s1",
	}] = stored

	res := h.mustAnalyze(a)
	assert.Zero(t, h.totalCalls())
	f := res.Attachments[0].Fast
	require.NotNil(t, f)
	assert.Equal(t, resultmeta.RouteID(imgAlt), f.Meta.RouteID)
	assert.Equal(t, 1, f.Meta.FallbackDepth, "the position of the route in the plan of the stage")
	assert.Equal(t, "r1", f.Meta.RoutingVersion, "relabelled with the current routing")
	assert.Equal(t, "an old description", f.Description)
	assert.Equal(t, 2, cache.lookups, "the routes of the plan were tried in order")
}

func TestImageStep_CacheKeyFollowsTheVersions(t *testing.T) {
	img := pic(1)
	cache := newMemCache()
	s := imageSpec(fake.Script{fastImageKey(img): {imgStep(t, "safe", 0.97)}})
	s.cache = cache
	h := newHarness(t, s)
	a := attBytes(1, img)
	stored := analysisFor(t, imgFast, resultmeta.TierFast, "old")
	stored.Meta.RouteFingerprint = routing.Fingerprint(h.routeOf(imgFast), "fake")
	key := port.ImageCacheKey{
		SanitizedSHA256: a.SanitizedSHA256, RouteFingerprint: stored.Meta.RouteFingerprint,
		PromptVersion: "image.v0", SchemaVersion: prompts.ImageAnalysisSchemaName, SanitizerVersion: "s1",
	}
	cache.analyses[key] = stored // an entry of an older prompt version must not be found

	res := h.mustAnalyze(a)
	assert.Equal(t, 1, h.totalCalls(), "a new prompt version misses the cache")
	assert.NotEqual(t, "old", res.Attachments[0].Fast.Description)
}

func TestImageStep_AdultCheckIsCached(t *testing.T) {
	img := pic(1)
	cache := newMemCache()
	s := imageSpec(fake.Script{
		fastImageKey(img): {imgStep(t, "safe", 0.97)},
		adultKey(img):     {adultStep(t, "safe", 0.96)},
	})
	s.imageAdult, s.cache = imgAdult, cache
	h := newHarness(t, s)
	a := attBytes(1, img)
	store := func(_ context.Context, r triage.ImageLevelResult) error {
		cache.store(r, a.SanitizedSHA256)
		return nil
	}

	_, err := h.img.Analyze(context.Background(), triage.ImageStepInput{TicketID: uuid.New(), Attachments: []triage.ImageAttachment{a}, OnResult: store})
	require.NoError(t, err)
	require.Equal(t, 2, h.totalCalls())

	h.clients["fake"].ResetCalls()
	res, err := h.img.Analyze(context.Background(), triage.ImageStepInput{TicketID: uuid.New(), Attachments: []triage.ImageAttachment{a}})
	require.NoError(t, err)
	assert.Zero(t, h.totalCalls(), "both levels came from the cache")
	require.NotNil(t, res.Attachments[0].AdultCheck)
	assert.Equal(t, imageanalysis.AdultSafe, finalVerdict(t, res.Attachments[0]))
	require.Len(t, res.Attachments[0].Levels, 2)
	assert.True(t, res.Attachments[0].Levels[1].CacheHit)
}

func TestImageStep_TwoEqualImagesOfOneTicketCallOnce(t *testing.T) {
	img := pic(1)
	cache := newMemCache()
	s := imageSpec(fake.Script{fastImageKey(img): {imgStep(t, "safe", 0.97)}})
	s.cache = cache
	h := newHarness(t, s)
	a1, a2 := attBytes(1, img), attBytes(2, img)

	_, err := h.img.Analyze(context.Background(), triage.ImageStepInput{
		TicketID: uuid.New(), Attachments: []triage.ImageAttachment{a1, a2},
		OnResult: func(_ context.Context, r triage.ImageLevelResult) error {
			cache.store(r, a1.SanitizedSHA256)
			return nil
		},
	})
	require.NoError(t, err)
	assert.Equal(t, 1, h.totalCalls())
}

func TestImageStep_VisibleTextIsMaskedBeforeItLeavesTheStep(t *testing.T) {
	img := pic(1)
	body := fake.Step{StopReason: "end_turn", Body: imgBody(t, func(m map[string]any) {
		m["content_type"], m["sensitive_flags"] = "photo", []string{"payment_card"}
		m["visible_text"], m["text_language"] = "VISA 4111 1111 1111 1111 exp 12/29 mail anna@example.com", "en"
	})}
	h := newHarness(t, imageSpec(fake.Script{fastImageKey(img): {body}}))
	var stored triage.ImageLevelResult
	res, err := h.img.Analyze(context.Background(), triage.ImageStepInput{
		TicketID: uuid.New(), Attachments: []triage.ImageAttachment{att(1)},
		OnResult: func(_ context.Context, r triage.ImageLevelResult) error { stored = r; return nil },
	})
	require.NoError(t, err)

	want := "VISA [CARD_1] exp 12/29 mail [EMAIL_1]"
	assert.Equal(t, want, res.Attachments[0].Fast.VisibleText)
	assert.Equal(t, want, stored.Analysis.VisibleText, "what the caller stores is masked")
	require.Len(t, res.Summaries, 1)
	assert.Equal(t, want, res.Summaries[0].VisibleText, "what the classifier sees is masked")
	assert.Equal(t, attachment.StateRestricted, res.Attachments[0].State)
	assert.True(t, hasReason(h.decide(res), policy.ReasonImageContainsPII))
	for _, c := range res.Calls {
		assert.NotContains(t, c.ProviderRequestID, "4111")
	}
}

func TestImageStep_SummariesFollowTheStatesOfTheTicket(t *testing.T) {
	suggestive := fake.Step{StopReason: "end_turn", Body: imgBody(t, func(m map[string]any) {
		m["adult_content"], m["adult_confidence"] = "suggestive", 0.8
	})}
	h := newHarness(t, imageSpec(fake.Script{
		fastImageKey(pic(1)): {imgStep(t, "safe", 0.97)},
		fastImageKey(pic(2)): {suggestive},
		fastImageKey(pic(4)): {refusalStep()},
	}))
	rejected, skipped := att(3), att(5)
	rejected.State, skipped.State = attachment.StateRejected, attachment.StateSkipped
	res := h.mustAnalyze(att(1), att(2), rejected, att(4), skipped)

	require.Len(t, res.Attachments, 5)
	require.Len(t, res.Summaries, 4, "a skipped attachment is not passed")
	want := []struct {
		index int
		kind  prepare.SummaryKind
	}{
		{1, prepare.KindDescribed}, {2, prepare.KindDescribed}, {3, prepare.KindUnprocessable}, {4, prepare.KindWithheld},
	}
	for i, w := range want {
		assert.Equal(t, w.index, res.Summaries[i].Index)
		assert.Equal(t, w.kind, res.Summaries[i].Kind)
	}
	assert.Equal(t, imageanalysis.AdultSafe, res.Summaries[0].Adult)
	assert.Equal(t, imageanalysis.AdultSuggestive, res.Summaries[1].Adult)
	assert.Equal(t, 3, h.totalCalls(), "rejected and skipped attachments are not sent")
	states := []attachment.State{
		attachment.StateClear, attachment.StateRestricted, attachment.StateRejected, attachment.StateQuarantined, attachment.StateSkipped,
	}
	for i, a := range res.Attachments {
		assert.Equal(t, states[i], a.State, "attachment %d", i+1)
	}
	facts := res.Facts()
	require.Len(t, facts, 5)
	assert.Equal(t, attachment.StateRejected, facts[2].State)

	// The block goes through the message of the classification as the spec shows it.
	prep := prepare.Prepare(pii.New(), injection.New(), prepare.Input{Subject: "s", Text: "t", Images: res.Summaries}, 0)
	msg := prepare.Message("email", 5, prep)
	assert.Contains(t, msg, `<image index="1" content_type="screenshot" adult="safe">`)
	assert.Contains(t, msg, `<image index="3" unprocessable="true"/>`)
	assert.Contains(t, msg, `<image index="4" withheld="true"/>`)
	assert.NotContains(t, msg, `index="5"`)
}

func TestImageStep_ThreeInvalidAnswersEndTheStep(t *testing.T) {
	img := pic(1)
	h := newHarness(t, imageSpec(fake.Script{fastImageKey(img): {rawStep("not json {")}}))
	res := h.mustAnalyze(att(1))
	a := res.Attachments[0]

	require.NotNil(t, a.Facts.AnalysisFailure)
	assert.Equal(t, policy.FailureLLMInvalidOutput, *a.Facts.AnalysisFailure)
	assert.Equal(t, attachment.StateRestricted, a.State)
	require.Len(t, res.Calls, 3)
	for i, c := range res.Calls {
		assert.Equal(t, triage.OutcomeInvalidOutput, c.Outcome)
		assert.Equal(t, i+1, c.StepAttempt)
	}
	// 03 section 6.4: attempt 3 goes to the primary route of the escalation stage, Tier of the step.
	assert.Equal(t, resultmeta.RouteID(imgFast), res.Calls[1].RouteID)
	assert.Equal(t, resultmeta.RouteID(imgStrong), res.Calls[2].RouteID)
	assert.Equal(t, resultmeta.TierFast, res.Calls[2].Tier)
	assert.Equal(t, 1, res.Calls[2].FallbackDepth)
	assert.True(t, hasReason(h.decide(res), policy.ReasonImageAnalysisFailed))
}

func TestImageStep_FastLevelUnavailableAsksForARetry(t *testing.T) {
	h := newHarness(t, imageSpec(fake.Script{
		fastImageKey(pic(1)): {imgStep(t, "safe", 0.97)},
		fastImageKey(pic(2)): {errStep("overloaded")},
	}))
	res, err := h.analyze(att(1), att(2), att(3))

	var retry *triage.RetryError
	require.ErrorAs(t, err, &retry)
	assert.True(t, retry.Counted)
	assert.Equal(t, routing.StageImageAnalyze, retry.Stage)
	require.Len(t, res.Attachments, 1, "the attachments finished before the error are kept")
	assert.Equal(t, imageanalysis.AdultSafe, finalVerdict(t, res.Attachments[0]))
	assert.NotEmpty(t, res.Calls)
	assert.Len(t, h.imageCalls("fake", imgFast), 4, "one answered call, three retries of the failing one, nothing for the third image")
}

func TestImageStep_OpenBreakerIsAnUncountedRetry(t *testing.T) {
	s := imageSpec(fake.Script{
		fastImageKey(pic(9)): {errStep("overloaded")},
		fastImageKey(pic(1)): {imgStep(t, "safe", 0.97)},
	})
	s.providers[0].breaker = routing.Breaker{Failures: 1, Open: 30 * time.Second, OpenMax: time.Minute}
	h := newHarness(t, s)

	// One failure opens the breaker of the provider; the next image is not even sent.
	_, err := h.analyze(att(9))
	var retry *triage.RetryError
	require.ErrorAs(t, err, &retry)
	before := h.totalCalls()
	res, err := h.analyze(att(1))
	require.ErrorAs(t, err, &retry)
	assert.False(t, retry.Counted)
	assert.False(t, retry.RetryAt.Before(t0.Add(30*time.Second)), "the breaker closes 30 s after it opened")
	assert.True(t, retry.RetryAt.Before(t0.Add(time.Minute)))
	assert.Equal(t, before, h.totalCalls(), "no call went out")
	require.Len(t, res.Calls, 1)
	assert.Equal(t, port.OutcomeCircuitOpen, res.Calls[0].Outcome)
	assert.Empty(t, res.Attachments)
}

func TestImageStep_RejectsAnAttachmentInAWrongState(t *testing.T) {
	h := newHarness(t, imageSpec(fake.Script{}))
	a := att(1)
	a.State = attachment.StateClear
	_, err := h.analyze(a)
	require.Error(t, err)
}

func TestNewImageStep_RequiresItsCollaborators(t *testing.T) {
	h := newHarness(t, imageSpec(fake.Script{}))
	good := triage.ImageStepDeps{Registry: h.reg, Routing: h.rc, Masker: pii.New(), Clock: h.clock, Policy: h.policy}
	_, err := triage.NewImageStep(good)
	require.NoError(t, err)

	tests := map[string]func(d *triage.ImageStepDeps){
		"registry": func(d *triage.ImageStepDeps) { d.Registry = nil },
		"masker":   func(d *triage.ImageStepDeps) { d.Masker = nil },
		"clock":    func(d *triage.ImageStepDeps) { d.Clock = nil },
		"stage":    func(d *triage.ImageStepDeps) { d.Routing.Stages = map[routing.Stage]*routing.RouteID{} },
	}
	for name, mutate := range tests {
		t.Run(name, func(t *testing.T) {
			d := good
			mutate(&d)
			_, err := triage.NewImageStep(d)
			require.Error(t, err)
		})
	}
}

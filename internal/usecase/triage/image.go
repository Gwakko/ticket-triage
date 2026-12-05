package triage

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/google/uuid"

	"github.com/Gwakko/ticket-triage/internal/domain/attachment"
	"github.com/Gwakko/ticket-triage/internal/domain/imageanalysis"
	"github.com/Gwakko/ticket-triage/internal/domain/policy"
	"github.com/Gwakko/ticket-triage/internal/domain/resultmeta"
	"github.com/Gwakko/ticket-triage/internal/prompts"
	"github.com/Gwakko/ticket-triage/internal/usecase/port"
	"github.com/Gwakko/ticket-triage/internal/usecase/routing"
	"github.com/Gwakko/ticket-triage/internal/usecase/triage/images"
	"github.com/Gwakko/ticket-triage/internal/usecase/triage/validate"
)

// Instructions that follow the image block in the user message of the image calls (03 section
// 4.1 step 3). They carry no ticket text: the result is cached by the hash of the image.
const (
	ImageInstruction = "Analyze the image above and reply with the JSON object of the schema."
	AdultInstruction = "Check the image above for adult content and reply with the JSON object of the schema."
)

// pixelsPerTile is the side of a token tile of an image (03 section 6.5).
const pixelsPerTile = 28

// ImageStepDeps are the collaborators of the image analysis step.
type ImageStepDeps struct {
	Registry port.AnalyzerRegistry
	Routing  routing.Config
	// Masker masks the visible text before it is stored or shown to the classifier.
	Masker port.Masker
	// Cache is the cache of results by the hash of the sanitized image; nil switches it off.
	Cache port.ImageAnalysisCache
	Clock port.Clock
	// Audit receives llm.fallback_used. The caller binds it to its own short transaction.
	Audit  port.AuditRepo
	Logger *slog.Logger
	// Policy gives the safe thresholds, the escalation switch and the decisions of 02 sections 4.2,
	// 4.4 and 5.
	Policy policy.Config
	// Telemetry receives the spans and metrics of the step; nil means none.
	Telemetry port.Telemetry
}

// ImageStep runs the image analysis (03 section 4.1) for the attachments of one ticket.
type ImageStep struct {
	d ImageStepDeps
}

// NewImageStep validates the dependencies and builds the step.
func NewImageStep(d ImageStepDeps) (*ImageStep, error) {
	switch {
	case d.Registry == nil:
		return nil, errors.New("triage: registry is required")
	case d.Masker == nil:
		return nil, errors.New("triage: masker is required")
	case d.Clock == nil:
		return nil, errors.New("triage: clock is required")
	case !d.Routing.StageConfigured(routing.StageImageAnalyze):
		return nil, errors.New("triage: stage image_analyze is not configured")
	}
	if d.Logger == nil {
		d.Logger = slog.New(slog.DiscardHandler)
	}
	d.Telemetry = port.OrNop(d.Telemetry)
	return &ImageStep{d: d}, nil
}

// ImageAttachment is one attachment of the ticket as the step sees it.
type ImageAttachment struct {
	ID uuid.UUID
	// Ordinal is the 0-based position in the ticket; the classification block gets Ordinal + 1.
	Ordinal int
	// State is pending for an attachment to analyze; rejected and skipped attachments are passed to
	// get their block of the classification message and their facts. Any other state is an error.
	State    attachment.State
	Animated bool

	// The fields below are used for a pending attachment.
	SanitizedSHA256  [32]byte
	SanitizerVersion string
	MediaType        attachment.MediaType
	Width, Height    int
	// Load reads the sanitized bytes; it is called only when a model call is needed (a cache hit and
	// a stored result do not read the file).
	Load func(ctx context.Context) ([]byte, error)

	// Stored are the results already saved for the attachment under the current prompt and schema
	// versions, whatever route produced them (03 sections 4.1 step 1, 6.12): no call and no cache
	// lookup is made for a level that has one.
	StoredFast       *imageanalysis.ImageAnalysis
	StoredStrong     *imageanalysis.ImageAnalysis
	StoredAdultCheck *imageanalysis.AdultCheck
}

// ImageStepInput is the attachments of one ticket, in the order of Ordinal.
type ImageStepInput struct {
	TicketID    uuid.UUID
	Attachments []ImageAttachment
	// Budget is the token budget of the ticket, shared with the classification; nil means unlimited.
	Budget port.BudgetMeter
	// OnCall receives every llm_calls row as soon as the attempt is final. An error stops the step.
	OnCall func(ctx context.Context, rec CallRecord) error
	// OnResult receives every level result as soon as it is final (a valid model answer or a cache
	// hit; not a stored result), so that the caller can save it before the next call. An error stops
	// the step.
	OnResult func(ctx context.Context, res ImageLevelResult) error
}

// ImageLevelResult is one obtained level of an attachment.
type ImageLevelResult struct {
	AttachmentID uuid.UUID
	// Tier is fast (image_analyze), strong (image_escalate) or adult_check (image_adult_check).
	Tier resultmeta.Tier
	// Analysis is set for fast and strong, AdultCheck for adult_check. The visible text is masked.
	Analysis   *imageanalysis.ImageAnalysis
	AdultCheck *imageanalysis.AdultCheck
	// CacheHit: the result came from the cache, no call was made; its meta carries the route and the
	// fallback depth of the plan route that hit.
	CacheHit bool
	// Stored: the result was already saved by an earlier run.
	Stored bool
}

// ImageAttachmentResult is what the step found out about one attachment.
type ImageAttachmentResult struct {
	ID      uuid.UUID
	Ordinal int
	// Fast, Strong and AdultCheck are the obtained levels; nil when a level was not called or gave
	// no valid answer (the reason is in Verdict.Failure).
	Fast       *imageanalysis.ImageAnalysis
	Strong     *imageanalysis.ImageAnalysis
	AdultCheck *imageanalysis.AdultCheck
	// Levels lists the obtained levels in the order fast, strong, adult_check.
	Levels []ImageLevelResult
	// Assessment holds the final verdict, the policy facts and the state of the attachment.
	images.Assessment
}

// ImageStepResult is what the step hands to the caller, which saves it (M6.3). It is filled also
// when an error is returned: the attachments finished before the error, the rows made so far.
type ImageStepResult struct {
	Attachments []ImageAttachmentResult
	// Summaries are the attachment blocks of the classification message (01 section 4), in the order
	// of the attachments; skipped attachments have none.
	Summaries []ImageSummary
	// Calls are the llm_calls rows in the order they happened.
	Calls []CallRecord
}

// Facts returns the policy facts of the attachments, in the order of the input.
func (r ImageStepResult) Facts() []policy.AttachmentFacts {
	out := make([]policy.AttachmentFacts, len(r.Attachments))
	for i, a := range r.Attachments {
		out[i] = a.Facts
	}
	return out
}

// levelOutcome is the end of one level: a result or the failure that ended it.
type levelOutcome[T any] struct {
	value    *T
	cacheHit bool
	failure  *policy.FailureCode
}

// Analyze runs the steps of 03 section 4.1 for every pending attachment, one after another: stored
// results, cache, call with the fallback chain, masking, escalation (02 section 4.2), adult check
// (02 section 4.4), final verdict and state (02 sections 5.1 to 5.3). Errors: *RetryError when
// the fast level of an attachment cannot be obtained now (the job must be retried; results already
// delivered through OnResult are kept), ErrCancelled, and failures of the audit, the recorders,
// the cache and the file load. An unavailable strong level or adult check is not a retry: it gives
// the verdict uncertain (02 sections 5.1 and 5.1.1).
func (s *ImageStep) Analyze(ctx context.Context, in ImageStepInput) (ImageStepResult, error) {
	ctx, sp := s.d.Telemetry.Start(ctx, "analyze_image", port.IntAttr("attachments", len(in.Attachments)))
	defer sp.End()
	var res ImageStepResult
	budget := in.Budget
	if budget == nil {
		budget = unlimited{}
	}
	r := &runner{
		e:      engine{Routing: s.d.Routing, Clock: s.d.Clock, Audit: s.d.Audit, EscalationEnabled: s.d.Policy.EscalationEnabled, Tel: s.d.Telemetry},
		budget: budget, onCall: in.OnCall, calls: &res.Calls,
		log: s.d.Logger.With(slog.String("ticket_id", in.TicketID.String())),
	}
	for _, att := range in.Attachments {
		ar, err := s.attachment(ctx, r, in, att)
		if err != nil {
			return res, err
		}
		res.Attachments = append(res.Attachments, ar)
		if sum, ok := images.Summary(att.Ordinal+1, ar.Assessment, ar.Fast); ok {
			res.Summaries = append(res.Summaries, sum)
		}
	}
	return res, nil
}

func (s *ImageStep) attachment(ctx context.Context, r *runner, in ImageStepInput, att ImageAttachment) (ImageAttachmentResult, error) {
	ar := ImageAttachmentResult{ID: att.ID, Ordinal: att.Ordinal}
	switch att.State {
	case attachment.StateRejected, attachment.StateSkipped:
		ar.Assessment = images.Assess(policy.ImageLevels{}, att.State, att.Animated, s.d.Policy)
		return ar, nil
	case attachment.StatePending:
	default:
		return ar, fmt.Errorf("triage: attachment %s is in state %s, want pending, rejected or skipped", att.ID, att.State)
	}

	levels := policy.ImageLevels{AdultCheckConfigured: s.d.Routing.StageConfigured(routing.StageImageAdultCheck)}
	emit := func(lr ImageLevelResult) error {
		ar.Levels = append(ar.Levels, lr)
		if lr.Stored || in.OnResult == nil {
			return nil
		}
		return in.OnResult(ctx, lr)
	}

	// Fast level: its absence ends the attachment (no verdict).
	fast, err := s.analysisLevel(ctx, r, in, att, resultmeta.TierFast, att.StoredFast)
	switch {
	case err != nil:
		return ar, err
	case fast.value == nil:
		levels.FastFailure = fast.failure
		ar.Assessment = images.Assess(levels, att.State, att.Animated, s.d.Policy)
		return ar, nil
	}
	ar.Fast, levels.Fast = fast.value, fast.value
	if err := emit(ImageLevelResult{AttachmentID: att.ID, Tier: resultmeta.TierFast, Analysis: fast.value,
		CacheHit: fast.cacheHit, Stored: att.StoredFast != nil}); err != nil {
		return ar, err
	}

	// Strong level (02 section 4.2).
	strongWanted := att.StoredStrong != nil ||
		policy.ShouldEscalateImage(*fast.value, s.d.Policy, s.d.Routing.StageConfigured(routing.StageImageEscalate))
	if strongWanted {
		if att.StoredStrong == nil {
			if err := r.escalated(ctx, in.TicketID, StepImage, triggerLowConf); err != nil {
				return ar, err
			}
		}
		strong, err := s.analysisLevel(ctx, r, in, att, resultmeta.TierStrong, att.StoredStrong)
		if err != nil {
			return ar, err
		}
		if strong.value == nil {
			levels.StrongFailure = strong.failure
		} else {
			ar.Strong, levels.Strong = strong.value, strong.value
			if err := emit(ImageLevelResult{AttachmentID: att.ID, Tier: resultmeta.TierStrong, Analysis: strong.value,
				CacheHit: strong.cacheHit, Stored: att.StoredStrong != nil}); err != nil {
				return ar, err
			}
		}
	}

	// Adult check (02 section 4.4): only when the levels so far say safe.
	if att.StoredAdultCheck != nil || policy.ShouldRunAdultCheck(levels, s.d.Policy) {
		check, err := s.adultLevel(ctx, r, in, att)
		if err != nil {
			return ar, err
		}
		if check.value == nil {
			levels.AdultCheckFailure = check.failure
		} else {
			ar.AdultCheck, levels.AdultCheck = check.value, check.value
			if err := emit(ImageLevelResult{AttachmentID: att.ID, Tier: resultmeta.TierAdultCheck, AdultCheck: check.value,
				CacheHit: check.cacheHit, Stored: att.StoredAdultCheck != nil}); err != nil {
				return ar, err
			}
		}
	}

	ar.Assessment = images.Assess(levels, att.State, att.Animated, s.d.Policy)
	return ar, nil
}

// stageOf is the stage and the escalation stage of an analysis tier.
func stageOf(tier resultmeta.Tier) (stage, escalate routing.Stage) {
	if tier == resultmeta.TierStrong {
		return routing.StageImageEscalate, ""
	}
	return routing.StageImageAnalyze, routing.StageImageEscalate
}

// analysisLevel obtains the analysis of a tier: stored, cache, model. A fast level that cannot be
// obtained now is a *RetryError; for the strong level it is the failure llm_unavailable.
func (s *ImageStep) analysisLevel(ctx context.Context, r *runner, in ImageStepInput, att ImageAttachment,
	tier resultmeta.Tier, stored *imageanalysis.ImageAnalysis) (levelOutcome[imageanalysis.ImageAnalysis], error) {
	var out levelOutcome[imageanalysis.ImageAnalysis]
	if stored != nil {
		out.value = stored
		return out, nil
	}
	stage, escalate := stageOf(tier)
	prompt := prompts.Image()

	if s.d.Cache != nil {
		hit, depth, found, err := s.cachedAnalysis(ctx, att, stage, prompt)
		if err != nil {
			return out, err
		}
		if found {
			meta := s.relabelMeta(tier, stage, depth)
			relabeled, err := images.RelabelAnalysis(hit, meta)
			if err != nil {
				return out, err
			}
			out.value, out.cacheHit = &relabeled, true
			s.d.Telemetry.ImageCache(true)
			return out, nil
		}
		s.d.Telemetry.ImageCache(false)
	}

	data, err := s.load(ctx, att)
	if err != nil {
		return out, err
	}
	img := port.ImageInput{MediaType: att.MediaType, Bytes: data, Width: att.Width, Height: att.Height}
	spec := stepSpec[imageanalysis.ImageAnalysis]{
		ticketID: in.TicketID, step: StepImage, tier: tier, stage: stage, escalate: escalate,
		prompt: prompt, userText: ImageInstruction, extraTokens: tiles(att),
		attachmentID: &att.ID,
		invoke:       s.invokeImage(img),
		validate: func(resp port.ModelResponse, meta resultmeta.ResultMeta) (imageanalysis.ImageAnalysis, validate.Report, *validate.Failure) {
			return validate.ImageAnalysis(resp, att.SanitizedSHA256, s.imageMeta(att, meta))
		},
	}
	seq, err := runSequence(ctx, r, spec)
	if f, handled := s.levelError(err, tier, stage); handled {
		out.failure = f
		return out, nil
	} else if err != nil {
		return out, err
	}
	if !seq.ok {
		f := policy.FailureCode(seq.failure)
		out.failure = &f
		return out, nil
	}
	masked, err := images.MaskVisibleText(s.d.Masker, seq.value)
	if err != nil {
		return out, err
	}
	out.value = &masked
	return out, nil
}

// adultLevel obtains the adult check: stored, cache, model. It never asks for a job retry.
func (s *ImageStep) adultLevel(ctx context.Context, r *runner, in ImageStepInput, att ImageAttachment) (levelOutcome[imageanalysis.AdultCheck], error) {
	var out levelOutcome[imageanalysis.AdultCheck]
	if att.StoredAdultCheck != nil {
		out.value = att.StoredAdultCheck
		return out, nil
	}
	stage := routing.StageImageAdultCheck
	prompt := prompts.AdultCheck()

	if s.d.Cache != nil {
		for i, id := range s.d.Routing.Plan(stage) {
			key, ok := s.cacheKey(att, id, prompt)
			if !ok {
				continue
			}
			hit, found, err := s.d.Cache.FindAdultCheck(ctx, key)
			if err != nil {
				return out, fmt.Errorf("image cache lookup: %w", err)
			}
			if !found {
				continue
			}
			relabeled, err := images.RelabelAdultCheck(hit, s.relabelMeta(resultmeta.TierAdultCheck, stage, i))
			if err != nil {
				return out, err
			}
			out.value, out.cacheHit = &relabeled, true
			s.d.Telemetry.ImageCache(true)
			return out, nil
		}
		s.d.Telemetry.ImageCache(false)
	}

	data, err := s.load(ctx, att)
	if err != nil {
		return out, err
	}
	img := port.ImageInput{MediaType: att.MediaType, Bytes: data, Width: att.Width, Height: att.Height}
	spec := stepSpec[imageanalysis.AdultCheck]{
		ticketID: in.TicketID, step: StepAdultCheck, tier: resultmeta.TierAdultCheck, stage: stage,
		prompt: prompt, userText: AdultInstruction, extraTokens: tiles(att),
		attachmentID: &att.ID,
		invoke:       s.invokeImage(img),
		validate: func(resp port.ModelResponse, meta resultmeta.ResultMeta) (imageanalysis.AdultCheck, validate.Report, *validate.Failure) {
			return validate.AdultCheck(resp, att.SanitizedSHA256, s.imageMeta(att, meta))
		},
	}
	seq, err := runSequence(ctx, r, spec)
	if f, handled := s.levelError(err, resultmeta.TierAdultCheck, stage); handled {
		out.failure = f
		return out, nil
	} else if err != nil {
		return out, err
	}
	if !seq.ok {
		f := policy.FailureCode(seq.failure)
		out.failure = &f
		return out, nil
	}
	out.value = &seq.value
	return out, nil
}

// levelError turns a *RetryError of a level above the fast one into the failure llm_unavailable
// (02 sections 4.1, 5.1, 5.1.1: the stronger level that cannot answer gives uncertain, not a job
// retry). For the fast level it is not handled and the error goes to the caller.
func (s *ImageStep) levelError(err error, tier resultmeta.Tier, stage routing.Stage) (*policy.FailureCode, bool) {
	var retry *RetryError
	if tier == resultmeta.TierFast || !errors.As(err, &retry) {
		return nil, false
	}
	s.d.Logger.Warn("image level unavailable", slog.String("stage", string(stage)), slog.Bool("counted", retry.Counted))
	f := policy.FailureLLMUnavailable
	return &f, true
}

// invokeImage calls the image analyzer of the route with the request of the engine.
func (s *ImageStep) invokeImage(img port.ImageInput) func(context.Context, routing.Route, port.TextRequest) (port.ModelResponse, error) {
	return func(ctx context.Context, route routing.Route, req port.TextRequest) (port.ModelResponse, error) {
		a, err := s.d.Registry.Image(route.ID)
		if err != nil {
			return port.ModelResponse{}, err
		}
		return a.AnalyzeImage(ctx, port.ImageRequest{TextRequest: req, Image: img})
	}
}

func (s *ImageStep) load(ctx context.Context, att ImageAttachment) ([]byte, error) {
	if att.Load == nil {
		return nil, fmt.Errorf("triage: attachment %s has no loader", att.ID)
	}
	data, err := att.Load(ctx)
	if err != nil {
		return nil, fmt.Errorf("load sanitized image: %w", err)
	}
	return data, nil
}

// cachedAnalysis looks the analysis up for every route of the plan of the stage, in order (03
// section 4.1 step 2), and returns the first hit with the position of its route in the plan.
func (s *ImageStep) cachedAnalysis(ctx context.Context, att ImageAttachment, stage routing.Stage,
	p prompts.Prompt) (imageanalysis.ImageAnalysis, int, bool, error) {
	for i, id := range s.d.Routing.Plan(stage) {
		key, ok := s.cacheKey(att, id, p)
		if !ok {
			continue
		}
		hit, found, err := s.d.Cache.FindAnalysis(ctx, key)
		if err != nil {
			return imageanalysis.ImageAnalysis{}, 0, false, fmt.Errorf("image cache lookup: %w", err)
		}
		if found {
			return hit, i, true, nil
		}
	}
	return imageanalysis.ImageAnalysis{}, 0, false, nil
}

// cacheKey is the cache key of the attachment for the route; ok is false for a route that is not
// configured (the engine reports it when it comes to calling it).
func (s *ImageStep) cacheKey(att ImageAttachment, id routing.RouteID, p prompts.Prompt) (port.ImageCacheKey, bool) {
	fp, ok := s.fingerprint(id)
	if !ok {
		return port.ImageCacheKey{}, false
	}
	return port.ImageCacheKey{
		SanitizedSHA256: att.SanitizedSHA256, RouteFingerprint: fp,
		PromptVersion: p.Version, SchemaVersion: p.SchemaName, SanitizerVersion: att.SanitizerVersion,
	}, true
}

func (s *ImageStep) fingerprint(id routing.RouteID) ([32]byte, bool) {
	route, ok := s.d.Routing.Routes[id]
	if !ok {
		return [32]byte{}, false
	}
	prov, ok := s.d.Routing.Providers[route.Provider]
	if !ok {
		return [32]byte{}, false
	}
	return routing.Fingerprint(route, prov.Adapter), true
}

// relabelMeta is the identity a cached result gets: the route at position depth of the plan.
func (s *ImageStep) relabelMeta(tier resultmeta.Tier, stage routing.Stage, depth int) resultmeta.ResultMeta {
	id := s.d.Routing.Plan(stage)[depth]
	return resultmeta.ResultMeta{
		Tier: tier, RouteID: id, Provider: s.d.Routing.Routes[id].Provider,
		RoutingVersion: s.d.Routing.RoutingVersion, FallbackDepth: depth,
	}
}

// imageMeta adds the sanitizer version and the fingerprint of the answering route to the meta.
func (s *ImageStep) imageMeta(att ImageAttachment, meta resultmeta.ResultMeta) imageanalysis.Meta {
	fp, _ := s.fingerprint(meta.RouteID)
	return imageanalysis.Meta{ResultMeta: meta, SanitizerVersion: att.SanitizerVersion, RouteFingerprint: fp}
}

// tiles is the extra token estimate of the image of the attachment (03 section 6.5).
func tiles(att ImageAttachment) int {
	return ((att.Width + pixelsPerTile - 1) / pixelsPerTile) * ((att.Height + pixelsPerTile - 1) / pixelsPerTile)
}

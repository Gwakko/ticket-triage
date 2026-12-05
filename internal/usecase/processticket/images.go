package processticket

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/Gwakko/ticket-triage/internal/domain/attachment"
	"github.com/Gwakko/ticket-triage/internal/domain/imageanalysis"
	"github.com/Gwakko/ticket-triage/internal/domain/policy"
	"github.com/Gwakko/ticket-triage/internal/domain/resultmeta"
	"github.com/Gwakko/ticket-triage/internal/domain/ticket"
	"github.com/Gwakko/ticket-triage/internal/prompts"
	"github.com/Gwakko/ticket-triage/internal/usecase/port"
	"github.com/Gwakko/ticket-triage/internal/usecase/routing"
	"github.com/Gwakko/ticket-triage/internal/usecase/triage"
	"github.com/Gwakko/ticket-triage/internal/usecase/triage/images"
)

// Audit actions and the outbox event of the attachments (01 section 5.6, 04 section 6).
const (
	actionSanitized        = "attachment.sanitized"
	actionRejected         = "attachment.rejected"
	actionSkipped          = "attachment.skipped"
	actionImageAnalyzed    = "image.analyzed"
	actionQuarantined      = "attachment.quarantined"
	eventAttachmentQuarant = "attachment.quarantined"
)

// sanitizedKeyPrefix is the BlobStore prefix of the sanitized bytes: sanitized/<sha256 hex>, shared
// by identical images (01 section 5.1).
const sanitizedKeyPrefix = "sanitized/"

// ImageDeps wires the attachment pipeline of the worker: the sanitization of the originals (03
// section 3.2) and, with the image stages of the routing, the image analysis (03 section 4.1). The
// handler without ImageDeps leaves the attachments as they are (pending).
type ImageDeps struct {
	Blobs     port.BlobStore
	Sanitizer port.ImageSanitizer
}

func (d ImageDeps) validate() error {
	switch {
	case d.Blobs == nil:
		return errors.New("processticket: blob store is required for the image pipeline")
	case d.Sanitizer == nil:
		return errors.New("processticket: image sanitizer is required for the image pipeline")
	}
	return nil
}

// imageVersions are the prompt and schema versions of the current image prompts.
func imageVersions() port.ImageVersions {
	return port.ImageVersions{
		AnalysisPrompt: prompts.ImageVersion, AnalysisSchema: prompts.ImageAnalysisSchemaName,
		AdultPrompt: prompts.AdultVersion, AdultSchema: prompts.AdultCheckSchemaName,
	}
}

// attachmentFinal is what the finalization does with one attachment: the policy facts and, for an
// attachment that is not final yet, the transition to write (03 section 8.1 step 3).
type attachmentFinal struct {
	id    uuid.UUID
	facts policy.AttachmentFacts
	// write is true when the attachment is still pending and must move to facts.State.
	write bool
	// reject is the code of a terminal rejection (03 section 5.4); nil for the states of the analysis.
	reject *attachment.RejectCode
	// verdict is the final verdict of an analyzed attachment; nil when no analysis was obtained.
	verdict *attachment.Verdict
}

func factsOf(plan []attachmentFinal) []policy.AttachmentFacts {
	out := make([]policy.AttachmentFacts, len(plan))
	for i, a := range plan {
		out[i] = a.facts
	}
	return out
}

// planFromStep turns the result of the image step into the plan of the finalization.
func planFromStep(res triage.ImageStepResult, recs []port.AttachmentRecord) []attachmentFinal {
	pending := make(map[uuid.UUID]bool, len(recs))
	for _, r := range recs {
		pending[r.ID] = r.State == attachment.StatePending
	}
	out := make([]attachmentFinal, len(res.Attachments))
	for i, a := range res.Attachments {
		out[i] = attachmentFinal{id: a.ID, facts: a.Facts, write: pending[a.ID], verdict: verdictOf(a.Facts.FinalVerdict)}
	}
	return out
}

func verdictOf(v *imageanalysis.AdultVerdict) *attachment.Verdict {
	if v == nil {
		return nil
	}
	out := attachment.Verdict(*v)
	return &out
}

// sanitizeAll runs S2 for every pending attachment that has no sanitized data yet (03 section 3.2):
// each in its own short fenced transaction, so a rerun of the job continues where it stopped.
// It returns the records as they are after the step.
func (h *Handler) sanitizeAll(ctx context.Context, log *slog.Logger, job port.LeasedJob, recs []port.AttachmentRecord) ([]port.AttachmentRecord, error) {
	out := slices.Clone(recs)
	for i := range out {
		r := &out[i]
		if r.State != attachment.StatePending {
			continue
		}
		if r.Sanitized() {
			// An earlier run may have stopped between saving the sanitized data and deleting the
			// original (03 section 3.2 step 10): the deletion is repeated, a missing file is no error.
			h.deleteOriginal(ctx, log, *r)
			continue
		}
		if err := h.sanitizeOne(ctx, log, job, r); err != nil {
			return out, err
		}
	}
	return out, nil
}

// sanitizeOne reads the original, sanitizes it and saves the outcome: the sanitized file and the
// attachment row (step 9, one short fenced transaction), then the deletion of the original (step 10).
func (h *Handler) sanitizeOne(ctx context.Context, log *slog.Logger, job port.LeasedJob, r *port.AttachmentRecord) error {
	ctx, sp := h.d.Telemetry.Start(ctx, "sanitize_image", port.IntAttr("attachment.ordinal", r.Ordinal))
	defer sp.End()
	data, err := h.d.Images.Blobs.Get(ctx, r.OriginalBlobKey)
	if err != nil {
		return fmt.Errorf("read original: %w", err)
	}
	res, err := h.d.Images.Sanitizer.Sanitize(data)
	var outcome *port.SanitizeError
	switch {
	case errors.As(err, &outcome):
		return h.saveSanitizeOutcome(ctx, log, job, r, outcome)
	case err != nil:
		return fmt.Errorf("sanitize: %w", err)
	}

	key := sanitizedKeyPrefix + hex.EncodeToString(res.SHA256[:])
	if err := h.d.Images.Blobs.Put(ctx, key, res.Bytes); err != nil {
		return fmt.Errorf("write sanitized: %w", err)
	}
	s := attachment.Sanitized{
		SHA256: res.SHA256, MediaType: res.MediaType, Width: res.Width, Height: res.Height,
		Size: int64(len(res.Bytes)), Version: res.Version,
	}
	err = h.d.Tx.InTx(ctx, func(ctx context.Context, tx port.Tx) error {
		if err := h.fence(ctx, tx, job); err != nil {
			return err
		}
		now := h.d.Clock.Now().UTC()
		ok, err := tx.Attachments.SaveSanitized(ctx, r.ID, s, key, res.Animated, now)
		if err != nil {
			return fmt.Errorf("save sanitized attachment: %w", err)
		}
		if !ok {
			return fmt.Errorf("attachment %s is not pending", r.ID)
		}
		return h.auditAttachment(ctx, tx, now, actionSanitized, r, map[string]string{
			"sanitizer_version": s.Version, "sanitized_sha256": hex.EncodeToString(res.SHA256[:]),
			"width": fmt.Sprint(s.Width), "height": fmt.Sprint(s.Height),
		})
	})
	if err != nil {
		return err
	}
	r.SanitizedSHA256, r.SanitizedMediaType, r.SanitizedWidth, r.SanitizedHeight = s.SHA256, s.MediaType, s.Width, s.Height
	r.SanitizedSize, r.SanitizerVersion, r.SanitizedBlobKey, r.Animated = s.Size, s.Version, key, res.Animated
	h.deleteOriginal(ctx, log, *r)
	return nil
}

// saveSanitizeOutcome stores a skip or a rejection of the sanitizer (03 section 3.2 steps 2, 4, 8)
// with the audit record, in one short fenced transaction.
func (h *Handler) saveSanitizeOutcome(ctx context.Context, log *slog.Logger, job port.LeasedJob, r *port.AttachmentRecord, o *port.SanitizeError) error {
	err := h.d.Tx.InTx(ctx, func(ctx context.Context, tx port.Tx) error {
		if err := h.fence(ctx, tx, job); err != nil {
			return err
		}
		now := h.d.Clock.Now().UTC()
		var (
			ok     bool
			err    error
			action string
			code   string
		)
		if o.Skip != "" {
			ok, err = tx.Attachments.MarkSkipped(ctx, r.ID, o.Skip, now)
			action, code = actionSkipped, string(o.Skip)
		} else {
			ok, err = tx.Attachments.MarkRejected(ctx, r.ID, o.Reject, now)
			action, code = actionRejected, string(o.Reject)
		}
		if err != nil {
			return fmt.Errorf("save attachment outcome: %w", err)
		}
		if !ok {
			return fmt.Errorf("attachment %s is not pending", r.ID)
		}
		return h.auditAttachment(ctx, tx, now, action, r, map[string]string{"code": code})
	})
	if err != nil {
		return err
	}
	if o.Skip != "" {
		r.State, r.SkipCode = attachment.StateSkipped, &o.Skip
	} else {
		r.State, r.RejectCode = attachment.StateRejected, &o.Reject
	}
	log.Info("attachment not analyzed", slog.String("attachment_id", r.ID.String()), slog.String("code", o.Error()))
	return nil
}

// deleteOriginal removes original/<attachment_id> after the sanitized data is saved (03 section 3.2
// step 10). A failure is logged and does not affect the processing.
func (h *Handler) deleteOriginal(ctx context.Context, log *slog.Logger, r port.AttachmentRecord) {
	if err := h.d.Images.Blobs.Delete(ctx, r.OriginalBlobKey); err != nil {
		log.Warn("original not deleted", slog.String("attachment_id", r.ID.String()), slog.String("code", "blob_delete_failed"))
	}
}

func (h *Handler) auditAttachment(ctx context.Context, tx port.Tx, now time.Time, action string, r *port.AttachmentRecord, details map[string]string) error {
	id, tid := r.ID, r.TicketID
	if err := tx.Audit.Append(ctx, port.AuditEntry{
		OccurredAt: now, ActorType: port.ActorTypeSystem, ActorID: port.ActorIDSystem, Action: action,
		TicketID: &tid, AttachmentID: &id, Details: details,
	}); err != nil {
		return fmt.Errorf("append audit: %w", err)
	}
	return nil
}

// processImages runs S2 and S3 for the attachments of the ticket and returns the result of the
// image step. Every result is saved as soon as it is final (03 section 4.1 step 4), every attempt
// is accounted in llm_calls.
func (h *Handler) processImages(ctx context.Context, log *slog.Logger, job port.LeasedJob, t ticket.Ticket,
	reg port.AnalyzerRegistry, budget port.BudgetMeter, in inputs) (triage.ImageStepResult, []port.AttachmentRecord, error) {
	recs, err := h.sanitizeAll(ctx, log, job, in.records)
	if err != nil {
		return triage.ImageStepResult{}, recs, err
	}
	step, err := triage.NewImageStep(triage.ImageStepDeps{
		Registry: reg, Routing: h.d.Triage.Routing, Masker: h.d.Triage.Masker, Cache: txCache{h: h},
		Clock: h.d.Clock, Audit: shortAudit{h: h}, Logger: h.d.Logger, Policy: h.d.Policy, Telemetry: h.d.Telemetry,
	})
	if err != nil {
		return triage.ImageStepResult{}, recs, err
	}
	res, err := step.Analyze(ctx, triage.ImageStepInput{
		TicketID: t.ID, Attachments: h.stepAttachments(recs, in.levels), Budget: budget,
		OnCall: h.recordCall,
		OnResult: func(ctx context.Context, lr triage.ImageLevelResult) error {
			return h.saveLevel(ctx, job, t.ID, lr)
		},
	})
	return res, recs, err
}

// stepAttachments builds the input of the image step: the stored levels of every attachment and a
// loader of its sanitized bytes (called only when a model call is needed).
func (h *Handler) stepAttachments(recs []port.AttachmentRecord, levels []port.StoredImageLevel) []triage.ImageAttachment {
	out := make([]triage.ImageAttachment, 0, len(recs))
	for _, r := range recs {
		a := triage.ImageAttachment{ID: r.ID, Ordinal: r.Ordinal, State: r.State, Animated: r.Animated}
		if r.State == attachment.StatePending {
			key := r.SanitizedBlobKey
			if key == "" {
				key = sanitizedKeyPrefix + hex.EncodeToString(r.SanitizedSHA256[:])
			}
			a.SanitizedSHA256, a.SanitizerVersion, a.MediaType = r.SanitizedSHA256, r.SanitizerVersion, r.SanitizedMediaType
			a.Width, a.Height = r.SanitizedWidth, r.SanitizedHeight
			a.Load = func(ctx context.Context) ([]byte, error) { return h.d.Images.Blobs.Get(ctx, key) }
			for _, l := range levels {
				if l.AttachmentID != r.ID {
					continue
				}
				switch {
				case l.Analysis != nil && l.Tier == resultmeta.TierFast:
					a.StoredFast = l.Analysis
				case l.Analysis != nil && l.Tier == resultmeta.TierStrong:
					a.StoredStrong = l.Analysis
				case l.AdultCheck != nil:
					a.StoredAdultCheck = l.AdultCheck
				}
			}
		}
		out = append(out, a)
	}
	return out
}

// saveLevel saves one level result in its own short transaction fenced by the lease token: the
// cache row, the attachment row and the audit record image.analyzed (03 section 4.1 step 4).
func (h *Handler) saveLevel(ctx context.Context, job port.LeasedJob, ticketID uuid.UUID, lr triage.ImageLevelResult) error {
	return h.d.Tx.InTx(ctx, func(ctx context.Context, tx port.Tx) error {
		if err := h.fence(ctx, tx, job); err != nil {
			return err
		}
		id, err := h.d.IDs.NewID()
		if err != nil {
			return fmt.Errorf("generate image result id: %w", err)
		}
		now := h.d.Clock.Now().UTC()
		isNew, err := tx.ImageAnalyses.SaveLevel(ctx, port.NewImageLevel{
			ID: id, AttachmentID: lr.AttachmentID, Analysis: lr.Analysis, AdultCheck: lr.AdultCheck, CacheHit: lr.CacheHit, CreatedAt: now,
		})
		if err != nil {
			return fmt.Errorf("save image result: %w", err)
		}
		if !isNew {
			return nil
		}
		var (
			m       imageanalysis.Meta
			verdict imageanalysis.AdultVerdict
		)
		if lr.Analysis != nil {
			m, verdict = lr.Analysis.Meta, lr.Analysis.AdultContent
		} else {
			m, verdict = lr.AdultCheck.Meta, lr.AdultCheck.AdultContent
		}
		aid := lr.AttachmentID
		if err := tx.Audit.Append(ctx, port.AuditEntry{
			OccurredAt: now, ActorType: port.ActorTypeSystem, ActorID: port.ActorIDSystem, Action: actionImageAnalyzed,
			TicketID: &ticketID, AttachmentID: &aid,
			Details: map[string]string{
				"tier": string(lr.Tier), "provider": m.Provider, "model_id": m.ModelID, "route_id": string(m.RouteID),
				"routing_version": m.RoutingVersion, "fallback_depth": fmt.Sprint(m.FallbackDepth),
				"prompt_version": m.PromptVersion, "schema_version": m.SchemaVersion, "adult_content": string(verdict),
				"cache_hit": fmt.Sprint(lr.CacheHit),
			},
		}); err != nil {
			return fmt.Errorf("append audit: %w", err)
		}
		return nil
	})
}

// txCache is the read side of the image cache, each lookup in its own short transaction.
type txCache struct{ h *Handler }

var _ port.ImageAnalysisCache = txCache{}

func (c txCache) FindAnalysis(ctx context.Context, key port.ImageCacheKey) (a imageanalysis.ImageAnalysis, ok bool, err error) {
	err = c.h.d.Tx.InTx(ctx, func(ctx context.Context, tx port.Tx) error {
		var ferr error
		a, ok, ferr = tx.ImageAnalyses.FindAnalysis(ctx, key)
		return ferr
	})
	return a, ok, err
}

func (c txCache) FindAdultCheck(ctx context.Context, key port.ImageCacheKey) (a imageanalysis.AdultCheck, ok bool, err error) {
	err = c.h.d.Tx.InTx(ctx, func(ctx context.Context, tx port.Tx) error {
		var ferr error
		a, ok, ferr = tx.ImageAnalyses.FindAdultCheck(ctx, key)
		return ferr
	})
	return a, ok, err
}

// storedPlan is the plan of the terminal finalization (03 section 5.4), built from what the
// database holds, without any call: an attachment without sanitized data is rejected with
// processing_failed; a missing analysis, escalation or adult check becomes the failure of the
// terminal code. Without the image pipeline the attachments are read as they are.
func (h *Handler) storedPlan(ctx context.Context, tx port.Tx, t ticket.Ticket, code string) ([]attachmentFinal, error) {
	if h.d.Images == nil {
		facts, err := attachmentFacts(ctx, tx, t.ID)
		if err != nil {
			return nil, err
		}
		out := make([]attachmentFinal, len(facts))
		for i, f := range facts {
			out[i] = attachmentFinal{facts: f}
		}
		return out, nil
	}
	recs, err := tx.Attachments.ListRecords(ctx, t.ID)
	if err != nil {
		return nil, fmt.Errorf("list attachments: %w", err)
	}
	levels, err := tx.ImageAnalyses.ListLevels(ctx, t.ID, imageVersions())
	if err != nil {
		return nil, fmt.Errorf("list image results: %w", err)
	}
	failure := failureFor(code)
	cfg := h.d.Policy
	rc := h.d.Triage.Routing
	out := make([]attachmentFinal, 0, len(recs))
	for _, r := range recs {
		switch {
		case r.State != attachment.StatePending:
			out = append(out, attachmentFinal{id: r.ID, facts: policy.AttachmentFacts{State: r.State}})
		case !r.Sanitized():
			reject := attachment.RejectProcessingFailed
			out = append(out, attachmentFinal{
				id: r.ID, facts: policy.AttachmentFacts{State: attachment.StateRejected}, write: true, reject: &reject,
			})
		default:
			l := policy.ImageLevels{AdultCheckConfigured: rc.StageConfigured(routing.StageImageAdultCheck)}
			for _, s := range levels {
				if s.AttachmentID != r.ID {
					continue
				}
				switch {
				case s.Analysis != nil && s.Tier == resultmeta.TierFast:
					l.Fast = s.Analysis
				case s.Analysis != nil && s.Tier == resultmeta.TierStrong:
					l.Strong = s.Analysis
				case s.AdultCheck != nil:
					l.AdultCheck = s.AdultCheck
				}
			}
			pf := failure
			if l.Fast == nil {
				l.FastFailure = &pf
			} else {
				if l.Strong == nil && policy.ShouldEscalateImage(*l.Fast, cfg, rc.StageConfigured(routing.StageImageEscalate)) {
					l.StrongFailure = &pf
				}
				if l.AdultCheck == nil && policy.ShouldRunAdultCheck(l, cfg) {
					l.AdultCheckFailure = &pf
				}
			}
			a := images.Assess(l, attachment.StatePending, r.Animated, cfg)
			out = append(out, attachmentFinal{id: r.ID, facts: a.Facts, write: true, verdict: verdictOf(a.Facts.FinalVerdict)})
		}
	}
	return out, nil
}

// applyPlan writes the states of the attachments (03 section 8.1 step 3) and the audit record
// attachment.quarantined for every quarantined one.
func (h *Handler) applyPlan(ctx context.Context, tx port.Tx, t ticket.Ticket, now time.Time, plan []attachmentFinal) error {
	for _, a := range plan {
		if !a.write {
			continue
		}
		var (
			ok  bool
			err error
		)
		if a.reject != nil {
			ok, err = tx.Attachments.MarkRejected(ctx, a.id, *a.reject, now)
		} else {
			ok, err = tx.Attachments.SetOutcome(ctx, a.id, a.facts.State, a.verdict, now)
		}
		if err != nil {
			return fmt.Errorf("store attachment state: %w", err)
		}
		if !ok {
			return fmt.Errorf("attachment %s is not pending", a.id)
		}
		id, tid := a.id, t.ID
		switch {
		case a.reject != nil:
			err = tx.Audit.Append(ctx, port.AuditEntry{
				OccurredAt: now, ActorType: port.ActorTypeSystem, ActorID: port.ActorIDSystem, Action: actionRejected,
				TicketID: &tid, AttachmentID: &id, Details: map[string]string{"code": string(*a.reject)},
			})
		case a.facts.State == attachment.StateQuarantined:
			verdict := "none"
			if a.verdict != nil {
				verdict = string(*a.verdict)
			}
			err = tx.Audit.Append(ctx, port.AuditEntry{
				OccurredAt: now, ActorType: port.ActorTypeSystem, ActorID: port.ActorIDSystem, Action: actionQuarantined,
				TicketID: &tid, AttachmentID: &id, Details: map[string]string{"verdict": verdict, "by": "system"},
			})
		}
		if err != nil {
			return fmt.Errorf("append audit: %w", err)
		}
	}
	return nil
}

// imageReasons are the reasons of the decision that concern attachments, for the event
// attachment.quarantined (04 section 6).
func imageReasons(d policy.Decision) []string {
	out := []string{}
	for _, r := range d.Reasons {
		if s := string(r); strings.HasPrefix(s, "image_") || s == string(policy.ReasonAttachmentUnprocessable) {
			out = append(out, s)
		}
	}
	return out
}

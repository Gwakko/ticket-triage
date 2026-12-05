//go:build integration

package postgres_test

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/Gwakko/ticket-triage/internal/adapter/postgres"
	"github.com/Gwakko/ticket-triage/internal/domain/attachment"
	"github.com/Gwakko/ticket-triage/internal/domain/classification"
	"github.com/Gwakko/ticket-triage/internal/domain/imageanalysis"
	"github.com/Gwakko/ticket-triage/internal/domain/resultmeta"
	"github.com/Gwakko/ticket-triage/internal/usecase/port"
)

func TestAttachmentRepo_SanitizedDataAndTheStateTransitionsOfThePendingAttachment(t *testing.T) {
	in := newIntake(t)
	out, err := in.uc.Execute(context.Background(), submitInput("img-key-00000001", "text", pngFile(t, "a.png", 40, 30), pngFile(t, "b.png", 40, 31)))
	require.NoError(t, err)
	store := postgres.NewStore(in.pool)
	ctx := context.Background()
	now := in.clock.Now()

	var recs []port.AttachmentRecord
	require.NoError(t, store.InTx(ctx, func(ctx context.Context, tx port.Tx) error {
		var err error
		recs, err = tx.Attachments.ListRecords(ctx, out.TicketID)
		return err
	}))
	require.Len(t, recs, 2)
	require.False(t, recs[0].Sanitized())
	require.Equal(t, "original/"+recs[0].ID.String(), recs[0].OriginalBlobKey)

	sha := [32]byte{9, 9}
	require.NoError(t, store.InTx(ctx, func(ctx context.Context, tx port.Tx) error {
		ok, err := tx.Attachments.SaveSanitized(ctx, recs[0].ID, attachment.Sanitized{
			SHA256: sha, MediaType: attachment.MediaPNG, Width: 40, Height: 30, Size: 123, Version: "s1",
		}, "sanitized/09", true, now)
		require.NoError(t, err)
		require.True(t, ok)
		// A pending attachment without sanitized data cannot get an outcome.
		ok, err = tx.Attachments.SetOutcome(ctx, recs[1].ID, attachment.StateClear, nil, now)
		require.NoError(t, err)
		require.False(t, ok)
		ok, err = tx.Attachments.MarkSkipped(ctx, recs[1].ID, attachment.SkipImageTooSmall, now)
		require.NoError(t, err)
		require.True(t, ok)
		return nil
	}))

	require.NoError(t, store.InTx(ctx, func(ctx context.Context, tx port.Tx) error {
		got, err := tx.Attachments.ListRecords(ctx, out.TicketID)
		require.NoError(t, err)
		a := got[0]
		require.True(t, a.Sanitized())
		require.Equal(t, sha, a.SanitizedSHA256)
		require.Equal(t, attachment.MediaPNG, a.SanitizedMediaType)
		require.Equal(t, []int{40, 30}, []int{a.SanitizedWidth, a.SanitizedHeight})
		require.EqualValues(t, 123, a.SanitizedSize)
		require.Equal(t, "sanitized/09", a.SanitizedBlobKey)
		require.True(t, a.Animated, "the flag comes from the decoder")
		require.Equal(t, attachment.StatePending, a.State)
		require.Equal(t, attachment.StateSkipped, got[1].State)
		require.Equal(t, attachment.SkipImageTooSmall, *got[1].SkipCode)

		v := attachment.VerdictSuggestive
		ok, err := tx.Attachments.SetOutcome(ctx, a.ID, attachment.StateRestricted, &v, now)
		require.NoError(t, err)
		require.True(t, ok)
		// Neither a second outcome nor a rejection moves a state that is not pending.
		ok, err = tx.Attachments.SetOutcome(ctx, a.ID, attachment.StateClear, &v, now)
		require.NoError(t, err)
		require.False(t, ok)
		ok, err = tx.Attachments.MarkRejected(ctx, a.ID, attachment.RejectDecodeFailed, now)
		require.NoError(t, err)
		require.False(t, ok)
		ok, err = tx.Attachments.SaveSanitized(ctx, a.ID, attachment.Sanitized{SHA256: sha, MediaType: attachment.MediaPNG, Width: 1, Height: 1, Size: 1, Version: "s1"}, "k", false, now)
		require.NoError(t, err)
		require.False(t, ok)
		return nil
	}))
	require.Equal(t, 1, count(t, in.pool, `SELECT count(*) FROM attachments WHERE ticket_id = $1 AND state = 'restricted' AND final_verdict = 'suggestive'`, out.TicketID))

	// An analysis that failed leaves the verdict empty (the column is nullable).
	var third port.AttachmentRecord
	out2, err := in.uc.Execute(context.Background(), submitInput("img-key-00000002", "text", pngFile(t, "c.png", 40, 32)))
	require.NoError(t, err)
	require.NoError(t, store.InTx(ctx, func(ctx context.Context, tx port.Tx) error {
		recs, err := tx.Attachments.ListRecords(ctx, out2.TicketID)
		require.NoError(t, err)
		third = recs[0]
		_, err = tx.Attachments.SaveSanitized(ctx, third.ID, attachment.Sanitized{SHA256: sha, MediaType: attachment.MediaJPEG, Width: 2, Height: 2, Size: 2, Version: "s1"}, "k", false, now)
		require.NoError(t, err)
		ok, err := tx.Attachments.SetOutcome(ctx, third.ID, attachment.StateRestricted, nil, now)
		require.NoError(t, err)
		require.True(t, ok)
		return nil
	}))
	require.Equal(t, 1, count(t, in.pool, `SELECT count(*) FROM attachments WHERE id = $1 AND state = 'restricted' AND final_verdict IS NULL`, third.ID))
}

func analysisOf(t *testing.T, sha [32]byte, route string, tier resultmeta.Tier, fp byte, prompt string) imageanalysis.ImageAnalysis {
	t.Helper()
	a, err := imageanalysis.New(imageanalysis.Fields{
		SanitizedSHA256: sha, ContentType: imageanalysis.ContentScreenshot, Description: "An order page.",
		Objects: []string{"page"}, VisibleText: "order [CARD_1]", TextLanguage: classification.LanguageCode("en"),
		AdultContent: imageanalysis.AdultSafe, AdultConfidence: 0.97, MinorIndicator: imageanalysis.MinorNone,
		SensitiveFlags: []imageanalysis.SensitiveFlag{imageanalysis.FlagPaymentCard}, Reason: "Plain screenshot.",
	}, imageanalysis.Meta{
		ResultMeta: resultmeta.ResultMeta{
			Tier: tier, RouteID: resultmeta.RouteID(route), Provider: "fake", ModelID: "fake-fast",
			PromptVersion: prompt, SchemaVersion: "image_analysis.v1", RoutingVersion: "r1",
		},
		SanitizerVersion: "s1", RouteFingerprint: [32]byte{fp},
	})
	require.NoError(t, err)
	return a
}

func TestImageAnalysisRepo_SavesOnceServesTheCacheAndListsTheLevelsOfTheCurrentVersions(t *testing.T) {
	in := newIntake(t)
	store := postgres.NewStore(in.pool)
	ctx := context.Background()
	out, err := in.uc.Execute(ctx, submitInput("img-key-00000003", "text", pngFile(t, "a.png", 40, 30)))
	require.NoError(t, err)
	var att uuid.UUID
	require.NoError(t, store.InTx(ctx, func(ctx context.Context, tx port.Tx) error {
		recs, err := tx.Attachments.ListRecords(ctx, out.TicketID)
		att = recs[0].ID
		return err
	}))
	sha := [32]byte{7}
	fast := analysisOf(t, sha, "fake.fast.image", resultmeta.TierFast, 1, "image.v1")

	save := func(l port.NewImageLevel) bool {
		var isNew bool
		require.NoError(t, store.InTx(ctx, func(ctx context.Context, tx port.Tx) error {
			l.ID, l.AttachmentID, l.CreatedAt = uuid.New(), att, in.clock.Now()
			var err error
			isNew, err = tx.ImageAnalyses.SaveLevel(ctx, l)
			return err
		}))
		return isNew
	}
	require.True(t, save(port.NewImageLevel{Analysis: &fast}))
	require.False(t, save(port.NewImageLevel{Analysis: &fast}), "the attachment row is saved once")
	require.Equal(t, 1, count(t, in.pool, `SELECT count(*) FROM image_analyses`))

	// The same result obtained again for another tier under a renamed route (a cache hit of the
	// strong level): the cache row is kept, the attachment row has the name of the current plan.
	renamed := analysisOf(t, sha, "fake.renamed.image", resultmeta.TierStrong, 1, "image.v1")
	require.True(t, save(port.NewImageLevel{Analysis: &renamed, CacheHit: true}))
	require.Equal(t, 1, count(t, in.pool, `SELECT count(*) FROM image_analyses`), "no second cache row for the same key")
	require.Equal(t, 2, count(t, in.pool, `SELECT count(*) FROM attachment_analyses WHERE attachment_id = $1`, att))

	// The adult check is a separate kind of row.
	check, err := imageanalysis.NewAdultCheck(imageanalysis.AdultCheckFields{
		SanitizedSHA256: sha, AdultContent: imageanalysis.AdultSafe, AdultConfidence: 0.99, MinorIndicator: imageanalysis.MinorNone, Reason: "Independent check.",
	}, imageanalysis.Meta{
		ResultMeta: resultmeta.ResultMeta{
			Tier: resultmeta.TierAdultCheck, RouteID: "fake.check.image", Provider: "fake", ModelID: "fake-check",
			PromptVersion: "adult.v1", SchemaVersion: "adult_check.v1", RoutingVersion: "r1",
		},
		SanitizerVersion: "s1", RouteFingerprint: [32]byte{2},
	})
	require.NoError(t, err)
	require.True(t, save(port.NewImageLevel{AdultCheck: &check}))

	key := port.ImageCacheKey{SanitizedSHA256: sha, RouteFingerprint: [32]byte{1}, PromptVersion: "image.v1", SchemaVersion: "image_analysis.v1", SanitizerVersion: "s1"}
	require.NoError(t, store.InTx(ctx, func(ctx context.Context, tx port.Tx) error {
		got, ok, err := tx.ImageAnalyses.FindAnalysis(ctx, key)
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, fast.Fields, got.Fields, "the stored result reads back, with the masked text")
		require.Equal(t, resultmeta.RouteID("fake.fast.image"), got.Meta.RouteID, "the row keeps the route that obtained it first")
		require.Equal(t, [32]byte{1}, got.Meta.RouteFingerprint)

		other := key
		other.RouteFingerprint = [32]byte{3}
		_, ok, err = tx.ImageAnalyses.FindAnalysis(ctx, other)
		require.NoError(t, err)
		require.False(t, ok, "another fingerprint misses")
		other = key
		other.PromptVersion = "image.v0"
		_, ok, err = tx.ImageAnalyses.FindAnalysis(ctx, other)
		require.NoError(t, err)
		require.False(t, ok, "another prompt version misses (EC-45)")

		ckey := port.ImageCacheKey{SanitizedSHA256: sha, RouteFingerprint: [32]byte{2}, PromptVersion: "adult.v1", SchemaVersion: "adult_check.v1", SanitizerVersion: "s1"}
		c, ok, err := tx.ImageAnalyses.FindAdultCheck(ctx, ckey)
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, check.AdultCheckFields, c.AdultCheckFields)
		_, ok, err = tx.ImageAnalyses.FindAnalysis(ctx, ckey)
		require.NoError(t, err)
		require.False(t, ok, "kinds do not mix")

		levels, err := tx.ImageAnalyses.ListLevels(ctx, out.TicketID, port.ImageVersions{
			AnalysisPrompt: "image.v1", AnalysisSchema: "image_analysis.v1", AdultPrompt: "adult.v1", AdultSchema: "adult_check.v1",
		})
		require.NoError(t, err)
		require.Len(t, levels, 3)
		byTier := map[resultmeta.Tier]port.StoredImageLevel{}
		for _, l := range levels {
			byTier[l.Tier] = l
		}
		require.Equal(t, resultmeta.RouteID("fake.fast.image"), byTier[resultmeta.TierFast].Analysis.Meta.RouteID)
		strong := byTier[resultmeta.TierStrong]
		require.True(t, strong.CacheHit)
		require.Equal(t, resultmeta.RouteID("fake.renamed.image"), strong.Analysis.Meta.RouteID, "the route of this attachment, not of the cache row")
		require.NotNil(t, byTier[resultmeta.TierAdultCheck].AdultCheck)

		old, err := tx.ImageAnalyses.ListLevels(ctx, out.TicketID, port.ImageVersions{
			AnalysisPrompt: "image.v2", AnalysisSchema: "image_analysis.v1", AdultPrompt: "adult.v1", AdultSchema: "adult_check.v1",
		})
		require.NoError(t, err)
		require.Len(t, old, 1, "results of other prompt versions are not used")
		return nil
	}))
}

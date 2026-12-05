package getticket_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/Gwakko/ticket-triage/internal/domain/apperr"
	"github.com/Gwakko/ticket-triage/internal/domain/attachment"
	"github.com/Gwakko/ticket-triage/internal/domain/classification"
	"github.com/Gwakko/ticket-triage/internal/domain/imageanalysis"
	"github.com/Gwakko/ticket-triage/internal/domain/policy"
	"github.com/Gwakko/ticket-triage/internal/domain/resultmeta"
	"github.com/Gwakko/ticket-triage/internal/domain/review"
	"github.com/Gwakko/ticket-triage/internal/domain/ticket"
	"github.com/Gwakko/ticket-triage/internal/testkit/memstore"
	"github.com/Gwakko/ticket-triage/internal/usecase/getticket"
	"github.com/Gwakko/ticket-triage/internal/usecase/port"
)

var (
	start    = time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
	owner    = port.Actor{KeyName: "svc-intake", Role: port.RoleIntake}
	other    = port.Actor{KeyName: "svc-intake-b", Role: port.RoleIntake}
	reviewer = port.Actor{KeyName: "svc-reviewer", Role: port.RoleReviewer}
)

func seed(t *testing.T) (*memstore.Store, *getticket.UseCase, ticket.Ticket) {
	t.Helper()
	store := memstore.New()
	tk := store.AddTicket(owner.KeyName, ticket.StatusProcessing, start)
	verdict := attachment.VerdictSafe
	store.Attachments[tk.ID] = []port.AttachmentView{
		{ID: uuid.New(), Ordinal: 0, Filename: "a.png", State: attachment.StateClear, FinalVerdict: &verdict},
		{ID: uuid.New(), Ordinal: 1, Filename: "b.png", State: attachment.StatePending},
	}
	return store, getticket.New(getticket.Deps{Tx: store}), tk
}

func TestGet_IntakeSeesItsTicketWithoutReviewerFields(t *testing.T) {
	store, uc, tk := seed(t)
	cancelAt := start.Add(time.Minute)
	tk.CancelRequestedAt = &cancelAt
	store.SetTicket(tk)

	out, err := uc.Execute(context.Background(), getticket.Input{Actor: owner, TicketID: tk.ID})
	require.NoError(t, err)
	require.Equal(t, tk.ID, out.TicketID)
	require.Equal(t, ticket.StatusProcessing, out.Status)
	require.Equal(t, ticket.Channel("email"), out.Channel)
	require.Equal(t, ticket.CustomerID("cust-1"), out.CustomerID)
	require.Equal(t, start, out.CreatedAt)
	require.Nil(t, out.DecidedAt)
	require.Nil(t, out.DuplicateOf)
	require.True(t, out.CancelRequested)

	stored := store.Attachments[tk.ID]
	require.Len(t, out.Attachments, 2)
	for i, a := range out.Attachments {
		require.Equal(t, stored[i].ID, a.ID)
		require.Equal(t, stored[i].Ordinal, a.Ordinal)
		require.Equal(t, stored[i].State, a.State)
		require.Nil(t, a.Filename, "filename is for the reviewer role only")
		require.Nil(t, a.FinalVerdict, "final_verdict is for the reviewer role only")
	}
}

func TestGet_ReviewerSeesAnyTicketWithFilenameAndVerdict(t *testing.T) {
	_, uc, tk := seed(t)

	out, err := uc.Execute(context.Background(), getticket.Input{Actor: reviewer, TicketID: tk.ID})
	require.NoError(t, err)
	require.Len(t, out.Attachments, 2)
	require.Equal(t, "a.png", *out.Attachments[0].Filename)
	require.Equal(t, attachment.VerdictSafe, *out.Attachments[0].FinalVerdict)
	require.Equal(t, "b.png", *out.Attachments[1].Filename)
	require.Nil(t, out.Attachments[1].FinalVerdict)
}

func TestGet_TicketOfAnotherClientIsNotFound(t *testing.T) {
	_, uc, tk := seed(t)
	_, err := uc.Execute(context.Background(), getticket.Input{Actor: other, TicketID: tk.ID})
	require.True(t, apperr.Is(err, apperr.TicketNotFound), "got %v", err)
}

func TestGet_UnknownTicketIsNotFound(t *testing.T) {
	_, uc, _ := seed(t)
	_, err := uc.Execute(context.Background(), getticket.Input{Actor: reviewer, TicketID: uuid.New()})
	require.True(t, apperr.Is(err, apperr.TicketNotFound), "got %v", err)
}

func TestGet_TicketWithoutAttachmentsHasAnEmptyList(t *testing.T) {
	store := memstore.New()
	tk := store.AddTicket(owner.KeyName, ticket.StatusQueued, start)
	out, err := getticket.New(getticket.Deps{Tx: store}).Execute(context.Background(), getticket.Input{Actor: owner, TicketID: tk.ID})
	require.NoError(t, err)
	require.NotNil(t, out.Attachments)
	require.Empty(t, out.Attachments)
}

func TestGet_DecidedTicketShowsDecisionTime(t *testing.T) {
	store := memstore.New()
	tk := store.AddTicket(owner.KeyName, ticket.StatusInReview, start)
	decided := start.Add(time.Hour)
	tk.DecidedAt = &decided
	store.SetTicket(tk)
	out, err := getticket.New(getticket.Deps{Tx: store}).Execute(context.Background(), getticket.Input{Actor: owner, TicketID: tk.ID})
	require.NoError(t, err)
	require.Equal(t, decided, *out.DecidedAt)
	require.Equal(t, ticket.StatusInReview, out.Status)
}

// seedDecided stores a decided ticket with both classification tiers, a decision, one analyzed
// attachment (fast and adult-check levels) and an open review item.
func seedDecided(t *testing.T) (*memstore.Store, *getticket.UseCase, ticket.Ticket) {
	t.Helper()
	store := memstore.New()
	tk := store.AddTicket(owner.KeyName, ticket.StatusInReview, start)
	store.AddClassification(tk.ID, memstore.NewClassification(resultmeta.TierFast, func(f *classification.Fields) {
		f.Importance, f.Urgency, f.IsClaim = classification.ImportanceHigh, classification.UrgencyNormal, true
		f.Reason = "fast reason"
	}), start)
	store.AddClassification(tk.ID, memstore.NewClassification(resultmeta.TierStrong, func(f *classification.Fields) {
		f.Category, f.Importance, f.Urgency, f.IsClaim = classification.CategoryRefundRequest, classification.ImportanceLow, classification.UrgencyHigh, false
		f.Action, f.TemplateID = classification.ActionRefund, nil
		f.Reason = "strong reason"
	}), start)
	prio := policy.PriorityHigh
	route := resultmeta.RouteID("fake.strong.classify")
	tier := resultmeta.TierStrong
	store.AddDecision(tk.ID, policy.Decision{
		Outcome: policy.OutcomeNeedsApproval, Reasons: []policy.ReasonCode{policy.ReasonActionRequiresApproval, policy.ReasonClaim},
		Priority: &prio, EffectiveTier: &tier, Action: classification.ActionRefund, PolicyVersion: "p1",
		ThresholdRoute: &route, RoutingVersions: []string{"r1"},
	}, start)
	attID := uuid.New()
	verdict := attachment.VerdictSafe
	store.AddAttachment(port.AttachmentRecord{Attachment: attachment.Attachment{
		ID: attID, TicketID: tk.ID, Ordinal: 0, Filename: "a.png", State: attachment.StateClear, FinalVerdict: &verdict,
	}})
	meta := func(tier resultmeta.Tier) imageanalysis.Meta {
		return imageanalysis.Meta{ResultMeta: resultmeta.ResultMeta{
			Tier: tier, RouteID: "fake.fast.image", Provider: "fake", ModelID: "fake-fast", PromptVersion: "image.v1",
			SchemaVersion: "image_analysis.v1", RoutingVersion: "r1", FallbackDepth: 1,
		}, SanitizerVersion: "s1"}
	}
	an, err := imageanalysis.New(imageanalysis.Fields{
		ContentType: imageanalysis.ContentPhoto, Description: "a parcel", VisibleText: "[CARD_1] box",
		TextLanguage: "und", AdultContent: imageanalysis.AdultSafe, AdultConfidence: 0.97,
		MinorIndicator: imageanalysis.MinorNone, Reason: "model reason",
	}, meta(resultmeta.TierFast))
	require.NoError(t, err)
	adult, err := imageanalysis.NewAdultCheck(imageanalysis.AdultCheckFields{
		AdultContent: imageanalysis.AdultSafe, AdultConfidence: 0.99, MinorIndicator: imageanalysis.MinorNone, Reason: "check reason",
	}, imageanalysis.Meta{ResultMeta: resultmeta.ResultMeta{
		Tier: resultmeta.TierAdultCheck, RouteID: "fake.check.image", Provider: "fake", ModelID: "fake-check",
		PromptVersion: "adult.v1", SchemaVersion: "adult_check.v1", RoutingVersion: "r1",
	}, SanitizerVersion: "s1"})
	require.NoError(t, err)
	store.ImageLevels = append(store.ImageLevels,
		port.StoredImageLevel{AttachmentID: attID, Tier: resultmeta.TierFast, Analysis: &an},
		port.StoredImageLevel{AttachmentID: attID, Tier: resultmeta.TierAdultCheck, AdultCheck: &adult})
	store.AddReview(tk, review.KindNeedsApproval, review.PriorityHigh, review.Labels{}, start, policy.ReasonClaim)
	return store, getticket.New(getticket.Deps{Tx: store}), tk
}

// 04 section 2.2: decision, effective classification and review for the owner, without the model's
// reason and without anything about the images.
func TestGet_IntakeSeesTheDecisionAndTheEffectiveClassificationWithoutReasons(t *testing.T) {
	_, uc, tk := seedDecided(t)

	out, err := uc.Execute(context.Background(), getticket.Input{Actor: owner, TicketID: tk.ID})
	require.NoError(t, err)

	require.NotNil(t, out.Decision)
	require.Equal(t, policy.OutcomeNeedsApproval, out.Decision.Outcome)
	require.Equal(t, []policy.ReasonCode{policy.ReasonActionRequiresApproval, policy.ReasonClaim}, out.Decision.Reasons)
	require.Equal(t, []string{"r1"}, out.Decision.RoutingVersions)
	require.Equal(t, resultmeta.RouteID("fake.strong.classify"), *out.Decision.ThresholdRoute)

	c := out.Classification
	require.NotNil(t, c)
	// 02 section 1.1: labels from strong; importance and urgency the maximum of both tiers; is_claim the OR.
	require.Equal(t, resultmeta.TierStrong, c.Meta.Tier)
	require.Equal(t, classification.CategoryRefundRequest, c.Category)
	require.Equal(t, classification.ImportanceHigh, c.Importance, "fast said high, strong said low")
	require.Equal(t, classification.UrgencyHigh, c.Urgency, "fast said normal, strong said high")
	require.True(t, c.IsClaim, "fast said claim")
	require.Equal(t, "fake", c.Meta.Provider)
	require.Equal(t, "r1", c.Meta.RoutingVersion)
	require.Nil(t, c.Reason, "the model's reason is for the reviewer only")

	require.NotNil(t, out.Review)
	require.Equal(t, review.StatusOpen, out.Review.Status)
	require.Nil(t, out.Attachments[0].Analysis, "image analyses are for the reviewer only")
	require.Nil(t, out.Attachments[0].Filename)
}

func TestGet_ReviewerGetsTheReasonAndTheAnalysisWithTheNestedAdultCheck(t *testing.T) {
	_, uc, tk := seedDecided(t)

	out, err := uc.Execute(context.Background(), getticket.Input{Actor: reviewer, TicketID: tk.ID})
	require.NoError(t, err)

	require.Equal(t, "strong reason", *out.Classification.Reason, "the reason comes with the labels of the strong tier")
	a := out.Attachments[0].Analysis
	require.NotNil(t, a)
	require.Equal(t, "a parcel", a.Description)
	require.Equal(t, "[CARD_1] box", a.VisibleText, "the masked text")
	require.Equal(t, 1, a.Meta.FallbackDepth)
	require.Equal(t, "fake", a.Meta.Provider)
	require.NotNil(t, a.AdultCheck, "04 section 2.2: the adult check is nested")
	require.Equal(t, "fake.check.image", string(a.AdultCheck.Meta.RouteID))
	require.Equal(t, imageanalysis.AdultSafe, a.AdultCheck.AdultContent)
}

func TestGet_TicketWithoutResultsHasNullDecisionClassificationAndReview(t *testing.T) {
	store := memstore.New()
	tk := store.AddTicket(owner.KeyName, ticket.StatusQueued, start)
	out, err := getticket.New(getticket.Deps{Tx: store}).Execute(context.Background(), getticket.Input{Actor: reviewer, TicketID: tk.ID})
	require.NoError(t, err)
	require.Nil(t, out.Decision)
	require.Nil(t, out.Classification)
	require.Nil(t, out.Review)
}

func TestGet_OnlyTheFastTierIsEffectiveWhenThereIsNoEscalation(t *testing.T) {
	store := memstore.New()
	tk := store.AddTicket(owner.KeyName, ticket.StatusAutoHandled, start)
	store.AddClassification(tk.ID, memstore.NewClassification(resultmeta.TierFast), start)
	out, err := getticket.New(getticket.Deps{Tx: store}).Execute(context.Background(), getticket.Input{Actor: owner, TicketID: tk.ID})
	require.NoError(t, err)
	require.Equal(t, resultmeta.TierFast, out.Classification.Meta.Tier)
	require.Equal(t, classification.ImportanceMedium, out.Classification.Importance)
}

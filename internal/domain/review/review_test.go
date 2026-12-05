package review_test

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/Gwakko/ticket-triage/internal/domain/apperr"
	"github.com/Gwakko/ticket-triage/internal/domain/attachment"
	"github.com/Gwakko/ticket-triage/internal/domain/classification"
	"github.com/Gwakko/ticket-triage/internal/domain/review"
)

var now = time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)

func tmpl(s string) *classification.TemplateID {
	t := classification.TemplateID(s)
	return &t
}

func refundLabels() review.Labels {
	return review.Labels{
		Category: classification.CategoryRefundRequest, Importance: classification.ImportanceMedium,
		Urgency: classification.UrgencyNormal, IsClaim: true, Action: classification.ActionRefund,
	}
}

func overrideLabels() review.Labels {
	return review.Labels{
		Category: classification.CategoryDelivery, Importance: classification.ImportanceMedium,
		Urgency: classification.UrgencyNormal, Action: classification.ActionReplyTemplate, TemplateID: tmpl("order_status"),
	}
}

func openItem(t *testing.T, kind review.Kind, proposed review.Labels) review.ReviewItem {
	t.Helper()
	item, err := review.NewItem(uuid.New(), uuid.New(), kind, review.PriorityHigh, proposed, now)
	require.NoError(t, err)
	return item
}

func code(t *testing.T, err error) apperr.Code {
	t.Helper()
	c, ok := apperr.CodeOf(err)
	require.True(t, ok, "not an apperr: %v", err)
	return c
}

func TestNewItemIsOpenAtVersionOne(t *testing.T) {
	item := openItem(t, review.KindNeedsApproval, refundLabels())
	require.Equal(t, review.StatusOpen, item.Status)
	require.Equal(t, int64(1), item.Version)
	require.Nil(t, item.Resolution)
	require.Nil(t, item.Final)

	_, err := review.NewItem(uuid.New(), uuid.New(), "bogus", review.PriorityHigh, review.Labels{}, now)
	require.Error(t, err)
	_, err = review.NewItem(uuid.New(), uuid.New(), review.KindNeedsHuman, "bogus", review.Labels{}, now)
	require.Error(t, err)
}

func TestPriorityRanksAreFourToOne(t *testing.T) {
	for p, rank := range map[review.Priority]int{
		review.PriorityCritical: 4, review.PriorityHigh: 3, review.PriorityNormal: 2, review.PriorityLow: 1,
	} {
		require.Equal(t, rank, p.Rank(), p)
	}
}

func TestApprovalOfANeedsApprovalItemKeepsTheProposal(t *testing.T) {
	item := openItem(t, review.KindNeedsApproval, refundLabels())
	cmd := review.ResolveCommand{ExpectedVersion: 1, Resolution: review.ResolutionApproved, ResolvedBy: "svc-reviewer", IdempotencyKey: "key-00000001", Note: "  ok  "}

	require.NoError(t, item.Resolve(cmd, now.Add(time.Minute)))

	require.Equal(t, review.StatusResolved, item.Status)
	require.Equal(t, int64(2), item.Version)
	require.Equal(t, review.ResolutionApproved, *item.Resolution)
	require.True(t, item.Final.Equal(refundLabels()), "an approval ends with the proposal")
	require.Equal(t, "svc-reviewer", *item.ResolvedBy)
	require.Equal(t, now.Add(time.Minute), *item.ResolvedAt)
	require.Equal(t, "ok", item.Note)
	require.Equal(t, "key-00000001", item.ResolveIdempotencyKey)
}

func TestResolveRules(t *testing.T) {
	override := overrideLabels()
	badTemplate := refundLabels()
	badTemplate.TemplateID = tmpl("order_status") // 01 section 2.6 rule 4: template_id only with reply_template
	missingTemplate := overrideLabels()
	missingTemplate.TemplateID = nil
	badEnum := overrideLabels()
	badEnum.Category = "fax"

	approvalOf := func(action classification.Action) review.Labels {
		l := refundLabels()
		l.Action = action
		return l
	}
	tests := []struct {
		name     string
		item     review.ReviewItem
		cmd      review.ResolveCommand
		want     apperr.Code
		wantErrf string
	}{
		{"approve needs_human", openItem(t, review.KindNeedsHuman, refundLabels()),
			review.ResolveCommand{ExpectedVersion: 1, Resolution: review.ResolutionApproved}, apperr.ApproveNotAllowed, ""},
		{"approve escalate", openItem(t, review.KindNeedsApproval, approvalOf(classification.ActionEscalate)),
			review.ResolveCommand{ExpectedVersion: 1, Resolution: review.ResolutionApproved}, apperr.ApproveNotAllowed, ""},
		{"approve none", openItem(t, review.KindNeedsApproval, approvalOf(classification.ActionNone)),
			review.ResolveCommand{ExpectedVersion: 1, Resolution: review.ResolutionApproved}, apperr.ApproveNotAllowed, ""},
		{"approve without a proposal", openItem(t, review.KindNeedsApproval, review.Labels{}),
			review.ResolveCommand{ExpectedVersion: 1, Resolution: review.ResolutionApproved}, apperr.ApproveNotAllowed, ""},
		{"approve with final", openItem(t, review.KindNeedsApproval, refundLabels()),
			review.ResolveCommand{ExpectedVersion: 1, Resolution: review.ResolutionApproved, Final: &override}, apperr.ValidationFailed, "final"},
		{"override without final", openItem(t, review.KindNeedsHuman, review.Labels{}),
			review.ResolveCommand{ExpectedVersion: 1, Resolution: review.ResolutionOverridden}, apperr.ValidationFailed, "final"},
		{"override with refund and a template", openItem(t, review.KindNeedsHuman, review.Labels{}),
			review.ResolveCommand{ExpectedVersion: 1, Resolution: review.ResolutionOverridden, Final: &badTemplate}, apperr.ValidationFailed, "final.template_id"},
		{"override reply_template without a template", openItem(t, review.KindNeedsHuman, review.Labels{}),
			review.ResolveCommand{ExpectedVersion: 1, Resolution: review.ResolutionOverridden, Final: &missingTemplate}, apperr.ValidationFailed, "final.template_id"},
		{"override with a bad enum", openItem(t, review.KindNeedsHuman, review.Labels{}),
			review.ResolveCommand{ExpectedVersion: 1, Resolution: review.ResolutionOverridden, Final: &badEnum}, apperr.ValidationFailed, "final.category"},
		{"unknown resolution", openItem(t, review.KindNeedsHuman, review.Labels{}),
			review.ResolveCommand{ExpectedVersion: 1, Resolution: "maybe"}, apperr.ValidationFailed, "resolution"},
		{"stale version", openItem(t, review.KindNeedsHuman, review.Labels{}),
			review.ResolveCommand{ExpectedVersion: 7, Resolution: review.ResolutionOverridden, Final: &override}, apperr.VersionConflict, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			before := tt.item

			err := tt.item.Resolve(tt.cmd, now)

			require.Error(t, err)
			require.Equal(t, tt.want, code(t, err))
			if tt.wantErrf != "" {
				var ae *apperr.Error
				require.ErrorAs(t, err, &ae)
				require.Equal(t, tt.wantErrf, ae.Fields[0].Field)
			}
			require.Equal(t, before.Status, tt.item.Status, "a rejected command changes nothing")
			require.Equal(t, before.Version, tt.item.Version)
			require.Nil(t, tt.item.Resolution)
		})
	}
}

func TestOverrideStoresTheFinalLabels(t *testing.T) {
	item := openItem(t, review.KindNeedsHuman, review.Labels{})
	final := overrideLabels()

	require.NoError(t, item.Resolve(review.ResolveCommand{ExpectedVersion: 1, Resolution: review.ResolutionOverridden, Final: &final}, now))

	require.True(t, item.Final.Equal(final))
	require.Equal(t, review.ResolutionOverridden, *item.Resolution)
}

func TestAClosedItemAnswersReviewClosedToACallerWhoKnowsTheCurrentVersion(t *testing.T) {
	item := openItem(t, review.KindNeedsApproval, refundLabels())
	require.NoError(t, item.Resolve(review.ResolveCommand{ExpectedVersion: 1, Resolution: review.ResolutionApproved}, now))
	final := overrideLabels()

	err := item.Resolve(review.ResolveCommand{ExpectedVersion: item.Version, Resolution: review.ResolutionOverridden, Final: &final}, now)
	require.Equal(t, apperr.ReviewClosed, code(t, err))
	require.True(t, item.Final.Equal(refundLabels()), "the closed item is unchanged")

	// A caller that has not seen the closing (it still holds version 1) lost the race: EC-103.
	err = item.Resolve(review.ResolveCommand{ExpectedVersion: 1, Resolution: review.ResolutionOverridden, Final: &final}, now)
	require.Equal(t, apperr.VersionConflict, code(t, err))
}

func TestAttachmentVerdicts(t *testing.T) {
	restricted, quarantined, clear, pending, rejected := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	atts := []review.TicketAttachment{
		{ID: restricted, State: attachment.StateRestricted}, {ID: quarantined, State: attachment.StateQuarantined},
		{ID: clear, State: attachment.StateClear}, {ID: pending, State: attachment.StatePending},
		{ID: rejected, State: attachment.StateRejected},
	}
	final := overrideLabels()
	cmd := func(entries ...review.VerdictEntry) review.ResolveCommand {
		return review.ResolveCommand{
			ExpectedVersion: 1, Resolution: review.ResolutionOverridden, Final: &final, Verdicts: entries, Attachments: atts,
		}
	}
	all := []review.VerdictEntry{
		{AttachmentID: restricted, Verdict: review.VerdictClear}, {AttachmentID: quarantined, Verdict: review.VerdictQuarantined},
	}

	t.Run("every restricted and quarantined attachment needs a verdict", func(t *testing.T) {
		for _, missing := range [][]review.VerdictEntry{nil, all[:1], all[1:]} {
			item := openItem(t, review.KindNeedsHuman, review.Labels{})
			require.Equal(t, apperr.AttachmentVerdictRequired, code(t, item.Resolve(cmd(missing...), now)))
			require.Equal(t, review.StatusOpen, item.Status)
		}
	})
	t.Run("a complete set is stored, clear and pending need none", func(t *testing.T) {
		item := openItem(t, review.KindNeedsHuman, review.Labels{})
		extra := append(slicesClone(all), review.VerdictEntry{AttachmentID: clear, Verdict: review.VerdictQuarantined})
		require.NoError(t, item.Resolve(cmd(extra...), now))
		require.Equal(t, map[uuid.UUID]review.AttachmentVerdict{
			restricted: review.VerdictClear, quarantined: review.VerdictQuarantined, clear: review.VerdictQuarantined,
		}, item.AttachmentVerdicts)
	})
	t.Run("an attachment of another ticket, in pending or rejected, or named twice", func(t *testing.T) {
		for name, e := range map[string]review.VerdictEntry{
			"foreign":   {AttachmentID: uuid.New(), Verdict: review.VerdictClear},
			"pending":   {AttachmentID: pending, Verdict: review.VerdictClear},
			"rejected":  {AttachmentID: rejected, Verdict: review.VerdictClear},
			"duplicate": {AttachmentID: restricted, Verdict: review.VerdictQuarantined},
			"bad value": {AttachmentID: clear, Verdict: "maybe"},
		} {
			item := openItem(t, review.KindNeedsHuman, review.Labels{})
			err := item.Resolve(cmd(append(slicesClone(all), e)...), now)
			require.Equal(t, apperr.ValidationFailed, code(t, err), name)
			require.Equal(t, review.StatusOpen, item.Status, name)
		}
	})
}

func slicesClone[T any](s []T) []T { return append([]T(nil), s...) }

func TestVerdictStates(t *testing.T) {
	require.Equal(t, attachment.StateClear, review.VerdictClear.State())
	require.Equal(t, attachment.StateQuarantined, review.VerdictQuarantined.State())
}

func TestParseLabelsReportsEveryBadField(t *testing.T) {
	bad := "nope"
	_, err := review.ParseLabels("final", review.LabelsInput{
		Category: "fax", Importance: "huge", Urgency: "later", Action: "refund", TemplateID: &bad,
	})
	var ae *apperr.Error
	require.ErrorAs(t, err, &ae)
	require.Equal(t, apperr.ValidationFailed, ae.Code)
	var fields []string
	for _, f := range ae.Fields {
		fields = append(fields, f.Field+":"+f.Code)
	}
	require.Equal(t, []string{
		"final.category:invalid_enum", "final.importance:invalid_enum", "final.urgency:invalid_enum", "final.template_id:invalid_enum",
	}, fields)

	l, err := review.ParseLabels("final", review.LabelsInput{
		Category: "billing", Importance: "low", Urgency: "high", IsClaim: true, Action: "none",
	})
	require.NoError(t, err)
	require.Equal(t, classification.CategoryBilling, l.Category)
	require.Nil(t, l.TemplateID)
}

func TestChangedFieldsNamesTheLabelsThatDiffer(t *testing.T) {
	require.Empty(t, review.ChangedFields(refundLabels(), refundLabels()))
	require.Equal(t, []string{"category", "is_claim", "action", "template_id"}, review.ChangedFields(refundLabels(), overrideLabels()))
	require.Equal(t, []string{"category", "importance", "urgency", "action", "template_id"}, review.ChangedFields(review.Labels{}, overrideLabels()),
		"with no proposal every label that has a value is a change")
}

func TestParsersRejectUnknownValues(t *testing.T) {
	_, err := review.ParseKind("bogus")
	require.Error(t, err)
	_, err = review.ParsePriority("urgent")
	require.Error(t, err)
	_, err = review.ParseStatus("pending")
	require.Error(t, err)
	_, err = review.ParseResolution("maybe")
	require.Error(t, err)
	_, err = review.ParseAttachmentVerdict("restricted")
	require.Error(t, err)
	for _, ok := range []string{"needs_human", "needs_approval"} {
		_, err = review.ParseKind(ok)
		require.NoError(t, err)
	}
}

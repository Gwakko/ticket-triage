package getreview_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/Gwakko/ticket-triage/internal/domain/apperr"
	"github.com/Gwakko/ticket-triage/internal/domain/classification"
	"github.com/Gwakko/ticket-triage/internal/domain/policy"
	"github.com/Gwakko/ticket-triage/internal/domain/review"
	"github.com/Gwakko/ticket-triage/internal/domain/ticket"
	"github.com/Gwakko/ticket-triage/internal/testkit/memstore"
	"github.com/Gwakko/ticket-triage/internal/usecase/getreview"
	"github.com/Gwakko/ticket-triage/internal/usecase/port"
)

var (
	start    = time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
	reviewer = port.Actor{KeyName: "svc-reviewer", Role: port.RoleReviewer}
	intake   = port.Actor{KeyName: "svc-intake", Role: port.RoleIntake}
)

func TestTheReviewerReadsTheItemWithItsTicketAndReasons(t *testing.T) {
	store := memstore.New()
	tk := store.AddTicket("svc-intake", ticket.StatusInReview, start)
	proposed := review.Labels{
		Category: classification.CategoryRefundRequest, Importance: classification.ImportanceMedium,
		Urgency: classification.UrgencyNormal, IsClaim: true, Action: classification.ActionRefund,
	}
	item := store.AddReview(tk, review.KindNeedsApproval, review.PriorityHigh, proposed, start, policy.ReasonActionRequiresApproval)

	out, err := getreview.New(getreview.Deps{Tx: store}).Execute(context.Background(), getreview.Input{Actor: reviewer, ReviewID: item.ID})

	require.NoError(t, err)
	require.Equal(t, item.ID, out.Item.ID)
	require.Equal(t, review.StatusOpen, out.Item.Status)
	require.True(t, out.Item.Proposed.Equal(proposed))
	require.Equal(t, tk.Subject, out.Ticket.Subject)
	require.Contains(t, out.Reasons, string(policy.ReasonActionRequiresApproval))
}

func TestAnUnknownItemIsReviewNotFound(t *testing.T) {
	store := memstore.New()
	_, err := getreview.New(getreview.Deps{Tx: store}).Execute(context.Background(), getreview.Input{Actor: reviewer, ReviewID: uuid.New()})
	require.True(t, apperr.Is(err, apperr.ReviewNotFound))
}

func TestTheIntakeRoleIsForbidden(t *testing.T) {
	store := memstore.New()
	tk := store.AddTicket("svc-intake", ticket.StatusInReview, start)
	item := store.AddReview(tk, review.KindNeedsHuman, review.PriorityLow, review.Labels{}, start)

	_, err := getreview.New(getreview.Deps{Tx: store}).Execute(context.Background(), getreview.Input{Actor: intake, ReviewID: item.ID})

	require.True(t, apperr.Is(err, apperr.Forbidden))
}

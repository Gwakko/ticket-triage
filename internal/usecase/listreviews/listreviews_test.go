package listreviews_test

import (
	"context"
	"encoding/base64"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/Gwakko/ticket-triage/internal/domain/apperr"
	"github.com/Gwakko/ticket-triage/internal/domain/policy"
	"github.com/Gwakko/ticket-triage/internal/domain/review"
	"github.com/Gwakko/ticket-triage/internal/domain/ticket"
	"github.com/Gwakko/ticket-triage/internal/testkit/memstore"
	"github.com/Gwakko/ticket-triage/internal/usecase/listreviews"
	"github.com/Gwakko/ticket-triage/internal/usecase/port"
)

var (
	start    = time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
	reviewer = port.Actor{KeyName: "svc-reviewer", Role: port.RoleReviewer}
	intake   = port.Actor{KeyName: "svc-intake", Role: port.RoleIntake}
)

func at(minutes int) time.Time { return start.Add(time.Duration(minutes) * time.Minute) }

// add stores an open review item with a ticket and a decision.
func add(store *memstore.Store, prio review.Priority, created time.Time, reasons ...policy.ReasonCode) review.ReviewItem {
	tk := store.AddTicket("svc-intake", ticket.StatusInReview, created)
	return store.AddReview(tk, review.KindNeedsHuman, prio, review.Labels{}, created, reasons...)
}

// resolve closes a stored item at the time.
func resolve(t *testing.T, store *memstore.Store, item review.ReviewItem, when time.Time) review.ReviewItem {
	t.Helper()
	require.NoError(t, store.InTx(context.Background(), func(ctx context.Context, tx port.Tx) error {
		it, err := tx.Reviews.Get(ctx, item.ID)
		require.NoError(t, err)
		final := review.Labels{Category: "other", Importance: "low", Urgency: "low", Action: "none"}
		require.NoError(t, it.Resolve(review.ResolveCommand{ExpectedVersion: 1, Resolution: review.ResolutionOverridden, Final: &final, ResolvedBy: "r"}, when))
		return tx.Reviews.SaveResolution(ctx, it)
	}))
	return store.ReviewItem(item.ID)
}

func ids(out listreviews.Output) []uuid.UUID {
	var r []uuid.UUID
	for _, it := range out.Items {
		r = append(r, it.ReviewID)
	}
	return r
}

func TestTheOpenQueueIsOrderedByPriorityThenAgeThenId(t *testing.T) {
	store := memstore.New()
	low := add(store, review.PriorityLow, at(0))
	critLate := add(store, review.PriorityCritical, at(30))
	critEarly := add(store, review.PriorityCritical, at(10), policy.ReasonImageExplicit)
	high := add(store, review.PriorityHigh, at(5))
	normal := add(store, review.PriorityNormal, at(1))
	uc := listreviews.New(listreviews.Deps{Tx: store})

	out, err := uc.Execute(context.Background(), listreviews.Input{Actor: reviewer})

	require.NoError(t, err)
	require.Equal(t, []uuid.UUID{critEarly.ID, critLate.ID, high.ID, normal.ID, low.ID}, ids(out))
	require.Empty(t, out.NextCursor)
	first := out.Items[0]
	require.Equal(t, critEarly.TicketID, first.TicketID)
	require.Equal(t, review.KindNeedsHuman, first.Kind)
	require.Equal(t, review.PriorityCritical, first.Priority)
	require.Equal(t, []string{"image_explicit"}, first.Reasons)
	require.Equal(t, review.StatusOpen, first.Status)
	require.Equal(t, int64(1), first.Version)
	require.Equal(t, at(10), first.CreatedAt)
}

func TestEqualPriorityAndAgeFallBackToTheIdAscending(t *testing.T) {
	store := memstore.New()
	a := add(store, review.PriorityHigh, at(0))
	b := add(store, review.PriorityHigh, at(0))
	uc := listreviews.New(listreviews.Deps{Tx: store})

	out, err := uc.Execute(context.Background(), listreviews.Input{Actor: reviewer})
	require.NoError(t, err)

	want := []uuid.UUID{a.ID, b.ID}
	if string(b.ID[:]) < string(a.ID[:]) {
		want = []uuid.UUID{b.ID, a.ID}
	}
	require.Equal(t, want, ids(out))
}

func TestPagesFollowTheCursorWithoutGapsOrRepeats(t *testing.T) {
	store := memstore.New()
	var want []uuid.UUID
	for i, p := range []review.Priority{review.PriorityCritical, review.PriorityCritical, review.PriorityHigh, review.PriorityHigh, review.PriorityNormal} {
		want = append(want, add(store, p, at(i)).ID)
	}
	uc := listreviews.New(listreviews.Deps{Tx: store})

	var got []uuid.UUID
	cursor := ""
	pages := 0
	for {
		out, err := uc.Execute(context.Background(), listreviews.Input{Actor: reviewer, Limit: 2, Cursor: cursor})
		require.NoError(t, err)
		require.LessOrEqual(t, len(out.Items), 2)
		got = append(got, ids(out)...)
		pages++
		if out.NextCursor == "" {
			break
		}
		cursor = out.NextCursor
	}

	require.Equal(t, want, got)
	require.Equal(t, 3, pages)
}

func TestAnExactlyFullLastPageHasNoNextCursor(t *testing.T) {
	store := memstore.New()
	add(store, review.PriorityHigh, at(0))
	add(store, review.PriorityHigh, at(1))
	out, err := listreviews.New(listreviews.Deps{Tx: store}).Execute(context.Background(), listreviews.Input{Actor: reviewer, Limit: 2})
	require.NoError(t, err)
	require.Len(t, out.Items, 2)
	require.Empty(t, out.NextCursor)
}

func TestTheResolvedQueueIsNewestResolutionFirstAndFilteredByStatus(t *testing.T) {
	store := memstore.New()
	openOne := add(store, review.PriorityCritical, at(0))
	a := resolve(t, store, add(store, review.PriorityLow, at(1)), at(100))
	b := resolve(t, store, add(store, review.PriorityLow, at(2)), at(300))
	c := resolve(t, store, add(store, review.PriorityLow, at(3)), at(200))
	uc := listreviews.New(listreviews.Deps{Tx: store})

	res, err := uc.Execute(context.Background(), listreviews.Input{Actor: reviewer, Status: "resolved"})
	require.NoError(t, err)
	require.Equal(t, []uuid.UUID{b.ID, c.ID, a.ID}, ids(res))
	require.Equal(t, review.StatusResolved, res.Items[0].Status)
	require.Equal(t, int64(2), res.Items[0].Version)

	open, err := uc.Execute(context.Background(), listreviews.Input{Actor: reviewer, Status: "open"})
	require.NoError(t, err)
	require.Equal(t, []uuid.UUID{openOne.ID}, ids(open))

	// Pages of the resolved queue.
	page1, err := uc.Execute(context.Background(), listreviews.Input{Actor: reviewer, Status: "resolved", Limit: 2})
	require.NoError(t, err)
	require.Equal(t, []uuid.UUID{b.ID, c.ID}, ids(page1))
	page2, err := uc.Execute(context.Background(), listreviews.Input{Actor: reviewer, Status: "resolved", Limit: 2, Cursor: page1.NextCursor})
	require.NoError(t, err)
	require.Equal(t, []uuid.UUID{a.ID}, ids(page2))
	require.Empty(t, page2.NextCursor)
}

func TestThePriorityFilterKeepsOneValue(t *testing.T) {
	store := memstore.New()
	add(store, review.PriorityLow, at(0))
	high := add(store, review.PriorityHigh, at(1))
	add(store, review.PriorityCritical, at(2))
	out, err := listreviews.New(listreviews.Deps{Tx: store}).Execute(context.Background(), listreviews.Input{Actor: reviewer, Priority: "high"})
	require.NoError(t, err)
	require.Equal(t, []uuid.UUID{high.ID}, ids(out))
}

func TestInvalidParametersAreInvalidParameter(t *testing.T) {
	uc := listreviews.New(listreviews.Deps{Tx: memstore.New()})
	for name, in := range map[string]listreviews.Input{
		"status":         {Actor: reviewer, Status: "closed"},
		"priority":       {Actor: reviewer, Priority: "urgent"},
		"limit too big":  {Actor: reviewer, Limit: 101},
		"limit negative": {Actor: reviewer, Limit: -1},
	} {
		_, err := uc.Execute(context.Background(), in)
		require.True(t, apperr.Is(err, apperr.InvalidParameter), "%s: %v", name, err)
	}
	_, err := uc.Execute(context.Background(), listreviews.Input{Actor: reviewer, Limit: 100})
	require.NoError(t, err, "100 is the maximum")
}

func TestABadCursorIsInvalidCursor(t *testing.T) {
	store := memstore.New()
	add(store, review.PriorityHigh, at(0))
	add(store, review.PriorityHigh, at(1))
	resolve(t, store, add(store, review.PriorityLow, at(2)), at(50))
	resolve(t, store, add(store, review.PriorityLow, at(3)), at(60))
	uc := listreviews.New(listreviews.Deps{Tx: store})
	openPage, err := uc.Execute(context.Background(), listreviews.Input{Actor: reviewer, Limit: 1})
	require.NoError(t, err)
	resolvedPage, err := uc.Execute(context.Background(), listreviews.Input{Actor: reviewer, Status: "resolved", Limit: 1})
	require.NoError(t, err)
	require.NotEmpty(t, openPage.NextCursor)
	require.NotEmpty(t, resolvedPage.NextCursor)

	for name, in := range map[string]listreviews.Input{
		"not base64":            {Actor: reviewer, Cursor: "!!!"},
		"not json":              {Actor: reviewer, Cursor: base64.RawURLEncoding.EncodeToString([]byte("hello"))},
		"empty json":            {Actor: reviewer, Cursor: base64.RawURLEncoding.EncodeToString([]byte("{}"))},
		"open cursor, resolved": {Actor: reviewer, Status: "resolved", Cursor: openPage.NextCursor},
		"resolved cursor, open": {Actor: reviewer, Status: "open", Cursor: resolvedPage.NextCursor},
	} {
		_, err := uc.Execute(context.Background(), in)
		require.True(t, apperr.Is(err, apperr.InvalidCursor), "%s: %v", name, err)
	}
}

func TestOnlyTheReviewerRoleMayList(t *testing.T) {
	_, err := listreviews.New(listreviews.Deps{Tx: memstore.New()}).Execute(context.Background(), listreviews.Input{Actor: intake})
	require.True(t, apperr.Is(err, apperr.Forbidden), "got %v", err)
}

func TestAnEmptyQueueIsAnEmptyListWithoutACursor(t *testing.T) {
	out, err := listreviews.New(listreviews.Deps{Tx: memstore.New()}).Execute(context.Background(), listreviews.Input{Actor: reviewer})
	require.NoError(t, err)
	require.NotNil(t, out.Items)
	require.Empty(t, out.Items)
	require.Empty(t, out.NextCursor)
}

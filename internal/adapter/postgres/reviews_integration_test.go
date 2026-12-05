//go:build integration

package postgres_test

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/Gwakko/ticket-triage/internal/adapter/idgen"
	"github.com/Gwakko/ticket-triage/internal/domain/apperr"
	"github.com/Gwakko/ticket-triage/internal/domain/attachment"
	"github.com/Gwakko/ticket-triage/internal/domain/policy"
	"github.com/Gwakko/ticket-triage/internal/domain/resultmeta"
	"github.com/Gwakko/ticket-triage/internal/testkit/memstore"
	"github.com/Gwakko/ticket-triage/internal/usecase/listreviews"
	"github.com/Gwakko/ticket-triage/internal/usecase/port"
	"github.com/Gwakko/ticket-triage/internal/usecase/resolvereview"
)

var reviewerActor = port.Actor{KeyName: "svc-reviewer", Role: port.RoleReviewer}

// openItem stores an in_review ticket with a decision and an open review item.
func (r *queueRig) openItem(t *testing.T, kind policy.Outcome, prio policy.Priority, created time.Time, proposed port.ReviewLabels) (ticketID, reviewID uuid.UUID) {
	t.Helper()
	ticketID = r.submit(t)
	reviewID = uuid.New()
	_, err := r.pool.Exec(context.Background(), `UPDATE tickets SET status = 'in_review' WHERE id = $1`, ticketID)
	require.NoError(t, err)
	require.NoError(t, r.store.InTx(context.Background(), func(ctx context.Context, tx port.Tx) error {
		p := prio
		if err := tx.Decisions.Insert(ctx, port.NewDecision{ID: uuid.New(), TicketID: ticketID, CreatedAt: created, Decision: policy.Decision{
			Outcome: kind, Reasons: []policy.ReasonCode{policy.ReasonActionRequiresApproval}, Priority: &p,
			Action: "refund", PolicyVersion: "p1", PolicySHA256: [32]byte{1},
		}}); err != nil {
			return err
		}
		return tx.Reviews.Insert(ctx, port.NewReviewItem{ID: reviewID, TicketID: ticketID, Kind: kind, Priority: prio, Proposed: proposed, CreatedAt: created})
	}))
	return ticketID, reviewID
}

func refundLabels() port.ReviewLabels {
	return port.ReviewLabels{Category: "refund_request", Importance: "medium", Urgency: "normal", IsClaim: true, Action: "refund"}
}

// Covers: EC-103
//
// Two reviewers close the same item at the same time with the same version: one wins, the other
// gets version_conflict, and the item is closed once (one audit record, one event).
func TestResolveReview_TwoReviewersAtOnceOneWinsAndTheOtherGetsVersionConflict(t *testing.T) {
	r := newQueueRig(t)
	ticketID, reviewID := r.openItem(t, policy.OutcomeNeedsApproval, policy.PriorityHigh, r.clock.Now(), refundLabels())
	uc := resolvereview.New(resolvereview.Deps{Tx: r.store, Clock: r.clock, IDs: idgen.UUIDv7{}})

	const reviewers = 8
	start := make(chan struct{})
	errs := make([]error, reviewers)
	var wg sync.WaitGroup
	for i := range reviewers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			_, errs[i] = uc.Execute(context.Background(), resolvereview.Input{
				Actor: port.Actor{KeyName: fmt.Sprintf("svc-reviewer-%d", i), Role: port.RoleReviewer}, ReviewID: reviewID,
				IdempotencyKey: fmt.Sprintf("resolve-key-%02d", i), ExpectedVersion: 1, Resolution: "approved",
			})
		}()
	}
	close(start)
	wg.Wait()

	wins, conflicts := 0, 0
	for _, err := range errs {
		switch {
		case err == nil:
			wins++
		case apperr.Is(err, apperr.VersionConflict):
			conflicts++
		default:
			t.Fatalf("unexpected error: %v", err)
		}
	}
	require.Equal(t, 1, wins)
	require.Equal(t, reviewers-1, conflicts)
	require.Equal(t, 1, countRows(t, r, `SELECT count(*) FROM review_items WHERE id = $1 AND status = 'resolved' AND version = 2`, reviewID))
	require.Equal(t, 1, countRows(t, r, `SELECT count(*) FROM audit_log WHERE review_id = $1 AND action = 'review.resolved'`, reviewID))
	require.Equal(t, 1, countRows(t, r, `SELECT count(*) FROM outbox WHERE aggregate_id = $1 AND event_type = 'ticket.review_resolved'`, ticketID))
	require.Equal(t, 1, countRows(t, r, `SELECT count(*) FROM tickets WHERE id = $1 AND status = 'resolved'`, ticketID))
}

func TestReviewRepo_ListsTheOpenQueueByRankThenAgeAndPagesByKeyset(t *testing.T) {
	r := newQueueRig(t)
	t0 := r.clock.Now()
	_, low := r.openItem(t, policy.OutcomeNeedsHuman, policy.PriorityLow, t0, port.ReviewLabels{})
	_, critLate := r.openItem(t, policy.OutcomeNeedsHuman, policy.PriorityCritical, t0.Add(2*time.Minute), port.ReviewLabels{})
	_, critEarly := r.openItem(t, policy.OutcomeNeedsHuman, policy.PriorityCritical, t0.Add(time.Minute), port.ReviewLabels{})
	_, high := r.openItem(t, policy.OutcomeNeedsApproval, policy.PriorityHigh, t0.Add(3*time.Minute), refundLabels())
	uc := listreviews.New(listreviews.Deps{Tx: r.store})

	var got []uuid.UUID
	cursor := ""
	for range 10 {
		out, err := uc.Execute(context.Background(), listreviews.Input{Actor: reviewerActor, Limit: 3, Cursor: cursor})
		require.NoError(t, err)
		for _, it := range out.Items {
			got = append(got, it.ReviewID)
			require.Equal(t, []string{"action_requires_approval"}, it.Reasons)
		}
		if out.NextCursor == "" {
			break
		}
		cursor = out.NextCursor
	}
	require.Equal(t, []uuid.UUID{critEarly, critLate, high, low}, got)

	only, err := uc.Execute(context.Background(), listreviews.Input{Actor: reviewerActor, Priority: "high"})
	require.NoError(t, err)
	require.Len(t, only.Items, 1)
	require.Equal(t, high, only.Items[0].ReviewID)
}

func TestReviewRepo_ResolvedItemsComeNewestFirstAndSaveResolutionRefusesAClosedItem(t *testing.T) {
	r := newQueueRig(t)
	ids := make([]uuid.UUID, 3)
	uc := resolvereview.New(resolvereview.Deps{Tx: r.store, Clock: r.clock, IDs: idgen.UUIDv7{}})
	for i := range ids {
		_, ids[i] = r.openItem(t, policy.OutcomeNeedsApproval, policy.PriorityNormal, r.clock.Now(), refundLabels())
		r.clock.Advance(time.Minute)
		_, err := uc.Execute(context.Background(), resolvereview.Input{
			Actor: reviewerActor, ReviewID: ids[i], IdempotencyKey: fmt.Sprintf("resolve-key-%02d", i), ExpectedVersion: 1, Resolution: "approved",
		})
		require.NoError(t, err)
	}
	list := listreviews.New(listreviews.Deps{Tx: r.store})

	first, err := list.Execute(context.Background(), listreviews.Input{Actor: reviewerActor, Status: "resolved", Limit: 2})
	require.NoError(t, err)
	require.Len(t, first.Items, 2)
	require.Equal(t, ids[2], first.Items[0].ReviewID)
	second, err := list.Execute(context.Background(), listreviews.Input{Actor: reviewerActor, Status: "resolved", Limit: 2, Cursor: first.NextCursor})
	require.NoError(t, err)
	require.Len(t, second.Items, 1)
	require.Equal(t, ids[0], second.Items[0].ReviewID)
	require.Empty(t, second.NextCursor)

	// A cursor of one queue is not a cursor of the other.
	_, err = list.Execute(context.Background(), listreviews.Input{Actor: reviewerActor, Status: "open", Cursor: first.NextCursor})
	require.True(t, apperr.Is(err, apperr.InvalidCursor))

	err = r.store.InTx(context.Background(), func(ctx context.Context, tx port.Tx) error {
		item, err := tx.Reviews.Get(ctx, ids[0])
		require.NoError(t, err)
		return tx.Reviews.SaveResolution(ctx, item)
	})
	require.ErrorIs(t, err, port.ErrNotFound, "only an open item can be closed")
}

func TestAttachmentRepo_SetReviewStateMovesOnlyFromTheGivenState(t *testing.T) {
	r := newQueueRig(t)
	ctx := context.Background()
	out, err := r.uc.Execute(ctx, submitInput("attach-key-0001", "text", pngFile(t, "a.png", 8, 8)))
	require.NoError(t, err)
	var att uuid.UUID
	require.NoError(t, r.pool.QueryRow(ctx, `SELECT id FROM attachments WHERE ticket_id = $1`, out.TicketID).Scan(&att))
	_, err = r.pool.Exec(ctx, `UPDATE attachments SET state = 'quarantined' WHERE id = $1`, att)
	require.NoError(t, err)

	move := func(from, to attachment.State) bool {
		var ok bool
		require.NoError(t, r.store.InTx(ctx, func(ctx context.Context, tx port.Tx) error {
			var err error
			ok, err = tx.Attachments.SetReviewState(ctx, att, from, to, r.clock.Now())
			return err
		}))
		return ok
	}
	require.False(t, move(attachment.StateRestricted, attachment.StateClear), "the attachment is not restricted")
	require.Equal(t, 1, countRows(t, r, `SELECT count(*) FROM attachments WHERE id = $1 AND state = 'quarantined'`, att))
	require.True(t, move(attachment.StateQuarantined, attachment.StateClear))
	require.Equal(t, 1, countRows(t, r, `SELECT count(*) FROM attachments WHERE id = $1 AND state = 'clear'`, att))

	var rec port.AttachmentRecord
	require.NoError(t, r.store.InTx(ctx, func(ctx context.Context, tx port.Tx) error {
		var err error
		rec, err = tx.Attachments.Get(ctx, att)
		return err
	}))
	require.Equal(t, attachment.StateClear, rec.State)
	require.Equal(t, out.TicketID, rec.TicketID)
	require.NoError(t, r.store.InTx(ctx, func(ctx context.Context, tx port.Tx) error {
		_, err := tx.Attachments.Get(ctx, uuid.New())
		require.ErrorIs(t, err, port.ErrNotFound)
		return nil
	}))
}

func TestReadRepos_ClassificationsPerTierAndRoutingVersionsInUse(t *testing.T) {
	r := newQueueRig(t)
	ticketID := r.submit(t)
	t0 := r.clock.Now()
	ctx := context.Background()
	require.NoError(t, r.store.InTx(ctx, func(ctx context.Context, tx port.Tx) error {
		for _, tier := range []resultmeta.Tier{resultmeta.TierFast, resultmeta.TierStrong} {
			if _, err := tx.Classifications.Insert(ctx, port.NewClassification{
				ID: uuid.New(), TicketID: ticketID, Classification: memstore.NewClassification(tier), CreatedAt: t0,
			}); err != nil {
				return err
			}
		}
		for i, at := range []time.Time{t0.Add(-30 * time.Hour), t0.Add(-2 * time.Hour), t0.Add(-time.Hour)} {
			version := "r-recent"
			if i == 0 {
				version = "r-old"
			}
			if err := tx.LLMCalls.Insert(ctx, port.LLMCall{
				ID: uuid.New(), TicketID: ticketID, Step: "classify", Stage: "ticket_classify", Tier: resultmeta.TierFast,
				Provider: "fake", RouteID: "fake.fast.classify", RoutingVersion: version, ModelID: "fake-fast", PromptVersion: "classify.v1",
				Attempt: 1, Outcome: port.OutcomeOK, CreatedAt: at,
			}); err != nil {
				return err
			}
		}
		return nil
	}))

	var tiers []resultmeta.Tier
	var uses []port.RoutingVersionUse
	require.NoError(t, r.store.InTx(ctx, func(ctx context.Context, tx port.Tx) error {
		all, err := tx.Classifications.ListAll(ctx, ticketID)
		if err != nil {
			return err
		}
		for _, c := range all {
			tiers = append(tiers, c.Classification.Meta.Tier)
		}
		uses, err = tx.LLMCalls.RoutingVersionsSince(ctx, t0.Add(-24*time.Hour))
		return err
	}))
	require.Equal(t, []resultmeta.Tier{resultmeta.TierFast, resultmeta.TierStrong}, tiers, "fast before strong")
	require.Len(t, uses, 1)
	require.Equal(t, "r-recent", uses[0].RoutingVersion)
	require.Equal(t, 2, uses[0].Calls)
	require.True(t, t0.Add(-time.Hour).Equal(uses[0].LastCallAt), "the last call of the version")
}

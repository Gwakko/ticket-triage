//go:build integration

package postgres_test

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/Gwakko/ticket-triage/internal/domain/classification"
	"github.com/Gwakko/ticket-triage/internal/domain/policy"
	"github.com/Gwakko/ticket-triage/internal/domain/resultmeta"
	"github.com/Gwakko/ticket-triage/internal/usecase/port"
)

func TestDecisionRepo_StoresTheDecisionAndRefusesASecondOneForTheTicket(t *testing.T) {
	r := newQueueRig(t)
	ticketID := r.submit(t)
	tier, route := resultmeta.TierStrong, resultmeta.RouteID("fake.strong.classify")
	tmpl := classification.TemplateOrderStatus
	prio := policy.PriorityHigh
	d := policy.Decision{
		Outcome: policy.OutcomeNeedsApproval, Reasons: []policy.ReasonCode{policy.ReasonClaim, policy.ReasonImportanceHigh},
		Priority: &prio, EffectiveTier: &tier, Action: classification.ActionReplyTemplate, TemplateID: &tmpl,
		PolicyVersion: "p1", PolicySHA256: [32]byte{1, 2, 3}, ThresholdRoute: &route, RoutingVersions: []string{"r1", "r2"},
	}

	insert := func() error {
		return r.store.InTx(context.Background(), func(ctx context.Context, tx port.Tx) error {
			return tx.Decisions.Insert(ctx, port.NewDecision{ID: uuid.New(), TicketID: ticketID, Decision: d, CreatedAt: r.clock.Now()})
		})
	}
	require.NoError(t, insert())

	var (
		outcome, action, version, effTier string
		reasons, versions                 []string
		priority, template, threshold     *string
		sha                               []byte
	)
	require.NoError(t, r.pool.QueryRow(context.Background(),
		`SELECT outcome, reasons, priority, effective_tier, action, template_id, policy_version, policy_sha256, threshold_route, routing_versions
		 FROM decisions WHERE ticket_id = $1`, ticketID).
		Scan(&outcome, &reasons, &priority, &effTier, &action, &template, &version, &sha, &threshold, &versions))
	require.Equal(t, "needs_approval", outcome)
	require.Equal(t, []string{"claim", "importance_high"}, reasons)
	require.Equal(t, "high", *priority)
	require.Equal(t, "strong", effTier)
	require.Equal(t, "reply_template", action)
	require.Equal(t, "order_status", *template)
	require.Equal(t, "p1", version)
	require.Equal(t, byte(1), sha[0])
	require.Equal(t, "fake.strong.classify", *threshold)
	require.Equal(t, []string{"r1", "r2"}, versions)

	require.Error(t, insert(), "decisions.ticket_id is unique: one decision per ticket (EC-91, 03 section 8.2)")
	require.Equal(t, 1, countRows(t, r, `SELECT count(*) FROM decisions WHERE ticket_id = $1`, ticketID))
}

func TestDecisionRepo_AnAutomaticDecisionHasNoReasonsAndNoPriority(t *testing.T) {
	r := newQueueRig(t)
	ticketID := r.submit(t)
	d := policy.Decision{Outcome: policy.OutcomeAutoHandle, Action: classification.ActionRequestInfo, PolicyVersion: "p1"}

	require.NoError(t, r.store.InTx(context.Background(), func(ctx context.Context, tx port.Tx) error {
		return tx.Decisions.Insert(ctx, port.NewDecision{ID: uuid.New(), TicketID: ticketID, Decision: d, CreatedAt: r.clock.Now()})
	}), "the CHECK constraints accept empty reasons and a null priority")
	require.Equal(t, 1, countRows(t, r, `SELECT count(*) FROM decisions WHERE ticket_id = $1 AND cardinality(reasons) = 0 AND priority IS NULL AND routing_versions = '{}'`, ticketID))
}

func TestReviewRepo_StoresAnOpenItemWithItsRankAndProposal(t *testing.T) {
	r := newQueueRig(t)
	ticketID := r.submit(t)
	tmpl := "order_status"

	insert := func() error {
		return r.store.InTx(context.Background(), func(ctx context.Context, tx port.Tx) error {
			return tx.Reviews.Insert(ctx, port.NewReviewItem{
				ID: uuid.New(), TicketID: ticketID, Kind: policy.OutcomeNeedsHuman, Priority: policy.PriorityCritical,
				Proposed:  port.ReviewLabels{Category: "delivery", Importance: "medium", Urgency: "normal", Action: "reply_template", TemplateID: &tmpl},
				CreatedAt: r.clock.Now(),
			})
		})
	}
	require.NoError(t, insert())

	var kind, status, priority, category string
	var rank int16
	var version int64
	require.NoError(t, r.pool.QueryRow(context.Background(),
		`SELECT kind, status, priority, priority_rank, version, proposed->>'category' FROM review_items WHERE ticket_id = $1`, ticketID).
		Scan(&kind, &status, &priority, &rank, &version, &category))
	require.Equal(t, []any{"needs_human", "open", "critical", int16(4), int64(1), "delivery"}, []any{kind, status, priority, rank, version, category})
	require.Error(t, insert(), "one review item per ticket")
}

func TestJobRepo_CompleteWithCodeKeepsTheFailureCodeAndIsFenced(t *testing.T) {
	r := newQueueRig(t)
	r.submit(t)
	job, ok := r.lease(t, "w")
	require.True(t, ok)

	var done bool
	complete := func(token uuid.UUID) {
		require.NoError(t, r.store.InTx(context.Background(), func(ctx context.Context, tx port.Tx) error {
			var err error
			done, err = tx.Jobs.CompleteWithCode(ctx, job.ID, token, r.clock.Now(), "llm_invalid_output")
			return err
		}))
	}
	complete(uuid.New())
	require.False(t, done, "a foreign lease token changes nothing")
	require.Equal(t, "running", readJob(t, r.pool, job.ID).Status)

	complete(job.LeaseToken)
	require.True(t, done)
	row := readJob(t, r.pool, job.ID)
	require.Equal(t, "done", row.Status)
	require.Equal(t, "llm_invalid_output", *row.LastErrorCode)
}

func countRows(t *testing.T, r *queueRig, query string, args ...any) int {
	t.Helper()
	var n int
	require.NoError(t, r.pool.QueryRow(context.Background(), query, args...).Scan(&n))
	return n
}

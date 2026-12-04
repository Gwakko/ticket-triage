package cancelticket_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/Gwakko/ticket-triage/internal/domain/apperr"
	"github.com/Gwakko/ticket-triage/internal/domain/ticket"
	"github.com/Gwakko/ticket-triage/internal/testkit"
	"github.com/Gwakko/ticket-triage/internal/testkit/memstore"
	"github.com/Gwakko/ticket-triage/internal/usecase/cancelticket"
	"github.com/Gwakko/ticket-triage/internal/usecase/port"
)

var (
	start = time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
	owner = port.Actor{KeyName: "svc-intake", Role: port.RoleIntake}
)

type rig struct {
	store *memstore.Store
	clock *testkit.FakeClock
	uc    *cancelticket.UseCase
}

func newRig() *rig {
	store := memstore.New()
	clock := testkit.NewFakeClock(start)
	return &rig{store: store, clock: clock, uc: cancelticket.New(cancelticket.Deps{Tx: store, Clock: clock, IDs: memstore.IDs{}})}
}

func (r *rig) cancel(actor port.Actor, id ticket.Ticket) (cancelticket.Output, error) {
	return r.uc.Execute(context.Background(), cancelticket.Input{Actor: actor, TicketID: id.ID})
}

func actions(s *memstore.Store) []string {
	out := make([]string, len(s.Audit))
	for i, e := range s.Audit {
		out[i] = e.Action
	}
	return out
}

// 03 section 8.3, row "queued".
func TestCancel_QueuedTicketIsCancelledWithItsJob(t *testing.T) {
	r := newRig()
	tk := r.store.AddTicket(owner.KeyName, ticket.StatusQueued, start)
	r.clock.Advance(time.Minute)
	now := r.clock.Now()

	out, err := r.cancel(owner, tk)
	require.NoError(t, err)
	require.Equal(t, cancelticket.Output{TicketID: tk.ID, Status: ticket.StatusCancelled}, out)

	stored, _ := r.store.Ticket(tk.ID)
	require.Equal(t, ticket.StatusCancelled, stored.Status)
	require.Equal(t, now, stored.UpdatedAt)
	require.Len(t, r.store.Jobs, 1)
	require.Equal(t, "cancelled", r.store.Jobs[0].Status)

	require.Equal(t, []string{"ticket.cancel_requested", "ticket.cancelled"}, actions(r.store))
	for _, e := range r.store.Audit {
		require.Equal(t, port.ActorTypeAPIKey, e.ActorType)
		require.Equal(t, owner.KeyName, e.ActorID)
		require.Equal(t, now, e.OccurredAt)
		require.Equal(t, map[string]string{"previous_status": "queued"}, e.Details)
		require.Equal(t, tk.ID, *e.TicketID)
	}

	require.Len(t, r.store.Outbox, 1)
	ev := r.store.Outbox[0]
	require.Equal(t, "ticket.cancelled", ev.Type)
	require.Equal(t, tk.ID, ev.AggregateID)
	require.Equal(t, map[string]any{"previous_status": "queued"}, ev.Payload)
	require.Equal(t, now, ev.CreatedAt)
}

// 03 section 8.3, rows "processing".
func TestCancel_ProcessingTicketRecordsARequest(t *testing.T) {
	r := newRig()
	tk := r.store.AddTicket(owner.KeyName, ticket.StatusProcessing, start)
	r.clock.Advance(time.Minute)
	now := r.clock.Now()

	out, err := r.cancel(owner, tk)
	require.NoError(t, err)
	require.Equal(t, cancelticket.Output{TicketID: tk.ID, Status: ticket.StatusProcessing, CancelRequested: true}, out)

	stored, _ := r.store.Ticket(tk.ID)
	require.Equal(t, ticket.StatusProcessing, stored.Status)
	require.NotNil(t, stored.CancelRequestedAt)
	require.Equal(t, now, *stored.CancelRequestedAt)
	require.Equal(t, []string{"ticket.cancel_requested"}, actions(r.store))
	require.Empty(t, r.store.Outbox, "the cancelled event is written when the worker cancels the ticket")

	// A second request changes nothing and answers the same.
	version := stored.Version
	r.clock.Advance(time.Minute)
	again, err := r.cancel(owner, tk)
	require.NoError(t, err)
	require.Equal(t, out, again)
	stored, _ = r.store.Ticket(tk.ID)
	require.Equal(t, version, stored.Version)
	require.Equal(t, now, *stored.CancelRequestedAt)
	require.Len(t, r.store.Audit, 1)
}

// 03 section 8.3, row "cancelled".
func TestCancel_CancelledTicketAnswersWithoutChanges(t *testing.T) {
	r := newRig()
	tk := r.store.AddTicket(owner.KeyName, ticket.StatusCancelled, start)

	out, err := r.cancel(owner, tk)
	require.NoError(t, err)
	require.Equal(t, cancelticket.Output{TicketID: tk.ID, Status: ticket.StatusCancelled}, out)
	require.Empty(t, r.store.Audit)
	require.Empty(t, r.store.Outbox)
}

// 03 section 8.3, last row.
func TestCancel_TicketWithAResultIsNotCancellable(t *testing.T) {
	for _, status := range []ticket.Status{ticket.StatusAutoHandled, ticket.StatusInReview, ticket.StatusResolved} {
		t.Run(string(status), func(t *testing.T) {
			r := newRig()
			tk := r.store.AddTicket(owner.KeyName, status, start)

			_, err := r.cancel(owner, tk)
			require.True(t, apperr.Is(err, apperr.TicketNotCancellable), "got %v", err)

			stored, _ := r.store.Ticket(tk.ID)
			require.Equal(t, status, stored.Status)
			require.Nil(t, stored.CancelRequestedAt)
			require.Empty(t, r.store.Audit)
			require.Empty(t, r.store.Outbox)
		})
	}
}

// 04 section 1: another client's ticket is invisible.
func TestCancel_TicketOfAnotherClientIsNotFound(t *testing.T) {
	r := newRig()
	tk := r.store.AddTicket("svc-intake-b", ticket.StatusQueued, start)

	_, err := r.cancel(owner, tk)
	require.True(t, apperr.Is(err, apperr.TicketNotFound), "got %v", err)
	stored, _ := r.store.Ticket(tk.ID)
	require.Equal(t, ticket.StatusQueued, stored.Status)
	require.Equal(t, "queued", r.store.Jobs[0].Status)
	require.Empty(t, r.store.Audit)
}

func TestCancel_UnknownTicketIsNotFound(t *testing.T) {
	r := newRig()
	_, err := r.cancel(owner, ticket.Ticket{})
	require.True(t, apperr.Is(err, apperr.TicketNotFound), "got %v", err)
}

func TestCancel_ReviewerIsForbidden(t *testing.T) {
	r := newRig()
	tk := r.store.AddTicket(owner.KeyName, ticket.StatusQueued, start)
	_, err := r.cancel(port.Actor{KeyName: owner.KeyName, Role: port.RoleReviewer}, tk)
	require.True(t, apperr.Is(err, apperr.Forbidden), "got %v", err)
}

func TestCancel_FailureInTheTransactionRollsEverythingBack(t *testing.T) {
	r := newRig()
	tk := r.store.AddTicket(owner.KeyName, ticket.StatusQueued, start)
	failing := cancelticket.New(cancelticket.Deps{Tx: failAfterTicketUpdate{r.store}, Clock: r.clock, IDs: memstore.IDs{}})

	_, err := failing.Execute(context.Background(), cancelticket.Input{Actor: owner, TicketID: tk.ID})
	require.Error(t, err)
	stored, _ := r.store.Ticket(tk.ID)
	require.Equal(t, ticket.StatusQueued, stored.Status)
	require.Equal(t, "queued", r.store.Jobs[0].Status)
	require.Empty(t, r.store.Audit)
	require.Empty(t, r.store.Outbox)
}

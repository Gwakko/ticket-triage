package getticket_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/Gwakko/ticket-triage/internal/domain/apperr"
	"github.com/Gwakko/ticket-triage/internal/domain/attachment"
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

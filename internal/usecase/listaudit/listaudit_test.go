package listaudit_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/Gwakko/ticket-triage/internal/domain/apperr"
	"github.com/Gwakko/ticket-triage/internal/testkit/memstore"
	"github.com/Gwakko/ticket-triage/internal/usecase/listaudit"
	"github.com/Gwakko/ticket-triage/internal/usecase/port"
)

var (
	start    = time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
	reviewer = port.Actor{KeyName: "svc-reviewer", Role: port.RoleReviewer}
)

func seed(store *memstore.Store, ticketID uuid.UUID, n int) {
	for i := 0; i < n; i++ {
		id := ticketID
		store.Audit = append(store.Audit, port.AuditEntry{
			OccurredAt: start.Add(time.Duration(i) * time.Second), ActorType: port.ActorTypeSystem, ActorID: "worker",
			Action: fmt.Sprintf("a.%d", i), TicketID: &id, Details: map[string]string{"n": fmt.Sprint(i)},
		})
	}
}

func run(t *testing.T, store *memstore.Store, in listaudit.Input) (listaudit.Output, error) {
	t.Helper()
	in.Actor = reviewer
	return listaudit.New(listaudit.Deps{Tx: store}).Execute(context.Background(), in)
}

func TestPagesFollowTheCursorAndEndWithoutOne(t *testing.T) {
	store := memstore.New()
	tid := uuid.New()
	seed(store, tid, 5)
	seed(store, uuid.New(), 3) // another ticket

	first, err := run(t, store, listaudit.Input{TicketID: tid, Limit: 2})
	require.NoError(t, err)
	require.Len(t, first.Items, 2)
	require.Equal(t, "a.0", first.Items[0].Action)
	require.NotEmpty(t, first.NextCursor)

	second, err := run(t, store, listaudit.Input{TicketID: tid, Limit: 2, Cursor: first.NextCursor})
	require.NoError(t, err)
	require.Equal(t, []string{"a.2", "a.3"}, []string{second.Items[0].Action, second.Items[1].Action})

	last, err := run(t, store, listaudit.Input{TicketID: tid, Limit: 2, Cursor: second.NextCursor})
	require.NoError(t, err)
	require.Len(t, last.Items, 1)
	require.Empty(t, last.NextCursor)
}

func TestExactlyOnePageHasNoCursor(t *testing.T) {
	store := memstore.New()
	tid := uuid.New()
	seed(store, tid, 2)
	out, err := run(t, store, listaudit.Input{TicketID: tid, Limit: 2})
	require.NoError(t, err)
	require.Len(t, out.Items, 2)
	require.Empty(t, out.NextCursor)
}

func TestTheDefaultLimitIs50(t *testing.T) {
	store := memstore.New()
	tid := uuid.New()
	seed(store, tid, 60)
	out, err := run(t, store, listaudit.Input{TicketID: tid})
	require.NoError(t, err)
	require.Len(t, out.Items, 50)
	require.NotEmpty(t, out.NextCursor)
}

func TestBadParametersAndRoles(t *testing.T) {
	store := memstore.New()
	for _, in := range []listaudit.Input{{Limit: 201}, {Limit: -1}} {
		_, err := run(t, store, in)
		require.True(t, apperr.Is(err, apperr.InvalidParameter), "%+v", in)
	}
	for _, c := range []string{"abc", "-1", "01", "1.5", " 3"} {
		_, err := run(t, store, listaudit.Input{Cursor: c})
		require.True(t, apperr.Is(err, apperr.InvalidCursor), c)
	}
	_, err := listaudit.New(listaudit.Deps{Tx: store}).Execute(context.Background(),
		listaudit.Input{Actor: port.Actor{KeyName: "i", Role: port.RoleIntake}})
	require.True(t, apperr.Is(err, apperr.Forbidden))
}

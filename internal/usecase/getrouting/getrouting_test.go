package getrouting_test

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/Gwakko/ticket-triage/internal/config"
	"github.com/Gwakko/ticket-triage/internal/domain/apperr"
	"github.com/Gwakko/ticket-triage/internal/testkit"
	"github.com/Gwakko/ticket-triage/internal/testkit/memstore"
	"github.com/Gwakko/ticket-triage/internal/usecase/getrouting"
	"github.com/Gwakko/ticket-triage/internal/usecase/port"
	"github.com/Gwakko/ticket-triage/internal/usecase/routing"
)

const secret = "ZZ-SECRET-MARKER"

var now = time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)

func newUC(t *testing.T, store *memstore.Store) *getrouting.UseCase {
	t.Helper()
	data, err := os.ReadFile("../../../config/routing.fake-fallback.json")
	require.NoError(t, err)
	rc, err := config.ParseRouting(data)
	require.NoError(t, err)
	for name, p := range rc.Providers {
		p.APIKeyEnv, p.Endpoint = secret+"_ENV", "https://"+secret+".example"
		p.Extra = map[string]string{"k": secret}
		rc.Providers[name] = p
	}
	pdata, err := os.ReadFile("../../../config/policy.json")
	require.NoError(t, err)
	pc, err := config.ParsePolicy(pdata)
	require.NoError(t, err)
	return getrouting.New(getrouting.Deps{
		Tx: store, Clock: testkit.NewFakeClock(now), Routing: rc, Policy: pc, LoadedAt: now.Add(-time.Hour),
	})
}

func TestTheViewHasTheStagesInOrderAndNoSecret(t *testing.T) {
	store := memstore.New()
	out, err := newUC(t, store).Execute(context.Background(), getrouting.Input{Actor: port.Actor{Role: port.RoleReviewer}})
	require.NoError(t, err)

	require.Equal(t, getrouting.Source, out.Source)
	require.NotEmpty(t, out.RoutingVersion)
	require.Len(t, out.RoutingSHA256, 64)
	require.NotEmpty(t, out.PolicyVersion)
	require.Equal(t, now.Add(-time.Hour), out.LoadedAt)
	var names []routing.Stage
	for _, s := range out.Stages {
		names = append(names, s.Name)
	}
	require.Equal(t, routing.Stages(), names)
	require.NotEmpty(t, out.Stages[0].Chain)
	require.True(t, out.Stages[0].On)
	for _, s := range out.Stages {
		for _, r := range s.Chain {
			require.NotEmpty(t, r.RouteID)
			require.NotEmpty(t, r.Capabilities)
			require.Positive(t, r.MaxInflight)
		}
	}

	raw, err := json.Marshal(out)
	require.NoError(t, err)
	require.NotContains(t, string(raw), secret, "the view has no field that can carry a secret")
	for _, key := range []string{"api_key_env", "APIKeyEnv", "Endpoint", "Extra"} {
		require.False(t, strings.Contains(string(raw), `"`+key+`"`), key)
	}
}

func TestVersionsInUseCoverTheLast24Hours(t *testing.T) {
	store := memstore.New()
	add := func(version string, at time.Time) {
		store.LLMCalls = append(store.LLMCalls, port.LLMCall{ID: uuid.New(), TicketID: uuid.New(), RoutingVersion: version, CreatedAt: at})
	}
	add("v-old", now.Add(-25*time.Hour))
	add("v-new", now.Add(-2*time.Hour))
	add("v-new", now.Add(-time.Hour))

	out, err := newUC(t, store).Execute(context.Background(), getrouting.Input{Actor: port.Actor{Role: port.RoleReviewer}})

	require.NoError(t, err)
	require.Len(t, out.RoutingVersionsInUse, 1)
	require.Equal(t, getrouting.VersionUse{RoutingVersion: "v-new", Calls24h: 2, LastCallAt: now.Add(-time.Hour)}, out.RoutingVersionsInUse[0])
}

func TestTheIntakeRoleIsForbidden(t *testing.T) {
	_, err := newUC(t, memstore.New()).Execute(context.Background(), getrouting.Input{Actor: port.Actor{Role: port.RoleIntake}})
	require.True(t, apperr.Is(err, apperr.Forbidden))
}

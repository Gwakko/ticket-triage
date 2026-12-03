package idgen_test

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/Gwakko/ticket-triage/internal/adapter/idgen"
)

func TestUUIDv7_NewID_IsVersion7AndUnique(t *testing.T) {
	g := idgen.UUIDv7{}
	seen := map[uuid.UUID]struct{}{}
	for range 100 {
		id, err := g.NewID()
		require.NoError(t, err)
		require.Equal(t, uuid.Version(7), id.Version())
		_, dup := seen[id]
		require.False(t, dup)
		seen[id] = struct{}{}
	}
}

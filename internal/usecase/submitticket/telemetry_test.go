package submitticket_test

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/Gwakko/ticket-triage/internal/adapter/idgen"
	"github.com/Gwakko/ticket-triage/internal/usecase/port"
	"github.com/Gwakko/ticket-triage/internal/usecase/submitticket"
)

type received struct {
	port.Telemetry
	mu  sync.Mutex
	got []string
}

func (r *received) TicketReceived(channel string, replayed bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.got = append(r.got, channel+"/"+map[bool]string{true: "replayed", false: "new"}[replayed])
}

func TestExecute_CountsAcceptedSubmissionsWithTheirChannelAndReplayFlagButNotRejectedOnes(t *testing.T) {
	s := newSUT()
	m := &received{Telemetry: port.NopTelemetry()}
	s.uc = submitticket.New(submitticket.Deps{
		Tx: s.db, Blobs: s.blobs, Images: s.images, Clock: s.clock, IDs: idgen.UUIDv7{},
		Config:  submitticket.Config{MaxProcessing: 2 * time.Hour, JobMaxAttempts: 5},
		Metrics: m,
	})

	_, err := s.uc.Execute(context.Background(), input("key-00000001", "hello"))
	require.NoError(t, err)
	_, err = s.uc.Execute(context.Background(), input("key-00000001", "hello"))
	require.NoError(t, err)
	_, err = s.uc.Execute(context.Background(), input("key-00000001", "other text under the same key"))
	require.Error(t, err)
	_, err = s.uc.Execute(context.Background(), input("short", "hello"))
	require.Error(t, err)

	require.Equal(t, []string{"email/new", "email/replayed"}, m.got)
}

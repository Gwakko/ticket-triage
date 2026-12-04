package port_test

import (
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Gwakko/ticket-triage/internal/usecase/port"
)

func TestCallLog_KeepsEventsInOrderAndReturnsACopy(t *testing.T) {
	var l port.CallLog
	l.Add(port.CallEvent{Attempt: 1, Outcome: port.OutcomeTimeout})
	l.Add(port.CallEvent{Attempt: 2, Outcome: port.OutcomeOK})

	got := l.Events()
	got[0].Attempt = 99

	require.Equal(t, 1, l.Events()[0].Attempt)
	require.Equal(t, port.OutcomeOK, l.Events()[1].Outcome)
}

func TestCallLog_IsSafeForConcurrentUse(t *testing.T) {
	var l port.CallLog
	var wg sync.WaitGroup
	for range 50 {
		wg.Go(func() { l.Add(port.CallEvent{}) })
	}
	wg.Wait()
	require.Len(t, l.Events(), 50)
}

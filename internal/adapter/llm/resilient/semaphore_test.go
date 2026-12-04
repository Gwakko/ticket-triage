package resilient_test

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/Gwakko/ticket-triage/internal/adapter/llm/fake"
	"github.com/Gwakko/ticket-triage/internal/usecase/port"
)

// semWait is the only real-time wait of the package tests: a call blocked on a semaphore ends with
// its context after this long (the limit for semaphore tests is 100 ms).
const semWait = 50 * time.Millisecond

type result struct {
	resp port.ModelResponse
	err  error
}

// start runs a call in the background.
func start(ctx context.Context, r routeEnv, text string) <-chan result {
	ch := make(chan result, 1)
	go func() {
		resp, err := r.A.AnalyzeText(ctx, textReq(text))
		ch <- result{resp, err}
	}()
	return ch
}

// Covers: EC-134
func TestSemaphores_RouteLimitOneAndProviderLimitTwoAreNeverExceeded(t *testing.T) {
	gate := make(chan struct{})
	e := newEnv(t, provider("p", 2, 99, base, maxO), script("x", fake.Step{Wait: gate, Body: []byte(okBody)}))
	ra := route("a", e.prov)
	ra.MaxInflight = 1
	a, b := e.route(ra), e.route(route("b", e.prov))
	bg := context.Background()

	c1 := start(bg, a, "x")
	waitFor(t, func() bool { return e.fk.RouteStats("a").Current == 1 })
	c3 := start(bg, b, "x")
	waitFor(t, func() bool { return e.fk.ProviderStats().Current == 2 })
	c2 := start(bg, a, "x") // the second call on A must wait for the first
	waitFor(t, func() bool { return a.Guard.InFlight() == 1 && e.pg.InFlight() == 2 })
	require.Equal(t, 2, e.fk.ProviderStats().Current)
	require.Equal(t, 1, e.fk.RouteStats("a").Current)

	close(gate)
	for _, c := range []<-chan result{c1, c2, c3} {
		require.NoError(t, (<-c).err)
	}

	require.Equal(t, 1, e.fk.RouteStats("a").Max, "never more than 1 call on A")
	require.Equal(t, 2, e.fk.ProviderStats().Max, "never more than 2 calls on the provider")
	require.Equal(t, 2, e.fk.RouteStats("a").Total)
	require.Equal(t, 3, e.fk.ProviderStats().Total)
	require.Zero(t, a.Guard.InFlight())
	require.Zero(t, e.pg.InFlight())
}

// Covers: EC-134
func TestSemaphores_WaitingCallIsCancelledByItsContextWithoutLeakingASlot(t *testing.T) {
	gate := make(chan struct{})
	e := newEnv(t, provider("p", 2, 99, base, maxO), script("x", fake.Step{Wait: gate, Body: []byte(okBody)}))
	ra := route("a", e.prov)
	ra.MaxInflight = 1
	a := e.route(ra)
	c1 := start(context.Background(), a, "x")
	waitFor(t, func() bool { return e.fk.RouteStats("a").Current == 1 })

	ctx, cancel := context.WithTimeout(context.Background(), semWait)
	defer cancel()
	res := <-start(ctx, a, "x") // blocked on the route semaphore until the deadline

	le := kindOf(t, res.err, port.KindCancelled)
	require.ErrorIs(t, le, context.DeadlineExceeded)
	require.Equal(t, 1, e.fk.RouteStats("a").Total, "the waiting call never reached the provider")
	close(gate)
	require.NoError(t, (<-c1).err)
	require.Zero(t, a.Guard.InFlight())
	require.Zero(t, e.pg.InFlight())
	require.NoError(t, (<-start(context.Background(), a, "x")).err, "the slot is free again")
}

func TestSemaphores_ProviderLimitBlocksOtherRoutesAndReleasesTheRouteSlot(t *testing.T) {
	gate := make(chan struct{})
	e := newEnv(t, provider("p", 1, 99, base, maxO), script("x", fake.Step{Wait: gate, Body: []byte(okBody)}))
	rb := route("b", e.prov)
	rb.MaxInflight = 1
	a, b := e.route(route("a", e.prov)), e.route(rb)
	c1 := start(context.Background(), a, "x")
	waitFor(t, func() bool { return e.pg.InFlight() == 1 })

	ctx, cancel := context.WithTimeout(context.Background(), semWait)
	defer cancel()
	res := <-start(ctx, b, "x")

	requireKind(t, res.err, port.KindCancelled)
	require.Zero(t, b.Guard.InFlight(), "the route slot taken before the provider slot was given back")
	close(gate)
	require.NoError(t, (<-c1).err)
	require.NoError(t, (<-start(context.Background(), b, "x")).err)
}

func TestSemaphores_SerializedRoutesStillRetryCorrectlyUnderParallelLoad(t *testing.T) {
	e := newEnv(t, provider("p", 2, 99, base, maxO), script("x", okStep()))
	ra := route("a", e.prov)
	ra.MaxInflight = 1
	a := e.route(ra)

	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			_, err := a.A.AnalyzeText(context.Background(), textReq("x"))
			require.NoError(t, err)
		})
	}
	wg.Wait()

	require.Equal(t, 1, e.fk.RouteStats("a").Max)
	require.Equal(t, 8, e.fk.RouteStats("a").Total)
}

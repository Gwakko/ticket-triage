package resilient_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/Gwakko/ticket-triage/internal/adapter/llm/fake"
	"github.com/Gwakko/ticket-triage/internal/adapter/llm/resilient"
	"github.com/Gwakko/ticket-triage/internal/usecase/port"
)

const (
	base = 30 * time.Second
	maxO = 5 * time.Minute
)

// open429 and friends use a provider with a 3-failure breaker so transitions are short.
func newBreakerEnv(t *testing.T, sc fake.Script) (*env, routeEnv) {
	e := newEnv(t, provider("p", 4, 3, base, maxO), sc)
	r := e.route(route("a", e.prov))
	return e, r
}

func TestBreaker_ClosedToOpenExactlyAtThreshold(t *testing.T) {
	e, r := newBreakerEnv(t, script("x", errStep("overloaded")))

	for i := 1; i <= 2; i++ {
		_, _, err := r.call("x")
		requireKind(t, err, port.KindOverloaded)
		require.Equal(t, resilient.StateClosed, r.Guard.State(), "after %d failures", i)
		require.Equal(t, resilient.StateClosed, e.pg.State())
	}
	_, _, _ = r.call("x")

	require.Equal(t, resilient.StateOpen, r.Guard.State())
	require.Equal(t, resilient.StateOpen, e.pg.State())
}

func TestBreaker_SuccessResetsTheConsecutiveCounter(t *testing.T) {
	e, r := newBreakerEnv(t, script("x", errStep("server_error"), errStep("server_error"), okStep(), errStep("server_error"), errStep("server_error")))

	for range 5 {
		_, _, _ = r.call("x")
	}

	require.Equal(t, resilient.StateClosed, r.Guard.State())
	require.Equal(t, resilient.StateClosed, e.pg.State())
}

func TestBreaker_OpenRefusesWithoutNetworkAndReportsRetryAt(t *testing.T) {
	e, r := newBreakerEnv(t, script("x", errStep("overloaded")))
	for range 3 {
		_, _, _ = r.call("x")
	}
	callsBefore := len(e.fk.Calls())
	e.clock.Advance(10 * time.Second)

	_, evs, err := r.call("x")

	co := openOf(t, err, port.ScopeProvider) // the provider breaker is checked first
	require.Equal(t, t0.Add(base), co.RetryAt)
	require.Len(t, e.fk.Calls(), callsBefore, "no call reached the provider")
	require.Equal(t, []port.CallOutcome{port.OutcomeCircuitOpen}, outcomes(evs))
	require.Equal(t, port.ScopeProvider, evs[0].Scope)
}

func TestBreaker_OpenBecomesHalfOpenExactlyWhenTheTimeIsUp(t *testing.T) {
	e, r := newBreakerEnv(t, script("x", errStep("overloaded"), errStep("overloaded"), errStep("overloaded"), okStep()))
	for range 3 {
		_, _, _ = r.call("x")
	}

	e.clock.Advance(base - time.Nanosecond)
	_, _, err := r.call("x")
	requireOpen(t, err, port.ScopeProvider)
	require.Equal(t, resilient.StateOpen, e.pg.State())

	e.clock.Advance(time.Nanosecond)
	require.Equal(t, resilient.StateHalfOpen, e.pg.State())
	_, _, err = r.call("x")
	require.NoError(t, err)
}

// Covers: EC-81
func TestBreaker_HalfOpenProbeSuccessClosesBothBreakers(t *testing.T) {
	e, r := newBreakerEnv(t, script("x", errStep("overloaded"), errStep("overloaded"), errStep("overloaded"), okStep()))
	for range 3 {
		_, _, _ = r.call("x")
	}
	e.clock.Advance(base)

	resp, _, err := r.call("x")

	require.NoError(t, err)
	require.JSONEq(t, okBody, string(resp.Body))
	require.Equal(t, resilient.StateClosed, r.Guard.State())
	require.Equal(t, resilient.StateClosed, e.pg.State())
}

// Covers: EC-81
func TestBreaker_HalfOpenProbeFailureReopensForDoubledTime(t *testing.T) {
	e, r := newBreakerEnv(t, script("x", errStep("overloaded")))
	for range 3 {
		_, _, _ = r.call("x")
	}
	e.clock.Advance(base)

	_, _, err := r.call("x") // the probe fails
	requireKind(t, err, port.KindOverloaded)

	require.Equal(t, resilient.StateOpen, e.pg.State())
	e.clock.Advance(2*base - time.Nanosecond)
	_, _, err = r.call("x")
	co := openOf(t, err, port.ScopeProvider)
	require.Equal(t, e.clock.Now().Add(time.Nanosecond), co.RetryAt, "open for 60 s from the failed probe")
	e.clock.Advance(time.Nanosecond)
	require.Equal(t, resilient.StateHalfOpen, e.pg.State())
}

// Covers: EC-81
func TestBreaker_RepeatedProbeFailuresDoubleUpToOpenMax(t *testing.T) {
	e, r := newBreakerEnv(t, script("x", errStep("overloaded")))
	for range 3 {
		_, _, _ = r.call("x")
	}

	want := []time.Duration{60 * time.Second, 120 * time.Second, 240 * time.Second, maxO, maxO}
	prev := base
	for i, d := range want {
		e.clock.Advance(prev)    // the previous open time is over
		_, _, err := r.call("x") // the probe fails
		requireKind(t, err, port.KindOverloaded)
		_, _, err = r.call("x")
		co := openOf(t, err, port.ScopeProvider)
		require.Equal(t, d, co.RetryAt.Sub(e.clock.Now()), "open time after probe failure %d", i+1)
		prev = d
	}
}

func TestBreaker_ProbeSuccessResetsOpenTimeToTheBase(t *testing.T) {
	e, r := newBreakerEnv(t, script("x",
		errStep("overloaded"), errStep("overloaded"), errStep("overloaded"), // open for 30 s
		errStep("overloaded"), // failed probe: 60 s
		okStep(),              // good probe: closed, back to 30 s
		errStep("overloaded"), errStep("overloaded"), errStep("overloaded")))
	for range 3 {
		_, _, _ = r.call("x")
	}
	e.clock.Advance(base)
	_, _, _ = r.call("x")
	e.clock.Advance(2 * base)
	_, _, err := r.call("x")
	require.NoError(t, err)
	require.Equal(t, resilient.StateClosed, e.pg.State())

	for range 3 {
		_, _, _ = r.call("x")
	}

	_, _, err = r.call("x")
	co := openOf(t, err, port.ScopeProvider)
	require.Equal(t, base, co.RetryAt.Sub(e.clock.Now()))
}

func TestBreaker_OnlyOneProbeIsAdmittedWhenHalfOpen(t *testing.T) {
	gate := make(chan struct{})
	e, r := newBreakerEnv(t, script("x", errStep("overloaded"), errStep("overloaded"), errStep("overloaded"), fake.Step{Wait: gate, Body: []byte(okBody)}))
	for range 3 {
		_, _, _ = r.call("x")
	}
	e.clock.Advance(base)

	done := make(chan error, 1)
	go func() { _, _, err := r.call("x"); done <- err }()
	waitFor(t, func() bool { return e.fk.ProviderStats().Current == 1 })

	_, _, err := r.call("x") // second caller while the probe is in flight

	requireOpen(t, err, port.ScopeProvider)
	require.Equal(t, 4, e.fk.ProviderStats().Total, "the refused call did not reach the fake")
	close(gate)
	require.NoError(t, <-done)
	require.Equal(t, resilient.StateClosed, e.pg.State())
}

// 429 and request errors leave the counters alone, in every state.
func TestBreaker_RateLimitedAndClientErrorsDoNotTouchCounters(t *testing.T) {
	e, r := newBreakerEnv(t, script("x",
		errStep("overloaded"), errStep("overloaded"), // 2 of 3
		fake.Step{Error: "rate_limited", RetryAfterS: 1}, errStep("client_error"), // neither counts nor resets
		errStep("overloaded"))) // third failure opens
	_, _, _ = r.call("x")
	_, _, _ = r.call("x")

	_, _, err := r.call("x")
	requireKind(t, err, port.KindRateLimited)
	_, _, err = r.call("x")
	requireKind(t, err, port.KindClientError)
	require.Equal(t, resilient.StateClosed, e.pg.State())
	_, _, _ = r.call("x")

	require.Equal(t, resilient.StateOpen, e.pg.State(), "the counter still held 2 after 429 and 400")
	require.Equal(t, resilient.StateOpen, r.Guard.State())
}

func TestBreaker_ManyRateLimitedAnswersNeverOpen(t *testing.T) {
	e, r := newBreakerEnv(t, script("x", fake.Step{Error: "rate_limited", RetryAfterS: 1}))

	for range 10 {
		_, _, err := r.call("x")
		requireKind(t, err, port.KindRateLimited)
	}

	require.Equal(t, resilient.StateClosed, e.pg.State())
	require.Equal(t, resilient.StateClosed, r.Guard.State())
}

func TestBreaker_ProbeEndingWithARequestErrorProvesConnectivity(t *testing.T) {
	e, r := newBreakerEnv(t, script("x", errStep("overloaded"), errStep("overloaded"), errStep("overloaded"), errStep("client_error")))
	for range 3 {
		_, _, _ = r.call("x")
	}
	e.clock.Advance(base)

	_, _, err := r.call("x")

	requireKind(t, err, port.KindClientError)
	require.Equal(t, resilient.StateClosed, e.pg.State())
	require.Equal(t, resilient.StateClosed, r.Guard.State())
}

func TestBreaker_CancelledProbeIsReleasedAndNextCallProbes(t *testing.T) {
	e, r := newBreakerEnv(t, script("x", errStep("overloaded"), errStep("overloaded"), errStep("overloaded"), fake.Step{BlockUntilCancelled: true}, okStep()))
	for range 3 {
		_, _, _ = r.call("x")
	}
	e.clock.Advance(base)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { _, err := r.A.AnalyzeText(ctx, textReq("x")); done <- err }()
	waitFor(t, func() bool { return e.fk.ProviderStats().Current == 1 })

	cancel()

	requireKind(t, <-done, port.KindCancelled)
	require.Equal(t, resilient.StateHalfOpen, e.pg.State())
	_, _, err := r.call("x")
	require.NoError(t, err)
	require.Equal(t, resilient.StateClosed, e.pg.State())
}

// Route-level only errors (404 of a model) open the route breaker and leave the provider alone.
func TestBreaker_RouteScopeErrorCountsOnTheRouteOnly(t *testing.T) {
	e := newEnv(t, provider("p", 4, 3, base, maxO), nil)
	st := &stub{errs: []error{llmErr(port.KindClientError, 404, port.ScopeRoute)}}
	r := e.wrap(route("a", e.prov), st)

	for range 3 {
		_, _, err := r.call("x")
		requireKind(t, err, port.KindClientError)
	}

	require.Equal(t, resilient.StateOpen, r.Guard.State())
	require.Equal(t, resilient.StateClosed, e.pg.State())
	_, _, err := r.call("x")
	requireOpen(t, err, port.ScopeRoute)
	require.Equal(t, 3, st.count())
}

// Provider-level only errors (network, auth) leave the route breakers closed.
func TestBreaker_ProviderScopeErrorCountsOnTheProviderOnly(t *testing.T) {
	e, r := newBreakerEnv(t, script("x", errStep("network_error")))

	for range 3 {
		_, _, _ = r.call("x")
	}

	require.Equal(t, resilient.StateOpen, e.pg.State())
	require.Equal(t, resilient.StateClosed, r.Guard.State())
}

func TestBreaker_RouteBreakerSettingsOverrideTheProviderAndDefaultToIt(t *testing.T) {
	e := newEnv(t, provider("p", 4, 5, base, maxO), script("x", errStep("overloaded")))
	own := route("own", e.prov)
	own.Breaker = &routingBreaker{Failures: 2, Open: base, OpenMax: maxO}
	inherit := route("inherit", e.prov)
	ro, ri := e.route(own), e.route(inherit)

	for range 2 {
		_, _, _ = ro.call("x")
	}
	require.Equal(t, resilient.StateOpen, ro.Guard.State(), "own threshold of 2")
	require.Equal(t, resilient.StateClosed, e.pg.State())

	for range 2 {
		_, _, _ = ri.call("x")
	}
	require.Equal(t, resilient.StateClosed, ri.Guard.State(), "inherited threshold of 5")
}

// A provider half-open trial must not bypass an open route breaker, and must not be consumed by it.
func TestBreaker_HalfOpenProviderProbeDoesNotBypassAnOpenRouteBreaker(t *testing.T) {
	e := newEnv(t, provider("p", 4, 1, base, maxO), script("x", errStep("overloaded"), okStep()))
	a := route("a", e.prov)
	a.Breaker = &routingBreaker{Failures: 1, Open: 4 * base, OpenMax: maxO}
	ra, rb := e.route(a), e.route(route("b", e.prov))
	_, _, _ = ra.call("x") // opens the provider (30 s) and route a (120 s)
	e.clock.Advance(base)
	require.Equal(t, resilient.StateHalfOpen, e.pg.State())
	require.Equal(t, resilient.StateOpen, ra.Guard.State())
	before := len(e.fk.Calls())

	_, _, err := ra.call("x")

	requireOpen(t, err, port.ScopeRoute)
	require.Len(t, e.fk.Calls(), before)
	require.Equal(t, resilient.StateHalfOpen, e.pg.State(), "the probe was released, not spent")
	_, _, err = rb.call("x") // a healthy route of the same provider takes the probe
	require.NoError(t, err)
	require.Equal(t, resilient.StateClosed, e.pg.State())
}

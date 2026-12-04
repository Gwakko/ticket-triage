package resilient_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/Gwakko/ticket-triage/internal/adapter/llm/fake"
	"github.com/Gwakko/ticket-triage/internal/adapter/llm/resilient"
	"github.com/Gwakko/ticket-triage/internal/domain/attachment"
	"github.com/Gwakko/ticket-triage/internal/domain/resultmeta"
	"github.com/Gwakko/ticket-triage/internal/usecase/port"
)

func retrying(e *env, id string, attempts int) routeEnv {
	r := route(id, e.prov)
	r.Retries = attempts
	return e.route(r)
}

func TestRetries_ServerErrorsThenSuccessUseJitterPauses(t *testing.T) {
	e := newEnv(t, provider("p", 4, 99, base, maxO), script("x", errStep("server_error"), errStep("server_error"), okStep()))
	r := retrying(e, "a", 3)

	resp, evs, err := r.call("x")

	require.NoError(t, err)
	require.JSONEq(t, okBody, string(resp.Body))
	// full jitter rand(0, min(8 s, 1 s * 2^i)) with rand = 0.5: 1 s then 2 s
	require.Equal(t, []time.Duration{time.Second, 2 * time.Second}, e.pauses())
	require.Equal(t, []port.CallOutcome{port.OutcomeServerError, port.OutcomeServerError, port.OutcomeOK}, outcomes(evs))
	for i, ev := range evs {
		require.Equal(t, i+1, ev.Attempt)
		require.Equal(t, resultmeta.RouteID("a"), ev.Route)
		require.Equal(t, "p", ev.Provider)
	}
	require.Equal(t, 500, evs[0].HTTPStatus)
}

func TestRetries_JitterIsCappedAtEightSeconds(t *testing.T) {
	e := newEnv(t, provider("p", 4, 99, base, maxO), script("x", errStep("overloaded")))
	r := retrying(e, "a", 6)

	_, evs, err := r.call("x")

	requireKind(t, err, port.KindOverloaded)
	require.Len(t, evs, 6)
	require.Equal(t, []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 4 * time.Second, 4 * time.Second}, e.pauses(),
		"0.5 * min(8 s, 2^i s)")
}

func TestRetries_UseTheRandomPortForJitter(t *testing.T) {
	e := newEnv(t, provider("p", 4, 99, base, maxO), script("x", errStep("network_error")))
	r := e.route(func() routingRoute { x := route("a", e.prov); x.Retries = 3; return x }(), resilient.WithRandom(fixedRandom(0.25)))

	_, _, _ = r.call("x")

	require.Equal(t, []time.Duration{500 * time.Millisecond, time.Second}, e.pauses())
}

func TestRetries_AttemptsAreTheRetriesSettingAndTheLastErrorIsReturned(t *testing.T) {
	e := newEnv(t, provider("p", 4, 99, base, maxO), script("x", errStep("timeout"), errStep("server_error"), errStep("overloaded")))
	r := retrying(e, "a", 3)

	_, evs, err := r.call("x")

	requireKind(t, err, port.KindOverloaded)
	require.Len(t, e.fk.Calls(), 3)
	require.Equal(t, []port.CallOutcome{port.OutcomeTimeout, port.OutcomeServerError, port.OutcomeOverloaded}, outcomes(evs))
}

func TestRetries_RequestErrorsAuthAndCapabilityAreNotRetried(t *testing.T) {
	for _, kind := range []string{"client_error", "auth_error"} {
		t.Run(kind, func(t *testing.T) {
			e := newEnv(t, provider("p", 4, 99, base, maxO), script("x", errStep(kind)))
			r := retrying(e, "a", 3)

			_, evs, err := r.call("x")

			requireKind(t, err, port.LLMErrorKind(kind))
			require.Len(t, e.fk.Calls(), 1)
			require.Empty(t, e.pauses())
			require.Len(t, evs, 1)
		})
	}
	t.Run("capability_unsupported", func(t *testing.T) {
		e := newEnv(t, provider("p", 4, 99, base, maxO), nil)
		st := &stub{errs: []error{port.ErrCapabilityUnsupported}}
		r := e.wrap(func() routingRoute { x := route("a", e.prov); x.Retries = 3; return x }(), st)

		_, evs, err := r.call("x")

		requireKind(t, err, port.KindCapabilityUnsupported)
		require.ErrorIs(t, err, port.ErrCapabilityUnsupported)
		require.Equal(t, 1, st.count())
		require.Equal(t, []port.CallOutcome{port.OutcomeCapabilityUnsupported}, outcomes(evs))
		require.Equal(t, resilient.StateClosed, e.pg.State())
		require.Equal(t, resilient.StateClosed, r.Guard.State())
	})
}

// Covers: EC-79
func TestRateLimitedWithRetryAfterPausesThenSucceedsWithoutTouchingBreakers(t *testing.T) {
	e := newEnv(t, provider("p", 4, 2, base, maxO), script("x", fake.Step{Error: "rate_limited", RetryAfterS: 3}, okStep()))
	r := retrying(e, "a", 3)

	resp, evs, err := r.call("x")

	require.NoError(t, err)
	require.JSONEq(t, okBody, string(resp.Body))
	require.Equal(t, []time.Duration{3 * time.Second}, e.pauses())
	require.Equal(t, t0.Add(3*time.Second), e.clock.Now(), "the pause moved the fake clock by exactly 3 s")
	require.Equal(t, []port.CallOutcome{port.OutcomeRateLimited, port.OutcomeOK}, outcomes(evs))
	require.Equal(t, resilient.StateClosed, e.pg.State())
	require.Equal(t, resilient.StateClosed, r.Guard.State())
}

func TestRateLimitedPauseIsCappedAtThirtySeconds(t *testing.T) {
	e := newEnv(t, provider("p", 4, 99, base, maxO), script("x", fake.Step{Error: "rate_limited", RetryAfterS: 120}, okStep()))
	r := retrying(e, "a", 2)

	_, _, err := r.call("x")

	require.NoError(t, err)
	require.Equal(t, []time.Duration{30 * time.Second}, e.pauses())
}

func TestRateLimitedStillFailingAfterRetriesReturnsTheErrorForFallback(t *testing.T) {
	e := newEnv(t, provider("p", 4, 99, base, maxO), script("x", fake.Step{Error: "rate_limited", RetryAfterS: 1}))
	r := retrying(e, "a", 3)

	_, evs, err := r.call("x")

	le := kindOf(t, err, port.KindRateLimited)
	require.Equal(t, time.Second, le.RetryAfter)
	require.Len(t, evs, 3)
}

func TestRetries_PauseThatDoesNotFitTheLeaseMinusThirtySecondsIsNotWaited(t *testing.T) {
	e := newEnv(t, provider("p", 4, 99, base, maxO), script("x", fake.Step{Error: "rate_limited", RetryAfterS: 3}, okStep()))
	r := retrying(e, "a", 3)
	// 3 s pause from t0 ends at t0+3 s; the lease ends at t0+32 s, minus 30 s margin = t0+2 s.
	ctx, cancel := context.WithDeadline(context.Background(), t0.Add(32*time.Second))
	defer cancel()

	_, err := r.A.AnalyzeText(ctx, textReq("x"))

	requireKind(t, err, port.KindRateLimited)
	require.Empty(t, e.pauses())
	require.Len(t, e.fk.Calls(), 1)
}

func TestRetries_PauseThatFitsTheLeaseIsWaited(t *testing.T) {
	e := newEnv(t, provider("p", 4, 99, base, maxO), script("x", fake.Step{Error: "rate_limited", RetryAfterS: 3}, okStep()))
	r := retrying(e, "a", 3)
	ctx, cancel := context.WithDeadline(context.Background(), t0.Add(34*time.Second)) // margin ends at t0+4 s
	defer cancel()

	_, err := r.A.AnalyzeText(ctx, textReq("x"))

	require.NoError(t, err)
	require.Equal(t, []time.Duration{3 * time.Second}, e.pauses())
}

func TestRetries_ContextEndedDuringThePauseStopsWithCancelled(t *testing.T) {
	e := newEnv(t, provider("p", 4, 99, base, maxO), script("x", errStep("server_error")))
	ctx, cancel := context.WithCancel(context.Background())
	r := e.route(func() routingRoute { x := route("a", e.prov); x.Retries = 3; return x }(),
		resilient.WithSleep(func(ctx context.Context, _ time.Duration) error { cancel(); return ctx.Err() }))

	_, err := r.A.AnalyzeText(ctx, textReq("x"))

	requireKind(t, err, port.KindCancelled)
	require.Len(t, e.fk.Calls(), 1)
}

func TestTimeout_AttemptContextUsesTheRouteTimeoutAndCountsAtBothBreakers(t *testing.T) {
	e := newEnv(t, provider("p", 4, 3, base, maxO), script("x", fake.Step{BlockUntilCancelled: true}))
	var seen []time.Duration
	expired := func(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc) {
		seen = append(seen, d)
		return context.WithDeadline(ctx, time.Unix(1, 0)) // the timeout elapsed
	}
	rt := route("a", e.prov)
	rt.Retries, rt.Timeout = 3, 45*time.Second
	r := e.route(rt, resilient.WithAttemptContext(expired))

	_, evs, err := r.call("x")

	le := kindOf(t, err, port.KindTimeout)
	require.Equal(t, port.ScopeBoth, le.Scope)
	require.Equal(t, []time.Duration{45 * time.Second, 45 * time.Second, 45 * time.Second}, seen)
	require.Len(t, evs, 3)
	require.Equal(t, resilient.StateOpen, e.pg.State(), "three timeouts, threshold 3")
	require.Equal(t, resilient.StateOpen, r.Guard.State())
}

func TestTimeout_AdapterReportingCancelledWhenTheAttemptDeadlinePassedIsATimeout(t *testing.T) {
	e := newEnv(t, provider("p", 4, 99, base, maxO), nil)
	st := &stub{errs: []error{llmErr(port.KindCancelled, 0, "")}}
	expired := func(ctx context.Context, _ time.Duration) (context.Context, context.CancelFunc) {
		return context.WithDeadline(ctx, time.Unix(1, 0))
	}
	r := e.wrap(route("a", e.prov), st, resilient.WithAttemptContext(expired))

	_, evs, err := r.call("x")

	requireKind(t, err, port.KindTimeout)
	require.Equal(t, []port.CallOutcome{port.OutcomeTimeout}, outcomes(evs))
}

func TestClassification_UnknownErrorIsAServerErrorAtBothLevels(t *testing.T) {
	e := newEnv(t, provider("p", 4, 1, base, maxO), nil)
	r := e.wrap(route("a", e.prov), &stub{errs: []error{errors.New("boom")}})

	_, evs, err := r.call("x")

	le := kindOf(t, err, port.KindServerError)
	require.Equal(t, port.ScopeBoth, le.Scope)
	require.Equal(t, []port.CallOutcome{port.OutcomeServerError}, outcomes(evs))
	require.Equal(t, resilient.StateOpen, e.pg.State())
	require.Equal(t, resilient.StateOpen, r.Guard.State())
}

func TestCancelledContextIsNotRetriedNotRecordedAndNotCounted(t *testing.T) {
	e := newEnv(t, provider("p", 4, 1, base, maxO), script("x", fake.Step{BlockUntilCancelled: true}))
	r := retrying(e, "a", 3)
	ctx, cancel := context.WithCancel(context.Background())
	req := textReq("x")
	done := make(chan error, 1)
	go func() { _, err := r.A.AnalyzeText(ctx, req); done <- err }()
	waitFor(t, func() bool { return e.fk.ProviderStats().Current == 1 })

	cancel()

	requireKind(t, <-done, port.KindCancelled)
	require.Len(t, e.fk.Calls(), 1)
	require.Empty(t, req.Trace.Log.Events())
	require.Equal(t, resilient.StateClosed, e.pg.State())
	require.Equal(t, resilient.StateClosed, r.Guard.State())
}

func TestRefusalAndMaxTokensAreSuccessesOfTheTransport(t *testing.T) {
	cases := map[string]struct {
		step fake.Step
		out  port.CallOutcome
		stop port.StopReason
	}{
		"refusal":    {fake.Step{StopReason: "refusal"}, port.OutcomeRefusal, port.StopRefusal},
		"max_tokens": {fake.Step{StopReason: "max_tokens", Raw: `{"cat`}, port.OutcomeMaxTokens, port.StopMaxTokens},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t, provider("p", 4, 99, base, maxO), script("x", errStep("overloaded"), c.step))
			r := retrying(e, "a", 2)

			resp, evs, err := r.call("x")

			require.NoError(t, err)
			require.Equal(t, c.stop, resp.StopReason)
			require.Equal(t, c.out, evs[len(evs)-1].Outcome)
			require.Len(t, e.fk.Calls(), 2, "no retry after the answer")
		})
	}
}

func TestEvents_SuccessCarriesUsageModelAndDuration(t *testing.T) {
	st := fake.Step{Body: []byte(okBody), Usage: &fake.StepUsage{Input: 11, Output: 7, CacheRead: 3}}
	e := newEnv(t, provider("p", 4, 99, base, maxO), script("x", st))
	r := retrying(e, "a", 1)

	_, evs, _ := r.call("x")

	require.Len(t, evs, 1)
	require.Equal(t, port.Usage{Input: 11, Output: 7, CacheRead: 3}, evs[0].Usage)
	require.Equal(t, port.StopEndTurn, evs[0].StopReason)
	require.Equal(t, "fake-fast", evs[0].Model)
	require.Equal(t, t0, evs[0].StartedAt)
}

func TestEvents_NoLogMeansNoRecordingAndNoFailure(t *testing.T) {
	e := newEnv(t, provider("p", 4, 99, base, maxO), script("x", okStep()))
	r := retrying(e, "a", 1)
	req := textReq("x")
	req.Trace.Log = nil

	_, err := r.A.AnalyzeText(context.Background(), req)

	require.NoError(t, err)
}

// Covers: EC-80
func TestOverloadedFiveTimesOpensTheBreakerAndTheNextCallDoesNotReachTheProvider(t *testing.T) {
	e := newEnv(t, provider("p", 4, 5, base, maxO), script("x", errStep("overloaded")))
	r := retrying(e, "a", 1)

	for range 5 {
		_, _, err := r.call("x")
		requireKind(t, err, port.KindOverloaded)
	}

	require.Equal(t, resilient.StateOpen, e.pg.State())
	require.Equal(t, resilient.StateOpen, r.Guard.State())
	_, evs, err := r.call("x")
	co := openOf(t, err, port.ScopeProvider)
	require.Equal(t, t0.Add(base), co.RetryAt, "the job can be postponed until RetryAt")
	require.Len(t, e.fk.Calls(), 5, "the sixth call never reached the fake")
	require.Equal(t, []port.CallOutcome{port.OutcomeCircuitOpen}, outcomes(evs))
}

func TestOverloadedRetriesInsideOneCallCountPerAttemptAndStopWhenTheBreakerOpens(t *testing.T) {
	e := newEnv(t, provider("p", 4, 5, base, maxO), script("x", errStep("overloaded")))
	r := retrying(e, "a", 3)

	_, _, err := r.call("x") // attempts 1-3
	requireKind(t, err, port.KindOverloaded)
	_, evs, err := r.call("x") // attempts 4-5 open the breaker, the third is refused

	requireOpen(t, err, port.ScopeProvider)
	require.Equal(t, []port.CallOutcome{port.OutcomeOverloaded, port.OutcomeOverloaded, port.OutcomeCircuitOpen}, outcomes(evs))
	require.Len(t, e.fk.Calls(), 5)
}

// Covers: EC-84
func TestUnauthorizedIsNotRetriedInsideTheCallAndCountsAtTheProvider(t *testing.T) {
	e := newEnv(t, provider("p", 4, 2, base, maxO), script("x", errStep("auth_error")))
	r := retrying(e, "a", 3)

	_, evs, err := r.call("x")

	le := kindOf(t, err, port.KindAuthError)
	require.Equal(t, 401, le.HTTPStatus)
	require.Len(t, e.fk.Calls(), 1, "no retry inside the call")
	require.Empty(t, e.pauses())
	require.Equal(t, []port.CallOutcome{port.OutcomeAuthError}, outcomes(evs))
	_, _, _ = r.call("x")
	require.Equal(t, resilient.StateOpen, e.pg.State(), "it counted as a breaker error")
	require.Equal(t, resilient.StateClosed, r.Guard.State(), "provider level only")
}

// Covers: EC-133
func TestRouteBreakerOpensAloneProviderBreakerOpensAtItsOwnThreshold(t *testing.T) {
	// Provider threshold 7, route threshold 5 (the route inherits and is overridden below).
	e := newEnv(t, provider("p", 4, 7, base, maxO), script("x", errStep("overloaded")))
	rb := &routingBreaker{Failures: 5, Open: base, OpenMax: maxO}
	a1, a2 := route("a1", e.prov), route("a2", e.prov)
	a1.Breaker, a2.Breaker = rb, rb
	ra1, ra2 := e.route(a1), e.route(a2)

	for range 5 { // (a) five 529 on A1
		_, _, _ = ra1.call("x")
	}

	require.Equal(t, resilient.StateOpen, ra1.Guard.State(), "route A1 open")
	require.Equal(t, resilient.StateClosed, ra2.Guard.State(), "route A2 untouched")
	require.Equal(t, resilient.StateClosed, e.pg.State(), "the provider counted five but its threshold is seven")
	_, _, err := ra1.call("x")
	requireOpen(t, err, port.ScopeRoute)
	_, _, err = ra2.call("x") // A2 is called normally (it reaches the fake and gets the scripted 529)
	requireKind(t, err, port.KindOverloaded)
	_, _, _ = ra2.call("x") // seventh error at provider level: 5 from A1, 2 from A2
	require.Equal(t, resilient.StateOpen, e.pg.State(), "the provider opened by its own threshold")
	require.Equal(t, resilient.StateClosed, ra2.Guard.State())
}

// Covers: EC-133
func TestRouteBreakerOpenLeavesASiblingRouteServing(t *testing.T) {
	e := newEnv(t, provider("p", 4, 7, base, maxO), script("x", errStep("overloaded"), errStep("overloaded"), errStep("overloaded"), errStep("overloaded"), errStep("overloaded"), okStep()))
	rb := &routingBreaker{Failures: 5, Open: base, OpenMax: maxO}
	a1, a2 := route("a1", e.prov), route("a2", e.prov)
	a1.Breaker, a2.Breaker = rb, rb
	ra1, ra2 := e.route(a1), e.route(a2)
	for range 5 {
		_, _, _ = ra1.call("x")
	}

	resp, _, err := ra2.call("x")

	require.NoError(t, err)
	require.JSONEq(t, okBody, string(resp.Body))
	require.Equal(t, resilient.StateOpen, ra1.Guard.State())
	require.Equal(t, resilient.StateClosed, e.pg.State())
}

// Covers: EC-133
func TestProviderBreakerOpenBlocksAllItsRoutesButNotAnotherProvider(t *testing.T) {
	p := newEnv(t, provider("p", 4, 5, base, maxO), script("x", errStep("network_error")))
	q := newEnv(t, provider("q", 4, 5, base, maxO), script("x", okStep()))
	a1, a2, b := p.route(route("a1", p.prov)), p.route(route("a2", p.prov)), q.route(route("b", q.prov))

	for i := range 5 { // (b) five network errors on P through A1 and A2 interleaved
		r := a1
		if i%2 == 1 {
			r = a2
		}
		_, _, err := r.call("x")
		requireKind(t, err, port.KindNetworkError)
	}

	require.Equal(t, resilient.StateOpen, p.pg.State())
	require.Equal(t, resilient.StateClosed, a1.Guard.State(), "network errors count at provider level only")
	require.Equal(t, resilient.StateClosed, a2.Guard.State())
	before := len(p.fk.Calls())
	for _, r := range []routeEnv{a1, a2} {
		_, evs, err := r.call("x")
		requireOpen(t, err, port.ScopeProvider)
		require.Equal(t, []port.CallOutcome{port.OutcomeCircuitOpen}, outcomes(evs))
		require.Equal(t, port.ScopeProvider, evs[0].Scope)
	}
	require.Len(t, p.fk.Calls(), before, "A1 and A2 were skipped without a call")
	resp, _, err := b.call("x") // the chain [A1, B] answers through B
	require.NoError(t, err)
	require.JSONEq(t, okBody, string(resp.Body))
}

func TestBudget_RouteTokenBudgetRefusesBeforeAnyCall(t *testing.T) {
	e := newEnv(t, provider("p", 4, 1, base, maxO), script("x", okStep()))
	rt := route("a", e.prov)
	rt.Params.MaxTokens = 1000
	// system "system" = 6 bytes, text "x" = 1 byte -> ceil(7/3) = 3; 3 + 64 + 1000 = 1067
	rt.TokenBudget = 1066
	r := e.route(rt)

	_, evs, err := r.call("x")

	le := kindOf(t, err, port.KindRouteBudgetExceeded)
	require.ErrorIs(t, err, port.ErrRouteBudgetExceeded)
	require.Equal(t, port.Scope(""), le.Scope)
	require.Empty(t, e.fk.Calls())
	require.Equal(t, []port.CallOutcome{port.OutcomeRouteBudgetExceeded}, outcomes(evs))
	require.Equal(t, resilient.StateClosed, e.pg.State())
	require.Equal(t, resilient.StateClosed, r.Guard.State())
}

func TestBudget_EstimateEqualToTheBudgetIsAllowed(t *testing.T) {
	e := newEnv(t, provider("p", 4, 1, base, maxO), script("x", okStep()))
	rt := route("a", e.prov)
	rt.Params.MaxTokens = 1000
	rt.TokenBudget = 1067
	r := e.route(rt)

	_, _, err := r.call("x")

	require.NoError(t, err)
}

func TestBudget_ExplicitMaxOutputTokensReplacesTheRouteValueInTheEstimate(t *testing.T) {
	e := newEnv(t, provider("p", 4, 1, base, maxO), script("x", okStep()))
	rt := route("a", e.prov)
	rt.Params.MaxTokens = 100
	rt.TokenBudget = 500
	r := e.route(rt)
	req := textReq("x")
	req.MaxOutputTokens = 2000 // doubled after max_tokens by the use case

	_, err := r.A.AnalyzeText(context.Background(), req)

	requireKind(t, err, port.KindRouteBudgetExceeded)
}

func TestBudget_NoBudgetMeansNoLimit(t *testing.T) {
	e := newEnv(t, provider("p", 4, 1, base, maxO), script("x", okStep()))
	rt := route("a", e.prov)
	rt.Params.MaxTokens = 1_000_000
	r := e.route(rt)

	_, _, err := r.call("x")

	require.NoError(t, err)
}

func TestEstimateTokens_Formula(t *testing.T) {
	require.Equal(t, 34+64+500, resilient.EstimateTokens(100, nil, 500))                                  // ceil(100/3) = 34
	require.Equal(t, 3+64+10+4, resilient.EstimateTokens(9, &port.ImageInput{Width: 29, Height: 56}, 10)) // ceil(29/28)*ceil(56/28) = 2*2
}

func TestImage_RouteBudgetCountsImageTilesAndWrapImageGuardsTheCall(t *testing.T) {
	e := newEnv(t, provider("p", 4, 2, base, maxO), nil)
	img := port.ImageRequest{
		TextRequest: textReq("describe"),
		Image:       port.ImageInput{MediaType: attachment.MediaType("image/png"), Bytes: []byte{1, 2, 3}, Width: 280, Height: 560},
	}
	img.SchemaName = "image_analysis.v1"
	img.Trace.Stage, img.Trace.Tier = "image_analyze", resultmeta.TierFast
	sc := fake.Script{fake.ImageKey(img): {okStep()}}
	fk, err := fake.New(fake.Config{Name: "p", Script: sc})
	require.NoError(t, err)
	e.fk = fk
	rt := route("img", e.prov)
	rt.Params.MaxTokens = 100
	// text: ceil((6+8)/3) = 5; tiles: 10*20 = 200; 5 + 200 + 64 + 100 = 369
	rt.TokenBudget = 368
	g := resilient.NewRouteGuard(rt, e.prov, e.clock)
	a := resilient.WrapImage(fk.ImageAnalyzer(rt.Model, rt.Params), g, e.pg, e.clock)

	_, err = a.AnalyzeImage(context.Background(), img)
	requireKind(t, err, port.KindRouteBudgetExceeded)
	require.Empty(t, fk.Calls())

	rt.TokenBudget = 369
	g = resilient.NewRouteGuard(rt, e.prov, e.clock)
	a = resilient.WrapImage(fk.ImageAnalyzer(rt.Model, rt.Params), g, e.pg, e.clock)
	resp, err := a.AnalyzeImage(context.Background(), img)
	require.NoError(t, err)
	require.JSONEq(t, okBody, string(resp.Body))
	require.Len(t, fk.Calls(), 1)
}

func TestImage_ErrorsAreClassifiedLikeText(t *testing.T) {
	e := newEnv(t, provider("p", 4, 1, base, maxO), nil)
	fk, err := fake.New(fake.Config{Name: "p", FailAll: "overloaded"})
	require.NoError(t, err)
	g := resilient.NewRouteGuard(route("img", e.prov), e.prov, e.clock)
	a := resilient.WrapImage(fk.ImageAnalyzer("m", route("img", e.prov).Params), g, e.pg, e.clock)
	req := port.ImageRequest{TextRequest: textReq("x"), Image: port.ImageInput{Width: 1, Height: 1}}

	_, err = a.AnalyzeImage(context.Background(), req)

	requireKind(t, err, port.KindOverloaded)
	require.Equal(t, resilient.StateOpen, e.pg.State())
	_, err = a.AnalyzeImage(context.Background(), req)
	requireOpen(t, err, port.ScopeProvider)
}

package triage_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/Gwakko/ticket-triage/internal/adapter/llm/fake"
	"github.com/Gwakko/ticket-triage/internal/domain/resultmeta"
	"github.com/Gwakko/ticket-triage/internal/usecase/port"
	"github.com/Gwakko/ticket-triage/internal/usecase/routing"
	"github.com/Gwakko/ticket-triage/internal/usecase/triage"
)

const (
	routeDown = "fake_down.fast.classify"
	routeAlt  = "fake_alt.fast.classify"
)

// fallbackSpec is the fallback routing of 03 section 6.8: fake_down (fail_all) is R0, fake_alt is R1.
func fallbackSpec(downFail string, alt fake.Script) spec {
	return spec{
		providers: []provSpec{
			{name: "fake_down", failAll: downFail},
			{name: "fake_alt", script: alt},
			{name: "fake", script: fake.Script{}},
		},
		routes: []routeSpec{
			{id: routeDown, provider: "fake_down", maxTokens: 4096, retries: 3, fallback: []string{routeAlt}},
			{id: routeAlt, provider: "fake_alt", maxTokens: 4096, retries: 3},
			{id: routeStrong, provider: "fake", model: "fake-strong", maxTokens: 4096, retries: 3},
		},
		classify: routeDown, escalate: routeStrong, escalation: true,
	}
}

// Covers: EC-129
func TestUnavailablePrimaryFallsBackToTheNextRoute(t *testing.T) {
	h := newHarness(t, fallbackSpec("overloaded", fake.Script{fastKey(): {okStep(t)}}))

	res, err := h.classify(h.input())

	require.NoError(t, err, "no job retry")
	require.NotNil(t, res.Fast)
	require.Len(t, h.clients["fake_down"].Calls(), 3, "three attempts inside the call on R0")
	require.Len(t, h.clients["fake_alt"].Calls(), 1)
	require.Empty(t, h.clients["fake"].Calls(), "the escalation route is not used")
	m := res.Fast.Meta
	require.Equal(t, "fake_alt", m.Provider)
	require.Equal(t, resultmeta.RouteID(routeAlt), m.RouteID)
	require.Equal(t, 1, m.FallbackDepth)
	require.Equal(t, resultmeta.TierFast, m.Tier, "fallback does not change the tier")

	fb := h.audit.fallbacks()
	require.Len(t, fb, 1)
	require.Equal(t, map[string]string{
		"stage": "ticket_classify", "from_route": routeDown, "to_route": routeAlt,
		"cause": "unavailable", "fallback_depth": "1",
	}, fb[0].Details)
	require.Equal(t, []port.CallOutcome{port.OutcomeOverloaded, port.OutcomeOverloaded, port.OutcomeOverloaded, port.OutcomeOK}, outcomes(res))
	require.Equal(t, []int{0, 0, 0, 1}, []int{res.Calls[0].FallbackDepth, res.Calls[1].FallbackDepth, res.Calls[2].FallbackDepth, res.Calls[3].FallbackDepth})
}

// Covers: EC-130
func TestInvalidAnswersOnPrimaryFallBackToTheNextRouteOfTheChain(t *testing.T) {
	s := spec{
		providers: []provSpec{
			{name: "fake", script: fake.Script{fastKey(): {rawStep("not json {")}}},
			{name: "fake_alt", script: fake.Script{fastKey(): {okStep(t)}}},
			{name: "fake_strong", script: fake.Script{}},
		},
		routes: []routeSpec{
			{id: routeFast, provider: "fake", maxTokens: 4096, retries: 3, fallback: []string{routeAlt}},
			{id: routeAlt, provider: "fake_alt", maxTokens: 4096, retries: 3},
			{id: routeStrong, provider: "fake_strong", model: "fake-strong", maxTokens: 4096, retries: 3},
		},
		classify: routeFast, escalate: routeStrong, escalation: true,
	}
	h := newHarness(t, s)

	res, err := h.classify(h.input())

	require.NoError(t, err)
	require.NotNil(t, res.Fast)
	require.Len(t, h.clients["fake"].Calls(), 2)
	require.Len(t, h.clients["fake_alt"].Calls(), 1)
	require.Empty(t, h.clients["fake_strong"].Calls(), "ticket_escalate was not called")
	require.Equal(t, resultmeta.RouteID(routeAlt), res.Fast.Meta.RouteID)
	require.Equal(t, 1, res.Fast.Meta.FallbackDepth)
	fb := h.audit.fallbacks()
	require.Len(t, fb, 1)
	require.Equal(t, "invalid_output", fb[0].Details["cause"])
}

// Covers: EC-131
func TestRefusalDoesNotSwitchTheRoute(t *testing.T) {
	// R0 answers with a refusal: a scripted primary instead of fail_all.
	s := fallbackSpec("", fake.Script{fastKey(): {okStep(t)}})
	s.providers[0] = provSpec{name: "fake_down", script: fake.Script{fastKey(): {{StopReason: "refusal"}}}}
	h := newHarness(t, s)

	res, err := h.classify(h.input())

	require.NoError(t, err)
	require.Nil(t, res.Fast)
	require.Equal(t, triage.FailureRefusal, res.Failure)
	require.Len(t, h.clients["fake_down"].Calls(), 1)
	require.Empty(t, h.clients["fake_alt"].Calls(), "R1 was not called")
	require.Empty(t, h.audit.fallbacks())
}

// Covers: EC-132
func TestWholeChainUnavailable(t *testing.T) {
	t.Run("all routes fail after retries: job retry counted", func(t *testing.T) {
		s := fallbackSpec("server_error", nil)
		s.providers[1] = provSpec{name: "fake_alt", failAll: "server_error"}
		h := newHarness(t, s)

		res, err := h.classify(h.input())

		var retry *triage.RetryError
		require.ErrorAs(t, err, &retry)
		require.True(t, retry.Counted)
		require.Equal(t, routing.StageTicketClassify, retry.Stage)
		require.Nil(t, res.Fast)
		require.Empty(t, res.Failure)
		require.Len(t, h.clients["fake_down"].Calls(), 3)
		require.Len(t, h.clients["fake_alt"].Calls(), 3)
		require.Len(t, res.Calls, 6, "the rows are returned together with the error")
	})

	t.Run("all routes skipped by open breakers: job retry not counted, at the earliest RetryAt", func(t *testing.T) {
		open := func(d time.Duration) routing.Breaker {
			return routing.Breaker{Failures: 1, Open: d, OpenMax: time.Hour}
		}
		s := spec{
			providers: []provSpec{
				{name: "fake_down", failAll: "server_error", breaker: open(20 * time.Second)},
				{name: "fake_alt", failAll: "server_error", breaker: open(50 * time.Second)},
			},
			routes: []routeSpec{
				{id: routeDown, provider: "fake_down", maxTokens: 4096, retries: 1, fallback: []string{routeAlt}},
				{id: routeAlt, provider: "fake_alt", maxTokens: 4096, retries: 1},
			},
			classify: routeDown,
		}
		h := newHarness(t, s)
		// The first run makes one failing call per route and opens both breakers.
		_, err := h.classify(h.input())
		var retry *triage.RetryError
		require.ErrorAs(t, err, &retry)
		require.True(t, retry.Counted)
		callsBefore := len(h.clients["fake_down"].Calls()) + len(h.clients["fake_alt"].Calls())
		require.Equal(t, 2, callsBefore)

		res, err := h.classify(h.input())

		require.ErrorAs(t, err, &retry)
		require.False(t, retry.Counted)
		require.Equal(t, t0.Add(20*time.Second), retry.RetryAt)
		require.Equal(t, callsBefore, len(h.clients["fake_down"].Calls())+len(h.clients["fake_alt"].Calls()), "no calls")
		require.Equal(t, []port.CallOutcome{port.OutcomeCircuitOpen, port.OutcomeCircuitOpen}, outcomes(res))
	})
}

// Covers: EC-133
func TestOpenProviderBreakerSkipsItsRoutesAndTheChainAnswersThroughTheNextProvider(t *testing.T) {
	const dummy = "driver request"
	drive := port.TextRequest{
		SystemPrompt: "s", SchemaName: "classification.v1", UserText: dummy,
		Trace: port.CallTrace{Stage: string(routing.StageTicketClassify), Tier: resultmeta.TierFast},
	}
	s := spec{
		providers: []provSpec{
			{name: "P", script: fake.Script{fake.TextKey(drive): {errStep("network_error")}}},
			{name: "Q", script: fake.Script{fastKey(): {okStep(t)}}},
		},
		routes: []routeSpec{
			{id: "a1", provider: "P", maxTokens: 4096, retries: 1, fallback: []string{"b"}},
			{id: "a2", provider: "P", maxTokens: 4096, retries: 1},
			{id: "b", provider: "Q", maxTokens: 4096, retries: 1},
		},
		classify: "a1",
	}
	h := newHarness(t, s)
	// Five network errors on P, through A1 and A2 interleaved, open the breaker of the provider.
	for i := range 5 {
		route := resultmeta.RouteID([]string{"a1", "a2"}[i%2])
		a, err := h.reg.Text(route)
		require.NoError(t, err)
		_, err = a.AnalyzeText(context.Background(), drive)
		var le *port.LLMError
		require.ErrorAs(t, err, &le)
		require.Equal(t, port.KindNetworkError, le.Kind)
	}
	require.Len(t, h.clients["P"].Calls(), 5)

	res, err := h.classify(h.input())

	require.NoError(t, err)
	require.NotNil(t, res.Fast)
	require.Len(t, h.clients["P"].Calls(), 5, "A1 is skipped without a call")
	require.Len(t, h.clients["Q"].Calls(), 1)
	require.Equal(t, []port.CallOutcome{port.OutcomeCircuitOpen, port.OutcomeOK}, outcomes(res))
	require.Equal(t, port.ScopeProvider, res.Calls[0].Scope)
	require.Equal(t, resultmeta.RouteID("a1"), res.Calls[0].RouteID)
	require.Equal(t, resultmeta.RouteID("b"), res.Fast.Meta.RouteID)
	require.Equal(t, 1, res.Fast.Meta.FallbackDepth)
	fb := h.audit.fallbacks()
	require.Len(t, fb, 1)
	require.Equal(t, "circuit_open", fb[0].Details["cause"])
}

// Covers: EC-136
func TestRouteBudgetSkipsTheRouteAndTicketBudgetStopsFallback(t *testing.T) {
	// The estimate is about 30 000 tokens because of max_tokens of 28 000; the budget of R0 is 20 000
	// and that of R1 is 40 000.
	build := func() *harness {
		s := spec{
			providers: []provSpec{
				{name: "fake", script: fake.Script{}},
				{name: "fake_alt", script: fake.Script{fastKey(): {okStep(t)}}},
			},
			routes: []routeSpec{
				{id: routeFast, provider: "fake", maxTokens: 28000, budget: 20000, retries: 1, fallback: []string{routeAlt}},
				{id: routeAlt, provider: "fake_alt", maxTokens: 28000, budget: 40000, retries: 1},
			},
			classify: routeFast,
		}
		return newHarness(t, s)
	}

	t.Run("route budget: R0 skipped, R1 answers", func(t *testing.T) {
		h := build()

		res, err := h.classify(h.input())

		require.NoError(t, err)
		require.NotNil(t, res.Fast)
		require.Empty(t, h.clients["fake"].Calls(), "R0 is not called")
		require.Equal(t, resultmeta.RouteID(routeAlt), res.Fast.Meta.RouteID)
		require.Equal(t, 1, res.Fast.Meta.FallbackDepth)
		require.Equal(t, []port.CallOutcome{port.OutcomeRouteBudgetExceeded, port.OutcomeOK}, outcomes(res))
		fb := h.audit.fallbacks()
		require.Len(t, fb, 1)
		require.Equal(t, "route_budget_exceeded", fb[0].Details["cause"])
	})

	t.Run("exhausted ticket budget: no fallback", func(t *testing.T) {
		h := build()
		in := h.input()
		in.Budget = triage.NewTokenBudget(100000, 80000) // 20 000 left, the estimate is about 30 000

		res, err := h.classify(in)

		require.NoError(t, err)
		require.Nil(t, res.Fast)
		require.Equal(t, triage.FailureTokenBudget, res.Failure)
		require.Empty(t, h.clients["fake"].Calls())
		require.Empty(t, h.clients["fake_alt"].Calls(), "the ticket budget does not lead to a fallback")
		require.Equal(t, []port.CallOutcome{triage.OutcomeBudgetExceeded}, outcomes(res))
		require.Empty(t, h.audit.fallbacks())
	})
}

func TestCapabilityRefusalOfTheRegistrySkipsTheRoute(t *testing.T) {
	// The route of R0 is not in the registry at all: the step moves on to R1.
	s := fallbackSpec("", fake.Script{fastKey(): {okStep(t)}})
	s.unregistered = []string{routeDown}
	h := newHarness(t, s)

	res, err := h.classify(h.input())

	require.NoError(t, err)
	require.NotNil(t, res.Fast)
	require.Equal(t, resultmeta.RouteID(routeAlt), res.Fast.Meta.RouteID)
	require.Equal(t, []port.CallOutcome{port.OutcomeCapabilityUnsupported, port.OutcomeOK}, outcomes(res))
	fb := h.audit.fallbacks()
	require.Len(t, fb, 1)
	require.Equal(t, "capability_unsupported", fb[0].Details["cause"])
}

func TestCancelledContextStopsTheStepWithoutRows(t *testing.T) {
	h := newHarness(t, defaultSpec(fake.Script{fastKey(): {{BlockUntilCancelled: true}}}))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	res, err := h.cl.Classify(ctx, h.input())

	require.True(t, errors.Is(err, triage.ErrCancelled))
	require.Empty(t, res.Calls)
}

// Every failed attempt is audited as llm.call_failed with the keys of 01 section 5.6 (03 section 6.2).
func TestFailedAttemptsAreAuditedAsCallFailed(t *testing.T) {
	h := newHarness(t, fallbackSpec("overloaded", fake.Script{fastKey(): {okStep(t)}}))

	_, err := h.classify(h.input())

	require.NoError(t, err)
	failed := h.audit.byAction("llm.call_failed")
	require.Len(t, failed, 3, "one record per attempt of the primary route")
	for i, e := range failed {
		require.Equal(t, port.ActorTypeSystem, e.ActorType)
		require.Equal(t, map[string]string{
			"step": "classify", "stage": "ticket_classify", "tier": "fast", "provider": "fake_down",
			"route_id": routeDown, "outcome": "overloaded", "http_status": "529", "attempt": string(rune('1' + i)),
		}, e.Details)
	}
}

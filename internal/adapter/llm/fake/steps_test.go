package fake_test

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Gwakko/ticket-triage/internal/adapter/llm/fake"
	"github.com/Gwakko/ticket-triage/internal/usecase/port"
	"github.com/Gwakko/ticket-triage/internal/usecase/routing"
)

func TestScript_BodyStepAnswersWithMetaAndComputedUsage(t *testing.T) {
	req := classifyReq("where is my order") // 17 runes
	c := newClient(t, fake.Config{Name: "fake_alt", Script: scriptFor(req, step(okBody))})
	a := c.TextAnalyzer("fake-strong", routing.Params{})

	resp, err := a.AnalyzeText(bg, req)

	require.NoError(t, err)
	require.JSONEq(t, okBody, string(resp.Body))
	require.Equal(t, port.StopEndTurn, resp.StopReason)
	require.Equal(t, "fake_alt", resp.Provider)
	require.Equal(t, "fake-strong", resp.ModelID)
	require.Equal(t, port.Usage{Input: 6 + 100, Output: 8}, resp.Usage) // ceil(17/3)=6, ceil(23/3)=8
	require.NotEmpty(t, resp.ProviderRequestID)
}

func TestScript_ExplicitUsageOverridesComputed(t *testing.T) {
	req := classifyReq("x")
	st := step(okBody)
	st.Usage = &fake.StepUsage{Input: 11, Output: 22, CacheRead: 33}
	c := newClient(t, fake.Config{Script: scriptFor(req, st)})

	resp, err := c.TextAnalyzer("fake-fast", routing.Params{}).AnalyzeText(bg, req)

	require.NoError(t, err)
	require.Equal(t, port.Usage{Input: 11, Output: 22, CacheRead: 33}, resp.Usage)
}

func TestScript_ConsecutiveCallsTakeStepsInOrderAndLastRepeats(t *testing.T) {
	req := classifyReq("t")
	c := newClient(t, fake.Config{Script: scriptFor(req,
		fake.Step{Raw: "not json {"}, step(`{"n":2}`), step(`{"n":3}`))})
	a := c.TextAnalyzer("fake-fast", routing.Params{})

	var got []string
	for range 5 {
		resp, err := a.AnalyzeText(bg, req)
		require.NoError(t, err)
		got = append(got, string(resp.Body))
	}

	require.Equal(t, []string{"not json {", `{"n":2}`, `{"n":3}`, `{"n":3}`, `{"n":3}`}, got)
}

func TestScript_RawAndStopReasonSteps(t *testing.T) {
	tests := []struct {
		name string
		step fake.Step
		body string
		stop port.StopReason
	}{
		{"invalid json", fake.Step{StopReason: "end_turn", Raw: "not json {"}, "not json {", port.StopEndTurn},
		{"cut off by max_tokens", fake.Step{StopReason: "max_tokens", Raw: `{"category": "deliv`}, `{"category": "deliv`, port.StopMaxTokens},
		{"refusal with empty body", fake.Step{StopReason: "refusal", Raw: ""}, "", port.StopRefusal},
		{"other", fake.Step{StopReason: "other", Raw: "x"}, "x", port.StopOther},
		{"stop reason defaults to end_turn", fake.Step{Raw: "x"}, "x", port.StopEndTurn},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := classifyReq("t")
			c := newClient(t, fake.Config{Script: scriptFor(req, tt.step)})

			resp, err := c.TextAnalyzer("fake-fast", routing.Params{}).AnalyzeText(bg, req)

			require.NoError(t, err)
			require.Equal(t, tt.body, string(resp.Body))
			require.Equal(t, tt.stop, resp.StopReason)
		})
	}
}

func TestScript_ErrorSteps(t *testing.T) {
	tests := []struct {
		kind   string
		want   port.LLMErrorKind
		status int
		scope  port.Scope
	}{
		{"timeout", port.KindTimeout, 0, port.ScopeBoth},
		{"network_error", port.KindNetworkError, 0, port.ScopeProvider},
		{"rate_limited", port.KindRateLimited, 429, ""},
		{"server_error", port.KindServerError, 500, port.ScopeBoth},
		{"overloaded", port.KindOverloaded, 529, port.ScopeBoth},
		{"auth_error", port.KindAuthError, 401, port.ScopeProvider},
		{"client_error", port.KindClientError, 400, ""},
	}
	for _, tt := range tests {
		t.Run(tt.kind, func(t *testing.T) {
			req := classifyReq("t")
			c := newClient(t, fake.Config{Script: scriptFor(req, fake.Step{Error: tt.kind, RetryAfterS: 3})})

			resp, err := c.TextAnalyzer("fake-fast", routing.Params{}).AnalyzeText(bg, req)

			le := asLLMError(t, err)
			require.Equal(t, tt.want, le.Kind)
			require.Equal(t, tt.status, le.HTTPStatus)
			require.Equal(t, tt.scope, le.Scope)
			require.EqualValues(t, 3e9, int64(le.RetryAfter))
			require.Empty(t, resp.Body)
		})
	}
}

func TestScript_ErrorThenSuccessSequence(t *testing.T) {
	req := classifyReq("t")
	c := newClient(t, fake.Config{Script: scriptFor(req,
		fake.Step{Error: "overloaded"}, fake.Step{Error: "overloaded"}, step(okBody))})
	a := c.TextAnalyzer("fake-fast", routing.Params{})

	_, err1 := a.AnalyzeText(bg, req)
	_, err2 := a.AnalyzeText(bg, req)
	resp, err3 := a.AnalyzeText(bg, req)

	require.Equal(t, port.KindOverloaded, asLLMError(t, err1).Kind)
	require.Equal(t, port.KindOverloaded, asLLMError(t, err2).Kind)
	require.NoError(t, err3)
	require.JSONEq(t, okBody, string(resp.Body))
}

func TestScript_BlockUntilCancelledReturnsCancelledWhenContextIsCancelled(t *testing.T) {
	req := classifyReq("t")
	c := newClient(t, fake.Config{Script: scriptFor(req, fake.Step{BlockUntilCancelled: true})})
	ctx, cancel := context.WithCancel(bg)
	done := make(chan error, 1)

	go func() {
		_, err := c.TextAnalyzer("fake-fast", routing.Params{}).AnalyzeText(ctx, req)
		done <- err
	}()
	waitInflight(c, 1)
	select {
	case err := <-done:
		t.Fatalf("call returned before the context ended: %v", err)
	default:
	}
	cancel()
	err := <-done

	le := asLLMError(t, err)
	require.Equal(t, port.KindCancelled, le.Kind)
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, 0, c.ProviderStats().Current, "the in-flight counter is lowered after cancel")
}

func TestScript_ExpiredDeadlineIsATimeout(t *testing.T) {
	req := classifyReq("t")
	c := newClient(t, fake.Config{Script: scriptFor(req, fake.Step{BlockUntilCancelled: true})})
	ctx, cancel := context.WithCancelCause(bg)
	defer cancel(nil)
	// A context that ends with DeadlineExceeded without waiting: derive from an expired parent.
	dctx, dcancel := context.WithTimeout(ctx, 0)
	defer dcancel()
	done := make(chan error, 1)

	go func() {
		_, err := c.TextAnalyzer("fake-fast", routing.Params{}).AnalyzeText(dctx, req)
		done <- err
	}()

	le := asLLMError(t, <-done)
	require.Equal(t, port.KindTimeout, le.Kind)
	require.ErrorIs(t, le, context.DeadlineExceeded)
}

func TestScript_AlreadyCancelledContextFailsBeforeAnyStep(t *testing.T) {
	req := classifyReq("t")
	c := newClient(t, fake.Config{Script: scriptFor(req, step(okBody))})
	ctx, cancel := context.WithCancel(bg)
	cancel()

	_, err := c.TextAnalyzer("fake-fast", routing.Params{}).AnalyzeText(ctx, req)

	require.Equal(t, port.KindCancelled, asLLMError(t, err).Kind)
	// The step was not consumed: the next call with a live context still gets the first step.
	resp, err := c.TextAnalyzer("fake-fast", routing.Params{}).AnalyzeText(bg, req)
	require.NoError(t, err)
	require.JSONEq(t, okBody, string(resp.Body))
}

func TestScript_WaitStepHoldsTheCallUntilReleased(t *testing.T) {
	req := classifyReq("t")
	gate := make(chan struct{})
	st := step(okBody)
	st.Wait = gate
	c := newClient(t, fake.Config{Script: scriptFor(req, st)})
	done := make(chan port.ModelResponse, 1)

	go func() {
		resp, _ := c.TextAnalyzer("fake-fast", routing.Params{}).AnalyzeText(bg, req)
		done <- resp
	}()
	waitInflight(c, 1)
	select {
	case <-done:
		t.Fatal("call returned before the gate was closed")
	default:
	}
	close(gate)

	resp := <-done
	require.JSONEq(t, okBody, string(resp.Body))
}

func TestScript_WaitStepEndsWithTheContext(t *testing.T) {
	req := classifyReq("t")
	st := step(okBody)
	st.Wait = make(chan struct{})
	c := newClient(t, fake.Config{Script: scriptFor(req, st)})
	ctx, cancel := context.WithCancel(bg)
	done := make(chan error, 1)

	go func() {
		_, err := c.TextAnalyzer("fake-fast", routing.Params{}).AnalyzeText(ctx, req)
		done <- err
	}()
	waitInflight(c, 1)
	cancel()

	require.Equal(t, port.KindCancelled, asLLMError(t, <-done).Kind)
}

func TestScript_StepBoundToInstanceIsServedOnlyByThatInstance(t *testing.T) {
	req := classifyReq("t")
	sc := scriptFor(req,
		fake.Step{Provider: "fake", StopReason: "end_turn", Raw: "bad {"},
		fake.Step{Provider: "fake", StopReason: "end_turn", Raw: "bad {"},
		fake.Step{Provider: "fake_alt", StopReason: "end_turn", Body: []byte(okBody)},
	)
	primary := newClient(t, fake.Config{Name: "fake", Script: sc})
	alt := newClient(t, fake.Config{Name: "fake_alt", Script: sc})

	var bodies []string
	for range 2 {
		r, err := primary.TextAnalyzer("fake-fast", routing.Params{}).AnalyzeText(bg, req)
		require.NoError(t, err)
		bodies = append(bodies, string(r.Body))
	}
	r, err := alt.TextAnalyzer("fake-fast", routing.Params{}).AnalyzeText(bg, req)
	require.NoError(t, err)

	require.Equal(t, []string{"bad {", "bad {"}, bodies)
	require.JSONEq(t, okBody, string(r.Body))
	require.Equal(t, "fake_alt", r.Provider)
}

func TestScript_StepBoundToAnotherInstanceMeansNoResponse(t *testing.T) {
	req := classifyReq("t")
	sc := scriptFor(req, fake.Step{Provider: "fake_alt", Raw: "x"})
	c := newClient(t, fake.Config{Name: "fake", Script: sc})

	_, err := c.TextAnalyzer("fake-fast", routing.Params{}).AnalyzeText(bg, req)

	var nr *fake.NoResponseError
	require.ErrorAs(t, err, &nr)
}

func TestScript_MissingKeyIsClientErrorNamingTheKey(t *testing.T) {
	c := newClient(t, fake.Config{Script: fake.Script{}})
	req := classifyReq("unscripted")

	_, err := c.TextAnalyzer("fake-fast", routing.Params{}).AnalyzeText(bg, req)

	le := asLLMError(t, err)
	require.Equal(t, port.KindClientError, le.Kind)
	var nr *fake.NoResponseError
	require.ErrorAs(t, err, &nr)
	require.Equal(t, "fake: no response for key "+fake.TextKey(req), nr.Error())
	require.Len(t, nr.Key, 64)
}

func TestScript_ImageAndAdultCheckStepsAreKeyedByImageBytes(t *testing.T) {
	img, other := []byte("sanitized-1"), []byte("sanitized-2")
	ireq, areq := imageReq(img), adultReq(img)
	c := newClient(t, fake.Config{Script: fake.Script{
		fake.ImageKey(ireq): {step(`{"kind":"image"}`)},
		fake.ImageKey(areq): {step(`{"kind":"adult"}`)},
	}})
	ia := c.ImageAnalyzer("fake-fast", routing.Params{})

	r1, err1 := ia.AnalyzeImage(bg, ireq)
	r2, err2 := ia.AnalyzeImage(bg, areq)
	_, err3 := ia.AnalyzeImage(bg, imageReq(other))

	require.NoError(t, err1)
	require.NoError(t, err2)
	require.JSONEq(t, `{"kind":"image"}`, string(r1.Body))
	require.JSONEq(t, `{"kind":"adult"}`, string(r2.Body))
	var nr *fake.NoResponseError
	require.ErrorAs(t, err3, &nr)
}

func TestNew_RejectsInvalidSteps(t *testing.T) {
	tests := map[string]fake.Step{
		"unknown stop reason":      {StopReason: "stop"},
		"body and raw":             {Body: []byte(`{}`), Raw: "x"},
		"body not json":            {Body: []byte(`{`)},
		"unknown error kind":       {Error: "teapot"},
		"error with body":          {Error: "timeout", Raw: "x"},
		"block with raw":           {BlockUntilCancelled: true, Raw: "x"},
		"error and block":          {Error: "timeout", BlockUntilCancelled: true},
		"negative retry after":     {Error: "timeout", RetryAfterS: -1},
		"negative usage":           {Raw: "x", Usage: &fake.StepUsage{Input: -1}},
		"error with wait":          {Error: "timeout", Wait: make(chan struct{})},
		"error with stop reason":   {Error: "timeout", StopReason: "end_turn"},
		"block with stop reason":   {BlockUntilCancelled: true, StopReason: "refusal"},
		"unknown kind via mapping": {Error: "rate_limit"},
	}
	for name, st := range tests {
		t.Run(name, func(t *testing.T) {
			_, err := fake.New(fake.Config{Script: fake.Script{"k": {st}}})
			require.Error(t, err)
		})
	}
	t.Run("empty key and empty step list", func(t *testing.T) {
		_, err := fake.New(fake.Config{Script: fake.Script{"": {{Raw: "x"}}}})
		require.Error(t, err)
		_, err = fake.New(fake.Config{Script: fake.Script{"k": {}}})
		require.Error(t, err)
	})
}

func TestStep_JSONFormOfTheSpecDecodes(t *testing.T) {
	var st []fake.Step
	doc := `[{"stop_reason":"end_turn","body":{"a":1}},{"stop_reason":"refusal","raw":""},
	{"error":"rate_limited","retry_after_s":3},{"block_until_cancelled":true}]`

	require.NoError(t, json.Unmarshal([]byte(doc), &st))

	require.Len(t, st, 4)
	require.JSONEq(t, `{"a":1}`, string(st[0].Body))
	require.Equal(t, "rate_limited", st[2].Error)
	require.Equal(t, 3, st[2].RetryAfterS)
	require.True(t, st[3].BlockUntilCancelled)
}

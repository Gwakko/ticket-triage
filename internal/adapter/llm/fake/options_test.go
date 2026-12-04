package fake_test

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Gwakko/ticket-triage/internal/adapter/llm/fake"
	"github.com/Gwakko/ticket-triage/internal/config"
	"github.com/Gwakko/ticket-triage/internal/usecase/port"
	"github.com/Gwakko/ticket-triage/internal/usecase/routing"
)

func TestFailAll_EveryKindAnswersWithThatErrorForAnyKey(t *testing.T) {
	tests := []struct {
		kind   string
		want   port.LLMErrorKind
		status int
	}{
		{"overloaded", port.KindOverloaded, 529},
		{"server_error", port.KindServerError, 500},
		{"timeout", port.KindTimeout, 0},
		{"client_error", port.KindClientError, 400},
	}
	for _, tt := range tests {
		t.Run(tt.kind, func(t *testing.T) {
			// A script that has an answer for the key: fail_all still wins.
			req := classifyReq("scripted")
			c := newClient(t, fake.Config{Name: "fake_down", FailAll: tt.kind, Script: scriptFor(req, step(okBody))})

			_, errText := c.TextAnalyzer("fake-fast", routing.Params{}).AnalyzeText(bg, req)
			_, errOther := c.TextAnalyzer("fake-fast", routing.Params{}).AnalyzeText(bg, classifyReq("never scripted"))
			_, errImage := c.ImageAnalyzer("fake-fast", routing.Params{}).AnalyzeImage(bg, imageReq([]byte("x")))

			for _, err := range []error{errText, errOther, errImage} {
				le := asLLMError(t, err)
				require.Equal(t, tt.want, le.Kind)
				require.Equal(t, tt.status, le.HTTPStatus)
			}
		})
	}
}

func TestFailAll_RulesModeAlsoFails(t *testing.T) {
	c := newClient(t, fake.Config{FailAll: "overloaded"})

	_, err := c.TextAnalyzer("fake-fast", routing.Params{}).AnalyzeText(bg, classifyReq("t"))

	require.Equal(t, port.KindOverloaded, asLLMError(t, err).Kind)
}

func TestFailAll_UnsupportedValueIsRejected(t *testing.T) {
	for _, v := range []string{"rate_limited", "auth_error", "network_error", "nope"} {
		_, err := fake.New(fake.Config{FailAll: v})
		require.Error(t, err, v)
	}
}

func TestDenyVision_ImageCallsReturnCapabilityUnsupportedTextStillWorks(t *testing.T) {
	req := classifyReq("t")
	c := newClient(t, fake.Config{Script: scriptFor(req, step(okBody)), DenyVision: true})

	_, errImg := c.ImageAnalyzer("fake-fast", routing.Params{}).AnalyzeImage(bg, imageReq([]byte("x")))
	resp, errText := c.TextAnalyzer("fake-fast", routing.Params{}).AnalyzeText(bg, req)

	require.ErrorIs(t, errImg, port.ErrCapabilityUnsupported)
	require.Equal(t, port.KindCapabilityUnsupported, asLLMError(t, errImg).Kind)
	require.NoError(t, errText)
	require.JSONEq(t, okBody, string(resp.Body))
}

func TestDenyVision_WinsOverFailAllForImageCalls(t *testing.T) {
	c := newClient(t, fake.Config{DenyVision: true, FailAll: "overloaded"})

	_, err := c.ImageAnalyzer("fake-fast", routing.Params{}).AnalyzeImage(bg, imageReq([]byte("x")))

	require.ErrorIs(t, err, port.ErrCapabilityUnsupported)
}

func TestConfigFromExtra(t *testing.T) {
	t.Run("fail_all and deny_vision", func(t *testing.T) {
		cfg, err := fake.ConfigFromExtra("fake_down", map[string]string{"fail_all": "overloaded", "deny_vision": "true"}, "")
		require.NoError(t, err)
		require.Equal(t, fake.Config{Name: "fake_down", FailAll: "overloaded", DenyVision: true}, cfg)
	})
	t.Run("fixtures dir from extra overrides the default", func(t *testing.T) {
		cfg, err := fake.ConfigFromExtra("fake", map[string]string{"fixtures_dir": "/a"}, "/default")
		require.NoError(t, err)
		require.Equal(t, "/a", cfg.FixturesDir)
		cfg, err = fake.ConfigFromExtra("fake", nil, "/default")
		require.NoError(t, err)
		require.Equal(t, "/default", cfg.FixturesDir)
	})
	t.Run("unknown key and bad bool", func(t *testing.T) {
		_, err := fake.ConfigFromExtra("fake", map[string]string{"nope": "1"}, "")
		require.Error(t, err)
		_, err = fake.ConfigFromExtra("fake", map[string]string{"deny_vision": "maybe"}, "")
		require.Error(t, err)
	})
	t.Run("no fixtures dir means rules mode", func(t *testing.T) {
		cfg, err := fake.ConfigFromExtra("fake", nil, "")
		require.NoError(t, err)
		c := newClient(t, cfg)
		require.Equal(t, fake.ModeRules, c.Mode())
	})
}

func TestSpec_MatchesTheShippedFakeRoutingFiles(t *testing.T) {
	catalog := routing.StaticCatalog{fake.Kind: fake.Spec()}

	for _, f := range []string{"routing.fake.json", "routing.fake-fallback.json"} {
		cfg, err := config.LoadRouting("../../../../config/"+f, catalog)
		require.NoError(t, err, f)
		for name, p := range cfg.Providers {
			_, err := fake.ConfigFromExtra(name, p.Extra, "")
			require.NoError(t, err, "%s provider %s", f, name)
		}
	}
	require.False(t, fake.Spec().RequiresAPIKey)
	require.True(t, fake.Spec().AcceptsExtra("deny_vision"))
}

func TestInstances_HaveIndependentStateAndFallbackGetsTheSameAnswer(t *testing.T) {
	req := classifyReq("one example")
	sc := scriptFor(req, step(okBody))
	down := newClient(t, fake.Config{Name: "fake_down", FailAll: "overloaded", Script: sc})
	alt := newClient(t, fake.Config{Name: "fake_alt", Script: sc})
	primary := newClient(t, fake.Config{Name: "fake", Script: sc})

	var errs []error
	for range 3 {
		_, err := down.TextAnalyzer("fake-fast", routing.Params{}).AnalyzeText(bg, req)
		errs = append(errs, err)
	}
	resp, err := alt.TextAnalyzer("fake-fast", routing.Params{}).AnalyzeText(bg, req)

	for _, e := range errs {
		require.Equal(t, port.KindOverloaded, asLLMError(t, e).Kind)
	}
	require.NoError(t, err)
	require.Equal(t, "fake_alt", resp.Provider)
	require.JSONEq(t, okBody, string(resp.Body))
	require.Len(t, down.Calls(), 3)
	require.Len(t, alt.Calls(), 1)
	require.Empty(t, primary.Calls())
	require.Equal(t, 3, down.ProviderStats().Total)
	require.Equal(t, 0, primary.ProviderStats().Total)
}

func TestInstances_StepCursorsAreIndependent(t *testing.T) {
	req := classifyReq("t")
	sc := scriptFor(req, fake.Step{Raw: "first"}, fake.Step{Raw: "second"})
	a := newClient(t, fake.Config{Name: "a", Script: sc})
	b := newClient(t, fake.Config{Name: "b", Script: sc})

	_, _ = a.TextAnalyzer("m", routing.Params{}).AnalyzeText(bg, req)
	rb, _ := b.TextAnalyzer("m", routing.Params{}).AnalyzeText(bg, req)

	require.Equal(t, "first", string(rb.Body))
}

func TestCounters_TrackSimultaneousCallsPerProviderAndPerRoute(t *testing.T) {
	req := classifyReq("t")
	gate := make(chan struct{})
	held := step(okBody)
	held.Wait = gate
	c := newClient(t, fake.Config{Script: scriptFor(req, held)})
	routeA := c.TextAnalyzer("fake-fast", routing.Params{}, fake.WithRoute("A"))
	routeB := c.TextAnalyzer("fake-fast", routing.Params{}, fake.WithRoute("B"))
	var wg sync.WaitGroup

	for _, a := range []port.TextAnalyzer{routeA, routeA, routeB} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := a.AnalyzeText(bg, req)
			require.NoError(t, err)
		}()
	}
	waitInflight(c, 3)
	require.Equal(t, fake.Stats{Current: 3, Max: 3, Total: 3}, c.ProviderStats())
	require.Equal(t, fake.Stats{Current: 2, Max: 2, Total: 2}, c.RouteStats("A"))
	require.Equal(t, fake.Stats{Current: 1, Max: 1, Total: 1}, c.RouteStats("B"))
	close(gate)
	wg.Wait()

	require.Equal(t, fake.Stats{Current: 0, Max: 3, Total: 3}, c.ProviderStats())
	require.Equal(t, fake.Stats{Current: 0, Max: 2, Total: 2}, c.RouteStats("A"))
	require.Equal(t, fake.Stats{}, c.RouteStats("unknown"))
}

func TestCounters_SequentialCallsKeepMaxAtOne(t *testing.T) {
	c := newClient(t, fake.Config{})
	a := c.TextAnalyzer("fake-fast", routing.Params{}, fake.WithRoute("A"))

	for range 4 {
		_, err := a.AnalyzeText(bg, classifyReq("t"))
		require.NoError(t, err)
	}

	require.Equal(t, fake.Stats{Current: 0, Max: 1, Total: 4}, c.RouteStats("A"))
}

func TestCounters_ACancelledWaitingCallReleasesItsSlot(t *testing.T) {
	req := classifyReq("t")
	c := newClient(t, fake.Config{Script: scriptFor(req, fake.Step{BlockUntilCancelled: true})})
	ctx, cancel := context.WithCancel(bg)
	done := make(chan error, 1)

	go func() {
		_, err := c.TextAnalyzer("fake-fast", routing.Params{}, fake.WithRoute("A")).AnalyzeText(ctx, req)
		done <- err
	}()
	waitInflight(c, 1)
	cancel()
	err := <-done

	require.True(t, errors.Is(err, context.Canceled))
	require.Equal(t, 0, c.RouteStats("A").Current)
	require.Equal(t, 0, c.ProviderStats().Current)
}

func TestRecording_KeepsEveryReceivedRequestInOrder(t *testing.T) {
	c := newClient(t, fake.Config{})
	ta := c.TextAnalyzer("fake-fast", routing.Params{MaxTokens: 4096}, fake.WithRoute("fake.fast.classify"))
	ia := c.ImageAnalyzer("fake-strong", routing.Params{MaxTokens: 2048}, fake.WithRoute("fake.strong.image"))
	treq := classifyReq("first")
	treq.MaxOutputTokens = 8192
	ireq := imageReq([]byte("png"))

	_, err1 := ta.AnalyzeText(bg, treq)
	_, err2 := ta.AnalyzeText(bg, classifyReq("second"))
	_, err3 := ia.AnalyzeImage(bg, ireq)
	require.NoError(t, err1)
	require.NoError(t, err2)
	require.NoError(t, err3)

	calls := c.Calls()
	require.Len(t, calls, 3)
	require.Equal(t, "first", calls[0].Request.UserText)
	require.Equal(t, treq.SystemPrompt, calls[0].Request.SystemPrompt)
	require.Equal(t, treq.Schema, calls[0].Request.Schema)
	require.Equal(t, treq.Trace, calls[0].Request.Trace)
	require.Equal(t, "fake.fast.classify", calls[0].Route)
	require.Equal(t, "fake-fast", calls[0].Model)
	require.False(t, calls[0].Image)
	require.Equal(t, 8192, calls[0].MaxTokens, "an explicit request limit wins")
	require.Equal(t, 4096, calls[1].MaxTokens, "0 means the route max_tokens")
	require.True(t, calls[2].Image)
	require.Equal(t, ireq.Image, *calls[2].ImageInput)
	require.Equal(t, fake.ImageKey(ireq), calls[2].Key)
	require.Equal(t, 2048, calls[2].MaxTokens)

	c.ResetCalls()
	require.Empty(t, c.Calls())
}

func TestRecording_FailedAndRejectedCallsAreRecordedToo(t *testing.T) {
	c := newClient(t, fake.Config{FailAll: "timeout", DenyVision: true})

	_, _ = c.TextAnalyzer("m", routing.Params{}).AnalyzeText(bg, classifyReq("t"))
	_, _ = c.ImageAnalyzer("m", routing.Params{}).AnalyzeImage(bg, imageReq([]byte("x")))

	require.Len(t, c.Calls(), 2)
}

func TestClient_IsSafeForParallelUse(t *testing.T) {
	c := newClient(t, fake.Config{})
	a := c.TextAnalyzer("fake-fast", routing.Params{}, fake.WithRoute("A"))
	var wg sync.WaitGroup

	for range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := a.AnalyzeText(bg, classifyReq("parallel"))
			require.NoError(t, err)
			_ = c.Calls()
			_ = c.ProviderStats()
		}()
	}
	wg.Wait()

	require.Equal(t, 16, c.ProviderStats().Total)
	require.Len(t, c.Calls(), 16)
}

func TestNew_RejectsUnknownMode(t *testing.T) {
	_, err := fake.New(fake.Config{Mode: "magic"})
	require.Error(t, err)
}

package anthropic_test

import (
	"context"
	"encoding/base64"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Gwakko/ticket-triage/internal/adapter/llm/anthropic"
	"github.com/Gwakko/ticket-triage/internal/domain/attachment"
	"github.com/Gwakko/ticket-triage/internal/usecase/port"
)

func okHandler(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, 200, messageJSON(testModel, "end_turn", `{"label":"x"}`, plainUsage))
}

func TestAnalyzeText_RequestHasExactlyTheAllowedFields(t *testing.T) {
	api := newFakeAPI(t, okHandler)

	_, err := api.client(t).TextAnalyzer(testModel, routeParams()).AnalyzeText(context.Background(), textRequest())

	require.NoError(t, err)
	calls := api.calls()
	require.Len(t, calls, 1)
	require.Equal(t, http.MethodPost, calls[0].Method)
	require.Equal(t, "/v1/messages", calls[0].Path)
	body := decode(t, calls[0].Body)

	// 00 section 3.2: nothing but these top-level fields; in particular no thinking, temperature,
	// top_p, top_k, tool_choice, tools, fallbacks and no assistant prefill.
	keys := make([]string, 0, len(body))
	for k := range body {
		keys = append(keys, k)
	}
	require.ElementsMatch(t, []string{"model", "max_tokens", "system", "messages", "output_config"}, keys)
	for _, banned := range []string{"thinking", "temperature", "top_p", "top_k", "tool_choice", "tools", "fallbacks", "output_format", "prefill"} {
		require.NotContains(t, string(calls[0].Body), `"`+banned+`"`, banned)
	}

	require.Equal(t, testModel, body["model"])
	require.EqualValues(t, 4096, body["max_tokens"])

	oc := body["output_config"].(map[string]any)
	require.ElementsMatch(t, []string{"effort", "format"}, mapKeys(oc))
	require.Equal(t, "low", oc["effort"])
	format := oc["format"].(map[string]any)
	require.Equal(t, "json_schema", format["type"])
	require.Equal(t, decode(t, []byte(testSchema)), format["schema"])

	// The system prompt is one block with cache_control.
	system := body["system"].([]any)
	require.Len(t, system, 1)
	sys := system[0].(map[string]any)
	require.Equal(t, "text", sys["type"])
	require.Equal(t, "SYSTEM PROMPT", sys["text"])
	require.Equal(t, map[string]any{"type": "ephemeral"}, sys["cache_control"])

	// One user message: the text block only; the last message is the user's (no prefill).
	msgs := body["messages"].([]any)
	require.Len(t, msgs, 1)
	msg := msgs[0].(map[string]any)
	require.Equal(t, "user", msg["role"])
	content := msg["content"].([]any)
	require.Len(t, content, 1)
	require.Equal(t, map[string]any{"type": "text", "text": "USER TEXT"}, content[0])
}

func TestAnalyzeText_HeadersCarryTheKeyAndTheSDKVersion(t *testing.T) {
	api := newFakeAPI(t, okHandler)

	_, err := api.client(t).TextAnalyzer(testModel, routeParams()).AnalyzeText(context.Background(), textRequest())

	require.NoError(t, err)
	h := api.calls()[0].Header
	// The key travels in the headers the SDK sets and nowhere else (not in the body).
	joined := strings.Join(append(h.Values("X-Api-Key"), h.Values("Authorization")...), " ")
	require.Contains(t, joined, testKey)
	require.NotContains(t, string(api.calls()[0].Body), testKey)
	require.Equal(t, "application/json", h.Get("Content-Type"))
	// Recorded in the report: the SDK v2.17.0 sends this API version.
	require.Equal(t, "2026-10-21", h.Get("anthropic-version"))
}

func TestAnalyzeText_NoEffortOmitsItAndMaxOutputTokensOverridesTheRoute(t *testing.T) {
	api := newFakeAPI(t, okHandler)
	a := api.client(t).TextAnalyzer(testModel2, routeParamsNoEffort())
	req := textRequest()
	req.MaxOutputTokens = 8192

	_, err := a.AnalyzeText(context.Background(), req)

	require.NoError(t, err)
	body := decode(t, api.calls()[0].Body)
	require.Equal(t, testModel2, body["model"])
	require.EqualValues(t, 8192, body["max_tokens"])
	require.NotContains(t, body["output_config"], "effort")
}

func TestAnalyzeText_ModelAndEffortComeOnlyFromTheRoute(t *testing.T) {
	api := newFakeAPI(t, okHandler)
	c := api.client(t)
	p := routeParams()
	p.Effort = effort("xhigh")

	_, err := c.TextAnalyzer("any-id-the-route-carries", p).AnalyzeText(context.Background(), textRequest())

	require.NoError(t, err)
	body := decode(t, api.calls()[0].Body)
	require.Equal(t, "any-id-the-route-carries", body["model"])
	require.Equal(t, "xhigh", body["output_config"].(map[string]any)["effort"])
}

func TestAnalyzeImage_ImageBlockPrecedesTheText(t *testing.T) {
	api := newFakeAPI(t, okHandler)
	raw := []byte{0xff, 0xd8, 0xff, 0xe0, 1, 2, 3}
	req := port.ImageRequest{
		TextRequest: textRequest(),
		Image:       port.ImageInput{MediaType: attachment.MediaJPEG, Bytes: raw, Width: 10, Height: 10},
	}

	_, err := api.client(t).ImageAnalyzer(testModel, routeParams()).AnalyzeImage(context.Background(), req)

	require.NoError(t, err)
	body := decode(t, api.calls()[0].Body)
	content := body["messages"].([]any)[0].(map[string]any)["content"].([]any)
	require.Len(t, content, 2)
	img := content[0].(map[string]any)
	require.Equal(t, "image", img["type"])
	require.Equal(t, map[string]any{
		"type": "base64", "media_type": "image/jpeg", "data": base64.StdEncoding.EncodeToString(raw),
	}, img["source"])
	require.Equal(t, map[string]any{"type": "text", "text": "USER TEXT"}, content[1])
	// The same field set as a text call.
	require.ElementsMatch(t, []string{"model", "max_tokens", "system", "messages", "output_config"}, mapKeys(body))
}

func TestAnalyzeImage_EveryAllowedMediaTypeIsSent(t *testing.T) {
	for _, mt := range []attachment.MediaType{attachment.MediaJPEG, attachment.MediaPNG, attachment.MediaGIF, attachment.MediaWebP} {
		t.Run(string(mt), func(t *testing.T) {
			api := newFakeAPI(t, okHandler)
			req := port.ImageRequest{TextRequest: textRequest(), Image: port.ImageInput{MediaType: mt, Bytes: []byte{1}}}

			_, err := api.client(t).ImageAnalyzer(testModel, routeParams()).AnalyzeImage(context.Background(), req)

			require.NoError(t, err)
			content := decode(t, api.calls()[0].Body)["messages"].([]any)[0].(map[string]any)["content"].([]any)
			require.Equal(t, string(mt), content[0].(map[string]any)["source"].(map[string]any)["media_type"])
		})
	}
}

func TestAnalyze_BadInputIsRejectedWithoutACall(t *testing.T) {
	api := newFakeAPI(t, okHandler)
	c := api.client(t)
	img := port.ImageInput{MediaType: attachment.MediaJPEG, Bytes: []byte{1}}
	noSchema := textRequest()
	noSchema.Schema = []byte(`not json`)
	cases := map[string]func() error{
		"bad media type": func() error {
			_, err := c.ImageAnalyzer(testModel, routeParams()).AnalyzeImage(context.Background(),
				port.ImageRequest{TextRequest: textRequest(), Image: port.ImageInput{MediaType: "image/bmp", Bytes: []byte{1}}})
			return err
		},
		"no image bytes": func() error {
			_, err := c.ImageAnalyzer(testModel, routeParams()).AnalyzeImage(context.Background(),
				port.ImageRequest{TextRequest: textRequest(), Image: port.ImageInput{MediaType: attachment.MediaJPEG}})
			return err
		},
		"schema is not json": func() error {
			_, err := c.ImageAnalyzer(testModel, routeParams()).AnalyzeImage(context.Background(),
				port.ImageRequest{TextRequest: noSchema, Image: img})
			return err
		},
		"no max_tokens anywhere": func() error {
			_, err := c.TextAnalyzer(testModel, routeParamsNoMax()).AnalyzeText(context.Background(), textRequest())
			return err
		},
	}
	for name, run := range cases {
		t.Run(name, func(t *testing.T) {
			var le *port.LLMError
			require.ErrorAs(t, run(), &le)
			require.Equal(t, port.KindClientError, le.Kind)
			require.Empty(t, le.Scope)
		})
	}
	require.Empty(t, api.calls())
}

// The key is taken from Config only; the SDK's environment autoload is off.
func TestNew_IgnoresTheEnvironment(t *testing.T) {
	api := newFakeAPI(t, okHandler)
	t.Setenv("ANTHROPIC_API_KEY", "key-from-the-environment")
	t.Setenv("ANTHROPIC_BASE_URL", "http://127.0.0.1:1")
	t.Setenv("ANTHROPIC_AUTH_TOKEN", "token-from-the-environment")

	_, err := api.client(t).TextAnalyzer(testModel, routeParams()).AnalyzeText(context.Background(), textRequest())

	require.NoError(t, err)
	h := api.calls()[0].Header
	joined := strings.Join(append(h.Values("X-Api-Key"), h.Values("Authorization")...), " ")
	require.Contains(t, joined, testKey)
	require.NotContains(t, joined, "from-the-environment")
}

func TestNew_EmptyKeyIsAnError(t *testing.T) {
	_, err := anthropic.New(anthropic.Config{})
	require.Error(t, err)
}

// 07 M3.6 criterion: the package holds no model id constants (ids come from the route).
func TestPackageHasNoModelIDs(t *testing.T) {
	files, err := filepath.Glob("*.go")
	require.NoError(t, err)
	re := regexp.MustCompile(`(?i)claude-(haiku|opus|sonnet|fable|mythos|\d)`)
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		src, err := os.ReadFile(f)
		require.NoError(t, err)
		require.False(t, re.Match(src), "%s mentions a model id", f)
	}
}

func mapKeys(m map[string]any) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

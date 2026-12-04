package anthropic_test

import (
	"context"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Gwakko/ticket-triage/internal/usecase/port"
)

func TestAnalyzeText_ResponseMapping(t *testing.T) {
	api := newFakeAPI(t, func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, 200,
			messageJSON("model-id-from-the-response", "end_turn", `{"label":"billing"}`,
				`{"input_tokens":120,"output_tokens":33,"cache_creation_input_tokens":7,"cache_read_input_tokens":2048}`),
			"request-id", "req_011CSHoEeqs5C35K2UUqR7Fy")
	})

	resp, err := api.client(t).TextAnalyzer(testModel, routeParams()).AnalyzeText(context.Background(), textRequest())

	require.NoError(t, err)
	require.JSONEq(t, `{"label":"billing"}`, string(resp.Body))
	require.Equal(t, port.StopEndTurn, resp.StopReason)
	require.Equal(t, "anthropic", resp.Provider)
	// The actual model comes from the response, not from the request.
	require.Equal(t, "model-id-from-the-response", resp.ModelID)
	require.Equal(t, port.Usage{Input: 120, Output: 33, CacheRead: 2048}, resp.Usage)
	require.Equal(t, "req_011CSHoEeqs5C35K2UUqR7Fy", resp.ProviderRequestID)
}

func TestAnalyzeText_StopReasons(t *testing.T) {
	cases := map[string]port.StopReason{
		"end_turn":                        port.StopEndTurn,
		"max_tokens":                      port.StopMaxTokens,
		"refusal":                         port.StopRefusal,
		"stop_sequence":                   port.StopOther,
		"tool_use":                        port.StopOther,
		"pause_turn":                      port.StopOther,
		"model_context_window_exceeded":   port.StopOther,
		"a_reason_added_by_the_api_later": port.StopOther,
	}
	for reason, want := range cases {
		t.Run(reason, func(t *testing.T) {
			api := newFakeAPI(t, func(w http.ResponseWriter, _ *http.Request) {
				writeJSON(w, 200, messageJSON(testModel, reason, "{", plainUsage))
			})

			resp, err := api.client(t).TextAnalyzer(testModel, routeParams()).AnalyzeText(context.Background(), textRequest())

			require.NoError(t, err)
			require.Equal(t, want, resp.StopReason)
		})
	}
}

// A refusal answer is not an error: the use case turns it into llm_refusal (03 section 6.1).
func TestAnalyzeText_RefusalWithEmptyContentIsNotAnError(t *testing.T) {
	api := newFakeAPI(t, func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, 200, `{"id":"msg_01","type":"message","role":"assistant","model":"m","content":[],"stop_reason":"refusal","stop_sequence":null,"usage":`+plainUsage+`}`)
	})

	resp, err := api.client(t).TextAnalyzer(testModel, routeParams()).AnalyzeText(context.Background(), textRequest())

	require.NoError(t, err)
	require.Equal(t, port.StopRefusal, resp.StopReason)
	require.Empty(t, resp.Body)
}

// Only text blocks form the body; a thinking block (adaptive thinking is the default) is dropped
// and several text blocks are joined in order.
func TestAnalyzeText_BodyIsTheTextBlocksOnly(t *testing.T) {
	api := newFakeAPI(t, func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, 200, `{"id":"msg_01","type":"message","role":"assistant","model":"m","content":[`+
			`{"type":"thinking","thinking":"hidden reasoning","signature":"sig"},`+
			`{"type":"text","text":"{\"a\":"},{"type":"text","text":"1}"}],`+
			`"stop_reason":"end_turn","stop_sequence":null,"usage":`+plainUsage+`}`)
	})

	resp, err := api.client(t).TextAnalyzer(testModel, routeParams()).AnalyzeText(context.Background(), textRequest())

	require.NoError(t, err)
	require.Equal(t, `{"a":1}`, string(resp.Body))
}

func TestAnalyzeText_NoRequestIDHeaderLeavesItEmpty(t *testing.T) {
	api := newFakeAPI(t, okHandler)

	resp, err := api.client(t).TextAnalyzer(testModel, routeParams()).AnalyzeText(context.Background(), textRequest())

	require.NoError(t, err)
	require.Empty(t, resp.ProviderRequestID)
}

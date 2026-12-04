package anthropic_test

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Gwakko/ticket-triage/internal/adapter/llm/anthropic"
	"github.com/Gwakko/ticket-triage/internal/usecase/port"
	"github.com/Gwakko/ticket-triage/internal/usecase/routing"
)

// testKey is a placeholder; the httptest server never validates it.
const testKey = "test-key-not-a-secret"

// Model ids exist only in tests, as route data would carry them.
const (
	testModel  = "test-model-a"
	testModel2 = "test-model-b"
)

const testSchema = `{"type":"object","properties":{"label":{"type":"string"}},"required":["label"],"additionalProperties":false}`

// recorded is one request seen by the fake API.
type recorded struct {
	Method string
	Path   string
	Header http.Header
	Body   []byte
}

// fakeAPI is an httptest server standing in for the Anthropic API.
type fakeAPI struct {
	*httptest.Server
	mu       sync.Mutex
	requests []recorded
	// handle answers; it is set by the test before the first call.
	handle func(w http.ResponseWriter, r *http.Request)
}

func newFakeAPI(t *testing.T, handle func(w http.ResponseWriter, r *http.Request)) *fakeAPI {
	t.Helper()
	f := &fakeAPI{handle: handle}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		f.requests = append(f.requests, recorded{Method: r.Method, Path: r.URL.Path, Header: r.Header.Clone(), Body: body})
		f.mu.Unlock()
		f.handle(w, r)
	}))
	t.Cleanup(f.Close)
	return f
}

func (f *fakeAPI) calls() []recorded {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]recorded(nil), f.requests...)
}

func (f *fakeAPI) client(t *testing.T) *anthropic.Client {
	t.Helper()
	c, err := anthropic.New(anthropic.Config{Name: "anthropic", APIKey: testKey, Endpoint: f.URL})
	require.NoError(t, err)
	return c
}

// messageJSON is a Messages API answer (shape from the API reference).
func messageJSON(model, stopReason, text string, usage string) string {
	return `{"id":"msg_01","type":"message","role":"assistant","model":` + quote(model) +
		`,"content":[{"type":"text","text":` + quote(text) + `}],"stop_reason":` + quote(stopReason) +
		`,"stop_sequence":null,"usage":` + usage + `}`
}

const plainUsage = `{"input_tokens":10,"output_tokens":5,"cache_creation_input_tokens":0,"cache_read_input_tokens":0}`

func quote(s string) string { b, _ := json.Marshal(s); return string(b) }

func writeJSON(w http.ResponseWriter, status int, body string, hdr ...string) {
	w.Header().Set("Content-Type", "application/json")
	for i := 0; i+1 < len(hdr); i += 2 {
		w.Header().Set(hdr[i], hdr[i+1])
	}
	w.WriteHeader(status)
	_, _ = io.WriteString(w, body)
}

func errorBody(typ, message string) string {
	return `{"type":"error","error":{"type":` + quote(typ) + `,"message":` + quote(message) + `}}`
}

func textRequest() port.TextRequest {
	return port.TextRequest{
		PromptVersion: "classify.v1", SystemPrompt: "SYSTEM PROMPT", SchemaName: "classification.v1",
		Schema: []byte(testSchema), UserText: "USER TEXT",
	}
}

func effort(s string) *string { return &s }

func routeParams() routing.Params { return routing.Params{Effort: effort("low"), MaxTokens: 4096} }

func decode(t *testing.T, b []byte) map[string]any {
	t.Helper()
	var m map[string]any
	require.NoError(t, json.Unmarshal(b, &m))
	return m
}

func routeParamsNoEffort() routing.Params { return routing.Params{MaxTokens: 2048} }

func routeParamsNoMax() routing.Params { return routing.Params{} }

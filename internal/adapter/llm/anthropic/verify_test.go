package anthropic_test

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Gwakko/ticket-triage/internal/adapter/llm/anthropic"
	"github.com/Gwakko/ticket-triage/internal/usecase/port"
	"github.com/Gwakko/ticket-triage/internal/usecase/routing"
)

type modelOpts struct {
	image, structured, effort bool
	maxTokens                 int
	lifecycle                 string
}

func support(b bool) string {
	if b {
		return `{"supported":true}`
	}
	return `{"supported":false}`
}

// modelJSON is a GET /v1/models/{id} answer (shape from the Models API reference).
func modelJSON(id string, o modelOpts) string {
	if o.lifecycle == "" {
		o.lifecycle = "active"
	}
	effortLevels := `"low":` + support(o.effort) + `,"medium":` + support(o.effort) + `,"high":` + support(o.effort) +
		`,"xhigh":` + support(o.effort) + `,"max":` + support(o.effort)
	return `{"id":` + quote(id) + `,"type":"model","display_name":"Test model","created_at":"2026-01-01T00:00:00Z",` +
		`"lifecycle":` + quote(o.lifecycle) + `,"max_input_tokens":1000000,"max_tokens":` + itoa(o.maxTokens) + `,` +
		`"capabilities":{"batch":` + support(true) + `,"citations":` + support(true) + `,"code_execution":` + support(false) + `,` +
		`"context_management":{"supported":false},"effort":{"supported":` + boolStr(o.effort) + `,` + effortLevels + `},` +
		`"image_input":` + support(o.image) + `,"pdf_input":` + support(true) + `,` +
		`"server_tools":{"supported":false},"structured_outputs":` + support(o.structured) + `,"thinking":{"supported":true}}}`
}

func boolStr(b bool) string {
	if b {
		return "true"
	}
	return "false"
}

func itoa(n int) string { return strconv.Itoa(n) }

func allCaps() []routing.Capability {
	return []routing.Capability{routing.CapText, routing.CapVision, routing.CapStructuredOutput, routing.CapEffort}
}

var fullModel = modelOpts{image: true, structured: true, effort: true, maxTokens: 128000}

// Covers: EC-128
// The Models API confirms the catalog: GET /v1/models/{id} (path with the id from the route), no
// body, and a model with every claimed capability and a sufficient limit passes.
func TestVerifyModel_ConfirmsTheCatalog(t *testing.T) {
	api := newFakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, modelJSON(testModel, fullModel))
	})

	err := api.client(t).VerifyModel(context.Background(), testModel, port.ModelExpectation{Capabilities: allCaps(), MaxTokens: 4096})

	require.NoError(t, err)
	calls := api.calls()
	require.Len(t, calls, 1)
	require.Equal(t, http.MethodGet, calls[0].Method)
	require.Equal(t, "/v1/models/"+testModel, calls[0].Path)
	require.Empty(t, calls[0].Body)
}

// Covers: EC-128
// The Models API contradicts the catalog: the model lacks what the catalog claims, or the route asks
// for more output tokens than the model allows. The error wraps port.ErrModelMismatch.
func TestVerifyModel_Mismatches(t *testing.T) {
	cases := []struct {
		name  string
		model modelOpts
		want  port.ModelExpectation
	}{
		{"no image input", modelOpts{structured: true, effort: true, maxTokens: 128000}, port.ModelExpectation{Capabilities: allCaps(), MaxTokens: 2048}},
		{"no structured outputs", modelOpts{image: true, effort: true, maxTokens: 128000}, port.ModelExpectation{Capabilities: allCaps(), MaxTokens: 2048}},
		{"no effort", modelOpts{image: true, structured: true, maxTokens: 128000}, port.ModelExpectation{Capabilities: allCaps(), MaxTokens: 2048}},
		{"max_tokens above the model limit", modelOpts{image: true, structured: true, effort: true, maxTokens: 4096}, port.ModelExpectation{Capabilities: allCaps(), MaxTokens: 8192}},
		{"retired model", modelOpts{image: true, structured: true, effort: true, maxTokens: 128000, lifecycle: "retired"}, port.ModelExpectation{Capabilities: allCaps(), MaxTokens: 2048}},
		{"a capability the API has no field for", fullModel, port.ModelExpectation{Capabilities: []routing.Capability{routing.CapSampling}, MaxTokens: 2048}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			api := newFakeAPI(t, func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, 200, modelJSON(testModel, c.model)) })

			err := api.client(t).VerifyModel(context.Background(), testModel, c.want)

			require.ErrorIs(t, err, port.ErrModelMismatch)
		})
	}
}

// A model the provider does not know (404) is a mismatch; a limit equal to the route's value passes.
func TestVerifyModel_UnknownModelAndExactLimit(t *testing.T) {
	api := newFakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/"+testModel2) {
			writeJSON(w, 404, errorBody("not_found_error", "model: "+testModel2))
			return
		}
		writeJSON(w, 200, modelJSON(testModel, modelOpts{image: true, structured: true, effort: true, maxTokens: 4096}))
	})
	c := api.client(t)

	require.ErrorIs(t, c.VerifyModel(context.Background(), testModel2, port.ModelExpectation{Capabilities: allCaps(), MaxTokens: 10}), port.ErrModelMismatch)
	require.NoError(t, c.VerifyModel(context.Background(), testModel, port.ModelExpectation{Capabilities: allCaps(), MaxTokens: 4096}))
}

// Covers: EC-128
// An unavailable Models API (server down, 5xx, rejected key) is not a mismatch: the check could not
// be made. Neither error text contains the key.
func TestVerifyModel_UnavailableIsNotAMismatch(t *testing.T) {
	t.Run("server error", func(t *testing.T) {
		api := newFakeAPI(t, func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, 503, errorBody("api_error", "x")) })
		err := api.client(t).VerifyModel(context.Background(), testModel, port.ModelExpectation{Capabilities: allCaps(), MaxTokens: 1})
		require.Error(t, err)
		require.False(t, errors.Is(err, port.ErrModelMismatch))
		var le *port.LLMError
		require.ErrorAs(t, err, &le)
		require.Equal(t, port.KindServerError, le.Kind)
		require.NotContains(t, err.Error(), testKey)
	})
	t.Run("rejected key", func(t *testing.T) {
		api := newFakeAPI(t, func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(w, 401, errorBody("authentication_error", "x"))
		})
		err := api.client(t).VerifyModel(context.Background(), testModel, port.ModelExpectation{Capabilities: allCaps(), MaxTokens: 1})
		require.Error(t, err)
		require.False(t, errors.Is(err, port.ErrModelMismatch))
	})
	t.Run("server down", func(t *testing.T) {
		api := newFakeAPI(t, okHandler)
		c := api.client(t)
		api.Close()
		err := c.VerifyModel(context.Background(), testModel, port.ModelExpectation{Capabilities: allCaps(), MaxTokens: 1})
		require.Error(t, err)
		require.False(t, errors.Is(err, port.ErrModelMismatch))
		require.NotContains(t, err.Error(), testKey)
	})
	t.Run("no retries", func(t *testing.T) {
		api := newFakeAPI(t, func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, 529, errorBody("overloaded_error", "x")) })
		_ = api.client(t).VerifyModel(context.Background(), testModel, port.ModelExpectation{Capabilities: allCaps(), MaxTokens: 1})
		require.Len(t, api.calls(), 1)
	})
}

func TestModelInfo_ReportsTheFieldsOfTheReport(t *testing.T) {
	api := newFakeAPI(t, func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, 200, modelJSON(testModel, fullModel)) })

	d, err := api.client(t).ModelInfo(context.Background(), testModel)

	require.NoError(t, err)
	require.Equal(t, anthropic.ModelDetails{
		ID: testModel, DisplayName: "Test model", Lifecycle: "active", MaxInputTokens: 1000000, MaxTokens: 128000,
		ImageInput: true, StructuredOutputs: true, Effort: true,
		EffortLevels: []string{"low", "medium", "high", "xhigh", "max"},
	}, d)
}

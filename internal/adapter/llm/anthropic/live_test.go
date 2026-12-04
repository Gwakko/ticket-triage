//go:build live

// Live tests talk to the real Anthropic API. They are run by hand and never in CI:
//
//	ANTHROPIC_API_KEY=... go test -tags live -count=1 -v ./internal/adapter/llm/anthropic/...
//
// They read the models, effort and max_tokens of config/routing.json (override the path with
// TT_LIVE_ROUTING_FILE). The images are generated here (a synthetic gradient), no customer data.
package anthropic_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"os"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/Gwakko/ticket-triage/internal/adapter/llm/anthropic"
	"github.com/Gwakko/ticket-triage/internal/config"
	"github.com/Gwakko/ticket-triage/internal/domain/attachment"
	"github.com/Gwakko/ticket-triage/internal/prompts"
	"github.com/Gwakko/ticket-triage/internal/usecase/port"
	"github.com/Gwakko/ticket-triage/internal/usecase/routing"
)

const (
	liveTimeout   = 120 * time.Second
	defaultRoutes = "../../../../config/routing.json"
)

func liveSetup(t *testing.T) (*anthropic.Client, routing.Config) {
	t.Helper()
	key := os.Getenv("ANTHROPIC_API_KEY") //nolint:forbidigo // live tests are run by hand with the key in the environment
	if key == "" {
		t.Skip("ANTHROPIC_API_KEY is not set")
	}
	path := os.Getenv("TT_LIVE_ROUTING_FILE") //nolint:forbidigo // live test setting
	if path == "" {
		path = defaultRoutes
	}
	rc, err := config.LoadRouting(path, routing.StaticCatalog{anthropic.Kind: anthropic.Spec()})
	require.NoError(t, err)
	var endpoint string
	for _, p := range rc.Providers {
		if p.Adapter == anthropic.Kind {
			endpoint = p.Endpoint
			break
		}
	}
	c, err := anthropic.New(anthropic.Config{Name: "anthropic", APIKey: key, Endpoint: endpoint})
	require.NoError(t, err)
	return c, rc
}

func route(t *testing.T, rc routing.Config, stage routing.Stage) routing.Route {
	t.Helper()
	id := rc.Stages[stage]
	require.NotNil(t, id, "stage %s is switched off in the routing file", stage)
	return rc.Routes[*id]
}

// requireNotRejected fails with a readable message when the API answers 400 (typically: the
// response schema uses a keyword structured outputs do not support).
func requireNotRejected(t *testing.T, what string, err error) {
	t.Helper()
	if err == nil {
		return
	}
	var ae *anthropic.APIError
	if errors.As(err, &ae) && ae.Status == 400 {
		t.Fatalf("the API rejected the request for %s (HTTP 400, type %s, request-id %s): %s\n"+
			"If this is about the response schema: simplify it and bump its schema_version (07 M3.6).",
			what, ae.Type, ae.RequestID, ae.Message)
	}
	require.NoError(t, err, what)
}

func requireJSONObject(t *testing.T, resp port.ModelResponse, wantKeys ...string) {
	t.Helper()
	require.Equal(t, port.StopEndTurn, resp.StopReason, "body: %s", resp.Body)
	var obj map[string]any
	require.NoError(t, json.Unmarshal(resp.Body, &obj), "body: %s", resp.Body)
	for _, k := range wantKeys {
		require.Contains(t, obj, k)
	}
	require.NotEmpty(t, resp.ModelID)
	require.NotEmpty(t, resp.ProviderRequestID)
	require.Positive(t, resp.Usage.Output)
}

func syntheticPNG(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 256, 256))
	for y := range 256 {
		for x := range 256 {
			img.Set(x, y, color.RGBA{R: uint8(x), G: uint8(y), B: 128, A: 255})
		}
	}
	var buf bytes.Buffer
	require.NoError(t, png.Encode(&buf, img))
	return buf.Bytes()
}

func TestLive_Classify(t *testing.T) {
	c, rc := liveSetup(t)
	r := route(t, rc, routing.StageTicketClassify)
	p := prompts.Classify()
	ctx, cancel := context.WithTimeout(context.Background(), liveTimeout)
	defer cancel()

	resp, err := c.TextAnalyzer(r.Model, r.Params).AnalyzeText(ctx, port.TextRequest{
		PromptVersion: p.Version, SystemPrompt: p.System, SchemaName: p.SchemaName, Schema: p.Schema,
		UserText: "<subject>Parcel has not arrived</subject>\n<ticket_text>I ordered a kettle three weeks ago and the tracking page still says it is in transit. Please tell me where it is.</ticket_text>",
	})

	requireNotRejected(t, "the classification schema ("+p.SchemaName+")", err)
	requireJSONObject(t, resp)
	t.Logf("model=%s usage=%+v request-id=%s body=%s", resp.ModelID, resp.Usage, resp.ProviderRequestID, resp.Body)
}

func TestLive_ImageAnalysisAndAdultCheckSchemas(t *testing.T) {
	c, rc := liveSetup(t)
	r := route(t, rc, routing.StageImageAnalyze)
	img := port.ImageInput{MediaType: attachment.MediaPNG, Bytes: syntheticPNG(t), Width: 256, Height: 256}
	for _, p := range []prompts.Prompt{prompts.Image(), prompts.AdultCheck()} {
		t.Run(p.SchemaName, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), liveTimeout)
			defer cancel()

			resp, err := c.ImageAnalyzer(r.Model, r.Params).AnalyzeImage(ctx, port.ImageRequest{
				TextRequest: port.TextRequest{
					PromptVersion: p.Version, SystemPrompt: p.System, SchemaName: p.SchemaName, Schema: p.Schema,
					UserText: "Analyse the attached image.",
				},
				Image: img,
			})

			requireNotRejected(t, "the image schema ("+p.SchemaName+")", err)
			requireJSONObject(t, resp)
			t.Logf("model=%s usage=%+v request-id=%s body=%s", resp.ModelID, resp.Usage, resp.ProviderRequestID, resp.Body)
		})
	}
}

// TestLive_ModelsReport prints, for every Anthropic model in the routing file, what GET
// /v1/models/{id} reports, and what VerifyModel says about each route of the model. Paste the
// output into docs/reports/M3.6.md ("To be filled by the user").
func TestLive_ModelsReport(t *testing.T) {
	c, rc := liveSetup(t)
	ctx, cancel := context.WithTimeout(context.Background(), liveTimeout)
	defer cancel()

	models := map[string]routing.ModelInfo{}
	for _, p := range rc.Providers {
		if p.Adapter != anthropic.Kind {
			continue
		}
		for id, m := range p.Models {
			models[id] = m
		}
	}
	ids := make([]string, 0, len(models))
	for id := range models {
		ids = append(ids, id)
	}
	sort.Strings(ids)

	var out strings.Builder
	fmt.Fprintln(&out, "| model | lifecycle | max_input_tokens | max_tokens | image_input | structured_outputs | effort | effort levels | catalog capabilities |")
	fmt.Fprintln(&out, "|---|---|---|---|---|---|---|---|---|")
	for _, id := range ids {
		d, err := c.ModelInfo(ctx, id)
		if err != nil {
			fmt.Fprintf(&out, "| %s | ERROR: %v | | | | | | | |\n", id, err)
			t.Errorf("GET /v1/models/%s: %v", id, err)
			continue
		}
		caps := make([]string, 0, len(models[id].Capabilities))
		for _, k := range models[id].Capabilities {
			caps = append(caps, string(k))
		}
		fmt.Fprintf(&out, "| %s | %s | %d | %d | %t | %t | %t | %s | %s |\n", d.ID, d.Lifecycle, d.MaxInputTokens, d.MaxTokens,
			d.ImageInput, d.StructuredOutputs, d.Effort, strings.Join(d.EffortLevels, ","), strings.Join(caps, ","))
	}
	t.Logf("\n%s", out.String())

	// V11 per route: the catalog claims against the API.
	routeIDs := make([]string, 0, len(rc.Routes))
	for id := range rc.Routes {
		routeIDs = append(routeIDs, string(id))
	}
	sort.Strings(routeIDs)
	for _, rid := range routeIDs {
		r := rc.Routes[routing.RouteID(rid)]
		prov := rc.Providers[r.Provider]
		if prov.Adapter != anthropic.Kind {
			continue
		}
		err := c.VerifyModel(ctx, r.Model, port.ModelExpectation{Capabilities: prov.Models[r.Model].Capabilities, MaxTokens: r.Params.MaxTokens})
		if err != nil {
			t.Errorf("V11 route %s (model %s): %v", rid, r.Model, err)
			continue
		}
		t.Logf("V11 route %s (model %s): confirmed", rid, r.Model)
	}
}

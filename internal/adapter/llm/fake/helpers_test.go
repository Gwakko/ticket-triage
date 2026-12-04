package fake_test

import (
	"bytes"
	"context"
	"runtime"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/santhosh-tekuri/jsonschema/v6"
	"github.com/stretchr/testify/require"

	"github.com/Gwakko/ticket-triage/internal/adapter/llm/fake"
	"github.com/Gwakko/ticket-triage/internal/domain/attachment"
	"github.com/Gwakko/ticket-triage/internal/domain/resultmeta"
	"github.com/Gwakko/ticket-triage/internal/prompts"
	"github.com/Gwakko/ticket-triage/internal/usecase/port"
	"github.com/Gwakko/ticket-triage/internal/usecase/routing"
)

const okBody = `{"category":"delivery"}`

func classifyReq(userText string) port.TextRequest {
	p := prompts.Classify()
	return port.TextRequest{
		PromptVersion: p.Version, SystemPrompt: p.System, SchemaName: p.SchemaName, Schema: p.Schema,
		UserText: userText,
		Trace:    port.CallTrace{TicketID: uuid.New(), Stage: string(routing.StageTicketClassify), Tier: resultmeta.TierFast, Attempt: 1},
	}
}

func imageReq(img []byte) port.ImageRequest {
	p := prompts.Image()
	return port.ImageRequest{
		TextRequest: port.TextRequest{
			PromptVersion: p.Version, SystemPrompt: p.System, SchemaName: p.SchemaName, Schema: p.Schema,
			UserText: "Describe the image.",
			Trace:    port.CallTrace{TicketID: uuid.New(), Stage: string(routing.StageImageAnalyze), Tier: resultmeta.TierFast, Attempt: 1},
		},
		Image: port.ImageInput{MediaType: attachment.MediaType("image/png"), Bytes: img, Width: 2, Height: 3},
	}
}

func adultReq(img []byte) port.ImageRequest {
	r := imageReq(img)
	p := prompts.AdultCheck()
	r.PromptVersion, r.SystemPrompt, r.SchemaName, r.Schema = p.Version, p.System, p.SchemaName, p.Schema
	r.Trace.Stage, r.Trace.Tier = string(routing.StageImageAdultCheck), resultmeta.TierAdultCheck
	return r
}

func step(body string) fake.Step { return fake.Step{StopReason: "end_turn", Body: []byte(body)} }

func newClient(t *testing.T, cfg fake.Config) *fake.Client {
	t.Helper()
	c, err := fake.New(cfg)
	require.NoError(t, err)
	return c
}

// scriptFor builds a one-key script for the request.
func scriptFor(req port.TextRequest, steps ...fake.Step) fake.Script {
	return fake.Script{fake.TextKey(req): steps}
}

func asLLMError(t *testing.T, err error) *port.LLMError {
	t.Helper()
	var le *port.LLMError
	require.ErrorAs(t, err, &le)
	return le
}

// waitInflight yields until the provider has n calls in flight; no sleeping.
func waitInflight(c *fake.Client, n int) {
	for c.ProviderStats().Current < n {
		runtime.Gosched()
	}
}

func validateAgainst(t *testing.T, p prompts.Prompt, body []byte) {
	t.Helper()
	doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(p.Schema))
	require.NoError(t, err)
	c := jsonschema.NewCompiler()
	require.NoError(t, c.AddResource("schema.json", doc))
	sch, err := c.Compile("schema.json")
	require.NoError(t, err)
	inst, err := jsonschema.UnmarshalJSON(strings.NewReader(string(body)))
	require.NoError(t, err)
	require.NoError(t, sch.Validate(inst), string(body))
}

var bg = context.Background()

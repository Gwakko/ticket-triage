package anthropic

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	sdk "github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/option"

	"github.com/Gwakko/ticket-triage/internal/domain/attachment"
	"github.com/Gwakko/ticket-triage/internal/usecase/port"
	"github.com/Gwakko/ticket-triage/internal/usecase/routing"
)

// analyzer is a route-bound analyzer: model and parameters are fixed at creation.
type analyzer struct {
	c      *Client
	model  string
	params routing.Params
}

var (
	_ port.TextAnalyzer  = (*analyzer)(nil)
	_ port.ImageAnalyzer = (*analyzer)(nil)
)

// TextAnalyzer binds a text analyzer to a model and the route parameters (effort, max_tokens).
func (c *Client) TextAnalyzer(model string, params routing.Params) port.TextAnalyzer {
	return &analyzer{c: c, model: model, params: params}
}

// ImageAnalyzer binds an image analyzer to a model and the route parameters.
func (c *Client) ImageAnalyzer(model string, params routing.Params) port.ImageAnalyzer {
	return &analyzer{c: c, model: model, params: params}
}

// AnalyzeText implements port.TextAnalyzer.
func (a *analyzer) AnalyzeText(ctx context.Context, req port.TextRequest) (port.ModelResponse, error) {
	return a.call(ctx, req, nil)
}

// AnalyzeImage implements port.ImageAnalyzer. The image block precedes the text block.
func (a *analyzer) AnalyzeImage(ctx context.Context, req port.ImageRequest) (port.ModelResponse, error) {
	img := req.Image
	if !supportedImage(img.MediaType) || len(img.Bytes) == 0 {
		return port.ModelResponse{}, &port.LLMError{
			Kind: port.KindClientError,
			Err:  fmt.Errorf("anthropic: unsupported image input (media type %q, %d bytes)", img.MediaType, len(img.Bytes)),
		}
	}
	block := sdk.NewImageBlockBase64(string(img.MediaType), base64.StdEncoding.EncodeToString(img.Bytes))
	return a.call(ctx, req.TextRequest, &block)
}

func supportedImage(m attachment.MediaType) bool {
	switch m {
	case attachment.MediaJPEG, attachment.MediaPNG, attachment.MediaGIF, attachment.MediaWebP:
		return true
	}
	return false
}

// call sends one Messages API request and maps the answer.
func (a *analyzer) call(ctx context.Context, req port.TextRequest, image *sdk.ContentBlockParamUnion) (port.ModelResponse, error) {
	params, err := a.buildParams(req, image)
	if err != nil {
		return port.ModelResponse{}, err
	}
	var httpResp *http.Response
	msg, err := a.c.api.Messages.New(ctx, params,
		option.WithMaxRetries(0),
		option.WithRequestTimeout(a.c.timeout),
		option.WithResponseInto(&httpResp),
	)
	if err != nil {
		return port.ModelResponse{}, mapError(err)
	}
	return a.response(msg, httpResp), nil
}

// buildParams builds the request. It is the single place that decides what goes on the wire; the
// fields of 00 section 3.2 that must never be sent (thinking, sampling parameters, prefill,
// tool_choice, server-side fallbacks) are simply never set.
func (a *analyzer) buildParams(req port.TextRequest, image *sdk.ContentBlockParamUnion) (sdk.MessageNewParams, error) {
	var schema map[string]any
	if err := json.Unmarshal(req.Schema, &schema); err != nil || len(schema) == 0 {
		return sdk.MessageNewParams{}, &port.LLMError{Kind: port.KindClientError, Err: fmt.Errorf("anthropic: response schema %q is not a JSON object", req.SchemaName)}
	}
	maxTokens := a.params.MaxTokens
	if req.MaxOutputTokens > 0 {
		maxTokens = req.MaxOutputTokens
	}
	if maxTokens <= 0 {
		return sdk.MessageNewParams{}, &port.LLMError{Kind: port.KindClientError, Err: fmt.Errorf("anthropic: max_tokens is not set for the route")}
	}

	var content []sdk.ContentBlockParamUnion
	if image != nil {
		content = append(content, *image)
	}
	content = append(content, sdk.NewTextBlock(req.UserText))

	out := sdk.OutputConfigParam{
		Format: sdk.JSONOutputFormatParam{Schema: schema},
	}
	if a.params.Effort != nil {
		out.Effort = sdk.OutputConfigEffort(*a.params.Effort)
	}
	return sdk.MessageNewParams{
		Model:     sdk.Model(a.model),
		MaxTokens: int64(maxTokens),
		System: []sdk.TextBlockParam{{
			Text:         req.SystemPrompt,
			CacheControl: sdk.NewCacheControlEphemeralParam(),
		}},
		Messages:     []sdk.MessageParam{sdk.NewUserMessage(content...)},
		OutputConfig: out,
	}, nil
}

// response maps a Messages API answer to the provider-independent form.
func (a *analyzer) response(msg *sdk.Message, httpResp *http.Response) port.ModelResponse {
	var body strings.Builder
	for _, b := range msg.Content {
		if b.Type == "text" {
			body.WriteString(b.Text)
		}
	}
	resp := port.ModelResponse{
		Body:       []byte(body.String()),
		StopReason: stopReason(msg.StopReason),
		Provider:   a.c.name,
		ModelID:    string(msg.Model),
		Usage: port.Usage{
			Input:     int(msg.Usage.InputTokens),
			Output:    int(msg.Usage.OutputTokens),
			CacheRead: int(msg.Usage.CacheReadInputTokens),
		},
	}
	if httpResp != nil {
		resp.ProviderRequestID = httpResp.Header.Get("Request-Id")
	}
	return resp
}

// stopReason normalizes the API stop reason (03 section 6.1, 6.11).
func stopReason(s sdk.StopReason) port.StopReason {
	switch s {
	case sdk.StopReasonEndTurn:
		return port.StopEndTurn
	case sdk.StopReasonMaxTokens:
		return port.StopMaxTokens
	case sdk.StopReasonRefusal:
		return port.StopRefusal
	default:
		// stop_sequence, tool_use, pause_turn, model_context_window_exceeded: none is requested
		// or expected, the use case treats the answer as invalid output.
		return port.StopOther
	}
}

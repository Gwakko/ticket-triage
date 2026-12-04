package anthropic

import (
	"context"
	"errors"
	"fmt"

	sdk "github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/option"

	"github.com/Gwakko/ticket-triage/internal/usecase/port"
	"github.com/Gwakko/ticket-triage/internal/usecase/routing"
)

var _ port.ModelVerifier = (*Client)(nil)

// ModelDetails is what the Models API reports about one model (GET /v1/models/{id}).
type ModelDetails struct {
	ID                string
	DisplayName       string
	Lifecycle         string
	MaxInputTokens    int64
	MaxTokens         int64
	ImageInput        bool
	StructuredOutputs bool
	Effort            bool
	EffortLevels      []string
	RequestID         string
}

// ModelInfo asks the Models API about a model. Errors are *port.LLMError (no key in the text).
func (c *Client) ModelInfo(ctx context.Context, model string) (ModelDetails, error) {
	info, err := c.api.Models.Get(ctx, model, sdk.ModelGetParams{},
		option.WithMaxRetries(0), option.WithRequestTimeout(c.timeout))
	if err != nil {
		return ModelDetails{}, mapError(err)
	}
	d := ModelDetails{
		ID:                info.ID,
		DisplayName:       info.DisplayName,
		Lifecycle:         string(info.Lifecycle),
		MaxInputTokens:    info.MaxInputTokens,
		MaxTokens:         info.MaxTokens,
		ImageInput:        info.Capabilities.ImageInput.Supported,
		StructuredOutputs: info.Capabilities.StructuredOutputs.Supported,
		Effort:            info.Capabilities.Effort.Supported,
	}
	for _, l := range []struct {
		name string
		on   bool
	}{
		{"low", info.Capabilities.Effort.Low.Supported},
		{"medium", info.Capabilities.Effort.Medium.Supported},
		{"high", info.Capabilities.Effort.High.Supported},
		{"xhigh", info.Capabilities.Effort.Xhigh.Supported},
		{"max", info.Capabilities.Effort.Max.Supported},
	} {
		if l.on {
			d.EffortLevels = append(d.EffortLevels, l.name)
		}
	}
	return d, nil
}

// VerifyModel implements port.ModelVerifier (V11, 03 section 6.9): it confirms the catalog
// capabilities of the model and max_tokens <= the model limit against GET /v1/models/{id}.
//
// Mapping of catalog capabilities to Models API fields: vision -> capabilities.image_input,
// structured_output -> capabilities.structured_outputs, effort -> capabilities.effort. Every
// model of the Messages API takes text, so text needs no field. Any other capability (sampling)
// cannot be confirmed and is a mismatch. An unknown model (404) or a retired one is a mismatch;
// an unreachable API, a rejected key and the like are returned as is (the check could not be made).
func (c *Client) VerifyModel(ctx context.Context, model string, want port.ModelExpectation) error {
	d, err := c.ModelInfo(ctx, model)
	if err != nil {
		var le *port.LLMError
		if errors.As(err, &le) && le.HTTPStatus == 404 {
			return fmt.Errorf("model %q is unknown to the provider: %w", model, port.ErrModelMismatch)
		}
		return fmt.Errorf("models api: %w", err)
	}
	if d.Lifecycle == string(sdk.ModelInfoLifecycleRetired) {
		return fmt.Errorf("model %q is retired: %w", model, port.ErrModelMismatch)
	}
	for _, w := range want.Capabilities {
		var ok bool
		switch w {
		case routing.CapText:
			ok = true
		case routing.CapVision:
			ok = d.ImageInput
		case routing.CapStructuredOutput:
			ok = d.StructuredOutputs
		case routing.CapEffort:
			ok = d.Effort
		default:
			ok = false
		}
		if !ok {
			return fmt.Errorf("model %q does not confirm capability %q: %w", model, w, port.ErrModelMismatch)
		}
	}
	if d.MaxTokens > 0 && int64(want.MaxTokens) > d.MaxTokens {
		return fmt.Errorf("model %q allows %d output tokens, the route asks for %d: %w",
			model, d.MaxTokens, want.MaxTokens, port.ErrModelMismatch)
	}
	return nil
}

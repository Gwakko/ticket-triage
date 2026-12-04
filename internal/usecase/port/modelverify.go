package port

import (
	"context"
	"errors"

	"github.com/Gwakko/ticket-triage/internal/usecase/routing"
)

// ModelVerifier is an optional capability of a provider client: it checks a model of the routing
// catalog against what the provider itself reports (for Anthropic, the Models API), V11 of
// 03 section 6.9. The composition root detects it by type assertion; a client without it is not verified.
type ModelVerifier interface {
	// VerifyModel returns nil when the provider confirms the expectation, an error wrapping
	// ErrModelMismatch when it contradicts it, and any other error when the check could not be made
	// (the provider API is unavailable). Error text must not contain the API key.
	VerifyModel(ctx context.Context, model string, want ModelExpectation) error
}

// ModelExpectation is what the routing catalog claims about a model of a route.
type ModelExpectation struct {
	// Capabilities are the capabilities the catalog lists for the model.
	Capabilities []routing.Capability
	// MaxTokens is the route's max_tokens, which must not exceed the model limit.
	MaxTokens int
}

// ErrModelMismatch means the provider contradicts the catalog: a missing capability, an unknown
// model or a max_tokens above the model limit.
var ErrModelMismatch = errors.New("model does not match the routing catalog")

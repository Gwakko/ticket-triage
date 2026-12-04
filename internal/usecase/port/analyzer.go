package port

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/Gwakko/ticket-triage/internal/domain/attachment"
	"github.com/Gwakko/ticket-triage/internal/domain/resultmeta"
)

// TextAnalyzer analyzes text against a response schema. It cannot accept an image: a route without
// vision on an image stage is a configuration error found at startup, not a runtime branch.
type TextAnalyzer interface {
	AnalyzeText(ctx context.Context, req TextRequest) (ModelResponse, error)
}

// ImageAnalyzer analyzes one image against a response schema.
type ImageAnalyzer interface {
	AnalyzeImage(ctx context.Context, req ImageRequest) (ModelResponse, error)
}

// AnalyzerRegistry returns the analyzer bound to a route (provider, model, parameters, timeout and
// guards are fixed when the registry is built). The use case never sees which provider is behind it.
type AnalyzerRegistry interface {
	// Text returns ErrRouteNotFound or ErrCapabilityUnsupported when the route cannot serve text.
	Text(route resultmeta.RouteID) (TextAnalyzer, error)
	// Image returns ErrRouteNotFound or ErrCapabilityUnsupported when the route cannot serve images.
	Image(route resultmeta.RouteID) (ImageAnalyzer, error)
}

// TextRequest is one text analysis call.
type TextRequest struct {
	// PromptVersion is the version of SystemPrompt, for example "classify.v1".
	PromptVersion string
	SystemPrompt  string
	// SchemaName is the name of Schema, for example "classification.v1".
	SchemaName string
	// Schema is the JSON schema document the response must satisfy.
	Schema []byte
	// UserText is the user message (for an image call: a short instruction).
	UserText string
	// MaxOutputTokens is 0 to use the route's max_tokens, otherwise an explicit value (doubled
	// after a max_tokens stop, 03 section 6.4).
	MaxOutputTokens int
	// Trace is for accounting and spans only; it is never sent to the provider.
	Trace CallTrace
}

// ImageRequest is one image analysis call. The embedded TextRequest carries the system prompt,
// the schema (image_analysis.v1 or adult_check.v1) and a short instruction in UserText.
type ImageRequest struct {
	TextRequest
	Image ImageInput
}

// ImageInput is a sanitized image.
type ImageInput struct {
	MediaType attachment.MediaType
	Bytes     []byte
	Width     int
	Height    int
}

// CallTrace identifies a call for llm_calls rows and tracing spans.
type CallTrace struct {
	TicketID uuid.UUID
	// Stage is the routing stage name: ticket_classify, ticket_escalate, image_analyze,
	// image_escalate or image_adult_check.
	Stage string
	Tier  resultmeta.Tier
	// Attempt is the 1-based number of the attempt with a response within the step (03 section 6.4).
	Attempt int
	// FallbackDepth is the position of the route in the stage chain (0 = primary).
	FallbackDepth int
	// AttachmentID is nil for ticket-level calls.
	AttachmentID *uuid.UUID
	// Log, when set, receives one event per attempt made inside the call (retries, open circuits,
	// route budget refusals). The use case writes llm_calls rows from it.
	Log *CallLog
}

// StopReason is why the model stopped.
type StopReason string

// Stop reasons, normalized across providers.
const (
	StopEndTurn   StopReason = "end_turn"
	StopMaxTokens StopReason = "max_tokens"
	StopRefusal   StopReason = "refusal"
	StopOther     StopReason = "other"
)

// Usage is token accounting of one call.
type Usage struct {
	Input     int
	Output    int
	CacheRead int
}

// ModelResponse is a provider answer in a provider-independent form.
type ModelResponse struct {
	// Body is the response text, expected to be one JSON object.
	Body       []byte
	StopReason StopReason
	// Provider is the provider instance name.
	Provider string
	// ModelID is the actual model id from the response (empty if the provider returned none).
	ModelID           string
	Usage             Usage
	ProviderRequestID string
}

// LLMErrorKind classifies a provider failure (03 section 6.1).
type LLMErrorKind string

// Error kinds. Every adapter maps its own errors to these; an unknown error is KindServerError.
const (
	KindTimeout               LLMErrorKind = "timeout"
	KindNetworkError          LLMErrorKind = "network_error"
	KindRateLimited           LLMErrorKind = "rate_limited"
	KindServerError           LLMErrorKind = "server_error"
	KindOverloaded            LLMErrorKind = "overloaded"
	KindAuthError             LLMErrorKind = "auth_error"
	KindClientError           LLMErrorKind = "client_error"
	KindCapabilityUnsupported LLMErrorKind = "capability_unsupported"
	KindRouteBudgetExceeded   LLMErrorKind = "route_budget_exceeded"
	KindCancelled             LLMErrorKind = "cancelled"
)

// Valid reports whether k is a known kind.
func (k LLMErrorKind) Valid() bool {
	switch k {
	case KindTimeout, KindNetworkError, KindRateLimited, KindServerError, KindOverloaded,
		KindAuthError, KindClientError, KindCapabilityUnsupported, KindRouteBudgetExceeded, KindCancelled:
		return true
	}
	return false
}

// Scope tells which circuit breaker an error counts against (03 section 6.3).
type Scope string

// Breaker scopes.
const (
	ScopeProvider Scope = "provider"
	ScopeRoute    Scope = "route"
	// ScopeBoth counts against the route breaker and the provider breaker (timeout, 5xx, 529).
	ScopeBoth Scope = "both"
)

// LLMError is a classified provider failure. It never carries request or response content.
type LLMError struct {
	Kind       LLMErrorKind
	HTTPStatus int           // 0 when there was no HTTP response
	RetryAfter time.Duration // 0 when the provider gave none
	// Scope is the breaker level the error counts against; empty when it counts against none.
	Scope Scope
	// Err is the underlying error, kept for errors.Is/As and logs by the adapter.
	Err error
}

// Error implements error. The text contains the kind and status only.
func (e *LLMError) Error() string {
	if e.HTTPStatus != 0 {
		return fmt.Sprintf("llm error: %s (http %d)", e.Kind, e.HTTPStatus)
	}
	return fmt.Sprintf("llm error: %s", e.Kind)
}

// Unwrap returns the underlying error.
func (e *LLMError) Unwrap() error { return e.Err }

// ErrCircuitOpen is returned without a network call when a circuit breaker is open.
type ErrCircuitOpen struct {
	Scope   Scope
	RetryAt time.Time
}

// Error implements error.
func (e ErrCircuitOpen) Error() string {
	return fmt.Sprintf("circuit open (%s scope), retry at %s", e.Scope, e.RetryAt.UTC().Format(time.RFC3339))
}

// Sentinel errors of the analyzer ports.
var (
	// ErrRouteNotFound: the registry has no analyzer for the route.
	ErrRouteNotFound = errors.New("route not found")
	// ErrCapabilityUnsupported: the route's model cannot serve the requested capability.
	ErrCapabilityUnsupported = errors.New("capability unsupported")
	// ErrRouteBudgetExceeded: the estimated tokens of the attempt exceed the route token budget.
	ErrRouteBudgetExceeded = errors.New("route token budget exceeded")
)

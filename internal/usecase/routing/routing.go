// Package routing is the pure model of routes: stages, routes, fallback plans, the route
// fingerprint and the start-up validation of the routing configuration (03 sections 6.7 to 6.9).
// It performs no input or output and takes no context; loading the file is the job of
// internal/config, building adapters is the job of internal/app.
package routing

import (
	"crypto/sha256"
	"time"

	"github.com/Gwakko/ticket-triage/internal/domain/resultmeta"
)

// RouteID identifies a route of routing.json. It is the opaque identifier of the domain.
type RouteID = resultmeta.RouteID

// Stage is a step of the pipeline that calls an LLM.
type Stage string

// Stages of the pipeline (01 section 1).
const (
	StageTicketClassify  Stage = "ticket_classify"
	StageTicketEscalate  Stage = "ticket_escalate"
	StageImageAnalyze    Stage = "image_analyze"
	StageImageEscalate   Stage = "image_escalate"
	StageImageAdultCheck Stage = "image_adult_check"
)

var allStages = []Stage{
	StageTicketClassify, StageTicketEscalate, StageImageAnalyze, StageImageEscalate, StageImageAdultCheck,
}

// Stages returns every stage in a fixed order.
func Stages() []Stage { return append([]Stage(nil), allStages...) }

// Valid reports whether s is a known stage.
func (s Stage) Valid() bool {
	for _, k := range allStages {
		if s == k {
			return true
		}
	}
	return false
}

// Kind is the kind of the stage: text for ticket_* and image for image_*.
func (s Stage) Kind() StageKind {
	switch s {
	case StageTicketClassify, StageTicketEscalate:
		return KindText
	case StageImageAnalyze, StageImageEscalate, StageImageAdultCheck:
		return KindImage
	}
	return ""
}

// Required reports whether the stage must be configured (not null): 03 section 6.8, rule 2.
func (s Stage) Required() bool {
	return s == StageTicketClassify || s == StageImageAnalyze
}

// StageKind is text (ticket_* stages) or image (image_* stages).
type StageKind string

// Stage kinds.
const (
	KindText  StageKind = "text"
	KindImage StageKind = "image"
)

// Capability is something a model can do.
type Capability string

// Capabilities (01 section 1).
const (
	CapText             Capability = "text"
	CapVision           Capability = "vision"
	CapStructuredOutput Capability = "structured_output"
	CapEffort           Capability = "effort"
	CapSampling         Capability = "sampling"
)

// Valid reports whether c is a known capability.
func (c Capability) Valid() bool {
	switch c {
	case CapText, CapVision, CapStructuredOutput, CapEffort, CapSampling:
		return true
	}
	return false
}

// Breaker holds the circuit breaker settings of a provider or a route (03 section 6.3).
type Breaker struct {
	Failures int
	Open     time.Duration
	OpenMax  time.Duration
}

// ModelInfo is the catalog entry of a model.
type ModelInfo struct {
	Capabilities []Capability
}

// Has reports whether the model has the capability.
func (m ModelInfo) Has(c Capability) bool {
	for _, k := range m.Capabilities {
		if k == c {
			return true
		}
	}
	return false
}

// Provider is a provider instance. Several instances may share one adapter kind.
type Provider struct {
	Name string
	// Adapter is the adapter kind ("anthropic", "fake", ...).
	Adapter string
	// APIKeyEnv is the name of the environment variable holding the key, never the key itself.
	APIKeyEnv string
	// Endpoint is optional and only for adapters that support it.
	Endpoint    string
	Models      map[string]ModelInfo
	MaxInflight int
	Breaker     Breaker
	// Extra holds adapter parameters without secrets (fixtures_dir, fail_all of the fake adapter).
	Extra map[string]string
}

// Params are the model parameters of a route.
type Params struct {
	Effort      *string
	MaxTokens   int
	Temperature *float64
}

// Route binds a provider instance and a model to parameters and limits.
type Route struct {
	ID       RouteID
	Provider string
	Model    string
	Params   Params
	Timeout  time.Duration
	Retries  int
	// TokenBudget is the largest estimated request the route accepts (03 section 6.5).
	TokenBudget int
	// MaxInflight is 0 when the route has no semaphore of its own (the provider's limit applies).
	MaxInflight int
	Breaker     *Breaker
	Fallback    []RouteID
}

// Config is a loaded routing configuration.
type Config struct {
	RoutingVersion string
	// SHA256 is the hash of the file the configuration was loaded from.
	SHA256    [sha256.Size]byte
	Providers map[string]Provider
	Routes    map[RouteID]Route
	// Stages maps every stage to its primary route; a nil value means the stage is switched off.
	Stages map[Stage]*RouteID
}

// Plan is the ordered list of routes of a stage: the primary route and the routes of its fallback
// list. The chain is not expanded recursively: fallback lists of fallback routes are ignored, so
// the chain cannot grow (the cycle check still covers the whole graph).
type Plan []RouteID

// StageConfigured reports whether the stage has a primary route.
func (c Config) StageConfigured(stage Stage) bool {
	r, ok := c.Stages[stage]
	return ok && r != nil
}

// Plan returns the plan of the stage, or nil when the stage is switched off or refers to an
// unknown route.
func (c Config) Plan(stage Stage) Plan {
	if !c.StageConfigured(stage) {
		return nil
	}
	primary, ok := c.Routes[*c.Stages[stage]]
	if !ok {
		return nil
	}
	plan := make(Plan, 0, 1+len(primary.Fallback))
	plan = append(plan, primary.ID)
	return append(plan, primary.Fallback...)
}

// Kind returns the kind of the first stage (in the order of Stages) whose plan contains the route,
// or "" for a route no stage uses.
func (c Config) Kind(route RouteID) StageKind {
	for _, stage := range allStages {
		for _, id := range c.planOf(stage) {
			if id == route {
				return stage.Kind()
			}
		}
	}
	return ""
}

// planOf is Plan that keeps the primary route id even when the route table has no entry for it,
// so that Validate can report every problem of the graph.
func (c Config) planOf(stage Stage) Plan {
	if !c.StageConfigured(stage) {
		return nil
	}
	primaryID := *c.Stages[stage]
	plan := Plan{primaryID}
	if primary, ok := c.Routes[primaryID]; ok {
		plan = append(plan, primary.Fallback...)
	}
	return plan
}

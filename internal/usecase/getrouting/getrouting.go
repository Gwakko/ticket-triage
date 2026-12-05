// Package getrouting implements the read of the active routing (docs/spec/04_api.md section 2.10).
// The output type has no field for api_key_env, endpoint, extra or any secret, so no secret can
// reach a response: the configuration is copied field by field into a view.
package getrouting

import (
	"context"
	"encoding/hex"
	"fmt"
	"time"

	"github.com/Gwakko/ticket-triage/internal/domain/apperr"
	"github.com/Gwakko/ticket-triage/internal/domain/policy"
	"github.com/Gwakko/ticket-triage/internal/usecase/port"
	"github.com/Gwakko/ticket-triage/internal/usecase/routing"
)

// Source is the value of Output.Source: the configuration the API process loaded at start.
const Source = "api_process"

// usageWindow is the look-back of RoutingVersionsInUse.
const usageWindow = 24 * time.Hour

// Deps are the collaborators of the use case. Routing and Policy are the validated configurations
// the process started with; LoadedAt is the time it started.
type Deps struct {
	Tx       port.TxRunner
	Clock    port.Clock
	Routing  routing.Config
	Policy   policy.Config
	LoadedAt time.Time
}

// UseCase reads the active routing.
type UseCase struct {
	d Deps
}

// New builds the use case.
func New(d Deps) *UseCase { return &UseCase{d: d} }

// Input is a read request.
type Input struct {
	Actor port.Actor
}

// Params are the model parameters of a route; unset ones are nil or zero.
type Params struct {
	Effort      *string
	MaxTokens   int
	Temperature *float64
}

// Triple is a set of confidence thresholds of a text route.
type Triple struct {
	Category, Action, Importance float64
}

// Thresholds are the policy thresholds of a route (02 section 6.1). A text route has AutoAllowed,
// Auto and Approval; an image route has SafeMinConfidence.
type Thresholds struct {
	AutoAllowed       *bool
	Calibration       string
	Auto, Approval    *Triple
	SafeMinConfidence *float64
}

// Route is one route of a chain, without secrets.
type Route struct {
	RouteID      string
	Provider     string
	Adapter      string
	Model        string
	Capabilities []string
	Params       Params
	Timeout      time.Duration
	Retries      int
	TokenBudget  int
	MaxInflight  int
	// Thresholds is nil when the policy has no entry for the route.
	Thresholds *Thresholds
}

// Stage is a stage of the pipeline; Chain is nil when the stage is switched off.
type Stage struct {
	Name  routing.Stage
	Chain []Route
	On    bool
}

// VersionUse is a routing version seen in the calls of the last 24 hours.
type VersionUse struct {
	RoutingVersion string
	Calls24h       int
	LastCallAt     time.Time
}

// Output is the active routing.
type Output struct {
	Source               string
	RoutingVersion       string
	RoutingSHA256        string
	PolicyVersion        string
	LoadedAt             time.Time
	Stages               []Stage
	RoutingVersionsInUse []VersionUse
}

// Execute returns the routing of the process and the routing versions of recent calls.
func (u *UseCase) Execute(ctx context.Context, in Input) (Output, error) {
	if in.Actor.Role != port.RoleReviewer {
		return Output{}, apperr.New(apperr.Forbidden, "the role cannot read the routing")
	}
	rc := u.d.Routing
	out := Output{
		Source: Source, RoutingVersion: rc.RoutingVersion, RoutingSHA256: hex.EncodeToString(rc.SHA256[:]),
		PolicyVersion: u.d.Policy.PolicyVersion, LoadedAt: u.d.LoadedAt,
	}
	for _, stage := range routing.Stages() {
		s := Stage{Name: stage}
		if plan := rc.Plan(stage); plan != nil {
			s.On = true
			for _, id := range plan {
				s.Chain = append(s.Chain, u.route(id))
			}
		}
		out.Stages = append(out.Stages, s)
	}
	since := u.d.Clock.Now().Add(-usageWindow)
	var uses []port.RoutingVersionUse
	err := u.d.Tx.InTx(ctx, func(ctx context.Context, tx port.Tx) error {
		var lerr error
		uses, lerr = tx.LLMCalls.RoutingVersionsSince(ctx, since)
		return lerr
	})
	if err != nil {
		return Output{}, fmt.Errorf("load routing versions in use: %w", err)
	}
	out.RoutingVersionsInUse = make([]VersionUse, 0, len(uses))
	for _, v := range uses {
		out.RoutingVersionsInUse = append(out.RoutingVersionsInUse, VersionUse{
			RoutingVersion: v.RoutingVersion, Calls24h: v.Calls, LastCallAt: v.LastCallAt,
		})
	}
	return out, nil
}

// route copies the public fields of a route and its provider.
func (u *UseCase) route(id routing.RouteID) Route {
	r := u.d.Routing.Routes[id]
	p := u.d.Routing.Providers[r.Provider]
	out := Route{
		RouteID: string(r.ID), Provider: r.Provider, Adapter: p.Adapter, Model: r.Model,
		Params:  Params{Effort: r.Params.Effort, MaxTokens: r.Params.MaxTokens, Temperature: r.Params.Temperature},
		Timeout: r.Timeout, Retries: r.Retries, TokenBudget: r.TokenBudget, MaxInflight: r.MaxInflight,
		Capabilities: []string{},
	}
	if out.MaxInflight == 0 {
		out.MaxInflight = p.MaxInflight
	}
	for _, c := range p.Models[r.Model].Capabilities {
		out.Capabilities = append(out.Capabilities, string(c))
	}
	if t, ok := u.d.Policy.Routes[id]; ok {
		out.Thresholds = thresholds(t)
	}
	return out
}

func thresholds(t policy.Route) *Thresholds {
	out := &Thresholds{Calibration: t.Calibration}
	switch t.Kind {
	case policy.RouteText:
		allowed := t.AutoAllowed
		out.AutoAllowed = &allowed
		out.Auto = &Triple{Category: t.Auto.Category, Action: t.Auto.Action, Importance: t.Auto.Importance}
		out.Approval = &Triple{Category: t.Approval.Category, Action: t.Approval.Action, Importance: t.Approval.Importance}
	case policy.RouteImage:
		safe := t.SafeMinConfidence
		out.SafeMinConfidence = &safe
	}
	return out
}

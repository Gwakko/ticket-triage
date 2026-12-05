package httpapi

import (
	"context"
	"errors"

	"github.com/Gwakko/ticket-triage/internal/adapter/httpapi/gen"
	"github.com/Gwakko/ticket-triage/internal/usecase/getrouting"
	"github.com/Gwakko/ticket-triage/internal/usecase/routing"
)

// RoutingReader is the getrouting use case as seen by the HTTP adapter.
type RoutingReader interface {
	Execute(ctx context.Context, in getrouting.Input) (getrouting.Output, error)
}

// GetRouting handles GET /v1/routing (04 section 2.10). There is no operation that changes routes.
// The response is built field by field from the use case view, which has no secret fields.
func (s server) GetRouting(ctx context.Context, _ gen.GetRoutingRequestObject) (gen.GetRoutingResponseObject, error) {
	if s.getRouting == nil {
		return nil, errNotImplemented
	}
	actor, ok := ActorFrom(ctx)
	if !ok {
		return nil, errors.New("get routing: no actor in context")
	}
	out, err := s.getRouting.Execute(ctx, getrouting.Input{Actor: actor})
	if err != nil {
		return nil, err
	}
	resp := gen.Routing{
		Source: gen.RoutingSource(out.Source), RoutingVersion: out.RoutingVersion, RoutingSha256: out.RoutingSHA256,
		PolicyVersion: out.PolicyVersion, LoadedAt: out.LoadedAt,
		RoutingVersionsInUse: make([]gen.RoutingVersionInUse, len(out.RoutingVersionsInUse)),
	}
	for i, v := range out.RoutingVersionsInUse {
		resp.RoutingVersionsInUse[i] = gen.RoutingVersionInUse{RoutingVersion: v.RoutingVersion, Calls24h: int64(v.Calls24h), LastCallAt: v.LastCallAt}
	}
	for _, st := range out.Stages {
		var stage *gen.RoutingStage
		if st.On {
			chain := make([]gen.RoutingRoute, len(st.Chain))
			for i, r := range st.Chain {
				chain[i] = routeDTO(r)
			}
			stage = &gen.RoutingStage{Chain: chain}
		}
		switch st.Name {
		case routing.StageTicketClassify:
			resp.Stages.TicketClassify = stage
		case routing.StageTicketEscalate:
			resp.Stages.TicketEscalate = stage
		case routing.StageImageAnalyze:
			resp.Stages.ImageAnalyze = stage
		case routing.StageImageEscalate:
			resp.Stages.ImageEscalate = stage
		case routing.StageImageAdultCheck:
			resp.Stages.ImageAdultCheck = stage
		}
	}
	return gen.GetRouting200JSONResponse(resp), nil
}

func routeDTO(r getrouting.Route) gen.RoutingRoute {
	out := gen.RoutingRoute{
		RouteId: r.RouteID, Provider: r.Provider, Adapter: r.Adapter, Model: r.Model,
		Capabilities: make([]gen.RoutingRouteCapabilities, len(r.Capabilities)),
		Params:       gen.RoutingParams{Effort: r.Params.Effort, MaxTokens: r.Params.MaxTokens, Temperature: r.Params.Temperature},
		TimeoutMs:    r.Timeout.Milliseconds(), Retries: r.Retries, TokenBudget: r.TokenBudget, MaxInflight: r.MaxInflight,
	}
	for i, c := range r.Capabilities {
		out.Capabilities[i] = gen.RoutingRouteCapabilities(c)
	}
	if t := r.Thresholds; t != nil {
		th := &gen.RoutingThresholds{Calibration: t.Calibration, AutoAllowed: t.AutoAllowed, SafeMinConfidence: t.SafeMinConfidence}
		if t.Auto != nil {
			th.Auto = &gen.RoutingConfidence{Category: t.Auto.Category, Action: t.Auto.Action, Importance: t.Auto.Importance}
		}
		if t.Approval != nil {
			th.Approval = &gen.RoutingConfidence{Category: t.Approval.Category, Action: t.Approval.Action, Importance: t.Approval.Importance}
		}
		out.Thresholds = th
	}
	return out
}

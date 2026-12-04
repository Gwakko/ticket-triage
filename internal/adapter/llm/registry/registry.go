// Package registry is the generic holder of ready analyzers by route id. It implements
// port.AnalyzerRegistry and knows nothing about providers: the composition root creates the
// analyzers (adapter, resilient decorator) and hands them over through the port interfaces
// (03 section 6, "Assembly", step 4).
package registry

import (
	"fmt"
	"slices"

	"github.com/Gwakko/ticket-triage/internal/domain/resultmeta"
	"github.com/Gwakko/ticket-triage/internal/usecase/port"
)

// Entry is the analyzers of one route. A nil analyzer means the route does not have the capability.
type Entry struct {
	Route resultmeta.RouteID
	Text  port.TextAnalyzer
	Image port.ImageAnalyzer
}

// Registry implements port.AnalyzerRegistry over an immutable set of entries.
type Registry struct {
	entries map[resultmeta.RouteID]Entry
}

var _ port.AnalyzerRegistry = (*Registry)(nil)

// New builds a registry. A route listed twice, an invalid route id and an entry with no analyzer
// at all are programming errors of the composition root and are rejected.
func New(entries []Entry) (*Registry, error) {
	r := &Registry{entries: make(map[resultmeta.RouteID]Entry, len(entries))}
	for i, e := range entries {
		if !e.Route.Valid() {
			return nil, fmt.Errorf("registry entry %d: invalid route id %q", i, e.Route)
		}
		if e.Text == nil && e.Image == nil {
			return nil, fmt.Errorf("registry entry %q: no analyzer", e.Route)
		}
		if _, dup := r.entries[e.Route]; dup {
			return nil, fmt.Errorf("registry entry %q: duplicate route", e.Route)
		}
		r.entries[e.Route] = e
	}
	return r, nil
}

// Text returns the text analyzer of the route: ErrRouteNotFound when the route is not registered,
// ErrCapabilityUnsupported when it has no text analyzer.
func (r *Registry) Text(route resultmeta.RouteID) (port.TextAnalyzer, error) {
	e, ok := r.entries[route]
	if !ok {
		return nil, fmt.Errorf("route %q: %w", route, port.ErrRouteNotFound)
	}
	if e.Text == nil {
		return nil, fmt.Errorf("route %q has no text analyzer: %w", route, port.ErrCapabilityUnsupported)
	}
	return e.Text, nil
}

// Image returns the image analyzer of the route: ErrRouteNotFound when the route is not
// registered, ErrCapabilityUnsupported when it has no image analyzer.
func (r *Registry) Image(route resultmeta.RouteID) (port.ImageAnalyzer, error) {
	e, ok := r.entries[route]
	if !ok {
		return nil, fmt.Errorf("route %q: %w", route, port.ErrRouteNotFound)
	}
	if e.Image == nil {
		return nil, fmt.Errorf("route %q has no image analyzer: %w", route, port.ErrCapabilityUnsupported)
	}
	return e.Image, nil
}

// Routes returns the registered route ids in sorted order.
func (r *Registry) Routes() []resultmeta.RouteID {
	out := make([]resultmeta.RouteID, 0, len(r.entries))
	for id := range r.entries {
		out = append(out, id)
	}
	slices.Sort(out)
	return out
}

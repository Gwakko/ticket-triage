package resilient

import (
	"context"

	"github.com/Gwakko/ticket-triage/internal/usecase/port"
	"github.com/Gwakko/ticket-triage/internal/usecase/routing"
)

// semaphore limits concurrent calls. A nil semaphore is unlimited.
type semaphore chan struct{}

func newSemaphore(n int) semaphore {
	if n <= 0 {
		return nil
	}
	return make(semaphore, n)
}

// acquire waits for a slot; the wait ends with the context.
func (s semaphore) acquire(ctx context.Context) error {
	if s == nil {
		return nil
	}
	select {
	case s <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s semaphore) release() {
	if s != nil {
		<-s
	}
}

func (s semaphore) inFlight() int { return len(s) }

// ProviderGuard is the breaker and the semaphore of one provider instance, shared by all of its
// routes (03 section 6.3). Create one per provider instance and pass it to every route of it.
type ProviderGuard struct {
	name string
	br   *breaker
	sem  semaphore
}

// NewProviderGuard builds the guard from the provider's routing settings (breaker, max_inflight).
func NewProviderGuard(p routing.Provider, clock port.Clock) *ProviderGuard {
	return &ProviderGuard{name: p.Name, br: newBreaker(p.Breaker, clock), sem: newSemaphore(p.MaxInflight)}
}

// Name returns the provider instance name.
func (g *ProviderGuard) Name() string { return g.name }

// State returns the breaker state.
func (g *ProviderGuard) State() BreakerState { return g.br.current() }

// InFlight returns the number of calls holding the provider semaphore.
func (g *ProviderGuard) InFlight() int { return g.sem.inFlight() }

// RouteGuard is the breaker, the semaphore and the limits of one route.
type RouteGuard struct {
	route routing.Route
	br    *breaker
	sem   semaphore
}

// NewRouteGuard builds the guard of a route. The breaker settings of the route replace the
// provider's; a route without its own inherits them (03 section 6.3).
func NewRouteGuard(r routing.Route, p routing.Provider, clock port.Clock) *RouteGuard {
	cfg := p.Breaker
	if r.Breaker != nil {
		cfg = *r.Breaker
	}
	return &RouteGuard{route: r, br: newBreaker(cfg, clock), sem: newSemaphore(r.MaxInflight)}
}

// Route returns the route the guard was built for.
func (g *RouteGuard) Route() routing.Route { return g.route }

// State returns the breaker state.
func (g *RouteGuard) State() BreakerState { return g.br.current() }

// InFlight returns the number of calls holding the route semaphore.
func (g *RouteGuard) InFlight() int { return g.sem.inFlight() }

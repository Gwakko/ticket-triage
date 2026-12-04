package resilient

import (
	"sync"
	"time"

	"github.com/Gwakko/ticket-triage/internal/usecase/port"
	"github.com/Gwakko/ticket-triage/internal/usecase/routing"
)

// BreakerState is the state of a circuit breaker (03 section 6.3).
type BreakerState string

// Breaker states.
const (
	StateClosed   BreakerState = "closed"
	StateOpen     BreakerState = "open"
	StateHalfOpen BreakerState = "half_open"
)

// Defaults used when a setting of routing.Breaker is zero.
const (
	defaultFailures = 5
	defaultOpen     = 30 * time.Second
	defaultOpenMax  = 5 * time.Minute
)

// result is what an attempt tells its breaker.
type result int

const (
	// resultSuccess: the provider answered (any stop reason).
	resultSuccess result = iota
	// resultFailure: an error that counts at this breaker's level.
	resultFailure
	// resultNeutral: an error that counts at no level of this breaker (429, 400, ...). It leaves
	// counters alone, but a half-open probe that ends this way proves connectivity.
	resultNeutral
	// resultAbandoned: the attempt ended without a verdict (context cancelled); a probe is released.
	resultAbandoned
)

// breaker is one circuit breaker. Both levels (provider, route) use the same machine.
type breaker struct {
	cfg   routing.Breaker
	clock port.Clock

	mu        sync.Mutex
	state     BreakerState
	failures  int
	curOpen   time.Duration
	openUntil time.Time
	probing   bool
}

func newBreaker(cfg routing.Breaker, clock port.Clock) *breaker {
	if cfg.Failures <= 0 {
		cfg.Failures = defaultFailures
	}
	if cfg.Open <= 0 {
		cfg.Open = defaultOpen
	}
	if cfg.OpenMax < cfg.Open {
		cfg.OpenMax = max(cfg.Open, defaultOpenMax)
	}
	return &breaker{cfg: cfg, clock: clock, state: StateClosed, curOpen: cfg.Open}
}

// acquire asks for permission to make an attempt. probe is true when the attempt is the single
// half-open trial. When denied, retryAt says when to come back.
func (b *breaker) acquire() (probe bool, retryAt time.Time, ok bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := b.clock.Now()
	if b.state == StateOpen {
		if now.Before(b.openUntil) {
			return false, b.openUntil, false
		}
		b.state = StateHalfOpen
		b.probing = false
	}
	switch b.state {
	case StateHalfOpen:
		if b.probing {
			return false, now, false
		}
		b.probing = true
		return true, time.Time{}, true
	default:
		return false, time.Time{}, true
	}
}

// report records the verdict of an attempt that acquire allowed.
func (b *breaker) report(probe bool, res result) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if probe {
		b.probing = false
		if b.state != StateHalfOpen {
			return
		}
		switch res {
		case resultSuccess, resultNeutral:
			b.state = StateClosed
			b.failures = 0
			b.curOpen = b.cfg.Open
		case resultFailure:
			b.curOpen = min(b.curOpen*2, b.cfg.OpenMax)
			b.trip()
		case resultAbandoned:
		}
		return
	}
	// A result that arrives while the breaker is not closed belongs to an attempt that started
	// before it opened; it must not move the machine.
	if b.state != StateClosed {
		return
	}
	switch res {
	case resultSuccess:
		b.failures = 0
	case resultFailure:
		b.failures++
		if b.failures >= b.cfg.Failures {
			b.curOpen = b.cfg.Open
			b.trip()
		}
	case resultNeutral, resultAbandoned:
	}
}

func (b *breaker) trip() {
	b.state = StateOpen
	b.failures = 0
	b.openUntil = b.clock.Now().Add(b.curOpen)
}

// current returns the state at the clock's now without changing it (an expired open shows as
// half_open, which is what the next attempt would find).
func (b *breaker) current() BreakerState {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.state == StateOpen && !b.clock.Now().Before(b.openUntil) {
		return StateHalfOpen
	}
	return b.state
}

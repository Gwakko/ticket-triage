package port

import (
	"sync"
	"time"

	"github.com/Gwakko/ticket-triage/internal/domain/resultmeta"
)

// CallOutcome is the outcome of one attempt, as stored in llm_calls.outcome (01 section 3). The
// transport decorator reports the outcomes it can know; invalid_output and budget_exceeded belong
// to the use case, which validates the answer and owns the ticket budget.
type CallOutcome string

// Outcomes reported by the transport decorator.
const (
	OutcomeOK                    CallOutcome = "ok"
	OutcomeRefusal               CallOutcome = "refusal"
	OutcomeMaxTokens             CallOutcome = "max_tokens"
	OutcomeTimeout               CallOutcome = "timeout"
	OutcomeRateLimited           CallOutcome = "rate_limited"
	OutcomeOverloaded            CallOutcome = "overloaded"
	OutcomeServerError           CallOutcome = "server_error"
	OutcomeClientError           CallOutcome = "client_error"
	OutcomeAuthError             CallOutcome = "auth_error"
	OutcomeNetworkError          CallOutcome = "network_error"
	OutcomeCircuitOpen           CallOutcome = "circuit_open"
	OutcomeRouteBudgetExceeded   CallOutcome = "route_budget_exceeded"
	OutcomeCapabilityUnsupported CallOutcome = "capability_unsupported"
)

// CallEvent describes one attempt inside a call (03 section 6.2: every attempt is one llm_calls row).
type CallEvent struct {
	Route    resultmeta.RouteID
	Provider string
	Model    string
	// Attempt is the 1-based number of the attempt inside the call.
	Attempt int
	Outcome CallOutcome
	// Scope is the breaker that refused the attempt (circuit_open only).
	Scope             Scope
	HTTPStatus        int
	StartedAt         time.Time
	Duration          time.Duration
	Usage             Usage
	StopReason        StopReason
	ModelID           string
	ProviderRequestID string
}

// CallLog collects the events of one call. It is safe for concurrent use.
type CallLog struct {
	mu     sync.Mutex
	events []CallEvent
}

// Add appends an event.
func (l *CallLog) Add(e CallEvent) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.events = append(l.events, e)
}

// Events returns a copy of the events in the order they happened.
func (l *CallLog) Events() []CallEvent {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]CallEvent(nil), l.events...)
}

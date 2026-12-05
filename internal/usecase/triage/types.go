package triage

import (
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/Gwakko/ticket-triage/internal/domain/classification"
	"github.com/Gwakko/ticket-triage/internal/domain/resultmeta"
	"github.com/Gwakko/ticket-triage/internal/usecase/port"
	"github.com/Gwakko/ticket-triage/internal/usecase/routing"
)

// FailureCode is the reason a step produced no result (02 section 1, FailureCode). The values are
// the strings of domain/policy; the policy package (M5) maps them one to one.
type FailureCode string

// Failure codes a step can end with. llm_unavailable and processing_* are decided by the job
// (retries exhausted), not by this package.
const (
	FailureRequestRejected FailureCode = "llm_request_rejected"
	FailureInvalidOutput   FailureCode = "llm_invalid_output"
	FailureRefusal         FailureCode = "llm_refusal"
	FailureTokenBudget     FailureCode = "token_budget_exceeded"
)

// Outcomes of an attempt that only the use case knows (the transport outcomes are port.Outcome*).
const (
	OutcomeInvalidOutput  port.CallOutcome = "invalid_output"
	OutcomeBudgetExceeded port.CallOutcome = "budget_exceeded"
)

// Step names of llm_calls.step.
const (
	StepClassify   = "classify"
	StepImage      = "image"
	StepAdultCheck = "adult_check"
)

// CallRecord is one llm_calls row (01 section 3) before storage: one per attempt made inside a
// call, plus one for every route skipped without a network call. It never holds content.
type CallRecord struct {
	TicketID uuid.UUID
	// AttachmentID is set for the image steps.
	AttachmentID *uuid.UUID
	Step         string
	Stage        routing.Stage
	// Tier is the tier of the step result, also for the next candidate taken from the escalation
	// stage (03 section 6.4).
	Tier           resultmeta.Tier
	Provider       string
	RouteID        resultmeta.RouteID
	RoutingVersion string
	FallbackDepth  int
	ModelID        string
	PromptVersion  string
	// StepAttempt is the number of the attempt with an answer within the step (1 to 3).
	StepAttempt int
	// CallAttempt is the number of the attempt inside the call (retries of 03 section 6.2).
	CallAttempt       int
	Outcome           port.CallOutcome
	Scope             port.Scope
	HTTPStatus        int
	Usage             port.Usage
	StartedAt         time.Time
	Latency           time.Duration
	ProviderRequestID string
}

// RetryError asks the job to be retried: the step cannot be completed now (03 section 5.3).
type RetryError struct {
	// Counted is true when the attempt counts against the job's attempts (providers unavailable,
	// authentication errors) and false when every route was skipped because of open breakers.
	Counted bool
	// RetryAt is the earliest time any open breaker of the chain closes; zero when Counted.
	RetryAt time.Time
	// Stage is the stage whose chain was exhausted.
	Stage routing.Stage
}

// Error implements error.
func (e *RetryError) Error() string {
	if e.Counted {
		return fmt.Sprintf("stage %s: no route available, retry the job", e.Stage)
	}
	return fmt.Sprintf("stage %s: all routes skipped by open breakers, retry at %s", e.Stage, e.RetryAt.UTC().Format(time.RFC3339))
}

// ErrCancelled is returned when the context ended during the step; nothing is recorded for the
// interrupted attempt (03 section 6.10, cancelled stops the step).
var ErrCancelled = errors.New("triage step cancelled")

// ClassifyResult is what the classification step hands to the caller. On a RetryError or another
// error the Calls made so far are still filled so that the caller can store them.
type ClassifyResult struct {
	// Fast is the result of ticket_classify (or a stored one); nil when Failure is set.
	Fast *classification.Classification
	// Strong is the result of ticket_escalate when escalation was decided and succeeded.
	Strong *classification.Classification
	// Failure is the ClassifyFailure when no classification was obtained.
	Failure FailureCode
	// EscalationFailed: escalation was decided but the strong tier gave no valid answer.
	EscalationFailed bool
	// TextTruncated: the text sent to the model was cut (03 section 4.3).
	TextTruncated bool
	// InjectionGroups are the groups of the heuristic that matched the original text.
	InjectionGroups []string
	// Calls are the llm_calls rows in the order they happened.
	Calls []CallRecord
}

// InjectionHeuristic reports whether the local heuristic matched (policy fact InjectionHeuristic).
func (r ClassifyResult) InjectionHeuristic() bool { return len(r.InjectionGroups) > 0 }

// TokenBudget is the in-memory port.BudgetMeter of one ticket run.
type TokenBudget struct {
	mu    sync.Mutex
	limit int
	used  int
}

var _ port.BudgetMeter = (*TokenBudget)(nil)

// NewTokenBudget creates a meter with the limit (TT_TOKEN_BUDGET_PER_TICKET) and the tokens
// already used by earlier runs of the ticket.
func NewTokenBudget(limit, used int) *TokenBudget { return &TokenBudget{limit: limit, used: used} }

// Allow implements port.BudgetMeter.
func (b *TokenBudget) Allow(estimate int) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.used+estimate <= b.limit
}

// Spend implements port.BudgetMeter.
func (b *TokenBudget) Spend(tokens int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.used += tokens
}

// Used implements port.BudgetMeter.
func (b *TokenBudget) Used() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.used
}

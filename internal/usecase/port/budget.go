package port

// BudgetMeter is the token budget of one ticket (03 section 6.5, TT_TOKEN_BUDGET_PER_TICKET). One
// meter belongs to one processing run of one ticket and is created with the tokens already spent by
// earlier runs (the sum of llm_calls of the ticket). It is safe for concurrent use.
type BudgetMeter interface {
	// Allow reports whether an attempt with the estimated tokens fits: used + estimate <= limit.
	Allow(estimate int) bool
	// Spend adds the actual tokens (input + output) of a finished attempt. The result of an attempt
	// that overshoots the budget is still used; only the next attempts are refused.
	Spend(tokens int)
	// Used returns the tokens spent so far.
	Used() int
}

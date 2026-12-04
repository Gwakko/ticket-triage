// Package triage holds the LLM steps of the ticket pipeline: the classification step with its
// attempt sequence, route fallback and token budget (classify.go, sequence.go). Text preparation
// and message assembly are pure functions in the subpackage prepare; the response validation of
// 01 section 7 is in the subpackage validate. Persistence is not here: the caller (processticket)
// stores the results and the llm_calls rows reported in ClassifyResult.Calls.
package triage

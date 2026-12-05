package config

import "time"

// LoadEval reads the settings of the eval harness from the process environment. The harness needs
// no database, blob directory or API keys, so none of those variables is required; the values
// that shape the pipeline (text limit, token budget, job attempts, image edge) have the same names
// and defaults as in the worker.
func LoadEval() (Config, error) { return LoadEvalFrom(environ()) }

// LoadEvalFrom is LoadEval over the given variables.
func LoadEvalFrom(env map[string]string) (Config, error) {
	r := reader{env: env}
	c := Config{
		PolicyFile:  r.str("TT_POLICY_FILE", "config/policy.json"),
		RoutingFile: r.str("TT_ROUTING_FILE", "config/routing.fake.json"),

		LLMVerifyModels: r.enum("TT_LLM_VERIFY_MODELS", VerifyWarn, VerifyOff, VerifyWarn, VerifyStrict),
		LLMMaxTextRunes: r.positiveInt("TT_LLM_MAX_TEXT_RUNES", 12000),

		JobMaxAttempts:       r.positiveInt("TT_JOB_MAX_ATTEMPTS", 5),
		TicketMaxProcessing:  r.duration("TT_TICKET_MAX_PROCESSING", 2*time.Hour),
		TokenBudgetPerTicket: r.positiveInt("TT_TOKEN_BUDGET_PER_TICKET", 100000),
		ImageMaxLongEdge:     r.positiveInt("TT_IMAGE_MAX_LONG_EDGE", 1568),

		LogFormat: r.enum("TT_LOG_FORMAT", LogFormatJSON, LogFormatJSON, LogFormatText),
	}
	level, err := parseLevel(r.str("TT_LOG_LEVEL", "warn"))
	if err != nil {
		r.fail("TT_LOG_LEVEL", err.Error())
	}
	c.LogLevel = level
	if err := r.err(); err != nil {
		return Config{}, err
	}
	return c, nil
}

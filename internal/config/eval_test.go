package config_test

import (
	"log/slog"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/Gwakko/ticket-triage/internal/config"
)

func TestLoadEvalFrom_NeedsNoDatabaseOrKeys(t *testing.T) {
	c, err := config.LoadEvalFrom(map[string]string{})

	require.NoError(t, err)
	require.Equal(t, "config/policy.json", c.PolicyFile)
	require.Equal(t, 12000, c.LLMMaxTextRunes)
	require.Equal(t, 5, c.JobMaxAttempts)
	require.Equal(t, 2*time.Hour, c.TicketMaxProcessing)
	require.Equal(t, 100000, c.TokenBudgetPerTicket)
	require.Equal(t, 1568, c.ImageMaxLongEdge)
	require.Equal(t, slog.LevelWarn, c.LogLevel)
}

func TestLoadEvalFrom_ReadsOverridesAndNamesBadVariables(t *testing.T) {
	c, err := config.LoadEvalFrom(map[string]string{"TT_JOB_MAX_ATTEMPTS": "3", "TT_LOG_LEVEL": "debug"})
	require.NoError(t, err)
	require.Equal(t, 3, c.JobMaxAttempts)
	require.Equal(t, slog.LevelDebug, c.LogLevel)

	_, err = config.LoadEvalFrom(map[string]string{"TT_JOB_MAX_ATTEMPTS": "zero", "TT_LLM_VERIFY_MODELS": "sometimes"})
	require.ErrorContains(t, err, "TT_JOB_MAX_ATTEMPTS")
	require.ErrorContains(t, err, "TT_LLM_VERIFY_MODELS")
}

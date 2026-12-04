package config_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Gwakko/ticket-triage/internal/config"
)

func TestEnvSecrets(t *testing.T) {
	t.Setenv("TT_TEST_SECRET_API_KEY", "value")
	v, ok := config.EnvSecrets("TT_TEST_SECRET_API_KEY")
	require.True(t, ok)
	require.Equal(t, "value", v)

	_, ok = config.EnvSecrets("TT_TEST_SECRET_UNSET_API_KEY")
	require.False(t, ok)
}

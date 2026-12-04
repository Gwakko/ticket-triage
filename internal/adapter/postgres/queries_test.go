package postgres_test

import (
	"os"
	"path/filepath"
	"regexp"
	"testing"

	"github.com/stretchr/testify/require"
)

// 03_pipeline_and_failures.md: all time comparisons use a parameter from the Clock port, never the
// database clock. The job queries are the ones that decide on time, but the rule holds for all.
func TestQueries_NeverReadTheDatabaseClock(t *testing.T) {
	files, err := filepath.Glob("queries/*.sql")
	require.NoError(t, err)
	require.NotEmpty(t, files)

	clockFn := regexp.MustCompile(`(?i)\b(now|clock_timestamp|statement_timestamp|transaction_timestamp|current_timestamp|localtimestamp)\b\s*\(|\bcurrent_timestamp\b`)
	for _, f := range files {
		sql, err := os.ReadFile(f)
		require.NoError(t, err)
		require.Falsef(t, clockFn.Match(sql), "%s reads the database clock; pass the time as a parameter", f)
	}
}

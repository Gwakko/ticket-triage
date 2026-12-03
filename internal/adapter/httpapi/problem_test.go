package httpapi_test

import (
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Gwakko/ticket-triage/internal/adapter/httpapi"
)

// specErrorTable parses the error table of docs/spec/04_api.md section 3: code -> HTTP status.
func specErrorTable(t *testing.T) map[string]int {
	t.Helper()
	raw, err := os.ReadFile("../../../docs/spec/04_api.md")
	require.NoError(t, err)
	text := string(raw)
	start := strings.Index(text, "## 3. ")
	end := strings.Index(text, "## 4. ")
	require.Greater(t, start, 0)
	require.Greater(t, end, start)

	codeRe := regexp.MustCompile("`([a-z_]+)`")
	table := map[string]int{}
	for _, line := range strings.Split(text[start:end], "\n") {
		cells := strings.Split(line, "|")
		if len(cells) < 4 {
			continue
		}
		status, err := strconv.Atoi(strings.TrimSpace(cells[2]))
		if err != nil {
			continue // header, separator or a row that is not an error row
		}
		for _, m := range codeRe.FindAllStringSubmatch(cells[1], -1) {
			table[m[1]] = status
		}
	}
	return table
}

func TestCodes_AreExactlyTheSpecTable(t *testing.T) {
	want := specErrorTable(t)
	require.NotEmpty(t, want)

	got := map[string]int{}
	for _, c := range httpapi.Codes() {
		got[string(c)] = c.Status()
	}
	require.Equal(t, want, got)
}

func TestCode_UnknownCodeIs500(t *testing.T) {
	require.Equal(t, 500, httpapi.Code("no_such_code").Status())
}

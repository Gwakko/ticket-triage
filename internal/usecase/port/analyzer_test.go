package port_test

import (
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/Gwakko/ticket-triage/internal/usecase/port"
)

func TestLLMError_ErrorsAsAndUnwrap(t *testing.T) {
	cause := errors.New("connection reset")
	err := fmt.Errorf("analyze: %w", &port.LLMError{
		Kind: port.KindNetworkError, Scope: port.ScopeProvider, Err: cause,
	})

	var le *port.LLMError
	require.ErrorAs(t, err, &le)
	require.Equal(t, port.KindNetworkError, le.Kind)
	require.Equal(t, port.ScopeProvider, le.Scope)
	require.ErrorIs(t, err, cause)
	require.Equal(t, "llm error: network_error", le.Error())
}

func TestLLMError_MessageHasStatusAndNoCause(t *testing.T) {
	le := &port.LLMError{Kind: port.KindRateLimited, HTTPStatus: 429, RetryAfter: 3 * time.Second, Err: errors.New("secret detail")}
	require.Equal(t, "llm error: rate_limited (http 429)", le.Error())
}

func TestErrCircuitOpen_ErrorsAs(t *testing.T) {
	at := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)
	err := fmt.Errorf("call: %w", port.ErrCircuitOpen{Scope: port.ScopeRoute, RetryAt: at})

	var co port.ErrCircuitOpen
	require.ErrorAs(t, err, &co)
	require.Equal(t, port.ScopeRoute, co.Scope)
	require.Equal(t, at, co.RetryAt)
	require.Contains(t, co.Error(), "route scope")
	require.Contains(t, co.Error(), "2026-12-04T10:00:00Z")
}

func TestSentinelErrorsAreDistinct(t *testing.T) {
	require.NotErrorIs(t, port.ErrRouteNotFound, port.ErrCapabilityUnsupported)
	require.NotErrorIs(t, port.ErrCapabilityUnsupported, port.ErrRouteBudgetExceeded)
	require.ErrorIs(t, fmt.Errorf("x: %w", port.ErrRouteNotFound), port.ErrRouteNotFound)
}

func TestLLMErrorKind_Valid(t *testing.T) {
	for _, k := range []port.LLMErrorKind{port.KindTimeout, port.KindNetworkError, port.KindRateLimited,
		port.KindServerError, port.KindOverloaded, port.KindAuthError, port.KindClientError,
		port.KindCapabilityUnsupported, port.KindRouteBudgetExceeded, port.KindCancelled} {
		require.True(t, k.Valid(), string(k))
	}
	require.False(t, port.LLMErrorKind("").Valid())
	require.False(t, port.LLMErrorKind("teapot").Valid())
}

// The analyzer ports must not mention provider SDKs or provider and model names (00 section 5.1).
func TestAnalyzerPorts_NoSDKTypesOrProviderNames(t *testing.T) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "analyzer.go", nil, parser.ParseComments)
	require.NoError(t, err)

	for _, imp := range f.Imports {
		path, err := strconv.Unquote(imp.Path.Value)
		require.NoError(t, err)
		if strings.Contains(path, ".") && !strings.HasPrefix(path, "github.com/Gwakko/ticket-triage/") &&
			path != "github.com/google/uuid" {
			t.Errorf("unexpected third-party import %s", path)
		}
		require.NotContains(t, path, "/adapter/", "port must not import adapters")
	}

	names := regexp.MustCompile(`(?i)anthropic|openai|claude|gemini|haiku|sonnet|opus|gpt-|llama|mistral`)
	ast.Inspect(f, func(n ast.Node) bool {
		switch v := n.(type) {
		case *ast.Ident:
			if names.MatchString(v.Name) {
				t.Errorf("identifier %q names a provider or model", v.Name)
			}
		case *ast.BasicLit:
			if names.MatchString(v.Value) {
				t.Errorf("literal %s names a provider or model", v.Value)
			}
		}
		return true
	})
	for _, cg := range f.Comments {
		if m := names.FindString(cg.Text()); m != "" {
			t.Errorf("comment mentions %q", m)
		}
	}
}

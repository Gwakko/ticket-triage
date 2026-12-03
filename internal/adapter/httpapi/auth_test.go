package httpapi_test

import (
	"crypto/sha256"
	"go/ast"
	"go/parser"
	"go/token"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Gwakko/ticket-triage/internal/adapter/httpapi"
	"github.com/Gwakko/ticket-triage/internal/usecase/port"
)

func TestAuthenticator_MatchesOnlyTheExactToken(t *testing.T) {
	a := httpapi.NewAuthenticator(testKeys())

	actor, ok := a.Authenticate(intakeToken)
	require.True(t, ok)
	require.Equal(t, port.Actor{KeyName: "svc-intake", Role: port.RoleIntake}, actor)

	actor, ok = a.Authenticate(reviewerToken)
	require.True(t, ok)
	require.Equal(t, port.Actor{KeyName: "svc-reviewer", Role: port.RoleReviewer}, actor)

	for _, bad := range []string{"", intakeToken + "x", intakeToken[:len(intakeToken)-1], "TEST-INTAKE-TOKEN"} {
		_, ok := a.Authenticate(bad)
		require.False(t, ok, "token %q must not authenticate", bad)
	}
}

func TestAuthenticator_HashDifferingInOneByteDoesNotMatch(t *testing.T) {
	key := httpapi.APIKey{Name: "k", Role: port.RoleIntake, SHA256: sha256.Sum256([]byte("secret"))}
	key.SHA256[31] ^= 0x01
	_, ok := httpapi.NewAuthenticator([]httpapi.APIKey{key}).Authenticate("secret")
	require.False(t, ok)
}

func TestAuthenticator_NoKeysAuthenticatesNobody(t *testing.T) {
	_, ok := httpapi.NewAuthenticator(nil).Authenticate("anything")
	require.False(t, ok)
}

func TestAuthenticator_DoesNotKeepTheCallersSlice(t *testing.T) {
	keys := testKeys()
	a := httpapi.NewAuthenticator(keys)
	keys[0].SHA256 = sha256.Sum256([]byte("changed"))
	_, ok := a.Authenticate(intakeToken)
	require.True(t, ok)
}

// The comparison must be constant time: the token hash is compared with crypto/subtle and never
// with ==, bytes.Equal or strings comparisons. Timing cannot be asserted in a unit test, so this
// checks the source of auth.go for the property.
func TestAuth_ComparesHashesWithCryptoSubtleOnly(t *testing.T) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "auth.go", nil, 0)
	require.NoError(t, err)

	imports := map[string]bool{}
	for _, imp := range f.Imports {
		p, err := strconv.Unquote(imp.Path.Value)
		require.NoError(t, err)
		imports[p] = true
	}
	require.True(t, imports["crypto/subtle"], "auth.go must use crypto/subtle")
	require.False(t, imports["bytes"], "auth.go must not compare hashes with package bytes")

	usesConstantTime := false
	ast.Inspect(f, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.SelectorExpr:
			if id, ok := x.X.(*ast.Ident); ok && id.Name == "subtle" && x.Sel.Name == "ConstantTimeCompare" {
				usesConstantTime = true
			}
		case *ast.BinaryExpr:
			if x.Op == token.EQL {
				if sel, ok := x.X.(*ast.SelectorExpr); ok && sel.Sel.Name == "SHA256" {
					t.Errorf("hash compared with == at %s", fset.Position(x.Pos()))
				}
			}
		}
		return true
	})
	require.True(t, usesConstantTime)
}

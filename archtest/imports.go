package archtest

import (
	"go/ast"
	"go/token"
	"strconv"
	"strings"
)

// domainStdlib is the standard library surface allowed in internal/domain (00 section 5).
// unicode/utf8 is allowed with unicode: lengths are counted in runes.
var domainStdlib = map[string]bool{
	"errors": true, "fmt": true, "strings": true, "unicode": true, "unicode/utf8": true,
	"time": true, "slices": true, "maps": true, "math": true,
	"crypto/sha256": true, "encoding/hex": true,
}

const uuidPath = "github.com/google/uuid"

// ioPackages are the standard packages that perform or describe input and output.
var ioPackages = map[string]bool{
	"os": true, "io": true, "io/fs": true, "io/ioutil": true, "bufio": true, "net": true,
	"net/http": true, "database/sql": true, "os/exec": true, "syscall": true,
	"path/filepath": true, "log": true, "log/slog": true, "embed": true,
}

// providerSDKs maps the import prefix of a provider SDK to the only package that may import it.
var providerSDKs = []struct{ prefix, owner string }{
	{"github.com/anthropics/anthropic-sdk-go", "internal/adapter/llm/anthropic"},
	{"github.com/openai/openai-go", "internal/adapter/llm/openaicompat"},
	{"github.com/sashabaranov/go-openai", "internal/adapter/llm/openaicompat"},
}

func checkImports(s source) []Violation {
	if s.isTest {
		return nil
	}
	var out []Violation
	for _, imp := range s.imports() {
		internal, isInternal := s.internalPath(imp.path)
		add := func(rule, format string, args ...any) {
			out = append(out, Violation{Rule: rule, File: s.rel, Line: imp.line, Msg: sprintf(format, args...)})
		}
		switch {
		case under(s.pkg, "internal/domain"):
			switch {
			case isInternal:
				if !under(internal, "internal/domain") {
					add(RuleDomainImports, "domain must not import %s", internal)
				}
			case isStdlib(imp.path):
				if !domainStdlib[imp.path] {
					add(RuleDomainImports, "domain must not import the standard package %q", imp.path)
				}
			case imp.path != uuidPath:
				add(RuleDomainImports, "domain must not import %q", imp.path)
			}

		case s.pkg == "internal/usecase/routing":
			switch {
			case imp.path == "context":
				add(RuleRoutingPure, "usecase/routing must not import context")
			case ioPackages[imp.path]:
				add(RuleRoutingPure, "usecase/routing must not do input or output (%q)", imp.path)
			case isInternal && !under(internal, "internal/domain"):
				add(RuleRoutingPure, "usecase/routing may import only domain, not %s", internal)
			case !isInternal && !isStdlib(imp.path):
				add(RuleRoutingPure, "usecase/routing may import only the standard library and domain, not %q", imp.path)
			}

		case under(s.pkg, "internal/usecase"):
			if isInternal && (under(internal, "internal/adapter") || under(internal, "internal/config") ||
				under(internal, "internal/app") || under(internal, "cmd")) {
				add(RuleUsecaseImports, "usecase must not import %s", internal)
			}
			if sdk, ok := sdkOf(imp.path); ok {
				add(RuleUsecaseImports, "usecase must not import the provider SDK %q", sdk)
			}

		case under(s.pkg, "internal/adapter"):
			if isInternal {
				switch {
				case under(internal, "internal/config") || under(internal, "internal/app") || under(internal, "cmd"):
					add(RuleAdapterImports, "adapter must not import %s", internal)
				case under(internal, "internal/adapter"):
					if !adapterImportAllowed(s.pkg, internal) {
						add(RuleAdapterImports, "adapter %s must not import adapter %s", adapterUnit(s.pkg), adapterUnit(internal))
					}
				}
			}
			if s.pkg == "internal/adapter/llm/registry" || s.pkg == "internal/adapter/llm/resilient" ||
				under(s.pkg, "internal/adapter/llm/registry") || under(s.pkg, "internal/adapter/llm/resilient") {
				if isInternal && under(internal, "internal/adapter/llm") && !isSharedLLM(internal) {
					add(RuleRegistryResilent, "%s must not import the provider adapter %s", adapterUnit(s.pkg), adapterUnit(internal))
				}
			}

		case under(s.pkg, "internal/config"):
			if isInternal && !configImportAllowed(internal) {
				add(RuleConfigImports, "config may import only domain/policy, domain/classification, domain/resultmeta, usecase/routing and usecase/webhookaddr, not %s", internal)
			}

		case under(s.pkg, "internal/prompts"):
			if isInternal {
				add(RulePromptsLeaf, "prompts is a leaf package and must not import %s", internal)
			}

		case under(s.pkg, "cmd"):
			if isInternal && !under(internal, "internal/app") && !under(internal, "internal/config") {
				add(RuleCmdImports, "cmd may import only app and config, not %s", internal)
			}
		}
	}
	return out
}

// checkSDK enforces that a provider SDK is imported only by its own adapter package (tests included).
func checkSDK(s source) []Violation {
	var out []Violation
	for _, imp := range s.imports() {
		for _, sdk := range providerSDKs {
			if strings.HasPrefix(imp.path, sdk.prefix) && !under(s.pkg, sdk.owner) {
				out = append(out, Violation{
					Rule: RuleSDKIsolation, File: s.rel, Line: imp.line,
					Msg: sprintf("provider SDK %q may be imported only by %s", imp.path, sdk.owner),
				})
			}
		}
	}
	return out
}

func sdkOf(path string) (string, bool) {
	for _, sdk := range providerSDKs {
		if strings.HasPrefix(path, sdk.prefix) {
			return path, true
		}
	}
	return "", false
}

// adapterUnit returns the adapter a package belongs to: internal/adapter/<name>, and for the llm
// adapters internal/adapter/llm/<provider>.
func adapterUnit(pkg string) string {
	parts := strings.Split(pkg, "/")
	if len(parts) >= 4 && parts[2] == "llm" {
		return strings.Join(parts[:4], "/")
	}
	if len(parts) >= 3 {
		return strings.Join(parts[:3], "/")
	}
	return pkg
}

func isSharedLLM(pkg string) bool {
	u := adapterUnit(pkg)
	return u == "internal/adapter/llm/registry" || u == "internal/adapter/llm/resilient"
}

// adapterImportAllowed: an adapter may import its own tree, llm/resilient and llm/registry.
// registry and resilient importing a provider adapter is reported by registry-resilient-independent.
func adapterImportAllowed(from, to string) bool {
	if isSharedLLM(from) && under(to, "internal/adapter/llm") {
		return true
	}
	return adapterUnit(from) == adapterUnit(to) || isSharedLLM(to)
}

// checkStructTags flags struct tags on every struct type of domain and usecase.
func checkStructTags(s source) []Violation {
	if !under(s.pkg, "internal/domain") && !under(s.pkg, "internal/usecase") {
		return nil
	}
	var out []Violation
	ast.Inspect(s.file, func(n ast.Node) bool {
		st, ok := n.(*ast.StructType)
		if !ok {
			return true
		}
		for _, f := range st.Fields.List {
			if f.Tag != nil {
				out = append(out, s.violation(RuleNoStructTags, f.Tag.Pos(),
					"struct tag %s is not allowed in domain and usecase", f.Tag.Value))
			}
		}
		return true
	})
	return out
}

// checkFloats flags float literals other than 0 and 1 in domain/policy.
func checkFloats(s source) []Violation {
	if !under(s.pkg, "internal/domain/policy") {
		return nil
	}
	var out []Violation
	ast.Inspect(s.file, func(n ast.Node) bool {
		lit, ok := n.(*ast.BasicLit)
		if !ok || lit.Kind != token.FLOAT {
			return true
		}
		v, err := strconv.ParseFloat(strings.ReplaceAll(lit.Value, "_", ""), 64)
		if err != nil || (v != 0 && v != 1) {
			out = append(out, s.violation(RuleNoFloatLiterals, lit.Pos(),
				"float literal %s in domain/policy: thresholds come from config/policy.json", lit.Value))
		}
		return true
	})
	return out
}

// providerNames are fragments of provider and model identifiers that domain/policy must not contain.
var providerNames = []string{"anthropic", "claude-", "fake", "openai"}

// checkProviderLiterals flags string literals naming providers or models in domain/policy.
func checkProviderLiterals(s source) []Violation {
	if !under(s.pkg, "internal/domain/policy") {
		return nil
	}
	var out []Violation
	ast.Inspect(s.file, func(n ast.Node) bool {
		lit, ok := n.(*ast.BasicLit)
		if !ok || lit.Kind != token.STRING {
			return true
		}
		val, err := strconv.Unquote(lit.Value)
		if err != nil {
			return true
		}
		lower := strings.ToLower(val)
		for _, name := range providerNames {
			if strings.Contains(lower, name) {
				out = append(out, s.violation(RuleNoProviderNames, lit.Pos(),
					"string literal %s names a provider or model (%q): policy is provider-agnostic", lit.Value, name))
				break
			}
		}
		return true
	})
	return out
}

// configImportAllowed lists what internal/config may import: the policy and routing models it
// fills, and the value types policy.Config is made of.
func configImportAllowed(internal string) bool {
	for _, p := range []string{
		"internal/domain/policy", "internal/domain/classification", "internal/domain/resultmeta", "internal/usecase/routing",
		"internal/usecase/webhookaddr",
	} {
		if under(internal, p) {
			return true
		}
	}
	return false
}

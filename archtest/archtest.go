// Package archtest checks the architecture rules of docs/spec/00_overview.md section 5 by parsing
// Go sources with go/parser: layer imports, struct tags, float literals, provider isolation.
package archtest

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// Rule identifiers reported in violations.
const (
	RuleDomainImports    = "domain-imports"
	RuleUsecaseImports   = "usecase-imports"
	RuleRoutingPure      = "routing-pure"
	RuleAdapterImports   = "adapter-imports"
	RuleConfigImports    = "config-imports"
	RulePromptsLeaf      = "prompts-leaf"
	RuleCmdImports       = "cmd-imports"
	RuleNoStructTags     = "no-struct-tags"
	RuleNoFloatLiterals  = "no-float-literals"
	RuleSDKIsolation     = "sdk-isolation"
	RuleRegistryResilent = "registry-resilient-independent"
	RuleNoProviderNames  = "no-provider-literals"
)

// Violation is one broken rule at one place.
type Violation struct {
	Rule string
	File string // slash-separated, relative to the checked root
	Line int
	Msg  string
}

func (v Violation) String() string {
	return fmt.Sprintf("%s:%d: [%s] %s", v.File, v.Line, v.Rule, v.Msg)
}

// Check parses every Go file under root/internal and root/cmd and returns the violations of all
// rules, sorted. modulePath is the module path of the checked tree (the one in its go.mod).
func Check(root, modulePath string) ([]Violation, error) {
	files, err := collect(root, modulePath)
	if err != nil {
		return nil, err
	}
	var out []Violation
	for _, f := range files {
		out = append(out, checkImports(f)...)
		out = append(out, checkSDK(f)...)
		if !f.isTest {
			out = append(out, checkStructTags(f)...)
			out = append(out, checkFloats(f)...)
			out = append(out, checkProviderLiterals(f)...)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.File != b.File {
			return a.File < b.File
		}
		if a.Line != b.Line {
			return a.Line < b.Line
		}
		return a.Rule < b.Rule
	})
	return out, nil
}

// source is one parsed Go file.
type source struct {
	fset   *token.FileSet
	file   *ast.File
	rel    string // slash path relative to root, for example internal/domain/policy/policy.go
	pkg    string // slash directory relative to root, for example internal/domain/policy
	isTest bool
	module string
}

// imports returns the import paths of the file with their line numbers.
func (s source) imports() []importRef {
	var refs []importRef
	for _, imp := range s.file.Imports {
		p, err := strconv.Unquote(imp.Path.Value)
		if err != nil {
			continue
		}
		refs = append(refs, importRef{path: p, line: s.fset.Position(imp.Pos()).Line})
	}
	return refs
}

type importRef struct {
	path string
	line int
}

// internalPath turns an import path of the checked module into a root-relative path
// ("example.test/m/internal/domain/x" -> "internal/domain/x"). ok is false for foreign imports.
func (s source) internalPath(imp string) (string, bool) {
	rest, ok := strings.CutPrefix(imp, s.module+"/")
	return rest, ok
}

func (s source) violation(rule string, pos token.Pos, format string, args ...any) Violation {
	return Violation{Rule: rule, File: s.rel, Line: s.fset.Position(pos).Line, Msg: fmt.Sprintf(format, args...)}
}

func collect(root, modulePath string) ([]source, error) {
	var files []source
	for _, top := range []string{"internal", "cmd"} {
		dir := filepath.Join(root, top)
		if _, err := os.Stat(dir); os.IsNotExist(err) {
			continue
		}
		err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				if d.Name() == "testdata" || d.Name() == "vendor" {
					return filepath.SkipDir
				}
				return nil
			}
			if !strings.HasSuffix(path, ".go") {
				return nil
			}
			fset := token.NewFileSet()
			file, err := parser.ParseFile(fset, path, nil, parser.ParseComments)
			if err != nil {
				return fmt.Errorf("parse %s: %w", path, err)
			}
			rel, err := filepath.Rel(root, path)
			if err != nil {
				return err
			}
			rel = filepath.ToSlash(rel)
			files = append(files, source{
				fset:   fset,
				file:   file,
				rel:    rel,
				pkg:    filepath.ToSlash(filepath.Dir(rel)),
				isTest: strings.HasSuffix(path, "_test.go"),
				module: modulePath,
			})
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	return files, nil
}

// ModulePath reads the module path from root/go.mod.
func ModulePath(root string) (string, error) {
	raw, err := os.ReadFile(filepath.Join(root, "go.mod"))
	if err != nil {
		return "", err
	}
	for _, line := range strings.Split(string(raw), "\n") {
		if rest, ok := strings.CutPrefix(strings.TrimSpace(line), "module "); ok {
			return strings.TrimSpace(rest), nil
		}
	}
	return "", fmt.Errorf("no module line in %s/go.mod", root)
}

// under reports whether pkg is dir or lies below it.
func under(pkg, dir string) bool {
	return pkg == dir || strings.HasPrefix(pkg, dir+"/")
}

// isStdlib reports whether an import path belongs to the standard library (no dot in the first element).
func isStdlib(path string) bool {
	first, _, _ := strings.Cut(path, "/")
	return !strings.Contains(first, ".")
}

func sprintf(format string, args ...any) string { return fmt.Sprintf(format, args...) }

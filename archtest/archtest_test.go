package archtest_test

import (
	"fmt"
	"sort"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Gwakko/ticket-triage/archtest"
)

// TestRepository runs every rule on the real source tree.
func TestRepository(t *testing.T) {
	module, err := archtest.ModulePath("..")
	require.NoError(t, err)
	violations, err := archtest.Check("..", module)
	require.NoError(t, err)
	for _, v := range violations {
		t.Error(v.String())
	}
}

const fixtureModule = "example.test/m"

// counts groups violations as "file [rule]" -> number of findings.
func counts(vs []archtest.Violation) map[string]int {
	m := map[string]int{}
	for _, v := range vs {
		m[fmt.Sprintf("%s [%s]", v.File, v.Rule)]++
	}
	return m
}

func TestRules_CleanTreeHasNoViolations(t *testing.T) {
	vs, err := archtest.Check("testdata/clean", fixtureModule)
	require.NoError(t, err)
	require.Empty(t, vs, "false positives: %v", vs)
}

// Each rule must catch its violation in testdata/violations. The expected counts are written from
// the fixture files, one violation per offending line.
func TestRules_EachRuleCatchesItsViolation(t *testing.T) {
	vs, err := archtest.Check("testdata/violations", fixtureModule)
	require.NoError(t, err)
	for _, v := range vs {
		require.Positive(t, v.Line, v.String())
	}

	want := map[string]int{
		// domain: context, encoding/json, usecase/port, third-party library
		"internal/domain/ticket/bad.go [domain-imports]": 4,
		// struct tag on a domain entity
		"internal/domain/ticket/bad.go [no-struct-tags]": 1,
		// 0.85, 0.5 are forbidden; 0.0, 1.0, 1e0 are fine
		"internal/domain/policy/bad.go [no-float-literals]": 2,
		// anthropic.haiku..., Fake, claude-opus..., openai
		"internal/domain/policy/bad.go [no-provider-literals]": 4,
		// usecase imports adapter, config, provider SDK (the SDK also breaks sdk-isolation)
		"internal/usecase/triage/bad.go [usecase-imports]": 3,
		"internal/usecase/triage/bad.go [sdk-isolation]":   1,
		"internal/usecase/triage/bad.go [no-struct-tags]":  1,
		// SDK imported from a test file of a foreign package
		"internal/usecase/triage/sdk_test.go [sdk-isolation]": 1,
		// routing: context, os, usecase/port, third-party
		"internal/usecase/routing/bad.go [routing-pure]": 4,
		// postgres (another adapter), app and config are forbidden; own gen and llm/resilient are fine
		"internal/adapter/httpapi/bad.go [adapter-imports]": 3,
		// registry importing provider adapters
		"internal/adapter/llm/registry/bad.go [registry-resilient-independent]":  2,
		"internal/adapter/llm/resilient/bad.go [registry-resilient-independent]": 1,
		// provider SDK outside its own package
		"internal/adapter/llm/fake/bad.go [sdk-isolation]": 1,
		"internal/config/bad.go [config-imports]":          1,
		"internal/prompts/bad.go [prompts-leaf]":           1,
		"cmd/api/bad.go [cmd-imports]":                     1,
	}
	require.Equal(t, want, counts(vs))
}

func TestRules_TestFilesAndTestdataAreIgnoredExceptForSDKIsolation(t *testing.T) {
	vs, err := archtest.Check("testdata/violations", fixtureModule)
	require.NoError(t, err)
	var files []string
	for _, v := range vs {
		files = append(files, v.File)
	}
	sort.Strings(files)
	require.NotContains(t, files, "internal/domain/ticket/ignored_test.go")
	require.NotContains(t, files, "internal/domain/ticket/testdata/skipped.go")
}

func TestModulePath(t *testing.T) {
	m, err := archtest.ModulePath("testdata/clean")
	require.NoError(t, err)
	require.Equal(t, fixtureModule, m)

	_, err = archtest.ModulePath("testdata/does-not-exist")
	require.Error(t, err)
}

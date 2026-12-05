package fake_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Gwakko/ticket-triage/internal/adapter/llm/fake"
	"github.com/Gwakko/ticket-triage/internal/usecase/routing"
)

func TestSetSteps_AnswersTheKeyAndRestartsItsCursor(t *testing.T) {
	req := classifyReq("set steps example")
	c := newClient(t, fake.Config{Fixtures: fake.Script{}})
	a := c.TextAnalyzer("fake-fast", routing.Params{})

	_, err := a.AnalyzeText(bg, req)
	var nr *fake.NoResponseError
	require.ErrorAs(t, err, &nr, "no steps registered yet")

	require.NoError(t, c.SetSteps(fake.TextKey(req), []fake.Step{step(`{"n":1}`), step(`{"n":2}`)}))
	first, err := a.AnalyzeText(bg, req)
	require.NoError(t, err)
	require.JSONEq(t, `{"n":1}`, string(first.Body))

	// Registering the key again starts the sequence over: a new example reuses the same content.
	require.NoError(t, c.SetSteps(fake.TextKey(req), []fake.Step{step(`{"n":3}`)}))
	again, err := a.AnalyzeText(bg, req)
	require.NoError(t, err)
	require.JSONEq(t, `{"n":3}`, string(again.Body))
}

func TestSetSteps_RejectsRulesModeAndInvalidSteps(t *testing.T) {
	rules := newClient(t, fake.Config{})
	require.Error(t, rules.SetSteps("k", []fake.Step{step(`{}`)}), "rules mode has no steps to set")

	fixture := newClient(t, fake.Config{Fixtures: fake.Script{}})
	require.Error(t, fixture.SetSteps("k", nil), "a key needs at least one step")
	require.Error(t, fixture.SetSteps("k", []fake.Step{{StopReason: "bogus"}}))
}

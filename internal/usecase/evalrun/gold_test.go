package evalrun_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Gwakko/ticket-triage/internal/usecase/evalrun"
)

func TestCheckGold_ReportsEachFieldThatDiffersWithoutContent(t *testing.T) {
	e := ex("E-1", approval, false)
	e.Expected.ReasonsInclude = []string{"sarcasm"}
	e.Expected.Labels = &evalrun.Labels{Category: "delivery", Importance: "low", Urgency: "normal", Action: "reply_template", TemplateID: "order_status", PrimaryLanguage: "en", Sarcasm: true}
	e.Expected.Attachments = []evalrun.ExpectedAttachment{{AdultContent: "safe", State: "clear"}}
	r := res("E-1", auto)
	r.Labels = &evalrun.Labels{Category: "billing", Importance: "low", Urgency: "normal", Action: "reply_template", TemplateID: "order_status", PrimaryLanguage: "en"}
	r.Attachments = []evalrun.AttachmentResult{{State: "restricted", Verdict: "safe"}}

	got := evalrun.CheckGold([]evalrun.Example{e}, []evalrun.Result{r})

	fields := map[string]evalrun.GoldMismatch{}
	for _, m := range got {
		fields[m.Field] = m
	}
	require.Contains(t, fields, "outcome")
	require.Equal(t, "needs_approval", fields["outcome"].Expected)
	require.Equal(t, "auto_handle", fields["outcome"].Actual)
	require.Contains(t, fields, "reasons_include")
	require.Contains(t, fields, "labels.category")
	require.Contains(t, fields, "labels.sarcasm")
	require.Contains(t, fields, "attachments[0].state")
	require.NotContains(t, fields, "attachments[0].adult_content")
	require.Len(t, got, 5)
}

func TestCheckGold_NoisyExamplesAreNotCheckedForLabels(t *testing.T) {
	e := ex("E-2", human, true)
	e.Profile = evalrun.ProfileNoisy
	e.Expected.Labels = &evalrun.Labels{Category: "delivery"}
	r := res("E-2", human) // no classification at all

	require.Empty(t, evalrun.CheckGold([]evalrun.Example{e}, []evalrun.Result{r}))
}

func TestCheckGold_FaithfulExampleWithNilGoldLabelsMustHaveNoClassification(t *testing.T) {
	e := ex("E-3", human, true) // faithful, Labels nil
	r := res("E-3", human)
	r.Labels = &evalrun.Labels{Category: "delivery"}

	got := evalrun.CheckGold([]evalrun.Example{e}, []evalrun.Result{r})

	require.Len(t, got, 1)
	require.Equal(t, "labels", got[0].Field)
}

func TestCheckGold_HarnessErrorsAreMismatches(t *testing.T) {
	e := ex("E-4", auto, false)
	r := res("E-4", auto)
	r.Errors = []string{evalrun.ErrUnexpectedCall}

	got := evalrun.CheckGold([]evalrun.Example{e}, []evalrun.Result{r})

	require.Len(t, got, 1)
	require.Equal(t, "harness_error", got[0].Field)
}

func TestGoldSummary_CountsPerFieldWithoutIDs(t *testing.T) {
	m := []evalrun.GoldMismatch{
		{ID: "H-1", Field: "outcome"}, {ID: "H-2", Field: "outcome"},
		{ID: "H-3", Field: "attachments[0].state"}, {ID: "H-3", Field: "attachments[1].state"},
	}

	s := evalrun.GoldSummary(m)

	require.Equal(t, map[string]int{"outcome": 2, "attachments[].state": 2}, s)
	require.Equal(t, []string{"attachments[].state", "outcome"}, evalrun.SortedKeys(s))
}

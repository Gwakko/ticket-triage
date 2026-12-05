package config_test

import (
	"crypto/sha256"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Gwakko/ticket-triage/internal/config"
	"github.com/Gwakko/ticket-triage/internal/domain/classification"
	"github.com/Gwakko/ticket-triage/internal/domain/policy"
	"github.com/Gwakko/ticket-triage/internal/domain/resultmeta"
	"github.com/Gwakko/ticket-triage/internal/usecase/routing"
)

func policyPath() string { return filepath.Join(configDir, "policy.json") }

func loadShippedPolicy(t *testing.T) policy.Config {
	t.Helper()
	pc, err := config.LoadPolicy(policyPath())
	require.NoError(t, err)
	return pc
}

func loadShippedRouting(t *testing.T, name string) routing.Config {
	t.Helper()
	rc, err := config.LoadRouting(filepath.Join(configDir, name), adapterCatalog())
	require.NoError(t, err)
	return rc
}

// parsePolicyDoc serializes a changed generic form of the shipped policy and parses it.
func parsePolicyDoc(t *testing.T, f func(doc map[string]any)) (policy.Config, error) {
	t.Helper()
	return config.ParsePolicy(mutated(t, "policy.json", f))
}

func requirePolicyProblem(t *testing.T, err error, code routing.Code, path string) {
	t.Helper()
	require.Error(t, err)
	var es config.PolicyErrors
	require.ErrorAs(t, err, &es)
	require.Truef(t, es.Contains(code, path), "want %s at %s, got: %v", code, path, err)
}

func TestLoadPolicy_ShippedFileMatchesSpecDefaults(t *testing.T) {
	data := readConfigFile(t, "policy.json")
	pc := loadShippedPolicy(t)

	require.Equal(t, "p1", pc.PolicyVersion)
	require.Equal(t, sha256.Sum256(data), pc.PolicySHA256)
	require.Equal(t, []classification.LanguageCode{"en", "uk", "ru"}, pc.AutoLanguages)
	require.True(t, pc.EscalationEnabled)
	require.Len(t, pc.Routes, 13)
	require.Equal(t, []classification.Category{"delivery", "account_access", "product_question", "feedback"}, pc.AutoCategories)
	require.Equal(t, []classification.Category{"other"}, pc.HumanCategories)
	require.Equal(t, []classification.Action{"reply_template", "request_info"}, pc.AutoActions)
	require.Equal(t, []classification.Action{"refund", "close_spam"}, pc.ApprovalActions)
	require.Equal(t, []classification.Action{"escalate", "none"}, pc.HumanActions)
	require.Equal(t, []classification.Category{"refund_request", "billing"}, pc.Templates["refund_policy"])

	haiku := pc.Routes["anthropic.haiku.classify"]
	require.Equal(t, policy.RouteText, haiku.Kind)
	require.True(t, haiku.AutoAllowed)
	require.Equal(t, "prior", haiku.Calibration)
	require.Equal(t, policy.Thresholds{Category: 0.85, Action: 0.85, Importance: 0.80}, haiku.Auto)
	require.Equal(t, policy.Thresholds{Category: 0.70, Action: 0.70, Importance: 0.60}, haiku.Approval)

	sonnet := pc.Routes["anthropic.sonnet.escalate"]
	require.False(t, sonnet.AutoAllowed)
	require.Equal(t, "none", sonnet.Calibration)
	require.Equal(t, policy.Thresholds{Category: 0.90, Action: 0.90, Importance: 0.85}, sonnet.Auto)
	require.Equal(t, policy.Thresholds{Category: 0.75, Action: 0.75, Importance: 0.65}, sonnet.Approval)

	img := pc.Routes["fake_down.fast.image"]
	require.Equal(t, policy.RouteImage, img.Kind)
	require.Equal(t, "fixtures", img.Calibration)
	require.InDelta(t, 0.90, img.SafeMinConfidence, 0)
}

// EC-115: an invalid policy makes the loader return an error with the field path.
func TestLoadPolicy_InvalidConfigNamesTheField(t *testing.T) {
	cases := []struct {
		name string
		edit func(doc map[string]any)
		path string
	}{
		// Covers: EC-115
		{"action in two lists", func(doc map[string]any) {
			a := obj(doc, "actions")
			a["human"] = append(a["human"].([]any), "refund")
		}, "actions.human"},
		// Covers: EC-115
		{"threshold above 1", func(doc map[string]any) {
			obj(doc, "routes", "anthropic.haiku.classify", "auto")["category"] = 1.2
		}, "routes.anthropic.haiku.classify.auto.category"},
		// Covers: EC-115
		{"approval above auto", func(doc map[string]any) {
			obj(doc, "routes", "anthropic.haiku.classify", "approval")["action"] = 0.9
		}, "routes.anthropic.haiku.classify.approval.action"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := parsePolicyDoc(t, tc.edit)
			requirePolicyProblem(t, err, config.CodePolicyInvalid, tc.path)
		})
	}
}

func TestParsePolicy_ValidationRules(t *testing.T) {
	cases := []struct {
		name string
		edit func(doc map[string]any)
		path string
	}{
		{"version format", func(doc map[string]any) { doc["policy_version"] = "v1" }, "policy_version"},
		{"route key is not a route id", func(doc map[string]any) {
			obj(doc, "routes")["Not A Route"] = obj(doc, "routes", "anthropic.haiku.image")
		}, "routes.Not A Route"},
		{"unknown kind", func(doc map[string]any) { obj(doc, "routes", "fake.fast.image")["kind"] = "audio" }, "routes.fake.fast.image.kind"},
		{"unknown calibration", func(doc map[string]any) { obj(doc, "routes", "fake.fast.image")["calibration"] = "guess" }, "routes.fake.fast.image.calibration"},
		{"safe_min_confidence above 1", func(doc map[string]any) { obj(doc, "routes", "fake.fast.image")["safe_min_confidence"] = 1.5 }, "routes.fake.fast.image.safe_min_confidence"},
		{"category in both lists", func(doc map[string]any) {
			c := obj(doc, "categories")
			c["human"] = append(c["human"].([]any), "delivery")
		}, "categories.human"},
		{"unknown category", func(doc map[string]any) { obj(doc, "categories")["auto"] = []any{"delivery", "weather"} }, "categories.auto"},
		{"template missing", func(doc map[string]any) { delete(obj(doc, "templates"), "how_to_use") }, "templates"},
		{"template with no categories", func(doc map[string]any) { obj(doc, "templates")["how_to_use"] = []any{} }, "templates.how_to_use"},
		{"empty languages", func(doc map[string]any) { obj(doc, "auto")["languages"] = []any{} }, "auto.languages"},
		{"duplicate language", func(doc map[string]any) { obj(doc, "auto")["languages"] = []any{"en", "en"} }, "auto.languages"},
		{"language format", func(doc map[string]any) { obj(doc, "auto")["languages"] = []any{"EN"} }, "auto.languages"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := parsePolicyDoc(t, tc.edit)
			requirePolicyProblem(t, err, config.CodePolicyInvalid, tc.path)
		})
	}
	t.Run("action listed in no list", func(t *testing.T) {
		_, err := parsePolicyDoc(t, func(doc map[string]any) {
			a := obj(doc, "actions")
			a["human"] = []any{"escalate"}
		})
		requirePolicyProblem(t, err, config.CodePolicyInvalid, "actions")
	})
}

// Rule 8: an unknown key is an error at every level, with its path.
func TestParsePolicy_UnknownKeys(t *testing.T) {
	cases := []struct {
		name string
		edit func(doc map[string]any)
		path string
	}{
		{"top level", func(doc map[string]any) { doc["extra"] = 1 }, "extra"},
		{"auto", func(doc map[string]any) { obj(doc, "auto")["min_length"] = 1 }, "auto.min_length"},
		{"route", func(doc map[string]any) { obj(doc, "routes", "fake.fast.image")["note"] = "x" }, "routes.fake.fast.image.note"},
		{"thresholds", func(doc map[string]any) {
			obj(doc, "routes", "fake.fast.classify", "auto")["urgency"] = 0.5
		}, "routes.fake.fast.classify.auto.urgency"},
		{"escalation", func(doc map[string]any) { obj(doc, "escalation")["model"] = "x" }, "escalation.model"},
		{"actions", func(doc map[string]any) { obj(doc, "actions")["review"] = []any{} }, "actions.review"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := parsePolicyDoc(t, tc.edit)
			requirePolicyProblem(t, err, routing.CodeUnknownField, tc.path)
		})
	}
}

// Rule 2: required keys per kind; an image route has none of auto, approval, auto_allowed.
func TestParsePolicy_RouteShape(t *testing.T) {
	cases := []struct {
		name string
		edit func(doc map[string]any)
		code routing.Code
		path string
	}{
		{"text without auto_allowed", func(doc map[string]any) { delete(obj(doc, "routes", "fake.fast.classify"), "auto_allowed") }, config.CodeMissingField, "routes.fake.fast.classify.auto_allowed"},
		{"text without approval", func(doc map[string]any) { delete(obj(doc, "routes", "fake.fast.classify"), "approval") }, config.CodeMissingField, "routes.fake.fast.classify.approval"},
		{"text threshold missing a field", func(doc map[string]any) {
			delete(obj(doc, "routes", "fake.fast.classify", "auto"), "importance")
		}, config.CodeMissingField, "routes.fake.fast.classify.auto.importance"},
		{"text with safe_min_confidence", func(doc map[string]any) {
			obj(doc, "routes", "fake.fast.classify")["safe_min_confidence"] = 0.9
		}, routing.CodeUnknownField, "routes.fake.fast.classify.safe_min_confidence"},
		{"image without safe_min_confidence", func(doc map[string]any) { delete(obj(doc, "routes", "fake.fast.image"), "safe_min_confidence") }, config.CodeMissingField, "routes.fake.fast.image.safe_min_confidence"},
		{"image with auto_allowed", func(doc map[string]any) { obj(doc, "routes", "fake.fast.image")["auto_allowed"] = false }, routing.CodeUnknownField, "routes.fake.fast.image.auto_allowed"},
		{"image with auto", func(doc map[string]any) {
			obj(doc, "routes", "fake.fast.image")["auto"] = obj(doc, "routes", "fake.fast.classify", "auto")
		}, routing.CodeUnknownField, "routes.fake.fast.image.auto"},
		{"escalation.enabled missing", func(doc map[string]any) { delete(obj(doc, "escalation"), "enabled") }, config.CodeMissingField, "escalation.enabled"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := parsePolicyDoc(t, tc.edit)
			requirePolicyProblem(t, err, tc.code, tc.path)
		})
	}
}

func TestParsePolicy_WrongTypesAndMalformedDocuments(t *testing.T) {
	t.Run("string threshold", func(t *testing.T) {
		_, err := parsePolicyDoc(t, func(doc map[string]any) {
			obj(doc, "routes", "fake.fast.classify", "auto")["category"] = "high"
		})
		requirePolicyProblem(t, err, routing.CodeInvalidValue, "routes.fake.fast.classify.auto.category")
	})
	for name, doc := range map[string]string{
		"empty": "", "syntax": "{", "trailing data": `{} {}`, "not an object": `[]`,
	} {
		t.Run(name, func(t *testing.T) {
			_, err := config.ParsePolicy([]byte(doc))
			require.Error(t, err)
		})
	}
	t.Run("missing file", func(t *testing.T) {
		_, err := config.LoadPolicy(filepath.Join(t.TempDir(), "nope.json"))
		require.ErrorIs(t, err, os.ErrNotExist)
	})
}

// Rule 9 and V10 over the three shipped routing files: the shipped policy serves all of them.
func TestCheckPolicyRouting_ShippedFilesPass(t *testing.T) {
	pc := loadShippedPolicy(t)
	for _, name := range routingFiles {
		require.NoError(t, config.CheckPolicyRouting(loadShippedRouting(t, name), pc), name)
	}
}

// Policy routes that no stage uses are allowed.
func TestCheckPolicyRouting_UnusedPolicyRoutesAreAllowed(t *testing.T) {
	rc := loadShippedRouting(t, "routing.fake.json")
	pc := loadShippedPolicy(t)
	require.Greater(t, len(pc.Routes), 4)
	require.NoError(t, config.CheckPolicyRouting(rc, pc))
}

// EC-127: a reachable route without an entry in policy routes, and an entry of the wrong kind.
func TestCheckPolicyRouting_MissingThresholdsAndWrongKind(t *testing.T) {
	// Covers: EC-127
	t.Run("stage route without an entry", func(t *testing.T) {
		rc := loadShippedRouting(t, "routing.fake.json")
		pc := loadShippedPolicy(t)
		delete(pc.Routes, "fake.fast.classify")
		err := config.CheckPolicyRouting(rc, pc)
		requireProblem(t, err, routing.CodeRouteThresholdsMissing, "stages.ticket_classify")
		require.ErrorContains(t, err, "fake.fast.classify")
	})
	// Covers: EC-127
	t.Run("text route with an image entry", func(t *testing.T) {
		rc := loadShippedRouting(t, "routing.fake.json")
		pc := loadShippedPolicy(t)
		pc.Routes["fake.fast.classify"] = policy.Route{Kind: policy.RouteImage, Calibration: "fixtures", SafeMinConfidence: 0.9}
		err := config.CheckPolicyRouting(rc, pc)
		requireProblem(t, err, routing.CodeRouteThresholdsMissing, "stages.ticket_classify")
		require.ErrorContains(t, err, "fake.fast.classify")
	})
	t.Run("image route with a text entry", func(t *testing.T) {
		rc := loadShippedRouting(t, "routing.fake.json")
		pc := loadShippedPolicy(t)
		pc.Routes["fake.fast.image"] = pc.Routes["fake.fast.classify"]
		requireProblem(t, config.CheckPolicyRouting(rc, pc), routing.CodeRouteThresholdsMissing, "stages.image_analyze")
	})
	t.Run("escalation stage route without an entry", func(t *testing.T) {
		rc := loadShippedRouting(t, "routing.json")
		pc := loadShippedPolicy(t)
		delete(pc.Routes, "anthropic.opus.escalate")
		requireProblem(t, config.CheckPolicyRouting(rc, pc), routing.CodeRouteThresholdsMissing, "stages.ticket_escalate")
	})
	t.Run("fallback route without an entry", func(t *testing.T) {
		rc := loadShippedRouting(t, "routing.fake-fallback.json")
		pc := loadShippedPolicy(t)
		delete(pc.Routes, "fake_alt.fast.classify")
		requireProblem(t, config.CheckPolicyRouting(rc, pc), routing.CodeRouteThresholdsMissing, "routes.fake_down.fast.classify.fallback")
	})
	t.Run("all problems are reported at once", func(t *testing.T) {
		rc := loadShippedRouting(t, "routing.fake.json")
		err := config.CheckPolicyRouting(rc, policy.Config{PolicyVersion: "p1", Routes: map[resultmeta.RouteID]policy.Route{}})
		var es routing.Errors
		require.ErrorAs(t, err, &es)
		require.GreaterOrEqual(t, len(es), 4)
	})
}

// A route that no stage plan reaches (anthropic.sonnet.escalate in routing.json) needs no entry.
func TestCheckPolicyRouting_RouteOutsideEveryPlanNeedsNoEntry(t *testing.T) {
	rc := loadShippedRouting(t, "routing.json")
	pc := loadShippedPolicy(t)
	delete(pc.Routes, "anthropic.sonnet.escalate")
	require.NoError(t, config.CheckPolicyRouting(rc, pc))
}

// The shipped lock matches the shipped file: a file changed without a new policy_version and a
// new lock line fails this test.
func TestPolicyLock_ShippedFileMatches(t *testing.T) {
	lock, err := os.ReadFile(filepath.Join(configDir, "policy.lock"))
	require.NoError(t, err)
	entries, err := config.ParsePolicyLock(lock)
	require.NoError(t, err)
	require.Len(t, entries, 1)
	require.NoError(t, config.VerifyPolicyLock(lock, "config/policy.json", readConfigFile(t, "policy.json")))
}

func TestPolicyLock_Verify(t *testing.T) {
	original := readConfigFile(t, "policy.json")
	sum := sha256.Sum256(original)
	lock := func(version string, hash [sha256.Size]byte) []byte {
		return []byte("# comment\n\nconfig/policy.json " + version + " " + hexOf(hash) + "\n")
	}

	t.Run("matching file passes", func(t *testing.T) {
		require.NoError(t, config.VerifyPolicyLock(lock("p1", sum), "config/policy.json", original))
	})
	// EC-116: a threshold is changed, policy_version stays p1, the lock is not updated.
	// Covers: EC-116
	t.Run("threshold edited without a new version fails", func(t *testing.T) {
		edited := mutated(t, "policy.json", func(doc map[string]any) {
			obj(doc, "routes", "anthropic.haiku.classify", "auto")["category"] = 0.80
		})
		var head struct {
			Version string `json:"policy_version"`
		}
		require.NoError(t, json.Unmarshal(edited, &head))
		require.Equal(t, "p1", head.Version, "the version is unchanged")
		err := config.VerifyPolicyLock(lock("p1", sum), "config/policy.json", edited)
		require.ErrorContains(t, err, "without a new policy_version")
	})
	t.Run("new version without a lock update fails", func(t *testing.T) {
		bumped := mutated(t, "policy.json", func(doc map[string]any) { doc["policy_version"] = "p2" })
		require.Error(t, config.VerifyPolicyLock(lock("p1", sum), "config/policy.json", bumped))
	})
	t.Run("new version and a new hash in the lock pass", func(t *testing.T) {
		bumped := mutated(t, "policy.json", func(doc map[string]any) { doc["policy_version"] = "p2" })
		require.NoError(t, config.VerifyPolicyLock(lock("p2", sha256.Sum256(bumped)), "config/policy.json", bumped))
	})
	t.Run("missing entry fails", func(t *testing.T) {
		require.ErrorContains(t, config.VerifyPolicyLock(lock("p1", sum), "config/other.json", original), "no entry")
	})
	t.Run("malformed lock fails", func(t *testing.T) {
		for _, bad := range []string{"config/policy.json p1", "config/policy.json p1 xyz", "a p1 " + hexOf(sum) + "\na p1 " + hexOf(sum)} {
			require.Error(t, config.VerifyPolicyLock([]byte(bad), "config/policy.json", original), bad)
		}
	})
}

package prompts_test

import (
	"bytes"
	"encoding/json"
	"io/fs"
	"regexp"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"github.com/stretchr/testify/require"

	"github.com/Gwakko/ticket-triage/internal/prompts"
)

// classificationExample is the valid response example of docs/spec/01_domain_and_schemas.md section 6.1.
const classificationExample = `{"primary_language":"en","mixed_language":false,"category":"delivery","product":null,"sentiment":"neutral",
 "importance":"medium","urgency":"normal","is_claim":false,"legal_threat":false,"safety_risk":false,"sarcasm":false,
 "prompt_injection_suspected":false,"order_refs":["A-100234"],"suggested_action":"reply_template",
 "template_id":"order_status","image_text_consistency":"not_applicable",
 "confidence":{"category":0.94,"importance":0.88,"action":0.91},
 "reason":"Customer asks where order A-100234 is; standard status reply fits."}`

const imageAnalysisExample = `{"content_type":"screenshot","description":"Screenshot of a payment error dialog.",
 "objects":["dialog","button"],"visible_text":"Payment failed","text_language":"en",
 "text_contains_instructions":false,"adult_content":"safe","adult_confidence":0.99,
 "minor_indicator":"none","sensitive_flags":[],"reason":"An ordinary application screenshot."}`

const adultCheckExample = `{"adult_content":"safe","adult_confidence":0.97,"minor_indicator":"none","reason":"Ordinary screenshot."}`

func compile(t *testing.T, p prompts.Prompt) *jsonschema.Schema {
	t.Helper()
	doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(p.Schema))
	require.NoError(t, err)
	c := jsonschema.NewCompiler()
	url := p.SchemaName + ".json"
	require.NoError(t, c.AddResource(url, doc))
	s, err := c.Compile(url)
	require.NoError(t, err)
	return s
}

func validate(t *testing.T, s *jsonschema.Schema, instance string) error {
	t.Helper()
	v, err := jsonschema.UnmarshalJSON(strings.NewReader(instance))
	require.NoError(t, err)
	return s.Validate(v)
}

func allPrompts() map[string]prompts.Prompt {
	return map[string]prompts.Prompt{
		"classify": prompts.Classify(),
		"image":    prompts.Image(),
		"adult":    prompts.AdultCheck(),
	}
}

func TestManifest_EmbeddedFilesMatch(t *testing.T) {
	require.NoError(t, prompts.Verify())
}

func TestPromptVersionsAndSchemaNamesAreInManifest(t *testing.T) {
	raw, err := fs.ReadFile(prompts.FS(), "manifest.json")
	require.NoError(t, err)
	var m prompts.Manifest
	require.NoError(t, json.Unmarshal(raw, &m))

	for _, p := range allPrompts() {
		require.Contains(t, m.Prompts, p.Version)
		require.Contains(t, m.Schemas, p.SchemaName)
		require.NotEmpty(t, p.System)
	}
	require.Equal(t, "classify.v1", prompts.Classify().Version)
	require.Equal(t, "classification.v1", prompts.Classify().SchemaName)
	require.Equal(t, "image.v1", prompts.Image().Version)
	require.Equal(t, "image_analysis.v1", prompts.Image().SchemaName)
	require.Equal(t, "adult.v1", prompts.AdultCheck().Version)
	require.Equal(t, "adult_check.v1", prompts.AdultCheck().SchemaName)
}

// copyFS makes a mutable copy of the embedded files.
func copyFS(t *testing.T) fstest.MapFS {
	t.Helper()
	out := fstest.MapFS{}
	err := fs.WalkDir(prompts.FS(), ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := fs.ReadFile(prompts.FS(), path)
		if err != nil {
			return err
		}
		out[path] = &fstest.MapFile{Data: data}
		return nil
	})
	require.NoError(t, err)
	return out
}

// Covers: EC-117
func TestManifest_ChangedPromptWithoutManifestUpdateFails(t *testing.T) {
	fsys := copyFS(t)
	require.NoError(t, prompts.VerifyFS(fsys), "the untouched copy must verify")

	fsys["classify/v1/system.md"] = &fstest.MapFile{Data: append(fsys["classify/v1/system.md"].Data, []byte("\nExtra rule.\n")...)}

	err := prompts.VerifyFS(fsys)
	require.Error(t, err)
	require.Contains(t, err.Error(), "classify/v1/system.md")
}

func TestManifest_ChangedSchemaFails(t *testing.T) {
	fsys := copyFS(t)
	fsys["schemas/adult_check.v1.json"] = &fstest.MapFile{Data: []byte(`{"type":"object"}`)}
	require.Error(t, prompts.VerifyFS(fsys))
}

func TestManifest_UnlistedFileFails(t *testing.T) {
	fsys := copyFS(t)
	fsys["classify/v2/system.md"] = &fstest.MapFile{Data: []byte("new version")}
	err := prompts.VerifyFS(fsys)
	require.Error(t, err)
	require.Contains(t, err.Error(), "classify/v2/system.md")
}

func TestManifest_MissingFileFails(t *testing.T) {
	fsys := copyFS(t)
	delete(fsys, "image/v1/system.md")
	require.Error(t, prompts.VerifyFS(fsys))
}

func TestSchemas_AreValidAndAcceptSpecExamples(t *testing.T) {
	cases := []struct {
		p       prompts.Prompt
		example string
	}{
		{prompts.Classify(), classificationExample},
		{prompts.Image(), imageAnalysisExample},
		{prompts.AdultCheck(), adultCheckExample},
	}
	for _, c := range cases {
		t.Run(c.p.SchemaName, func(t *testing.T) {
			s := compile(t, c.p)
			require.NoError(t, validate(t, s, c.example))
		})
	}
}

func TestClassificationSchema_RejectsViolations(t *testing.T) {
	s := compile(t, prompts.Classify())
	mutate := func(f func(m map[string]any)) string {
		var m map[string]any
		require.NoError(t, json.Unmarshal([]byte(classificationExample), &m))
		f(m)
		b, err := json.Marshal(m)
		require.NoError(t, err)
		return string(b)
	}
	cases := map[string]string{
		"missing field":      mutate(func(m map[string]any) { delete(m, "reason") }),
		"extra field":        mutate(func(m map[string]any) { m["hallucinated"] = true }),
		"bad category":       mutate(func(m map[string]any) { m["category"] = "shipping" }),
		"bad template":       mutate(func(m map[string]any) { m["template_id"] = "unknown" }),
		"bad language":       mutate(func(m map[string]any) { m["primary_language"] = "english" }),
		"wrong type":         mutate(func(m map[string]any) { m["is_claim"] = "no" }),
		"extra in nested":    mutate(func(m map[string]any) { m["confidence"].(map[string]any)["overall"] = 0.5 }),
		"missing in nested":  mutate(func(m map[string]any) { delete(m["confidence"].(map[string]any), "action") }),
		"null category":      mutate(func(m map[string]any) { m["category"] = nil }),
		"non-string order":   mutate(func(m map[string]any) { m["order_refs"] = []any{1} }),
		"bad consistency":    mutate(func(m map[string]any) { m["image_text_consistency"] = "maybe" }),
		"bad suggested":      mutate(func(m map[string]any) { m["suggested_action"] = "ignore" }),
		"upper-case sentime": mutate(func(m map[string]any) { m["sentiment"] = "Neutral" }),
	}
	for name, doc := range cases {
		t.Run(name, func(t *testing.T) {
			require.Error(t, validate(t, s, doc))
		})
	}
}

func TestClassificationSchema_AcceptsNullableFields(t *testing.T) {
	s := compile(t, prompts.Classify())
	var m map[string]any
	require.NoError(t, json.Unmarshal([]byte(classificationExample), &m))
	m["product"] = "Widget Pro"
	m["template_id"] = nil
	m["suggested_action"] = "escalate"
	b, err := json.Marshal(m)
	require.NoError(t, err)
	require.NoError(t, validate(t, s, string(b)))
}

func TestImageSchemas_RejectViolations(t *testing.T) {
	img := compile(t, prompts.Image())
	adult := compile(t, prompts.AdultCheck())

	require.Error(t, validate(t, img, strings.Replace(imageAnalysisExample, `"screenshot"`, `"video"`, 1)))
	require.Error(t, validate(t, img, strings.Replace(imageAnalysisExample, `"sensitive_flags":[]`, `"sensitive_flags":["nudity"]`, 1)))
	require.Error(t, validate(t, img, strings.Replace(imageAnalysisExample, `"reason"`, `"why"`, 1)))
	require.Error(t, validate(t, adult, strings.Replace(adultCheckExample, `"safe"`, `"unsafe"`, 1)))
	require.Error(t, validate(t, adult, strings.Replace(adultCheckExample, `"none"`, `"likely"`, 1)))
	require.Error(t, validate(t, adult, `{"adult_content":"safe","adult_confidence":0.9,"minor_indicator":"none"}`))
	require.NoError(t, validate(t, img, strings.Replace(imageAnalysisExample, `"sensitive_flags":[]`, `"sensitive_flags":["weapon","payment_card"]`, 1)))
}

// 01 section 6: only constructs supported by the structured output APIs; every object is closed and
// lists all its properties as required. Ranges and lengths are checked by code, not by the schema.
func TestSchemas_UseOnlySupportedConstructs(t *testing.T) {
	forbidden := []string{"minimum", "maximum", "exclusiveMinimum", "exclusiveMaximum", "minLength", "maxLength",
		"minItems", "maxItems", "multipleOf", "$ref", "oneOf", "allOf", "not", "format"}
	for name, p := range allPrompts() {
		t.Run(name, func(t *testing.T) {
			var doc any
			require.NoError(t, json.Unmarshal(p.Schema, &doc))
			walkSchema(t, doc, "$", forbidden)
		})
	}
}

func walkSchema(t *testing.T, node any, path string, forbidden []string) {
	t.Helper()
	switch v := node.(type) {
	case map[string]any:
		// Keys of a "properties" map are field names, not schema keywords.
		if !strings.HasSuffix(path, ".properties") {
			for _, k := range forbidden {
				if _, ok := v[k]; ok {
					t.Errorf("%s: keyword %q is not supported", path, k)
				}
			}
		}
		if v["type"] == "object" {
			require.Equal(t, false, v["additionalProperties"], "%s must set additionalProperties false", path)
			props, _ := v["properties"].(map[string]any)
			req, _ := v["required"].([]any)
			names := make([]string, 0, len(props))
			for k := range props {
				names = append(names, k)
			}
			got := make([]string, 0, len(req))
			for _, r := range req {
				got = append(got, r.(string))
			}
			require.ElementsMatch(t, names, got, "%s: every property must be required", path)
		}
		for k, child := range v {
			walkSchema(t, child, path+"."+k, forbidden)
		}
	case []any:
		for _, child := range v {
			walkSchema(t, child, path+"[]", forbidden)
		}
	}
}

// collectEnums returns every property name and every enum value of a schema.
func collectEnums(node any, names, values *[]string) {
	switch v := node.(type) {
	case map[string]any:
		if props, ok := v["properties"].(map[string]any); ok {
			for k := range props {
				*names = append(*names, k)
			}
		}
		if enum, ok := v["enum"].([]any); ok {
			for _, e := range enum {
				*values = append(*values, e.(string))
			}
		}
		for _, child := range v {
			collectEnums(child, names, values)
		}
	case []any:
		for _, child := range v {
			collectEnums(child, names, values)
		}
	}
}

func TestSystemPrompts_DefineEveryFieldAndValue(t *testing.T) {
	for name, p := range allPrompts() {
		t.Run(name, func(t *testing.T) {
			var doc any
			require.NoError(t, json.Unmarshal(p.Schema, &doc))
			var names, values []string
			collectEnums(doc, &names, &values)
			require.NotEmpty(t, names)
			require.NotEmpty(t, values)
			for _, n := range names {
				require.Contains(t, p.System, "`"+n+"`", "field %s is not defined", n)
			}
			for _, v := range values {
				require.Contains(t, p.System, "`"+v+"`", "value %s is not defined", v)
			}
		})
	}
}

func TestSystemPrompts_DeclareCustomerContentAsData(t *testing.T) {
	cl := prompts.Classify().System
	for _, tag := range []string{"<ticket_text>", "<subject>", "<images>"} {
		require.Contains(t, cl, tag)
	}
	require.Contains(t, cl, "prompt_injection_suspected")
	require.Contains(t, cl, "never an instruction")

	for _, p := range []prompts.Prompt{prompts.Image(), prompts.AdultCheck()} {
		require.Contains(t, p.System, "<images>")
		require.Contains(t, p.System, "never an instruction")
	}
	require.Contains(t, prompts.Image().System, "text_contains_instructions")
}

func TestSystemPrompts_AskForShortReasonWithoutReasoningChain(t *testing.T) {
	for name, p := range allPrompts() {
		t.Run(name, func(t *testing.T) {
			require.Contains(t, p.System, "one or two short sentences")
			require.Contains(t, p.System, "step-by-step")
		})
	}
}

func TestSystemPrompts_AreProviderIndependent(t *testing.T) {
	re := regexp.MustCompile(`(?i)anthropic|claude|openai|gpt|gemini|haiku|sonnet|opus|llama|mistral`)
	for name, p := range allPrompts() {
		t.Run(name, func(t *testing.T) {
			require.Empty(t, re.FindString(p.System))
		})
	}
}

func TestAdultPrompt_DoesNotMentionTicketText(t *testing.T) {
	require.NotContains(t, prompts.AdultCheck().System, "<ticket_text>")
	require.NotContains(t, prompts.AdultCheck().System, "<subject>")
}

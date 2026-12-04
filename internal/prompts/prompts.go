// Package prompts holds the versioned system prompts and JSON schemas of the LLM steps, embedded
// into the binary. It is a leaf package: it imports nothing from this module. The files are
// provider-independent; adapters pass them to their API as they see fit.
//
// A prompt or schema file may change only together with a new version name and a regenerated
// manifest.json: Verify (and the manifest test) fails on any difference between the files and the
// SHA-256 sums recorded in the manifest.
package prompts

import (
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"sort"
)

//go:embed manifest.json classify image adult schemas
var files embed.FS

// Versions of the prompts and schemas (the keys of manifest.json).
const (
	ClassifyVersion = "classify.v1"
	ImageVersion    = "image.v1"
	AdultVersion    = "adult.v1"

	ClassificationSchemaName = "classification.v1"
	ImageAnalysisSchemaName  = "image_analysis.v1"
	AdultCheckSchemaName     = "adult_check.v1"
)

// Prompt is one step definition: a system prompt together with the response schema it expects.
type Prompt struct {
	// Version is the prompt version, for example "classify.v1".
	Version string
	// System is the system prompt text.
	System string
	// SchemaName is the response schema name, for example "classification.v1".
	SchemaName string
	// Schema is the JSON schema document of the response. The caller must not modify it.
	Schema []byte
}

// Manifest lists every prompt and schema file with its SHA-256.
type Manifest struct {
	ManifestVersion int                  `json:"manifest_version"`
	Prompts         map[string]FileEntry `json:"prompts"`
	Schemas         map[string]FileEntry `json:"schemas"`
}

// FileEntry is one manifest row.
type FileEntry struct {
	File   string `json:"file"`
	SHA256 string `json:"sha256"`
}

// Classify returns the ticket classification prompt (schema classification.v1).
func Classify() Prompt {
	return mustPrompt(ClassifyVersion, "classify/v1/system.md", ClassificationSchemaName, "schemas/classification.v1.json")
}

// Image returns the image analysis prompt (schema image_analysis.v1).
func Image() Prompt {
	return mustPrompt(ImageVersion, "image/v1/system.md", ImageAnalysisSchemaName, "schemas/image_analysis.v1.json")
}

// AdultCheck returns the independent adult-content check prompt (schema adult_check.v1).
func AdultCheck() Prompt {
	return mustPrompt(AdultVersion, "adult/v1/system.md", AdultCheckSchemaName, "schemas/adult_check.v1.json")
}

// FS returns the embedded files (read-only), for tests and tooling.
func FS() fs.FS { return files }

// Verify checks the embedded files against the embedded manifest.
func Verify() error { return VerifyFS(files) }

// VerifyFS checks that every file listed in manifest.json of fsys exists and has the recorded
// SHA-256, and that fsys holds no prompt or schema file the manifest does not list.
func VerifyFS(fsys fs.FS) error {
	raw, err := fs.ReadFile(fsys, "manifest.json")
	if err != nil {
		return fmt.Errorf("read manifest: %w", err)
	}
	var m Manifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return fmt.Errorf("parse manifest: %w", err)
	}
	listed := map[string]bool{}
	for _, group := range []map[string]FileEntry{m.Prompts, m.Schemas} {
		for _, name := range sortedKeys(group) {
			e := group[name]
			data, err := fs.ReadFile(fsys, e.File)
			if err != nil {
				return fmt.Errorf("manifest entry %q: %w", name, err)
			}
			sum := sha256.Sum256(data)
			if got := hex.EncodeToString(sum[:]); got != e.SHA256 {
				return fmt.Errorf("manifest entry %q: %s changed (sha256 %s, manifest %s): bump the version and regenerate manifest.json",
					name, e.File, got, e.SHA256)
			}
			listed[e.File] = true
		}
	}
	for _, dir := range []string{"classify", "image", "adult", "schemas"} {
		err := fs.WalkDir(fsys, dir, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if !d.IsDir() && !listed[path] {
				return fmt.Errorf("file %s is not listed in manifest.json", path)
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	return nil
}

func mustPrompt(version, systemFile, schemaName, schemaFile string) Prompt {
	system, err := files.ReadFile(systemFile)
	if err != nil {
		panic(fmt.Sprintf("prompts: embedded file missing: %v", err))
	}
	schema, err := files.ReadFile(schemaFile)
	if err != nil {
		panic(fmt.Sprintf("prompts: embedded file missing: %v", err))
	}
	return Prompt{Version: version, System: string(system), SchemaName: schemaName, Schema: schema}
}

func sortedKeys(m map[string]FileEntry) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

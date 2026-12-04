package fake

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Step is one scripted answer. Exactly one kind applies, in this order: Error, BlockUntilCancelled,
// Wait, otherwise a response (Body or Raw, possibly both empty for a refusal).
type Step struct {
	// Provider binds the step to one provider instance (script mode, "fake_alt"); empty = any.
	Provider string `json:"provider,omitempty"`
	// StopReason is end_turn (default), max_tokens, refusal or other.
	StopReason string `json:"stop_reason,omitempty"`
	// Body is the response object, sent as compact JSON.
	Body json.RawMessage `json:"body,omitempty"`
	// Raw is the response text sent as is (invalid JSON, a cut-off body, an empty refusal).
	Raw string `json:"raw,omitempty"`
	// Error makes the call fail with this kind: timeout, network_error, rate_limited,
	// server_error, overloaded, auth_error or client_error.
	Error string `json:"error,omitempty"`
	// RetryAfterS is the retry-after value of an error step, in seconds.
	RetryAfterS int `json:"retry_after_s,omitempty"`
	// BlockUntilCancelled blocks the call until the context ends.
	BlockUntilCancelled bool `json:"block_until_cancelled,omitempty"`
	// Usage overrides the computed token usage of a response step.
	Usage *StepUsage `json:"usage,omitempty"`
	// Wait (Go API only) blocks the call until the channel is closed or the context ends, then
	// answers like a response step. It lets a test hold calls in flight without sleeping.
	Wait <-chan struct{} `json:"-"`
}

// StepUsage is an explicit token usage.
type StepUsage struct {
	Input     int `json:"input"`
	Output    int `json:"output"`
	CacheRead int `json:"cache_read,omitempty"`
}

// Script maps a response key (see Key) to the steps answering consecutive calls with that key.
// The last step repeats.
type Script map[string][]Step

var errorKinds = map[string]bool{
	"timeout": true, "network_error": true, "rate_limited": true, "server_error": true,
	"overloaded": true, "auth_error": true, "client_error": true,
}

var stopReasons = map[string]bool{"": true, "end_turn": true, "max_tokens": true, "refusal": true, "other": true}

// Validate reports an inconsistent step.
func (s Step) Validate() error {
	if !stopReasons[s.StopReason] {
		return fmt.Errorf("fake: unknown stop_reason %q", s.StopReason)
	}
	if len(s.Body) > 0 && s.Raw != "" {
		return fmt.Errorf("fake: step has both body and raw")
	}
	if len(s.Body) > 0 && !json.Valid(s.Body) {
		return fmt.Errorf("fake: step body is not valid JSON")
	}
	if s.RetryAfterS < 0 {
		return fmt.Errorf("fake: retry_after_s must not be negative")
	}
	if s.Usage != nil && (s.Usage.Input < 0 || s.Usage.Output < 0 || s.Usage.CacheRead < 0) {
		return fmt.Errorf("fake: usage must not be negative")
	}
	kinds := 0
	if s.Error != "" {
		kinds++
		if !errorKinds[s.Error] {
			return fmt.Errorf("fake: unknown error kind %q", s.Error)
		}
	}
	if s.BlockUntilCancelled {
		kinds++
	}
	if s.Wait != nil {
		kinds++
	}
	if kinds > 1 {
		return fmt.Errorf("fake: step mixes error, block_until_cancelled and wait")
	}
	if (s.Error != "" || s.BlockUntilCancelled) && (len(s.Body) > 0 || s.Raw != "" || s.StopReason != "") {
		return fmt.Errorf("fake: an error or blocking step must not carry a response")
	}
	return nil
}

func validateScript(sc Script) error {
	for key, steps := range sc {
		if key == "" {
			return fmt.Errorf("fake: empty response key")
		}
		if len(steps) == 0 {
			return fmt.Errorf("fake: key %s has no steps", key)
		}
		for i, st := range steps {
			if err := st.Validate(); err != nil {
				return fmt.Errorf("key %s step %d: %w", key, i, err)
			}
		}
	}
	return nil
}

// LoadFixtures reads a fixture directory: every "<key>.json" file holds the steps of that key, as
// a JSON array of steps or one step object. Other files and subdirectories are ignored.
func LoadFixtures(dir string) (Script, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("fake: read fixtures dir: %w", err)
	}
	sc := Script{}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		key := strings.TrimSuffix(e.Name(), ".json")
		data, err := os.ReadFile(filepath.Join(dir, e.Name())) //nolint:gosec // path from operator config
		if err != nil {
			return nil, fmt.Errorf("fake: read fixture %s: %w", e.Name(), err)
		}
		steps, err := parseSteps(data)
		if err != nil {
			return nil, fmt.Errorf("fake: fixture %s: %w", e.Name(), err)
		}
		sc[key] = steps
	}
	return sc, nil
}

func parseSteps(data []byte) ([]Step, error) {
	data = bytes.TrimSpace(data)
	var steps []Step
	if len(data) > 0 && data[0] == '{' {
		steps = make([]Step, 1)
		if err := decodeStrict(data, &steps[0]); err != nil {
			return nil, err
		}
		return steps, nil
	}
	if err := decodeStrict(data, &steps); err != nil {
		return nil, err
	}
	return steps, nil
}

func decodeStrict(data []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return fmt.Errorf("decode steps: %w", err)
	}
	return nil
}

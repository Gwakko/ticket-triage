package config

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"reflect"
	"sort"
	"strings"
	"time"

	"github.com/Gwakko/ticket-triage/internal/usecase/routing"
)

// The JSON shape of config/routing.json (03 section 6.8). These types carry the tags; the routing
// package has none. A field the shape does not have, for example api_key, is a parse error.

type routingFile struct {
	RoutingVersion string                  `json:"routing_version"`
	Providers      map[string]providerFile `json:"providers"`
	Routes         map[string]routeFile    `json:"routes"`
	Stages         map[string]*string      `json:"stages"`
}

type providerFile struct {
	Adapter     string               `json:"adapter"`
	APIKeyEnv   string               `json:"api_key_env"`
	Endpoint    string               `json:"endpoint"`
	MaxInflight int                  `json:"max_inflight"`
	Breaker     *breakerFile         `json:"breaker"`
	Models      map[string]modelFile `json:"models"`
	Extra       map[string]string    `json:"extra"`
}

type modelFile struct {
	Capabilities []string `json:"capabilities"`
}

type breakerFile struct {
	Failures int    `json:"failures"`
	Open     string `json:"open"`
	OpenMax  string `json:"open_max"`
}

type paramsFile struct {
	Effort      *string  `json:"effort"`
	MaxTokens   int      `json:"max_tokens"`
	Temperature *float64 `json:"temperature"`
}

type routeFile struct {
	Provider    string       `json:"provider"`
	Model       string       `json:"model"`
	Params      paramsFile   `json:"params"`
	Timeout     string       `json:"timeout"`
	Retries     int          `json:"retries"`
	TokenBudget int          `json:"token_budget"`
	MaxInflight int          `json:"max_inflight"`
	Breaker     *breakerFile `json:"breaker"`
	Fallback    []string     `json:"fallback"`
}

// LoadRouting reads the routing file, parses it and runs routing.Validate (V1 to V8 and the pure
// part of V9). adapters is the catalog of adapter kinds registered in the composition root; the
// checks that need the process (factories, secrets in the environment, the Models API) are made
// by internal/app. The error is a routing.Errors carrying the JSON path and code of every problem.
func LoadRouting(path string, adapters routing.AdapterCatalog) (routing.Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return routing.Config{}, fmt.Errorf("read routing file %s: %w", path, err)
	}
	cfg, err := ParseRouting(data)
	if err != nil {
		return routing.Config{}, err
	}
	if err := routing.Validate(cfg, adapters); err != nil {
		return routing.Config{}, err
	}
	return cfg, nil
}

// ParseRouting parses the contents of a routing file: unknown fields, wrong types, durations that
// are not Go duration strings and any string value with the prefix "sk-" are rejected, and the
// SHA-256 of the contents is recorded. It does not run routing.Validate.
// Errors are routing.Errors; they never contain the rejected values.
func ParseRouting(data []byte) (routing.Config, error) {
	var generic any
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	if err := dec.Decode(&generic); err != nil {
		return routing.Config{}, routing.NewErrors([]routing.Error{{
			Code: routing.CodeInvalidJSON, Path: "$", Message: jsonProblem(err),
		}})
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return routing.Config{}, routing.NewErrors([]routing.Error{{
			Code: routing.CodeInvalidJSON, Path: "$", Message: "unexpected data after the JSON document",
		}})
	}

	var problems []routing.Error
	unknownFields(&problems, "", generic, reflect.TypeFor[routingFile]())
	secretStrings(&problems, "", generic)
	if len(problems) > 0 {
		return routing.Config{}, routing.NewErrors(problems)
	}

	var file routingFile
	strict := json.NewDecoder(bytes.NewReader(data))
	strict.DisallowUnknownFields()
	if err := strict.Decode(&file); err != nil {
		var typeErr *json.UnmarshalTypeError
		if errors.As(err, &typeErr) {
			return routing.Config{}, routing.NewErrors([]routing.Error{{
				Code: routing.CodeInvalidValue, Path: typeErr.Field,
				Message: fmt.Sprintf("expected %s", typeErr.Type),
			}})
		}
		return routing.Config{}, routing.NewErrors([]routing.Error{{
			Code: routing.CodeInvalidJSON, Path: "$", Message: jsonProblem(err),
		}})
	}

	cfg := file.build(&problems)
	if len(problems) > 0 {
		return routing.Config{}, routing.NewErrors(problems)
	}
	cfg.SHA256 = sha256.Sum256(data)
	return cfg, nil
}

// jsonProblem describes a syntax problem without echoing document contents.
func jsonProblem(err error) string {
	var syn *json.SyntaxError
	if errors.As(err, &syn) {
		return fmt.Sprintf("syntax error at byte %d", syn.Offset)
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return "unexpected end of the document"
	}
	return "not a valid JSON document"
}

func (f routingFile) build(problems *[]routing.Error) routing.Config {
	cfg := routing.Config{
		RoutingVersion: f.RoutingVersion,
		Providers:      make(map[string]routing.Provider, len(f.Providers)),
		Routes:         make(map[routing.RouteID]routing.Route, len(f.Routes)),
		Stages:         make(map[routing.Stage]*routing.RouteID, len(f.Stages)),
	}
	for name, p := range f.Providers {
		base := "providers." + name
		prov := routing.Provider{
			Name: name, Adapter: p.Adapter, APIKeyEnv: p.APIKeyEnv, Endpoint: p.Endpoint,
			MaxInflight: p.MaxInflight, Extra: p.Extra,
			Models: make(map[string]routing.ModelInfo, len(p.Models)),
		}
		if p.Breaker != nil {
			prov.Breaker = p.Breaker.build(base+".breaker", problems)
		}
		for model, m := range p.Models {
			info := routing.ModelInfo{}
			for _, c := range m.Capabilities {
				info.Capabilities = append(info.Capabilities, routing.Capability(c))
			}
			prov.Models[model] = info
		}
		cfg.Providers[name] = prov
	}
	for id, r := range f.Routes {
		base := "routes." + id
		route := routing.Route{
			ID: routing.RouteID(id), Provider: r.Provider, Model: r.Model,
			Params:  routing.Params{Effort: r.Params.Effort, MaxTokens: r.Params.MaxTokens, Temperature: r.Params.Temperature},
			Timeout: duration(problems, base+".timeout", r.Timeout),
			Retries: r.Retries, TokenBudget: r.TokenBudget, MaxInflight: r.MaxInflight,
		}
		if r.Breaker != nil {
			b := r.Breaker.build(base+".breaker", problems)
			route.Breaker = &b
		}
		for _, fb := range r.Fallback {
			route.Fallback = append(route.Fallback, routing.RouteID(fb))
		}
		cfg.Routes[route.ID] = route
	}
	for stage, route := range f.Stages {
		if route == nil {
			cfg.Stages[routing.Stage(stage)] = nil
			continue
		}
		id := routing.RouteID(*route)
		cfg.Stages[routing.Stage(stage)] = &id
	}
	return cfg
}

func (b breakerFile) build(path string, problems *[]routing.Error) routing.Breaker {
	return routing.Breaker{
		Failures: b.Failures,
		Open:     duration(problems, path+".open", b.Open),
		OpenMax:  duration(problems, path+".open_max", b.OpenMax),
	}
}

// duration parses a Go duration string. An empty string is zero (routing.Validate rejects it where
// a positive duration is required).
func duration(problems *[]routing.Error, path, s string) time.Duration {
	if s == "" {
		return 0
	}
	d, err := time.ParseDuration(s)
	if err != nil {
		*problems = append(*problems, routing.Error{
			Code: routing.CodeInvalidDuration, Path: path, Message: `must be a Go duration string such as "60s"`,
		})
		return 0
	}
	return d
}

// unknownFields reports every object key the JSON shape of t does not have.
func unknownFields(problems *[]routing.Error, path string, value any, t reflect.Type) {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	switch v := value.(type) {
	case map[string]any:
		switch t.Kind() {
		case reflect.Struct:
			fields := jsonFields(t)
			for _, key := range sortedKeys(v) {
				ft, ok := fields[key]
				if !ok {
					*problems = append(*problems, routing.Error{
						Code: routing.CodeUnknownField, Path: join(path, key), Message: "unknown field",
					})
					continue
				}
				unknownFields(problems, join(path, key), v[key], ft)
			}
		case reflect.Map:
			for _, key := range sortedKeys(v) {
				unknownFields(problems, join(path, key), v[key], t.Elem())
			}
		}
	case []any:
		if t.Kind() == reflect.Slice {
			for i, item := range v {
				unknownFields(problems, fmt.Sprintf("%s[%d]", path, i), item, t.Elem())
			}
		}
	}
}

func jsonFields(t reflect.Type) map[string]reflect.Type {
	out := make(map[string]reflect.Type, t.NumField())
	for i := range t.NumField() {
		f := t.Field(i)
		name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
		if name == "" || name == "-" {
			continue
		}
		out[name] = f.Type
	}
	return out
}

// secretStrings reports every string value with the prefix "sk-" (03 section 6.8, rule 3).
func secretStrings(problems *[]routing.Error, path string, value any) {
	switch v := value.(type) {
	case string:
		if routing.HasSecretPrefix(v) {
			*problems = append(*problems, routing.Error{
				Code: routing.CodeSecretInConfig, Path: path,
				Message: "the value looks like an API key; keys come only from the environment",
			})
		}
	case map[string]any:
		for _, key := range sortedKeys(v) {
			secretStrings(problems, join(path, key), v[key])
		}
	case []any:
		for i, item := range v {
			secretStrings(problems, fmt.Sprintf("%s[%d]", path, i), item)
		}
	}
}

func join(path, key string) string {
	if path == "" {
		return key
	}
	return path + "." + key
}

func sortedKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// RoutingLockEntry is one line of config/routing.lock: the version and the SHA-256 of one file.
// The policy lock has the same line format.
type RoutingLockEntry struct {
	Version string
	SHA256  string
}

// ParseRoutingLock parses a lock file. Each non-empty line that does not start with '#' is
// "<file> <routing_version> <sha256 hex>", for example
// "config/routing.json r1 7d43e7...". The hash is that of the file's bytes.
func ParseRoutingLock(data []byte) (map[string]RoutingLockEntry, error) {
	return parseLock("routing", data)
}

func parseLock(label string, data []byte) (map[string]RoutingLockEntry, error) {
	out := map[string]RoutingLockEntry{}
	for i, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) != 3 {
			return nil, fmt.Errorf("%s lock line %d: want <file> <%s_version> <sha256>", label, i+1, label)
		}
		if _, err := hex.DecodeString(fields[2]); err != nil || len(fields[2]) != 2*sha256.Size {
			return nil, fmt.Errorf("%s lock line %d: sha256 must be %d hex characters", label, i+1, 2*sha256.Size)
		}
		if _, dup := out[fields[0]]; dup {
			return nil, fmt.Errorf("%s lock line %d: %s is listed twice", label, i+1, fields[0])
		}
		out[fields[0]] = RoutingLockEntry{Version: fields[1], SHA256: fields[2]}
	}
	return out, nil
}

// VerifyRoutingLock checks that the contents of the routing file called name match its lock entry:
// the same routing_version and the same SHA-256. Changing a file requires a new routing_version
// and a new lock line, so a version never names two different files (03 section 6.8, rule 1).
func VerifyRoutingLock(lock []byte, name string, contents []byte) error {
	return verifyLock("routing", lock, name, contents)
}

func verifyLock(label string, lock []byte, name string, contents []byte) error {
	versionKey := label + "_version"
	entries, err := parseLock(label, lock)
	if err != nil {
		return err
	}
	entry, ok := entries[name]
	if !ok {
		return fmt.Errorf("%s lock has no entry for %s", label, name)
	}
	var head map[string]json.RawMessage
	if err := json.Unmarshal(contents, &head); err != nil {
		return fmt.Errorf("%s: %s", name, jsonProblem(err))
	}
	var version string
	if raw, ok := head[versionKey]; ok {
		if err := json.Unmarshal(raw, &version); err != nil {
			return fmt.Errorf("%s: %s is not a string", name, versionKey)
		}
	}
	sum := sha256.Sum256(contents)
	got := hex.EncodeToString(sum[:])
	switch {
	case version != entry.Version && got != entry.SHA256:
		return fmt.Errorf("%s changed: lock has %s %s, file is %s %s; update the lock", name, entry.Version, entry.SHA256, version, got)
	case version != entry.Version:
		return fmt.Errorf("%s: %s is %q, lock has %q", name, versionKey, version, entry.Version)
	case got != entry.SHA256:
		return fmt.Errorf("%s changed without a new %s (%s): bump %s and update the lock (sha256 %s)", name, versionKey, version, versionKey, got)
	}
	return nil
}

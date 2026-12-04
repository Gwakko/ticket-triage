package routing

import (
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"
)

// Limits of route parameters (03 section 6.9, V5, and 6.6).
const (
	MaxTokensLimit  = 128000
	MaxTimeout      = 10 * time.Minute
	MinRetries      = 1
	MaxRetries      = 5
	MaxFallbackPlan = 3
	secretPrefix    = "sk-"
)

var (
	versionPattern   = regexp.MustCompile(`^r[0-9]+$`)
	secretEnvPattern = regexp.MustCompile(`^[A-Z][A-Z0-9_]*_(API_KEY|SECRET)$`)
	efforts          = []string{"low", "medium", "high", "xhigh", "max"}
)

// ValidSecretEnvName reports whether name is an allowed name of a secret variable (00 section 7).
func ValidSecretEnvName(name string) bool { return secretEnvPattern.MatchString(name) }

// HasSecretPrefix reports whether a string value looks like a pasted API key (03 section 6.8, rule 3).
func HasSecretPrefix(s string) bool { return strings.HasPrefix(s, secretPrefix) }

// Validate runs the checks V1 to V8 and the pure part of V9 of 03 section 6.9 over the whole
// configuration and returns every problem it finds as Errors (nil when there is none).
// V1 lock comparison, the factory table, the presence of secrets in the environment (V9), the
// cross-check with the policy (V10) and the Models API (V11) belong to other packages.
//
// Routes no stage reaches are checked by V2 to V6 only: V4 (capabilities), V7 (kinds) and the
// api_key_env requirement of V9 concern reachable routes.
func Validate(cfg Config, adapters AdapterCatalog) error {
	if adapters == nil {
		adapters = StaticCatalog{}
	}
	v := &validator{cfg: cfg, adapters: adapters}
	v.version()
	v.stages()
	v.providers()
	v.routes()
	v.graph()
	v.reachable()
	return NewErrors(v.errs)
}

type validator struct {
	cfg      Config
	adapters AdapterCatalog
	errs     []Error
}

func (v *validator) add(code Code, path, format string, args ...any) {
	v.errs = append(v.errs, Error{Code: code, Path: path, Message: fmt.Sprintf(format, args...)})
}

// V1: routing_version (the lock comparison is a test).
func (v *validator) version() {
	if !versionPattern.MatchString(v.cfg.RoutingVersion) {
		v.add(CodeRoutingVersionInvalid, "routing_version", "must match ^r[0-9]+$")
	}
}

// V8: stages.
func (v *validator) stages() {
	names := make([]string, 0, len(v.cfg.Stages))
	for s := range v.cfg.Stages {
		names = append(names, string(s))
	}
	sort.Strings(names)
	for _, name := range names {
		if !Stage(name).Valid() {
			v.add(CodeStageUnknown, "stages."+name, "unknown stage")
		}
	}
	for _, stage := range allStages {
		path := "stages." + string(stage)
		route, present := v.cfg.Stages[stage]
		switch {
		case !present:
			v.add(CodeStageMissing, path, "the stage must be listed (null switches an optional stage off)")
		case route == nil && stage.Required():
			v.add(CodeStageMissing, path, "the stage is required and must not be null")
		case route != nil:
			if _, ok := v.cfg.Routes[*route]; !ok {
				v.add(CodeUnknownRoute, path, "route %q does not exist", string(*route))
			}
		}
	}
}

func (v *validator) providers() {
	reach := v.reachableProviders()
	for _, name := range sortedKeys(v.cfg.Providers) {
		p := v.cfg.Providers[name]
		base := "providers." + name
		spec, known := v.adapters.Adapter(p.Adapter)
		if !known {
			v.add(CodeUnknownAdapter, base+".adapter", "adapter kind %q is not registered", p.Adapter)
		}
		if p.MaxInflight < 1 {
			v.add(CodeParamOutOfRange, base+".max_inflight", "must be at least 1")
		}
		v.breaker(base+".breaker", p.Breaker)

		if p.APIKeyEnv != "" && !HasSecretPrefix(p.APIKeyEnv) && !ValidSecretEnvName(p.APIKeyEnv) {
			v.add(CodeSecretEnvInvalid, base+".api_key_env", "must match %s", secretEnvPattern.String())
		}
		if known && spec.RequiresAPIKey && p.APIKeyEnv == "" && reach[name] {
			v.add(CodeSecretEnvInvalid, base+".api_key_env", "the adapter needs an API key variable name")
		}
		v.noSecret(base+".api_key_env", p.APIKeyEnv)
		v.noSecret(base+".endpoint", p.Endpoint)
		if known && p.Endpoint != "" && !spec.SupportsEndpoint {
			v.add(CodeParamUnsupported, base+".endpoint", "adapter %q does not support an endpoint", p.Adapter)
		}
		for _, key := range sortedKeys(p.Extra) {
			v.noSecret(base+".extra."+key, p.Extra[key])
			if known && !spec.AcceptsExtra(key) {
				v.add(CodeParamUnsupported, base+".extra."+key, "adapter %q does not know this parameter", p.Adapter)
			}
		}
		for _, model := range sortedKeys(p.Models) {
			v.noSecret(base+".models."+model, model)
			for i, c := range p.Models[model].Capabilities {
				path := fmt.Sprintf("%s.models.%s.capabilities[%d]", base, model, i)
				switch {
				case !c.Valid():
					v.add(CodeCapabilityUnknown, path, "unknown capability %q", string(c))
				case known && !spec.HasCapability(c):
					v.add(CodeCapabilityUnsupported, path, "adapter %q cannot provide %q", p.Adapter, string(c))
				}
			}
		}
	}
}

func (v *validator) breaker(path string, b Breaker) {
	if b.Failures < 1 {
		v.add(CodeParamOutOfRange, path+".failures", "must be at least 1")
	}
	if b.Open <= 0 {
		v.add(CodeParamOutOfRange, path+".open", "must be a positive duration")
	}
	if b.OpenMax < b.Open {
		v.add(CodeParamOutOfRange, path+".open_max", "must not be shorter than open")
	}
}

// noSecret is the pure part of V9: a value that looks like a key must not be in the file.
func (v *validator) noSecret(path, value string) {
	if HasSecretPrefix(value) {
		v.add(CodeSecretInConfig, path, "the value looks like an API key; keys come only from the environment")
	}
}

// V2 (provider), V3, V5 for every route, used or not.
func (v *validator) routes() {
	for _, id := range sortedRouteIDs(v.cfg.Routes) {
		r := v.cfg.Routes[id]
		base := "routes." + string(id)
		if !id.Valid() {
			v.add(CodeRouteIDInvalid, base, "route id must match ^[a-z0-9][a-z0-9._-]{0,63}$")
		}
		p, providerOK := v.cfg.Providers[r.Provider]
		if !providerOK {
			v.add(CodeUnknownProvider, base+".provider", "provider %q is not defined", r.Provider)
		}
		var model ModelInfo
		modelOK := false
		if providerOK {
			model, modelOK = p.Models[r.Model]
			if !modelOK {
				v.add(CodeUnknownModel, base+".model", "model %q is not in the catalog of provider %q", r.Model, r.Provider)
			}
		}
		spec, adapterOK := v.adapters.Adapter(p.Adapter)

		// params
		if e := r.Params.Effort; e != nil && providerOK && modelOK && adapterOK {
			switch {
			case !spec.AcceptsParam(ParamEffort) || !model.Has(CapEffort):
				v.add(CodeParamUnsupported, base+".params.effort", "the adapter or the model does not support effort")
			case !slices.Contains(efforts, *e):
				v.add(CodeParamOutOfRange, base+".params.effort", "must be one of %s", strings.Join(efforts, ", "))
			}
		} else if e != nil && !slices.Contains(efforts, *e) {
			v.add(CodeParamOutOfRange, base+".params.effort", "must be one of %s", strings.Join(efforts, ", "))
		}
		if r.Params.Temperature != nil && providerOK && modelOK && adapterOK &&
			(!spec.AcceptsParam(ParamTemperature) || !model.Has(CapSampling)) {
			v.add(CodeParamUnsupported, base+".params.temperature",
				"the adapter does not accept temperature or the model has no sampling capability")
		}
		if r.Params.MaxTokens < 1 || r.Params.MaxTokens > MaxTokensLimit {
			v.add(CodeParamOutOfRange, base+".params.max_tokens", "must be in [1, %d]", MaxTokensLimit)
		}
		if r.Timeout <= 0 || r.Timeout > MaxTimeout {
			v.add(CodeParamOutOfRange, base+".timeout", "must be in (0, %s]", MaxTimeout)
		}
		if r.Retries < MinRetries || r.Retries > MaxRetries {
			v.add(CodeParamOutOfRange, base+".retries", "must be in [%d, %d]", MinRetries, MaxRetries)
		}
		if r.TokenBudget <= r.Params.MaxTokens {
			v.add(CodeParamOutOfRange, base+".token_budget", "must be greater than max_tokens")
		}
		if r.MaxInflight < 0 {
			v.add(CodeParamOutOfRange, base+".max_inflight", "must not be negative")
		} else if providerOK && r.MaxInflight > p.MaxInflight {
			v.add(CodeParamOutOfRange, base+".max_inflight", "must not exceed the provider limit of %d", p.MaxInflight)
		}
		if r.Breaker != nil {
			v.breaker(base+".breaker", *r.Breaker)
		}
	}
}

// V6: the fallback graph over all routes.
func (v *validator) graph() {
	ids := sortedRouteIDs(v.cfg.Routes)
	for _, id := range ids {
		seen := map[RouteID]bool{}
		for i, next := range v.cfg.Routes[id].Fallback {
			path := fmt.Sprintf("routes.%s.fallback[%d]", id, i)
			if _, ok := v.cfg.Routes[next]; !ok {
				v.add(CodeFallbackUnknownRoute, path, "route %q does not exist", string(next))
			}
			if seen[next] && next != id {
				v.add(CodeFallbackCycle, path, "route %q is listed twice", string(next))
			}
			seen[next] = true
		}
	}

	const (
		inProgress = 1
		done       = 2
	)
	state := map[RouteID]int{}
	var visit func(id RouteID)
	visit = func(id RouteID) {
		state[id] = inProgress
		for i, next := range v.cfg.Routes[id].Fallback {
			if _, ok := v.cfg.Routes[next]; !ok {
				continue
			}
			path := fmt.Sprintf("routes.%s.fallback[%d]", id, i)
			switch state[next] {
			case inProgress:
				v.add(CodeFallbackCycle, path, "route %q closes a fallback cycle", string(next))
			case 0:
				visit(next)
			}
		}
		state[id] = done
	}
	for _, id := range ids {
		if state[id] == 0 {
			visit(id)
		}
	}

	for _, stage := range allStages {
		if !v.cfg.StageConfigured(stage) {
			continue
		}
		primary := *v.cfg.Stages[stage]
		if r, ok := v.cfg.Routes[primary]; ok && 1+len(r.Fallback) > MaxFallbackPlan {
			v.add(CodeFallbackTooLong, "routes."+string(primary)+".fallback",
				"the plan of stage %s has %d routes, at most %d are allowed", stage, 1+len(r.Fallback), MaxFallbackPlan)
		}
	}
}

// reachable runs the checks that concern only routes some stage uses: V4, V7 and V9.
func (v *validator) reachable() {
	kindOf := map[RouteID]StageKind{}
	missing := map[string]bool{}
	for _, stage := range allStages {
		plan := v.cfg.planOf(stage)
		for pos, id := range plan {
			r, ok := v.cfg.Routes[id]
			if !ok {
				continue
			}
			// V7: one route, one kind.
			if prev, seen := kindOf[id]; seen && prev != stage.Kind() {
				path := "stages." + string(stage)
				if pos > 0 {
					path = fmt.Sprintf("routes.%s.fallback[%d]", plan[0], pos-1)
				}
				v.add(CodeRouteKindMismatch, path,
					"route %q is used by stages of kind %s and of kind %s", string(id), prev, stage.Kind())
			} else if !seen {
				kindOf[id] = stage.Kind()
			}
			// V4: capabilities.
			p, ok := v.cfg.Providers[r.Provider]
			if !ok {
				continue
			}
			model, ok := p.Models[r.Model]
			if !ok {
				continue
			}
			need := []Capability{CapStructuredOutput}
			if stage.Kind() == KindImage {
				need = append(need, CapVision)
			} else {
				need = append(need, CapText)
			}
			for _, c := range need {
				key := string(id) + "/" + string(c)
				if !model.Has(c) && !missing[key] {
					missing[key] = true
					v.add(CodeCapabilityMissing, "routes."+string(id)+".model",
						"model %q lacks the %q capability that stage %s needs", r.Model, string(c), stage)
				}
			}
		}
	}
}

// reachableProviders returns the providers of the routes reachable from the stages.
func (v *validator) reachableProviders() map[string]bool {
	out := map[string]bool{}
	for _, stage := range allStages {
		for _, id := range v.cfg.planOf(stage) {
			if r, ok := v.cfg.Routes[id]; ok {
				out[r.Provider] = true
			}
		}
	}
	return out
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func sortedRouteIDs(m map[RouteID]Route) []RouteID {
	ids := make([]RouteID, 0, len(m))
	for id := range m {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids
}

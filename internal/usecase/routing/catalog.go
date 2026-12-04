package routing

import "slices"

// Route parameters an adapter kind may accept.
const (
	ParamEffort      = "effort"
	ParamTemperature = "temperature"
)

// AdapterSpec says what one adapter kind can do. The composition root fills the catalog from the
// registered adapters (M3.5); this package only defines it.
type AdapterSpec struct {
	// Capabilities are the capabilities a model of this adapter may declare.
	Capabilities []Capability
	// RouteParams are the route parameters the adapter accepts (ParamEffort, ParamTemperature).
	RouteParams []string
	// ExtraKeys are the keys of provider "extra" the adapter understands.
	ExtraKeys []string
	// RequiresAPIKey is true when a provider of this kind needs api_key_env.
	RequiresAPIKey bool
	// SupportsEndpoint is true when a provider of this kind accepts "endpoint".
	SupportsEndpoint bool
}

// HasCapability reports whether models of the adapter may declare c.
func (s AdapterSpec) HasCapability(c Capability) bool { return slices.Contains(s.Capabilities, c) }

// AcceptsParam reports whether the adapter accepts the route parameter.
func (s AdapterSpec) AcceptsParam(name string) bool { return slices.Contains(s.RouteParams, name) }

// AcceptsExtra reports whether the adapter understands the extra key.
func (s AdapterSpec) AcceptsExtra(key string) bool { return slices.Contains(s.ExtraKeys, key) }

// AdapterCatalog describes the adapter kinds registered in the composition root. An unknown kind
// (no factory) makes the provider invalid (V2, unknown_adapter).
type AdapterCatalog interface {
	Adapter(kind string) (AdapterSpec, bool)
}

// StaticCatalog is an AdapterCatalog backed by a map.
type StaticCatalog map[string]AdapterSpec

// Adapter implements AdapterCatalog.
func (c StaticCatalog) Adapter(kind string) (AdapterSpec, bool) {
	s, ok := c[kind]
	return s, ok
}

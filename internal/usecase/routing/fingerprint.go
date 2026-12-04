package routing

import (
	"crypto/sha256"
	"encoding/json"
	"strconv"
)

// Fingerprint is the route_fingerprint of 01 section 5.2:
// sha256(adapter_kind + "\n" + model + "\n" + canonical_json(params)).
// adapterKind is the kind of the adapter ("anthropic", "fake"), not the provider instance name.
// Only parameters that change the answer take part (effort, temperature); max_tokens does not,
// because it only truncates and truncated answers are not cached. Unset parameters are omitted.
func Fingerprint(route Route, adapterKind string) [sha256.Size]byte {
	params := map[string]any{}
	if route.Params.Effort != nil {
		params["effort"] = *route.Params.Effort
	}
	if route.Params.Temperature != nil {
		params["temperature"] = json.Number(strconv.FormatFloat(*route.Params.Temperature, 'g', -1, 64))
	}
	// json.Marshal sorts map keys and writes no spaces: that is the canonical form.
	canonical, err := json.Marshal(params)
	if err != nil {
		// Unreachable: the map holds only strings and numbers.
		panic("routing: canonical params: " + err.Error())
	}
	return sha256.Sum256([]byte(adapterKind + "\n" + route.Model + "\n" + string(canonical)))
}

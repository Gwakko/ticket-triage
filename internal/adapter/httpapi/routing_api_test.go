//go:build integration

package httpapi_test

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// walk calls fn for every object key and every string value of a decoded JSON document.
func walk(v any, key func(string), str func(string)) {
	switch x := v.(type) {
	case map[string]any:
		for k, child := range x {
			key(k)
			walk(child, key, str)
		}
	case []any:
		for _, child := range x {
			walk(child, key, str)
		}
	case string:
		str(x)
	}
}

// Covers: EC-144
func TestRoutingAPI_ShowsTheActiveRoutingWithoutAnySecret(t *testing.T) {
	const marker = "ZZ-SECRET-MARKER"
	t.Setenv("ANTHROPIC_API_KEY", marker)
	e := newEnvRouting(t, "routing.json") // the shipped routing: its providers name ANTHROPIC_API_KEY
	rec := do(e.h, http.MethodGet, "/v1/routing", reviewerToken, nil, nil)

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.NotContains(t, rec.Body.String(), marker)
	var doc map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &doc))
	forbidden := map[string]bool{"api_key_env": true, "endpoint": true, "extra": true}
	walk(doc, func(k string) { require.False(t, forbidden[k], "the key %q must not appear", k) },
		func(s string) {
			require.NotContains(t, s, marker)
			require.NotContains(t, strings.ToUpper(s), "ANTHROPIC_API_KEY")
		})
	require.Equal(t, "api_process", doc["source"])
	require.NotEmpty(t, doc["routing_version"])
	stages := doc["stages"].(map[string]any)
	classify := stages["ticket_classify"].(map[string]any)
	require.NotEmpty(t, classify["chain"], "the chain of the stage is shown")
	route := classify["chain"].([]any)[0].(map[string]any)
	require.NotEmpty(t, route["route_id"])
	require.NotNil(t, route["thresholds"], "the thresholds of the policy are shown")
	require.Contains(t, doc, "routing_versions_in_use")

	// intake: 403. Changes: 405 with Allow: GET, after authentication.
	intake := do(e.h, http.MethodGet, "/v1/routing", intakeToken, nil, nil)
	require.Equal(t, http.StatusForbidden, intake.Code)
	require.Equal(t, "forbidden", decodeProblem(t, intake).Code)
	for _, m := range []string{http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete} {
		rec := do(e.h, m, "/v1/routing", reviewerToken, nil, nil)
		require.Equal(t, http.StatusMethodNotAllowed, rec.Code, m)
		require.Equal(t, "method_not_allowed", decodeProblem(t, rec).Code, m)
		require.Equal(t, "GET", rec.Header().Get("Allow"), m)
	}
	// Authentication comes first: no token, no 405.
	require.Equal(t, http.StatusUnauthorized, do(e.h, http.MethodPost, "/v1/routing", "", nil, nil).Code)
}

func TestRoutingAPI_ListsTheRoutingVersionsOfRecentCalls(t *testing.T) {
	e := newEnv(t)
	e.runWorker(t)
	e.waitReview(t, "key-blank-001", " ")
	require.NotZero(t, e.count(t, `SELECT count(*) FROM llm_calls`))

	rec := do(e.h, http.MethodGet, "/v1/routing", reviewerToken, nil, nil)

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var doc struct {
		InUse []struct {
			RoutingVersion string `json:"routing_version"`
			Calls24h       int    `json:"calls_24h"`
		} `json:"routing_versions_in_use"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &doc))
	require.NotEmpty(t, doc.InUse)
	require.Equal(t, "r1", doc.InUse[0].RoutingVersion)
	require.Positive(t, doc.InUse[0].Calls24h)
}

// Covers: EC-143
func TestRoutingAPI_ResultsCarryTheRouteAndTheFallbackDepth(t *testing.T) {
	e := newEnvRouting(t, "routing.fake-fallback.json")
	e.runWorker(t)
	r := e.refund(t, "key-refund-01") // text and an image through the fallback chains

	for _, q := range []string{
		`SELECT count(*) FROM classifications WHERE ticket_id = $1 AND provider <> '' AND route_id <> '' AND routing_version <> '' AND fallback_depth >= 1`,
		`SELECT count(*) FROM llm_calls WHERE ticket_id = $1 AND provider <> '' AND route_id <> '' AND routing_version <> '' AND fallback_depth >= 1`,
		`SELECT count(*) FROM attachment_analyses aa JOIN attachments a ON a.id = aa.attachment_id JOIN image_analyses ia ON ia.id = aa.image_analysis_id WHERE a.ticket_id = $1 AND ia.provider <> '' AND aa.route_id <> '' AND aa.routing_version <> '' AND aa.fallback_depth >= 1`,
	} {
		require.NotZero(t, e.count(t, q, r.ticketID), q)
	}

	rec := e.get(t, reviewerToken, r.ticketID)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var got struct {
		Classification struct {
			Provider       string `json:"provider"`
			RouteID        string `json:"route_id"`
			RoutingVersion string `json:"routing_version"`
			FallbackDepth  *int   `json:"fallback_depth"`
		} `json:"classification"`
		Decision struct {
			RoutingVersions []string `json:"routing_versions"`
		} `json:"decision"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
	require.Equal(t, "fake_alt", got.Classification.Provider)
	require.NotEmpty(t, got.Classification.RouteID)
	require.Equal(t, "r1", got.Classification.RoutingVersion)
	require.NotNil(t, got.Classification.FallbackDepth)
	require.GreaterOrEqual(t, *got.Classification.FallbackDepth, 1)
	require.NotEmpty(t, got.Decision.RoutingVersions)
}

func TestServerAPI_UnknownPathsAndMethods(t *testing.T) {
	e := newEnv(t)

	unknown := do(e.h, http.MethodGet, "/v1/nothing", reviewerToken, nil, nil)
	require.Equal(t, http.StatusNotFound, unknown.Code)
	require.Equal(t, "not_found", decodeProblem(t, unknown).Code)
	root := do(e.h, http.MethodGet, "/nothing", "", nil, nil)
	require.Equal(t, http.StatusNotFound, root.Code)
	require.Equal(t, "not_found", decodeProblem(t, root).Code)

	// A known path with a wrong method: authentication first, then 405 with Allow.
	require.Equal(t, http.StatusUnauthorized, do(e.h, http.MethodDelete, "/v1/reviews", "", nil, nil).Code)
	rec := do(e.h, http.MethodDelete, "/v1/reviews", reviewerToken, nil, nil)
	require.Equal(t, http.StatusMethodNotAllowed, rec.Code)
	require.Equal(t, "method_not_allowed", decodeProblem(t, rec).Code)
	require.Equal(t, "GET", rec.Header().Get("Allow"))
}

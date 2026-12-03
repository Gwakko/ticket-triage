package httpapi_test

import (
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/Gwakko/ticket-triage/internal/adapter/httpapi"
)

var someID = uuid.MustParse("0193a1d2-7c4e-7b8a-9f00-2c1e5a6b7d80").String()

// endpoints lists every /v1 operation with the roles allowed by docs/spec/04_api.md section 1.
var endpoints = []struct {
	name     string
	method   string
	target   string
	headers  map[string]string
	intakeOK bool
	reviewOK bool
}{
	{"submitTicket", http.MethodPost, "/v1/tickets", map[string]string{"Idempotency-Key": "key-0001-abcd", "Content-Type": "multipart/form-data; boundary=x"}, true, false},
	{"getTicket", http.MethodGet, "/v1/tickets/" + someID, nil, true, true},
	{"cancelTicket", http.MethodPost, "/v1/tickets/" + someID + "/cancel", nil, true, false},
	{"listReviews", http.MethodGet, "/v1/reviews", nil, false, true},
	{"getReview", http.MethodGet, "/v1/reviews/" + someID, nil, false, true},
	{"resolveReview", http.MethodPost, "/v1/reviews/" + someID + "/resolve", map[string]string{"Idempotency-Key": "key-0001-abcd", "Content-Type": "application/json"}, false, true},
	{"getAttachmentContent", http.MethodGet, "/v1/attachments/" + someID + "/content", nil, false, true},
	{"listAudit", http.MethodGet, "/v1/audit?ticket_id=" + someID, nil, false, true},
	{"getRouting", http.MethodGet, "/v1/routing", nil, false, true},
}

func TestAuth_Unauthenticated(t *testing.T) {
	h := newHandler(t)
	tokens := map[string]string{
		"no header":    "",
		"unknown key":  "not-a-known-key",
		"empty bearer": " ",
	}
	for _, ep := range endpoints {
		for name, token := range tokens {
			t.Run(ep.name+"/"+name, func(t *testing.T) {
				rec := do(h, ep.method, ep.target, token, ep.headers, nil)
				require.Equal(t, http.StatusUnauthorized, rec.Code)
				require.Equal(t, "unauthenticated", decodeProblem(t, rec).Code)
			})
		}
	}
}

func TestAuth_MalformedAuthorizationHeaderIs401(t *testing.T) {
	h := newHandler(t)
	for name, value := range map[string]string{
		"basic scheme": "Basic " + intakeToken,
		"no scheme":    intakeToken,
		"bearer only":  "Bearer",
	} {
		t.Run(name, func(t *testing.T) {
			rec := do(h, http.MethodGet, "/v1/routing", "", map[string]string{"Authorization": value}, nil)
			require.Equal(t, http.StatusUnauthorized, rec.Code)
			require.Equal(t, "unauthenticated", decodeProblem(t, rec).Code)
		})
	}
}

func TestAuth_BearerSchemeIsCaseInsensitive(t *testing.T) {
	rec := do(newHandler(t), http.MethodGet, "/v1/routing", "", map[string]string{"Authorization": "bearer " + reviewerToken}, nil)
	require.Equal(t, http.StatusNotImplemented, rec.Code)
}

func TestAuth_RolesPerEndpoint(t *testing.T) {
	h := newHandler(t)
	for _, ep := range endpoints {
		for _, who := range []struct {
			role    string
			token   string
			allowed bool
		}{
			{"intake", intakeToken, ep.intakeOK},
			{"reviewer", reviewerToken, ep.reviewOK},
		} {
			t.Run(ep.name+"/"+who.role, func(t *testing.T) {
				var body io.Reader
				if ep.headers["Content-Type"] == "application/json" {
					body = strings.NewReader("{}")
				}
				rec := do(h, ep.method, ep.target, who.token, ep.headers, body)
				if who.allowed {
					// Operations are stubs for now: reaching the handler means 501 internal_error.
					require.Equal(t, http.StatusNotImplemented, rec.Code)
					require.Equal(t, "internal_error", decodeProblem(t, rec).Code)
					return
				}
				require.Equal(t, http.StatusForbidden, rec.Code)
				require.Equal(t, "forbidden", decodeProblem(t, rec).Code)
			})
		}
	}
}

func TestAuth_ForbiddenIsDecidedBeforeParameterValidation(t *testing.T) {
	// A reviewer calling an intake endpoint with a malformed id must see 403, not 400.
	rec := do(newHandler(t), http.MethodPost, "/v1/tickets/not-a-uuid/cancel", reviewerToken, nil, nil)
	require.Equal(t, http.StatusForbidden, rec.Code)
}

func TestRoutes_HealthDoesNotNeedAuth(t *testing.T) {
	h := newHandler(t)
	require.Equal(t, http.StatusOK, do(h, http.MethodGet, "/healthz", "", nil, nil).Code)
	require.Equal(t, http.StatusServiceUnavailable, do(h, http.MethodGet, "/readyz", "", nil, nil).Code)
}

func TestRoutes_MethodNotAllowedOnRouting(t *testing.T) {
	h := newHandler(t)
	for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete} {
		t.Run(method, func(t *testing.T) {
			rec := do(h, method, "/v1/routing", reviewerToken, nil, nil)
			require.Equal(t, http.StatusMethodNotAllowed, rec.Code)
			require.Equal(t, "GET", rec.Header().Get("Allow"))
			require.Equal(t, "method_not_allowed", decodeProblem(t, rec).Code)
		})
	}
}

func TestRoutes_ParameterErrors(t *testing.T) {
	h := newHandler(t)

	rec := do(h, http.MethodPost, "/v1/tickets", intakeToken, nil, nil)
	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Equal(t, "missing_idempotency_key", decodeProblem(t, rec).Code)

	rec = do(h, http.MethodGet, "/v1/tickets/not-a-uuid", intakeToken, nil, nil)
	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Equal(t, "invalid_parameter", decodeProblem(t, rec).Code)

	rec = do(h, http.MethodGet, "/v1/attachments/"+someID+"/content?reveal=maybe", reviewerToken, nil, nil)
	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Equal(t, "invalid_parameter", decodeProblem(t, rec).Code)

	rec = do(h, http.MethodGet, "/v1/audit", reviewerToken, nil, nil)
	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Equal(t, "invalid_parameter", decodeProblem(t, rec).Code)
}

func TestRequestID_KeptWhenValidReplacedWhenNot(t *testing.T) {
	h := newHandler(t)

	rec := do(h, http.MethodGet, "/healthz", "", map[string]string{"X-Request-Id": "abc-123-DEF"}, nil)
	require.Equal(t, "abc-123-DEF", rec.Header().Get("X-Request-Id"))

	for name, bad := range map[string]string{
		"too long":    strings.Repeat("a", 65),
		"bad chars":   "abc def",
		"underscore":  "abc_def",
		"injection":   "abc<script>",
		"unicode":     "идентификатор",
		"empty value": "",
	} {
		t.Run(name, func(t *testing.T) {
			rec := do(h, http.MethodGet, "/healthz", "", map[string]string{"X-Request-Id": bad}, nil)
			got := rec.Header().Get("X-Request-Id")
			require.NotEqual(t, bad, got)
			id, err := uuid.Parse(got)
			require.NoError(t, err)
			require.Equal(t, uuid.Version(7), id.Version())
		})
	}

	rec = do(h, http.MethodGet, "/healthz", "", map[string]string{"X-Request-Id": strings.Repeat("a", 64)}, nil)
	require.Equal(t, strings.Repeat("a", 64), rec.Header().Get("X-Request-Id"), "64 characters is the allowed maximum")
}

func TestRequestID_AppearsInProblemBody(t *testing.T) {
	rec := do(newHandler(t), http.MethodGet, "/v1/routing", "", map[string]string{"X-Request-Id": "req-42"}, nil)
	require.Equal(t, http.StatusUnauthorized, rec.Code)
	p := decodeProblem(t, rec)
	require.Equal(t, "req-42", p.RequestID)
	require.Equal(t, "req-42", rec.Header().Get("X-Request-Id"))
}

func TestBodyLimit_ContentLengthOver26MiBIs413(t *testing.T) {
	h := newHandler(t)
	over := int64(httpapi.MaxRequestBytes + 1)
	req := newRequestWithLength(http.MethodPost, "/v1/tickets", over)
	req.Header.Set("Authorization", "Bearer "+intakeToken)
	req.Header.Set("Idempotency-Key", "key-0001-abcd")
	rec := serve(h, req)
	require.Equal(t, http.StatusRequestEntityTooLarge, rec.Code)
	require.Equal(t, "request_too_large", decodeProblem(t, rec).Code)
}

func TestBodyLimit_ExactLimitPassesTheGuard(t *testing.T) {
	h := newHandler(t)
	req := newRequestWithLength(http.MethodPost, "/v1/tickets", httpapi.MaxRequestBytes)
	req.Header.Set("Authorization", "Bearer "+intakeToken)
	req.Header.Set("Idempotency-Key", "key-0001-abcd")
	req.Header.Set("Content-Type", "multipart/form-data; boundary=x")
	require.Equal(t, http.StatusNotImplemented, serve(h, req).Code)
}

func TestBodyLimit_UnauthenticatedOversizedRequestIs401(t *testing.T) {
	req := newRequestWithLength(http.MethodPost, "/v1/tickets", httpapi.MaxRequestBytes+1)
	require.Equal(t, http.StatusUnauthorized, serve(newHandler(t), req).Code)
}

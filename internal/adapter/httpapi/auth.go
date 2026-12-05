package httpapi

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"net/http"
	"strings"

	"github.com/Gwakko/ticket-triage/internal/usecase/port"
)

// APIKey is a named key stored only as a SHA-256 hash.
type APIKey struct {
	Name   string
	Role   port.Role
	SHA256 [sha256.Size]byte
}

// Authenticator resolves bearer tokens to actors.
type Authenticator struct {
	keys []APIKey
}

// NewAuthenticator creates an Authenticator for the given keys.
func NewAuthenticator(keys []APIKey) *Authenticator {
	return &Authenticator{keys: append([]APIKey(nil), keys...)}
}

// Authenticate hashes the token and compares the hash with every key in constant time.
// All keys are always compared, so the time does not reveal which key (if any) matched.
func (a *Authenticator) Authenticate(token string) (port.Actor, bool) {
	sum := sha256.Sum256([]byte(token))
	var found port.Actor
	match := 0
	for _, k := range a.keys {
		if subtle.ConstantTimeCompare(sum[:], k.SHA256[:]) == 1 {
			found = port.Actor{KeyName: k.Name, Role: k.Role}
			match = 1
		}
	}
	return found, match == 1
}

// bearerToken extracts the token of an "Authorization: Bearer <token>" header.
func bearerToken(r *http.Request) (string, bool) {
	scheme, token, ok := strings.Cut(r.Header.Get("Authorization"), " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return "", false
	}
	token = strings.TrimSpace(token)
	return token, token != ""
}

// allowedRoles maps a mux pattern of a /v1 route to the roles that may call it (04 section 1).
// A /v1 route missing from this table is denied.
var allowedRoles = map[string][]port.Role{
	"POST /v1/tickets":                 {port.RoleIntake},
	"GET /v1/tickets/{id}":             {port.RoleIntake, port.RoleReviewer},
	"POST /v1/tickets/{id}/cancel":     {port.RoleIntake},
	"GET /v1/reviews":                  {port.RoleReviewer},
	"GET /v1/reviews/{id}":             {port.RoleReviewer},
	"POST /v1/reviews/{id}/resolve":    {port.RoleReviewer},
	"GET /v1/attachments/{id}/content": {port.RoleReviewer},
	"GET /v1/audit":                    {port.RoleReviewer},
	"GET /v1/routing":                  {port.RoleReviewer},
}

// authorize checks the bearer token and the role for a /v1 route. On failure it writes the
// problem response and returns false; on success it returns the request with the actor in its context.
func (a *Authenticator) authorize(w http.ResponseWriter, r *http.Request, pattern string) (*http.Request, bool) {
	actor, ok := a.authenticate(w, r)
	if !ok {
		return r, false
	}
	if !roleAllowed(allowedRoles[pattern], actor.Role) {
		WriteProblem(w, r, CodeForbidden, "")
		return r, false
	}
	return r.WithContext(context.WithValue(r.Context(), actorKey, actor)), true
}

// authenticate resolves the bearer token of the request to an actor. On failure it writes the 401
// problem and returns false.
func (a *Authenticator) authenticate(w http.ResponseWriter, r *http.Request) (port.Actor, bool) {
	token, ok := bearerToken(r)
	if ok {
		var actor port.Actor
		if actor, ok = a.Authenticate(token); ok {
			return actor, true
		}
	}
	WriteProblem(w, r, CodeUnauthenticated, "")
	return port.Actor{}, false
}

func roleAllowed(roles []port.Role, role port.Role) bool {
	for _, r := range roles {
		if r == role {
			return true
		}
	}
	return false
}

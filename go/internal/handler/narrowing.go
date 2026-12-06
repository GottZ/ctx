// Per-request scope narrowing (Achse 02, cluster C-1; design2/02 §3.5): a
// request names the scopes it reads (X-Context-Read-Scopes) and, optionally,
// the one scope it writes (X-Context-Write-Scope), and for that request the
// key's rights shrink to exactly these. The key's own scopes stay what the
// write recheck of issue #555 (store.WithRequestKey) checks against.
//
// S1 contract: the signatures below are fixed, the bodies are inert — the
// headers are ignored and every request runs unnarrowed, byte-identical to the
// tree before this file. C-1 fills them in; C-2 adds the required-narrowing
// check to narrowAuth.
package handler

import (
	"net/http"

	"github.com/GottZ/ctx/internal/auth"
)

// The narrowing headers. HeaderReadScopes carries 1 to 8 scopes,
// comma-separated, in the order the request reads them; HeaderWriteScope the
// one scope the request writes. HeaderNarrowed is the echo on the answer to a
// narrowed request: "<read scopes, comma-separated>;<write scope>".
const (
	HeaderReadScopes = "X-Context-Read-Scopes"
	HeaderWriteScope = "X-Context-Write-Scope"
	HeaderNarrowed   = "X-Context-Narrowed"
)

// codeScopeNarrowingRoute is the code of the refusal of a narrowed request on
// a route or /api/manage action outside the narrowing's closed list. It is not
// a rejectClass of errcode.go yet: a class there is closed vocabulary that
// docs/api.md and docs/mcp.md list (TestRejectClassesAreDocumented), and the
// documentation is C-1's. C-1 moves it into errcode.go next to its
// documentation.
const codeScopeNarrowingRoute = "scope_narrowing_route"

// narrowAuth derives the AuthResult a request runs with from the key's
// AuthResult ar and the narrowing headers of r. It returns the AuthResult to
// hand to the handlers (ar itself when the request carries no narrowing) or a
// refusal the Auth middleware answers with. It never modifies ar.
//
// S1 stub: the headers are ignored, every request is unnarrowed.
func narrowAuth(r *http.Request, ar *auth.AuthResult) (*auth.AuthResult, *writeReject) {
	return ar, nil
}

// manageActionAllowedNarrowed reports whether a narrowed /api/manage request
// may run action — the one action the dispatcher decoded (BP-25). C-1: only
// "get" and "type-list".
//
// S1 stub: no request is narrowed yet, so the dispatcher never asks; every
// action is allowed.
func manageActionAllowedNarrowed(action string) bool {
	return true
}

// writeNarrowingRouteRefused answers a narrowed request whose route or manage
// action lies outside the narrowing's closed list: 403 with the house
// {"success":false,"error":…} envelope and the code scope_narrowing_route.
func writeNarrowingRouteRefused(w http.ResponseWriter) {
	writeJSONCode(w, http.StatusForbidden, codeScopeNarrowingRoute, map[string]any{
		"success": false,
		"error":   "this route is not available to a narrowed request",
	})
}

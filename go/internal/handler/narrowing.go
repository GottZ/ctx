// Per-request scope narrowing (Achse 02, cluster C-1; design2/02 §3.5): a
// request names the scopes it reads (X-Context-Read-Scopes) and, optionally,
// the one scope it writes (X-Context-Write-Scope), and for that request the
// key's rights shrink to exactly these. The key's own scopes stay what the
// write recheck of issue #555 (store.WithRequestKey) checks against.
//
// The narrowing is decided once, in the Auth middleware (narrowAuth), before
// any handler runs: the header form, the read scopes against the key's read
// set, the write scope against the key's own writable set, and the route
// against a closed list. The handlers see a narrowed AuthResult and read
// their scopes from it as they always do; three places read the narrowing
// itself — writableBlockScopes and resolveWriteScope (context_store.go) and
// resolveGrants (mcp.go) — and handleManage checks the one decoded action.
//
// A key whose scope_narrowing is required (cluster C-2, migration 198)
// answers every request without a narrowing with scope_narrowing_required,
// GET /api/whoami excepted; that check lives here too, never in Auth.
package handler

import (
	"net/http"
	"strconv"
	"strings"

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

// maxNarrowedReadScopes is the most read scopes one narrowing names
// (design2/02 §3.5 C-1). Fixed on purpose: a narrowing is the read set of one
// group binding, and the bound keeps the echo and the per-request set
// comparison small.
const maxNarrowedReadScopes = 8

// narrowedRoutes is the closed list of routes a narrowed request may take,
// method and path compared byte for byte: query, search, store, whoami and
// manage (whose action handleManage checks against narrowedManageActions).
// Every other route — /mcp, the batch and blob writes, recent, the session
// surface — answers scope_narrowing_route.
var narrowedRoutes = map[string]bool{
	http.MethodPost + " /api/query":  true,
	http.MethodPost + " /api/search": true,
	http.MethodPost + " /api/store":  true,
	http.MethodGet + " /api/whoami":  true,
	http.MethodPost + " /api/manage": true,
}

// narrowedManageActions are the /api/manage actions a narrowed request may
// run: the block read by id and the block-type list.
var narrowedManageActions = map[string]bool{
	"get":       true,
	"type-list": true,
}

// narrowAuth derives the AuthResult a request runs with from the key's
// AuthResult ar and the narrowing headers of r. It returns the AuthResult to
// hand to the handlers (ar itself when the request carries no narrowing) or a
// refusal the Auth middleware answers with. It never modifies ar.
//
// A narrowed AuthResult is a copy of ar in which ReadScopes is the named read
// set (in header order), IsAdmin is false and TenantRole is member — a
// narrowed request is never an administration request — and Narrowed carries
// the narrowing. Everything else stays the key's: HomeScope (backend chain,
// quota, the settings overlay and the archive read hang on it), the raw
// AllowedScopes and WriteScopes, the tenant, the principal and the key id.
func narrowAuth(r *http.Request, ar *auth.AuthResult) (*auth.AuthResult, *writeReject) {
	reads, writes := r.Header.Values(HeaderReadScopes), r.Header.Values(HeaderWriteScope)
	if len(reads) == 0 {
		if len(writes) > 0 {
			return nil, classScopeNarrowingInvalid.reject(HeaderWriteScope + " needs " + HeaderReadScopes)
		}
		if ar.ScopeNarrowing == auth.ScopeNarrowingRequired && !unnarrowedAllowedForRequired(r) {
			return nil, classScopeNarrowingRequired.reject("this key answers narrowed requests only: name the scopes in " + HeaderReadScopes)
		}
		return ar, nil
	}
	n, rej := parseNarrowing(reads, writes)
	if rej != nil {
		return nil, rej
	}
	for _, s := range n.Read {
		if !contains(ar.ReadScopes, s) {
			return nil, classScopeDenied.reject("Cannot read the requested scope: " + s)
		}
	}
	if n.Write != "" {
		// The write scope is one the request also reads, and one the KEY may
		// write (its unnarrowed writable set): a narrowing never widens.
		if !contains(n.Read, n.Write) || !contains(writableBlockScopes(ar), n.Write) {
			return nil, classScopeDenied.reject("Cannot write to requested scope: " + n.Write)
		}
		n.Writable = []string{n.Write}
	}
	if !narrowedRouteAllowed(r) {
		return nil, classScopeNarrowingRoute.reject(narrowingRouteMsg)
	}
	out := *ar
	out.ReadScopes = n.Read
	out.IsAdmin = false
	out.TenantRole = auth.RoleMember
	out.Narrowed = n
	return &out, nil
}

// parseNarrowing reads the header values into a Narrowing: exactly one read
// header with 1 to maxNarrowedReadScopes distinct, non-empty scopes, and at
// most one non-empty write header. Spaces around a list element are dropped.
// Writable stays empty; narrowAuth fills it once the write scope is allowed.
func parseNarrowing(reads, writes []string) (*auth.Narrowing, *writeReject) {
	if len(reads) != 1 || len(writes) > 1 {
		return nil, classScopeNarrowingInvalid.reject("each narrowing header may occur once")
	}
	parts := strings.Split(reads[0], ",")
	if len(parts) > maxNarrowedReadScopes {
		return nil, classScopeNarrowingInvalid.reject(HeaderReadScopes + " names more than " + strconv.Itoa(maxNarrowedReadScopes) + " scopes")
	}
	n := &auth.Narrowing{Read: make([]string, 0, len(parts)), Writable: []string{}}
	for _, p := range parts {
		s := strings.TrimSpace(p)
		if s == "" {
			return nil, classScopeNarrowingInvalid.reject(HeaderReadScopes + " has an empty element")
		}
		if contains(n.Read, s) {
			return nil, classScopeNarrowingInvalid.reject(HeaderReadScopes + " names a scope twice: " + s)
		}
		n.Read = append(n.Read, s)
	}
	if len(writes) == 1 {
		n.Write = strings.TrimSpace(writes[0])
		if n.Write == "" {
			return nil, classScopeNarrowingInvalid.reject(HeaderWriteScope + " is empty")
		}
	}
	return n, nil
}

// unnarrowedAllowedForRequired reports whether r is the one request a key
// with required narrowing (Achse 02 C-2) may send without a narrowing: GET
// /api/whoami, so a client can read the key's identity and requirement before
// it narrows. Same comparison as narrowedRouteAllowed.
func unnarrowedAllowedForRequired(r *http.Request) bool {
	return r.Method == http.MethodGet && r.URL.Path == "/api/whoami" && r.URL.RawPath == ""
}

// narrowedRouteAllowed reports whether r's method and path are on
// narrowedRoutes. A path the client sent with percent escapes is refused:
// the router matches the escaped form (chi routes on URL.RawPath when it is
// set), so the decoded path would not say which route runs.
func narrowedRouteAllowed(r *http.Request) bool {
	if r.URL.RawPath != "" {
		return false
	}
	return narrowedRoutes[r.Method+" "+r.URL.Path]
}

// setNarrowingEcho puts the echo of ar's narrowing on the answer, when ar is
// narrowed: the read set as the request runs with it and the write scope,
// "<read,…>;<write>". The Auth middleware sets it before the handler runs, so
// every answer of an accepted narrowing carries it, a handler's refusal
// included; a narrowing narrowAuth refuses gets no echo.
func setNarrowingEcho(w http.ResponseWriter, ar *auth.AuthResult) {
	if ar.Narrowed == nil {
		return
	}
	w.Header().Set(HeaderNarrowed, strings.Join(ar.Narrowed.Read, ",")+";"+ar.Narrowed.Write)
}

// manageActionAllowedNarrowed reports whether a narrowed /api/manage request
// may run action — the one action the dispatcher decoded (BP-25): only "get"
// and "type-list".
func manageActionAllowedNarrowed(action string) bool {
	return narrowedManageActions[action]
}

// narrowingRouteMsg is the text of every scope_narrowing_route refusal.
const narrowingRouteMsg = "this route is not available to a narrowed request"

// writeNarrowingRouteRefused answers a narrowed request whose route or manage
// action lies outside the narrowing's closed list: 403 with the house
// {"success":false,"error":…} envelope and the code scope_narrowing_route.
func writeNarrowingRouteRefused(w http.ResponseWriter) {
	writeJSONReject(w, classScopeNarrowingRoute.reject(narrowingRouteMsg))
}

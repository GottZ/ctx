//go:build integration

// Achse 02 C-2, review #595 L2: the auth flows take a key that requires
// narrowing without one — POST /auth/login mints a web session, POST
// /authorize a code that /token trades for an access and a refresh token —
// and every credential they mint resolves through ctx_auth_by_id, so it
// carries the requirement: without a narrowing it reaches GET /api/whoami
// and nothing else, with one it reads its named scopes.
//
//	go test -tags=integration -p 1 -count=1 -run '^TestC2RequiredKeyThrough' ./cmd/ctxd/
package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/GottZ/ctx/internal/handler"
	"github.com/GottZ/ctx/internal/store"
)

// c2afSend runs one request with the credential set by cred.
func c2afSend(t *testing.T, router http.Handler, method, path string, body any, h http.Header, cred func(*http.Request)) *httptest.ResponseRecorder {
	t.Helper()
	var rd *bytes.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		rd = bytes.NewReader(b)
	} else {
		rd = bytes.NewReader(nil)
	}
	req := httptest.NewRequest(method, path, rd)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json, text/event-stream")
	for k, vs := range h {
		for _, v := range vs {
			req.Header.Add(k, v)
		}
	}
	cred(req)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	return rec
}

// c2afWantRequired checks what a credential minted from the required key
// reaches: whoami (reporting the requirement), and nothing else unnarrowed;
// narrowed, a search of the key's home scope.
func c2afWantRequired(t *testing.T, router http.Handler, who string, cred func(*http.Request)) {
	t.Helper()
	who200 := c2afSend(t, router, http.MethodGet, "/api/whoami", nil, nil, cred)
	var wb map[string]any
	_ = json.Unmarshal(who200.Body.Bytes(), &wb)
	if who200.Code != http.StatusOK || wb["scope_narrowing"] != "required" {
		t.Errorf("%s: whoami HTTP %d scope_narrowing %v, want 200 required", who, who200.Code, wb["scope_narrowing"])
	}
	for _, c := range []struct {
		method, path string
		body         any
	}{
		{http.MethodPost, "/api/search", map[string]any{"query": c1Probe}},
		{http.MethodPost, "/api/query", map[string]any{"query": c1Probe, "synthesize": false}},
		{http.MethodPost, "/api/store", map[string]any{"category": "learnings", "title": "c2af refused " + who, "content": "x"}},
		{http.MethodPost, "/api/manage", map[string]any{"action": "type-list"}},
		{http.MethodGet, "/api/session/keys", nil},
		{http.MethodPost, "/mcp", map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/list"}},
	} {
		rec := c2afSend(t, router, c.method, c.path, c.body, nil, cred)
		var b map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &b)
		if rec.Code != http.StatusForbidden || b["code"] != "scope_narrowing_required" {
			t.Errorf("%s: unnarrowed %s %s: HTTP %d %s, want 403 scope_narrowing_required", who, c.method, c.path, rec.Code, strings.TrimSpace(rec.Body.String()))
		}
	}
	h := http.Header{}
	h.Set(handler.HeaderReadScopes, "work")
	if rec := c2afSend(t, router, http.MethodPost, "/api/search", map[string]any{"query": c1Probe}, h, cred); rec.Code != http.StatusOK || rec.Header().Get(handler.HeaderNarrowed) != "work;" {
		t.Errorf("%s: narrowed search: HTTP %d echo %q, want 200 work;", who, rec.Code, rec.Header().Get(handler.HeaderNarrowed))
	}
}

// TestC2RequiredKeyThroughLoginCarriesTheRequirement: the login answers the
// required key, and its web session (cookie + CSRF token) carries the
// requirement.
func TestC2RequiredKeyThroughLoginCarriesTheRequirement(t *testing.T) {
	w := c1Setup(t)
	key := w.mintKey(t, map[string]any{"label": "c2af-login", "home_scope": "work", "scope_narrowing": "required"})
	login := c2afSend(t, w.router, http.MethodPost, "/auth/login", map[string]any{"api_key": key}, nil, func(*http.Request) {})
	if login.Code != http.StatusOK {
		t.Fatalf("fixture: login of the required key: HTTP %d %s", login.Code, login.Body.String())
	}
	var lr struct {
		CSRF string `json:"csrf_token"`
	}
	_ = json.Unmarshal(login.Body.Bytes(), &lr)
	cookies := login.Result().Cookies()
	if len(cookies) == 0 {
		t.Fatal("fixture: the login set no cookie")
	}
	c2afWantRequired(t, w.router, "web session", func(r *http.Request) {
		for _, c := range cookies {
			r.AddCookie(c)
		}
		r.Header.Set("X-CSRF-Token", lr.CSRF)
	})
}

// TestC2RequiredKeyThroughOAuthCarriesTheRequirement: /authorize answers the
// required key with a code, /token trades it for a token pair, and the access
// token — as the one a refresh mints — carries the requirement.
func TestC2RequiredKeyThroughOAuthCarriesTheRequirement(t *testing.T) {
	w := c1Setup(t)
	key := w.mintKey(t, map[string]any{"label": "c2af-oauth", "home_scope": "work", "scope_narrowing": "required"})
	const callback = "https://c2af.example/cb"
	client, _, err := store.RegisterOAuthClient(context.Background(), w.pool, store.RegisterOAuthClientSpec{
		Label: "c2af", RedirectURIs: []string{callback}, TokenEndpointAuthMethod: "none", Source: "admin",
	})
	if err != nil {
		t.Fatal(err)
	}
	verifier := strings.Repeat("c", 64)
	sum := sha256.Sum256([]byte(verifier))
	form := url.Values{
		"response_type": {"code"}, "client_id": {client.ClientID}, "redirect_uri": {callback},
		"code_challenge": {base64.RawURLEncoding.EncodeToString(sum[:])}, "code_challenge_method": {"S256"},
		"state": {"c2af"}, "consent": {"yes"}, "api_key": {key},
	}
	post := func(path string, f url.Values) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(f.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rec := httptest.NewRecorder()
		w.router.ServeHTTP(rec, req)
		return rec
	}
	authz := post("/authorize", form)
	loc, err := url.Parse(authz.Header().Get("Location"))
	if authz.Code != http.StatusFound || err != nil || loc.Query().Get("code") == "" {
		t.Fatalf("fixture: /authorize of the required key: HTTP %d location %q", authz.Code, authz.Header().Get("Location"))
	}
	tok := post("/token", url.Values{"grant_type": {"authorization_code"}, "code": {loc.Query().Get("code")},
		"code_verifier": {verifier}, "client_id": {client.ClientID}, "redirect_uri": {callback}})
	var pair struct {
		Access  string `json:"access_token"`
		Refresh string `json:"refresh_token"`
	}
	_ = json.Unmarshal(tok.Body.Bytes(), &pair)
	if tok.Code != http.StatusOK || pair.Access == "" || pair.Refresh == "" {
		t.Fatalf("fixture: /token: HTTP %d %s", tok.Code, tok.Body.String())
	}
	bearer := func(token string) func(*http.Request) {
		return func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+token) }
	}
	c2afWantRequired(t, w.router, "access token", bearer(pair.Access))

	ref := post("/token", url.Values{"grant_type": {"refresh_token"}, "refresh_token": {pair.Refresh}, "client_id": {client.ClientID}})
	var next struct {
		Access string `json:"access_token"`
	}
	_ = json.Unmarshal(ref.Body.Bytes(), &next)
	if ref.Code != http.StatusOK || next.Access == "" {
		t.Fatalf("fixture: refresh: HTTP %d %s", ref.Code, ref.Body.String())
	}
	c2afWantRequired(t, w.router, "refreshed access token", bearer(next.Access))
}

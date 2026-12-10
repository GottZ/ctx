// H13c — negative probe for "outgoing fetches NEVER reach private addresses",
// consumer 3 of 3 plus the string-level sibling (design/04 §4.8 table row 3
// and its Zusatz).
//
//  1. TestSSODiscoveryCacheRefusesLoopback — the OIDC DISCOVERY path
//     (auth_sso.go:126). TestNewSSOHandlerDefaultClientBlocksLoopback already
//     probes h.client, the token-exchange/userinfo client. The discovery and
//     JWKS fetches do NOT go through that field directly: they run through the
//     oidc.Cache, which is constructed with its own Options{Client: …}. A
//     regression to oidc.NewCache(oidc.Options{}) — a default client with the
//     default transport — would leave the existing probe green while every
//     discovery/JWKS fetch loses the guard. This test pins that second seam.
//
//  2. TestIsDeniedHost — the validate-time HOST STRING check. It moved with
//     isDeniedHost to internal/store (forge_check_test.go), where
//     store.CheckForgeConfig holds the forge value rules the API and the sync
//     run share (review of PR #610).
//
// Mutation that turns 1 RED (documented, test-local): build the handler's
// cache with oidc.NewCache(oidc.Options{}) ⇒ the discovery document comes
// back and hits == 1.
package handler

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestSSODiscoveryCacheRefusesLoopback(t *testing.T) {
	var hits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"issuer":"http://internal","authorization_endpoint":"http://internal/a","token_endpoint":"http://internal/t","jwks_uri":"http://internal/jwks"}`))
	}))
	defer srv.Close()
	discoveryURL := srv.URL + "/.well-known/openid-configuration"

	h := NewSSOHandler(nil)

	// --- discovery seam: the cache must carry the guarded client ---
	body, err := h.cache.Discovery(context.Background(), discoveryURL)
	if err == nil {
		t.Fatalf("SSO discovery fetched a loopback issuer (%d bytes) — ssrfguard is not wired into the handler's oidc.Cache", len(body))
	}
	if !strings.Contains(err.Error(), "SSRF guard") {
		t.Fatalf("discovery fetch failed for the wrong reason (want the ssrfguard marker): %v", err)
	}
	if n := hits.Load(); n != 0 {
		t.Fatalf("the loopback issuer saw %d requests — the dial was not aborted before the bytes flowed", n)
	}

	// --- JWKS uses the same cache and must not have its own client ---
	if _, jerr := h.cache.JWKS(context.Background(), srv.URL+"/jwks"); jerr == nil {
		t.Fatal("SSO JWKS fetched a loopback URL — the guard is missing on the JWKS bucket")
	} else if !strings.Contains(jerr.Error(), "SSRF guard") {
		t.Fatalf("JWKS fetch failed for the wrong reason: %v", jerr)
	}

	// --- control half: the very same target IS reachable without the guard ---
	resp, cerr := srv.Client().Get(discoveryURL) //nolint:noctx // reachability control, no deadline needed
	if cerr != nil {
		t.Fatalf("control fetch failed — the fixture is unreachable, so the probes above prove nothing: %v", cerr)
	}
	defer resp.Body.Close() //nolint:errcheck
	if n := hits.Load(); n != 1 {
		t.Fatalf("control hits = %d, want exactly 1 (the guarded halves must have contributed none)", n)
	}
}

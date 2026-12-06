//go:build integration

// Achse 02, cluster C-1, the negative probes of design2/02 §7.3 the S1 file
// (narrowing_c1_integration_test.go) leaves open: a read scope named twice,
// the read set whoami reports under a narrowing, and the pin "a grant scope
// first leaves the backend chain, the quota and the settings overlay the
// key's own" (all three hang on AuthResult.HomeScope, which a narrowing never
// rewrites). Same fixture, same production router.
//
//	go test -tags=integration -p 1 -count=1 -run '^TestC1' ./cmd/ctxd/
package main

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/handler"
	"github.com/GottZ/ctx/internal/llmlog"
)

// TestC1ReadScopeNamedTwiceIsInvalid: a read scope that occurs twice in
// X-Context-Read-Scopes is 400 scope_narrowing_invalid, before any handler
// runs — the echo would otherwise not say which set the request read.
func TestC1ReadScopeNamedTwiceIsInvalid(t *testing.T) {
	w := c1Setup(t)
	for _, read := range []string{"work,work", "work,shared,work"} {
		h := c1Narrow(read)
		c1WantRefused(t, read+" (whoami)", w.do(t, http.MethodGet, "/api/whoami", w.keys["w"], h, nil), http.StatusBadRequest, "scope_narrowing_invalid")
		title := "c1 twice " + read
		c1WantRefused(t, read+" (store)", w.do(t, http.MethodPost, "/api/store", w.keys["w"], c1Narrow(read, "work"),
			map[string]any{"category": "learnings", "title": title, "content": "x"}), http.StatusBadRequest, "scope_narrowing_invalid")
		if n := w.c1Count(t, title); n != 0 {
			t.Errorf("%s: %d block(s) written, want none", read, n)
		}
	}
}

// TestC1WhoamiReadScopesAreTheNarrowing: under a narrowing whoami reports the
// request's read set, in header order — not the key's — and the key's home
// scope.
func TestC1WhoamiReadScopesAreTheNarrowing(t *testing.T) {
	w := c1Setup(t)
	r := w.do(t, http.MethodGet, "/api/whoami", w.keys["w"], c1Narrow("shared,"+w.two), nil)
	if r.status != http.StatusOK {
		t.Fatalf("narrowed whoami: HTTP %d %s", r.status, r.raw)
	}
	if got := c1Strings(r.body["read_scopes"]); !slices.Equal(got, []string{"shared", w.two}) {
		t.Errorf("narrowed whoami: read_scopes %v, want [shared %s]", got, w.two)
	}
	if r.body["home_scope"] != "work" {
		t.Errorf("narrowed whoami: home_scope %v, want work", r.body["home_scope"])
	}
}

// TestC1GrantScopeFirstKeepsTheKeysSettingsOverlay: the tenant overlay a
// request reads hangs on the key's home scope (handler.RequestTenantScope);
// a narrowing that names the granting tenant's scope first does not move the
// request into that tenant's settings — rate_limit_write stays the key's.
func TestC1GrantScopeFirstKeepsTheKeysSettingsOverlay(t *testing.T) {
	w := c1Setup(t)
	w.do(t, http.MethodPut, "/api/settings/query.rate_limit_write", w.keys["two"], nil, map[string]any{"value": 40}).must(t, "tenant overlay of query.rate_limit_write")
	if b := w.do(t, http.MethodGet, "/api/whoami", w.keys["two"], nil, nil).must(t, "owner whoami").body; b["rate_limit_write"] != float64(40) {
		t.Fatalf("fixture: tenant c1two reads rate_limit_write %v, want its overlay 40", b["rate_limit_write"])
	}
	r := w.do(t, http.MethodGet, "/api/whoami", w.keys["w"], c1Narrow(w.two+",work"), nil)
	if r.status != http.StatusOK || r.body["rate_limit_write"] != float64(100) {
		t.Errorf("whoami of key w narrowed to %s,work: HTTP %d rate_limit_write %v, want 200 and 100 (the default tenant's)", w.two, r.status, r.body["rate_limit_write"])
	}
}

// c1EmbedAttempts counts the query-embed rows of key keyID whose chain tried
// backend: llmlog writes one row per question embed that went on the wire,
// with every attempt of the walk in metadata.chain.
func (w *c1World) c1EmbedAttempts(t *testing.T, keyID, backend string) (rows, tried int) {
	t.Helper()
	ctx := context.Background()
	if err := llmlog.Settle(ctx, w.pool); err != nil {
		t.Fatal(err)
	}
	if err := w.pool.QueryRow(ctx, `SELECT count(*), count(*) FILTER (WHERE metadata->'chain' @> jsonb_build_array(jsonb_build_object('backend', $2::text)))
		  FROM context_llm_log WHERE pipeline = 'query-embed' AND api_key_id = $1::uuid`, keyID, backend).Scan(&rows, &tried); err != nil {
		t.Fatal(err)
	}
	return rows, tried
}

// c1TwoEmbed is an embed backend of tenant c1two, ranked above the global
// one. Its host is a loopback address, which the egress guard of tenant
// backends refuses to dial: a walk that tries it records the attempt
// (err_class transport), cools the backend down and falls back to the global
// backend, so every query still answers.
var c1TwoEmbed = backends.Backend{ID: "c1two-embed", Name: "c1two-embed", Scope: "c1two:main", Host: "http://127.0.0.1:9",
	Protocol: backends.ProtocolOllama, Model: "c1two-embed-model", Trust: backends.TrustFull, Enabled: true,
	Priority: 9, Roles: []string{backends.RoleEmbed}}

// TestC1PinGrantScopeFirstUsesTheKeysBackendChain (green before C-1 on
// purpose, a mutant catcher): the embed chain — and with it the quota gate —
// of a query is resolved for the key's home scope. A query of key w narrowed
// to tenant c1two's scope FIRST still embeds its question on the global chain
// alone; a narrowing that made its first read scope the home scope would walk
// c1two's backend (and book c1two's quota). The question is embedded before
// the query's backfill, which may then try c1two's backend for c1two's own
// blocks — that is the owner's chain and no part of the pin. The fixture
// control runs on a world of its own (a tried backend cools down and then
// sorts last): there the owner's question does walk c1two's backend.
func TestC1PinGrantScopeFirstUsesTheKeysBackendChain(t *testing.T) {
	keyID := func(w *c1World, key string) string {
		id, _ := w.do(t, http.MethodGet, "/api/whoami", key, nil, nil).must(t, "whoami").body["api_key_id"].(string)
		return id
	}

	ctl := c1Setup(t, c1TwoEmbed)
	if ctl.two != c1TwoEmbed.Scope {
		t.Fatalf("fixture: tenant c1two's scope is %q, the backend is scoped to %s", ctl.two, c1TwoEmbed.Scope)
	}
	ctl.do(t, http.MethodPost, "/api/query", ctl.keys["two"], nil,
		map[string]any{"query": "chainprobe bravo", "synthesize": false}).must(t, "the owner's query")
	if _, tried := ctl.c1EmbedAttempts(t, keyID(ctl, ctl.keys["two"]), c1TwoEmbed.Name); tried == 0 {
		t.Fatalf("fixture: the owner's question never tried tenant c1two's backend — the pin below would prove nothing")
	}

	w := c1Setup(t, c1TwoEmbed)
	r := w.do(t, http.MethodPost, "/api/query", w.keys["w"], c1Narrow(w.two+",work"),
		map[string]any{"query": "chainprobe alpha", "synthesize": false})
	if r.status != http.StatusOK {
		t.Fatalf("narrowed query of key w: HTTP %d %s", r.status, r.raw)
	}
	c1WantEcho(t, "narrowed query", r, w.two+",work;")
	rows, tried := w.c1EmbedAttempts(t, keyID(w, w.keys["w"]), c1TwoEmbed.Name)
	if rows == 0 {
		t.Fatalf("fixture: the narrowed query of key w left no query-embed row — the pin proves nothing")
	}
	if tried != 0 {
		t.Errorf("the question of key w (narrowed to %s first) walked tenant c1two's backend in %d of %d embed(s), want 0 — the chain must stay the key's", w.two, tried, rows)
	}
}

// TestC1EscapedPathOfAListedRouteGivesNoData (review #595): a narrowed request
// to a listed route spelled with percent escapes never reaches the route — the
// router matches the escaped form, finds no route and answers 404 before Auth
// (narrowAuth would refuse it as well, TestNarrowAuthRefusesAnEscapedPath).
// No block, no echo, no write.
func TestC1EscapedPathOfAListedRouteGivesNoData(t *testing.T) {
	w := c1Setup(t)
	h := c1Narrow("work")
	hw := c1Narrow("work", "work")
	for _, c := range []struct {
		method, path string
		h            http.Header
		body         any
	}{
		{http.MethodPost, "/api/%73earch", h, map[string]any{"query": c1Probe}},
		{http.MethodPost, "/api/qu%65ry", h, map[string]any{"query": c1Probe, "synthesize": false}},
		{http.MethodPost, "/api/m%61nage", h, map[string]any{"action": "get", "id": w.blocks["work"]}},
		{http.MethodGet, "/api/who%61mi", h, nil},
		{http.MethodPost, "/api/st%6Fre", hw, map[string]any{"category": "learnings", "title": "c1 escaped write", "content": "x"}},
	} {
		r := w.do(t, c.method, c.path, w.keys["w"], c.h, c.body)
		t.Logf("%s %s narrowed: HTTP %d", c.method, c.path, r.status)
		if r.status >= 200 && r.status < 300 {
			t.Errorf("%s %s narrowed: HTTP %d, want no success", c.method, c.path, r.status)
		}
		if strings.Contains(r.raw, c1Probe) || strings.Contains(r.raw, "c1-w") {
			t.Errorf("%s %s narrowed: the answer carries data: %s", c.method, c.path, r.raw)
		}
		if len(r.header.Values(handler.HeaderNarrowed)) != 0 {
			t.Errorf("%s %s narrowed: an echo %v — the request reached Auth", c.method, c.path, r.header.Values(handler.HeaderNarrowed))
		}
	}
	if n := w.c1Count(t, "c1 escaped write"); n != 0 {
		t.Errorf("the escaped store wrote %d block(s)", n)
	}
}

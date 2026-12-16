package handler

import (
	"net/http"
	"strings"
	"testing"

	"github.com/GottZ/ctx/internal/backends"
)

// TestModelAliasNameCollision is the write side of pinned model names
// (wave 1b, requirement 5): a new alias may not take a name that folds to a
// model name of a row its scope sees — any model_map value, a pin-only entry
// and a switched-off row included, every scope for a _global alias — so no
// pinned consumer is ever moved by an alias; a tenant alias is not refused
// over another tenant's private row it cannot see, and the answer names the
// model, not the row. Red: a create path without the check.
func TestModelAliasNameCollision(t *testing.T) {
	pool := backends.NewPool(nil, nil)
	pool.SeedSnapshotForTest([]backends.Backend{
		{Name: "spark-row-canary", Scope: backends.GlobalScope, Roles: []string{"embed"}, Enabled: true,
			ModelMap: map[string]backends.ModelSpec{"embed": {Model: "harrier-oss-v1-0.6b"}, "pin/embed": {Model: "qwen3-embedding-8b"}}},
		{Name: "old", Scope: backends.GlobalScope, Roles: []string{"chat"}, Enabled: false,
			ModelMap: map[string]backends.ModelSpec{"chat": {Model: "qwen3.6:27b"}}},
		{Name: "beta-row", Scope: "beta:main", Roles: []string{"chat"}, Enabled: true,
			ModelMap: map[string]backends.ModelSpec{"chat": {Model: "beta-private"}}},
	})
	for _, tc := range []struct {
		name, scope string
		refused     bool
	}{
		{"qwen3-embedding-8b", backends.GlobalScope, true},
		{"Qwen3-Embedding-8B", "acme:main", true},
		{"harrier-oss-v1-0.6b", backends.GlobalScope, true},
		{"qwen3.6:27b", backends.GlobalScope, true},
		{"qwen3.6:27b:latest", backends.GlobalScope, true},
		{"beta-private", backends.GlobalScope, true},
		{"beta-private", "acme:main", false},
		{"beta-private", "beta:main", true},
		{"embed", backends.GlobalScope, false},
		{"qwen3-embedding", backends.GlobalScope, false},
	} {
		fe := modelAliasNameCollision(pool, tc.name, tc.scope)
		if (fe != nil) != tc.refused {
			t.Errorf("%s in %s: refused=%v, want %v (%v)", tc.name, tc.scope, fe != nil, tc.refused, fe)
			continue
		}
		if fe != nil && (fe.Field != "name" || strings.Contains(fe.Message, "row-canary") || strings.Contains(fe.Message, "beta-row")) {
			t.Errorf("%s: field error %+v names a row or another field", tc.name, fe)
		}
	}
	if modelAliasNameCollision(nil, "anything", backends.GlobalScope) != nil {
		t.Error("no pool refused")
	}
}

// TestScoreDomainGateCoversPinOnlyRerank (Copilot on PR #634, finding 1): a
// row that offers a reranker only pinned ("pin/rerank") answers pinned
// rerank requests with its score domain, so flipping that domain needs
// confirm_score_domain_change on update and on create, as for a row that
// carries the role — without HasRole counting the pin as a role. Red: the
// gates asked HasRole(rerank) alone and let both writes through.
func TestScoreDomainGateCoversPinOnlyRerank(t *testing.T) {
	bp := backends.NewPool(nil, nil)
	bp.SeedSnapshotForTest([]backends.Backend{{
		ID: "0190-pin-rr", Name: "pinned-reranker", Host: "https://rerank.example.com",
		Protocol: "rerank", ProviderClass: backends.ProviderGeneric,
		Trust: backends.TrustNoCredentials, Locality: backends.LocalityExternal,
		ModelMap: map[string]backends.ModelSpec{"pin/rerank": {Model: "rerank-2.5"}},
		Enabled:  true,
	}})
	if bp.Snapshot()[0].HasRole(backends.RoleRerank) {
		t.Fatal("HasRole counts the pin-only entry as a role")
	}
	rec := manageReqWithPool(t, adminAR(), bp, map[string]any{
		"action": "backend-update", "id": "0190-pin-rr",
		"data": map[string]any{"metadata": map[string]any{"score_domain": "probability"}},
	})
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "confirm_score_domain_change") {
		t.Errorf("update of a pin-only reranker's domain without confirm: %d %s, want 400 naming the confirm", rec.Code, rec.Body.String())
	}
	rec = manageReqWithPool(t, adminAR(), backends.NewPool(nil, nil), map[string]any{
		"action": "backend-create",
		"data": map[string]any{
			"name": "voyage-pinned", "base_url": "https://api.voyageai.com", "protocol": "rerank", "roles": []string{},
			"model_map": map[string]any{"pin/rerank": "rerank-2.5"},
			"metadata":  map[string]any{"score_domain": "probability"},
		},
	})
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "confirm_score_domain_change") {
		t.Errorf("create of a pin-only reranker with a domain without confirm: %d %s, want 400 naming the confirm", rec.Code, rec.Body.String())
	}
}

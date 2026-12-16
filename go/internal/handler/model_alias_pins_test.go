package handler

import (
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

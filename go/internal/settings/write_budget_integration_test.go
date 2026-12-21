//go:build integration

package settings

import (
	"context"
	"testing"

	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// TestTenantWriteBudget (issue #597): query.rate_limit_write is a budget of
// the tenant. A row at any scope of the tenant reaches the generation of each
// of its scopes, the strictest counts, and 0 (no limit) is the laxest. A row
// only tightens another scope: a laxer one leaves that scope at its own row or
// the _global value. Another tenant's scopes and a scope no tenant owns are
// not touched, and no other key of a neighbour's row comes along.
//
//	go test -tags=integration ./internal/settings/ -run TestTenantWriteBudget -count=1 -v
func TestTenantWriteBudget(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	resetEnv(t)
	base, issues := envBuild(t)
	if config.HasErrors(issues) {
		t.Fatalf("env base must validate: %v", issues)
	}
	if base.Query.RateLimitWrite != 100 {
		t.Fatalf("fixture: base budget %d, want the default 100", base.Query.RateLimitWrite)
	}
	const main, g1, g2, other, unowned = "wb-a:main", "wb-a:c1", "wb-a:z9", "wb-b:main", "wb-none"
	for slug, scopes := range map[string][]string{"wb-a": {main, g1, g2}, "wb-b": {other}} {
		tn, err := store.CreateTenant(ctx, pool, slug, slug)
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range scopes {
			if _, err := pool.Exec(ctx, `INSERT INTO context_tenant_scopes (scope, tenant_id) VALUES ($1, $2::uuid) ON CONFLICT DO NOTHING`, s, tn.ID); err != nil {
				t.Fatal(err)
			}
		}
	}

	for _, tc := range []struct {
		name string
		rows map[string]string // scope → value of query.rate_limit_write
		want map[string]int
	}{
		{"no row", nil, map[string]int{main: 100, g1: 100, g2: 100, other: 100, unowned: 100}},
		{"the owner lowers it", map[string]string{main: `40`}, map[string]int{main: 40, g1: 40, g2: 40, other: 100, unowned: 100}},
		{"a group's own stricter row", map[string]string{main: `40`, g1: `10`}, map[string]int{main: 10, g1: 10, g2: 10, other: 100}},
		{"a group's own laxer row", map[string]string{main: `40`, g1: `60`}, map[string]int{main: 40, g1: 40, g2: 40, other: 100}},
		{"a laxer row raises no other scope", map[string]string{main: `500`}, map[string]int{main: 500, g1: 100, g2: 100, other: 100}},
		{"no limit is the laxest", map[string]string{main: `0`, g1: `70`}, map[string]int{main: 70, g1: 70, g2: 70, other: 100}},
		{"no limit at the _global value", map[string]string{store.GlobalScope: `0`, main: `40`}, map[string]int{main: 40, g1: 40, g2: 40, other: 0}},
		{"a row that is no limit does not count", map[string]string{main: `"many"`, g1: `-5`, g2: `90`}, map[string]int{main: 90, g1: 90, g2: 90, other: 100}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := pool.Exec(ctx, `DELETE FROM context_settings`); err != nil {
				t.Fatal(err)
			}
			// The blob budget falls back to the write budget; a neighbour's other
			// key stays the neighbour's.
			upsertScopeIT(t, pool, "pool.blob_rate_limit_write", store.GlobalScope, `0`)
			upsertScopeIT(t, pool, "rerank.blend_weight", main, `0.6`)
			for scope, v := range tc.rows {
				upsertScopeIT(t, pool, WriteBudgetKey, scope, v)
			}
			st := config.NewStore(base)
			st.SetOverlay(TenantOverlay(pool))
			if err := Reload(ctx, pool, st); err != nil {
				t.Fatal(err)
			}
			global := st.Snapshot()
			before := global.Query.RateLimitWrite
			for scope, want := range tc.want {
				cfg := st.SnapshotForTenant(ctx, scope)
				if got := cfg.Query.RateLimitWrite; got != want {
					t.Errorf("%s: write budget %d, want %d", scope, got, want)
				}
				if got := cfg.BlobWriteLimit(); got != want {
					t.Errorf("%s: blob budget %d, want the write budget %d", scope, got, want)
				}
				if tighter := cfg.Query.RateLimitWrite != before; tighter && cfg.Source(WriteBudgetKey) != config.SourceTenant {
					t.Errorf("%s: source %q, want tenant", scope, cfg.Source(WriteBudgetKey))
				}
				if scope != main && cfg.Rerank.BlendWeight != global.Rerank.BlendWeight {
					t.Errorf("%s: blend weight %v came along from %s", scope, cfg.Rerank.BlendWeight, main)
				}
			}
			t.Setenv(EnvDisable, "1") // the override layer off: no other scope's row is read
			if cfg, err := TenantOverlay(pool)(ctx, base, g2); err != nil || (tc.rows[g2] == "" && cfg != base) {
				t.Errorf("with %s: %v %v, want the base", EnvDisable, cfg.Query.RateLimitWrite, err)
			}
			if st.Snapshot() != global || global.Query.RateLimitWrite != before {
				t.Errorf("the base generation changed: %d, was %d", global.Query.RateLimitWrite, before)
			}
		})
	}
}

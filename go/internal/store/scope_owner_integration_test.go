//go:build integration

package store_test

import (
	"context"
	"maps"
	"slices"
	"testing"

	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// TestScopeOwnerConfigs pins the rule of events.backgroundTenantFor as
// ScopeOwnerConfigs states it: a scope of the default tenant resolves under
// _global, a scope of any other tenant under that tenant's first owned scope
// in scope order (whichever of its scopes is asked for), and a scope no
// tenant owns is absent. Each owned scope carries every scope of its tenant
// that holds a row on the key, whichever of them is asked for: the first
// scope, another one, and the default tenant's scopes alike, and not a row
// of another key.
func TestScopeOwnerConfigs(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	tenant, err := store.CreateTenant(ctx, pool, "sown", "sown")
	if err != nil {
		t.Fatal(err)
	}
	// Assigned out of order, so the first owned scope is not the first one
	// assigned.
	for _, s := range []string{"sown:zeta", "sown:alpha", "sown:mid"} {
		if _, err := store.AssignTenantScope(ctx, pool, tenant.ID, s, nil); err != nil {
			t.Fatalf("assign %s: %v", s, err)
		}
	}
	const key = "pool.scope_sensitivity_floor"
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range []struct{ key, scope string }{
		{key, "sown:mid"}, {key, "sown:zeta"}, {"rerank.enabled", "sown:alpha"}, {key, "private"},
	} {
		value := []byte(`"{}"`)
		if row.key != key {
			value = []byte(`true`)
		}
		if err := store.UpsertSetting(ctx, tx, row.key, row.scope, value, nil); err != nil {
			t.Fatalf("row %s at %s: %v", row.key, row.scope, err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	got, err := store.ScopeOwnerConfigs(ctx, pool, key, []string{"private", "shared", "sown:zeta", "sown:mid", "sown:alpha", "nobody"})
	if err != nil {
		t.Fatal(err)
	}
	sown := store.ScopeOwnerConfig{ConfigScope: "sown:alpha", RowScopes: []string{"sown:mid", "sown:zeta"}}
	dflt := store.ScopeOwnerConfig{ConfigScope: store.GlobalScope, RowScopes: []string{"private"}}
	want := map[string]store.ScopeOwnerConfig{
		"private": dflt, "shared": dflt,
		"sown:zeta": sown, "sown:mid": sown, "sown:alpha": sown,
	}
	if len(got) != len(want) {
		t.Errorf("ScopeOwnerConfigs = %v, want %v", got, want)
	}
	for s, w := range want {
		if g, ok := got[s]; !ok || g.ConfigScope != w.ConfigScope || !slices.Equal(g.RowScopes, w.RowScopes) {
			t.Errorf("ScopeOwnerConfigs[%s] = %+v (%v), want %+v", s, g, ok, w)
		}
	}
	// The scheduler's form of the same rule: TenantScopes ORDER BY scope,
	// first entry.
	owned, err := store.TenantScopes(ctx, pool, tenant.ID)
	if err != nil || len(owned) == 0 || owned[0] != want["sown:zeta"].ConfigScope {
		t.Errorf("TenantScopes = %v (%v), want %q first", owned, err, want["sown:zeta"].ConfigScope)
	}

	empty, err := store.ScopeOwnerConfigs(ctx, pool, key, nil)
	if err != nil || len(empty) != 0 {
		t.Errorf("no scopes: %v, %v; want an empty map and no read", empty, err)
	}
}

// TestTenantScopesOf: every scope asked for that a tenant owns maps to all
// scopes of that tenant, the default tenant included; a scope nobody owns is
// absent.
func TestTenantScopesOf(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	tenant, err := store.CreateTenant(ctx, pool, "tsof", "tsof")
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{"tsof:zeta", "tsof:alpha"} {
		if _, err := store.AssignTenantScope(ctx, pool, tenant.ID, s, nil); err != nil {
			t.Fatalf("assign %s: %v", s, err)
		}
	}
	defaultOwned, err := store.TenantScopes(ctx, pool, store.DefaultTenantID)
	if err != nil || len(defaultOwned) == 0 {
		t.Fatalf("default tenant scopes: %v, %v", defaultOwned, err)
	}
	got, err := store.TenantScopesOf(ctx, pool, []string{"tsof:zeta", "private", "nobody"})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || !slices.Equal(got["tsof:zeta"], []string{"tsof:alpha", "tsof:zeta"}) || !slices.Equal(got["private"], defaultOwned) {
		t.Errorf("TenantScopesOf = %v, want tsof:zeta -> [tsof:alpha tsof:zeta] and private -> %v", got, defaultOwned)
	}
	empty, err := store.TenantScopesOf(ctx, pool, nil)
	if err != nil || len(empty) != 0 {
		t.Errorf("no scopes: %v, %v; want an empty map and no read", empty, err)
	}
}

// TestConfigScopeOwnedScopes: a non-default tenant's configuration scope (its
// first owned scope) maps to every scope it owns; another scope of the same
// tenant, a default-tenant scope and a scope nobody owns are no tenant's
// configuration scope.
func TestConfigScopeOwnedScopes(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	tenant, err := store.CreateTenant(ctx, pool, "cown", "cown")
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{"cown:zeta", "cown:alpha"} {
		if _, err := store.AssignTenantScope(ctx, pool, tenant.ID, s, nil); err != nil {
			t.Fatalf("assign %s: %v", s, err)
		}
	}
	got, err := store.ConfigScopeOwnedScopes(ctx, pool, []string{"cown:alpha", "cown:zeta", "private", "nobody"})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || !slices.Equal(got["cown:alpha"], []string{"cown:alpha", "cown:zeta"}) {
		t.Errorf("ConfigScopeOwnedScopes = %v, want only cown:alpha -> [cown:alpha cown:zeta]", got)
	}
}

// TestSettingScopesWithRow names the scopes holding a row on the key, and
// only those.
func TestSettingScopesWithRow(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertSetting(ctx, tx, "pool.scope_sensitivity_floor", "swr:one", []byte(`"{}"`), nil); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertSetting(ctx, tx, "rerank.enabled", "swr:two", []byte(`true`), nil); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	got, err := store.SettingScopesWithRow(ctx, pool, "pool.scope_sensitivity_floor", []string{"swr:one", "swr:two", "swr:none"})
	if err != nil {
		t.Fatal(err)
	}
	if !maps.Equal(got, map[string]bool{"swr:one": true}) {
		t.Errorf("SettingScopesWithRow = %v, want only swr:one", got)
	}
}

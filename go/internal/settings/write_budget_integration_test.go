//go:build integration

package settings

import (
	"context"
	"fmt"
	"testing"

	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// TestReadWriteBudget (issue #597): query.rate_limit_write is a budget of the
// tenant a key is bound to. A row at any scope of the tenant counts for a key
// with any home scope, the strictest holds, and 0 (no limit) is the laxest. A
// row only tightens another scope: a laxer one leaves a key homed elsewhere at
// its own row or the _global value. A key homed in a scope of another tenant
// takes the row at that scope as its configuration does, no other row of that
// tenant, and every row of its own.
//
//	go test -tags=integration ./internal/settings/ -run TestReadWriteBudget -count=1 -v
func TestReadWriteBudget(t *testing.T) {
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
	var a, b string
	for _, tn := range []struct {
		id     *string
		slug   string
		scopes []string
	}{{&a, "wb-a", []string{main, g1, g2}}, {&b, "wb-b", []string{other}}} {
		made, err := store.CreateTenant(ctx, pool, tn.slug, tn.slug)
		if err != nil {
			t.Fatal(err)
		}
		*tn.id = made.ID
		for _, s := range tn.scopes {
			if _, err := pool.Exec(ctx, `INSERT INTO context_tenant_scopes (scope, tenant_id) VALUES ($1, $2::uuid) ON CONFLICT DO NOTHING`, s, made.ID); err != nil {
				t.Fatal(err)
			}
		}
	}
	type key struct{ tenant, home string }
	mainKey, g1Key, g2Key, otherKey := key{a, main}, key{a, g1}, key{a, g2}, key{b, other}
	// The keys of one tenant homed in a scope of the other, of none, and a
	// key bound to no tenant.
	aInB, bInA, looseKey, noTenant := key{a, other}, key{b, g1}, key{a, unowned}, key{"", g1}

	const global = store.GlobalScope
	for _, tc := range []struct {
		name string
		rows map[string]string // scope → value of query.rate_limit_write
		want map[key]int
	}{
		{"no row", nil, map[key]int{mainKey: 100, g1Key: 100, g2Key: 100, otherKey: 100, looseKey: 100, noTenant: 100}},
		{"the owner lowers it", map[string]string{main: `40`}, map[key]int{mainKey: 40, g1Key: 40, g2Key: 40, otherKey: 100, looseKey: 40, noTenant: 100}},
		{"a group's own stricter row", map[string]string{main: `40`, g1: `10`}, map[key]int{mainKey: 10, g1Key: 10, g2Key: 10, otherKey: 100, noTenant: 10}},
		{"a group's own laxer row", map[string]string{main: `40`, g1: `60`}, map[key]int{mainKey: 40, g1Key: 40, g2Key: 40, otherKey: 100}},
		{"a laxer row raises no other scope", map[string]string{main: `500`}, map[key]int{mainKey: 500, g1Key: 100, g2Key: 100, otherKey: 100}},
		{"no limit is the laxest", map[string]string{main: `0`, g1: `70`}, map[key]int{mainKey: 70, g1Key: 70, g2Key: 70, otherKey: 100}},
		{"no limit at the _global value", map[string]string{global: `0`, main: `40`}, map[key]int{mainKey: 40, g1Key: 40, g2Key: 40, otherKey: 0}},
		{"no limit at all", map[string]string{main: `0`, g1: `0`}, map[key]int{mainKey: 0, g1Key: 0, g2Key: 100, otherKey: 100}},
		{"a row that is no limit does not count", map[string]string{main: `"many"`, g1: `-5`, g2: `90`}, map[key]int{mainKey: 90, g1Key: 90, g2Key: 90, otherKey: 100}},
		{"the _global value is no limit", map[string]string{global: `[]`}, map[key]int{mainKey: 100, otherKey: 100}},
		{"a key homed in another tenant's scope", map[string]string{main: `3`, g1: `20`, other: `30`}, map[key]int{aInB: 3, bInA: 20, otherKey: 30, g1Key: 3}},
		{"no other row of the tenant it is homed in", map[string]string{main: `3`}, map[key]int{bInA: 100, aInB: 3, otherKey: 100}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := pool.Exec(ctx, `DELETE FROM context_settings`); err != nil {
				t.Fatal(err)
			}
			for scope, v := range tc.rows {
				upsertScopeIT(t, pool, WriteBudgetKey, scope, v)
			}
			for k, want := range tc.want {
				got, err := ReadWriteBudget(ctx, pool, base, k.tenant, k.home)
				if err != nil {
					t.Fatal(err)
				}
				if got.Limit != want {
					t.Errorf("a key of %q homed at %s: budget %d, want %d", k.tenant, k.home, got.Limit, want)
				}
				source := config.SourceTenant
				if _, own := tc.rows[k.home]; !own && want == 100 {
					source = "default"
				} else if !own && want == 0 {
					source = config.SourceSettings
				}
				if tc.name != "a row that is no limit does not count" && got.Source != source {
					t.Errorf("a key of %q homed at %s: %d from %q, want from %q", k.tenant, k.home, got.Limit, got.Source, source)
				}
				for _, row := range got.Rows {
					if fmt.Sprint(row.Limit) != tc.rows[row.Scope] || row.Scope == global {
						t.Errorf("a key of %q homed at %s: row %+v, want the rows %v but the _global one", k.tenant, k.home, row, tc.rows)
					}
				}
			}
			t.Setenv(EnvDisable, "1") // the override layer off: no row is read
			if got, err := ReadWriteBudget(ctx, nil, base, a, main); err != nil || got.Limit != 100 || got.Rows != nil {
				t.Errorf("with %s: %+v %v, want base's 100", EnvDisable, got, err)
			}
		})
	}
	if base.Query.RateLimitWrite != 100 {
		t.Errorf("the base generation changed: %d", base.Query.RateLimitWrite)
	}

	// The base of an instance that has not reloaded since the row at _global
	// went holds its value still; the rows decide.
	stale, _ := BuildFromRows(ctx, pool, []store.SettingOverride{{Key: WriteBudgetKey, Scope: global, Value: []byte(`0`)}}, []string{global})
	if stale.Query.RateLimitWrite != 0 || stale.Source(WriteBudgetKey) != config.SourceSettings {
		t.Fatalf("fixture: base %d from %q, want the row's 0", stale.Query.RateLimitWrite, stale.Source(WriteBudgetKey))
	}
	if _, err := pool.Exec(ctx, `DELETE FROM context_settings`); err != nil {
		t.Fatal(err)
	}
	if got, err := ReadWriteBudget(ctx, pool, stale, b, other); err != nil || got.Limit != 100 || got.Source != "default" {
		t.Errorf("without a row, over a base that still holds one: %+v %v, want the default 100", got, err)
	}
}

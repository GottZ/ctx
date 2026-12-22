//go:build integration

package store_test

import (
	"context"
	"fmt"
	"slices"
	"testing"

	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// scopeOwnerConfigsJoinSQL is ScopeOwnerConfigs' statement before issue #750:
// the rows of an owner read by a join of its scope list with context_settings,
// one index probe per scope of the owner.
const scopeOwnerConfigsJoinSQL = `SELECT t.scopes,
		        CASE WHEN t.tenant_id = $2::uuid THEN $3
		             ELSE (SELECT min(o.scope) FROM context_tenant_scopes o WHERE o.tenant_id = t.tenant_id)
		        END,
		        ARRAY(SELECT r.scope
		                FROM context_tenant_scopes o
		                JOIN context_settings r ON r.key = $4 AND r.scope = o.scope
		               WHERE o.tenant_id = t.tenant_id
		               ORDER BY r.scope)
		   FROM (SELECT ts.tenant_id, array_agg(ts.scope) AS scopes
		           FROM context_tenant_scopes ts
		          WHERE ts.scope = ANY($1::text[])
		          GROUP BY ts.tenant_id) t`

// TestScopeOwnerConfigsReadsTheRowsByOneArraySearch (issue #750, check B1 of
// #747): the background asks ScopeOwnerConfigs for the scopes of every
// tenant it iterates, and the query path for the read scopes of a key, which
// a grant can spread over many tenants. The statement reads each owner's rows
// with one array search on the unique index (key, scope) over the owner's
// scope list, where the join probed that index once per scope of the owner.
// Same answer, fewer buffers: 400 tenants of 50 scopes each, five floor rows
// beside the configuration per tenant and five rows of another key, under
// statistics, in the generic plan a pooled connection runs.
//
// RED before the change: the statement is the join, and the reader of 300
// scopes of 300 tenants reads as many buffers as the join (not fewer).
func TestScopeOwnerConfigsReadsTheRowsByOneArraySearch(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	const tenants, perTenant = 400, 50
	// Seeded in slices of 50 tenants: one statement over every scope runs
	// out of the test database's lock table (out of shared memory).
	seeds := []string{
		fmt.Sprintf(`INSERT INTO context_tenants (slug, display_name) SELECT 'sp' || lpad(i::text, 4, '0'), 'sp' FROM generate_series(1, %d) i`, tenants),
	}
	for b := 0; b < tenants; b += 50 {
		in := fmt.Sprintf(`t.slug BETWEEN 'sp%04d' AND 'sp%04d'`, b+1, b+50)
		seeds = append(seeds,
			fmt.Sprintf(`INSERT INTO context_tenant_scopes (scope, tenant_id)
			   SELECT t.slug || ':' || lpad(j::text, 2, '0'), t.id FROM context_tenants t, generate_series(0, %d) j WHERE %s`, perTenant-1, in),
			`INSERT INTO context_settings (key, scope, value)
			   SELECT 'pool.scope_sensitivity_floor', t.slug || ':' || lpad(j::text, 2, '0'),
			          to_jsonb(json_build_object(t.slug || ':' || lpad(j::text, 2, '0'), 'internal')::text)
			     FROM context_tenants t, generate_series(1, 5) j WHERE `+in,
			`INSERT INTO context_settings (key, scope, value)
			   SELECT 'rerank.enabled', t.slug || ':' || lpad(j::text, 2, '0'), to_jsonb('true'::text)
			     FROM context_tenants t, generate_series(6, 10) j WHERE `+in)
	}
	seeds = append(seeds, `ANALYZE context_tenants`, `ANALYZE context_tenant_scopes`, `ANALYZE context_settings`)
	for _, st := range seeds {
		if _, err := pool.Exec(ctx, st); err != nil {
			t.Fatalf("seed: %v\n%s", err, st)
		}
	}
	spread := func(n int) []string {
		var s []string
		for i := 1; i <= n; i++ {
			s = append(s, fmt.Sprintf("sp%04d:07", i))
		}
		return s
	}
	dense := func(n int) []string {
		var s []string
		for i := 1; i <= n; i++ {
			for j := range perTenant {
				s = append(s, fmt.Sprintf("sp%04d:%02d", i, j))
			}
		}
		return s
	}
	const key = "pool.scope_sensitivity_floor"
	for _, c := range []struct {
		name   string
		scopes []string
		fewer  bool // the array search must read fewer buffers than the join
	}{
		{"one_scope", []string{"sp0042:07"}, false},
		{"50_scopes_of_1_tenant", dense(1), false}, // the background's read for one tenant
		{"300_scopes_of_6_tenants", dense(6), false},
		{"300_scopes_of_300_tenants", spread(300), true},
	} {
		t.Run(c.name, func(t *testing.T) {
			args := []any{c.scopes, store.DefaultTenantID, store.GlobalScope, key}
			answer := func(sql string) map[string]store.ScopeOwnerConfig {
				rows, err := pool.Query(ctx, sql, args...)
				if err != nil {
					t.Fatal(err)
				}
				defer rows.Close()
				out := map[string]store.ScopeOwnerConfig{}
				for rows.Next() {
					var owned []string
					var oc store.ScopeOwnerConfig
					if err := rows.Scan(&owned, &oc.ConfigScope, &oc.RowScopes); err != nil {
						t.Fatal(err)
					}
					for _, s := range owned {
						out[s] = oc
					}
				}
				if err := rows.Err(); err != nil {
					t.Fatal(err)
				}
				return out
			}
			got, want := answer(store.ScopeOwnerConfigsSQLForTest), answer(scopeOwnerConfigsJoinSQL)
			call, err := store.ScopeOwnerConfigs(ctx, pool, key, c.scopes)
			if err != nil {
				t.Fatal(err)
			}
			for s, g := range got {
				if call[s].ConfigScope != g.ConfigScope || !slices.Equal(call[s].RowScopes, g.RowScopes) {
					t.Fatalf("%s: ScopeOwnerConfigs answers %+v, its statement %+v", s, call[s], g)
				}
			}
			if len(got) != len(c.scopes) || len(got) != len(want) {
				t.Fatalf("answers %d scopes, the join %d, asked %d", len(got), len(want), len(c.scopes))
			}
			for s, w := range want {
				g := got[s]
				if g.ConfigScope != w.ConfigScope || !slices.Equal(g.RowScopes, w.RowScopes) || len(g.RowScopes) != 5 {
					t.Fatalf("%s: %+v, the join %+v (five row scopes each)", s, g, w)
				}
			}
			now := testdb.ExplainGeneric(t, pool, store.ScopeOwnerConfigsSQLForTest, args...)
			join := testdb.ExplainGeneric(t, pool, scopeOwnerConfigsJoinSQL, args...)
			t.Logf("%s: array search %s, join %s", c.name, now, join)
			if now.Buffers > join.Buffers || c.fewer && now.Buffers*2 > join.Buffers {
				t.Errorf("%s: the statement reads %d buffers, the join %d; want at most the join's, and under half of it for a reader of many tenants",
					c.name, now.Buffers, join.Buffers)
			}
		})
	}
}

// TestTenantSettingRowsReadsItsOwnRows: every write reads its key's budget
// with TenantSettingRows (settings.ReadWriteBudget), so what the statement
// reads must follow the tenant's scopes and not the rows other tenants keep
// on the key: 400 tenants of 50 scopes, each with a row, in the generic plan a
// pooled connection runs.
func TestTenantSettingRowsReadsItsOwnRows(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	const key = "query.rate_limit_write"
	seeds := []string{`INSERT INTO context_tenants (slug, display_name) SELECT 'tr' || lpad(i::text, 4, '0'), 'tr' FROM generate_series(1, 400) i`}
	for b := 0; b < 400; b += 50 {
		seeds = append(seeds, fmt.Sprintf(`INSERT INTO context_tenant_scopes (scope, tenant_id)
			SELECT t.slug || ':' || lpad(j::text, 2, '0'), t.id FROM context_tenants t, generate_series(0, 49) j
			 WHERE t.slug BETWEEN 'tr%04d' AND 'tr%04d'`, b+1, b+50))
	}
	seeds = append(seeds,
		`INSERT INTO context_settings (key, scope, value) SELECT '`+key+`', scope, '50'::jsonb FROM context_tenant_scopes WHERE scope LIKE 'tr%'`,
		`INSERT INTO context_settings (key, scope, value) VALUES ('`+key+`', '_global', '90')`,
		`ANALYZE context_tenant_scopes`, `ANALYZE context_settings`)
	for _, st := range seeds {
		if _, err := pool.Exec(ctx, st); err != nil {
			t.Fatalf("seed: %v\n%s", err, st)
		}
	}
	var tenant string
	if err := pool.QueryRow(ctx, `SELECT id::text FROM context_tenants WHERE slug = 'tr0042'`).Scan(&tenant); err != nil {
		t.Fatal(err)
	}
	// Its 50 scopes, the home scope of another tenant and _global, each once.
	rows, err := store.TenantSettingRows(ctx, pool, key, tenant, "tr0007:03")
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 52 || rows[0].Scope != store.GlobalScope || rows[1].Scope != "tr0007:03" || rows[2].Scope != "tr0042:00" {
		t.Fatalf("%d rows, the first %+v; want 52 in scope order", len(rows), rows[:min(3, len(rows))])
	}
	for id, want := range map[string]int{"": 2, "no-uuid": 2} {
		if rows, err := store.TenantSettingRows(ctx, pool, key, id, "tr0007:03"); err != nil || len(rows) != want {
			t.Errorf("tenant %q: %d rows, %v; want the home scope's and the _global one", id, len(rows), err)
		}
	}
	got := testdb.ExplainGeneric(t, pool, store.TenantSettingRowsSQLForTest, key, tenant, "tr0007:03", store.GlobalScope)
	all := testdb.ExplainGeneric(t, pool, `SELECT r.key, r.scope, r.value FROM context_settings r WHERE r.key = $1 ORDER BY r.scope`, key)
	t.Logf("the tenant's rows %s, every tenant's %s", got, all)
	if got.Buffers*2 > all.Buffers {
		t.Errorf("the statement reads %d buffers, every row on the key %d; want under half", got.Buffers, all.Buffers)
	}
}

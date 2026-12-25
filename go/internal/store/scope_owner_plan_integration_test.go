//go:build integration

package store_test

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"testing"

	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// scopeOwnerConfigsJoinSQL is ScopeOwnerConfigs' statement before issue #750:
// the rows of an owner read by a join of its scope list with context_settings.
// What the join reads of that table is the planner's choice: a probe per scope
// of the owner, or for each owner the rows of every tenant on the key.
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
// with one array search on an index over the owner's scope list: one search
// per owner and not one per scope, and no row of another tenant or key. Same
// answer as the join: 400 tenants of 50 scopes each, five floor rows beside
// the configuration per tenant and five rows of another key, under statistics,
// in the generic plan a pooled connection runs.
//
// The searches and rows are counted in the plan of the statement itself. The
// buffers of the join are no measure for it: autovacuum of context_settings
// between the seed and the EXPLAIN gave the join another plan, its buffers
// fell from 22617 to 5338, and the test turned red.
//
// RED with the join as the statement, in each plan it can get: a probe per
// scope is 50 searches per owner, a hash or a merge join visits the rows of
// other tenants.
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
	// The state autovacuum would leave, so that it changes no plan later on.
	seeds = append(seeds, `VACUUM (ANALYZE) context_tenants`, `VACUUM (ANALYZE) context_tenant_scopes`, `VACUUM (ANALYZE) context_settings`)
	for _, st := range seeds {
		if _, err := pool.Exec(ctx, st); err != nil {
			t.Fatalf("seed: %v\n%s", err, st)
		}
	}
	var total int64
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM context_tenant_scopes`).Scan(&total); err != nil {
		t.Fatal(err)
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
		owners int64
	}{
		{"one_scope", []string{"sp0042:07"}, 1},
		{"50_scopes_of_1_tenant", dense(1), 1}, // the background's read for one tenant
		{"300_scopes_of_6_tenants", dense(6), 6},
		{"300_scopes_of_300_tenants", spread(300), 300},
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
			cost := testdb.ExplainGeneric(t, pool, store.ScopeOwnerConfigsSQLForTest, args...)
			searches, visited := tableReads(t, cost.Plan, "context_settings")
			_, listed := tableReads(t, cost.Plan, "context_tenant_scopes")
			t.Logf("%s: %d searches, %d rows, %d rows of the scope lists, %s", c.name, searches, visited, listed, cost)
			// A second search of an owner only where its rows cross a page of
			// the index.
			if searches < c.owners || searches > 2*c.owners || visited != 5*c.owners {
				t.Errorf("%s: the statement searches the indexes of context_settings %d times and visits %d of its rows for %d owners; want one search per owner, two at most, and the five rows each owner has:\n%s",
					c.name, searches, visited, c.owners, cost.Plan)
			}
			// The scope list of an owner twice, for its first scope and for the
			// search, and the asked scopes in one pass over the table at most.
			if most := perTenant*2*c.owners + total; listed > most {
				t.Errorf("%s: the statement visits %d rows of context_tenant_scopes for %d owners, want %d at most:\n%s", c.name, listed, c.owners, most, cost.Plan)
			}
		})
	}
}

// tableReads is what the execution behind a plan read of a table: the searches
// of its indexes, and the rows its scans visited, kept or not. EXPLAIN rounds
// the rows a scan left out to whole ones per loop, so a scan of many loops may
// hide less than half a row of each.
func tableReads(t *testing.T, plan, name string) (searches, visited int64) {
	t.Helper()
	type node struct {
		Relation  string  `json:"Relation Name"`
		Rows      float64 `json:"Actual Rows"`
		Filtered  float64 `json:"Rows Removed by Filter"`
		Rechecked float64 `json:"Rows Removed by Index Recheck"`
		Loops     float64 `json:"Actual Loops"`
		Searches  int64   `json:"Index Searches"` // of all loops
		Plans     []node
	}
	var doc []struct{ Plan node }
	if err := json.Unmarshal([]byte(plan), &doc); err != nil || len(doc) != 1 {
		t.Fatalf("plan: %v (%d documents)", err, len(doc))
	}
	// The index scans of a bitmap scan name no table: theirs is the one above.
	var walk func(n node, above string)
	walk = func(n node, above string) {
		if n.Relation == name {
			visited += int64(math.Round((n.Rows + n.Filtered + n.Rechecked) * n.Loops))
		}
		table := cmp.Or(n.Relation, above)
		if table == name {
			searches += n.Searches
		}
		for _, k := range n.Plans {
			walk(k, table)
		}
	}
	walk(doc[0].Plan, "")
	return searches, visited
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
	if rows, err := store.TenantSettingRows(ctx, pool, key, tenant, "tr0007:03", "tr0009:01", "tr0042:07"); err != nil || len(rows) != 53 {
		t.Errorf("three scopes, one of them the tenant's: %d rows, %v; want 53, each once", len(rows), err)
	}
	got := testdb.ExplainGeneric(t, pool, store.TenantSettingRowsSQLForTest, key, tenant, []string{"tr0007:03", store.GlobalScope})
	all := testdb.ExplainGeneric(t, pool, `SELECT r.key, r.scope, r.value FROM context_settings r WHERE r.key = $1 ORDER BY r.scope`, key)
	t.Logf("the tenant's rows %s, every tenant's %s", got, all)
	if got.Buffers*2 > all.Buffers {
		t.Errorf("the statement reads %d buffers, every row on the key %d; want under half", got.Buffers, all.Buffers)
	}
}

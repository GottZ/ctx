//go:build integration

package store_test

// Issue #598: what the label check of keyset-provision costs under the tenant
// lock, by the number of keys, with and without idx_api_keys_tenant_label. A
// measurement, no pin (that is TestKeysetLabelStatementsReadTheirLabelsOnly);
// skipped without CTX_KEYSET_KEYS. The numbers in the header of migration 209
// and in docs/multi-tenancy.md come from it.
//
//	CTX_KEYSET_KEYS=10000,100000,1000000 go test -tags=integration -p 1 -count=1 -v -timeout 60m \
//	  -run 'TestKeysetLabelCheckAtSize' ./internal/store/

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// klmCount is keysetKeyQuotaTx's count, the statement of a set that still
// reads every active key of the tenant (max_keys set).
const klmCount = `SELECT count(*) FROM context_api_keys WHERE tenant_id = $1::uuid AND active = true`

func klmExec(t *testing.T, pool *pgxpool.Pool, sql string, args ...any) time.Duration {
	t.Helper()
	t0 := time.Now()
	if _, err := pool.Exec(context.Background(), sql, args...); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
	return time.Since(t0)
}

func klmMedian(d []float64) float64 {
	slices.Sort(d)
	return d[len(d)/2]
}

func TestKeysetLabelCheckAtSize(t *testing.T) {
	sizes := os.Getenv("CTX_KEYSET_KEYS")
	if sizes == "" {
		t.Skip("CTX_KEYSET_KEYS unset: measurement only")
	}
	ctx := context.Background()
	for _, s := range strings.Split(sizes, ",") {
		n, err := strconv.Atoi(s)
		if err != nil {
			t.Fatal(err)
		}
		for _, shape := range []string{"one tenant", "many tenants"} {
			t.Run(fmt.Sprintf("keys=%d/%s", n, strings.ReplaceAll(shape, " ", "_")), func(t *testing.T) {
				pool := testdb.SetupTestDB(t)
				tid := freshTenant(t, ctx, pool, "klm")
				klmExec(t, pool, `UPDATE context_tenants SET max_scopes = NULL, max_keys = NULL WHERE id = $1::uuid`, tid)
				ksScope(t, pool, "klm:main", tid)
				klmExec(t, pool, `ALTER TABLE context_api_keys DISABLE TRIGGER USER`)
				// Many tenants: 100 keys each, interleaved, the measured tenant one of them.
				tenants := 1
				if shape == "many tenants" {
					tenants = n / 100
					klmExec(t, pool, `INSERT INTO context_tenants (slug, display_name) SELECT 'klm-o' || g, 'klm' FROM generate_series(1, $1::int) g`, tenants-1)
				}
				klmExec(t, pool, `CREATE TABLE klm_t AS SELECT row_number() OVER (ORDER BY (id <> $1::uuid), id) - 1 AS nr, id FROM context_tenants WHERE id = $1::uuid OR slug LIKE 'klm-o%'`, tid)
				klmExec(t, pool, `CREATE TABLE klm_k AS SELECT g, uuidv7() AS pid FROM generate_series(1, $1::int) g`, n)
				klmExec(t, pool, `INSERT INTO context_principals (id, display_name) SELECT pid, 'klm-' || g FROM klm_k`)
				klmExec(t, pool, `INSERT INTO context_api_keys (label, key_hash, home_scope, allowed_scopes, tenant_id, principal_id, scope_narrowing)
					SELECT 'hermes:discord:' || (100000000000000000 + g)::text || ':members', encode(sha256(g::text::bytea), 'hex'), 'klm:d' || g, ARRAY['klm:main', 'klm:k' || g], t.id, k.pid, 'required'
					  FROM klm_k k JOIN klm_t t ON t.nr = k.g % $1::int ORDER BY k.g`, tenants)
				klmExec(t, pool, `ALTER TABLE context_api_keys ENABLE TRIGGER USER`)
				klmExec(t, pool, `VACUUM ANALYZE context_api_keys`)
				var heap, own int64
				if err := pool.QueryRow(ctx, `SELECT pg_relation_size('context_api_keys') / 8192, (SELECT count(*) FROM context_api_keys WHERE tenant_id = $1::uuid)`, tid).Scan(&heap, &own); err != nil {
					t.Fatal(err)
				}
				t.Logf("%d keys, %d tenants, %d of the measured one; heap %d pages", n, tenants, own, heap)

				// Free labels, spread evenly between the ones that exist: each is a
				// descent of its own in the index.
				round := 0
				labels := func(k int) []string {
					round++
					l := make([]string, k)
					for i := range l {
						l[i] = fmt.Sprintf("hermes:discord:%d:round%d", 100000000000000000+(i+1)*(n/(k+1)), round)
					}
					return l
				}
				set := func(k int, replace bool, maxKeys any) float64 {
					klmExec(t, pool, `UPDATE context_tenants SET max_keys = $2 WHERE id = $1::uuid`, tid, maxKeys)
					var ms []float64
					for range 7 {
						keys := make([]store.KeysetKey, k)
						for i, l := range labels(k) {
							keys[i] = ksKey(l, "klm:main", replace)
						}
						t0 := time.Now()
						if _, err := store.ProvisionKeyset(ctx, pool, tid, nil, keys, store.AuditStamp{}); err != nil {
							t.Fatal(err)
						}
						ms = append(ms, float64(time.Since(t0).Microseconds())/1000)
					}
					return klmMedian(ms)
				}
				measure := func(what string) {
					for _, k := range []int{1, 64} {
						var custom, generic []float64
						var cc, cg testdb.PlanCost
						for range 7 {
							cc = testdb.ExplainCustom(t, pool, store.KeysetLabelsTakenSQL, tid, labels(k), []string{})
							cg = testdb.ExplainGeneric(t, pool, store.KeysetLabelsTakenSQL, tid, labels(k), []string{})
							custom, generic = append(custom, cc.ExecMs), append(generic, cg.ExecMs)
						}
						t.Logf("%s: label check, %d labels: custom %d buffers %.2f ms, generic %d buffers %.2f ms (median of 7)", what, k, cc.Buffers, klmMedian(custom), cg.Buffers, klmMedian(generic))
					}
					rows, err := pool.Query(ctx, "EXPLAIN (ANALYZE, BUFFERS) "+store.KeysetLabelsTakenSQL, tid, labels(64), []string{})
					if err != nil {
						t.Fatal(err)
					}
					for rows.Next() {
						var line string
						if err := rows.Scan(&line); err != nil {
							t.Fatal(err)
						}
						if i := strings.Index(line, "ANY ("); i > 0 && len(line) > i+60 {
							line = line[:i+40] + " …"
						}
						t.Logf("%s: plan: %s", what, line)
					}
					rows.Close()
					var count []float64
					var c testdb.PlanCost
					for range 7 {
						c = testdb.ExplainCustom(t, pool, klmCount, tid)
						count = append(count, c.ExecMs)
					}
					t.Logf("%s: key count of max_keys: %d buffers %.2f ms", what, c.Buffers, klmMedian(count))
					for _, k := range []int{1, 64} {
						t.Logf("%s: whole set of %d keys: %.1f ms; with max_keys set %.1f ms; with replace_label %.1f ms", what, k, set(k, false, nil), set(k, false, 100000000), set(k, true, nil))
					}
				}
				measure("with index")
				klmExec(t, pool, `DROP INDEX idx_api_keys_tenant_label`)
				measure("without index")
			})
		}
	}
}

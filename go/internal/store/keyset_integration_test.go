//go:build integration

// ProvisionKeyset (Achse 02 C-3) under concurrent writes of the same tenant
// (Präambel 9a): every value the set is decided on — max_scopes, max_keys,
// the tenant's scopes, the role of a key replace_label would deactivate — is
// read after the tenant row lock that every scope and key write of the tenant
// takes first. Each interleaving test holds that lock on a second connection,
// changes the value there, starts ProvisionKeyset (which waits for the
// lock), commits, and checks the set was decided on the committed value. Two
// concurrent sets with replace_label on one label end with one active key.
// The cost test logs what a set of 64 scopes and 64 keys takes.
//
//	go test -tags=integration -p 1 -count=1 -v -run 'TestKeyset' ./internal/store/
package store_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

func ksScope(t *testing.T, pool *pgxpool.Pool, scope, tid string) {
	t.Helper()
	if _, err := pool.Exec(context.Background(), `INSERT INTO context_tenant_scopes (scope, tenant_id) VALUES ($1, $2::uuid)`, scope, tid); err != nil {
		t.Fatalf("seed scope %s: %v", scope, err)
	}
}

func ksActive(t *testing.T, pool *pgxpool.Pool, tid, label string) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM context_api_keys WHERE tenant_id = $1::uuid AND label = $2 AND active`, tid, label).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func ksKey(label, home string, replace bool) store.KeysetKey {
	return store.KeysetKey{Label: label, HomeScope: home, ScopeNarrowing: "required", ReplaceLabel: replace}
}

// TestKeysetReadsTheLimitUnderTheLock: max_keys drops to 0 while the set
// waits for the tenant lock. Read before the lock, the old limit (50) would
// let the key through; read under it, the set is refused and nothing exists.
func TestKeysetReadsTheLimitUnderTheLock(t *testing.T) {
	ctx := context.Background()
	pool := testdb.SetupTestDB(t)
	tid := freshTenant(t, ctx, pool, "ks-lim")
	err := ownerInterleave(ctx, t, pool, tid,
		func(tx pgx.Tx) {
			if _, err := tx.Exec(ctx, `UPDATE context_tenants SET max_keys = 0 WHERE id = $1::uuid`, tid); err != nil {
				t.Fatal(err)
			}
		},
		func() error {
			_, err := store.ProvisionKeyset(ctx, pool, tid, []string{"ks-lim:a"}, []store.KeysetKey{ksKey("ks-lim-k", "ks-lim:a", false)}, store.AuditStamp{})
			return err
		})
	var qe *store.KeysetQuotaError
	if !errors.As(err, &qe) || !qe.Keys || qe.Limit != 0 || !errors.Is(err, store.ErrKeyQuotaExceeded) {
		t.Errorf("max_keys 0 committed while the set waited: err %v, want the key quota refusal with limit 0", err)
	}
	var scopes int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM context_tenant_scopes WHERE tenant_id = $1::uuid`, tid).Scan(&scopes); err != nil || scopes != 0 {
		t.Errorf("the refused set left %d scope(s) (err %v)", scopes, err)
	}
	if n := ksActive(t, pool, tid, "ks-lim-k"); n != 0 {
		t.Errorf("the refused set left %d key(s)", n)
	}
}

// TestKeysetReplaceDecidesOnTheRoleUnderTheLock: the member key that
// replace_label names is promoted to admin while the set waits for the lock.
// Read before the lock it is a member key and would be deactivated; read under
// it, it is an admin key and the set is refused.
func TestKeysetReplaceDecidesOnTheRoleUnderTheLock(t *testing.T) {
	ctx := context.Background()
	pool := testdb.SetupTestDB(t)
	tid := freshTenant(t, ctx, pool, "ks-rol")
	ksScope(t, pool, "ks-rol:a", tid)
	id := seedKeyRole(t, pool, "ks-rol-label", tid, "member", true)
	err := ownerInterleave(ctx, t, pool, tid,
		func(tx pgx.Tx) {
			if _, err := tx.Exec(ctx, `UPDATE context_api_keys SET tenant_role = 'admin' WHERE id = $1::uuid`, id); err != nil {
				t.Fatal(err)
			}
		},
		func() error {
			_, err := store.ProvisionKeyset(ctx, pool, tid, nil, []store.KeysetKey{ksKey("ks-rol-label", "ks-rol:a", true)}, store.AuditStamp{})
			return err
		})
	var ref *store.KeysetRefusal
	if !errors.Is(err, store.ErrKeysetLabelProtected) || !errors.As(err, &ref) || ref.Subject != "ks-rol-label" {
		t.Errorf("replace_label on a key promoted to admin while the set waited: err %v, want ErrKeysetLabelProtected naming the label", err)
	}
	if role, active := keyRoleActive(t, pool, id); role != "admin" || !active {
		t.Errorf("the admin key: role %s active %v, want admin and active", role, active)
	}
	if n := ksActive(t, pool, tid, "ks-rol-label"); n != 1 {
		t.Errorf("%d active key(s) with the label, want the admin key alone", n)
	}
}

// TestKeysetSeesAScopeCreatedMeanwhile: a scope-create of the same tenant
// commits the set's scope while the set waits for the lock. Looked up under
// the lock, the scope is the tenant's and kept (created=false); looked up
// before it, the set would insert it again and fail.
func TestKeysetSeesAScopeCreatedMeanwhile(t *testing.T) {
	ctx := context.Background()
	pool := testdb.SetupTestDB(t)
	tid := freshTenant(t, ctx, pool, "ks-mw")
	var set store.Keyset
	err := ownerInterleave(ctx, t, pool, tid,
		func(tx pgx.Tx) {
			if _, err := tx.Exec(ctx, `INSERT INTO context_tenant_scopes (scope, tenant_id) VALUES ('ks-mw:a', $1::uuid)`, tid); err != nil {
				t.Fatal(err)
			}
		},
		func() error {
			var err error
			set, err = store.ProvisionKeyset(ctx, pool, tid, []string{"ks-mw:a", "ks-mw:b"}, []store.KeysetKey{ksKey("ks-mw-k", "ks-mw:a", false)}, store.AuditStamp{})
			return err
		})
	if err != nil {
		t.Fatalf("set after a concurrent scope-create of one of its scopes: %v", err)
	}
	if got := fmt.Sprint(set.Scopes); got != "[{ks-mw:a false} {ks-mw:b true}]" {
		t.Errorf("scopes %s, want ks-mw:a kept and ks-mw:b created", got)
	}
}

// TestKeysetRefusesWhatIsNotTheTenants: the scope list names a scope another
// tenant holds (a row with this tenant's prefix assigned elsewhere — no API
// writes one, a hand edit or an old deployment can), and replace_label names
// the label of a server-admin key that holds the member role. Both refuse
// the whole set; the foreign scope keeps its tenant, the server-admin key
// stays active, and nothing of the set exists.
func TestKeysetRefusesWhatIsNotTheTenants(t *testing.T) {
	ctx := context.Background()
	pool := testdb.SetupTestDB(t)
	tid := freshTenant(t, ctx, pool, "ks-own")
	other := freshTenant(t, ctx, pool, "ks-other")
	ksScope(t, pool, "ks-own:main", tid)
	ksScope(t, pool, "ks-own:legacy", other)

	_, err := store.ProvisionKeyset(ctx, pool, tid, []string{"ks-own:new", "ks-own:legacy"}, nil, store.AuditStamp{})
	var ref *store.KeysetRefusal
	if !errors.Is(err, store.ErrKeysetScopeOutsideTenant) || !errors.As(err, &ref) || ref.Subject != "ks-own:legacy" {
		t.Errorf("scope list with another tenant's scope: err %v, want ErrKeysetScopeOutsideTenant naming it", err)
	}
	var owner string
	if err := pool.QueryRow(ctx, `SELECT tenant_id::text FROM context_tenant_scopes WHERE scope = 'ks-own:legacy'`).Scan(&owner); err != nil || owner != other {
		t.Errorf("ks-own:legacy belongs to %s (err %v), want the other tenant", owner, err)
	}

	// A key naming a scope no tenant holds — another prefix, or the tenant's
	// own prefix that the set does not create — gets the same refusal as a
	// foreign one: such a key would read the scope once someone registers it.
	for _, unknown := range []string{"ks-nobody:main", "ks-own:ghost"} {
		_, err = store.ProvisionKeyset(ctx, pool, tid, []string{"ks-own:new"},
			[]store.KeysetKey{{Label: "ks-own-unknown", HomeScope: "ks-own:new", AllowedScopes: []string{unknown}, ScopeNarrowing: "required"}}, store.AuditStamp{})
		if !errors.Is(err, store.ErrKeysetScopeOutsideTenant) || !errors.As(err, &ref) || ref.Subject != unknown {
			t.Errorf("a key naming %s, a scope no tenant holds: err %v, want ErrKeysetScopeOutsideTenant naming it", unknown, err)
		}
	}

	admin := seedKeyRole(t, pool, "ks-own-srv", tid, "member", true)
	if _, err := pool.Exec(ctx, `UPDATE context_api_keys SET is_admin = true WHERE id = $1::uuid`, admin); err != nil {
		t.Fatal(err)
	}
	_, err = store.ProvisionKeyset(ctx, pool, tid, []string{"ks-own:new"}, []store.KeysetKey{ksKey("ks-own-srv", "ks-own:new", true)}, store.AuditStamp{})
	if !errors.Is(err, store.ErrKeysetLabelProtected) {
		t.Errorf("replace_label on a server-admin key with the member role: err %v, want ErrKeysetLabelProtected", err)
	}
	if _, active := keyRoleActive(t, pool, admin); !active {
		t.Error("the server-admin key was deactivated")
	}
	var n int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM context_tenant_scopes WHERE scope = 'ks-own:new'`).Scan(&n); err != nil || n != 0 {
		t.Errorf("the refused sets left ks-own:new behind (%d, err %v)", n, err)
	}

	if _, err := store.ProvisionKeyset(ctx, pool, tid, []string{"ks-own:new"}, []store.KeysetKey{ksKey("ks-own-k", "ks-own:new", true)}, store.AuditStamp{}); err != nil {
		t.Errorf("control: a set of the tenant's own: %v", err)
	}
}

// TestKeysetTakesTheScopeGroupsInOrder: assigning a scope fires the trigger
// of migration 176, which takes the advisory locks of the row's groups
// ('s:<scope>', 't:<tenant>') in sorted order — the one order every writer
// of these groups keeps. A set assigns several scopes in one transaction.
// Here another transaction holds the group of the set's second scope and,
// while the set waits for it, asks for the tenant's group: taken in row
// order the set would already hold 't:<tenant>' and the two would deadlock
// (40P01 for one of them); taken all in sorted order first, the set waits for
// 's:' before it takes 't:' and both commit.
func TestKeysetTakesTheScopeGroupsInOrder(t *testing.T) {
	ctx := context.Background()
	pool := testdb.SetupTestDB(t)
	tid := freshTenant(t, ctx, pool, "ks-grp")
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock_shared(hashtext('ctx:embed_excluded:grp:' || $1))`, "s:ks-grp:b"); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := store.ProvisionKeyset(ctx, pool, tid, []string{"ks-grp:a", "ks-grp:b"}, nil, store.AuditStamp{})
		done <- err
	}()
	deadline := time.Now().Add(5 * time.Second)
	for {
		var waiting int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity
			 WHERE datname = current_database() AND wait_event = 'advisory' AND pid <> pg_backend_pid()`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the set never waited for the group the other transaction holds")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock_shared(hashtext('ctx:embed_excluded:grp:' || $1))`, "t:"+tid); err != nil {
		t.Errorf("the other transaction asks for the tenant's group while the set waits: %v, want it granted", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Errorf("commit of the other transaction: %v", err)
	}
	if err := <-done; err != nil {
		t.Errorf("the set: %v, want it committed after the other transaction", err)
	}
}

// TestKeysetDefaultTenantKeyHasNoImplicitShared: insertApiKeyTx gives a key
// of the default tenant without allowed_scopes the 'shared' scope; a set's
// key with none named gets none, and no write scope either.
func TestKeysetDefaultTenantKeyHasNoImplicitShared(t *testing.T) {
	ctx := context.Background()
	pool := testdb.SetupTestDB(t)
	set, err := store.ProvisionKeyset(ctx, pool, store.DefaultTenantID, []string{"default:ks-grp"},
		[]store.KeysetKey{ksKey("ks-default-grp", "default:ks-grp", false)}, store.AuditStamp{})
	if err != nil {
		t.Fatalf("set in the default tenant: %v", err)
	}
	var allowed, write []string
	if err := pool.QueryRow(ctx, `SELECT allowed_scopes, write_scopes FROM context_api_keys WHERE id = $1::uuid`, set.Keys[0].Key.ID).Scan(&allowed, &write); err != nil {
		t.Fatal(err)
	}
	if len(allowed) != 0 || len(write) != 0 {
		t.Errorf("the set's key: allowed_scopes %v write_scopes %v, want both empty", allowed, write)
	}
}

// TestKeysetLabelIsCheckedUnderTheLock: another key write of the tenant
// commits an active key of the set's label while the set waits for the
// tenant lock. Checked under the lock, the set (without replace_label) is
// refused and nothing of it exists; checked before it, the set would add a
// second active key of the label.
func TestKeysetLabelIsCheckedUnderTheLock(t *testing.T) {
	ctx := context.Background()
	pool := testdb.SetupTestDB(t)
	tid := freshTenant(t, ctx, pool, "ks-lbl")
	ksScope(t, pool, "ks-lbl:a", tid)
	err := ownerInterleave(ctx, t, pool, tid,
		func(tx pgx.Tx) {
			if _, err := tx.Exec(ctx, `WITH p AS (INSERT INTO context_principals (display_name) VALUES ('ks-lbl-label') RETURNING id)
				INSERT INTO context_api_keys (key_hash, label, home_scope, tenant_id, principal_id)
				SELECT 'ks-lbl-hash', 'ks-lbl-label', 'ks-lbl:a', $1::uuid, p.id FROM p`, tid); err != nil {
				t.Fatal(err)
			}
		},
		func() error {
			_, err := store.ProvisionKeyset(ctx, pool, tid, []string{"ks-lbl:b"}, []store.KeysetKey{ksKey("ks-lbl-label", "ks-lbl:a", false)}, store.AuditStamp{})
			return err
		})
	var lr *store.KeysetLabelRefusal
	if !errors.Is(err, store.ErrKeysetLabelTaken) || !errors.As(err, &lr) || fmt.Sprint(lr.Labels) != "[ks-lbl-label]" {
		t.Errorf("a key of the label committed while the set waited: err %v, want ErrKeysetLabelTaken naming the label", err)
	}
	if n := ksActive(t, pool, tid, "ks-lbl-label"); n != 1 {
		t.Errorf("%d active key(s) with the label, want the committed one alone", n)
	}
	var scopes int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM context_tenant_scopes WHERE scope = 'ks-lbl:b'`).Scan(&scopes); err != nil || scopes != 0 {
		t.Errorf("the refused set left its scope behind (%d, err %v)", scopes, err)
	}
}

// TestKeysetReplaceIDsAreCheckedUnderTheLock (issue #601, case 2): a request
// with replace_ids waits for the tenant lock while the caller's repeat, which
// named the same key, replaces it and commits its own. The waiting set must
// see the repeat's key: it is refused, the key stays active and nothing of the
// set exists. Read before the lock, the named key would be the label's only
// one, and the set would leave two.
func TestKeysetReplaceIDsAreCheckedUnderTheLock(t *testing.T) {
	ctx := context.Background()
	pool := testdb.SetupTestDB(t)
	tid := freshTenant(t, ctx, pool, "ks-ids")
	ksScope(t, pool, "ks-ids:a", tid)
	verified := seedKeyRole(t, pool, "ks-ids-label", tid, "member", true)
	key := ksKey("ks-ids-label", "ks-ids:a", false)
	key.ReplaceIDs = []string{verified}
	var saved string
	err := ownerInterleave(ctx, t, pool, tid,
		func(tx pgx.Tx) {
			if _, err := tx.Exec(ctx, `UPDATE context_api_keys SET active = false WHERE id = $1::uuid`, verified); err != nil {
				t.Fatal(err)
			}
			if err := tx.QueryRow(ctx, `WITH p AS (INSERT INTO context_principals (display_name) VALUES ('ks-ids-label') RETURNING id)
				INSERT INTO context_api_keys (key_hash, label, home_scope, tenant_id, principal_id)
				SELECT 'ks-ids-hash', 'ks-ids-label', 'ks-ids:a', $1::uuid, p.id FROM p RETURNING id::text`, tid).Scan(&saved); err != nil {
				t.Fatal(err)
			}
		},
		func() error {
			_, err := store.ProvisionKeyset(ctx, pool, tid, []string{"ks-ids:b"}, []store.KeysetKey{key}, store.AuditStamp{})
			return err
		})
	var lr *store.KeysetLabelRefusal
	if !errors.Is(err, store.ErrKeysetLabelTaken) || !errors.As(err, &lr) || fmt.Sprint(lr.Labels) != "[ks-ids-label]" {
		t.Errorf("the repeat's key committed while the set waited: err %v, want ErrKeysetLabelTaken naming the label", err)
	}
	if _, active := keyRoleActive(t, pool, saved); !active {
		t.Error("the waiting set deactivated the key the repeat made")
	}
	if n := ksActive(t, pool, tid, "ks-ids-label"); n != 1 {
		t.Errorf("%d active key(s) with the label, want the repeat's alone", n)
	}
	var scopes int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM context_tenant_scopes WHERE scope = 'ks-ids:b'`).Scan(&scopes); err != nil || scopes != 0 {
		t.Errorf("the refused set left its scope behind (%d, err %v)", scopes, err)
	}
}

// TestKeysetLabelStatementsReadTheirLabelsOnly (issue #598): under the tenant
// lock a set looks for active keys of its labels and deactivates those it
// replaces, by label or by id (issue #601). Each of these statements reads the
// index entries of its labels or ids — at most four pages each: three levels of
// the index and the heap page of a key found — and not the keys of the tenant,
// 20 000 here on far more pages. Both plans of a prepared statement, both
// random_page_cost settings.
func TestKeysetLabelStatementsReadTheirLabelsOnly(t *testing.T) {
	ctx := context.Background()
	pool := testdb.SetupTestDB(t)
	tid := freshTenant(t, ctx, pool, "ks-idx")
	if _, err := pool.Exec(ctx, `
		WITH p AS (INSERT INTO context_principals (display_name)
		           SELECT 'ks-idx-' || g FROM generate_series(1, 20000) g RETURNING id, display_name)
		INSERT INTO context_api_keys (key_hash, label, home_scope, tenant_id, principal_id)
		SELECT 'ks-idx-hash-' || p.display_name, p.display_name, 'ks-idx:main', $1::uuid, p.id FROM p`, tid); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `VACUUM ANALYZE context_api_keys`); err != nil {
		t.Fatal(err)
	}
	var heap int64
	if err := pool.QueryRow(ctx, `SELECT pg_relation_size('context_api_keys') / current_setting('block_size')::bigint`).Scan(&heap); err != nil {
		t.Fatal(err)
	}
	// Labels of the set apart from each other: a quarter of them taken.
	labels := make([]string, 64)
	for i := range labels {
		labels[i] = fmt.Sprintf("ks-idx-%d", (i+1)*300)
		if i%4 != 0 {
			labels[i] += "-free"
		}
	}
	// 64 keys by id, each beside its label: what replace_ids names.
	var idLabels, ids []string
	if err := pool.QueryRow(ctx, `SELECT array_agg(label::text ORDER BY label), array_agg(id::text ORDER BY label)
		  FROM (SELECT label, id FROM context_api_keys WHERE tenant_id = $1::uuid ORDER BY key_hash LIMIT 64) k`, tid).Scan(&idLabels, &ids); err != nil {
		t.Fatal(err)
	}
	noKeys := make([]string, 64)
	for i := range noKeys {
		noKeys[i] = fmt.Sprintf("0195b0a0-0000-7000-8000-%012d", i)
	}
	bound := int64(4 * len(labels))
	if heap < 2*bound {
		t.Fatalf("fixture: %d heap pages, want at least twice the bound %d", heap, bound)
	}
	for _, rpc := range testdb.RandomPageCosts {
		p := testdb.WithRandomPageCost(t, pool, rpc)
		for _, st := range []struct {
			what, sql string
			args      []any
		}{
			{"label check", store.KeysetLabelsTakenSQL, []any{tid, labels, []string{}}},
			{"role check of the replaced keys", store.KeysetProtectedSQL, []any{tid, labels}},
			// Only free labels: EXPLAIN ANALYZE runs the UPDATE.
			{"replacement by label", store.KeysetReplaceLabelsSQL, []any{tid, labels[1:4]}},
			{"check of the named ids", store.KeysetReplaceIDsSQL, []any{tid, idLabels, ids}},
			// Ids of no key, for the same reason.
			{"replacement by id", store.KeysetReplaceKeysSQL, []any{tid, noKeys}},
		} {
			for plan, c := range map[string]testdb.PlanCost{
				"custom": testdb.ExplainCustom(t, p, st.sql, st.args...), "generic": testdb.ExplainGeneric(t, p, st.sql, st.args...),
			} {
				t.Logf("random_page_cost %s, %s, %s plan: %s (heap %d pages)", rpc, st.what, plan, c, heap)
				if c.Buffers > bound {
					t.Errorf("random_page_cost %s: the %s reads %d buffers on its %s plan, want at most %d:\n%s", rpc, st.what, c.Buffers, plan, bound, c.Plan)
				}
			}
		}
	}
}

// TestKeysetConcurrentFirstRunsLeaveOneActiveKey: two callers provision the
// same label without replace_label at the same time, round after round (two
// machines running the same first set). Serialised by the tenant lock, one
// set goes through and the other is refused — never two active keys of one
// label.
func TestKeysetConcurrentFirstRunsLeaveOneActiveKey(t *testing.T) {
	ctx := context.Background()
	pool := testdb.SetupTestDB(t)
	tid := freshTenant(t, ctx, pool, "ks-first")
	ksScope(t, pool, "ks-first:a", tid)
	if _, err := pool.Exec(ctx, `UPDATE context_tenants SET max_keys = NULL WHERE id = $1::uuid`, tid); err != nil {
		t.Fatal(err)
	}
	for round := range 12 {
		label := fmt.Sprintf("ks-first-%02d", round)
		var wg sync.WaitGroup
		start := make(chan struct{})
		errs := make([]error, 2)
		for i := range errs {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				_, errs[i] = store.ProvisionKeyset(ctx, pool, tid, nil, []store.KeysetKey{ksKey(label, "ks-first:a", false)}, store.AuditStamp{})
			}()
		}
		close(start)
		wg.Wait()
		ok, refused := 0, 0
		for i, err := range errs {
			switch {
			case err == nil:
				ok++
			case errors.Is(err, store.ErrKeysetLabelTaken):
				refused++
			default:
				t.Fatalf("round %d caller %d: %v", round, i, err)
			}
		}
		if ok != 1 || refused != 1 {
			t.Fatalf("round %d: %d set(s) through, %d refused, want 1 and 1", round, ok, refused)
		}
		if n := ksActive(t, pool, tid, label); n != 1 {
			t.Fatalf("round %d: %d active key(s) with the label, want 1", round, n)
		}
	}
}

// TestKeysetConcurrentReplacementsLeaveOneActiveKey: two callers provision
// the same label with replace_label at the same time, round after round.
// Serialised by the tenant lock, every round ends with exactly one active key
// of that label — the promise access provision's retry rests on (E4 takes
// any active key of its label). Without the lock the second UPDATE would not
// see the first set's new key and both would stay active.
func TestKeysetConcurrentReplacementsLeaveOneActiveKey(t *testing.T) {
	ctx := context.Background()
	pool := testdb.SetupTestDB(t)
	tid := freshTenant(t, ctx, pool, "ks-race")
	ksScope(t, pool, "ks-race:a", tid)
	if _, err := pool.Exec(ctx, `UPDATE context_tenants SET max_keys = NULL WHERE id = $1::uuid`, tid); err != nil {
		t.Fatal(err)
	}
	const label = "ks-race-label"
	for round := range 12 {
		var wg sync.WaitGroup
		start := make(chan struct{})
		errs := make([]error, 2)
		for i := range errs {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				_, errs[i] = store.ProvisionKeyset(ctx, pool, tid, nil, []store.KeysetKey{ksKey(label, "ks-race:a", true)}, store.AuditStamp{})
			}()
		}
		close(start)
		wg.Wait()
		for i, err := range errs {
			if err != nil {
				t.Fatalf("round %d caller %d: %v", round, i, err)
			}
		}
		if n := ksActive(t, pool, tid, label); n != 1 {
			t.Fatalf("round %d: %d active key(s) with the label, want 1", round, n)
		}
	}
}

// TestKeysetSixtyFourCost logs what the largest set costs (64 new scopes, 64
// keys with replace_label) in a tenant that already holds many keys and
// scopes (the scope trigger of migration 176 reads the tenant's scopes per
// assigned row), and the same set again (64 replacements): the time the
// tenant lock is held, and the plan of the replacement. A measurement, not a
// pin.
func TestKeysetSixtyFourCost(t *testing.T) {
	ctx := context.Background()
	pool := testdb.SetupTestDB(t)
	tid := freshTenant(t, ctx, pool, "ks-cost")
	if _, err := pool.Exec(ctx, `UPDATE context_tenants SET max_scopes = NULL, max_keys = NULL WHERE id = $1::uuid`, tid); err != nil {
		t.Fatal(err)
	}
	ksScope(t, pool, "ks-cost:main", tid)
	const others = 20000
	if _, err := pool.Exec(ctx, `
		WITH p AS (INSERT INTO context_principals (display_name)
		           SELECT 'ks-cost-other-' || g FROM generate_series(1, $2::int) g RETURNING id, display_name)
		INSERT INTO context_api_keys (key_hash, label, home_scope, tenant_id, principal_id)
		SELECT 'ks-cost-hash-' || p.display_name, p.display_name, 'ks-cost:main', $1::uuid, p.id FROM p`, tid, others); err != nil {
		t.Fatalf("seed %d keys: %v", others, err)
	}
	const otherScopes = 2000
	if _, err := pool.Exec(ctx, `INSERT INTO context_tenant_scopes (scope, tenant_id)
		SELECT 'ks-cost:o' || g, $1::uuid FROM generate_series(1, $2::int) g`, tid, otherScopes); err != nil {
		t.Fatalf("seed %d scopes: %v", otherScopes, err)
	}
	if _, err := pool.Exec(ctx, `ANALYZE context_api_keys; ANALYZE context_tenant_scopes`); err != nil {
		t.Fatal(err)
	}
	rows, err := pool.Query(ctx, `EXPLAIN `+store.KeysetReplaceLabelsSQL, tid, []string{"hermes:discord:1000:g00"})
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			t.Fatal(err)
		}
		t.Logf("plan of the replacement: %s", line)
	}
	rows.Close()
	scopes := make([]string, 64)
	keys := make([]store.KeysetKey, 64)
	for i := range scopes {
		scopes[i] = fmt.Sprintf("ks-cost:g%02d", i)
		keys[i] = store.KeysetKey{Label: fmt.Sprintf("hermes:discord:%d:g%02d", 1000+i, i), HomeScope: scopes[i],
			AllowedScopes: []string{"ks-cost:main"}, ScopeNarrowing: "required", ReplaceLabel: true}
	}
	for _, run := range []string{"first (64 scopes created, nothing replaced)", "again (64 scopes kept, 64 keys replaced)"} {
		t0 := time.Now()
		set, err := store.ProvisionKeyset(ctx, pool, tid, scopes, keys, store.AuditStamp{})
		if err != nil {
			t.Fatalf("%s: %v", run, err)
		}
		t.Logf("keyset of 64 scopes and 64 keys, tenant with %d other keys and %d other scopes, %s: %v (%d keys)", others, otherScopes, run, time.Since(t0), len(set.Keys))
	}
	var active int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM context_api_keys WHERE tenant_id = $1::uuid AND active AND label LIKE 'hermes:%'`, tid).Scan(&active); err != nil || active != 64 {
		t.Errorf("%d active set keys after the second run (err %v), want 64", active, err)
	}

	// Without replace_label the set's labels are checked against the tenant's
	// active keys under the lock: 64 free labels (the check finds nothing),
	// then the same 64 again (the check finds all of them and refuses).
	fresh := make([]store.KeysetKey, 64)
	labels := make([]string, 64)
	for i := range fresh {
		labels[i] = fmt.Sprintf("hermes:discord:%d:g%02d", 2000+i, i)
		fresh[i] = store.KeysetKey{Label: labels[i], HomeScope: scopes[i], AllowedScopes: []string{"ks-cost:main"}, ScopeNarrowing: "required"}
	}
	t0 := time.Now()
	if _, err := store.ProvisionKeyset(ctx, pool, tid, scopes, fresh, store.AuditStamp{}); err != nil {
		t.Fatalf("64 free labels without replace_label: %v", err)
	}
	t.Logf("keyset of 64 scopes and 64 keys without replace_label (label check, no conflict): %v", time.Since(t0))
	t0 = time.Now()
	if _, err := store.ProvisionKeyset(ctx, pool, tid, scopes, fresh, store.AuditStamp{}); !errors.Is(err, store.ErrKeysetLabelTaken) {
		t.Fatalf("the same 64 labels again: err %v, want ErrKeysetLabelTaken", err)
	}
	t.Logf("the same set again, refused by the label check (64 labels taken): %v", time.Since(t0))
	rows, err = pool.Query(ctx, `EXPLAIN (ANALYZE, BUFFERS) `+store.KeysetLabelsTakenSQL, tid, labels, []string{})
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			t.Fatal(err)
		}
		t.Logf("plan of the label check: %s", line)
	}
	rows.Close()
}

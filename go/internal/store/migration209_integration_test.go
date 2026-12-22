//go:build integration

package store_test

// Migration 209: context_api_keys.client_ref (issue #601) and
// idx_api_keys_tenant_label (issue #598). The index is built with the file,
// whatever the size of the table; one built CONCURRENTLY before the upgrade is
// adopted, what an aborted build of it left is replaced, anything else that
// holds the name stays with a WARNING. The statements of the header — the
// build before the upgrade and the way back — are read from the file and run.
// What the column and the index are for: cmd/ctxd TestKeysetClientRef, and
// TestKeysetLabelStatementsReadTheirLabelsOnly here.
//
//	go test -tags=integration -p 1 -count=1 -v -run 'TestMigration209' ./internal/store/

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
	"github.com/GottZ/ctx/migrations"
)

const (
	m209File  = "209_api_key_client_ref_label_index.sql"
	m209Name  = "idx_api_keys_tenant_label"
	m209Def   = `CREATE INDEX idx_api_keys_tenant_label ON public.context_api_keys USING btree (tenant_id, label COLLATE "C") WHERE active`
	m209Read  = `SELECT count(*) FROM context_api_keys`
	m209Write = `UPDATE context_api_keys SET last_used_at = now()` // what an authentication writes
)

func m209Body(t *testing.T) string {
	t.Helper()
	raw, err := migrations.FS.ReadFile(m209File)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// m209Statements are the SQL statements the header shows indented under the
// paragraph that starts with title.
func m209Statements(t *testing.T, title string) []string {
	t.Helper()
	_, rest, ok := strings.Cut(m209Body(t), "\n-- "+title)
	if !ok {
		t.Fatalf("the header has no paragraph %q", title)
	}
	var sql strings.Builder
	for _, line := range strings.Split(rest, "\n") {
		if code, ok := strings.CutPrefix(line, "--     "); ok {
			sql.WriteString(code + "\n")
		} else if sql.Len() > 0 && line != "--" {
			break
		}
	}
	var out []string
	for _, s := range strings.Split(sql.String(), ";\n") {
		if s = strings.TrimSpace(s); s != "" {
			out = append(out, s)
		}
	}
	return out
}

// m209Seed makes, through the store on schema 208, an active key of label
// m209-a and a revoked one of m209-b, and returns the plaintext of the first.
func m209Seed(t *testing.T, pool *pgxpool.Pool) string {
	t.Helper()
	ctx := context.Background()
	_, plain, err := store.CreateApiKey(ctx, pool, "m209-a", "private", nil, "")
	if err != nil {
		t.Fatal(err)
	}
	b, _, err := store.CreateApiKey(ctx, pool, "m209-b", "private", nil, "")
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := store.DeleteApiKey(ctx, pool, b.ID, "", true, true, store.AuditStamp{}); err != nil || !ok {
		t.Fatalf("revoke: %v %v", ok, err)
	}
	return plain
}

// m209Provision asks for a set of one key labelled label in the default tenant.
func m209Provision(pool *pgxpool.Pool, label, ref string) (store.Keyset, error) {
	key := ksKey(label, "default:m209", false)
	key.ClientRef = ref
	return store.ProvisionKeyset(context.Background(), pool, store.DefaultTenantID, []string{"default:m209"}, []store.KeysetKey{key}, store.AuditStamp{})
}

func TestMigration209(t *testing.T) {
	ctx := context.Background()
	body := []byte(m209Body(t))
	refs := func(t *testing.T, pool *pgxpool.Pool) (keys, withRef int) {
		t.Helper()
		if err := pool.QueryRow(ctx, `SELECT count(*), count(client_ref) FROM context_api_keys`).Scan(&keys, &withRef); err != nil {
			t.Fatal(err)
		}
		return keys, withRef
	}

	t.Run("builds", func(t *testing.T) {
		pool, dsn := testdb.SetupTestDBUpToWithDSN(t, 208)
		plain := m209Seed(t, pool)
		run := m18xApply(t, dsn, pool, body, "context_api_keys", 0, m209Read, m209Write)
		t.Logf("migration 209: %s; locks %v; reader waited %v, writer waited %v", run.took, run.modes, run.readerWaited, run.writerWaited)
		if run.err != nil || len(run.warnings) != 0 {
			t.Fatalf("err %v, warnings %v", run.err, run.warnings)
		}
		if !m182Holds(run.modes, "AccessExclusiveLock") || !run.writerWaited {
			t.Errorf("the file holds %v (writer waited %v), want ACCESS EXCLUSIVE to the commit as the header says", run.modes, run.writerWaited)
		}
		built := m182Index(t, pool, m209Name)
		if built.def != m209Def || !built.valid {
			t.Errorf("the index deparses as\n  %s (valid %v)\nwant\n  %s", built.def, built.valid, m209Def)
		}
		if keys, withRef := refs(t, pool); keys != 2 || withRef != 0 {
			t.Errorf("%d keys, %d with a reference, want the 2 seeded without one", keys, withRef)
		}
		again := m18xApply(t, dsn, pool, body, "context_api_keys", 0, "", "")
		if after := m182Index(t, pool, m209Name); again.err != nil || len(again.warnings) != 0 || after.oid != built.oid {
			t.Errorf("second application: err %v, warnings %v, index oid %d -> %d", again.err, again.warnings, built.oid, after.oid)
		}

		// An authentication writes last_used_at, which no index names: with
		// room on the page, as here, each of its updates is HOT.
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		// The counters hold what this backend has not reported yet, so what
		// an earlier transaction of the connection wrote too.
		counters := func() (updates, hot int64) {
			if err := tx.QueryRow(ctx, `SELECT pg_stat_get_xact_tuples_updated(c), pg_stat_get_xact_tuples_hot_updated(c) FROM (SELECT 'context_api_keys'::regclass::oid AS c) x`).Scan(&updates, &hot); err != nil {
				t.Fatal(err)
			}
			return updates, hot
		}
		updates0, hot0 := counters()
		for range 5 {
			var valid bool
			if err := tx.QueryRow(ctx, `SELECT is_valid FROM ctx_auth($1)`, plain).Scan(&valid); err != nil || !valid {
				t.Fatalf("authentication: valid %v, err %v", valid, err)
			}
		}
		if updates, hot := counters(); updates-updates0 != 5 || hot-hot0 != 5 {
			t.Errorf("5 authentications: %d updates, %d of them HOT, want 5 and 5", updates-updates0, hot-hot0)
		}
	})

	t.Run("built_before_the_upgrade", func(t *testing.T) {
		pool, dsn := testdb.SetupTestDBUpToWithDSN(t, 208)
		m209Seed(t, pool)
		steps := m209Statements(t, "WITHOUT THAT WAIT")
		if len(steps) != 1 {
			t.Fatalf("the header shows %q, want one statement", steps)
		}
		m182Exec(t, pool, steps[0])
		kept := m182Index(t, pool, m209Name)
		run := m18xApply(t, dsn, pool, body, "context_api_keys", 0, "", "")
		if got := m182Index(t, pool, m209Name); run.err != nil || len(run.warnings) != 0 || got.oid != kept.oid || got.def != m209Def || !got.valid {
			t.Errorf("err %v, warnings %v, index %+v -> %+v, want it adopted", run.err, run.warnings, kept, got)
		}
	})

	t.Run("aborted_build", func(t *testing.T) {
		pool, dsn := testdb.SetupTestDBUpToWithDSN(t, 208)
		m209Seed(t, pool)
		m182Exec(t, pool, m209Def)
		m182Exec(t, pool, `UPDATE pg_index SET indisvalid = false WHERE indexrelid = 'idx_api_keys_tenant_label'::regclass`)
		left := m182Index(t, pool, m209Name)
		run := m18xApply(t, dsn, pool, body, "context_api_keys", 0, "", "")
		if got := m182Index(t, pool, m209Name); run.err != nil || len(run.warnings) != 0 || got.oid == left.oid || got.def != m209Def || !got.valid {
			t.Errorf("err %v, warnings %v, index %+v -> %+v, want it built anew", run.err, run.warnings, left, got)
		}
	})

	for name, c := range map[string]struct{ setup, clear string }{
		// The columns of the index without its collation: no statement of the
		// store could use it.
		"foreign_definition": {`CREATE INDEX idx_api_keys_tenant_label ON context_api_keys (tenant_id, label) WHERE active`,
			`ALTER INDEX idx_api_keys_tenant_label RENAME TO idx_api_keys_tenant_label_foreign`},
		"view": {`CREATE VIEW idx_api_keys_tenant_label AS SELECT 1 AS x`,
			`ALTER VIEW idx_api_keys_tenant_label RENAME TO idx_api_keys_tenant_label_foreign`},
	} {
		t.Run(name, func(t *testing.T) {
			pool, dsn := testdb.SetupTestDBUpToWithDSN(t, 208)
			m209Seed(t, pool)
			m182Exec(t, pool, c.setup)
			before, kind := m182Index(t, pool, m209Name), m18xRelkind(t, pool, m209Name)
			run := m18xApply(t, dsn, pool, body, "context_api_keys", 0, "", "")
			if run.err != nil || m18xWarns(run, m209Name+" exists") != 1 {
				t.Fatalf("err %v, warnings %v, want one naming the index", run.err, run.warnings)
			}
			if after := m182Index(t, pool, m209Name); after != before || m18xRelkind(t, pool, m209Name) != kind {
				t.Errorf("the file changed what holds the name: %+v -> %+v", before, after)
			}
			// The column stands and the check answers as with the index.
			if _, err := m209Provision(pool, "m209-a", ""); !errors.Is(err, store.ErrKeysetLabelTaken) {
				t.Errorf("a taken label without the index: %v, want ErrKeysetLabelTaken", err)
			}
			if set, err := m209Provision(pool, "m209-b", "ref"); err != nil || set.Keys[0].Key.ClientRef != "ref" {
				t.Errorf("a set beside the foreign name: %+v, %v", set, err)
			}
			// What the WARNING says to do.
			m182Exec(t, pool, c.clear)
			m182Exec(t, pool, m209Statements(t, "WITHOUT THAT WAIT")[0])
			again := m18xApply(t, dsn, pool, body, "context_api_keys", 0, "", "")
			if got := m182Index(t, pool, m209Name); again.err != nil || len(again.warnings) != 0 || got.def != m209Def || !got.valid {
				t.Errorf("after the runbook: err %v, warnings %v, index %+v", again.err, again.warnings, got)
			}
		})
	}

	// The way back of the header, statement by statement, on a database whose
	// keys carry a reference; then the runner again.
	t.Run("way_back", func(t *testing.T) {
		pool := testdb.SetupTestDBUpTo(t, 208)
		plain := m209Seed(t, pool)
		if err := store.RunMigrationsUpTo(ctx, pool, 209); err != nil {
			t.Fatal(err)
		}
		if _, err := m209Provision(pool, "m209-ref", "my-reference"); err != nil {
			t.Fatal(err)
		}
		steps := m209Statements(t, "WAY BACK")
		if len(steps) != 3 {
			t.Fatalf("the header shows %q, want three statements", steps)
		}
		for _, s := range steps {
			m182Exec(t, pool, s)
		}
		if ix := m182Index(t, pool, m209Name); ix.found {
			t.Errorf("the index is still there: %+v", ix)
		}
		var cols int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM information_schema.columns WHERE table_name = 'context_api_keys' AND column_name = 'client_ref'`).Scan(&cols); err != nil || cols != 0 {
			t.Errorf("client_ref still there (%d, err %v)", cols, err)
		}
		var valid bool
		if err := pool.QueryRow(ctx, `SELECT is_valid FROM ctx_auth($1)`, plain).Scan(&valid); err != nil || !valid {
			t.Errorf("a key after the way back: valid %v (err %v)", valid, err)
		}
		if err := store.RunMigrationsUpTo(ctx, pool, 209); err != nil {
			t.Fatalf("209 again: %v", err)
		}
		if ix := m182Index(t, pool, m209Name); ix.def != m209Def || !ix.valid {
			t.Errorf("209 again: %+v", ix)
		}
		if keys, withRef := refs(t, pool); keys != 3 || withRef != 0 {
			t.Errorf("209 again: %d keys, %d with a reference, want 3 and 0 (the references are gone)", keys, withRef)
		}
	})
}

// TestMigration209LockWindow measures the file on a key table of the given
// sizes (CTX_M209_KEYS, comma-separated; skipped without it), with the index
// missing and with it built before: its time, and how long an authentication
// that starts 20 ms in waits. Measurement only; the header and
// docs/operations.md "Migration 209" carry the numbers.
func TestMigration209LockWindow(t *testing.T) {
	sizes := os.Getenv("CTX_M209_KEYS")
	if sizes == "" {
		t.Skip("CTX_M209_KEYS unset: measurement only")
	}
	ctx := context.Background()
	for _, n := range strings.Split(sizes, ",") {
		t.Run("keys="+n, func(t *testing.T) {
			pool := testdb.SetupTestDBUpTo(t, 208)
			plain := m209Seed(t, pool)
			klmExec(t, pool, `ALTER TABLE context_api_keys DISABLE TRIGGER USER`)
			klmExec(t, pool, `WITH p AS (
				INSERT INTO context_principals (display_name) SELECT 'm209-' || g FROM generate_series(1, $1::text::int) g RETURNING id, display_name)
				INSERT INTO context_api_keys (label, key_hash, home_scope, allowed_scopes, tenant_id, principal_id)
				SELECT 'hermes:discord:1000000000' || p.display_name, encode(sha256(p.display_name::bytea), 'hex'), 'private', '{shared}', $2::uuid, p.id FROM p`,
				n, store.DefaultTenantID)
			klmExec(t, pool, `ALTER TABLE context_api_keys ENABLE TRIGGER USER`)
			klmExec(t, pool, `VACUUM ANALYZE context_api_keys`)
			for _, prebuilt := range []bool{false, true} {
				if prebuilt {
					for _, s := range m209Statements(t, "WAY BACK") {
						klmExec(t, pool, s)
					}
					t.Logf("keys=%s: CREATE INDEX CONCURRENTLY before the upgrade %s", n, klmExec(t, pool, m209Statements(t, "WITHOUT THAT WAIT")[0]))
				}
				done := make(chan time.Duration, 1)
				start := time.Now()
				go func() {
					time.Sleep(20 * time.Millisecond)
					s := time.Now()
					var v bool
					_ = pool.QueryRow(ctx, `SELECT is_valid FROM ctx_auth($1)`, plain).Scan(&v)
					done <- time.Since(s)
				}()
				if err := store.RunMigrationsUpTo(ctx, pool, 209); err != nil {
					t.Fatalf("migrate to 209: %v", err)
				}
				file := time.Since(start)
				t.Logf("keys=%s, index built before %v: migration 209 took %s; an authentication started 20 ms in answered after %s", n, prebuilt, file, <-done)
			}
		})
	}
}

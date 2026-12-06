//go:build integration

// Migration 198 (Achse 02 C-2): context_api_keys.scope_narrowing, its audit,
// and ctx_auth / ctx_auth_by_id carrying it. The forward runs on a fresh and a
// populated database are cmd/ctxd's TestC2Migration198; this file holds the
// way back its header documents and the size measurement of its lock window.
//
//	go test -tags=integration -p 1 -count=1 -run 'TestMigration198' ./internal/store/
package store_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io/fs"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
	"github.com/GottZ/ctx/migrations"
)

const m198Version = 198

// m198Between returns the text of src from the LAST occurrence of from up to
// and including the first occurrence of to after it.
func m198Between(t *testing.T, src, from, to string) string {
	t.Helper()
	i := strings.LastIndex(src, from)
	if i < 0 {
		t.Fatalf("migration text: %q not found", from)
	}
	j := strings.Index(src[i:], to)
	if j < 0 {
		t.Fatalf("migration text: %q not found after %q", to, from)
	}
	return src[i : i+j+len(to)]
}

// m198Read reads one migration file of the chain.
func m198Read(t *testing.T, name string) string {
	t.Helper()
	raw, err := fs.ReadFile(migrations.FS, name)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// m198SeedKey writes one key in the 197 shape (plain SQL: the store's insert
// is the 198 one) and returns its plaintext and id.
func m198SeedKey(ctx context.Context, t *testing.T, pool *pgxpool.Pool, label string) (string, string) {
	t.Helper()
	plain := strings.Repeat(hex.EncodeToString([]byte(label))[:8], 8)
	sum := sha256.Sum256([]byte(plain))
	var id string
	if err := pool.QueryRow(ctx, `WITH p AS (INSERT INTO context_principals (display_name) VALUES ($1) RETURNING id)
		INSERT INTO context_api_keys (label, key_hash, home_scope, allowed_scopes, active, tenant_id, tenant_role, principal_id)
		SELECT $1, $2, 'private', '{shared}', true, $3::uuid, 'member', p.id FROM p RETURNING id::text`,
		label, hex.EncodeToString(sum[:]), store.DefaultTenantID).Scan(&id); err != nil {
		t.Fatalf("seed key %s: %v", label, err)
	}
	return plain, id
}

// m198AuthColumns is the result signature of ctx_auth.
func m198AuthColumns(ctx context.Context, t *testing.T, pool *pgxpool.Pool) string {
	t.Helper()
	var res string
	// By name at run time: a regprocedure literal resolves to the OID once,
	// when the statement is prepared, and the way back drops that OID.
	if err := pool.QueryRow(ctx, `SELECT pg_get_function_result(p.oid) FROM pg_proc p WHERE p.proname = 'ctx_auth'`).Scan(&res); err != nil {
		t.Fatal(err)
	}
	return res
}

// TestMigration198WayBack runs the way back of 198's header, statement by
// statement, on a database where a key requires narrowing: afterwards the
// column, its audit key and the twelfth ctx_auth column are gone and the key
// authenticates as before 198; the next migration run applies 198 again and
// the key reads optional (the requirement is not restored — the header says
// so).
func TestMigration198WayBack(t *testing.T) {
	ctx := context.Background()
	pool := testdb.SetupTestDBUpTo(t, m198Version-1)
	plain, id := m198SeedKey(ctx, t, pool, "m198-way-back")
	if err := store.RunMigrationsUpTo(ctx, pool, m198Version); err != nil {
		t.Fatalf("migrate to 198: %v", err)
	}
	if !strings.HasSuffix(m198AuthColumns(ctx, t, pool), "principal_id uuid, scope_narrowing text)") {
		t.Fatalf("ctx_auth at 198 returns %s, want scope_narrowing text last", m198AuthColumns(ctx, t, pool))
	}
	// A binary before 198 selects the eleven 095 columns by name: that
	// statement still answers at 198.
	var oldValid bool
	if err := pool.QueryRow(ctx, `SELECT api_key_id, home_scope, allowed_scopes, read_scopes, is_valid, is_admin, tenant_id, tenant_role, write_scopes, confirm_writes, principal_id FROM ctx_auth($1)`,
		plain).Scan(nil, nil, nil, nil, &oldValid, nil, nil, nil, nil, nil, nil); err != nil || !oldValid {
		t.Errorf("the 197 binary's ctx_auth statement at 198: valid %v (err %v), want it to authenticate", oldValid, err)
	}
	if _, err := pool.Exec(ctx, `UPDATE context_api_keys SET scope_narrowing = 'required' WHERE id = $1::uuid`, id); err != nil {
		t.Fatal(err)
	}
	var auditKeys int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM context_settings_audit WHERE entity_type = 'api_key' AND entity_key = $1
		AND action = 'update' AND new_value->>'scope_narrowing' = 'required' AND old_value->>'scope_narrowing' = 'optional'`, id).Scan(&auditKeys); err != nil || auditKeys != 1 {
		t.Errorf("switching the requirement on wrote %d audit row(s) carrying it (err %v), want 1", auditKeys, err)
	}

	base := m198Read(t, "113_baseline.sql")
	m160 := m198Read(t, "160_audit_keys_quota.sql")
	steps := []string{
		`DROP FUNCTION ctx_auth(TEXT)`,
		`DROP FUNCTION ctx_auth_by_id(UUID)`,
		m198Between(t, base, "CREATE FUNCTION ctx_auth_by_id(p_api_key_id UUID)", "\n$$;"),
		m198Between(t, base, "CREATE FUNCTION ctx_auth(p_api_key TEXT)", "\n$$;"),
		m198Between(t, m160, "CREATE OR REPLACE FUNCTION audit_state_api_key", "$$ LANGUAGE sql IMMUTABLE;"),
		`DROP TRIGGER trg_api_keys_audit_upd ON context_api_keys`,
		m198Between(t, m160, "CREATE TRIGGER trg_api_keys_audit_upd", "EXECUTE FUNCTION audit_api_keys_write();"),
		`ALTER TABLE context_api_keys DROP COLUMN scope_narrowing`,
		`DELETE FROM _migrations WHERE version = 198`,
	}
	for i, sql := range steps {
		if _, err := pool.Exec(ctx, sql); err != nil {
			t.Fatalf("way back, step %d: %v\n%s", i+1, err, sql)
		}
	}
	if got := m198AuthColumns(ctx, t, pool); !strings.HasSuffix(got, "confirm_writes boolean, principal_id uuid)") {
		t.Errorf("ctx_auth after the way back returns %s, want the 095 columns", got)
	}
	var valid bool
	if err := pool.QueryRow(ctx, `SELECT is_valid FROM ctx_auth($1)`, plain).Scan(&valid); err != nil || !valid {
		t.Errorf("the key after the way back: valid %v (err %v), want it to authenticate", valid, err)
	}
	if _, err := pool.Exec(ctx, `UPDATE context_api_keys SET label = 'm198-way-back-2' WHERE id = $1::uuid`, id); err != nil {
		t.Errorf("an audited update after the way back: %v", err)
	}

	if err := store.RunMigrations(ctx, pool); err != nil {
		t.Fatalf("migrate again: %v", err)
	}
	var narrowing string
	if err := pool.QueryRow(ctx, `SELECT scope_narrowing FROM ctx_auth($1)`, plain).Scan(&narrowing); err != nil || narrowing != "optional" {
		t.Errorf("the key after 198 ran again: scope_narrowing %q (err %v), want optional", narrowing, err)
	}
}

// TestMigration198AuthReadsTheLockedRow (Präambel 9a, case b): an
// authentication that meets a key row an uncommitted api-key-update holds
// waits for it and answers the value that update committed — ctx_auth_by_id
// reads scope_narrowing in the RETURNING of its own last_used_at UPDATE, not
// from a snapshot taken before the lock. A version that read the column
// before the lock would answer optional here and let the key run unnarrowed
// once more after its switch committed.
func TestMigration198AuthReadsTheLockedRow(t *testing.T) {
	ctx := context.Background()
	pool := testdb.SetupTestDB(t)
	key, plain, err := store.CreateApiKey(ctx, pool, "m198-interleave", "private", nil, "")
	if err != nil {
		t.Fatal(err)
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `UPDATE context_api_keys SET scope_narrowing = 'required' WHERE id = $1::uuid`, key.ID); err != nil {
		t.Fatal(err)
	}
	type answer struct {
		narrowing string
		err       error
	}
	done := make(chan answer, 1)
	go func() {
		var a answer
		a.err = pool.QueryRow(ctx, `SELECT scope_narrowing FROM ctx_auth($1)`, plain).Scan(&a.narrowing)
		done <- a
	}()
	select {
	case a := <-done:
		t.Fatalf("the authentication did not wait for the key row: %+v", a)
	case <-time.After(300 * time.Millisecond):
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if a := <-done; a.err != nil || a.narrowing != "required" {
		t.Errorf("the authentication behind the committed switch: scope_narrowing %q (err %v), want required", a.narrowing, a.err)
	}
}

// TestMigration198LockWindow measures the file on a key table of the given
// sizes (CTX_M198_KEYS, comma-separated; skipped without it): the time 198
// holds context_api_keys, and how long an authentication on a second
// connection waits for it. Measurement only; docs/operations.md
// "Migration 198" carries the numbers.
func TestMigration198LockWindow(t *testing.T) {
	sizes := os.Getenv("CTX_M198_KEYS")
	if sizes == "" {
		t.Skip("CTX_M198_KEYS unset: measurement only")
	}
	ctx := context.Background()
	for _, n := range strings.Split(sizes, ",") {
		t.Run("keys="+n, func(t *testing.T) {
			pool := testdb.SetupTestDBUpTo(t, m198Version-1)
			plain, _ := m198SeedKey(ctx, t, pool, "m198-probe")
			if _, err := pool.Exec(ctx, `WITH p AS (
				INSERT INTO context_principals (display_name) SELECT 'm198-' || g FROM generate_series(1, $1::int) g RETURNING id, display_name)
				INSERT INTO context_api_keys (label, key_hash, home_scope, allowed_scopes, active, tenant_id, tenant_role, principal_id)
				SELECT p.display_name, encode(digest(p.display_name, 'sha256'), 'hex'), 'private', '{shared}', true, $2::uuid, 'member', p.id FROM p`,
				n, store.DefaultTenantID); err != nil {
				t.Fatalf("seed %s keys: %v", n, err)
			}
			if _, err := pool.Exec(ctx, `VACUUM ANALYZE context_api_keys`); err != nil {
				t.Fatal(err)
			}
			done := make(chan time.Duration, 1)
			start := time.Now()
			go func() {
				// The authentication starts once the migration holds its lock.
				time.Sleep(50 * time.Millisecond)
				s := time.Now()
				var v bool
				_ = pool.QueryRow(ctx, `SELECT is_valid FROM ctx_auth($1)`, plain).Scan(&v)
				done <- time.Since(s)
			}()
			if err := store.RunMigrationsUpTo(ctx, pool, m198Version); err != nil {
				t.Fatalf("migrate to 198: %v", err)
			}
			file := time.Since(start)
			wait := <-done
			t.Logf("keys=%s: migration 198 took %s; an authentication started 50 ms in answered after %s", n, file, wait)
		})
	}
}

//go:build integration && s1red_c2

// Achse 02, cluster C-2 (design2/02-ctx-checkpoint.md §3.5 C-2, §7.3): a key
// can require narrowing (context_api_keys.scope_narrowing, migration 198). A
// required key answers every unnarrowed request with 403
// scope_narrowing_required — reads, writes, /api/session/*, /mcp — except
// GET /api/whoami, which reports the column. Set through api-key-create and
// api-key-update (tenant-admin, like write_scopes); every existing key stays
// optional. Written in S1 before the column exists; the second build tag keeps
// the file out of every gate until C-2 lands. To enable, shorten the
// constraint line to `//go:build integration`. The narrowed positive case
// needs C-1 as well (integration order C-1, C-2).
//
// The HTTP tests drive the PRODUCTION router; the migration test follows the
// migration tests of internal/store (chain up to 197, seed, 198, assert). Its
// seed is plain SQL in the 197 shape: after C-2 the production key insert
// names the new column and cannot write a 197 database.
//
//	go test -tags=integration,s1red_c2 -p 1 -count=1 -run '^TestC2' ./cmd/ctxd/
package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/blocktype"
	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/dispatch"
	"github.com/GottZ/ctx/internal/events"
	"github.com/GottZ/ctx/internal/handler"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
	"github.com/GottZ/ctx/migrations"
)

// c2AdminKey is the bootstrap server-admin key (default tenant, owner).
const c2AdminKey = "c2a0c2a0c2a0c2a0c2a0c2a0c2a0c2a0c2a0c2a0c2a0c2a0c2a0c2a0c2a0c2a0"

type c2Resp struct {
	status int
	body   map[string]any
	header http.Header
	raw    string
}

type c2World struct {
	pool   *pgxpool.Pool
	router http.Handler
}

func c2Setup(t *testing.T) *c2World {
	t.Helper()
	pool := testdb.SetupTestDB(t)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	applyEnv(t, map[string]string{})
	cc, issues := loadFromEnv()
	if config.HasErrors(issues) {
		t.Fatalf("env fixture invalid: %v", issues)
	}
	cfgStore := config.NewStore(cc)
	backendPool := backends.NewPool(pool, nil)
	scheduler := events.NewScheduler(pool, cfgStore, backendPool, events.StartupConfig{})
	projectHub := events.NewProjectHub(ctx, pool, cfgStore)
	d := dispatch.New(nil, dispatch.DefaultSettings())
	t.Cleanup(d.Close)
	scheduler.SetDispatcher(d)
	if created, _, err := store.BootstrapAdminKey(ctx, pool, c2AdminKey, "c2-admin"); err != nil || !created {
		t.Fatalf("bootstrap admin key: created=%v err=%v", created, err)
	}
	return &c2World{pool: pool, router: NewRouter(ctx, pool, cfgStore, scheduler, backendPool, blocktype.NewRegistry(), projectHub, d)}
}

func (w *c2World) do(t *testing.T, method, path, key string, extra http.Header, body any) c2Resp {
	t.Helper()
	var rd io.Reader = http.NoBody
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		rd = bytes.NewReader(b)
	}
	req := httptest.NewRequest(method, path, rd)
	req.Header.Set("X-Context-Key", key)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, vs := range extra {
		for _, v := range vs {
			req.Header.Add(k, v)
		}
	}
	rec := httptest.NewRecorder()
	w.router.ServeHTTP(rec, req)
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return c2Resp{status: rec.Code, body: out, header: rec.Header(), raw: rec.Body.String()}
}

func (w *c2World) manage(t *testing.T, key string, body map[string]any) c2Resp {
	t.Helper()
	return w.do(t, http.MethodPost, "/api/manage", key, nil, body)
}

func (r c2Resp) must(t *testing.T, what string) c2Resp {
	t.Helper()
	if r.status != http.StatusOK || r.body["success"] == false {
		t.Fatalf("fixture %s: HTTP %d %s", what, r.status, r.raw)
	}
	return r
}

func (r c2Resp) code() string {
	c, _ := r.body["code"].(string)
	return c
}

// mint creates a key through api-key-create as the admin and returns its
// plaintext and id; the answer's status is the caller's to judge.
func (w *c2World) mint(t *testing.T, data map[string]any) (c2Resp, string, string) {
	t.Helper()
	r := w.manage(t, c2AdminKey, map[string]any{"action": "api-key-create", "data": data})
	k, _ := r.body["api_key"].(string)
	id, _ := r.body["id"].(string)
	return r, k, id
}

// scopeNarrowing is the scope_narrowing whoami reports for key ("" when the
// field is missing).
func (w *c2World) scopeNarrowing(t *testing.T, key string) string {
	t.Helper()
	r := w.do(t, http.MethodGet, "/api/whoami", key, nil, nil)
	if r.status != http.StatusOK {
		t.Errorf("whoami: HTTP %d %s, want 200 (whoami stays open to a required key)", r.status, r.raw)
		return ""
	}
	v, _ := r.body["scope_narrowing"].(string)
	return v
}

// c2Unnarrowed are the unnarrowed requests a required key is refused: reads,
// a write, a manage read, the session surface and /mcp.
func c2Unnarrowed(blockID string) []struct {
	method, path string
	body         any
	write        string
} {
	return []struct {
		method, path string
		body         any
		write        string
	}{
		{http.MethodPost, "/api/query", map[string]any{"query": "c2probe", "synthesize": false}, ""},
		{http.MethodPost, "/api/search", map[string]any{"query": "c2probe"}, ""},
		{http.MethodPost, "/api/store", map[string]any{"category": "learnings", "title": "c2 refused write", "content": "x"}, "c2 refused write"},
		{http.MethodPost, "/api/manage", map[string]any{"action": "get", "id": blockID}, ""},
		{http.MethodPost, "/api/recent", map[string]any{}, ""},
		{http.MethodGet, "/api/session/keys", nil, ""},
		{http.MethodPost, "/api/session/select-key", map[string]any{"api_key_id": "00000000-0000-0000-0000-000000000000"}, ""},
		{http.MethodPost, "/mcp", map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/list"}, ""},
	}
}

// wantRequired checks every unnarrowed request of key is refused with
// scope_narrowing_required, and that the refused write wrote nothing (the
// mutant "required on reads only").
func (w *c2World) wantRequired(t *testing.T, who, key, blockID string) {
	t.Helper()
	mcp := http.Header{}
	mcp.Set("Accept", "application/json, text/event-stream")
	for _, c := range c2Unnarrowed(blockID) {
		var h http.Header
		if c.path == "/mcp" {
			h = mcp
		}
		r := w.do(t, c.method, c.path, key, h, c.body)
		if r.status != http.StatusForbidden || r.code() != "scope_narrowing_required" {
			t.Errorf("%s: unnarrowed %s %s: HTTP %d code %q, want 403 scope_narrowing_required (%s)", who, c.method, c.path, r.status, r.code(), strings.TrimSpace(r.raw))
		}
		if c.write != "" {
			var n int
			if err := w.pool.QueryRow(context.Background(), `SELECT count(*) FROM context_blocks WHERE title = $1`, c.write).Scan(&n); err != nil || n != 0 {
				t.Errorf("%s: the refused unnarrowed write wrote %d block(s) (err %v)", who, n, err)
			}
		}
	}
}

// TestC2RequiredKeyRefusesEveryUnnarrowedRequest: a key minted with
// scope_narrowing "required" is refused every unnarrowed request but whoami,
// which reports "required"; narrowed, it reads (C-1 echo).
func TestC2RequiredKeyRefusesEveryUnnarrowedRequest(t *testing.T) {
	w := c2Setup(t)
	r := w.do(t, http.MethodPost, "/api/store", c2AdminKey, nil, map[string]any{"category": "learnings", "title": "c2 shared block", "content": "c2probe", "scope": "shared"}).must(t, "store")
	blk, _ := r.body["block"].(map[string]any)
	blockID, _ := blk["id"].(string)

	r, key, _ := w.mint(t, map[string]any{"label": "c2-required", "home_scope": "work", "allowed_scopes": []string{"shared"}, "scope_narrowing": "required"})
	r.must(t, "api-key-create with scope_narrowing required")
	if got, _ := r.body["scope_narrowing"].(string); got != "required" {
		t.Errorf("api-key-create echoes scope_narrowing %q, want required", got)
	}
	if got := w.scopeNarrowing(t, key); got != "required" {
		t.Errorf("whoami of the required key: scope_narrowing %q, want required", got)
	}
	w.wantRequired(t, "required key", key, blockID)

	h := http.Header{}
	h.Set(handler.HeaderReadScopes, "shared")
	n := w.do(t, http.MethodPost, "/api/search", key, h, map[string]any{"query": "c2probe"})
	if n.status != http.StatusOK || n.header.Get(handler.HeaderNarrowed) != "shared;" {
		t.Errorf("narrowed search of the required key: HTTP %d echo %q, want 200 with echo \"shared;\" (%s)", n.status, n.header.Get(handler.HeaderNarrowed), n.raw)
	}
}

// TestC2KeyUpdateSwitchesTheRequirement: api-key-update turns the requirement
// on and off for an existing key.
func TestC2KeyUpdateSwitchesTheRequirement(t *testing.T) {
	w := c2Setup(t)
	_, key, id := w.mint(t, map[string]any{"label": "c2-switch", "home_scope": "work"})
	if key == "" || id == "" {
		t.Fatal("fixture: api-key-create returned no key")
	}
	w.do(t, http.MethodPost, "/api/search", key, nil, map[string]any{"query": "c2probe"}).must(t, "optional key searches unnarrowed")

	r := w.manage(t, c2AdminKey, map[string]any{"action": "api-key-update", "data": map[string]any{"id": id, "scope_narrowing": "required"}})
	if r.status != http.StatusOK || r.body["success"] != true {
		t.Fatalf("api-key-update scope_narrowing required: HTTP %d %s", r.status, r.raw)
	}
	if k, _ := r.body["key"].(map[string]any); k["scope_narrowing"] != "required" {
		t.Errorf("api-key-update answers key %v, want scope_narrowing required", r.body["key"])
	}
	if got := w.scopeNarrowing(t, key); got != "required" {
		t.Errorf("whoami after the switch: scope_narrowing %q, want required", got)
	}
	s := w.do(t, http.MethodPost, "/api/search", key, nil, map[string]any{"query": "c2probe"})
	if s.status != http.StatusForbidden || s.code() != "scope_narrowing_required" {
		t.Errorf("unnarrowed search after the switch: HTTP %d code %q, want 403 scope_narrowing_required", s.status, s.code())
	}

	w.manage(t, c2AdminKey, map[string]any{"action": "api-key-update", "data": map[string]any{"id": id, "scope_narrowing": "optional"}}).must(t, "switch back")
	w.do(t, http.MethodPost, "/api/search", key, nil, map[string]any{"query": "c2probe"}).must(t, "optional again")
}

// TestC2ScopeNarrowingValueIsChecked: a value other than optional and required
// is a 400 on create and update, and nothing is created or changed.
func TestC2ScopeNarrowingValueIsChecked(t *testing.T) {
	w := c2Setup(t)
	r, _, _ := w.mint(t, map[string]any{"label": "c2-bogus", "home_scope": "work", "scope_narrowing": "sometimes"})
	if r.status != http.StatusBadRequest {
		t.Errorf("api-key-create scope_narrowing sometimes: HTTP %d %s, want 400", r.status, r.raw)
	}
	var n int
	if err := w.pool.QueryRow(context.Background(), `SELECT count(*) FROM context_api_keys WHERE label = 'c2-bogus'`).Scan(&n); err != nil || n != 0 {
		t.Errorf("api-key-create with a bad value created %d key(s) (err %v)", n, err)
	}

	_, key, id := w.mint(t, map[string]any{"label": "c2-keep", "home_scope": "work"})
	r = w.manage(t, c2AdminKey, map[string]any{"action": "api-key-update", "data": map[string]any{"id": id, "scope_narrowing": "sometimes"}})
	if r.status != http.StatusBadRequest {
		t.Errorf("api-key-update scope_narrowing sometimes: HTTP %d %s, want 400", r.status, r.raw)
	}
	if got := w.scopeNarrowing(t, key); got != "optional" {
		t.Errorf("whoami after the refused update: scope_narrowing %q, want optional", got)
	}
}

// TestC2KeysWithoutTheFieldStayOptional: a key minted without the field, and
// the bootstrap key, are optional and keep working unnarrowed.
func TestC2KeysWithoutTheFieldStayOptional(t *testing.T) {
	w := c2Setup(t)
	_, key, _ := w.mint(t, map[string]any{"label": "c2-plain", "home_scope": "work"})
	for who, k := range map[string]string{"plain key": key, "bootstrap admin": c2AdminKey} {
		if got := w.scopeNarrowing(t, k); got != "optional" {
			t.Errorf("%s: whoami scope_narrowing %q, want optional", who, got)
		}
		w.do(t, http.MethodPost, "/api/search", k, nil, map[string]any{"query": "c2probe"}).must(t, who+" searches unnarrowed")
	}
}

// c2Migration198 is the file name of migration 198, whatever C-2 calls it.
func c2Migration198(t *testing.T) string {
	t.Helper()
	files, err := fs.Glob(migrations.FS, "198_*.sql")
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 1 {
		t.Fatalf("migration 198: %d file(s) %v in go/migrations, want exactly one", len(files), files)
	}
	return files[0]
}

// c2Column describes context_api_keys.scope_narrowing: type, nullability and
// default ("" when the column does not exist).
func c2Column(t *testing.T, pool *pgxpool.Pool) string {
	t.Helper()
	var typ, nullable, def string
	err := pool.QueryRow(context.Background(), `SELECT data_type, is_nullable, coalesce(column_default, '')
		  FROM information_schema.columns
		 WHERE table_schema = current_schema() AND table_name = 'context_api_keys' AND column_name = 'scope_narrowing'`).Scan(&typ, &nullable, &def)
	if err != nil {
		return ""
	}
	return typ + " nullable=" + nullable + " default=" + def
}

// c2WantCheck pins the CHECK: a value outside the two is refused (23514).
func c2WantCheck(t *testing.T, pool *pgxpool.Pool, label string) {
	t.Helper()
	_, err := pool.Exec(context.Background(), `UPDATE context_api_keys SET scope_narrowing = 'sometimes' WHERE label = $1`, label)
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "23514" {
		t.Errorf("scope_narrowing = 'sometimes' on %s: err %v, want a CHECK violation (23514)", label, err)
	}
}

// TestC2Migration198 (design2/02 §3.5 C-2): context_api_keys.scope_narrowing
// TEXT NOT NULL DEFAULT 'optional' CHECK (optional|required), forward on a
// fresh and on a populated database; existing keys read optional, also
// through ctx_auth and ctx_auth_by_id, whose last column it is.
func TestC2Migration198(t *testing.T) {
	ctx := context.Background()
	const want = "text nullable=NO default='optional'::text"
	file := c2Migration198(t)

	t.Run("fresh", func(t *testing.T) {
		pool := testdb.SetupTestDB(t)
		if got := c2Column(t, pool); got != want {
			t.Fatalf("%s on a fresh database: column %q, want %q", file, got, want)
		}
		if _, _, err := store.CreateApiKey(ctx, pool, "c2-fresh", "work", nil, store.DefaultTenantID); err != nil {
			t.Fatal(err)
		}
		c2WantCheck(t, pool, "c2-fresh")
	})

	t.Run("populated", func(t *testing.T) {
		pool := testdb.SetupTestDBUpTo(t, 197)
		const plain = "c2b0c2b0c2b0c2b0c2b0c2b0c2b0c2b0c2b0c2b0c2b0c2b0c2b0c2b0c2b0c2b0"
		sum := sha256.Sum256([]byte(plain))
		var keyID string
		if err := pool.QueryRow(ctx, `WITH p AS (INSERT INTO context_principals (display_name) VALUES ('c2-old') RETURNING id)
			INSERT INTO context_api_keys (label, key_hash, home_scope, allowed_scopes, active, tenant_id, tenant_role, principal_id)
			SELECT 'c2-old', $1, 'private', '{shared}', true, $2::uuid, 'member', p.id FROM p
			RETURNING id::text`, hex.EncodeToString(sum[:]), store.DefaultTenantID).Scan(&keyID); err != nil {
			t.Fatalf("seed a 197 key: %v", err)
		}
		if err := store.RunMigrationsUpTo(ctx, pool, 198); err != nil {
			t.Fatalf("run migrations up to 198: %v", err)
		}
		if got := c2Column(t, pool); got != want {
			t.Fatalf("%s on a populated database: column %q, want %q", file, got, want)
		}
		var v string
		if err := pool.QueryRow(ctx, `SELECT scope_narrowing FROM context_api_keys WHERE id = $1::uuid`, keyID).Scan(&v); err != nil || v != "optional" {
			t.Errorf("the existing key reads %q (err %v), want optional", v, err)
		}
		if err := pool.QueryRow(ctx, `SELECT scope_narrowing FROM ctx_auth($1)`, plain).Scan(&v); err != nil || v != "optional" {
			t.Errorf("ctx_auth: scope_narrowing %q (err %v), want optional", v, err)
		}
		if err := pool.QueryRow(ctx, `SELECT scope_narrowing FROM ctx_auth_by_id($1::uuid)`, keyID).Scan(&v); err != nil || v != "optional" {
			t.Errorf("ctx_auth_by_id: scope_narrowing %q (err %v), want optional", v, err)
		}
		c2WantCheck(t, pool, "c2-old")
		if err := store.RunMigrations(ctx, pool); err != nil {
			t.Fatalf("run migrations again: %v", err)
		}
	})
}

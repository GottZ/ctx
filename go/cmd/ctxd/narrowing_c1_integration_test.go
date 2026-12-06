//go:build integration

// Achse 02, cluster C-1 (design2/02-ctx-checkpoint.md §3.5 C-1, §7.3): a
// request narrows its key's rights to the scopes it names — X-Context-Read-
// Scopes (1 to 8, in order) and X-Context-Write-Scope (one, inside the read
// set, writable for the key) — on a closed list of routes and /api/manage
// actions, echoed in X-Context-Narrowed. Written in S1 against the inert stubs
// of internal/handler/narrowing.go; the second build tag keeps the file out of
// every gate until C-1 lands. To enable, shorten the constraint line to
// `//go:build integration`.
//
// The tests drive the PRODUCTION router (NewRouter): the route rule sits in the
// Auth middleware and means something only against the mounts production
// serves. Every fixture goes through a write path — tenant-create,
// scope-create, api-key-create, /api/store, delete, tenant-grant-create,
// block-grant-create, PUT /api/settings — except confirm_writes, which has none
// and is set in SQL. TestC1Pin* are green on the stubs on purpose: they pin
// what a narrowing must leave alone (the mutant "HomeScope rewritten") and
// carry no red reason of their own.
//
//	go test -tags=integration,s1red_c1 -p 1 -count=1 -run '^TestC1' ./cmd/ctxd/
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/blocktype"
	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/dispatch"
	"github.com/GottZ/ctx/internal/events"
	"github.com/GottZ/ctx/internal/handler"
	"github.com/GottZ/ctx/internal/settings"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// c1AdminKey is the bootstrap server-admin key (default tenant, owner).
const c1AdminKey = "c1a0c1a0c1a0c1a0c1a0c1a0c1a0c1a0c1a0c1a0c1a0c1a0c1a0c1a0c1a0c1a0"

// c1Probe is the word every fixture block carries, so one search finds them all.
const c1Probe = "narrowprobe"

// c1Resp is one answer of the router.
type c1Resp struct {
	status int
	body   map[string]any
	header http.Header
	raw    string
}

// c1World is the fixture: the router, the keys and the blocks.
//
// Default tenant: scopes private, work, shared (baseline) plus default:k and
// default:m. Key w: home work, allowed shared and default:k (writable: work,
// shared; default:k read-only). Key x: home default:m, allowed and write
// default:k. Key kw: home default:k. Tenant c1two: owner key, home c1two:main,
// granted to the default tenant (a grant scope in every default key's read
// set). Block "private" is granted to the default tenant as a single block.
type c1World struct {
	pool   *pgxpool.Pool
	router http.Handler
	keys   map[string]string
	blocks map[string]string
	two    string // c1two:main, the grant scope
}

// c1EmbedHost serves the embed and translate halves of an Ollama backend: one
// fixed vector per input.
func c1EmbedHost(t *testing.T) string {
	t.Helper()
	vec := make([]float64, 1024)
	for i := range vec {
		vec[i] = float64((i % 2) * 2)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/embed":
			var req struct {
				Input any `json:"input"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			n := 1
			if in, ok := req.Input.([]any); ok {
				n = len(in)
			}
			out := make([][]float64, n)
			for i := range out {
				out[i] = vec
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"embeddings": out})
		case "/api/chat":
			_, _ = io.Copy(io.Discard, r.Body)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"message":    map[string]any{"role": "assistant", "content": c1Probe},
				"eval_count": 1, "prompt_eval_count": 1,
			})
		default:
			_, _ = io.Copy(io.Discard, r.Body)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

// c1Router builds the production router on a fresh database, with an embed
// backend (plus extra, when given), and the bootstrap admin key.
func c1Router(t *testing.T, extra ...backends.Backend) (*pgxpool.Pool, http.Handler) {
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
	// The tenant overlay, as the boot wires it (main.go): the settings a
	// tenant-admin writes reach that tenant's requests.
	cfgStore.SetOverlay(settings.TenantOverlay(pool))
	backendPool := backends.NewPool(pool, nil)
	host := c1EmbedHost(t)
	backendPool.SeedSnapshotForTest(append([]backends.Backend{
		{ID: "c1-embed", Name: "c1-embed", Scope: "_global", Host: host, Protocol: backends.ProtocolOllama,
			Model: "test-embed", Trust: backends.TrustFull, Enabled: true, Priority: 1, Roles: []string{backends.RoleEmbed}},
		{ID: "c1-chat", Name: "c1-chat", Scope: "_global", Host: host, Protocol: backends.ProtocolOllama,
			Model: "test-chat", Trust: backends.TrustFull, Enabled: true, Priority: 1, Roles: []string{backends.RoleTranslate}},
	}, extra...))
	scheduler := events.NewScheduler(pool, cfgStore, backendPool, events.StartupConfig{})
	projectHub := events.NewProjectHub(ctx, pool, cfgStore)
	d := dispatch.New(nil, dispatch.DefaultSettings())
	t.Cleanup(d.Close)
	scheduler.SetDispatcher(d)
	if created, _, err := store.BootstrapAdminKey(ctx, pool, c1AdminKey, "c1-admin"); err != nil || !created {
		t.Fatalf("bootstrap admin key: created=%v err=%v", created, err)
	}
	return pool, NewRouter(ctx, pool, cfgStore, scheduler, backendPool, blocktype.NewRegistry(), projectHub, d)
}

// c1Narrow is the header set of a narrowing: read scopes, optionally the
// write scope.
func c1Narrow(read string, write ...string) http.Header {
	h := http.Header{}
	h.Set(handler.HeaderReadScopes, read)
	if len(write) > 0 {
		h.Set(handler.HeaderWriteScope, write[0])
	}
	return h
}

// do sends one request with the raw key and the extra headers.
func (w *c1World) do(t *testing.T, method, path, key string, extra http.Header, body any) c1Resp {
	t.Helper()
	var rd io.Reader = http.NoBody
	if body != nil {
		b, ok := body.([]byte)
		if !ok {
			var err error
			if b, err = json.Marshal(body); err != nil {
				t.Fatal(err)
			}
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
	return c1Resp{status: rec.Code, body: out, header: rec.Header(), raw: rec.Body.String()}
}

// manage posts one /api/manage body.
func (w *c1World) manage(t *testing.T, key string, extra http.Header, body map[string]any) c1Resp {
	t.Helper()
	return w.do(t, http.MethodPost, "/api/manage", key, extra, body)
}

// must fails the test unless the answer is a 200.
func (r c1Resp) must(t *testing.T, what string) c1Resp {
	t.Helper()
	if r.status != http.StatusOK {
		t.Fatalf("fixture %s: HTTP %d %s", what, r.status, r.raw)
	}
	return r
}

// storeBlock writes one block through /api/store and returns its id.
func (w *c1World) storeBlock(t *testing.T, key, scope, title string) string {
	t.Helper()
	body := map[string]any{"category": "learnings", "title": title, "content": title + " " + c1Probe + " content"}
	if scope != "" {
		body["scope"] = scope
	}
	r := w.do(t, http.MethodPost, "/api/store", key, nil, body).must(t, "store "+title)
	blk, _ := r.body["block"].(map[string]any)
	id, _ := blk["id"].(string)
	if id == "" {
		t.Fatalf("fixture store %s: no block id in %s", title, r.raw)
	}
	return id
}

// mintKey creates one key through api-key-create as the admin.
func (w *c1World) mintKey(t *testing.T, data map[string]any) string {
	t.Helper()
	r := w.manage(t, c1AdminKey, nil, map[string]any{"action": "api-key-create", "data": data}).must(t, "api-key-create")
	k, _ := r.body["api_key"].(string)
	if k == "" {
		t.Fatalf("fixture api-key-create: no key in %s", r.raw)
	}
	return k
}

func c1Setup(t *testing.T, extra ...backends.Backend) *c1World {
	t.Helper()
	pool, router := c1Router(t, extra...)
	w := &c1World{pool: pool, router: router, keys: map[string]string{}, blocks: map[string]string{}}
	for _, n := range []string{"k", "m"} {
		w.manage(t, c1AdminKey, nil, map[string]any{"action": "scope-create", "data": map[string]any{"name": n}}).must(t, "scope-create "+n)
	}
	w.keys["w"] = w.mintKey(t, map[string]any{"label": "c1-w", "home_scope": "work", "allowed_scopes": []string{"shared", "default:k"}})
	w.keys["x"] = w.mintKey(t, map[string]any{"label": "c1-x", "home_scope": "default:m",
		"allowed_scopes": []string{"default:k"}, "write_scopes": []string{"default:k"}})
	w.keys["kw"] = w.mintKey(t, map[string]any{"label": "c1-kw", "home_scope": "default:k"})

	w.blocks["private"] = w.storeBlock(t, c1AdminKey, "", "c1 private alpha")
	w.blocks["shared"] = w.storeBlock(t, c1AdminKey, "shared", "c1 shared foxtrot")
	w.blocks["work"] = w.storeBlock(t, w.keys["w"], "", "c1 work bravo")
	w.blocks["k"] = w.storeBlock(t, w.keys["kw"], "", "c1 k charlie")
	w.blocks["m"] = w.storeBlock(t, w.keys["x"], "", "c1 m golf")

	r := w.manage(t, c1AdminKey, nil, map[string]any{"action": "tenant-create",
		"data": map[string]any{"slug": "c1two", "display_name": "C1 two"}}).must(t, "tenant-create")
	w.keys["two"], _ = r.body["owner_key"].(string)
	w.two, _ = r.body["scope"].(string)
	if w.keys["two"] == "" || w.two == "" {
		t.Fatalf("fixture tenant-create: %s", r.raw)
	}
	w.blocks["two"] = w.storeBlock(t, w.keys["two"], "", "c1 two delta")
	w.blocks["twoArchived"] = w.storeBlock(t, w.keys["two"], "", "c1 two archived echo")
	w.manage(t, w.keys["two"], nil, map[string]any{"action": "delete", "id": w.blocks["twoArchived"]}).must(t, "delete")
	w.manage(t, c1AdminKey, nil, map[string]any{"action": "tenant-grant-create",
		"data": map[string]any{"grantee_tenant": store.DefaultTenantID, "granted_scope": w.two}}).must(t, "tenant-grant-create")
	w.manage(t, c1AdminKey, nil, map[string]any{"action": "block-grant-create",
		"data": map[string]any{"block_id": w.blocks["private"], "grantee_tenant": store.DefaultTenantID}}).must(t, "block-grant-create")
	return w
}

// c1IDs reads the "id" of every element of the list under key.
func c1IDs(body map[string]any, key string) []string {
	list, _ := body[key].([]any)
	var ids []string
	for _, e := range list {
		m, _ := e.(map[string]any)
		if id, _ := m["id"].(string); id != "" {
			ids = append(ids, id)
		}
	}
	return ids
}

// names maps block ids back to their fixture names, for readable failures.
func (w *c1World) names(ids []string) []string {
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		name := id
		for n, b := range w.blocks {
			if b == id {
				name = n
			}
		}
		out = append(out, name)
	}
	slices.Sort(out)
	return out
}

// code is the machine code of an answer.
func (r c1Resp) code() string {
	c, _ := r.body["code"].(string)
	return c
}

// wantRefused fails unless the answer is status with code.
func c1WantRefused(t *testing.T, what string, r c1Resp, status int, code string) {
	t.Helper()
	if r.status != status || r.code() != code {
		t.Errorf("%s: HTTP %d code %q, want %d %q (%s)", what, r.status, r.code(), status, code, strings.TrimSpace(r.raw))
	}
}

// wantEcho fails unless the answer carries the narrowing echo want.
func c1WantEcho(t *testing.T, what string, r c1Resp, want string) {
	t.Helper()
	if got := r.header.Get(handler.HeaderNarrowed); got != want || len(r.header.Values(handler.HeaderNarrowed)) != 1 {
		t.Errorf("%s: %s = %q (%d value(s)), want exactly %q", what, handler.HeaderNarrowed, got, len(r.header.Values(handler.HeaderNarrowed)), want)
	}
}

// TestC1NarrowedSearchReadsOnlyTheNamedScopes: a narrowed /api/search finds
// blocks of the named scopes and nothing else; the unnarrowed request of the
// same key finds the rest (fixture control).
func TestC1NarrowedSearchReadsOnlyTheNamedScopes(t *testing.T) {
	w := c1Setup(t)
	body := map[string]any{"query": c1Probe, "limit": 50}
	all := w.do(t, http.MethodPost, "/api/search", w.keys["w"], nil, body).must(t, "unnarrowed search")
	// private: through the block grant; two: through the tenant grant.
	if got := w.names(c1IDs(all.body, "results")); !slices.Equal(got, []string{"k", "private", "shared", "two", "work"}) {
		t.Fatalf("fixture: the unnarrowed search of key w finds %v, want [k private shared two work] (%s)", got, all.raw)
	}
	for _, c := range []struct {
		read string
		want []string
	}{
		{"work", []string{"work"}},
		{"default:k", []string{"k"}},
		{w.two, []string{"two"}},
		{"shared,work", []string{"shared", "work"}},
	} {
		r := w.do(t, http.MethodPost, "/api/search", w.keys["w"], c1Narrow(c.read), body)
		if r.status != http.StatusOK {
			t.Errorf("search narrowed to %s: HTTP %d %s", c.read, r.status, r.raw)
			continue
		}
		if got := w.names(c1IDs(r.body, "results")); !slices.Equal(got, c.want) {
			t.Errorf("search narrowed to %s finds %v, want %v", c.read, got, c.want)
		}
		c1WantEcho(t, "search narrowed to "+c.read, r, c.read+";")
	}
}

// TestC1NarrowedQueryReadsOnlyTheNamedScopes: the same for /api/query
// (synthesize off) — the red test the design names first.
func TestC1NarrowedQueryReadsOnlyTheNamedScopes(t *testing.T) {
	w := c1Setup(t)
	body := map[string]any{"query": c1Probe, "synthesize": false, "limit": 20}
	all := w.do(t, http.MethodPost, "/api/query", w.keys["w"], nil, body).must(t, "unnarrowed query")
	if got := w.names(c1IDs(all.body, "sources")); len(got) < 2 || !slices.Contains(got, "work") {
		t.Fatalf("fixture: the unnarrowed query of key w finds %v, want work and at least one other scope's block (%s)", got, all.raw)
	}
	for _, c := range []struct {
		read string
		want []string
	}{
		{"work", []string{"work"}},
		{"default:k", []string{"k"}},
	} {
		r := w.do(t, http.MethodPost, "/api/query", w.keys["w"], c1Narrow(c.read), body)
		if r.status != http.StatusOK {
			t.Errorf("query narrowed to %s: HTTP %d %s", c.read, r.status, r.raw)
			continue
		}
		if got := w.names(c1IDs(r.body, "sources")); !slices.Equal(got, c.want) {
			t.Errorf("query narrowed to %s finds %v, want %v", c.read, got, c.want)
		}
		c1WantEcho(t, "query narrowed to "+c.read, r, c.read+";")
	}
}

// TestC1ScopeOutsideTheKeyIsDenied: a read scope the key cannot read is a
// 403 scope_denied, on every route — never a silently smaller read set.
func TestC1ScopeOutsideTheKeyIsDenied(t *testing.T) {
	w := c1Setup(t)
	h := c1Narrow("work,private")
	c1WantRefused(t, "search", w.do(t, http.MethodPost, "/api/search", w.keys["w"], h, map[string]any{"query": c1Probe}), http.StatusForbidden, "scope_denied")
	c1WantRefused(t, "query", w.do(t, http.MethodPost, "/api/query", w.keys["w"], h, map[string]any{"query": c1Probe, "synthesize": false}), http.StatusForbidden, "scope_denied")
	c1WantRefused(t, "whoami", w.do(t, http.MethodGet, "/api/whoami", w.keys["w"], h, nil), http.StatusForbidden, "scope_denied")
}

// c1Count counts the blocks with this title, archived included.
func (w *c1World) c1Count(t *testing.T, title string) int {
	t.Helper()
	var n int
	if err := w.pool.QueryRow(context.Background(), `SELECT count(*) FROM context_blocks WHERE title = $1`, title).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// TestC1NarrowedWriteNeedsItsWriteScope: a narrowed write without
// X-Context-Write-Scope writes nothing (403 scope_denied, the answer still
// carries the echo — the narrowing itself was valid). A write scope the key
// can only read, or one outside the read set, makes the narrowing itself
// invalid: 403 scope_denied on every route, whoami included. Nothing lands in
// any scope.
func TestC1NarrowedWriteNeedsItsWriteScope(t *testing.T) {
	w := c1Setup(t)
	for _, c := range []struct {
		name     string
		h        http.Header
		scope    string
		badWrite bool // the write scope itself is refused (in the Auth middleware)
	}{
		{"read header only", c1Narrow("work"), "", false},
		{"read header only, scope named in the body", c1Narrow("work"), "work", false},
		{"read-only scope as write scope", c1Narrow("work,default:k", "default:k"), "", true},
		{"write scope outside the read set", c1Narrow("work", "shared"), "", true},
	} {
		title := "c1 refused write " + c.name
		body := map[string]any{"category": "learnings", "title": title, "content": "x " + c1Probe}
		if c.scope != "" {
			body["scope"] = c.scope
		}
		r := w.do(t, http.MethodPost, "/api/store", w.keys["w"], c.h, body)
		c1WantRefused(t, c.name, r, http.StatusForbidden, "scope_denied")
		if n := w.c1Count(t, title); n != 0 {
			t.Errorf("%s: %d block(s) written, want none", c.name, n)
		}
		if c.badWrite {
			c1WantRefused(t, c.name+" (whoami)", w.do(t, http.MethodGet, "/api/whoami", w.keys["w"], c.h, nil), http.StatusForbidden, "scope_denied")
		} else {
			c1WantEcho(t, c.name, r, "work;")
		}
	}
}

// TestC1NarrowingHeaderFormIsChecked: X-Context-Write-Scope alone, an empty
// header, a header that occurs twice, an empty list element and more than
// eight read scopes are 400 scope_narrowing_invalid — before any handler runs.
func TestC1NarrowingHeaderFormIsChecked(t *testing.T) {
	w := c1Setup(t)
	writeOnly := http.Header{}
	writeOnly.Set(handler.HeaderWriteScope, "work")
	empty := http.Header{}
	empty.Set(handler.HeaderReadScopes, "")
	twiceRead := http.Header{}
	twiceRead.Add(handler.HeaderReadScopes, "work")
	twiceRead.Add(handler.HeaderReadScopes, "shared")
	twiceWrite := c1Narrow("work")
	twiceWrite.Add(handler.HeaderWriteScope, "work")
	twiceWrite.Add(handler.HeaderWriteScope, "work")
	emptyElement := c1Narrow("work,,shared")
	for _, c := range []struct {
		name string
		h    http.Header
	}{
		{"write scope alone", writeOnly},
		{"empty read header", empty},
		{"read header twice", twiceRead},
		{"write header twice", twiceWrite},
		{"empty list element", emptyElement},
	} {
		c1WantRefused(t, c.name+" (whoami)", w.do(t, http.MethodGet, "/api/whoami", w.keys["w"], c.h, nil), http.StatusBadRequest, "scope_narrowing_invalid")
		title := "c1 invalid header " + c.name
		c1WantRefused(t, c.name+" (store)", w.do(t, http.MethodPost, "/api/store", w.keys["w"], c.h,
			map[string]any{"category": "learnings", "title": title, "content": "x"}), http.StatusBadRequest, "scope_narrowing_invalid")
		if n := w.c1Count(t, title); n != 0 {
			t.Errorf("%s: %d block(s) written, want none", c.name, n)
		}
	}
}

// TestC1ReadScopesAreCappedAtEight: eight distinct readable scopes narrow a
// request; a ninth is 400 scope_narrowing_invalid, also when the key reads all
// nine.
func TestC1ReadScopesAreCappedAtEight(t *testing.T) {
	w := c1Setup(t)
	for _, n := range []string{"n1", "n2", "n3"} {
		w.manage(t, c1AdminKey, nil, map[string]any{"action": "scope-create", "data": map[string]any{"name": n}}).must(t, "scope-create "+n)
	}
	key := w.mintKey(t, map[string]any{"label": "c1-nine", "home_scope": "work",
		"allowed_scopes": []string{"private", "shared", "default:k", "default:m", "default:n1", "default:n2", "default:n3"}})
	eight := "work,private,shared,default:k,default:m,default:n1,default:n2,default:n3"
	r := w.do(t, http.MethodGet, "/api/whoami", key, nil, nil).must(t, "whoami of the nine-scope key")
	if rs := c1Strings(r.body["read_scopes"]); len(rs) != 9 || !slices.Contains(rs, w.two) {
		t.Fatalf("fixture: the key reads %v, want nine scopes with the grant scope %s", rs, w.two)
	}
	r = w.do(t, http.MethodGet, "/api/whoami", key, c1Narrow(eight), nil)
	if r.status != http.StatusOK {
		t.Errorf("eight read scopes: HTTP %d %s, want 200", r.status, r.raw)
	}
	c1WantEcho(t, "eight read scopes", r, eight+";")
	c1WantRefused(t, "nine read scopes", w.do(t, http.MethodGet, "/api/whoami", key, c1Narrow(eight+","+w.two), nil), http.StatusBadRequest, "scope_narrowing_invalid")
}

// TestC1NarrowedWriteLandsInItsWriteScope: a narrowed write without a scope in
// the body lands in X-Context-Write-Scope — here a write_scope of the key,
// not its home — and passes the write recheck of issue #555
// (store.WithRequestKey carries the key's own scopes, and default:k is one of
// its write_scopes). The answer carries the echo.
func TestC1NarrowedWriteLandsInItsWriteScope(t *testing.T) {
	w := c1Setup(t)
	r := w.do(t, http.MethodPost, "/api/store", w.keys["x"], c1Narrow("default:k", "default:k"),
		map[string]any{"category": "learnings", "title": "c1 narrowed write hotel", "content": "x " + c1Probe})
	if r.status != http.StatusOK {
		t.Fatalf("narrowed write: HTTP %d %s", r.status, r.raw)
	}
	blk, _ := r.body["block"].(map[string]any)
	if got, _ := blk["scope"].(string); got != "default:k" {
		t.Errorf("narrowed write answered scope %q, want default:k (the write scope, not the home default:m)", got)
	}
	var scope string
	if err := w.pool.QueryRow(context.Background(), `SELECT scope FROM context_blocks WHERE title = 'c1 narrowed write hotel' AND NOT is_archived`).Scan(&scope); err != nil {
		t.Fatalf("narrowed write: row: %v", err)
	}
	if scope != "default:k" {
		t.Errorf("narrowed write stored in %q, want default:k", scope)
	}
	c1WantEcho(t, "narrowed write", r, "default:k;default:k")

	// The home scope narrowed explicitly, named in the body as well.
	r = w.do(t, http.MethodPost, "/api/store", w.keys["x"], c1Narrow("default:m", "default:m"),
		map[string]any{"category": "learnings", "title": "c1 narrowed home write india", "content": "x", "scope": "default:m"})
	if r.status != http.StatusOK {
		t.Fatalf("narrowed home write: HTTP %d %s", r.status, r.raw)
	}
	c1WantEcho(t, "narrowed home write", r, "default:m;default:m")
}

// TestC1BlockGrantIsInvisibleWhenNarrowed: a block the key reads only through
// a block grant is found unnarrowed (fixture control) and not found under any
// narrowing — a narrowed request reads its named scopes and nothing else.
func TestC1BlockGrantIsInvisibleWhenNarrowed(t *testing.T) {
	w := c1Setup(t)
	get := map[string]any{"action": "get", "id": w.blocks["private"]}
	if r := w.manage(t, w.keys["w"], nil, get).must(t, "unnarrowed get of the granted block"); r.body["success"] != true {
		t.Fatalf("fixture: key w does not read the granted block unnarrowed: %s", r.raw)
	}
	r := w.manage(t, w.keys["w"], c1Narrow("work,shared,default:k"), get)
	if r.status != http.StatusOK || r.body["success"] != false {
		t.Errorf("narrowed get of the granted block: HTTP %d %s, want 200 with success false (not found)", r.status, r.raw)
	}
	c1WantEcho(t, "narrowed get of the granted block", r, "work,shared,default:k;")
	s := w.do(t, http.MethodPost, "/api/search", w.keys["w"], c1Narrow("work,shared,default:k"), map[string]any{"query": "alpha"})
	if slices.Contains(c1IDs(s.body, "results"), w.blocks["private"]) || s.status != http.StatusOK {
		t.Errorf("narrowed search: HTTP %d, finds the granted block: %s", s.status, s.raw)
	}
}

// TestC1RoutesOutsideTheListAreRefused: a narrowed request on any route but
// the five of the list is 403 scope_narrowing_route — decided in the Auth
// middleware, by method and path, before the route's handler runs.
func TestC1RoutesOutsideTheListAreRefused(t *testing.T) {
	w := c1Setup(t)
	h := c1Narrow("work")
	mcp := c1Narrow("work")
	mcp.Set("Accept", "application/json, text/event-stream")
	for _, c := range []struct {
		method, path string
		body         any
	}{
		{http.MethodPost, "/mcp", map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/list"}},
		{http.MethodPost, "/api/store/batch", map[string]any{"items": []any{map[string]any{"category": "learnings", "title": "c1 batch kilo", "content": "x"}}}},
		{http.MethodPost, "/api/blob/store", map[string]any{"file": "aGk=", "filename": "f.txt", "category": "files", "title": "c1 blob lima", "mime_type": "text/plain"}},
		{http.MethodPost, "/api/recent", map[string]any{}},
		{http.MethodGet, "/api/session/keys", nil},
	} {
		hc := h
		if c.path == "/mcp" {
			hc = mcp
		}
		c1WantRefused(t, c.method+" "+c.path, w.do(t, c.method, c.path, w.keys["w"], hc, c.body), http.StatusForbidden, "scope_narrowing_route")
	}
	if n := w.c1Count(t, "c1 batch kilo"); n != 0 {
		t.Errorf("narrowed batch wrote %d block(s)", n)
	}
}

// TestC1ManageActionsOutsideTheListAreRefused: on /api/manage a narrowed
// request runs get and type-list only; update and purge are 403
// scope_narrowing_route and change nothing. BP-25: Go's decoder matches JSON
// keys case-insensitively and the LAST one wins, so {"action":"get",
// "ACTION":"purge"} decodes to purge — the check must judge that one decoded
// action (a check reading the lowercase key would see get). The other key
// order is left open: refusing it as well is safe.
func TestC1ManageActionsOutsideTheListAreRefused(t *testing.T) {
	w := c1Setup(t)

	// The premise, on the decoder the dispatcher uses.
	var probe struct {
		Action string `json:"action"`
	}
	if err := json.NewDecoder(strings.NewReader(`{"action":"get","ACTION":"purge"}`)).Decode(&probe); err != nil || probe.Action != "purge" {
		t.Fatalf("premise: the decoder reads %q (err %v), want purge — rewrite the BP-25 cases", probe.Action, err)
	}

	hw := c1Narrow("work")
	r := w.manage(t, w.keys["w"], hw, map[string]any{"action": "update", "id": w.blocks["work"], "data": map[string]any{"content": "c1 overwritten"}})
	c1WantRefused(t, "narrowed update", r, http.StatusForbidden, "scope_narrowing_route")
	c1WantEcho(t, "narrowed update", r, "work;")
	var content string
	if err := w.pool.QueryRow(context.Background(), `SELECT content FROM context_blocks WHERE id = $1`, w.blocks["work"]).Scan(&content); err != nil || content == "c1 overwritten" {
		t.Errorf("narrowed update changed the block: %q (err %v)", content, err)
	}

	ha := c1Narrow("private")
	r = w.manage(t, c1AdminKey, ha, map[string]any{"action": "purge"})
	c1WantRefused(t, "narrowed purge (owner key)", r, http.StatusForbidden, "scope_narrowing_route")
	c1WantEcho(t, "narrowed purge", r, "private;")
	c1WantRefused(t, "narrowed delete", w.manage(t, w.keys["w"], hw, map[string]any{"action": "delete", "id": w.blocks["work"]}), http.StatusForbidden, "scope_narrowing_route")

	raw := []byte(`{"action":"get","id":"` + w.blocks["private"] + `","ACTION":"purge"}`)
	c1WantRefused(t, "BP-25 get then ACTION purge", w.do(t, http.MethodPost, "/api/manage", c1AdminKey, ha, raw), http.StatusForbidden, "scope_narrowing_route")
	r = w.manage(t, w.keys["w"], hw, map[string]any{"action": "type-list"})
	if r.status != http.StatusOK {
		t.Errorf("narrowed type-list: HTTP %d %s", r.status, r.raw)
	}
	c1WantEcho(t, "narrowed type-list", r, "work;")
}

// TestC1EchoOnEveryNarrowedAnswer: every answer to a narrowed request carries
// X-Context-Narrowed: <read scopes as sent>;<write scope> — the client's proof
// that no proxy dropped the narrowing (E5 of the plugin).
func TestC1EchoOnEveryNarrowedAnswer(t *testing.T) {
	w := c1Setup(t)
	h := c1Narrow("work,shared")
	for _, c := range []struct {
		method, path string
		body         any
	}{
		{http.MethodGet, "/api/whoami", nil},
		{http.MethodPost, "/api/search", map[string]any{"query": c1Probe}},
		{http.MethodPost, "/api/query", map[string]any{"query": c1Probe, "synthesize": false}},
		{http.MethodPost, "/api/manage", map[string]any{"action": "get", "id": w.blocks["work"]}},
		{http.MethodPost, "/api/manage", map[string]any{"action": "type-list"}},
	} {
		r := w.do(t, c.method, c.path, w.keys["w"], h, c.body)
		if r.status != http.StatusOK {
			t.Errorf("%s %s narrowed: HTTP %d %s", c.method, c.path, r.status, r.raw)
		}
		c1WantEcho(t, c.method+" "+c.path, r, "work,shared;")
	}
	r := w.do(t, http.MethodPost, "/api/store", w.keys["w"], c1Narrow("work,shared", "work"),
		map[string]any{"category": "learnings", "title": "c1 echo write juliet", "content": "x"})
	if r.status != http.StatusOK {
		t.Errorf("narrowed store: HTTP %d %s", r.status, r.raw)
	}
	c1WantEcho(t, "POST /api/store", r, "work,shared;work")
	if r := w.do(t, http.MethodGet, "/api/whoami", w.keys["w"], nil, nil); len(r.header.Values(handler.HeaderNarrowed)) != 0 {
		t.Errorf("an unnarrowed answer carries %s: %v", handler.HeaderNarrowed, r.header.Values(handler.HeaderNarrowed))
	}
}

// c1Strings reads a JSON string list.
func c1Strings(v any) []string {
	list, _ := v.([]any)
	out := make([]string, 0, len(list))
	for _, e := range list {
		s, _ := e.(string)
		out = append(out, s)
	}
	return out
}

// TestC1WhoamiReportsTheWriteSideAndTheNarrowing: whoami grows write_scopes
// (the effective write set), confirm_writes, narrowed ({read, write} or
// null) and rate_limit_write (the write limit per 60 s that applies to the
// key: query.rate_limit_write after the tenant overlay).
func TestC1WhoamiReportsTheWriteSideAndTheNarrowing(t *testing.T) {
	w := c1Setup(t)
	whoami := func(key string, h http.Header) map[string]any {
		t.Helper()
		r := w.do(t, http.MethodGet, "/api/whoami", key, h, nil)
		if r.status != http.StatusOK {
			t.Fatalf("whoami: HTTP %d %s", r.status, r.raw)
		}
		return r.body
	}
	has := func(what string, body map[string]any, field string) bool {
		t.Helper()
		if _, ok := body[field]; !ok {
			t.Errorf("%s: whoami has no %q", what, field)
			return false
		}
		return true
	}

	// Unnarrowed: the key's effective write set, home first.
	b := whoami(w.keys["x"], nil)
	if has("x unnarrowed", b, "write_scopes") && !slices.Equal(c1Strings(b["write_scopes"]), []string{"default:m", "default:k"}) {
		t.Errorf("x unnarrowed: write_scopes %v, want [default:m default:k]", b["write_scopes"])
	}
	if has("x unnarrowed", b, "confirm_writes") && b["confirm_writes"] != false {
		t.Errorf("x unnarrowed: confirm_writes %v, want false", b["confirm_writes"])
	}
	if has("x unnarrowed", b, "narrowed") && b["narrowed"] != nil {
		t.Errorf("x unnarrowed: narrowed %v, want null", b["narrowed"])
	}
	if has("x unnarrowed", b, "rate_limit_write") && b["rate_limit_write"] != float64(100) {
		t.Errorf("x unnarrowed: rate_limit_write %v, want 100 (the default of query.rate_limit_write)", b["rate_limit_write"])
	}

	// Narrowed with a write scope: the write set is that scope alone.
	b = whoami(w.keys["x"], c1Narrow("default:k", "default:k"))
	if has("x narrowed", b, "write_scopes") && !slices.Equal(c1Strings(b["write_scopes"]), []string{"default:k"}) {
		t.Errorf("x narrowed: write_scopes %v, want [default:k]", b["write_scopes"])
	}
	if n, _ := b["narrowed"].(map[string]any); n == nil || !slices.Equal(c1Strings(n["read"]), []string{"default:k"}) || n["write"] != "default:k" {
		t.Errorf("x narrowed: narrowed %v, want {read:[default:k], write:default:k}", b["narrowed"])
	}

	// Narrowed without a write scope: nothing writable, read in header order.
	b = whoami(w.keys["w"], c1Narrow("shared,work"))
	if has("w narrowed", b, "write_scopes") && len(c1Strings(b["write_scopes"])) != 0 {
		t.Errorf("w narrowed read-only: write_scopes %v, want []", b["write_scopes"])
	}
	if n, _ := b["narrowed"].(map[string]any); n == nil || !slices.Equal(c1Strings(n["read"]), []string{"shared", "work"}) || n["write"] != "" {
		t.Errorf("w narrowed read-only: narrowed %v, want {read:[shared work], write:\"\"}", b["narrowed"])
	}

	// confirm_writes has no write path (it is set out of band).
	if _, err := w.pool.Exec(context.Background(), `UPDATE context_api_keys SET confirm_writes = true WHERE label = 'c1-kw'`); err != nil {
		t.Fatal(err)
	}
	if b = whoami(w.keys["kw"], nil); b["confirm_writes"] != true {
		t.Errorf("kw with confirm_writes: confirm_writes %v, want true", b["confirm_writes"])
	}

	// The tenant overlay of query.rate_limit_write.
	w.do(t, http.MethodPut, "/api/settings/query.rate_limit_write", w.keys["two"], nil, map[string]any{"value": 40}).must(t, "tenant overlay of query.rate_limit_write")
	if r := w.do(t, http.MethodGet, "/api/settings/query.rate_limit_write", w.keys["two"], nil, nil).must(t, "read back the overlay"); !strings.Contains(r.raw, `"value":40`) {
		t.Fatalf("fixture: tenant c1two reads back %s, want the overlay 40", r.raw)
	}
	if b = whoami(w.keys["two"], nil); b["rate_limit_write"] != float64(40) {
		t.Errorf("tenant c1two with the overlay 40: rate_limit_write %v, want 40", b["rate_limit_write"])
	}
	if b = whoami(w.keys["w"], nil); b["rate_limit_write"] != float64(100) {
		t.Errorf("default tenant beside c1two's overlay: rate_limit_write %v, want 100", b["rate_limit_write"])
	}
}

// TestC1NarrowedRequestIsNeverAnAdmin: under a narrowing the request is a
// member without the server-admin tier, whatever the key is — a narrowed
// request is never an administration request.
func TestC1NarrowedRequestIsNeverAnAdmin(t *testing.T) {
	w := c1Setup(t)
	r := w.do(t, http.MethodGet, "/api/whoami", c1AdminKey, nil, nil).must(t, "unnarrowed admin whoami")
	if r.body["admin"] != true || r.body["role"] != "owner" {
		t.Fatalf("fixture: the admin key reads admin %v role %v, want true owner", r.body["admin"], r.body["role"])
	}
	r = w.do(t, http.MethodGet, "/api/whoami", c1AdminKey, c1Narrow("private"), nil)
	if r.status != http.StatusOK || r.body["admin"] != false || r.body["role"] != "member" {
		t.Errorf("narrowed admin whoami: HTTP %d admin %v role %v, want 200 false member", r.status, r.body["admin"], r.body["role"])
	}
}

// TestC1ArchivedBlockOutsideTheNarrowingStaysHidden: the archive read of a
// narrowed request covers the named scopes that are the key's own, not every
// own scope — an archived block of an own scope the request does not name is
// not found.
func TestC1ArchivedBlockOutsideTheNarrowingStaysHidden(t *testing.T) {
	w := c1Setup(t)
	id := w.storeBlock(t, w.keys["w"], "shared", "c1 shared archived mike")
	w.manage(t, w.keys["w"], nil, map[string]any{"action": "delete", "id": id}).must(t, "delete")
	get := map[string]any{"action": "get", "id": id, "include_archived": true}
	if r := w.manage(t, w.keys["w"], nil, get).must(t, "unnarrowed archive read"); r.body["success"] != true {
		t.Fatalf("fixture: key w does not read its own archived block unnarrowed: %s", r.raw)
	}
	r := w.manage(t, w.keys["w"], c1Narrow("work"), get)
	if r.status != http.StatusOK || r.body["success"] != false {
		t.Errorf("archive read narrowed to work of a block in shared: HTTP %d %s, want not found", r.status, r.raw)
	}
	c1WantEcho(t, "narrowed archive read", r, "work;")
}

// TestC1PinHomeScopeStaysTheKeys (green on the stubs): a narrowing with a
// grant scope first leaves the home scope the key's own — backend chain,
// quota, the archive read and the settings overlay hang on it.
func TestC1PinHomeScopeStaysTheKeys(t *testing.T) {
	w := c1Setup(t)
	r := w.do(t, http.MethodGet, "/api/whoami", w.keys["w"], c1Narrow(w.two+",work"), nil).must(t, "narrowed whoami")
	if r.body["home_scope"] != "work" {
		t.Errorf("narrowed whoami with the grant scope first: home_scope %v, want work", r.body["home_scope"])
	}
}

// TestC1PinArchivedBlockOfAGrantScopeStaysHidden (green on the stubs): the
// archive read is limited to the key's own scopes; a narrowing that names a
// grant scope, first, does not make that scope the key's own.
func TestC1PinArchivedBlockOfAGrantScopeStaysHidden(t *testing.T) {
	w := c1Setup(t)
	get := map[string]any{"action": "get", "id": w.blocks["twoArchived"], "include_archived": true}
	for _, h := range []http.Header{nil, c1Narrow(w.two), c1Narrow(w.two + ",work")} {
		r := w.manage(t, w.keys["w"], h, get)
		if r.status != http.StatusOK || r.body["success"] != false {
			t.Errorf("get of an archived block of the grant scope (narrowing %v): HTTP %d %s, want not found", h, r.status, r.raw)
		}
	}
	if r := w.manage(t, w.keys["two"], nil, get).must(t, "owner get"); r.body["success"] != true {
		t.Fatalf("fixture: the owner does not read its own archived block: %s", r.raw)
	}
}

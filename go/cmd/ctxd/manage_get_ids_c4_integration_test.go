//go:build integration

// Achse 02, cluster C-4 (design2/02-ctx-checkpoint.md §3.5 C-4, §7.3):
// POST /api/manage {"action":"get","ids":[…]} with 1 to 16 ids answers the
// blocks in request order, each id through the resolution of today's get
// (store.ResolveBlockID over the read scopes and the block grants); an id
// that resolves to no visible block is an entry with a code, never a failure
// of the whole request. "id" alone stays as it is. Written in S1, where "ids"
// is ignored; the second build tag keeps the file out of every gate until C-4
// lands. To enable, shorten the constraint line to `//go:build integration`.
// The narrowed cases need C-1 as well (integration order C-1, C-2, C-4).
//
// Wire form fixed by these tests (S1 contract; the reading of the plugin fake
// tests/fakes/ctx_server.py where the design is silent):
//
//	{"success":true,"blocks":[
//	   {…the block a single get answers under "block"…},
//	   {"id":"<as asked>","code":"not_found","error":"…"}, …]}
//
// one entry per asked id, in request order; an entry with "code" is a miss.
// An id the caller may not see answers exactly like an id that does not exist
// (no existence oracle).
//
//	go test -tags=integration,s1red_c4 -p 1 -count=1 -run '^TestC4' ./cmd/ctxd/
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/blocktype"
	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/dispatch"
	"github.com/GottZ/ctx/internal/events"
	"github.com/GottZ/ctx/internal/handler"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// c4AdminKey is the bootstrap server-admin key (default tenant, owner).
const c4AdminKey = "c4a0c4a0c4a0c4a0c4a0c4a0c4a0c4a0c4a0c4a0c4a0c4a0c4a0c4a0c4a0c4a0"

// c4Missing is a well-formed id no block has.
const c4Missing = "00000000-0000-7000-8000-00000000c4c4"

type c4Resp struct {
	status int
	body   map[string]any
	header http.Header
	raw    string
}

// c4World: default tenant with scope default:k; key w (home work, allowed
// shared and default:k); blocks in private (granted to the default tenant as
// a single block), private (not granted), shared, work (two), default:k.
type c4World struct {
	router http.Handler
	pool   *pgxpool.Pool // the pool the router runs on (traced when asked)
	w      string
	kw     string // home default:k, the writer of block k
	blocks map[string]string
}

func (c *c4World) do(t *testing.T, key string, extra http.Header, body any) c4Resp {
	t.Helper()
	return c.req(t, http.MethodPost, "/api/manage", key, extra, body)
}

func (c *c4World) req(t *testing.T, method, path, key string, extra http.Header, body any) c4Resp {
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
	c.router.ServeHTTP(rec, req)
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return c4Resp{status: rec.Code, body: out, header: rec.Header(), raw: rec.Body.String()}
}

func (r c4Resp) must(t *testing.T, what string) c4Resp {
	t.Helper()
	if r.status != http.StatusOK || r.body["success"] != true {
		t.Fatalf("%s: HTTP %d %s", what, r.status, r.raw)
	}
	return r
}

func c4Setup(t *testing.T) *c4World {
	t.Helper()
	return c4SetupTraced(t, nil)
}

// c4SetupTraced is c4Setup on a pool whose connections report every
// statement to tracer (nil: the plain pool).
func c4SetupTraced(t *testing.T, tracer pgx.QueryTracer) *c4World {
	t.Helper()
	pool := testdb.SetupTestDB(t)
	ctx, cancel := context.WithCancel(context.Background())
	if tracer != nil {
		cfg := pool.Config()
		cfg.ConnConfig.Tracer = tracer
		traced, err := pgxpool.NewWithConfig(context.Background(), cfg)
		if err != nil {
			t.Fatalf("traced pool: %v", err)
		}
		t.Cleanup(func() {
			_ = store.SettleBlockReads(context.Background(), traced)
			traced.Close()
		})
		pool = traced
	}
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
	if created, _, err := store.BootstrapAdminKey(ctx, pool, c4AdminKey, "c4-admin"); err != nil || !created {
		t.Fatalf("bootstrap admin key: created=%v err=%v", created, err)
	}
	c := &c4World{router: NewRouter(ctx, pool, cfgStore, scheduler, backendPool, blocktype.NewRegistry(), projectHub, d), pool: pool, blocks: map[string]string{}}

	c.do(t, c4AdminKey, nil, map[string]any{"action": "scope-create", "data": map[string]any{"name": "k"}}).must(t, "scope-create k")
	mint := func(data map[string]any) string {
		r := c.do(t, c4AdminKey, nil, map[string]any{"action": "api-key-create", "data": data}).must(t, "api-key-create")
		k, _ := r.body["api_key"].(string)
		return k
	}
	c.w = mint(map[string]any{"label": "c4-w", "home_scope": "work", "allowed_scopes": []string{"shared", "default:k"}})
	kw := mint(map[string]any{"label": "c4-kw", "home_scope": "default:k"})
	c.kw = kw
	put := func(name, key, scope string) {
		body := map[string]any{"category": "learnings", "title": "c4 " + name, "content": "c4 " + name + " content"}
		if scope != "" {
			body["scope"] = scope
		}
		r := c.req(t, http.MethodPost, "/api/store", key, nil, body).must(t, "store "+name)
		blk, _ := r.body["block"].(map[string]any)
		c.blocks[name], _ = blk["id"].(string)
	}
	put("granted", c4AdminKey, "")
	put("private", c4AdminKey, "")
	put("shared", c4AdminKey, "shared")
	put("work1", c.w, "")
	put("work2", c.w, "")
	put("k", kw, "")
	c.do(t, c4AdminKey, nil, map[string]any{"action": "block-grant-create",
		"data": map[string]any{"block_id": c.blocks["granted"], "grantee_tenant": store.DefaultTenantID}}).must(t, "block-grant-create")
	return c
}

// c4Entry is one entry of a multi-get answer: its "id" (the block's id when
// found, the asked id when missed) and its code ("" when found).
type c4Entry struct{ id, code, err string }

func c4Entries(t *testing.T, r c4Resp) []c4Entry {
	t.Helper()
	list, ok := r.body["blocks"].([]any)
	if !ok {
		t.Errorf("answer has no blocks list: HTTP %d %s", r.status, r.raw)
		return nil
	}
	out := make([]c4Entry, 0, len(list))
	for _, e := range list {
		m, _ := e.(map[string]any)
		var en c4Entry
		en.id, _ = m["id"].(string)
		en.code, _ = m["code"].(string)
		en.err, _ = m["error"].(string)
		out = append(out, en)
	}
	return out
}

// wantEntries checks the answer entry by entry: name "" means "not found".
func (c *c4World) wantEntries(t *testing.T, what string, r c4Resp, asked []string, found []string) {
	t.Helper()
	if r.status != http.StatusOK || r.body["success"] != true {
		t.Errorf("%s: HTTP %d %s, want 200 success", what, r.status, r.raw)
		return
	}
	got := c4Entries(t, r)
	if len(got) != len(asked) {
		t.Errorf("%s: %d entries, want %d (one per id, in order)", what, len(got), len(asked))
		return
	}
	for i, e := range got {
		switch want := found[i]; {
		case want == "" && (e.id != asked[i] || e.code != "not_found"):
			t.Errorf("%s: entry %d (%s): id %q code %q, want a not_found entry for the asked id", what, i, asked[i], e.id, e.code)
		case want != "" && (e.id != c.blocks[want] || e.code != ""):
			t.Errorf("%s: entry %d: id %q code %q, want block %s (%s), request order", what, i, e.id, e.code, want, c.blocks[want])
		}
	}
}

// TestC4GetIdsAnswersInOrder: found blocks and misses in the order asked; an
// id the key may not read answers like one that does not exist; a block read
// through a block grant is found unnarrowed.
func TestC4GetIdsAnswersInOrder(t *testing.T) {
	c := c4Setup(t)
	asked := []string{c.blocks["work2"], c.blocks["shared"], c4Missing, c.blocks["work1"], c.blocks["private"], c.blocks["k"], c.blocks["granted"]}
	r := c.do(t, c.w, nil, map[string]any{"action": "get", "ids": asked})
	c.wantEntries(t, "seven ids", r, asked, []string{"work2", "shared", "", "work1", "", "k", "granted"})
	// No existence oracle: the miss of a block the key may not read and the
	// miss of an id no block has differ in nothing but the id.
	if e := c4Entries(t, r); len(e) == len(asked) && (e[2].code != e[4].code || e[2].err != e[4].err || e[2].err == "") {
		t.Errorf("the invisible block's entry %+v differs from the missing id's %+v", e[4], e[2])
	}
	// "id" alone is unchanged: one block under "block".
	one := c.do(t, c.w, nil, map[string]any{"action": "get", "id": c.blocks["work1"]}).must(t, "single get")
	if b, _ := one.body["block"].(map[string]any); b["id"] != c.blocks["work1"] {
		t.Errorf("single get answers %v", one.raw)
	}
}

// TestC4GetIdsCountIsCapped: 17 ids are a 400; 16 are answered (control).
func TestC4GetIdsCountIsCapped(t *testing.T) {
	c := c4Setup(t)
	ids := func(n int) []string {
		out := make([]string, n)
		for i := range out {
			out[i] = fmt.Sprintf("00000000-0000-7000-8000-%012d", i)
		}
		out[0] = c.blocks["work1"]
		return out
	}
	if r := c.do(t, c.w, nil, map[string]any{"action": "get", "ids": ids(17)}); r.status != http.StatusBadRequest || !strings.Contains(r.raw, "16") {
		t.Errorf("17 ids: HTTP %d %s, want 400 naming the cap 16", r.status, r.raw)
	}
	r := c.do(t, c.w, nil, map[string]any{"action": "get", "ids": ids(16)})
	want := make([]string, 16)
	want[0] = "work1"
	c.wantEntries(t, "16 ids", r, ids(16), want)
}

// TestC4NarrowedGetIdsReadsOnlyTheNamedScopes: under a narrowing the multi-get
// finds blocks of the named scopes only; a block-grant block is not found.
func TestC4NarrowedGetIdsReadsOnlyTheNamedScopes(t *testing.T) {
	c := c4Setup(t)
	h := http.Header{}
	h.Set(handler.HeaderReadScopes, "work")
	asked := []string{c.blocks["work1"], c.blocks["shared"], c.blocks["k"], c.blocks["granted"]}
	r := c.do(t, c.w, h, map[string]any{"action": "get", "ids": asked})
	c.wantEntries(t, "narrowed to work", r, asked, []string{"work1", "", "", ""})
	if got := r.header.Get(handler.HeaderNarrowed); got != "work;" {
		t.Errorf("narrowed multi-get: echo %q, want \"work;\"", got)
	}

	h.Set(handler.HeaderReadScopes, "work,shared,default:k")
	r = c.do(t, c.w, h, map[string]any{"action": "get", "ids": asked})
	c.wantEntries(t, "narrowed to all own scopes", r, asked, []string{"work1", "shared", "k", ""})
}

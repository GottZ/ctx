//go:build integration

// The lifecycle of imported packs after the first import:
// update N→N+1, version rules,
// --adopt-new-identity, sensitivity binding, the type-registration gate and
// POST /api/pack/remove (+ --purge).
//
// Every subtest states one lifecycle promise:
//
//	update_n_plus_1          one changed, one removed, one new, one identical
//	                         and one title-only change ⇒ updated / archived /
//	                         created / unchanged / updated (identity is
//	                         (pack_uuid, pack_id), not (category, title)).
//	update_n_plus_2_reactivate the removed block returns in the next version ⇒
//	                         reactivated on the same row, no insert.
//	version_rules_409        downgrade ⇒ 409 version_regression, jump > 1
//	                         without confirmation ⇒ 409 version_jump, same
//	                         version with another manifest ⇒ 409.
//	adopt_new_identity       identity mismatch ⇒ 409 without the flag; with it
//	                         the old blocks are archived and the pack gets a
//	                         fresh pack_uuid.
//	sensitivity_bound_to_begin a window without sensitivity uses the level
//	                         stored by begin; a differing level ⇒ 409
//	                         import_state.
//	type_registration_gate   no registered `pack` type on the receiver ⇒ begin
//	                         422 unknown_type, before anything is written.
//	remove_archives_scope    removal archives only blocks of the named
//	                         pack_uuid in the named scope; a client block and a
//	                         foreign pack block in the same scope and the same
//	                         pack_uuid in another scope stay untouched.
//	purge_only_archived      --purge deletes only already-archived pack mark
//	                         rows; on live blocks it archives and deletes
//	                         nothing.
//
//	Previously: every update was either refused (unchanged identity) or
//	created a second row (title change); version rules did not exist; the
//	remove route answered 404; sensitivity was re-read per window; begin did
//	not check the type registry.
//
//	go test -tags=integration ./internal/handler/ -run 'TestPackLifecycle|TestPackRemove_Integration' -count=1 -v
package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/auth"
	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/packfmt"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

type packHarness struct {
	t    *testing.T
	pool *pgxpool.Pool
	ctx  context.Context
	cfg  staticConfigStore
	slug string
	keys map[string]context.Context
}

func newPackHarness(t *testing.T) *packHarness {
	t.Helper()
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	h := &packHarness{
		t:    t,
		pool: pool,
		ctx:  ctx,
		cfg: staticConfigStore{cfg: &config.Config{
			Query:  config.QueryConfig{RateLimitWrite: 0},
			Pool:   config.PoolConfig{DefaultBlockSensitivity: backends.SensInternal},
			Writes: config.WritesConfig{BatchMaxItems: 100, ConfirmTTL: 10 * time.Minute},
		}},
		slug: "acme",
		keys: map[string]context.Context{},
	}
	var tenantID string
	if err := pool.QueryRow(ctx,
		`INSERT INTO context_tenants (slug, display_name) VALUES ($1::varchar(50), $2::varchar(100)) RETURNING id::text`,
		h.slug, "Acme").Scan(&tenantID); err != nil {
		t.Fatalf("seed tenant: %v", err)
	}
	h.addScope(t, tenantID, h.slug+":initial")
	return h
}

// addScope registers a tenant-owned scope and returns an authenticated key
// whose home scope is that scope (so writableBlockScopes includes it).
// the pack routes admit only a tenant admin, and the handler requires the
// scope owner == the key's tenant, so the harness key is a tenant admin of the
// owning tenant (not a member of the default tenant).
func (h *packHarness) addScope(t *testing.T, tenantID, scope string) context.Context {
	t.Helper()
	if _, err := h.pool.Exec(h.ctx,
		`INSERT INTO context_tenant_scopes (scope, tenant_id) VALUES ($1, $2::uuid)`,
		scope, tenantID); err != nil {
		t.Fatalf("seed scope %s: %v", scope, err)
	}
	return h.keyFor(t, scope, tenantID)
}

// scopeFor creates a fresh pack scope named "<slug>:pack-<name>".
func (h *packHarness) scopeFor(t *testing.T, name string) (string, context.Context) {
	t.Helper()
	var tenantID string
	if err := h.pool.QueryRow(h.ctx, `SELECT id::text FROM context_tenants WHERE slug = $1`, h.slug).Scan(&tenantID); err != nil {
		t.Fatalf("tenant lookup: %v", err)
	}
	scope := h.slug + ":pack-" + name
	k := h.addScope(t, tenantID, scope)
	return scope, k
}

func (h *packHarness) keyFor(t *testing.T, home, tenantID string) context.Context {
	t.Helper()
	if k, ok := h.keys[home]; ok {
		return k
	}
	_, plain, err := store.MintKeyWithQuota(h.ctx, h.pool, "pack-lifecycle-"+home, home, nil, nil,
		tenantID, "admin", auth.ScopeNarrowingOptional, nil, store.AuditStamp{})
	if err != nil {
		t.Fatalf("mint key for %s: %v", home, err)
	}
	ar, err := auth.Authenticate(h.ctx, h.pool, plain)
	if err != nil || !ar.IsValid {
		t.Fatalf("authenticate %s: %v", home, err)
	}
	k := context.WithValue(h.ctx, authResultKey, ar)
	h.keys[home] = k
	return k
}

func (h *packHarness) post(key context.Context, route string, body map[string]any) (int, map[string]any) {
	h.t.Helper()
	raw, _ := json.Marshal(body)
	req := httptest.NewRequest(http.MethodPost, "/api/"+route, strings.NewReader(string(raw))).WithContext(key)
	rec := httptest.NewRecorder()
	switch route {
	case "pack/import/begin":
		NewPackImportHandler(h.pool, h.cfg).HandleBegin(rec, req)
	case "pack/import/window":
		NewPackImportHandler(h.pool, h.cfg).HandleWindow(rec, req)
	case "pack/import/finish":
		NewPackImportHandler(h.pool, h.cfg).HandleFinish(rec, req)
	case "pack/remove":
		NewPackRemoveHandler(h.pool).HandleRemove(rec, req)
	default:
		h.t.Fatalf("unknown route %s", route)
	}
	var resp map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		h.t.Fatalf("%s: decode %q: %v", route, rec.Body.String(), err)
	}
	return rec.Code, resp
}

func (h *packHarness) begin(key context.Context, man any, scope, sens string, dryRun bool, extra map[string]any) (int, map[string]any) {
	h.t.Helper()
	raw, err := json.Marshal(man)
	if err != nil {
		h.t.Fatal(err)
	}
	var body map[string]any
	if err := json.Unmarshal(raw, &body); err != nil {
		h.t.Fatal(err)
	}
	body["scope"] = scope
	body["dry_run"] = dryRun
	if sens != "" {
		body["sensitivity"] = sens
	}
	for k, v := range extra {
		body[k] = v
	}
	return h.post(key, "pack/import/begin", body)
}

func (h *packHarness) window(key context.Context, uuid string, files map[string]string, entries []struct{ file string }) (int, map[string]any) {
	h.t.Helper()
	blocks := make([]map[string]string, 0, len(entries))
	for _, e := range entries {
		blocks = append(blocks, map[string]string{"file": e.file, "content": files[e.file]})
	}
	return h.post(key, "pack/import/window", map[string]any{"pack_uuid": uuid, "window": 0, "blocks": blocks})
}

var fileNameID = regexp.MustCompile(`^blocks/[0-9]{4}-(.+)\.md$`)

// actionsByID maps a window's per-file result onto the block id encoded in the
// file name (blocks/NNNN-<id>.md).
func actionsByID(resp map[string]any) map[string]map[string]any {
	out := map[string]map[string]any{}
	list, _ := resp["results"].([]any)
	for _, r := range list {
		m, _ := r.(map[string]any)
		file, _ := m["file"].(string)
		if match := fileNameID.FindStringSubmatch(file); match != nil {
			out[match[1]] = m
		}
	}
	return out
}

// packFixture bundles the manifest and its files so tests can build versions
// without re-reading a directory.
type packFixture struct {
	man   any
	files map[string]string
}

func makePack(name string, version int, blocks []pblock) packFixture {
	man, files := buildPack(name, version, blocks)
	return packFixture{man: man, files: files}
}

// importPack drives one complete begin→window→finish for a fixture pack and
// returns the begin answer, the window's results and the finish answer. The
// window deliberately omits sensitivity so tests on the stored level also
// exercise the binding.
func (h *packHarness) importPack(key context.Context, scope, sens string, p packFixture, entries []struct{ file string }) (int, map[string]any, map[string]any, map[string]any) {
	h.t.Helper()
	code, begin := h.begin(key, p.man, scope, sens, false, nil)
	if code != 200 {
		return code, begin, nil, nil
	}
	uuid, _ := begin["pack_uuid"].(string)
	code, win := h.window(key, uuid, p.files, entries)
	if code != 200 {
		return code, begin, win, nil
	}
	code, fin := h.post(key, "pack/import/finish", map[string]any{"pack_uuid": uuid})
	return code, begin, win, fin
}

func TestPackLifecycle_Integration(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	h := newPackHarness(t)
	scope, key := h.scopeFor(t, "lifecycle")

	v1 := makePack("lifecycle", 1, []pblock{
		{id: "keep", category: "reference", title: "Keep", body: "same body"},
		{id: "change", category: "reference", title: "Change", body: "v1 body"},
		{id: "gone", category: "reference", title: "Gone", body: "old body"},
		{id: "retitle", category: "reference", title: "Old Title", body: "retitle body"},
	})
	// The fixture order is the manifest order; build entries from the files.
	entries := func(p packFixture) []struct{ file string } {
		raw, _ := json.Marshal(p.man)
		var head struct {
			Blocks []struct {
				File string `json:"file"`
			} `json:"blocks"`
		}
		_ = json.Unmarshal(raw, &head)
		out := make([]struct{ file string }, 0, len(head.Blocks))
		for _, b := range head.Blocks {
			out = append(out, struct{ file string }{b.File})
		}
		return out
	}

	// ── v1 ──────────────────────────────────────────────────────────────────
	code, begin1, win1, fin1 := h.funcImport(key, scope, "credentials", v1, entries(v1))
	if code != 200 || fin1["state"] != "complete" {
		t.Fatalf("v1 import: code=%d begin=%v win=%v fin=%v", code, begin1, win1, fin1)
	}
	uuid := begin1["pack_uuid"].(string)
	v1IDs := map[string]string{}
	rows, err := h.pool.Query(h.ctx, `SELECT id::text, metadata->>'pack_id' FROM context_blocks WHERE scope = $1`, scope)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var id, packID string
		if err := rows.Scan(&id, &packID); err != nil {
			t.Fatal(err)
		}
		v1IDs[packID] = id
	}
	rows.Close()
	if len(v1IDs) != 4 {
		t.Fatalf("v1 rows = %d, want 4", len(v1IDs))
	}

	// ── v2: 1 unchanged, 1 updated, 1 archived, 1 created, 1 title-only ─────
	v2 := makePack("lifecycle", 2, []pblock{
		{id: "keep", category: "reference", title: "Keep", body: "same body"},
		{id: "change", category: "reference", title: "Change", body: "v2 body"},
		{id: "retitle", category: "reference", title: "New Title", body: "retitle body"},
		{id: "new", category: "reference", title: "New", body: "new body"},
	})
	code, begin2, win2, fin2 := h.funcImport(key, scope, "credentials", v2, entries(v2))
	if code != 200 {
		t.Fatalf("v2 import: code=%d begin=%v win=%v fin=%v", code, begin2, win2, fin2)
	}
	if begin2["pack_uuid"] != uuid {
		t.Fatalf("v2 pack_uuid = %v, want %s", begin2["pack_uuid"], uuid)
	}
	actions := actionsByID(win2)
	wantActions := map[string]string{
		"keep": "unchanged", "change": "updated", "retitle": "updated", "new": "created",
	}
	for id, want := range wantActions {
		got, _ := actions[id]["action"].(string)
		if got != want {
			t.Errorf("v2 block %s action = %q, want %q", id, got, want)
		}
	}
	if fin2["state"] != "complete" {
		t.Fatalf("v2 finish = %v, want complete", fin2)
	}
	if n, _ := fin2["blocks_archived"].(float64); n != 1 {
		t.Errorf("v2 blocks_archived = %v, want 1", fin2["blocks_archived"])
	}
	archivedList, _ := fin2["archived"].([]any)
	if len(archivedList) != 1 {
		t.Fatalf("v2 archived list = %v, want one entry", fin2["archived"])
	}
	if am, _ := archivedList[0].(map[string]any); am["pack_id"] != "gone" {
		t.Errorf("v2 archived pack_id = %v, want gone", am["pack_id"])
	}

	var sameIDChange, sameIDRetitle, retitleTitle, changeMark string
	var goneArchived bool
	if err := h.pool.QueryRow(h.ctx,
		`SELECT id::text FROM context_blocks WHERE scope=$1 AND metadata->>'pack_id'='change' AND NOT is_archived`, scope).Scan(&sameIDChange); err != nil {
		t.Fatalf("change row: %v", err)
	}
	if sameIDChange != v1IDs["change"] {
		t.Errorf("updated block id changed: %s → %s", v1IDs["change"], sameIDChange)
	}
	if err := h.pool.QueryRow(h.ctx,
		`SELECT id::text FROM context_blocks WHERE scope=$1 AND metadata->>'pack_id'='retitle' AND NOT is_archived`, scope).Scan(&sameIDRetitle); err != nil {
		t.Fatalf("retitle row: %v", err)
	}
	if sameIDRetitle != v1IDs["retitle"] {
		t.Errorf("title-only change created a new row: %s → %s", v1IDs["retitle"], sameIDRetitle)
	}
	if err := h.pool.QueryRow(h.ctx,
		`SELECT title FROM context_blocks WHERE id=$1::uuid`, sameIDRetitle).Scan(&retitleTitle); err != nil {
		t.Fatal(err)
	}
	if retitleTitle != "New Title" {
		t.Errorf("retitled block title = %q, want New Title", retitleTitle)
	}
	if err := h.pool.QueryRow(h.ctx,
		`SELECT is_archived FROM context_blocks WHERE scope=$1 AND metadata->>'pack_id'='gone'`, scope).Scan(&goneArchived); err != nil {
		t.Fatal(err)
	}
	if !goneArchived {
		t.Error("removed pack block 'gone' is still live after finish")
	}
	if err := h.pool.QueryRow(h.ctx,
		`SELECT metadata->>'pack_version' FROM context_blocks WHERE scope=$1 AND metadata->>'pack_id'='change'`, scope).Scan(&changeMark); err != nil {
		t.Fatal(err)
	}
	if changeMark != "2" {
		t.Errorf("updated block mark pack_version = %q, want 2", changeMark)
	}
	var total int
	if err := h.pool.QueryRow(h.ctx, `SELECT count(*)::int FROM context_blocks WHERE scope=$1`, scope).Scan(&total); err != nil {
		t.Fatal(err)
	}
	if total != 5 {
		t.Errorf("blocks after v2 = %d, want 5 (4 v1 rows + 1 created, no delete)", total)
	}

	// ── v3: the removed block returns ⇒ reactivated on the same row ─────────
	v3 := makePack("lifecycle", 3, []pblock{
		{id: "keep", category: "reference", title: "Keep", body: "same body"},
		{id: "change", category: "reference", title: "Change", body: "v2 body"},
		{id: "retitle", category: "reference", title: "New Title", body: "retitle body"},
		{id: "new", category: "reference", title: "New", body: "new body"},
		{id: "gone", category: "reference", title: "Gone", body: "old body"},
	})
	code, begin3, win3, fin3 := h.funcImport(key, scope, "credentials", v3, entries(v3))
	if code != 200 || fin3["state"] != "complete" {
		t.Fatalf("v3 import: code=%d begin=%v win=%v fin=%v", code, begin3, win3, fin3)
	}
	if begin3["pack_uuid"] != uuid {
		t.Fatalf("v3 pack_uuid = %v, want %s", begin3["pack_uuid"], uuid)
	}
	a3 := actionsByID(win3)
	if got := a3["gone"]["action"]; got != "reactivated" {
		t.Errorf("v3 gone action = %v, want reactivated", got)
	}
	if n, _ := fin3["blocks_archived"].(float64); n != 0 {
		t.Errorf("v3 blocks_archived = %v, want 0", fin3["blocks_archived"])
	}
	var goneIDAfter string
	if err := h.pool.QueryRow(h.ctx,
		`SELECT id::text FROM context_blocks WHERE scope=$1 AND metadata->>'pack_id'='gone'`, scope).Scan(&goneIDAfter); err != nil {
		t.Fatal(err)
	}
	if goneIDAfter != v1IDs["gone"] {
		t.Errorf("reactivated block is a new row: %s → %s", v1IDs["gone"], goneIDAfter)
	}
	var totalAfter int
	if err := h.pool.QueryRow(h.ctx, `SELECT count(*)::int FROM context_blocks WHERE scope=$1`, scope).Scan(&totalAfter); err != nil {
		t.Fatal(err)
	}
	if totalAfter != total {
		t.Errorf("reactivation changed row count %d → %d (an insert happened)", total, totalAfter)
	}
}

// funcImport is importPack's named sibling with the fixture type, kept here so
// the lifecycle test reads as one flow.
func (h *packHarness) funcImport(key context.Context, scope, sens string, p packFixture, entries []struct{ file string }) (int, map[string]any, map[string]any, map[string]any) {
	return h.importPack(key, scope, sens, p, entries)
}

func TestPackVersionRules_Integration(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	h := newPackHarness(t)
	scope, key := h.scopeFor(t, "versioned")

	v2 := makePack("versioned", 2, []pblock{
		{id: "a", category: "reference", title: "Alpha", body: "v2 body"},
	})
	entries := func() []struct{ file string } {
		return []struct{ file string }{{file: "blocks/0001-a.md"}}
	}
	code, begin, win, fin := h.importPack(key, scope, "credentials", v2, entries())
	if code != 200 || fin["state"] != "complete" {
		t.Fatalf("v2 import: code=%d begin=%v win=%v fin=%v", code, begin, win, fin)
	}

	// same version, other manifest ⇒ 409 (a version is immutable)
	other := makePack("versioned", 2, []pblock{
		{id: "a", category: "reference", title: "Alpha", body: "different v2 body"},
	})
	code, resp := h.begin(key, other.man, scope, "", true, nil)
	if code != 409 {
		t.Fatalf("same version different manifest: code=%d resp=%v, want 409", code, resp)
	}

	// downgrade ⇒ 409 version_regression
	downgrade := makePack("versioned", 1, []pblock{
		{id: "a", category: "reference", title: "Alpha", body: "v1 body"},
	})
	code, resp = h.begin(key, downgrade.man, scope, "", true, nil)
	if code != 409 || resp["code"] != "version_regression" {
		t.Fatalf("downgrade: code=%d resp=%v, want 409 version_regression", code, resp)
	}

	// jump > 1 without confirmation ⇒ 409 version_jump
	jump := makePack("versioned", 4, []pblock{
		{id: "a", category: "reference", title: "Alpha", body: "v4 body"},
	})
	code, resp = h.begin(key, jump.man, scope, "", true, nil)
	if code != 409 || resp["code"] != "version_jump" {
		t.Fatalf("unconfirmed jump: code=%d resp=%v, want 409 version_jump", code, resp)
	}

	// jump > 1 with confirmation ⇒ 200
	code, resp = h.begin(key, jump.man, scope, "", true, map[string]any{"confirm_version_jump": true})
	if code != 200 {
		t.Fatalf("confirmed jump: code=%d resp=%v, want 200", code, resp)
	}

	// a jump of exactly one needs no confirmation
	v3 := makePack("versioned", 3, []pblock{
		{id: "a", category: "reference", title: "Alpha", body: "v3 body"},
	})
	code, resp = h.begin(key, v3.man, scope, "", true, nil)
	if code != 200 {
		t.Fatalf("single-version jump: code=%d resp=%v, want 200", code, resp)
	}
}

func TestPackAdoptNewIdentity_Integration(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	h := newPackHarness(t)
	scope, key := h.scopeFor(t, "adopt")

	v1 := makePack("adopt", 1, []pblock{
		{id: "a", category: "reference", title: "Alpha", body: "alpha body"},
		{id: "b", category: "reference", title: "Beta", body: "beta body"},
	})
	entries1 := []struct{ file string }{{file: "blocks/0001-a.md"}, {file: "blocks/0002-b.md"}}
	code, begin1, win1, fin1 := h.importPack(key, scope, "credentials", v1, entries1)
	if code != 200 || fin1["state"] != "complete" {
		t.Fatalf("v1 import: code=%d begin=%v win=%v fin=%v", code, begin1, win1, fin1)
	}
	oldUUID := begin1["pack_uuid"].(string)

	// A live block of the same pack name under another uuid: the bound
	// identity is ambiguous and begin refuses without the operator's flag.
	// Raw fixture by necessity: begin binds one pack_uuid per (scope, name)
	// and ImportBlocks only writes that identity, so two disagreeing uuids
	// under one live pack name (the race/corruption adopt repairs) have no
	// production writer.
	foreign := "11111111-1111-4111-8111-111111111111"
	if _, err := h.pool.Exec(h.ctx,
		`INSERT INTO context_blocks (category, title, content, scope, type_name, metadata)
		 VALUES ('reference', 'Foreign', 'foreign body', $1, 'pack',
		         jsonb_build_object('pack_name', 'adopt', 'pack_uuid', $2::text, 'pack_version', 1))`,
		scope, foreign); err != nil {
		t.Fatalf("seed foreign block: %v", err)
	}

	v2 := makePack("adopt", 2, []pblock{
		{id: "a", category: "reference", title: "Alpha", body: "alpha v2 body"},
		{id: "b", category: "reference", title: "Beta", body: "beta v2 body"},
	})
	code, resp := h.begin(key, v2.man, scope, "", true, nil)
	if code != 409 || resp["code"] != "pack_identity_mismatch" {
		t.Fatalf("without adopt: code=%d resp=%v, want 409 pack_identity_mismatch", code, resp)
	}

	// With the flag: the old blocks are archived in the same transaction and
	// the pack continues under a fresh uuid.
	code, resp = h.begin(key, v2.man, scope, "", false, map[string]any{"adopt_new_identity": true})
	if code != 200 {
		t.Fatalf("adopt begin: code=%d resp=%v", code, resp)
	}
	newUUID, _ := resp["pack_uuid"].(string)
	if newUUID == "" || newUUID == oldUUID {
		t.Fatalf("adopt pack_uuid = %q, want a fresh uuid (old %s)", newUUID, oldUUID)
	}
	var liveOld int
	if err := h.pool.QueryRow(h.ctx,
		`SELECT count(*)::int FROM context_blocks WHERE scope=$1 AND NOT is_archived`, scope).Scan(&liveOld); err != nil {
		t.Fatal(err)
	}
	if liveOld != 0 {
		t.Fatalf("adopt begin left %d live blocks, want all old blocks archived", liveOld)
	}
	// The new import runs as a first import: its window creates fresh rows.
	code, win := h.window(key, newUUID, v2.files, []struct{ file string }{{file: "blocks/0001-a.md"}, {file: "blocks/0002-b.md"}})
	if code != 200 {
		t.Fatalf("adopt window: code=%d resp=%v", code, win)
	}
	acts := actionsByID(win)
	for _, id := range []string{"a", "b"} {
		if got := acts[id]["action"]; got != "created" {
			t.Errorf("adopt window block %s action = %v, want created", id, got)
		}
	}
	code, fin := h.post(key, "pack/import/finish", map[string]any{"pack_uuid": newUUID})
	if code != 200 || fin["state"] != "complete" {
		t.Fatalf("adopt finish: code=%d resp=%v", code, fin)
	}
	var newUUIDLive int
	if err := h.pool.QueryRow(h.ctx,
		`SELECT count(*)::int FROM context_blocks WHERE scope=$1 AND NOT is_archived AND metadata->>'pack_uuid'=$2`,
		scope, newUUID).Scan(&newUUIDLive); err != nil {
		t.Fatal(err)
	}
	if newUUIDLive != 2 {
		t.Fatalf("live blocks of new uuid = %d, want 2", newUUIDLive)
	}
	var oldUUIDLive int
	if err := h.pool.QueryRow(h.ctx,
		`SELECT count(*)::int FROM context_blocks WHERE scope=$1 AND NOT is_archived AND metadata->>'pack_uuid'=$2`,
		scope, oldUUID).Scan(&oldUUIDLive); err != nil {
		t.Fatal(err)
	}
	if oldUUIDLive != 0 {
		t.Fatalf("live blocks of old uuid = %d, want 0", oldUUIDLive)
	}
}

func TestPackSensitivityBinding_Integration(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	h := newPackHarness(t)
	scope, key := h.scopeFor(t, "sensbind")

	man := makePack("sensbind", 1, []pblock{
		{id: "a", category: "reference", title: "Alpha", body: "body"},
	})
	code, resp := h.begin(key, man.man, scope, "credentials", false, nil)
	if code != 200 || resp["sensitivity"] != "credentials" {
		t.Fatalf("begin: code=%d resp=%v", code, resp)
	}
	uuid := resp["pack_uuid"].(string)
	blocks := []map[string]string{{"file": "blocks/0001-a.md", "content": man.files["blocks/0001-a.md"]}}

	// A window naming another level than begin stored ⇒ 409 import_state.
	code, resp = h.post(key, "pack/import/window", map[string]any{
		"pack_uuid": uuid, "window": 0, "blocks": blocks, "sensitivity": "public",
	})
	if code != 409 || resp["code"] != "import_state" {
		t.Fatalf("differing window sensitivity: code=%d resp=%v, want 409 import_state", code, resp)
	}
	var rows int
	if err := h.pool.QueryRow(h.ctx, `SELECT count(*)::int FROM context_blocks WHERE scope=$1`, scope).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 0 {
		t.Fatalf("refused window wrote %d blocks", rows)
	}

	// A window WITHOUT sensitivity takes the level begin stored (credentials),
	// not the instance default (internal in this fixture).
	code, resp = h.post(key, "pack/import/window", map[string]any{
		"pack_uuid": uuid, "window": 0, "blocks": blocks,
	})
	if code != 200 {
		t.Fatalf("window without sensitivity: code=%d resp=%v", code, resp)
	}
	var sens, source string
	if err := h.pool.QueryRow(h.ctx,
		`SELECT sensitivity, sensitivity_source FROM context_blocks WHERE scope=$1 AND title='Alpha'`, scope).
		Scan(&sens, &source); err != nil {
		t.Fatal(err)
	}
	if sens != "credentials" || source != "manual" {
		t.Fatalf("stored sensitivity = %q/%q, want credentials/manual (from begin, not instance default)", sens, source)
	}
	code, fin := h.post(key, "pack/import/finish", map[string]any{"pack_uuid": uuid})
	if code != 200 || fin["state"] != "complete" {
		t.Fatalf("finish: code=%d resp=%v", code, fin)
	}
}

func TestPackTypeGate_Integration(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	h := newPackHarness(t)
	scope, key := h.scopeFor(t, "typegate")

	if _, err := h.pool.Exec(h.ctx,
		`DELETE FROM context_block_types WHERE name = 'pack' AND scope = '_global'`); err != nil {
		t.Fatalf("remove pack type row: %v", err)
	}
	man := makePack("typegate", 1, []pblock{{id: "a", category: "reference", title: "Alpha", body: "body"}})
	code, resp := h.begin(key, man.man, scope, "", false, nil)
	if code != 422 || resp["code"] != "unknown_type" {
		t.Fatalf("begin without registered pack type: code=%d resp=%v, want 422 unknown_type", code, resp)
	}
	var imports int
	if err := h.pool.QueryRow(h.ctx, `SELECT count(*)::int FROM pack_imports WHERE scope=$1`, scope).Scan(&imports); err != nil {
		t.Fatal(err)
	}
	if imports != 0 {
		t.Fatalf("refused begin wrote %d import rows", imports)
	}
}

func TestPackRemove_Integration(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	h := newPackHarness(t)
	scope, key := h.scopeFor(t, "remove")

	man := makePack("remove", 1, []pblock{
		{id: "a", category: "reference", title: "Alpha", body: "alpha body"},
		{id: "b", category: "reference", title: "Beta", body: "beta body"},
	})
	entries := []struct{ file string }{{file: "blocks/0001-a.md"}, {file: "blocks/0002-b.md"}}
	code, begin, win, fin := h.importPack(key, scope, "credentials", man, entries)
	if code != 200 || fin["state"] != "complete" {
		t.Fatalf("import: code=%d begin=%v win=%v fin=%v", code, begin, win, fin)
	}
	uuid := begin["pack_uuid"].(string)

	// An unmarked client block in the SAME scope, a foreign pack's block in
	// the same scope, and a block of this pack_uuid in ANOTHER scope.
	if _, err := store.UpsertBlock(h.ctx, h.pool, "reference", "Client Note", "client body", nil, nil, scope, true,
		store.SensitivityWrite{}, "knowledge"); err != nil {
		t.Fatalf("seed client block: %v", err)
	}
	// The foreign pack is a second real import under another pack name in the
	// same scope (store-level begin: the handler's scope convention binds one
	// pack name to the scope suffix).
	foreignSHA := strings.Repeat("e", 64)
	foreignEntries := []packfmt.ManifestEntry{{File: "blocks/0001-foreign.md", SHA256: foreignSHA}}
	foreignBegin, err := store.BeginPackImport(h.ctx, h.pool, store.PackBeginInput{
		Scope: scope, Name: "other", Version: 1, ManifestSHA256: "foreign-manifest",
		Manifest: foreignEntries, WindowsTotal: 1, BlocksExpected: 1, Sensitivity: "internal",
	})
	if err != nil || foreignBegin.Refusal != nil || foreignBegin.UUID == "" {
		t.Fatalf("begin foreign pack: %+v err=%v", foreignBegin, err)
	}
	foreignUUID := foreignBegin.UUID
	if res, err := store.ImportBlocks(h.ctx, h.pool,
		store.PackMark{Name: "other", UUID: foreignUUID, Version: 1, ManifestSHA256: "foreign-manifest"},
		store.SensitivityWrite{Value: backends.SensInternal, Manual: true},
		[]store.ImportBlock{{
			File: foreignEntries[0].File, SHA256: foreignSHA, PackID: "foreign",
			Category: "reference", Title: "Foreign", Content: "foreign body", Scope: scope,
		}}, foreignEntries, nil); err != nil || len(res) != 1 || res[0].Action != store.ImportCreated {
		t.Fatalf("import foreign pack: results=%+v err=%v", res, err)
	}
	var tenantID string
	if err := h.pool.QueryRow(h.ctx, `SELECT id::text FROM context_tenants WHERE slug = $1`, h.slug).Scan(&tenantID); err != nil {
		t.Fatal(err)
	}
	otherScope := h.slug + ":other"
	h.addScope(t, tenantID, otherScope)
	// Raw fixture by necessity: a pack_uuid is minted per (scope, name), so a
	// row of THIS pack_uuid in another scope has no production writer; the
	// fixture keeps the scope-isolation half of the removal lock under test.
	if _, err := h.pool.Exec(h.ctx,
		`INSERT INTO context_blocks (category, title, content, scope, type_name, metadata)
		 VALUES ('reference', 'OtherScope', 'other scope body', $1, 'pack',
		         jsonb_build_object('pack_name', 'remove', 'pack_uuid', $2::text, 'pack_version', 1, 'pack_id', 'x'))`,
		otherScope, uuid); err != nil {
		t.Fatalf("seed other-scope block: %v", err)
	}

	// dry-run reports the count and changes nothing.
	code, resp := h.post(key, "pack/remove", map[string]any{"scope": scope, "pack_uuid": uuid, "dry_run": true})
	if code != 200 || resp["dry_run"] != true {
		t.Fatalf("remove dry-run: code=%d resp=%v", code, resp)
	}
	if n, _ := resp["would_archive"].(float64); n != 2 {
		t.Fatalf("remove dry-run would_archive = %v, want 2", resp["would_archive"])
	}
	var liveAfterDry int
	if err := h.pool.QueryRow(h.ctx, `SELECT count(*)::int FROM context_blocks WHERE scope=$1 AND NOT is_archived`, scope).Scan(&liveAfterDry); err != nil {
		t.Fatal(err)
	}
	if liveAfterDry != 4 {
		t.Fatalf("dry-run changed live rows: %d, want 4", liveAfterDry)
	}

	// The removal archives exactly the pack's two blocks.
	code, resp = h.post(key, "pack/remove", map[string]any{"scope": scope, "pack_uuid": uuid})
	if code != 200 {
		t.Fatalf("remove: code=%d resp=%v", code, resp)
	}
	if n, _ := resp["archived"].(float64); n != 2 {
		t.Fatalf("remove archived = %v, want 2", resp["archived"])
	}
	var archived, liveClient, liveForeign, liveOther int
	if err := h.pool.QueryRow(h.ctx,
		`SELECT count(*)::int FROM context_blocks WHERE scope=$1 AND is_archived AND metadata->>'pack_uuid'=$2`,
		scope, uuid).Scan(&archived); err != nil {
		t.Fatal(err)
	}
	if archived != 2 {
		t.Errorf("archived pack blocks = %d, want 2", archived)
	}
	if err := h.pool.QueryRow(h.ctx,
		`SELECT count(*)::int FROM context_blocks WHERE scope=$1 AND title='Client Note' AND NOT is_archived`, scope).Scan(&liveClient); err != nil {
		t.Fatal(err)
	}
	if liveClient != 1 {
		t.Errorf("unmarked client block live = %d, want 1", liveClient)
	}
	if err := h.pool.QueryRow(h.ctx,
		`SELECT count(*)::int FROM context_blocks WHERE scope=$1 AND metadata->>'pack_uuid'=$2 AND NOT is_archived`,
		scope, foreignUUID).Scan(&liveForeign); err != nil {
		t.Fatal(err)
	}
	if liveForeign != 1 {
		t.Errorf("foreign pack block live = %d, want 1", liveForeign)
	}
	if err := h.pool.QueryRow(h.ctx,
		`SELECT count(*)::int FROM context_blocks WHERE scope=$1 AND NOT is_archived`, otherScope).Scan(&liveOther); err != nil {
		t.Fatal(err)
	}
	if liveOther != 1 {
		t.Errorf("other-scope block live = %d, want 1 (removal must not cross scopes)", liveOther)
	}
	var scopeStillThere int
	if err := h.pool.QueryRow(h.ctx, `SELECT count(*)::int FROM context_tenant_scopes WHERE scope=$1`, scope).Scan(&scopeStillThere); err != nil {
		t.Fatal(err)
	}
	if scopeStillThere != 1 {
		t.Error("removal deleted the scope; the scope must remain")
	}

	// ── --purge: only already-archived mark rows are deleted ────────────────
	purgeScope, purgeKey := h.scopeFor(t, "purge")
	purgeMan := makePack("purge", 1, []pblock{
		{id: "c", category: "reference", title: "Gamma", body: "gamma body"},
		{id: "d", category: "reference", title: "Delta", body: "delta body"},
	})
	code, pBegin, pWin, pFin := h.importPack(purgeKey, purgeScope, "credentials", purgeMan,
		[]struct{ file string }{{file: "blocks/0001-c.md"}, {file: "blocks/0002-d.md"}})
	if code != 200 || pFin["state"] != "complete" {
		t.Fatalf("purge fixture import: code=%d begin=%v win=%v fin=%v", code, pBegin, pWin, pFin)
	}
	purgeUUID := pBegin["pack_uuid"].(string)

	// --purge on live blocks archives them and deletes NOTHING live.
	code, resp = h.post(purgeKey, "pack/remove", map[string]any{
		"scope": purgeScope, "pack_uuid": purgeUUID, "purge": true,
	})
	if code != 200 {
		t.Fatalf("remove --purge on live: code=%d resp=%v", code, resp)
	}
	if n, _ := resp["archived"].(float64); n != 2 {
		t.Fatalf("purge-on-live archived = %v, want 2", resp["archived"])
	}
	if n, _ := resp["purged"].(float64); n != 0 {
		t.Fatalf("purge-on-live purged = %v, want 0 (nothing was archived before)", resp["purged"])
	}
	var remaining int
	if err := h.pool.QueryRow(h.ctx,
		`SELECT count(*)::int FROM context_blocks WHERE scope=$1 AND metadata->>'pack_uuid'=$2`, purgeScope, purgeUUID).Scan(&remaining); err != nil {
		t.Fatal(err)
	}
	if remaining != 2 {
		t.Fatalf("purge-on-live deleted live rows: %d remain, want 2 (archived)", remaining)
	}

	// A second --purge now deletes the archived mark rows for real.
	code, resp = h.post(purgeKey, "pack/remove", map[string]any{
		"scope": purgeScope, "pack_uuid": purgeUUID, "purge": true,
	})
	if code != 200 {
		t.Fatalf("second remove --purge: code=%d resp=%v", code, resp)
	}
	if n, _ := resp["purged"].(float64); n != 2 {
		t.Fatalf("second purge purged = %v, want 2", resp["purged"])
	}
	if err := h.pool.QueryRow(h.ctx,
		`SELECT count(*)::int FROM context_blocks WHERE scope=$1 AND metadata->>'pack_uuid'=$2`, purgeScope, purgeUUID).Scan(&remaining); err != nil {
		t.Fatal(err)
	}
	if remaining != 0 {
		t.Fatalf("after purge %d rows remain, want 0", remaining)
	}
}

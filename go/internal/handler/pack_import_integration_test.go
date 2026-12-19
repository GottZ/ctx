//go:build integration

// The pack import path of a ctx-pack/1:
// POST /api/pack/import/{begin,window,finish}.
//
// The import is the second security-critical axis of the pack family: it is
// where FOREIGN TEXT becomes knowledge. The promises probed here, each one a
// subtest:
//
//	begin_rejects_manipulated_hash   a manifest whose blocks array does not
//	                                 hash to manifest_sha256 ⇒ 422 pack_invalid
//	                                 in BEGIN (not in the window): the manifest
//	                                 is the trust boundary, not the payload.
//	scope_outside_convention         a scope that is not "<tenant>:pack-<name>"
//	                                 ⇒ 422 mixed_scope — and the same answer for
//	                                 a scope the key cannot write (no oracle).
//	window_without_begin             a window for an unknown pack_uuid ⇒ 409
//	                                 import_state.
//	valid_import                     created per block; the stored row carries
//	                                 type 'pack', the mark (name/uuid/version/
//	                                 id/sha/manifest), the operator sensitivity
//	                                 as 'manual', and finish says complete.
//	second_run_unchanged             the same pack again ⇒ unchanged per block,
//	                                 the same pack_uuid, no new rows, and the
//	                                 block ids are the ones from the first run.
//	finish_incomplete_missing_window one of two windows delivered ⇒ finish
//	                                 answers incomplete (200), never complete.
//	foreign_identity                 marked blocks of the same pack name under
//	                                 another pack_uuid ⇒ 409 pack_identity_
//	                                 mismatch (the identity is bound).
//	client_upsert_refused            /api/store onto an imported block ⇒ 403
//	                                 pack_protected, content unchanged — the
//	                                 import path does not bypass the pack write gate.
//	window_block_not_in_manifest     a file begin never accepted ⇒ 422.
//	window_hash_mismatch             a block whose bytes do not hash to the
//	                                 manifest's sha256 ⇒ 422 in the window.
//
// Previously: every route answered 404 (no handler existed); the
// closest predecessors were the batch upsert (which refuses a marked row) and
// packfmt.Verify (which has no server-side caller).
//
//	go test -tags=integration ./internal/handler/ -run TestPackImport -count=1 -v
package handler

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/auth"
	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/blocktype"
	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/packfmt"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// pblock is one block of a fixture pack.
type pblock struct {
	id, category, title, body string
}

// buildPack renders a consistent ctx-pack/1 head and its block files: the
// hashes are the real ones, so the fixture passes packfmt.Verify — a fixture
// that does not would make every begin answer 422 for the wrong reason.
func buildPack(name string, version int, blocks []pblock) (packfmt.Manifest, map[string]string) {
	files := make(map[string]string, len(blocks))
	entries := make([]packfmt.ManifestEntry, 0, len(blocks))
	for i, b := range blocks {
		file := fmt.Sprintf("blocks/%04d-%s.md", i+1, b.id)
		content := fmt.Sprintf("---\nid: %s\ncategory: %s\ntitle: %s\n---\n%s\n", b.id, b.category, b.title, b.body)
		files[file] = content
		sum := sha256.Sum256([]byte(content))
		entries = append(entries, packfmt.ManifestEntry{File: file, SHA256: hex.EncodeToString(sum[:])})
	}
	root, err := packfmt.ManifestHash(entries)
	if err != nil {
		panic(err)
	}
	return packfmt.Manifest{
		Format:         packfmt.FormatV1,
		Name:           name,
		Version:        version,
		Title:          "Fixture " + name,
		License:        "proprietary",
		GeneratedBy:    "ctx test",
		GeneratedAt:    "2026-12-13T12:00:00Z",
		ManifestSHA256: root,
		Blocks:         entries,
	}, files
}

// packBeginBody turns a manifest into the begin request: the flat head plus the
// two values the format does not carry.
func packBeginBody(man packfmt.Manifest, scope, sensitivity string, dryRun bool) map[string]any {
	raw, err := json.Marshal(man)
	if err != nil {
		panic(err)
	}
	var head map[string]any
	if err := json.Unmarshal(raw, &head); err != nil {
		panic(err)
	}
	head["scope"] = scope
	head["dry_run"] = dryRun
	if sensitivity != "" {
		head["sensitivity"] = sensitivity
	}
	return head
}

func TestPackImport_Integration(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()

	// The registry is the premise of the client_upsert_refused probe: the
	// store's write path resolves the `pack` type through it, so a nil registry
	// would refuse for the wrong reason (or classify instead).
	reg := blocktype.NewRegistry()
	reg.Boot(ctx, pool)
	if reg.Health() != blocktype.HealthOK {
		t.Fatalf("registry boot degraded: %s", reg.Health())
	}

	// The tenant and its pack scope: begin requires a context_tenant_scopes
	// row whose tenant slug spells the scope's prefix.
	const slug = "acme"
	const scope = "acme:pack-fixture"
	var tenantID string
	if err := pool.QueryRow(ctx,
		`INSERT INTO context_tenants (slug, display_name) VALUES ($1::varchar(50), $2::varchar(100)) RETURNING id::text`,
		slug, "Acme").Scan(&tenantID); err != nil {
		t.Fatalf("seed tenant: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO context_tenant_scopes (scope, tenant_id) VALUES ($1, $2::uuid)`,
		scope, tenantID); err != nil {
		t.Fatalf("seed tenant scope: %v", err)
	}

	cfg := staticConfigStore{cfg: &config.Config{
		Query: config.QueryConfig{RateLimitWrite: 0},
		Pool:  config.PoolConfig{DefaultBlockSensitivity: backends.SensInternal},
		Writes: config.WritesConfig{
			BatchMaxItems: 100,
			ConfirmTTL:    10 * time.Minute,
		},
	}}

	// keyCtx authenticates a real key whose home scope is the pack scope, as a
	// tenant admin of acme (the pack routes are operator routes and the
	// handler requires the scope owner == the key's tenant; a member key would
	// be refused by RequireAdminOrTenantAdmin and by the tenant-ownership gate).
	keyCtx := func(home string) context.Context {
		t.Helper()
		_, plain, err := store.MintKeyWithQuota(ctx, pool, "pack-import-"+home, home, nil, nil,
			tenantID, "admin", auth.ScopeNarrowingOptional, nil, store.AuditStamp{})
		if err != nil {
			t.Fatalf("mint key: %v", err)
		}
		ar, err := auth.Authenticate(ctx, pool, plain)
		if err != nil || !ar.IsValid {
			t.Fatalf("authenticate: %v", err)
		}
		return context.WithValue(ctx, authResultKey, ar)
	}
	key := keyCtx(scope)
	// A key whose home scope is NOT the convention — it may write there, so the
	// refusal of scope_outside_convention comes from the convention, not from
	// the write gate.
	otherKey := keyCtx("acme:work")

	post := func(keyCtx context.Context, route string, body map[string]any) (int, map[string]any) {
		t.Helper()
		raw, _ := json.Marshal(body)
		req := httptest.NewRequest(http.MethodPost, route, strings.NewReader(string(raw))).WithContext(keyCtx)
		rec := httptest.NewRecorder()
		h := NewPackImportHandler(pool, cfg)
		switch route {
		case "/api/pack/import/begin":
			h.HandleBegin(rec, req)
		case "/api/pack/import/window":
			h.HandleWindow(rec, req)
		case "/api/pack/import/finish":
			h.HandleFinish(rec, req)
		default:
			t.Fatalf("unknown route %s", route)
		}
		var resp map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("%s: decode %q: %v", route, rec.Body.String(), err)
		}
		return rec.Code, resp
	}
	begin := func(keyCtx context.Context, body map[string]any) (int, map[string]any) {
		return post(keyCtx, "/api/pack/import/begin", body)
	}
	windowSens := func(keyCtx context.Context, uuid string, idx int, files map[string]string, names []string, sens string) (int, map[string]any) {
		blocks := make([]map[string]string, 0, len(names))
		for _, n := range names {
			blocks = append(blocks, map[string]string{"file": n, "content": files[n]})
		}
		body := map[string]any{"pack_uuid": uuid, "window": idx, "blocks": blocks}
		if sens != "" {
			body["sensitivity"] = sens
		}
		return post(keyCtx, "/api/pack/import/window", body)
	}
	window := func(keyCtx context.Context, uuid string, idx int, files map[string]string, names []string) (int, map[string]any) {
		return windowSens(keyCtx, uuid, idx, files, names, "")
	}
	finish := func(keyCtx context.Context, uuid string) (int, map[string]any) {
		return post(keyCtx, "/api/pack/import/finish", map[string]any{"pack_uuid": uuid})
	}

	// ── the fixture: two blocks, one window at batch_max_items 100 ───────────
	man, files := buildPack("fixture", 1, []pblock{
		{id: "alpha", category: "reference", title: "Alpha", body: "Erster Inhalt."},
		{id: "beta", category: "reference", title: "Beta", body: "Zweiter Inhalt."},
	})
	names := []string{man.Blocks[0].File, man.Blocks[1].File}

	t.Run("begin_rejects_manipulated_hash", func(t *testing.T) {
		bad := man
		bad.Blocks = append([]packfmt.ManifestEntry(nil), man.Blocks...)
		// Flip one file hash and leave manifest_sha256 as it was: the blocks
		// array no longer hashes to the root the pack.json claims.
		bad.Blocks[0].SHA256 = strings.Repeat("0", 64)
		code, resp := begin(key, packBeginBody(bad, scope, "", false))
		if code != 422 || resp["code"] != "pack_invalid" {
			t.Fatalf("manipulated manifest: code=%d resp=%v, want 422 pack_invalid", code, resp)
		}
		if msg, _ := resp["error"].(string); !strings.Contains(msg, "manifest_hash_mismatch") {
			t.Fatalf("refusal %q does not name the finding manifest_hash_mismatch", msg)
		}
	})

	t.Run("scope_outside_convention", func(t *testing.T) {
		// Writable to the key (home scope), but not "<slug>:pack-<name>".
		code, resp := begin(otherKey, packBeginBody(man, "acme:work", "", false))
		if code != 422 || resp["code"] != "mixed_scope" {
			t.Fatalf("outside convention: code=%d resp=%v, want 422 mixed_scope", code, resp)
		}
		// A scope the key may not write answers the SAME code and message: the
		// import is no oracle over which scopes exist.
		code2, resp2 := begin(otherKey, packBeginBody(man, "acme:pack-elsewhere", "", false))
		if code2 != 422 || resp2["code"] != "mixed_scope" {
			t.Fatalf("unwritable scope: code=%d resp=%v, want 422 mixed_scope", code2, resp2)
		}
		if resp["error"] != resp2["error"] {
			t.Fatalf("scope oracle: %q vs %q differ", resp["error"], resp2["error"])
		}
	})

	t.Run("window_without_begin", func(t *testing.T) {
		// An unknown pack_uuid answers the same 403 scope_denied as a
		// scope the key may not write — window/finish are no existence oracle.
		code, resp := window(key, "00000000-0000-4000-8000-000000000000", 0, files, names)
		if code != 403 || resp["code"] != "scope_denied" {
			t.Fatalf("window without begin: code=%d resp=%v, want 403 scope_denied", code, resp)
		}
	})

	t.Run("window_block_not_in_manifest", func(t *testing.T) {
		code, resp := begin(key, packBeginBody(man, scope, "", false))
		if code != 200 {
			t.Fatalf("begin: code=%d resp=%v", code, resp)
		}
		uuid := resp["pack_uuid"].(string)
		extra := map[string]string{"blocks/0003-gamma.md": "---\nid: gamma\ncategory: reference\ntitle: Gamma\n---\nDritter Inhalt.\n"}
		code, resp = window(key, uuid, 0, extra, []string{"blocks/0003-gamma.md"})
		if code != 422 || resp["code"] != "pack_invalid" {
			t.Fatalf("unlisted file: code=%d resp=%v, want 422 pack_invalid", code, resp)
		}
	})

	t.Run("window_hash_mismatch", func(t *testing.T) {
		code, resp := begin(key, packBeginBody(man, scope, "", false))
		if code != 200 {
			t.Fatalf("begin: code=%d resp=%v", code, resp)
		}
		uuid := resp["pack_uuid"].(string)
		// The bytes are not the bytes the manifest lists: VerifyWindow hashes
		// them and refuses before a row is written.
		tampered := map[string]string{names[0]: "---\nid: alpha\ncategory: reference\ntitle: Alpha\n---\nAnderer Inhalt.\n"}
		code, resp = window(key, uuid, 0, tampered, []string{names[0]})
		if code != 422 || resp["code"] != "pack_invalid" {
			t.Fatalf("tampered block: code=%d resp=%v, want 422 pack_invalid", code, resp)
		}
		if msg, _ := resp["error"].(string); !strings.Contains(msg, "hash_mismatch") {
			t.Fatalf("refusal %q does not name hash_mismatch", msg)
		}
	})

	t.Run("begin_resumes_identity", func(t *testing.T) {
		// Two begins of the same (scope, name, version) must answer the SAME
		// identity: the row of the first begin is the pack's identity until a
		// block carries it, and the v1 unique index allows only one row.
		code, first := begin(key, packBeginBody(man, scope, "", false))
		if code != 200 {
			t.Fatalf("first begin: code=%d resp=%v", code, first)
		}
		code, second := begin(key, packBeginBody(man, scope, "", false))
		if code != 200 {
			t.Fatalf("second begin: code=%d resp=%v", code, second)
		}
		if first["pack_uuid"] != second["pack_uuid"] {
			t.Fatalf("identity changed between two begins: %v vs %v", first["pack_uuid"], second["pack_uuid"])
		}
	})

	t.Run("valid_import", func(t *testing.T) {
		code, resp := begin(key, packBeginBody(man, scope, "credentials", false))
		if code != 200 || resp["success"] != true {
			t.Fatalf("begin: code=%d resp=%v", code, resp)
		}
		uuid, _ := resp["pack_uuid"].(string)
		if uuid == "" {
			t.Fatalf("begin answered no pack_uuid: %v", resp)
		}
		if resp["windows"].(float64) != 1 || resp["blocks"].(float64) != 2 {
			t.Fatalf("begin plan = %v, want 1 window of 2 blocks", resp)
		}
		code, resp = windowSens(key, uuid, 0, files, names, "credentials")
		if code != 200 {
			t.Fatalf("window: code=%d resp=%v", code, resp)
		}
		results := resp["results"].([]any)
		if len(results) != 2 {
			t.Fatalf("window answered %d results, want 2", len(results))
		}
		for _, r := range results {
			m := r.(map[string]any)
			if m["action"] != "created" {
				t.Fatalf("block %v action=%v, want created", m["file"], m["action"])
			}
		}
		code, resp = finish(key, uuid)
		if code != 200 || resp["state"] != "complete" {
			t.Fatalf("finish: code=%d resp=%v, want 200 complete", code, resp)
		}

		// The stored row: type pack, the whole mark, the operator's sensitivity
		// as manual.
		var typeName, sens, sensSource, packName, packUUID, packVersion, packID, packSHA, packManifest string
		err := pool.QueryRow(ctx,
			`SELECT type_name, sensitivity, sensitivity_source,
			        metadata->>'pack_name', metadata->>'pack_uuid', metadata->>'pack_version',
			        metadata->>'pack_id', metadata->>'pack_sha256', metadata->>'pack_manifest_sha256'
			   FROM context_blocks
			  WHERE scope = $1 AND title = 'Alpha' AND NOT is_archived`,
			scope).Scan(&typeName, &sens, &sensSource, &packName, &packUUID, &packVersion, &packID, &packSHA, &packManifest)
		if err != nil {
			t.Fatalf("read imported block: %v", err)
		}
		if typeName != "pack" {
			t.Errorf("type_name = %q, want pack", typeName)
		}
		if sens != "credentials" || sensSource != "manual" {
			t.Errorf("sensitivity = %q/%q, want credentials/manual (the operator's level)", sens, sensSource)
		}
		if packName != "fixture" || packUUID != uuid || packVersion != "1" {
			t.Errorf("mark = %q/%q/v%s, want fixture/%s/v1", packName, packUUID, packVersion, uuid)
		}
		if packID != "alpha" || packSHA != man.Blocks[0].SHA256 || packManifest != man.ManifestSHA256 {
			t.Errorf("block mark = id %q sha %q manifest %q, want alpha/%s/%s",
				packID, packSHA, packManifest, man.Blocks[0].SHA256, man.ManifestSHA256)
		}
	})

	t.Run("second_run_unchanged", func(t *testing.T) {
		var rowsBefore int
		if err := pool.QueryRow(ctx, `SELECT count(*)::int FROM context_blocks WHERE scope = $1`, scope).Scan(&rowsBefore); err != nil {
			t.Fatal(err)
		}
		var idsBefore []string
		if rows, err := pool.Query(ctx, `SELECT id::text FROM context_blocks WHERE scope = $1 ORDER BY title`, scope); err == nil {
			for rows.Next() {
				var id string
				if err := rows.Scan(&id); err != nil {
					t.Fatal(err)
				}
				idsBefore = append(idsBefore, id)
			}
			rows.Close()
		}
		code, resp := begin(key, packBeginBody(man, scope, "credentials", false))
		if code != 200 {
			t.Fatalf("re-begin: code=%d resp=%v", code, resp)
		}
		uuid := resp["pack_uuid"].(string)
		// The same operator level as the first run: `unchanged` is the answer
		// only when the row already holds what this window would write — a
		// different sensitivity is a change, not a no-op.
		code, resp = windowSens(key, uuid, 0, files, names, "credentials")
		if code != 200 {
			t.Fatalf("re-window: code=%d resp=%v", code, resp)
		}
		for _, r := range resp["results"].([]any) {
			m := r.(map[string]any)
			if m["action"] != "unchanged" {
				t.Fatalf("block %v action=%v, want unchanged (nothing changed)", m["file"], m["action"])
			}
		}
		code, resp = finish(key, uuid)
		if code != 200 || resp["state"] != "complete" {
			t.Fatalf("re-finish: code=%d resp=%v", code, resp)
		}
		var rowsAfter int
		if err := pool.QueryRow(ctx, `SELECT count(*)::int FROM context_blocks WHERE scope = $1`, scope).Scan(&rowsAfter); err != nil {
			t.Fatal(err)
		}
		if rowsAfter != rowsBefore {
			t.Fatalf("rows %d → %d: an unchanged re-import wrote rows", rowsBefore, rowsAfter)
		}
		var idsAfter []string
		if rows, err := pool.Query(ctx, `SELECT id::text FROM context_blocks WHERE scope = $1 ORDER BY title`, scope); err == nil {
			for rows.Next() {
				var id string
				if err := rows.Scan(&id); err != nil {
					t.Fatal(err)
				}
				idsAfter = append(idsAfter, id)
			}
			rows.Close()
		}
		if strings.Join(idsAfter, ",") != strings.Join(idsBefore, ",") {
			t.Fatalf("block ids changed: %v → %v", idsBefore, idsAfter)
		}
	})

	t.Run("dry_run_writes_nothing", func(t *testing.T) {
		// A new manifest is a NEW version — version 1 is immutable once
		// accepted, so a changed plan names version 2 (a +1 step, no
		// confirmation needed) and still leaves the completed v1 row untouched.
		dry, _ := buildPack("fixture", 2, []pblock{
			{id: "echo", category: "reference", title: "Echo", body: "Nur ein Plan."},
		})
		code, resp := begin(key, packBeginBody(dry, scope, "", true))
		if code != 200 || resp["dry_run"] != true {
			t.Fatalf("dry run: code=%d resp=%v, want 200 with dry_run", code, resp)
		}
		if resp["windows"].(float64) != 1 {
			t.Fatalf("dry run answered %v windows, want 1", resp["windows"])
		}
		// A dry run writes NOTHING: no new row, and the row of the finished
		// v1 import is still complete — a dry run that re-opened it would have
		// reset the very state the next real window relies on.
		var n int
		if err := pool.QueryRow(ctx, `SELECT count(*)::int FROM pack_imports WHERE pack_name = 'fixture'`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n != 1 {
			t.Fatalf("dry run left %d import rows, want the 1 of the earlier begin", n)
		}
		var state string
		if err := pool.QueryRow(ctx,
			`SELECT state FROM pack_imports WHERE pack_name = 'fixture' AND pack_version = 1`).Scan(&state); err != nil {
			t.Fatal(err)
		}
		if state != "complete" {
			t.Fatalf("dry run left the v1 import in state %q, want complete (nothing written)", state)
		}
	})

	t.Run("client_upsert_refused", func(t *testing.T) {
		raw, _ := json.Marshal(map[string]any{
			"category": "reference", "title": "Alpha", "content": "client overwrite", "scope": scope,
		})
		req := httptest.NewRequest(http.MethodPost, "/api/store", strings.NewReader(string(raw))).WithContext(key)
		rec := httptest.NewRecorder()
		NewStoreHandler(pool, cfg, reg).HandleStore(rec, req)
		var resp map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &resp)
		if rec.Code != 403 || resp["code"] != "pack_protected" {
			t.Fatalf("client upsert onto an imported block: code=%d resp=%v, want 403 pack_protected", rec.Code, resp)
		}
		var content string
		if err := pool.QueryRow(ctx,
			`SELECT content FROM context_blocks WHERE scope = $1 AND title = 'Alpha' AND NOT is_archived`,
			scope).Scan(&content); err != nil {
			t.Fatal(err)
		}
		if content != "Erster Inhalt.\n" {
			t.Fatalf("content = %q, want the imported text unchanged", content)
		}
	})

	t.Run("finish_incomplete_missing_window", func(t *testing.T) {
		// A window size of 1 makes the two-block fixture a two-window import.
		tight := staticConfigStore{cfg: &config.Config{
			Query:  config.QueryConfig{RateLimitWrite: 0},
			Pool:   config.PoolConfig{DefaultBlockSensitivity: backends.SensInternal},
			Writes: config.WritesConfig{BatchMaxItems: 1, ConfirmTTL: 10 * time.Minute},
		}}
		small := buildPackStruct("fixture", 2, []pblock{
			{id: "gamma", category: "reference", title: "Gamma", body: "Dritter Inhalt."},
			{id: "delta", category: "reference", title: "Delta", body: "Vierter Inhalt."},
		})
		raw, _ := json.Marshal(packBeginBody(small.man, scope, "", false))
		req := httptest.NewRequest(http.MethodPost, "/api/pack/import/begin", strings.NewReader(string(raw))).WithContext(key)
		rec := httptest.NewRecorder()
		NewPackImportHandler(pool, tight).HandleBegin(rec, req)
		var resp map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &resp)
		if rec.Code != 200 {
			t.Fatalf("begin: code=%d resp=%v", rec.Code, resp)
		}
		if resp["windows"].(float64) != 2 {
			t.Fatalf("windows = %v, want 2", resp["windows"])
		}
		uuid := resp["pack_uuid"].(string)
		// One of two windows.
		body, _ := json.Marshal(map[string]any{
			"pack_uuid": uuid, "window": 0,
			"blocks": []map[string]string{{"file": small.man.Blocks[0].File, "content": small.files[small.man.Blocks[0].File]}},
		})
		req = httptest.NewRequest(http.MethodPost, "/api/pack/import/window", strings.NewReader(string(body))).WithContext(key)
		rec = httptest.NewRecorder()
		NewPackImportHandler(pool, tight).HandleWindow(rec, req)
		if rec.Code != 200 {
			t.Fatalf("window 0: code=%d body=%s", rec.Code, rec.Body.String())
		}
		body, _ = json.Marshal(map[string]any{"pack_uuid": uuid})
		req = httptest.NewRequest(http.MethodPost, "/api/pack/import/finish", strings.NewReader(string(body))).WithContext(key)
		rec = httptest.NewRecorder()
		NewPackImportHandler(pool, tight).HandleFinish(rec, req)
		resp = map[string]any{}
		_ = json.Unmarshal(rec.Body.Bytes(), &resp)
		if rec.Code != 200 || resp["state"] != "incomplete" {
			t.Fatalf("finish with a missing window: code=%d resp=%v, want 200 incomplete", rec.Code, resp)
		}
		if reason, _ := resp["reason"].(string); !strings.Contains(reason, "windows") {
			t.Fatalf("incomplete reason %q does not name the missing windows", reason)
		}
	})

	t.Run("foreign_identity", func(t *testing.T) {
		// Marked blocks of the same pack NAME under another pack_uuid: a pack
		// that was imported before under a different identity, or a row a
		// client could never have written. begin must refuse, not pick one.
		// Raw fixture by necessity: begin binds one pack_uuid per (scope,
		// name) and every import writer carries that identity, so a second
		// disagreeing uuid for a live pack name has no production writer —
		// exactly the corruption/race the 409 guards against.
		foreign := "11111111-1111-4111-8111-111111111111"
		if _, err := pool.Exec(ctx,
			`INSERT INTO context_blocks (category, title, content, scope, type_name, metadata)
			 VALUES ('reference', 'Foreign', 'fremder Inhalt', $1, 'pack',
			         jsonb_build_object('pack_name', 'fixture', 'pack_uuid', $2::text, 'pack_version', 1))`,
			scope, foreign); err != nil {
			t.Fatalf("seed foreign-identity block: %v", err)
		}
		code, resp := begin(key, packBeginBody(man, scope, "", false))
		if code != 409 || resp["code"] != "pack_identity_mismatch" {
			t.Fatalf("foreign identity: code=%d resp=%v, want 409 pack_identity_mismatch", code, resp)
		}
		if msg, _ := resp["error"].(string); !strings.Contains(msg, "adopt-new-identity") {
			t.Fatalf("refusal %q does not name the operator's way out", msg)
		}
	})
}

// fixturePackManifest is buildPack's manifest half, spelled as a field so the
// subtest above can read it without a second return value.
type fixturePack struct {
	man   packfmt.Manifest
	files map[string]string
}

func buildPackStruct(name string, version int, blocks []pblock) fixturePack {
	man, files := buildPack(name, version, blocks)
	return fixturePack{man: man, files: files}
}

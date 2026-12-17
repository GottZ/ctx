//go:build integration

// Fix round A1 — the import/remove findings of the 2026-12-16 reviews
//
//	TestPackImportRaisesDetectedSecrets_Integration public import with an AWS key in
//	                                           content or title ⇒ credentials,
//	                                           source pattern; re-import is
//	                                           unchanged against the raised level
//	TestPackPurgeRefusesChildOutsidePack_Integration a purge whose archived parent has
//	                                           a child outside (scope, pack_uuid)
//	                                           refuses and deletes nothing
//	TestPackPurgeDeletesArchivedRowsAndAudits_Integration a clean purge deletes the archived
//	                                           pack rows and writes the audit row
//	TestPackConcurrentFirstBeginsMintOnePackUUID_Integration two concurrent first begins of one
//	                                           pack mint exactly one pack_uuid
//	TestPackRefusalIsNoExistenceOracle_Integration a read-only key gets one answer for
//	                                           an existing and an unknown uuid
//	TestPackImportAllowsSlotMoveAcrossVersions_Integration N{a:T} → N+1{b:T} is not refused
//	                                           forever (old row archived in the
//	                                           window); N+2{a:T} comes back
//	TestPackImportRefusalsReportCountCodeFile_Integration every import refusal reason with
//	                                           count + code + file; refused ⇒
//	                                           finish incomplete
//	TestPackImportBudgetRefusesSecondBlock_Integration RateLimitWrite=1 with 2 blocks ⇒
//	                                           429 rate_limit and no rows written
package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/GottZ/ctx/internal/auth"
	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/packfmt"
	"github.com/GottZ/ctx/internal/store"
)

func packEntries(p packFixture) []struct{ file string } {
	raw, _ := json.Marshal(p.man)
	var head struct {
		Blocks []struct {
			File string `json:"file"`
		} `json:"blocks"`
	}
	if err := json.Unmarshal(raw, &head); err != nil {
		panic(err)
	}
	out := make([]struct{ file string }, 0, len(head.Blocks))
	for _, b := range head.Blocks {
		out = append(out, struct{ file string }{b.File})
	}
	return out
}

func TestPackImportRaisesDetectedSecrets_Integration(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	h := newPackHarness(t)

	t.Run("content_secret", func(t *testing.T) {
		scope, key := h.scopeFor(t, "secretcont")
		p := makePack("secretcont", 1, []pblock{
			{id: "alpha", category: "reference", title: "Content Secret",
				body: "Harmless prose. key: AKIAIOSFODNN7EXAMPLE"},
		})
		code, begin := h.begin(key, p.man, scope, "public", false, nil)
		if code != 200 {
			t.Fatalf("begin: code=%d resp=%v", code, begin)
		}
		uuid := begin["pack_uuid"].(string)
		code, win := h.window(key, uuid, p.files, packEntries(p))
		if code != 200 {
			t.Fatalf("window: code=%d resp=%v", code, win)
		}
		var sens, source, detKind string
		if err := h.pool.QueryRow(h.ctx,
			`SELECT sensitivity, sensitivity_source, metadata->'sensitivity_detector'->>'kind'
			   FROM context_blocks
			  WHERE scope = $1 AND NOT is_archived`,
			scope).Scan(&sens, &source, &detKind); err != nil {
			t.Fatalf("read block: %v", err)
		}
		if sens != "credentials" || source != "pattern" || detKind != "aws-key" {
			t.Fatalf("content secret stored %s/%s detector=%q, want credentials/pattern aws-key", sens, source, detKind)
		}
		// Re-import: the unchanged comparison uses the RAISED level/source, so
		// the same block is unchanged (not updated back to public/manual).
		code, begin2 := h.begin(key, p.man, scope, "public", false, nil)
		if code != 200 {
			t.Fatalf("re-begin: code=%d resp=%v", code, begin2)
		}
		code, win2 := h.window(key, uuid, p.files, packEntries(p))
		if code != 200 {
			t.Fatalf("re-window: code=%d resp=%v", code, win2)
		}
		res := win2["results"].([]any)[0].(map[string]any)
		if res["action"] != "unchanged" {
			t.Fatalf("re-import action = %v, want unchanged against the raised level", res["action"])
		}
	})

	t.Run("title_secret", func(t *testing.T) {
		scope, key := h.scopeFor(t, "secrettitle")
		p := makePack("secrettitle", 1, []pblock{
			{id: "alpha", category: "reference", title: "AKIAIOSFODNN7EXAMPLE", body: "Harmless body."},
		})
		code, begin := h.begin(key, p.man, scope, "public", false, nil)
		if code != 200 {
			t.Fatalf("begin: code=%d resp=%v", code, begin)
		}
		uuid := begin["pack_uuid"].(string)
		code, win := h.window(key, uuid, p.files, packEntries(p))
		if code != 200 {
			t.Fatalf("window: code=%d resp=%v", code, win)
		}
		var sens, source, detKind string
		if err := h.pool.QueryRow(h.ctx,
			`SELECT sensitivity, sensitivity_source, metadata->'sensitivity_detector'->>'kind'
			   FROM context_blocks
			  WHERE scope = $1 AND NOT is_archived`,
			scope).Scan(&sens, &source, &detKind); err != nil {
			t.Fatalf("read block: %v", err)
		}
		if sens != "credentials" || source != "pattern" || detKind != "aws-key" {
			t.Fatalf("title secret stored %s/%s detector=%q, want credentials/pattern aws-key", sens, source, detKind)
		}
	})
}

func TestPackPurgeRefusesChildOutsidePack_Integration(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	h := newPackHarness(t)
	scope, key := h.scopeFor(t, "purgechild")
	p := makePack("purgechild", 1, []pblock{
		{id: "a", category: "reference", title: "Purge A", body: "alpha body"},
		{id: "b", category: "reference", title: "Purge B", body: "beta body"},
	})
	code, begin, _, fin := h.importPack(key, scope, "credentials", p, packEntries(p))
	if code != 200 || fin["state"] != "complete" {
		t.Fatalf("import: code=%d begin=%v fin=%v", code, begin, fin)
	}
	uuid := begin["pack_uuid"].(string)
	// Archive the pack so --purge has rows to delete.
	code, resp := h.post(key, "pack/remove", map[string]any{"scope": scope, "pack_uuid": uuid})
	if code != 200 {
		t.Fatalf("remove: code=%d resp=%v", code, resp)
	}
	var parentID string
	if err := h.pool.QueryRow(h.ctx,
		`SELECT id::text FROM context_blocks WHERE scope=$1 AND metadata->>'pack_uuid'=$2 LIMIT 1`,
		scope, uuid).Scan(&parentID); err != nil {
		t.Fatal(err)
	}
	// A client block in ANOTHER scope with parent_id pointing at the archived
	// pack block: the FK cascade would delete it with the pack block.
	childScope := h.slug + ":client"
	var tenantID string
	if err := h.pool.QueryRow(h.ctx, `SELECT id::text FROM context_tenants WHERE slug=$1`, h.slug).Scan(&tenantID); err != nil {
		t.Fatal(err)
	}
	h.addScope(t, tenantID, childScope)
	// Raw fixture by necessity: the app never links a child to a pack parent
	// in another scope (PutBlockParent refuses a pack-marked parent and a
	// cross-scope link), yet exactly that pre-existing shape is what the
	// purge-closure guard must refuse before the FK cascade deletes the child.
	var childID string
	if err := h.pool.QueryRow(h.ctx,
		`INSERT INTO context_blocks
		   (category, title, content, scope, metadata, type_name, type_source,
		    sensitivity, sensitivity_source, parent_id)
		 VALUES ('reference', 'Client Child', 'client child body', $1, '{}'::jsonb, 'knowledge', 'manual',
		         'internal', 'manual', $2::uuid)
		 RETURNING id::text`,
		childScope, parentID).Scan(&childID); err != nil {
		t.Fatalf("seed client child: %v", err)
	}

	code, resp = h.post(key, "pack/remove", map[string]any{
		"scope": scope, "pack_uuid": uuid, "purge": true,
	})
	if code == 200 {
		t.Fatalf("purge with a child outside (scope, pack_uuid) succeeded: %v", resp)
	}
	if code != http.StatusConflict || resp["code"] != "pack_purge_blocked" {
		t.Fatalf("purge refusal code=%d code=%v resp=%v, want 409 pack_purge_blocked", code, resp["code"], resp)
	}
	// The refusal must stay neutral: it may not name the child block, its
	// scope or that a block outside (scope, pack_uuid) is what blocked it.
	if msg, _ := resp["error"].(string); strings.Contains(strings.ToLower(msg), "child") ||
		strings.Contains(strings.ToLower(msg), "outside") || strings.Contains(strings.ToLower(msg), "parent") {
		t.Fatalf("purge refusal text reveals the purge closure: %q", msg)
	}
	var childExists, packRows int
	if err := h.pool.QueryRow(h.ctx, `SELECT count(*)::int FROM context_blocks WHERE id=$1::uuid`, childID).Scan(&childExists); err != nil {
		t.Fatal(err)
	}
	if childExists != 1 {
		t.Fatalf("client child was deleted by the cascade (exists=%d)", childExists)
	}
	if err := h.pool.QueryRow(h.ctx,
		`SELECT count(*)::int FROM context_blocks WHERE scope=$1 AND metadata->>'pack_uuid'=$2`,
		scope, uuid).Scan(&packRows); err != nil {
		t.Fatal(err)
	}
	if packRows != 2 {
		t.Fatalf("refused purge changed pack rows: %d remain, want 2", packRows)
	}
}

func TestPackPurgeDeletesArchivedRowsAndAudits_Integration(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	h := newPackHarness(t)
	scope, key := h.scopeFor(t, "purgeaudit")
	p := makePack("purgeaudit", 1, []pblock{
		{id: "a", category: "reference", title: "Audit A", body: "alpha body"},
		{id: "b", category: "reference", title: "Audit B", body: "beta body"},
	})
	code, begin, _, fin := h.importPack(key, scope, "credentials", p, packEntries(p))
	if code != 200 || fin["state"] != "complete" {
		t.Fatalf("import: code=%d begin=%v fin=%v", code, begin, fin)
	}
	uuid := begin["pack_uuid"].(string)
	code, resp := h.post(key, "pack/remove", map[string]any{"scope": scope, "pack_uuid": uuid})
	if code != 200 {
		t.Fatalf("remove: code=%d resp=%v", code, resp)
	}
	code, resp = h.post(key, "pack/remove", map[string]any{
		"scope": scope, "pack_uuid": uuid, "purge": true,
	})
	if code != 200 {
		t.Fatalf("purge: code=%d resp=%v", code, resp)
	}
	if n, _ := resp["purged"].(float64); n != 2 {
		t.Fatalf("purged = %v, want 2", resp["purged"])
	}
	var remaining, audits int
	if err := h.pool.QueryRow(h.ctx,
		`SELECT count(*)::int FROM context_blocks WHERE scope=$1 AND metadata->>'pack_uuid'=$2`,
		scope, uuid).Scan(&remaining); err != nil {
		t.Fatal(err)
	}
	if remaining != 0 {
		t.Fatalf("rows after purge = %d, want 0", remaining)
	}
	if err := h.pool.QueryRow(h.ctx,
		`SELECT count(*)::int FROM context_settings_audit
		  WHERE entity_type = 'scope_purge' AND entity_key = $1 AND action = 'purge'
		    AND new_value->>'pack_uuid' = $2`,
		scope, uuid).Scan(&audits); err != nil {
		t.Fatal(err)
	}
	if audits != 1 {
		t.Fatalf("pack purge audit rows = %d, want 1", audits)
	}
}

func TestPackConcurrentFirstBeginsMintOnePackUUID_Integration(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	h := newPackHarness(t)

	for i := 0; i < 8; i++ {
		name := fmt.Sprintf("race%d", i)
		scope, key := h.scopeFor(t, name)
		v1 := makePack(name, 1, []pblock{{id: "a", category: "reference", title: "Alpha", body: "v1"}})
		v2 := makePack(name, 2, []pblock{{id: "a", category: "reference", title: "Alpha", body: "v2"}})

		var wg sync.WaitGroup
		start := make(chan struct{})
		type answer struct {
			code int
			resp map[string]any
		}
		out := make([]answer, 2)
		for j, man := range []any{v1.man, v2.man} {
			wg.Add(1)
			go func(j int, man any) {
				defer wg.Done()
				<-start
				code, resp := h.begin(key, man, scope, "internal", false, nil)
				out[j] = answer{code, resp}
			}(j, man)
		}
		close(start)
		wg.Wait()

		var rows int
		var rowUUID string
		if err := h.pool.QueryRow(h.ctx,
			`SELECT count(*)::int, COALESCE(min(pack_uuid::text), '') FROM pack_imports WHERE scope=$1`,
			scope).Scan(&rows, &rowUUID); err != nil {
			t.Fatal(err)
		}
		if rows != 1 {
			t.Fatalf("race %s: %d pack_imports rows for one pack, want exactly 1", name, rows)
		}
		for _, a := range out {
			if a.code == 200 {
				if got, _ := a.resp["pack_uuid"].(string); got != rowUUID {
					t.Fatalf("race %s: begin answered pack_uuid %q, row has %q", name, got, rowUUID)
				}
			} else if a.code != http.StatusConflict {
				t.Fatalf("race %s: begin code=%d resp=%v, want 200 or 409", name, a.code, a.resp)
			}
		}
	}
}

func TestPackRefusalIsNoExistenceOracle_Integration(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	h := newPackHarness(t)
	scope, writerKey := h.scopeFor(t, "gate")
	p := makePack("gate", 1, []pblock{{id: "a", category: "reference", title: "Alpha", body: "alpha"}})
	code, begin := h.begin(writerKey, p.man, scope, "internal", false, nil)
	if code != 200 {
		t.Fatalf("begin: code=%d resp=%v", code, begin)
	}
	uuid := begin["pack_uuid"].(string)

	// A key that may READ the pack scope but not write it. The read entitlement
	// makes the pack_uuid visible to it; the route must not turn that into an
	// existence/state oracle.
	_, plain, err := store.CreateApiKey(h.ctx, h.pool, "pack-reader", h.slug+":reader", []string{scope}, store.DefaultTenantID)
	if err != nil {
		t.Fatal(err)
	}
	ar, err := auth.Authenticate(h.ctx, h.pool, plain)
	if err != nil || !ar.IsValid {
		t.Fatalf("authenticate reader: %v", err)
	}
	readerKey := context.WithValue(h.ctx, authResultKey, ar)

	const unknown = "00000000-0000-4000-8000-000000000000"
	wCode1, wResp1 := h.window(readerKey, uuid, p.files, packEntries(p))
	wCode2, wResp2 := h.window(readerKey, unknown, p.files, packEntries(p))
	if wCode1 != http.StatusForbidden || wCode1 != wCode2 || wResp1["code"] != "scope_denied" || wResp1["error"] != wResp2["error"] {
		t.Fatalf("window oracle: existing=%d/%v unknown=%d/%v, want identical 403 scope_denied", wCode1, wResp1, wCode2, wResp2)
	}
	fCode1, fResp1 := h.post(readerKey, "pack/import/finish", map[string]any{"pack_uuid": uuid})
	fCode2, fResp2 := h.post(readerKey, "pack/import/finish", map[string]any{"pack_uuid": unknown})
	if fCode1 != http.StatusForbidden || fCode1 != fCode2 || fResp1["code"] != "scope_denied" || fResp1["error"] != fResp2["error"] {
		t.Fatalf("finish oracle: existing=%d/%v unknown=%d/%v, want identical 403 scope_denied", fCode1, fResp1, fCode2, fResp2)
	}
}

func TestPackImportAllowsSlotMoveAcrossVersions_Integration(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	h := newPackHarness(t)
	scope, key := h.scopeFor(t, "slotmove")

	v1 := makePack("slotmove", 1, []pblock{
		{id: "a", category: "reference", title: "Slot Title", body: "N body"},
	})
	code, begin1, win1, fin1 := h.importPack(key, scope, "internal", v1, packEntries(v1))
	if code != 200 || fin1["state"] != "complete" {
		t.Fatalf("v1: code=%d begin=%v win=%v fin=%v", code, begin1, win1, fin1)
	}
	uuid := begin1["pack_uuid"].(string)

	// N+1 replaces pack_id a at the same slot with pack_id b: the live row of
	// the same pack_uuid under another pack_id is archived in the window, not
	// refused forever.
	v2 := makePack("slotmove", 2, []pblock{
		{id: "b", category: "reference", title: "Slot Title", body: "N+1 body"},
	})
	code, begin2 := h.begin(key, v2.man, scope, "internal", false, nil)
	if code != 200 || begin2["pack_uuid"] != uuid {
		t.Fatalf("v2 begin: code=%d resp=%v", code, begin2)
	}
	code, win2 := h.window(key, uuid, v2.files, packEntries(v2))
	if code != 200 {
		t.Fatalf("v2 window: code=%d resp=%v", code, win2)
	}
	a2 := actionsByID(win2)
	if got := a2["b"]["action"]; got != "created" {
		t.Fatalf("v2 block b action=%v, want created (not refused)", got)
	}
	code, fin2 := h.post(key, "pack/import/finish", map[string]any{"pack_uuid": uuid})
	if code != 200 || fin2["state"] != "complete" {
		t.Fatalf("v2 finish: code=%d resp=%v, want complete", code, fin2)
	}
	var aArchived, bLive bool
	if err := h.pool.QueryRow(h.ctx,
		`SELECT is_archived FROM context_blocks WHERE scope=$1 AND metadata->>'pack_id'='a'`, scope).Scan(&aArchived); err != nil {
		t.Fatal(err)
	}
	if err := h.pool.QueryRow(h.ctx,
		`SELECT NOT is_archived FROM context_blocks WHERE scope=$1 AND metadata->>'pack_id'='b'`, scope).Scan(&bLive); err != nil {
		t.Fatal(err)
	}
	if !aArchived || !bLive {
		t.Fatalf("slot move: a archived=%v (want true), b live=%v (want true)", aArchived, bLive)
	}

	// N+2 brings pack_id a back at the same slot: reactivated on its row, b
	// archived in the window.
	v3 := makePack("slotmove", 3, []pblock{
		{id: "a", category: "reference", title: "Slot Title", body: "N+2 body"},
	})
	code, begin3 := h.begin(key, v3.man, scope, "internal", false, nil)
	if code != 200 || begin3["pack_uuid"] != uuid {
		t.Fatalf("v3 begin: code=%d resp=%v", code, begin3)
	}
	code, win3 := h.window(key, uuid, v3.files, packEntries(v3))
	if code != 200 {
		t.Fatalf("v3 window: code=%d resp=%v", code, win3)
	}
	if got := actionsByID(win3)["a"]["action"]; got != "reactivated" {
		t.Fatalf("v3 block a action=%v, want reactivated", got)
	}
	code, fin3 := h.post(key, "pack/import/finish", map[string]any{"pack_uuid": uuid})
	if code != 200 || fin3["state"] != "complete" {
		t.Fatalf("v3 finish: code=%d resp=%v, want complete", code, fin3)
	}
}

func TestPackImportRefusalsReportCountCodeFile_Integration(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	h := newPackHarness(t)
	scope, key := h.scopeFor(t, "refusals")
	p := makePack("refusals", 1, []pblock{
		{id: "client", category: "reference", title: "Client Slot", body: "client block body"},
		{id: "foreign", category: "reference", title: "Foreign Slot", body: "foreign block body"},
		{id: "archived", category: "reference", title: "Archived Slot", body: "archived block body"},
		{id: "dup", category: "reference", title: "Dup Two", body: "duplicate identity body"},
	})
	code, begin := h.begin(key, p.man, scope, "internal", false, nil)
	if code != 200 {
		t.Fatalf("begin: code=%d resp=%v", code, begin)
	}
	uuid := begin["pack_uuid"].(string)
	external := store.SensitivityWrite{Value: backends.SensInternal, Manual: true}

	// 1. live unmarked block on the slot ⇒ identity_claimed_by_client
	if _, err := store.UpsertBlock(h.ctx, h.pool, "reference", "Client Slot", "client old body", nil, nil, scope, true,
		external, "knowledge"); err != nil {
		t.Fatalf("seed client slot: %v", err)
	}
	// 2. live marked block of another pack on the slot ⇒
	// identity_owned_by_another_pack. A second real import under another pack
	// name in the same scope (the store-level begin, since the handler's scope
	// convention binds one pack name to the scope suffix).
	foreignSHA := strings.Repeat("f", 64)
	foreignEntries := []packfmt.ManifestEntry{{File: "blocks/0001-x.md", SHA256: foreignSHA}}
	foreignBegin, err := store.BeginPackImport(h.ctx, h.pool, store.PackBeginInput{
		Scope: scope, Name: "other", Version: 1, ManifestSHA256: "foreign-manifest",
		Manifest: foreignEntries, WindowsTotal: 1, BlocksExpected: 1, Sensitivity: "internal",
	})
	if err != nil || foreignBegin.Refusal != nil || foreignBegin.UUID == "" {
		t.Fatalf("begin foreign pack: %+v err=%v", foreignBegin, err)
	}
	if res, err := store.ImportBlocks(h.ctx, h.pool,
		store.PackMark{Name: "other", UUID: foreignBegin.UUID, Version: 1, ManifestSHA256: "foreign-manifest"},
		external,
		[]store.ImportBlock{{
			File: foreignEntries[0].File, SHA256: foreignSHA, PackID: "x",
			Category: "reference", Title: "Foreign Slot", Content: "foreign old body", Scope: scope,
		}}, foreignEntries, nil); err != nil || len(res) != 1 || res[0].Action != store.ImportCreated {
		t.Fatalf("import foreign pack: results=%+v err=%v", res, err)
	}
	// 3. archived row without a mark on the slot ⇒ identity_claimed_by_archived
	archivedID, err := store.UpsertBlock(h.ctx, h.pool, "reference", "Archived Slot", "archived old body", nil, nil, scope, true,
		external, "knowledge")
	if err != nil {
		t.Fatalf("seed archived slot: %v", err)
	}
	if _, err := store.DeleteBlock(h.ctx, h.pool, archivedID.ID, []string{scope}); err != nil {
		t.Fatalf("archive slot block: %v", err)
	}
	// 4. two live rows of THIS pack_uuid under the same pack_id on different
	// slots: the identity lookup picks the newest one, the target slot carries
	// the other ⇒ identity_claimed_by_another_block. Raw fixture by
	// necessity: ImportBlocks updates the one (pack_uuid, pack_id) row instead
	// of creating a second, so this duplicate has no production writer — the
	// shape the ambiguity guard defends against.
	var dupTwo string
	if err := h.pool.QueryRow(h.ctx,
		`INSERT INTO context_blocks
		   (category, title, content, scope, metadata, type_name, type_source)
		 VALUES ('reference', 'Dup Two', 'dup two body', $1,
		         jsonb_build_object('pack_name', 'refusals', 'pack_uuid', $2::text, 'pack_version', 1,
		                            'pack_id', 'dup', 'pack_sha256', 'dup-hash', 'pack_manifest_sha256', 'm'),
		         'pack', 'manual')
		 RETURNING id::text`,
		scope, uuid).Scan(&dupTwo); err != nil {
		t.Fatalf("seed dup two: %v", err)
	}
	// The identity lookup orders by updated_at DESC; no API exposes updated_at,
	// so the older duplicate is backdated directly.
	if _, err := h.pool.Exec(h.ctx, `UPDATE context_blocks SET updated_at = now() - interval '1 hour' WHERE id=$1::uuid`, dupTwo); err != nil {
		t.Fatal(err)
	}
	if _, err := h.pool.Exec(h.ctx,
		`INSERT INTO context_blocks
		   (category, title, content, scope, metadata, type_name, type_source)
		 VALUES ('reference', 'Dup One', 'dup one body', $1,
		         jsonb_build_object('pack_name', 'refusals', 'pack_uuid', $2::text, 'pack_version', 1,
		                            'pack_id', 'dup', 'pack_sha256', 'dup-hash', 'pack_manifest_sha256', 'm'),
		         'pack', 'manual')`,
		scope, uuid); err != nil {
		t.Fatalf("seed dup one: %v", err)
	}

	code, win := h.window(key, uuid, p.files, packEntries(p))
	if code != 200 {
		t.Fatalf("window: code=%d resp=%v", code, win)
	}
	results, _ := win["results"].([]any)
	if len(results) != 4 {
		t.Fatalf("window results = %d, want 4", len(results))
	}
	want := map[string]string{
		"blocks/0001-client.md":   "identity_claimed_by_client",
		"blocks/0002-foreign.md":  "identity_owned_by_another_pack",
		"blocks/0003-archived.md": "identity_claimed_by_archived",
		"blocks/0004-dup.md":      "identity_claimed_by_another_block",
	}
	byFile := map[string]map[string]any{}
	for _, r := range results {
		m := r.(map[string]any)
		file, _ := m["file"].(string)
		byFile[file] = m
	}
	for file, reason := range want {
		m, ok := byFile[file]
		if !ok {
			t.Fatalf("no result for %s in %v", file, results)
		}
		if m["action"] != "refused" || m["reason"] != reason {
			t.Fatalf("%s: action=%v reason=%v, want refused/%s", file, m["action"], m["reason"], reason)
		}
	}

	// refused ⇒ finish incomplete (never complete on a refused block)
	code, fin := h.post(key, "pack/import/finish", map[string]any{"pack_uuid": uuid})
	if code != 200 || fin["state"] != "incomplete" {
		t.Fatalf("finish after refusals: code=%d resp=%v, want 200 incomplete", code, fin)
	}
	if n, _ := fin["blocks_present"].(float64); n != 0 {
		t.Fatalf("blocks_present = %v, want 0", fin["blocks_present"])
	}
	if n, _ := fin["blocks_expected"].(float64); n != 4 {
		t.Fatalf("blocks_expected = %v, want 4", fin["blocks_expected"])
	}
	if reason, _ := fin["reason"].(string); !strings.Contains(reason, "refused") {
		t.Fatalf("incomplete reason = %q, want it to name refused blocks", reason)
	}
}

func TestPackImportBudgetRefusesSecondBlock_Integration(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	h := newPackHarness(t)
	h.cfg.cfg.Query.RateLimitWrite = 1
	scope, key := h.scopeFor(t, "budget")
	p := makePack("budget", 1, []pblock{
		{id: "a", category: "reference", title: "Budget A", body: "alpha body"},
		{id: "b", category: "reference", title: "Budget B", body: "beta body"},
	})
	code, begin := h.begin(key, p.man, scope, "internal", false, nil)
	if code != 200 {
		t.Fatalf("begin: code=%d resp=%v", code, begin)
	}
	uuid := begin["pack_uuid"].(string)
	code, win := h.window(key, uuid, p.files, packEntries(p))
	if code != http.StatusTooManyRequests || win["code"] != "rate_limit" {
		t.Fatalf("window over budget: code=%d resp=%v, want 429 rate_limit", code, win)
	}
	var rows int
	if err := h.pool.QueryRow(h.ctx,
		`SELECT count(*)::int FROM context_blocks WHERE scope=$1 AND metadata->>'pack_uuid'=$2`,
		scope, uuid).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 0 {
		t.Fatalf("429 window wrote %d rows, want 0", rows)
	}
}

// TestPackImportRefusesSecondManifestForVersion_Integration: a second manifest under an already
// accepted version answers 409 version_immutable (test gap).
func TestPackImportRefusesSecondManifestForVersion_Integration(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	h := newPackHarness(t)
	scope, key := h.scopeFor(t, "verimm")
	v1 := makePack("verimm", 1, []pblock{
		{id: "a", category: "reference", title: "Ver Title", body: "first body"},
	})
	code, begin := h.begin(key, v1.man, scope, "internal", false, nil)
	if code != 200 {
		t.Fatalf("begin v1: code=%d resp=%v", code, begin)
	}
	uuid := begin["pack_uuid"].(string)
	code, win := h.window(key, uuid, v1.files, packEntries(v1))
	if code != 200 {
		t.Fatalf("window v1: code=%d resp=%v", code, win)
	}
	// Same version 1, different content ⇒ a different manifest_sha256.
	v1b := makePack("verimm", 1, []pblock{
		{id: "a", category: "reference", title: "Ver Title", body: "second body"},
	})
	code, resp := h.begin(key, v1b.man, scope, "internal", false, nil)
	if code != http.StatusConflict || resp["code"] != "version_immutable" {
		t.Fatalf("re-begin same version with other manifest: code=%d resp=%v, want 409 version_immutable", code, resp)
	}
	if n, _ := resp["error"].(string); !strings.Contains(n, "immutable") {
		t.Fatalf("version_immutable error message = %q, want it to name immutability", n)
	}
}

// TestPackFinishIsBoundToImportState_Integration: finish's complete UPDATE is bound to
// manifest_sha256/pack_version/windows_done. A concurrent begin N+2 between
// the handler's read and the finish call resets the row; the stale finish
// (N+1 values) must answer ErrPackImportState and leave the row open at N+2 —
// it must never complete the N+2 row with N+1 hashes. No race hook exists for
// the handler path, so the stale read is passed directly to the store call
// (honest limit of this test).
func TestPackFinishIsBoundToImportState_Integration(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	h := newPackHarness(t)
	scope, key := h.scopeFor(t, "finbind")
	v1 := makePack("finbind", 1, []pblock{
		{id: "a", category: "reference", title: "Bind A", body: "v1 body"},
	})
	code, begin1 := h.begin(key, v1.man, scope, "internal", false, nil)
	if code != 200 {
		t.Fatalf("begin v1: code=%d resp=%v", code, begin1)
	}
	uuid := begin1["pack_uuid"].(string)
	code, win := h.window(key, uuid, v1.files, packEntries(v1))
	if code != 200 {
		t.Fatalf("window v1: code=%d resp=%v", code, win)
	}
	// The handler reads the import here (N+1, windows_done=1, present=1).
	imp, found, err := store.LoadPackImport(h.ctx, h.pool, uuid)
	if err != nil || !found {
		t.Fatalf("load N+1: found=%v err=%v", found, err)
	}
	// Between that read and the finish call, a begin N+2 resets the row.
	v2 := makePack("finbind", 2, []pblock{
		{id: "a", category: "reference", title: "Bind A", body: "v2 body"},
	})
	code, begin2 := h.begin(key, v2.man, scope, "internal", false, nil)
	if code != 200 || begin2["pack_uuid"] != uuid {
		t.Fatalf("begin v2: code=%d resp=%v, want same uuid", code, begin2)
	}
	// Stale finish with N+1 values must be refused.
	_, err = store.FinishPackImport(h.ctx, h.pool, store.PackFinishInput{
		UUID: imp.UUID, Scope: imp.Scope,
		ManifestSHA256: imp.ManifestSHA256, Version: imp.Version,
		WindowsDone: imp.WindowsDone,
	})
	if !errors.Is(err, store.ErrPackImportState) {
		t.Fatalf("stale finish err=%v, want store.ErrPackImportState", err)
	}
	var state string
	var version int
	if err := h.pool.QueryRow(h.ctx,
		`SELECT state, pack_version FROM pack_imports WHERE pack_uuid=$1::uuid`, uuid,
	).Scan(&state, &version); err != nil {
		t.Fatal(err)
	}
	if state != "open" || version != 2 {
		t.Fatalf("after stale finish state=%q version=%d, want open/2 (never complete with N+1 hashes)", state, version)
	}
}

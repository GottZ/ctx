//go:build integration

// Pack import integration tests for window slot moves, stale detector levels,
// pack-marked id reads and refusals:
//
//	TestPackImportSwapsSlotsWithinWindow_Integration swap and chain of two pack blocks
//	                                            inside ONE window: updated ×2,
//	                                            two live rows, finish complete
//	TestPackImportRetainsRaisedLevelWithoutDetectorHit_Integration a detector-raised row keeps its
//	                                            level when N+1 no longer hits and
//	                                            drops the stale metadata marker
//	TestPackMarkedBlockIDsFailClosed_Integration packMarkedIDs marks the marked
//	                                            rows and frames every row when
//	                                            the read fails (fail-closed)
//	TestPackRefusedBlockLeavesFinishIncomplete_Integration a refusal in N+1 leaves finish
//	                                            incomplete and archives nothing
package handler

import (
	"context"
	"strings"
	"testing"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/packfmt"
	"github.com/GottZ/ctx/internal/rrf"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

func TestPackImportSwapsSlotsWithinWindow_Integration(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	h := newPackHarness(t)

	cases := []struct {
		name string
		v1   []pblock
		v2   []pblock
		want map[string]string
	}{
		{
			name: "swap",
			v1: []pblock{
				{id: "a", category: "reference", title: "Alpha", body: "alpha v1"},
				{id: "b", category: "reference", title: "Beta", body: "beta v1"},
			},
			v2: []pblock{
				{id: "a", category: "reference", title: "Beta", body: "alpha v2"},
				{id: "b", category: "reference", title: "Alpha", body: "beta v2"},
			},
			want: map[string]string{"a": "Beta", "b": "Alpha"},
		},
		{
			name: "chain",
			v1: []pblock{
				{id: "a", category: "reference", title: "Alpha", body: "alpha v1"},
				{id: "b", category: "reference", title: "Beta", body: "beta v1"},
			},
			v2: []pblock{
				{id: "a", category: "reference", title: "Beta", body: "alpha v2"},
				{id: "b", category: "reference", title: "Gamma", body: "beta v2"},
			},
			want: map[string]string{"a": "Beta", "b": "Gamma"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			scope, key := h.scopeFor(t, tc.name)

			v1 := makePack(tc.name, 1, tc.v1)
			code, begin1 := h.begin(key, v1.man, scope, "internal", false, nil)
			if code != 200 {
				t.Fatalf("v1 begin: code=%d resp=%v", code, begin1)
			}
			uuid := begin1["pack_uuid"].(string)
			code, win1 := h.window(key, uuid, v1.files, packEntries(v1))
			if code != 200 {
				t.Fatalf("v1 window: code=%d resp=%v", code, win1)
			}
			code, fin1 := h.post(key, "pack/import/finish", map[string]any{"pack_uuid": uuid})
			if code != 200 || fin1["state"] != "complete" {
				t.Fatalf("v1 finish: code=%d resp=%v", code, fin1)
			}

			v2 := makePack(tc.name, 2, tc.v2)
			code, begin2 := h.begin(key, v2.man, scope, "internal", false, nil)
			if code != 200 || begin2["pack_uuid"] != uuid {
				t.Fatalf("v2 begin: code=%d resp=%v, want uuid %s", code, begin2, uuid)
			}
			code, win2 := h.window(key, uuid, v2.files, packEntries(v2))
			if code != 200 {
				t.Fatalf("v2 window: code=%d resp=%v, want 200 (slot swap/chain must not fail)", code, win2)
			}
			actions := actionsByID(win2)
			for id := range tc.want {
				a, ok := actions[id]
				if !ok {
					t.Fatalf("v2 window has no result for %s: %v", id, win2)
				}
				if a["action"] != "updated" {
					t.Errorf("%s: action = %v, want updated (resp=%v)", id, a["action"], a)
				}
			}
			code, fin2 := h.post(key, "pack/import/finish", map[string]any{"pack_uuid": uuid})
			if code != 200 || fin2["state"] != "complete" {
				t.Fatalf("v2 finish: code=%d resp=%v, want 200 complete", code, fin2)
			}
			if n, _ := fin2["blocks_archived"].(float64); n != 0 {
				t.Errorf("v2 finish archived %v blocks, want 0", n)
			}

			rows, err := h.pool.Query(h.ctx,
				`SELECT metadata->>'pack_id', title FROM context_blocks
				  WHERE scope = $1 AND NOT is_archived AND metadata->>'pack_uuid' = $2`,
				scope, uuid)
			if err != nil {
				t.Fatal(err)
			}
			defer rows.Close()
			got := map[string]string{}
			for rows.Next() {
				var id, title string
				if err := rows.Scan(&id, &title); err != nil {
					t.Fatal(err)
				}
				got[id] = title
			}
			if err := rows.Err(); err != nil {
				t.Fatal(err)
			}
			if len(got) != 2 {
				t.Fatalf("live pack rows = %d (%v), want 2", len(got), got)
			}
			for id, want := range tc.want {
				if got[id] != want {
					t.Errorf("live title of %s = %q, want %q", id, got[id], want)
				}
			}
		})
	}
}

func TestPackImportRetainsRaisedLevelWithoutDetectorHit_Integration(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	h := newPackHarness(t)
	scope, key := h.scopeFor(t, "staledet")

	v1 := makePack("staledet", 1, []pblock{
		{id: "alpha", category: "reference", title: "Stale Detector",
			body: "deploy uses AKIAZZZZZZZZZZZZZZZZ for upload"},
	})
	code, begin1 := h.begin(key, v1.man, scope, "public", false, nil)
	if code != 200 {
		t.Fatalf("v1 begin: code=%d resp=%v", code, begin1)
	}
	uuid := begin1["pack_uuid"].(string)
	code, win1 := h.window(key, uuid, v1.files, packEntries(v1))
	if code != 200 {
		t.Fatalf("v1 window: code=%d resp=%v", code, win1)
	}
	if a := actionsByID(win1)["alpha"]; a["action"] != "created" {
		t.Fatalf("v1 action = %v, want created", a["action"])
	}
	var sens, source, detKind string
	if err := h.pool.QueryRow(h.ctx,
		`SELECT sensitivity, sensitivity_source, metadata->'sensitivity_detector'->>'kind'
		   FROM context_blocks WHERE scope = $1 AND NOT is_archived`, scope).Scan(&sens, &source, &detKind); err != nil {
		t.Fatalf("read v1 row: %v", err)
	}
	if sens != "credentials" || source != "pattern" || detKind != "aws-key" {
		t.Fatalf("v1 stored %s/%s detector=%q, want credentials/pattern aws-key", sens, source, detKind)
	}
	code, fin1 := h.post(key, "pack/import/finish", map[string]any{"pack_uuid": uuid})
	if code != 200 || fin1["state"] != "complete" {
		t.Fatalf("v1 finish: code=%d resp=%v", code, fin1)
	}

	// N+1 removes the secret: the detector finds nothing, but the row was
	// raised by the detector and the normal write path never lowers it. The
	// stale detector marker must disappear with the hit.
	v2 := makePack("staledet", 2, []pblock{
		{id: "alpha", category: "reference", title: "Stale Detector",
			body: "deploy no longer includes a key"},
	})
	code, begin2 := h.begin(key, v2.man, scope, "public", false, nil)
	if code != 200 {
		t.Fatalf("v2 begin: code=%d resp=%v", code, begin2)
	}
	code, win2 := h.window(key, uuid, v2.files, packEntries(v2))
	if code != 200 {
		t.Fatalf("v2 window: code=%d resp=%v", code, win2)
	}
	if a := actionsByID(win2)["alpha"]; a["action"] != "updated" {
		t.Fatalf("v2 action = %v, want updated", a["action"])
	}
	var detPresent bool
	if err := h.pool.QueryRow(h.ctx,
		`SELECT sensitivity, sensitivity_source, metadata ? 'sensitivity_detector'
		   FROM context_blocks WHERE scope = $1 AND NOT is_archived`, scope).Scan(&sens, &source, &detPresent); err != nil {
		t.Fatalf("read v2 row: %v", err)
	}
	if sens != "credentials" || source != "pattern" {
		t.Errorf("v2 stored %s/%s, want credentials/pattern (a detector raise is never lowered)", sens, source)
	}
	if detPresent {
		t.Errorf("v2 row still carries stale metadata.sensitivity_detector after the detector found nothing")
	}
	code, fin2 := h.post(key, "pack/import/finish", map[string]any{"pack_uuid": uuid})
	if code != 200 || fin2["state"] != "complete" {
		t.Fatalf("v2 finish: code=%d resp=%v", code, fin2)
	}

	// Re-importing N+1 is unchanged against the kept level and the cleaned
	// metadata (no perpetual rewrite).
	code, begin3 := h.begin(key, v2.man, scope, "public", false, nil)
	if code != 200 {
		t.Fatalf("v2 re-begin: code=%d resp=%v", code, begin3)
	}
	code, win3 := h.window(key, uuid, v2.files, packEntries(v2))
	if code != 200 {
		t.Fatalf("v2 re-window: code=%d resp=%v", code, win3)
	}
	if a := actionsByID(win3)["alpha"]; a["action"] != "unchanged" {
		t.Errorf("v2 re-import action = %v, want unchanged", a["action"])
	}
}

func TestPackMarkedBlockIDsFailClosed_Integration(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	const scope = "acme:fixture"
	contentSHA := strings.Repeat("a", 64)
	entries := []packfmt.ManifestEntry{{File: "blocks/0001-marked.md", SHA256: contentSHA}}
	begin, err := store.BeginPackImport(ctx, pool, store.PackBeginInput{
		Scope: scope, Name: "fixture", Version: 1, ManifestSHA256: "manifest-fixture",
		Manifest: entries, WindowsTotal: 1, BlocksExpected: 1, Sensitivity: "public",
	})
	if err != nil || begin.Refusal != nil || begin.UUID == "" {
		t.Fatalf("begin marked fixture: %+v err=%v", begin, err)
	}
	res, err := store.ImportBlocks(ctx, pool,
		store.PackMark{Name: "fixture", UUID: begin.UUID, Version: 1, ManifestSHA256: "manifest-fixture"},
		store.SensitivityWrite{Value: backends.SensPublic, Manual: true},
		[]store.ImportBlock{{
			File: entries[0].File, SHA256: contentSHA, PackID: "marked",
			Category: "reference", Title: "marked", Content: "body", Scope: scope,
		}}, entries, nil)
	if err != nil || len(res) != 1 || res[0].Action != store.ImportCreated || res[0].Block == nil {
		t.Fatalf("import marked fixture: results=%+v err=%v", res, err)
	}
	packID := res[0].Block.ID
	plain, err := store.UpsertBlock(ctx, pool, "reference", "plain", "body", nil, nil, scope, true,
		store.SensitivityWrite{}, "knowledge")
	if err != nil {
		t.Fatalf("seed plain block: %v", err)
	}
	plainID := plain.ID
	qh := &QueryHandler{pool: pool}
	results := []rrf.SearchResult{{ID: packID}, {ID: plainID}}

	marked := qh.packMarkedIDs(ctx, results, "marked-ok")
	if len(marked) != 1 || !marked[packID] || marked[plainID] {
		t.Fatalf("packMarkedIDs = %v, want only %s marked", marked, packID)
	}

	// A read fault must fail CLOSED: every id is framed, never silently
	// unframed. Closing the pool makes the query fail without a DB fault.
	pool.Close()
	all := qh.packMarkedIDs(ctx, results, "marked-error")
	if len(all) != len(results) {
		t.Fatalf("packMarkedIDs on read error = %v, want every one of %d ids framed", all, len(results))
	}
	for _, r := range results {
		if !all[r.ID] {
			t.Errorf("packMarkedIDs on read error left %s unframed: %v", r.ID, all)
		}
	}
}

func TestPackRefusedBlockLeavesFinishIncomplete_Integration(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	h := newPackHarness(t)
	scope, key := h.scopeFor(t, "incomplete")

	v1 := makePack("incomplete", 1, []pblock{
		{id: "a", category: "reference", title: "Alpha", body: "alpha v1"},
		{id: "b", category: "reference", title: "Beta", body: "beta v1"},
	})
	code, begin1 := h.begin(key, v1.man, scope, "internal", false, nil)
	if code != 200 {
		t.Fatalf("v1 begin: code=%d resp=%v", code, begin1)
	}
	uuid := begin1["pack_uuid"].(string)
	code, win1 := h.window(key, uuid, v1.files, packEntries(v1))
	if code != 200 {
		t.Fatalf("v1 window: code=%d resp=%v", code, win1)
	}
	code, fin1 := h.post(key, "pack/import/finish", map[string]any{"pack_uuid": uuid})
	if code != 200 || fin1["state"] != "complete" {
		t.Fatalf("v1 finish: code=%d resp=%v", code, fin1)
	}

	// A live client block occupies the slot N+1's new block c wants: c is
	// refused. b is absent from N+1 and must survive while finish is
	// incomplete.
	if _, err := store.UpsertBlock(h.ctx, h.pool, "reference", "Claimed", "client body", nil, nil, scope, true,
		store.SensitivityWrite{}, "knowledge"); err != nil {
		t.Fatalf("seed client block: %v", err)
	}

	v2 := makePack("incomplete", 2, []pblock{
		{id: "a", category: "reference", title: "Alpha", body: "alpha v2"},
		{id: "c", category: "reference", title: "Claimed", body: "claimed v2"},
	})
	code, begin2 := h.begin(key, v2.man, scope, "internal", false, nil)
	if code != 200 || begin2["pack_uuid"] != uuid {
		t.Fatalf("v2 begin: code=%d resp=%v", code, begin2)
	}
	code, win2 := h.window(key, uuid, v2.files, packEntries(v2))
	if code != 200 {
		t.Fatalf("v2 window: code=%d resp=%v", code, win2)
	}
	actions := actionsByID(win2)
	if a := actions["c"]; a["action"] != "refused" || a["reason"] != "identity_claimed_by_client" {
		t.Fatalf("c action = %v reason = %v, want refused identity_claimed_by_client", a["action"], a["reason"])
	}
	if a := actions["a"]; a["action"] != "updated" {
		t.Fatalf("a action = %v, want updated", a["action"])
	}
	code, fin2 := h.post(key, "pack/import/finish", map[string]any{"pack_uuid": uuid})
	if code != 200 || fin2["state"] != "incomplete" {
		t.Fatalf("v2 finish: code=%d resp=%v, want 200 incomplete", code, fin2)
	}
	if n, _ := fin2["blocks_archived"].(float64); n != 0 {
		t.Errorf("incomplete finish archived %v blocks, want 0", n)
	}

	// b (present in N, absent from N+1) is still live; no row was archived.
	var bArchived bool
	if err := h.pool.QueryRow(h.ctx,
		`SELECT is_archived FROM context_blocks
		  WHERE scope = $1 AND metadata->>'pack_uuid' = $2 AND metadata->>'pack_id' = 'b'`,
		scope, uuid).Scan(&bArchived); err != nil {
		t.Fatalf("read b: %v", err)
	}
	if bArchived {
		t.Errorf("block b of N was archived by an incomplete finish")
	}
	// c was refused, so no live pack row of pack_id c exists.
	var cCount int
	if err := h.pool.QueryRow(h.ctx,
		`SELECT count(*)::int FROM context_blocks
		  WHERE scope = $1 AND NOT is_archived AND metadata ? 'pack_name' AND metadata->>'pack_id' = 'c'`,
		scope).Scan(&cCount); err != nil {
		t.Fatalf("count c: %v", err)
	}
	if cCount != 0 {
		t.Errorf("refused block c wrote %d live pack rows, want 0", cCount)
	}
}

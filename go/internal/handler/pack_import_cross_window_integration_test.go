//go:build integration

// Pack import integration tests for swaps across windows and identity adoption:
//
//	TestPackImportSwapsTitlesAcrossWindows_Integration swap over two windows in
//	                                              both orders, a chain over
//	                                              three windows, abort/resume
//	                                              after window 1, and a peer
//	                                              whose own window is already
//	                                              done (must refuse, never
//	                                              silently archive)
//	TestPackAdoptNewIdentityRefusesUnambiguous_Integration adopt_new_identity on an
//	                                              unambiguous identity is a
//	                                              clear 422, not a silent
//	                                              no-op
package handler

import (
	"context"
	"strings"
	"testing"
)

// r3Window sends one manifest subset as window idx. Indexes are positions in
// the fixture manifest (buildPack appends blocks in the given order).
func r3Window(t *testing.T, h *packHarness, key context.Context, uuid string, idx int,
	p packFixture, blockIndexes ...int,
) (int, map[string]any) {
	t.Helper()
	entries := packEntries(p)
	blocks := make([]map[string]string, 0, len(blockIndexes))
	for _, i := range blockIndexes {
		if i < 0 || i >= len(entries) {
			t.Fatalf("block index %d out of range (%d entries)", i, len(entries))
		}
		f := entries[i].file
		blocks = append(blocks, map[string]string{"file": f, "content": p.files[f]})
	}
	return h.post(key, "pack/import/window", map[string]any{
		"pack_uuid": uuid, "window": idx, "blocks": blocks,
	})
}

// r3ImportV1 imports a one-window fixture and returns its pack_uuid.
func r3ImportV1(t *testing.T, h *packHarness, key context.Context, scope, name string, blocks []pblock) (packFixture, string) {
	t.Helper()
	v1 := makePack(name, 1, blocks)
	entries := packEntries(v1)
	code, begin, win, fin := h.importPack(key, scope, "internal", v1, entries)
	if code != 200 || fin["state"] != "complete" {
		t.Fatalf("v1 import: code=%d begin=%v win=%v fin=%v", code, begin, win, fin)
	}
	return v1, begin["pack_uuid"].(string)
}

func r3LiveTitles(t *testing.T, h *packHarness, scope, uuid string) map[string]string {
	t.Helper()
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
	return got
}

func r3RowCounts(t *testing.T, h *packHarness, scope, uuid string) (live, archived int) {
	t.Helper()
	if err := h.pool.QueryRow(h.ctx,
		`SELECT count(*) FILTER (WHERE NOT is_archived)::int,
		        count(*) FILTER (WHERE is_archived)::int
		   FROM context_blocks WHERE scope = $1 AND metadata->>'pack_uuid' = $2`,
		scope, uuid).Scan(&live, &archived); err != nil {
		t.Fatal(err)
	}
	return live, archived
}

func TestPackImportSwapsTitlesAcrossWindows_Integration(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	h := newPackHarness(t)

	t.Run("swap_forward", func(t *testing.T) {
		scope, key := h.scopeFor(t, "r31fwd")
		v1blocks := []pblock{
			{id: "a", category: "reference", title: "Alpha", body: "alpha v1"},
			{id: "b", category: "reference", title: "Beta", body: "beta v1"},
		}
		_, uuid := r3ImportV1(t, h, key, scope, "r31fwd", v1blocks)

		v2 := makePack("r31fwd", 2, []pblock{
			{id: "a", category: "reference", title: "Beta", body: "alpha v2"},
			{id: "b", category: "reference", title: "Alpha", body: "beta v2"},
		})
		code, begin := h.begin(key, v2.man, scope, "internal", false, map[string]any{"windows": 2})
		if code != 200 || begin["pack_uuid"] != uuid {
			t.Fatalf("v2 begin: code=%d resp=%v, want uuid %s", code, begin, uuid)
		}
		code, win0 := r3Window(t, h, key, uuid, 0, v2, 0)
		if code != 200 {
			t.Fatalf("window 0: code=%d resp=%v", code, win0)
		}
		a0 := actionsByID(win0)["a"]
		if a0 == nil || a0["action"] != "updated" {
			t.Fatalf("window 0 a = %v, want updated", a0)
		}
		live, archived := r3RowCounts(t, h, scope, uuid)
		if live != 1 || archived != 1 {
			t.Fatalf("after window 0: live=%d archived=%d, want 1/1 (peer archived until its window)", live, archived)
		}
		code, win1 := r3Window(t, h, key, uuid, 1, v2, 1)
		if code != 200 {
			t.Fatalf("window 1: code=%d resp=%v", code, win1)
		}
		b1 := actionsByID(win1)["b"]
		if b1 == nil || b1["action"] != "reactivated" {
			t.Fatalf("window 1 b = %v, want reactivated", b1)
		}
		code, fin := h.post(key, "pack/import/finish", map[string]any{"pack_uuid": uuid})
		if code != 200 || fin["state"] != "complete" {
			t.Fatalf("finish: code=%d resp=%v, want complete", code, fin)
		}
		if n, _ := fin["blocks_archived"].(float64); n != 0 {
			t.Fatalf("finish archived %v blocks, want 0", n)
		}
		live, archived = r3RowCounts(t, h, scope, uuid)
		if live != 2 || archived != 0 {
			t.Fatalf("after finish: live=%d archived=%d, want 2/0", live, archived)
		}
		got := r3LiveTitles(t, h, scope, uuid)
		if got["a"] != "Beta" || got["b"] != "Alpha" || len(got) != 2 {
			t.Fatalf("live titles = %v, want a=Beta b=Alpha", got)
		}
	})

	t.Run("swap_reverse", func(t *testing.T) {
		scope, key := h.scopeFor(t, "r31rev")
		v1blocks := []pblock{
			{id: "a", category: "reference", title: "Alpha", body: "alpha v1"},
			{id: "b", category: "reference", title: "Beta", body: "beta v1"},
		}
		_, uuid := r3ImportV1(t, h, key, scope, "r31rev", v1blocks)
		v2 := makePack("r31rev", 2, []pblock{
			{id: "a", category: "reference", title: "Beta", body: "alpha v2"},
			{id: "b", category: "reference", title: "Alpha", body: "beta v2"},
		})
		code, begin := h.begin(key, v2.man, scope, "internal", false, map[string]any{"windows": 2})
		if code != 200 || begin["pack_uuid"] != uuid {
			t.Fatalf("v2 begin: code=%d resp=%v", code, begin)
		}
		// Reverse order: b's window first (index 1), then a's (index 0).
		code, win1 := r3Window(t, h, key, uuid, 1, v2, 1)
		if code != 200 {
			t.Fatalf("window 1: code=%d resp=%v", code, win1)
		}
		if b := actionsByID(win1)["b"]; b == nil || b["action"] != "updated" {
			t.Fatalf("window 1 b = %v, want updated", b)
		}
		code, win0 := r3Window(t, h, key, uuid, 0, v2, 0)
		if code != 200 {
			t.Fatalf("window 0: code=%d resp=%v", code, win0)
		}
		if a := actionsByID(win0)["a"]; a == nil || a["action"] != "reactivated" {
			t.Fatalf("window 0 a = %v, want reactivated", a)
		}
		code, fin := h.post(key, "pack/import/finish", map[string]any{"pack_uuid": uuid})
		if code != 200 || fin["state"] != "complete" {
			t.Fatalf("finish: code=%d resp=%v, want complete", code, fin)
		}
		got := r3LiveTitles(t, h, scope, uuid)
		if got["a"] != "Beta" || got["b"] != "Alpha" || len(got) != 2 {
			t.Fatalf("live titles = %v, want a=Beta b=Alpha", got)
		}
		live, archived := r3RowCounts(t, h, scope, uuid)
		if live != 2 || archived != 0 {
			t.Fatalf("after finish: live=%d archived=%d, want 2/0", live, archived)
		}
	})

	t.Run("chain_three_windows", func(t *testing.T) {
		scope, key := h.scopeFor(t, "r31chain")
		v1blocks := []pblock{
			{id: "a", category: "reference", title: "Alpha", body: "alpha v1"},
			{id: "b", category: "reference", title: "Beta", body: "beta v1"},
			{id: "c", category: "reference", title: "Gamma", body: "gamma v1"},
		}
		_, uuid := r3ImportV1(t, h, key, scope, "r31chain", v1blocks)
		// 3-cycle across three windows: a takes b's slot, b takes c's, c
		// takes a's (already vacated by window 0).
		v2 := makePack("r31chain", 2, []pblock{
			{id: "a", category: "reference", title: "Beta", body: "alpha v2"},
			{id: "b", category: "reference", title: "Gamma", body: "beta v2"},
			{id: "c", category: "reference", title: "Alpha", body: "gamma v2"},
		})
		code, begin := h.begin(key, v2.man, scope, "internal", false, map[string]any{"windows": 3})
		if code != 200 {
			t.Fatalf("v2 begin: code=%d resp=%v", code, begin)
		}
		for _, tc := range []struct {
			idx  int
			blk  int
			id   string
			want string
		}{
			{0, 0, "a", "updated"},
			{1, 1, "b", "reactivated"},
			{2, 2, "c", "reactivated"},
		} {
			code, win := r3Window(t, h, key, uuid, tc.idx, v2, tc.blk)
			if code != 200 {
				t.Fatalf("window %d: code=%d resp=%v", tc.idx, code, win)
			}
			if r := actionsByID(win)[tc.id]; r == nil || r["action"] != tc.want {
				t.Fatalf("window %d %s = %v, want %s", tc.idx, tc.id, r, tc.want)
			}
		}
		code, fin := h.post(key, "pack/import/finish", map[string]any{"pack_uuid": uuid})
		if code != 200 || fin["state"] != "complete" {
			t.Fatalf("finish: code=%d resp=%v, want complete", code, fin)
		}
		live, archived := r3RowCounts(t, h, scope, uuid)
		if live != 3 || archived != 0 {
			t.Fatalf("after finish: live=%d archived=%d, want 3/0", live, archived)
		}
		got := r3LiveTitles(t, h, scope, uuid)
		if got["a"] != "Beta" || got["b"] != "Gamma" || got["c"] != "Alpha" || len(got) != 3 {
			t.Fatalf("live titles = %v, want a=Beta b=Gamma c=Alpha", got)
		}
	})

	t.Run("abort_after_window1_resume_heals", func(t *testing.T) {
		scope, key := h.scopeFor(t, "r31resume")
		v1blocks := []pblock{
			{id: "a", category: "reference", title: "Alpha", body: "alpha v1"},
			{id: "b", category: "reference", title: "Beta", body: "beta v1"},
		}
		_, uuid := r3ImportV1(t, h, key, scope, "r31resume", v1blocks)
		v2 := makePack("r31resume", 2, []pblock{
			{id: "a", category: "reference", title: "Beta", body: "alpha v2"},
			{id: "b", category: "reference", title: "Alpha", body: "beta v2"},
		})
		code, begin := h.begin(key, v2.man, scope, "internal", false, map[string]any{"windows": 2})
		if code != 200 {
			t.Fatalf("v2 begin: code=%d resp=%v", code, begin)
		}
		code, win0 := r3Window(t, h, key, uuid, 0, v2, 0)
		if code != 200 {
			t.Fatalf("window 0: code=%d resp=%v", code, win0)
		}
		// Abort after window 1 (client dies before window 2): the peer stays
		// archived, finish is incomplete, and a fresh run of the SAME version
		// heals it because begin resets windows_done and re-sends window 0 as
		// unchanged, window 1 as reactivated.
		live, archived := r3RowCounts(t, h, scope, uuid)
		if live != 1 || archived != 1 {
			t.Fatalf("after abort: live=%d archived=%d, want 1/1", live, archived)
		}
		code, fin := h.post(key, "pack/import/finish", map[string]any{"pack_uuid": uuid})
		if code != 200 || fin["state"] != "incomplete" {
			t.Fatalf("aborted finish: code=%d resp=%v, want incomplete", code, fin)
		}
		if n, _ := fin["blocks_present"].(float64); n != 1 {
			t.Fatalf("aborted finish blocks_present=%v, want 1", n)
		}
		if n, _ := fin["blocks_archived"].(float64); n != 0 {
			t.Fatalf("aborted finish blocks_archived=%v, want 0", n)
		}

		code, begin2 := h.begin(key, v2.man, scope, "internal", false, map[string]any{"windows": 2})
		if code != 200 || begin2["pack_uuid"] != uuid {
			t.Fatalf("resume begin: code=%d resp=%v, want uuid %s", code, begin2, uuid)
		}
		code, win0b := r3Window(t, h, key, uuid, 0, v2, 0)
		if code != 200 {
			t.Fatalf("resume window 0: code=%d resp=%v", code, win0b)
		}
		if a := actionsByID(win0b)["a"]; a == nil || a["action"] != "unchanged" {
			t.Fatalf("resume window 0 a = %v, want unchanged", a)
		}
		code, win1b := r3Window(t, h, key, uuid, 1, v2, 1)
		if code != 200 {
			t.Fatalf("resume window 1: code=%d resp=%v", code, win1b)
		}
		if b := actionsByID(win1b)["b"]; b == nil || b["action"] != "reactivated" {
			t.Fatalf("resume window 1 b = %v, want reactivated", b)
		}
		code, fin2 := h.post(key, "pack/import/finish", map[string]any{"pack_uuid": uuid})
		if code != 200 || fin2["state"] != "complete" {
			t.Fatalf("resume finish: code=%d resp=%v, want complete", code, fin2)
		}
		live, archived = r3RowCounts(t, h, scope, uuid)
		if live != 2 || archived != 0 {
			t.Fatalf("after resume: live=%d archived=%d, want 2/0", live, archived)
		}
		got := r3LiveTitles(t, h, scope, uuid)
		if got["a"] != "Beta" || got["b"] != "Alpha" {
			t.Fatalf("resumed live titles = %v, want a=Beta b=Alpha", got)
		}
	})

	t.Run("peer_window_done_refused_not_archived", func(t *testing.T) {
		scope, key := h.scopeFor(t, "r31done")
		v1blocks := []pblock{
			{id: "a", category: "reference", title: "Alpha", body: "alpha v1"},
			{id: "b", category: "reference", title: "Beta", body: "beta v1"},
		}
		_, uuid := r3ImportV1(t, h, key, scope, "r31done", v1blocks)
		// A deliberately colliding manifest (invalid offline, accepted by the
		// server's per-window verifier): both blocks target Alpha in different
		// windows. a's window is delivered first; when b's window later wants
		// a's slot, a already carries THIS manifest's mark (its own window is
		// done) — b must be refused cleanly, never archive a.
		v2 := makePack("r31done", 2, []pblock{
			{id: "a", category: "reference", title: "Alpha", body: "alpha v2"},
			{id: "b", category: "reference", title: "Alpha", body: "beta v2"},
		})
		code, begin := h.begin(key, v2.man, scope, "internal", false, map[string]any{"windows": 2})
		if code != 200 {
			t.Fatalf("v2 begin: code=%d resp=%v", code, begin)
		}
		code, win0 := r3Window(t, h, key, uuid, 0, v2, 0)
		if code != 200 {
			t.Fatalf("window 0: code=%d resp=%v", code, win0)
		}
		if a := actionsByID(win0)["a"]; a == nil || a["action"] != "updated" {
			t.Fatalf("window 0 a = %v, want updated", a)
		}
		code, win1 := r3Window(t, h, key, uuid, 1, v2, 1)
		if code != 200 {
			t.Fatalf("window 1: code=%d resp=%v", code, win1)
		}
		b := actionsByID(win1)["b"]
		if b == nil || b["action"] != "refused" || b["reason"] != "identity_claimed_by_another_block" {
			t.Fatalf("window 1 b = %v, want refused identity_claimed_by_another_block", b)
		}
		live, archived := r3RowCounts(t, h, scope, uuid)
		if live != 2 || archived != 0 {
			t.Fatalf("after refused window: live=%d archived=%d, want 2/0 (a must not be archived)", live, archived)
		}
		if got := r3LiveTitles(t, h, scope, uuid); got["a"] != "Alpha" || got["b"] != "Beta" {
			t.Fatalf("live titles = %v, want a=Alpha b=Beta (a untouched, b refused)", got)
		}
	})
}

func TestPackAdoptNewIdentityRefusesUnambiguous_Integration(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	h := newPackHarness(t)
	scope, key := h.scopeFor(t, "r33adopt")
	v1 := makePack("r33adopt", 1, []pblock{
		{id: "a", category: "reference", title: "Alpha", body: "alpha v1"},
	})
	code, begin1, win1, fin1 := h.importPack(key, scope, "internal", v1, packEntries(v1))
	if code != 200 || fin1["state"] != "complete" {
		t.Fatalf("v1 import: code=%d begin=%v win=%v fin=%v", code, begin1, win1, fin1)
	}
	uuid := begin1["pack_uuid"].(string)
	var beforeVersion int
	var beforeSHA string
	if err := h.pool.QueryRow(h.ctx,
		`SELECT pack_version, manifest_sha256 FROM pack_imports WHERE pack_uuid = $1::uuid`,
		uuid).Scan(&beforeVersion, &beforeSHA); err != nil {
		t.Fatalf("read import row before: %v", err)
	}

	v2 := makePack("r33adopt", 2, []pblock{
		{id: "a", category: "reference", title: "Alpha", body: "alpha v2"},
	})
	code, resp := h.begin(key, v2.man, scope, "internal", false, map[string]any{"adopt_new_identity": true})
	if code != 422 || resp["code"] != "pack_invalid" {
		t.Fatalf("adopt on unambiguous identity: code=%d resp=%v, want 422 pack_invalid", code, resp)
	}
	if msg, _ := resp["error"].(string); !strings.Contains(msg, "adopt_new_identity") {
		t.Fatalf("refusal message %q does not name adopt_new_identity", msg)
	}
	var afterVersion int
	var afterSHA string
	if err := h.pool.QueryRow(h.ctx,
		`SELECT pack_version, manifest_sha256 FROM pack_imports WHERE pack_uuid = $1::uuid`,
		uuid).Scan(&afterVersion, &afterSHA); err != nil {
		t.Fatalf("read import row after: %v", err)
	}
	if afterVersion != beforeVersion || afterSHA != beforeSHA {
		t.Fatalf("refused adopt changed the import row: version %d→%d sha %s→%s",
			beforeVersion, afterVersion, beforeSHA, afterSHA)
	}
	if live, archived := r3RowCounts(t, h, scope, uuid); live != 1 || archived != 0 {
		t.Fatalf("refused adopt changed blocks: live=%d archived=%d, want 1/0", live, archived)
	}
}

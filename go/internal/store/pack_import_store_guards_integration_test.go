//go:build integration

// Store-side pack integration tests:
//
//	TestScopePurgeKeepsPackImportIdentity_Integration  scope purge deletes
//	                                                    blocks but leaves the
//	                                                    pack_imports identity
//	TestIssueInsertGuardProtectsPackSlot_Integration   InsertIssueBlock refuses
//	                                                    the slot of an archived
//	                                                    pack issue block
package store_test

import (
	"context"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/packfmt"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// TestScopePurgeKeepsPackImportIdentity_Integration replaces the round-2
// drain test: purge is block retention cleanup, not an identity reset. A scope
// purge deletes blocks but keeps every pack_imports row (the pack_uuid binding
// and version history); only the tenant prune removes import rows. The test
// fails against the old drain, which deleted the orphaned pack's row.
func TestScopePurgeKeepsPackImportIdentity_Integration(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	f := spSetup(t)
	s := f.scope(t, "pack-importkeep")
	pubSens := store.SensitivityWrite{Value: backends.SensPublic, Manual: true}
	type seeded struct{ name, uuid string }
	var rows []seeded
	// Both imports run the real begin/window path; the orphan block alone
	// carries the tag the purge filters on, the alive block is spared.
	for _, spec := range []struct {
		name, title string
		tags        []string
	}{
		{"orphan", "orphan block", []string{"import"}},
		{"alive", "alive block", nil},
	} {
		sha := r32SHA(spec.name + " body")
		entries := []packfmt.ManifestEntry{{File: "blocks/0001-" + spec.name + ".md", SHA256: sha}}
		manifestSHA := "manifest-" + spec.name
		begin, err := store.BeginPackImport(f.ctx, f.pool, store.PackBeginInput{
			Scope: s, Name: spec.name, Version: 1, ManifestSHA256: manifestSHA, Manifest: entries,
			WindowsTotal: 1, BlocksExpected: 1, Sensitivity: "public",
		})
		if err != nil || begin.Refusal != nil || begin.UUID == "" {
			t.Fatalf("begin %s: %+v err=%v", spec.name, begin, err)
		}
		res, err := store.ImportBlocks(f.ctx, f.pool,
			store.PackMark{Name: spec.name, UUID: begin.UUID, Version: 1, ManifestSHA256: manifestSHA},
			pubSens,
			[]store.ImportBlock{{
				File: entries[0].File, SHA256: sha, PackID: spec.name,
				Category: "pack-docs", Title: spec.title, Content: spec.name + " body", Tags: spec.tags, Scope: s,
			}}, entries, nil)
		if err != nil || len(res) != 1 || res[0].Action != store.ImportCreated {
			t.Fatalf("import %s: results=%+v err=%v", spec.name, res, err)
		}
		rows = append(rows, seeded{spec.name, begin.UUID})
	}

	q := f.admin()
	q.Scope = s
	q.Filter = store.PurgeFilter{Tags: []string{"import"}}
	dry, err := store.PurgeScope(f.ctx, f.pool, q)
	if err != nil {
		t.Fatalf("dry run: %v", err)
	}
	if dry.Counted.Blocks != 1 {
		t.Fatalf("counted blocks = %d, want 1 (the orphaned pack's block)", dry.Counted.Blocks)
	}
	q.ConfirmBlocks = confirm(dry.Counted.Blocks)
	if _, err := store.PurgeScope(f.ctx, f.pool, q); err != nil {
		t.Fatalf("purge: %v", err)
	}

	for _, row := range rows {
		if n := f.count(t, `SELECT count(*) FROM pack_imports WHERE pack_uuid = $1::uuid`, row.uuid); n != 1 {
			t.Fatalf("pack_imports rows of the %s pack after purge = %d, want 1 (identity survives the purge)", row.name, n)
		}
	}
	if n := f.blocksIn(t, s); n != 1 {
		t.Fatalf("blocks after purge = %d, want 1 (the spared pack block)", n)
	}
}

// TestPackImportCrossWindowPeerArchived_Integration: a manifest block whose
// target slot is held by another manifest block that is NOT in this write (the
// peer arrives in another window) archives the peer bound to its pack_id in
// the same transaction; the peer's own window finds the archived
// mark row by (pack_uuid, pack_id) and reactivates it with the new title.
func TestPackImportCrossWindowPeerArchived_Integration(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	const scope = "acme:pack-crosswindow"
	shaA1, shaB1 := r32SHA("cross a v1"), r32SHA("cross b v1")
	shaA2, shaB2 := r32SHA("cross a v2"), r32SHA("cross b v2")
	entries1 := []packfmt.ManifestEntry{
		{File: "blocks/0001-a.md", SHA256: shaA1},
		{File: "blocks/0002-b.md", SHA256: shaB1},
	}
	entries2 := []packfmt.ManifestEntry{
		{File: "blocks/0001-a.md", SHA256: shaA2},
		{File: "blocks/0002-b.md", SHA256: shaB2},
	}
	begin1, err := store.BeginPackImport(ctx, pool, store.PackBeginInput{
		Scope: scope, Name: "crosswindow", Version: 1, ManifestSHA256: "manifest-v1",
		Manifest: entries1, WindowsTotal: 2, BlocksExpected: 2, Sensitivity: "internal",
	})
	if err != nil || begin1.Refusal != nil || begin1.UUID == "" {
		t.Fatalf("begin pack import v1: %+v err=%v", begin1, err)
	}
	uuid := begin1.UUID
	sens := store.SensitivityWrite{Value: backends.SensInternal, Manual: true}
	mark1 := store.PackMark{Name: "crosswindow", UUID: uuid, Version: 1, ManifestSHA256: "manifest-v1"}
	block := func(id, title, content, sha string) store.ImportBlock {
		return store.ImportBlock{
			File: "blocks/0001-" + id + ".md", SHA256: sha, PackID: id,
			Category: "reference", Title: title, Content: content, Scope: scope,
		}
	}
	a1 := block("a", "Alpha", "alpha v1", shaA1)
	b1 := block("b", "Beta", "beta v1", shaB1)
	if res, err := store.ImportBlocks(ctx, pool, mark1, sens, []store.ImportBlock{a1, b1}, entries1, nil); err != nil {
		t.Fatalf("v1 import: %v", err)
	} else if len(res) != 2 || res[0].Action != store.ImportCreated || res[1].Action != store.ImportCreated {
		t.Fatalf("v1 results = %+v, want created x2", res)
	}

	begin2, err := store.BeginPackImport(ctx, pool, store.PackBeginInput{
		Scope: scope, Name: "crosswindow", Version: 2, ManifestSHA256: "manifest-v2",
		Manifest: entries2, WindowsTotal: 2, BlocksExpected: 2, Sensitivity: "internal",
	})
	if err != nil || begin2.Refusal != nil || begin2.UUID != uuid {
		t.Fatalf("advance import row to v2: %+v err=%v, want uuid %s", begin2, err, uuid)
	}
	mark2 := store.PackMark{Name: "crosswindow", UUID: uuid, Version: 2, ManifestSHA256: "manifest-v2"}

	// Window of N+1 carrying only a, which targets b's live slot: b is in the
	// manifest but not in this window, so it is archived bound to its pack_id.
	a2 := block("a", "Beta", "alpha v2", shaA2)
	res, err := store.ImportBlocks(ctx, pool, mark2, sens, []store.ImportBlock{a2}, entries2, nil)
	if err != nil {
		t.Fatalf("v2 cross-window window 1: %v", err)
	}
	if len(res) != 1 || res[0].Action != store.ImportUpdated {
		t.Fatalf("v2 result = %+v, want updated", res)
	}
	var live, archived int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FILTER (WHERE NOT is_archived)::int, count(*) FILTER (WHERE is_archived)::int
		   FROM context_blocks WHERE scope = $1 AND metadata->>'pack_uuid' = $2`,
		scope, uuid).Scan(&live, &archived); err != nil {
		t.Fatal(err)
	}
	if live != 1 || archived != 1 {
		t.Fatalf("after window 1: live=%d archived=%d, want 1/1 (a live on Beta, b archived)", live, archived)
	}
	// b's own window finds the archived row by (pack_uuid, pack_id) and
	// reactivates it on the vacated Alpha slot.
	b2 := block("b", "Alpha", "beta v2", shaB2)
	res, err = store.ImportBlocks(ctx, pool, mark2, sens, []store.ImportBlock{b2}, entries2, nil)
	if err != nil {
		t.Fatalf("v2 cross-window window 2: %v", err)
	}
	if len(res) != 1 || res[0].Action != store.ImportReactivated {
		t.Fatalf("window 2 result = %+v, want reactivated", res)
	}
	var liveNow, archivedNow, swapped int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FILTER (WHERE NOT is_archived)::int,
		        count(*) FILTER (WHERE is_archived)::int,
		        count(*) FILTER (WHERE NOT is_archived AND ((metadata->>'pack_id' = 'a' AND title = 'Beta') OR
		                                                    (metadata->>'pack_id' = 'b' AND title = 'Alpha')))::int
		   FROM context_blocks WHERE scope = $1 AND metadata->>'pack_uuid' = $2`,
		scope, uuid).Scan(&liveNow, &archivedNow, &swapped); err != nil {
		t.Fatal(err)
	}
	if liveNow != 2 || archivedNow != 0 || swapped != 2 {
		t.Fatalf("after window 2: live=%d archived=%d swapped=%d, want 2/0/2", liveNow, archivedNow, swapped)
	}
}

// TestIssueInsertGuardProtectsPackSlot_Integration: an archived pack block
// frees its identity in the partial unique index, but InsertIssueBlock must
// still refuse that slot with ErrPackProtected (the same guard the other
// fresh-insert paths carry) instead of planting a client issue on it. The
// test fails against the unguarded insert (it created a live issue row).
func TestIssueInsertGuardProtectsPackSlot_Integration(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	const scope = "acme:pack-fixture"
	issueSHA := r32SHA("imported issue body")
	issueEntries := []packfmt.ManifestEntry{{File: "blocks/0001-probe-issue.md", SHA256: issueSHA}}
	begin, err := store.BeginPackImport(ctx, pool, store.PackBeginInput{
		Scope: scope, Name: "fixture", Version: 1, ManifestSHA256: "manifest-fixture",
		Manifest: issueEntries, WindowsTotal: 1, BlocksExpected: 1, Sensitivity: "internal",
	})
	if err != nil || begin.Refusal != nil || begin.UUID == "" {
		t.Fatalf("begin pack issue fixture: %+v err=%v", begin, err)
	}
	res, err := store.ImportBlocks(ctx, pool,
		store.PackMark{Name: "fixture", UUID: begin.UUID, Version: 1, ManifestSHA256: "manifest-fixture"},
		store.SensitivityWrite{Value: backends.SensInternal, Manual: true},
		[]store.ImportBlock{{
			File: issueEntries[0].File, SHA256: issueSHA, PackID: "probe-issue",
			Category: "issue", Title: "#L1 Pack Title", Content: "imported issue body", Scope: scope,
		}}, issueEntries, nil)
	if err != nil || len(res) != 1 || res[0].Action != store.ImportCreated {
		t.Fatalf("import pack issue fixture: results=%+v err=%v", res, err)
	}
	// The real archive path (pack remove) frees the identity slot while the
	// archived row keeps its pack mark.
	if _, err := store.RemovePack(ctx, pool, scope, begin.UUID, false, store.AuditStamp{}); err != nil {
		t.Fatalf("archive pack issue fixture: %v", err)
	}

	inTx := func(fn func(tx pgx.Tx) error) error {
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatalf("begin: %v", err)
		}
		if err := fn(tx); err != nil {
			_ = tx.Rollback(ctx)
			return err
		}
		return tx.Commit(ctx)
	}

	err = inTx(func(tx pgx.Tx) error {
		_, err := store.InsertIssueBlock(ctx, tx,
			store.IssueFields{Scope: scope, Title: "Pack Title", Content: "would take the slot"},
			[]string{scope})
		return err
	})
	if !errors.Is(err, store.ErrPackProtected) {
		t.Fatalf("InsertIssueBlock on an archived pack slot: err = %v, want ErrPackProtected (no live issue row)", err)
	}
	var liveIssues int
	if err := pool.QueryRow(ctx,
		`SELECT count(*)::int FROM context_blocks
		  WHERE scope = $1 AND type_name = 'issue' AND NOT is_archived`, scope).Scan(&liveIssues); err != nil {
		t.Fatal(err)
	}
	if liveIssues != 0 {
		t.Fatalf("live issue rows = %d after the guarded insert, want 0", liveIssues)
	}

	// A fresh, unclaimed issue title still inserts normally.
	var got *store.Block
	if err := inTx(func(tx pgx.Tx) error {
		var e error
		got, e = store.InsertIssueBlock(ctx, tx,
			store.IssueFields{Scope: scope, Title: "Fresh Issue", Content: "fresh body"},
			[]string{scope})
		return e
	}); err != nil {
		t.Fatalf("InsertIssueBlock fresh title: %v", err)
	}
	if got.Title != "#L1 Fresh Issue" {
		t.Fatalf("fresh issue title = %q, want %q", got.Title, "#L1 Fresh Issue")
	}

	// provenance half: an archived derivative slot is protected too (the
	// insert carries guardInsertPath next to guardPackInsertPath, so both
	// server marks answer their own Err*Protected sentinel).
	// Raw fixture by necessity: an archived provenance-claimed slot of type
	// issue has no writer in the binary (the derived layer derives
	// insight/catalog, and DeleteBlock refuses provenance rows), and exactly
	// this foreign state is what the InsertIssueBlock guard defends against.
	const provScope = "acme:pack-fixture-prov"
	if _, err := pool.Exec(ctx,
		`INSERT INTO context_blocks (category, title, content, scope, metadata, type_name, type_source, is_archived)
		 VALUES ('issue', '#L1 Derived Title', 'derived body', $1,
		         jsonb_build_object('provenance', jsonb_build_object('arm', 'fixture', 'stratum', 1)),
		         'issue', 'manual', true)`, provScope); err != nil {
		t.Fatalf("seed archived derivative slot: %v", err)
	}
	err = inTx(func(tx pgx.Tx) error {
		_, err := store.InsertIssueBlock(ctx, tx,
			store.IssueFields{Scope: provScope, Title: "Derived Title", Content: "would take the slot"},
			[]string{provScope})
		return err
	})
	if !errors.Is(err, store.ErrProvenanceProtected) {
		t.Fatalf("InsertIssueBlock on an archived derivative slot: err = %v, want ErrProvenanceProtected", err)
	}
}

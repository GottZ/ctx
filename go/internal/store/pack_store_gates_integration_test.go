//go:build integration

// Store-side halves of the pack write-path gates (cost, classification and
// migration 206 index/trigger order):
//
//	TestPackGuardResolveProtectsMark     guard-resolve keep (live and verdict-archived) and the batch
//	                                     resolve (keep + archive) leave a
//	                                     marked block untouched and account
//	                                     for it as a skip.
//	TestPackClaimProbeUsesIdentityIndex  EXPLAIN of the pack claim probe takes
//	                                     idx_context_pack_identity with no
//	                                     seq scan / trigram fallback.
//
//	RED before the fix: (a) keep resolved the marked block and the batch
//	returned it resolved; (b) the plan named no pack index.
//
//	go test -tags=integration ./internal/store/ -run 'TestPackGuardResolveProtectsMark|TestPackClaimProbeUsesIdentityIndex' -count=1 -v
package store_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/packfmt"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

func TestPackGuardResolveProtectsMark(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	const scope = "acme:pack-fixture"

	fixtureSeq := 0
	seed := func(t *testing.T, title, status string) string {
		t.Helper()
		fixtureSeq++
		name := fmt.Sprintf("gates-%02d", fixtureSeq)
		sha := r32SHA(title)
		entries := []packfmt.ManifestEntry{{File: "blocks/0001-gate.md", SHA256: sha}}
		manifestSHA := "manifest-" + name
		begin, err := store.BeginPackImport(ctx, pool, store.PackBeginInput{
			Scope: scope, Name: name, Version: 1, ManifestSHA256: manifestSHA, Manifest: entries,
			WindowsTotal: 1, BlocksExpected: 1, Sensitivity: "internal",
		})
		if err != nil || begin.Refusal != nil || begin.UUID == "" {
			t.Fatalf("begin marked block %q: %+v err=%v", title, begin, err)
		}
		res, err := store.ImportBlocks(ctx, pool,
			store.PackMark{Name: name, UUID: begin.UUID, Version: 1, ManifestSHA256: manifestSHA},
			store.SensitivityWrite{Value: backends.SensInternal, Manual: true},
			[]store.ImportBlock{{
				File: entries[0].File, SHA256: sha, PackID: "gate",
				Category: "pack-runbooks", Title: title, Content: "imported body", Scope: scope,
			}}, entries, nil)
		if err != nil || len(res) != 1 || res[0].Action != store.ImportCreated || res[0].Block == nil {
			t.Fatalf("import marked block %q: results=%+v err=%v", title, res, err)
		}
		// guard_status is stamped directly: the pack type carries
		// guard.check=false, so no guard writer ever flags a pack block; the
		// flagged state is the premise of the defensive GuardResolve probe.
		if _, err := pool.Exec(ctx,
			`UPDATE context_blocks SET guard_status = $2 WHERE id = $1::uuid`, res[0].Block.ID, status); err != nil {
			t.Fatalf("flag marked block %q: %v", title, err)
		}
		return res[0].Block.ID
	}
	readState := func(t *testing.T, id string) (status string, archived bool, resolution *string) {
		t.Helper()
		if err := pool.QueryRow(ctx,
			`SELECT guard_status, is_archived, metadata->>'guard_resolution' FROM context_blocks WHERE id = $1`,
			id).Scan(&status, &archived, &resolution); err != nil {
			t.Fatalf("read state of %s: %v", id, err)
		}
		return
	}

	keepID := seed(t, "pack guard keep", "needs_review")
	if _, err := store.GuardResolve(ctx, pool, keepID, "keep", []string{scope}); !errors.Is(err, store.ErrPackProtected) {
		t.Errorf("GuardResolve keep on marked block: err = %v, want ErrPackProtected", err)
	}
	if status, archived, resolution := readState(t, keepID); status != "needs_review" || archived || resolution != nil {
		t.Errorf("marked block touched by GuardResolve keep: status=%q archived=%v resolution=%v", status, archived, resolution)
	}

	// 'keep' on a block the guard's verdict archived brings it back
	// (keepVerdictArchive). A marked block in that state — stamped directly,
	// no guard writer produces it — stays archived, single and batch alike.
	archiveVerdict := func(t *testing.T, id string) {
		t.Helper()
		if _, err := pool.Exec(ctx,
			`UPDATE context_blocks SET is_archived = true, guard_status = $2 WHERE id = $1::uuid`,
			id, store.GuardStatusArchivedVerdict); err != nil {
			t.Fatalf("archive marked block %s by verdict: %v", id, err)
		}
	}
	t.Run("keep_verdict_archive", func(t *testing.T) {
		id := seed(t, "pack verdict keep", "needs_review")
		archiveVerdict(t, id)
		// Not found, as for any archived block 'keep' does not bring back:
		// no block and no error.
		if b, err := store.GuardResolve(ctx, pool, id, "keep", []string{scope}); err != nil || b != nil {
			t.Errorf("GuardResolve keep on a verdict-archived marked block: block=%+v err=%v, want neither", b, err)
		}
		if status, archived, resolution := readState(t, id); status != store.GuardStatusArchivedVerdict || !archived || resolution != nil {
			t.Errorf("verdict-archived marked block touched by GuardResolve keep: status=%q archived=%v resolution=%v", status, archived, resolution)
		}
	})
	t.Run("batch_keep_verdict_archive", func(t *testing.T) {
		id := seed(t, "pack verdict batch keep", "needs_review")
		archiveVerdict(t, id)
		resolved, _, err := store.GuardResolveBatch(ctx, pool, []string{id}, "keep", []string{scope})
		if err != nil {
			t.Fatalf("GuardResolveBatch keep: %v", err)
		}
		if len(resolved) != 0 {
			t.Errorf("resolved = %d, want 0 for a verdict-archived marked block", len(resolved))
		}
		if status, archived, resolution := readState(t, id); status != store.GuardStatusArchivedVerdict || !archived || resolution != nil {
			t.Errorf("verdict-archived marked block touched by batch keep: status=%q archived=%v resolution=%v", status, archived, resolution)
		}
	})

	for _, resolution := range []string{"keep", "archive"} {
		t.Run("batch_"+resolution, func(t *testing.T) {
			id := seed(t, "pack batch "+resolution, "needs_review")
			resolved, skipped, err := store.GuardResolveBatch(ctx, pool, []string{id}, resolution, []string{scope})
			if err != nil {
				t.Fatalf("GuardResolveBatch %s: %v", resolution, err)
			}
			if len(resolved) != 0 {
				t.Errorf("resolved = %d, want 0 for a marked block", len(resolved))
			}
			if len(skipped) != 1 || skipped[0].ID != id || skipped[0].Reason != "not_found" {
				t.Errorf("skipped = %+v, want one not_found for %s", skipped, id)
			}
			if status, archived, resolutionMeta := readState(t, id); status != "needs_review" || archived || resolutionMeta != nil {
				t.Errorf("marked block touched by batch %s: status=%q archived=%v resolution=%v", resolution, status, archived, resolutionMeta)
			}
		})
	}
}

func TestPackClaimProbeUsesIdentityIndex(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	// A real imported pack block, so the planner has something to find; the
	// plan is read with seq scans off so a usable index must win.
	const scope = "acme:pack-fixture"
	probeSHA := r32SHA("probe body")
	probeEntries := []packfmt.ManifestEntry{{File: "blocks/0001-probe.md", SHA256: probeSHA}}
	begin, err := store.BeginPackImport(ctx, pool, store.PackBeginInput{
		Scope: scope, Name: "infra-runbooks", Version: 1, ManifestSHA256: "manifest-probe",
		Manifest: probeEntries, WindowsTotal: 1, BlocksExpected: 1, Sensitivity: "internal",
	})
	if err != nil || begin.Refusal != nil || begin.UUID == "" {
		t.Fatalf("begin pack block: %+v err=%v", begin, err)
	}
	if res, err := store.ImportBlocks(ctx, pool,
		store.PackMark{Name: "infra-runbooks", UUID: begin.UUID, Version: 1, ManifestSHA256: "manifest-probe"},
		store.SensitivityWrite{Value: backends.SensInternal, Manual: true},
		[]store.ImportBlock{{
			File: probeEntries[0].File, SHA256: probeSHA, PackID: "probe",
			Category: "pack-runbooks", Title: "probe-title", Content: "body", Scope: scope,
		}}, probeEntries, nil); err != nil || len(res) != 1 || res[0].Action != store.ImportCreated {
		t.Fatalf("import pack block: results=%+v err=%v", res, err)
	}
	var def string
	if err := pool.QueryRow(ctx,
		`SELECT COALESCE(pg_get_indexdef(to_regclass('public.idx_context_pack_identity')), '<missing>')`).Scan(&def); err != nil {
		t.Fatalf("read index definition: %v", err)
	}
	t.Logf("idx_context_pack_identity definition: %s", def)
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `SET LOCAL enable_seqscan = off`); err != nil {
		t.Fatalf("enable_seqscan off: %v", err)
	}
	rows, err := tx.Query(ctx,
		`EXPLAIN (FORMAT TEXT, COSTS OFF)
		 SELECT EXISTS (
		   SELECT 1 FROM context_blocks
		    WHERE metadata ? 'pack_name'
		      AND category = 'pack-runbooks'
		      AND title COLLATE "C" = 'probe-title'
		      AND scope = 'acme:pack-fixture'
		 )`)
	if err != nil {
		t.Fatalf("explain: %v", err)
	}
	var lines []string
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			rows.Close()
			t.Fatalf("scan plan: %v", err)
		}
		lines = append(lines, line)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		t.Fatalf("plan rows: %v", err)
	}
	plan := strings.Join(lines, "\n")
	t.Logf("pack claim probe plan:\n%s", plan)
	if !strings.Contains(plan, "idx_context_pack_identity") {
		t.Errorf("plan does not use idx_context_pack_identity:\n%s", plan)
	}
	if strings.Contains(plan, "Seq Scan") {
		t.Errorf("plan has a Seq Scan beside the pack index:\n%s", plan)
	}
}

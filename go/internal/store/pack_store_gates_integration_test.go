//go:build integration

// Store-side halves of the pack write-path gates (cost, classification and
// migration 204 index/trigger order):
//
//	TestPackGuardResolveProtectsMark     guard-resolve keep and the batch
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
	"strings"
	"testing"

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

	seed := func(t *testing.T, title, status string) string {
		t.Helper()
		var id string
		if err := pool.QueryRow(ctx,
			`INSERT INTO context_blocks (category, title, content, scope, metadata, type_name, type_source, guard_status)
			 VALUES ('pack-runbooks', $1, 'imported body', $2,
			         jsonb_build_object('pack_name', 'infra-runbooks', 'pack_uuid', '019a0000-0000-7000-8000-0000000000a1', 'pack_version', 1),
			         'pack', 'manual', $3)
			 RETURNING id::text`,
			title, scope, status).Scan(&id); err != nil {
			t.Fatalf("seed marked block %q: %v", title, err)
		}
		return id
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
	// A seed row shaped like a pack block, so the planner has something to
	// find; the plan is read with seq scans off so a usable index must win.
	if _, err := pool.Exec(ctx,
		`INSERT INTO context_blocks (category, title, content, scope, metadata, type_name, type_source)
		 VALUES ('pack-runbooks', 'probe-title', 'body', 'acme:pack-fixture',
		         jsonb_build_object('pack_name', 'infra-runbooks'), 'pack', 'manual')`); err != nil {
		t.Fatalf("seed pack block: %v", err)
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

//go:build integration

// A stamp reset of every mapping of a project holds the writes of its blocks for a
// page of them, not for all (issue #839, point 6).
//
//	go test -tags=integration ./internal/forge/ -run 'TestAStampResetOfAProject' -count=1 -v
package forge

import (
	"context"
	"errors"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// stampedMappings gives p n mappings with a forge stamp, a fifth of them issues,
// each block at the version of its base. The triggers do not fire for them, so the
// mark they compute is written here.
func stampedMappings(t *testing.T, pool *pgxpool.Pool, p store.ProjectRow, n int) {
	t.Helper()
	ctx := context.Background()
	if err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SET LOCAL session_replication_role = replica`); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO context_blocks (category, title, content, scope, type_name, type_source, metadata)
			SELECT k, '#' || g || ' stamped', repeat('text ', 40), $1, k, 'manual', jsonb_build_object('g', g)
			  FROM generate_series(1, $2::int) g, LATERAL (SELECT CASE WHEN g <= $2::int / 5 THEN 'issue' ELSE 'comment' END AS k) kind`, p.Scope, n); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `
			INSERT INTO context_project_sync_map (project_id, entity_kind, forge_id, block_id, base_hash, forge_updated_at, synced_at, ahead, metadata)
			SELECT $1::uuid, type_name, (metadata->>'g')::bigint, id, repeat('a', 64), now(), updated_at, false,
			       jsonb_build_object('base_fields', jsonb_build_object('body', repeat('lorem ipsum ', 20)))
			  FROM context_blocks WHERE scope = $2`, p.ID, p.Scope)
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

// stamped counts p's mappings that have a forge stamp.
func stamped(t *testing.T, pool *pgxpool.Pool, p store.ProjectRow) (n int) {
	t.Helper()
	if err := pool.QueryRow(context.Background(), `SELECT count(*) FROM context_project_sync_map WHERE project_id = $1::uuid AND forge_updated_at IS NOT NULL`, p.ID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// blockOf is the block of p's issue number.
func blockOf(t *testing.T, pool *pgxpool.Pool, p store.ProjectRow, number int) (id string) {
	t.Helper()
	if err := pool.QueryRow(context.Background(), `SELECT block_id::text FROM context_project_sync_map WHERE project_id = $1::uuid AND entity_kind = 'issue' AND forge_id = $2`, p.ID, number).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

const writeMapped = `UPDATE context_blocks SET content = content || '.', updated_at = clock_timestamp() WHERE id = $1::uuid`

// stampResets are the audit rows of p's stamp resets, oldest first.
func stampResets(t *testing.T, pool *pgxpool.Pool, p store.ProjectRow) []string {
	t.Helper()
	rows, err := pool.Query(context.Background(), `SELECT new_value::text FROM context_settings_audit WHERE entity_type = $1 AND entity_key = $2 AND action = 'stamp-reset' ORDER BY created_at, id`, store.ForgeSyncAuditEntity, p.ID)
	if err != nil {
		t.Fatal(err)
	}
	out, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestAStampResetOfAProjectLetsAWriteOfItsBlocksIn(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	ctx := context.Background()
	pool := testdb.SetupTestDB(t)
	p := lockOrderProject(t, pool, "f839w")
	const all = 2300
	stampedMappings(t, pool, p, all)
	watch := testdb.NewLockWatcher(t, pool)

	// One write has the lock of the mappings, the reset waits for it, and a second
	// write behind the reset.
	first, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = first.Rollback(ctx) }()
	if _, err := first.Exec(ctx, writeMapped, blockOf(t, pool, p, 1)); err != nil {
		t.Fatal(err)
	}
	type answer struct {
		res ResetResult
		err error
	}
	reset := make(chan answer, 1)
	go func() {
		r, err := NewResolver(pool, nil).ResetStamps(ctx, p, "", store.APIStamp("", "f839"))
		reset <- answer{r, err}
	}()
	watch.Wait(t, 1)
	second, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = second.Rollback(ctx) }()
	block, written := blockOf(t, pool, p, 2), make(chan error, 1)
	go func() {
		_, err := second.Exec(ctx, writeMapped, block)
		written <- err
	}()
	watch.Wait(t, 2)
	if err := first.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-written; err != nil {
		t.Fatal(err)
	}
	// The second write is in with its transaction open, so the reset stands.
	if left := stamped(t, pool, p); left == 0 {
		t.Errorf("HELD: the write came in once the reset of all %d mappings was over", all)
	}
	if err := second.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if a := <-reset; a.err != nil || a.res.Reset != all || !slices.Equal(a.res.Legs, []string{"comments", "issues"}) {
		t.Errorf("the reset: %+v %v", a.res, a.err)
	}
	if left := stamped(t, pool, p); left != 0 {
		t.Errorf("%d mappings still have their stamp", left)
	}
	if got := stampResets(t, pool, p); len(got) != 2 || !strings.Contains(got[0], `"more": true`) || !strings.Contains(got[1], `"reset": `+strconv.Itoa(all)) {
		t.Errorf("the audit rows: %q, want one of the beginning and one of the end", got)
	}
}

// A reset that ends before its last page has set no leg back and says how far it
// came, and the next one does the rest.
func TestAStampResetOfAProjectGoesOnWithTheRest(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupTestDB(t)
	p := lockOrderProject(t, pool, "f839r")
	const all = 2300
	stampedMappings(t, pool, p, all)
	resolver := NewResolver(pool, nil)
	held := func() (n int) {
		t.Helper()
		if err := pool.QueryRow(context.Background(), `SELECT count(*) FROM context_projects, jsonb_object_keys(COALESCE(sync_cursor->'holds', '{}')) WHERE id = $1::uuid`, p.ID).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	// Somebody has a mapping of the last page.
	other, err := pool.Begin(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = other.Rollback(context.Background()) }()
	if _, err := other.Exec(context.Background(), `SELECT 1 FROM context_project_sync_map WHERE project_id = $1::uuid AND entity_kind = 'issue' AND forge_id = $2 FOR UPDATE`, p.ID, all/5); err != nil {
		t.Fatal(err)
	}
	ctx, gone := context.WithCancel(context.Background())
	defer gone()
	done := make(chan error, 1)
	var res ResetResult
	go func() {
		var err error
		res, err = resolver.ResetStamps(ctx, p, "", store.APIStamp("", "f839"))
		done <- err
	}()
	testdb.NewLockWatcher(t, pool).Wait(t, 1)
	gone()
	if err := <-done; !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "ended after "+strconv.Itoa(res.Reset)+" mappings") {
		t.Errorf("the reset whose caller went: %+v %v", res, err)
	}
	if left := stamped(t, pool, p); res.Reset == 0 || left != all-res.Reset || held() != 0 {
		t.Errorf("after it: %+v, %d mappings with their stamp, %d legs held", res, left, held())
	}
	if err := other.Rollback(context.Background()); err != nil {
		t.Fatal(err)
	}
	r, err := resolver.ResetStamps(context.Background(), p, "", store.APIStamp("", "f839"))
	if err != nil || r.Reset != all-res.Reset || stamped(t, pool, p) != 0 || held() != 2 {
		t.Errorf("the reset asked for again: %+v %v, %d legs held", r, err, held())
	}
}

// A PATCH that sets the mappings aside between two pages takes them out of what the
// reset reads. It leaves none with its stamp, so the reset has them all.
func TestAStampResetOfAProjectHasTheMappingsASwitchSetsAside(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	ctx := context.Background()
	pool := testdb.SetupTestDB(t)
	p := lockOrderProject(t, pool, "f839s")
	stampedMappings(t, pool, p, 10)
	if _, _, err := store.UpdateProject(ctx, pool, p.ID, nil, lockOrderForge(lockOrderB), store.ForgeHistoryNew); err != nil {
		t.Fatal(err)
	}
	var aside int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM context_project_sync_map WHERE project_id = $1::uuid AND entity_kind LIKE '%@%'`, p.ID).Scan(&aside); err != nil {
		t.Fatal(err)
	}
	if left := stamped(t, pool, p); aside != 10 || left != 0 {
		t.Errorf("%d mappings set aside, %d of them with the stamp of the other forge", aside, left)
	}
}

// TestAStampResetOfAProjectMeasure measures how long a write of a mapped block
// waits beside the writers of all mappings of its project, at the sizes
// CTX_F839_MAPPINGS names (skipped without it). Measurement only; it runs on a
// tree before the reset in pages as well.
//
//	CTX_TEST_PG_IMAGE=pgvector-timescaledb:pg18 CTX_F839_MAPPINGS=100000,1000000 go test -tags=integration ./internal/forge/ -run TestAStampResetOfAProjectMeasure -count=1 -v -timeout 60m
func TestAStampResetOfAProjectMeasure(t *testing.T) {
	sizes := os.Getenv("CTX_F839_MAPPINGS")
	if sizes == "" {
		t.Skip("CTX_F839_MAPPINGS unset: measurement only")
	}
	ctx := context.Background()
	for size := range strings.SplitSeq(sizes, ",") {
		t.Run(size, func(t *testing.T) {
			n, err := strconv.Atoi(size)
			if err != nil {
				t.Fatal(err)
			}
			pool := testdb.SetupTestDB(t)
			p := lockOrderProject(t, pool, "f839m")
			if _, err := pool.Exec(ctx, `DROP INDEX IF EXISTS idx_embedding_hnsw, idx_blocks_guard_keys`); err != nil { // no part in this, and slow to fill
				t.Fatal(err)
			}
			seeding := time.Now()
			stampedMappings(t, pool, p, n)
			t.Logf("seeded in %s", time.Since(seeding).Round(time.Second))
			if _, err := pool.Exec(ctx, `VACUUM ANALYZE context_project_sync_map, context_blocks`); err != nil {
				t.Fatal(err)
			}
			block := blockOf(t, pool, p, 1)
			for _, w := range []struct {
				name string
				do   func() (int, error)
			}{
				{"nothing beside it", func() (int, error) { time.Sleep(2 * time.Second); return 0, nil }},
				{"a stamp reset", func() (int, error) {
					r, err := NewResolver(pool, nil).ResetStamps(ctx, p, "", store.APIStamp("", "f839"))
					return r.Reset, err
				}},
				{"the reset asked for again", func() (int, error) {
					r, err := NewResolver(pool, nil).ResetStamps(ctx, p, "", store.APIStamp("", "f839"))
					return r.Reset, err
				}},
				{"forge_history new", func() (int, error) {
					_, _, err := store.UpdateProject(ctx, pool, p.ID, nil, lockOrderForge(lockOrderB), store.ForgeHistoryNew)
					return n, err
				}},
				{"the project's delete", func() (int, error) { _, err := store.DeleteProject(ctx, pool, p.ID); return n, err }},
			} {
				stop, waits := make(chan struct{}), make(chan []time.Duration, 1)
				go func() {
					var took []time.Duration
					for {
						select {
						case <-stop:
							waits <- took
							return
						default:
						}
						start := time.Now()
						if _, err := pool.Exec(ctx, writeMapped, block); err != nil {
							t.Errorf("a write beside %s: %v", w.name, err)
						}
						took = append(took, time.Since(start))
						time.Sleep(2 * time.Millisecond)
					}
				}()
				time.Sleep(100 * time.Millisecond)
				start := time.Now()
				changed, err := w.do()
				whole := time.Since(start)
				close(stop)
				took := <-waits
				if err != nil {
					t.Fatalf("%s: %v", w.name, err)
				}
				slices.Sort(took)
				t.Logf("MEASURE mappings=%d, %s: %d changed in %s; %d writes beside it, median %s, 99 of 100 within %s, longest %s", n, w.name, changed, whole.Round(time.Millisecond),
					len(took), took[len(took)/2].Round(100*time.Microsecond), took[len(took)*99/100].Round(100*time.Microsecond), took[len(took)-1].Round(100*time.Microsecond))
			}
		})
	}
}

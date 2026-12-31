//go:build integration

// Migration 213 (issue #509): context_project_sync_map.ahead is false exactly
// while there is nothing of the block to push, whoever wrote the block or the
// mapping, and the candidates of a push, the gated and the flagged mappings are
// read on indexes of their own.
//
//	go test -tags=integration -p 1 ./internal/store/ -run 'TestMigration213|TestSyncMap' -count=1 -v
package store_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/blocktype"
	"github.com/GottZ/ctx/internal/pgxdb"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

var m213Indexes = []string{"idx_sync_map_ahead", "idx_sync_map_conflict", "idx_sync_map_gated"}

// aheadTruth is what context_project_sync_map.ahead has to say, spelled out
// here and not taken from the package.
const aheadTruth = `NOT b.is_archived AND (m.forge_id = 0 OR m.synced_at <> b.updated_at AND m.synced_at <> 'infinity')`

// wantAheadInStep checks the column of every mapping of the store.
func wantAheadInStep(t *testing.T, pool *pgxpool.Pool, when string) {
	t.Helper()
	var lost, spare int
	if err := pool.QueryRow(context.Background(), `SELECT count(*) FILTER (WHERE NOT m.ahead AND (`+aheadTruth+`)), count(*) FILTER (WHERE m.ahead AND NOT (`+aheadTruth+`))
		FROM context_project_sync_map m JOIN context_blocks b ON b.id = m.block_id`).Scan(&lost, &spare); err != nil {
		t.Fatal(err)
	}
	if lost != 0 || spare != 0 {
		t.Errorf("%s: %d mappings are ahead and do not say so (never pushed), %d say so and are not", when, lost, spare)
	}
}

// saysAhead is the mark of the block's mapping.
func saysAhead(t *testing.T, pool *pgxpool.Pool, block string) (ahead bool) {
	t.Helper()
	if err := pool.QueryRow(context.Background(), `SELECT ahead FROM context_project_sync_map WHERE block_id = $1::uuid`, block).Scan(&ahead); err != nil {
		t.Fatal(err)
	}
	return ahead
}

// m213Project is a project of a tenant of its own.
func m213Project(t *testing.T, pool *pgxpool.Pool, slug string) (tenant string, p store.ProjectRow) {
	t.Helper()
	ctx := context.Background()
	tn, err := store.CreateTenant(ctx, pool, slug, slug)
	if err != nil {
		t.Fatal(err)
	}
	row, _, err := store.CreateProject(ctx, pool, store.CreateProjectParams{TenantID: tn.ID, ScopeName: slug + ":repo", Identity: "github:o/" + slug})
	if err != nil {
		t.Fatal(err)
	}
	return tn.ID, *row
}

// m213Seed is one mapping of each kind in the scope of the project, by hand: it
// runs on a schema before 213 as well. The names say how each stands.
func m213Seed(t *testing.T, pool *pgxpool.Pool, p store.ProjectRow) {
	t.Helper()
	for i, m := range []struct{ name, forgeID, synced, archived, conflict string }{
		{"in sync", "1", "b.updated_at", "false", "false"},
		{"in sync too", "2", "b.updated_at", "false", "false"},
		{"written", "3", "b.updated_at - interval '1 minute'", "false", "false"},
		{"written by an older transaction", "4", "b.updated_at + interval '1 minute'", "false", "false"},
		{"no version", "5", "'-infinity'", "false", "false"},
		{"gated", "6", "'infinity'", "false", "false"},
		{"flagged", "7", "now()", "false", "true"},
		{"draft", "0", "b.updated_at", "false", "false"},
		{"archived", "8", "'-infinity'", "true", "false"},
		{"archived draft", "0", "b.updated_at", "true", "false"},
	} {
		kind := []string{"issue", "comment"}[i%2]
		if m.name == "draft" {
			kind = "issue"
		}
		if _, err := pool.Exec(context.Background(), `WITH b AS (INSERT INTO context_blocks (category, title, content, scope, type_name, is_archived, updated_at)
			  VALUES ('issue', $1, 'text', $2, $3, `+m.archived+`, now() - interval '1 hour') RETURNING id, updated_at)
			INSERT INTO context_project_sync_map (project_id, entity_kind, forge_id, block_id, base_hash, conflict, synced_at)
			SELECT $4::uuid, $3, `+m.forgeID+`, b.id, 'base', `+m.conflict+`, `+m.synced+` FROM b`, m.name, p.Scope, kind, p.ID); err != nil {
			t.Fatal(err)
		}
	}
}

// m213Candidates are the titles of the blocks a push of the project lists.
func m213Candidates(t *testing.T, pool *pgxpool.Pool, p store.ProjectRow) []string {
	t.Helper()
	ctx := context.Background()
	var out []string
	issues, err := store.ListIssuePushCandidates(ctx, pool, p.ID, 100)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range issues {
		out = append(out, c.Block.Title)
	}
	comments, err := store.ListCommentPushCandidates(ctx, pool, p.ID, 100)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range comments {
		var title string
		if err := pool.QueryRow(ctx, `SELECT title FROM context_blocks WHERE id = $1::uuid`, c.BlockID).Scan(&title); err != nil {
			t.Fatal(err)
		}
		out = append(out, title)
	}
	slices.Sort(out)
	return out
}

func wantIndexes213(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	got := readIndexes(t, pool, append([]string{"idx_sync_map_conflict_new"}, m213Indexes...)...)
	for _, name := range m213Indexes {
		if r := got[name]; !r.valid || r.def != m210Def(name) {
			t.Errorf("%s: valid=%v, definition\n %s\nwant\n %s", name, r.valid, r.def, m210Def(name))
		}
	}
	if len(got) != len(m213Indexes) {
		t.Errorf("an unfinished successor is left: %v", got)
	}
}

func TestMigration213(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	ctx := context.Background()

	t.Run("a store without mappings gets the indexes from the file", func(t *testing.T) {
		pool := testdb.SetupTestDB(t)
		wantIndexes213(t, pool)
		settle(t, pool, true, 0)
	})

	t.Run("a store with mappings", func(t *testing.T) {
		pool := testdb.SetupTestDBUpTo(t, 212)
		_, p := m213Project(t, pool, "m213")
		m213Seed(t, pool, p)
		want := []string{"draft", "no version", "written", "written by an older transaction"}
		if err := store.RunMigrations(ctx, pool); err != nil {
			t.Fatal(err)
		}
		var unmarked int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM context_project_sync_map WHERE NOT ahead`).Scan(&unmarked); err != nil || unmarked != 0 {
			t.Errorf("the file took %d marks away, %v; want none", unmarked, err)
		}
		if got := m213Candidates(t, pool, p); !slices.Equal(got, want) {
			t.Errorf("before the daemon's step a push lists %q, want %q", got, want)
		}

		// Beside a writer of one mapping the step does the others.
		held, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := held.Exec(ctx, `SELECT 1 FROM context_project_sync_map m JOIN context_blocks b ON b.id = m.block_id WHERE b.title = 'in sync' FOR UPDATE OF m`); err != nil {
			t.Fatal(err)
		}
		if n, err := store.SettleSyncMapAhead(ctx, pool); n != 4 || err == nil || !strings.Contains(err.Error(), "1 mappings") {
			t.Errorf("beside a writer of a mapping %d changed, %v; want 4 and an error for the one", n, err)
		}
		if err := held.Rollback(ctx); err != nil {
			t.Fatal(err)
		}
		if n, err := store.SettleSyncMapAhead(ctx, pool); n != 1 || err != nil {
			t.Errorf("%d changed, %v; want the last one", n, err)
		}
		wantAheadInStep(t, pool, "after the daemon's step")
		if got := m213Candidates(t, pool, p); !slices.Equal(got, want) {
			t.Errorf("with the marks a push lists %q, want %q", got, want)
		}

		settle(t, pool, false, 0) // contract.build_indexes off
		snap, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := snap.Exec(ctx, `SELECT count(*) FROM context_project_sync_map`); err != nil {
			t.Fatal(err)
		}
		if n, err := store.SettleIndexes(ctx, pool, true, 0); n != 2 || err == nil || !strings.Contains(err.Error(), "idx_sync_map_conflict_new") {
			t.Errorf("beside a reader: %d settled, %v; want the two new ones and an error for the one that takes a name", n, err)
		}
		if r := readIndexes(t, pool, "idx_sync_map_conflict")["idx_sync_map_conflict"]; !r.valid {
			t.Error("the flagged ones have no index meanwhile")
		}
		if err := snap.Rollback(ctx); err != nil {
			t.Fatal(err)
		}
		settle(t, pool, true, 1)
		wantIndexes213(t, pool)
		settle(t, pool, true, 0)
		if got := m213Candidates(t, pool, p); !slices.Equal(got, want) {
			t.Errorf("with the indexes a push lists %q, want %q", got, want)
		}
		if n, err := store.GatedCount(ctx, pool, p.ID, p.Scope); n != 1 || err != nil {
			t.Errorf("gated %d, %v; want 1", n, err)
		}

		// What no trigger saw is found in both directions.
		m212Exec(t, pool, `SET session_replication_role = replica; UPDATE context_project_sync_map SET ahead = NOT ahead; SET session_replication_role = origin`)
		if n, err := store.SettleSyncMapAhead(ctx, pool); n != 10 || err != nil {
			t.Errorf("%d changed, %v; want all 10", n, err)
		}
		wantAheadInStep(t, pool, "after writes past the triggers")
	})

	// A dump holds ACCESS SHARE on every table to its end.
	t.Run("beside a dump the file gives up after its lock_timeout", func(t *testing.T) {
		pool := testdb.SetupTestDBUpTo(t, 212)
		_, p := m213Project(t, pool, "m213")
		m213Seed(t, pool, p)
		dump, err := pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = dump.Rollback(ctx) }()
		if _, err := dump.Exec(ctx, `LOCK TABLE context_blocks, context_project_sync_map IN ACCESS SHARE MODE`); err != nil {
			t.Fatal(err)
		}
		took, waited := testdb.MeasureWait(t, m18xLockTimeout, func() (_, _ time.Duration) {
			since, start := testdb.ServerClock(t, pool), time.Now()
			err := store.RunMigrations(ctx, pool)
			took := time.Since(start)
			var pgErr *pgconn.PgError
			if !errors.As(err, &pgErr) || pgErr.Code != "55P03" {
				t.Fatalf("beside the dump: %v; want 55P03", err)
			}
			if took > 10*time.Second {
				t.Errorf("it gave up after %s, want about %s", took, m18xLockTimeout)
			}
			return took, since()
		})
		if took < m18xLockTimeout {
			t.Errorf("it gave up after %s, %s by the server's clock, want about the %s of the lock_timeout and no less", took, waited, m18xLockTimeout)
		}
		var there bool
		if err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_attribute WHERE attrelid = 'context_project_sync_map'::regclass AND attname = 'ahead')
			OR EXISTS (SELECT 1 FROM pg_trigger WHERE tgname = 'trg_block_sync_ahead') OR EXISTS (SELECT 1 FROM _migrations WHERE version = 213)`).Scan(&there); err != nil || there {
			t.Errorf("the refused file left something: %v, %v", there, err)
		}
		if err := dump.Rollback(ctx); err != nil {
			t.Fatal(err)
		}
		if err := store.RunMigrations(ctx, pool); err != nil {
			t.Fatalf("the next start: %v", err)
		}
		if _, err := store.SettleSyncMapAhead(ctx, pool); err != nil {
			t.Fatal(err)
		}
		settle(t, pool, true, len(m213Indexes))
		wantIndexes213(t, pool)
		wantAheadInStep(t, pool, "after the next start")
	})
}

// TestMigration213BesideAPull: a pull of a new issue reads the mappings and then
// writes a block, against the order the file takes the two tables in. The file
// lets it through, and neither ends with 40P01 (an instance of an older release
// pulls while this one starts).
func TestMigration213BesideAPull(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupTestDBUpTo(t, 212)
	ctx := context.Background()
	_, p := m213Project(t, pool, "m213")
	pull, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = pull.Rollback(ctx) }()
	if _, _, err := store.LockForgeEntity(ctx, pull, p.ID, "issue", 5); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- store.RunMigrations(ctx, pool) }()
	testdb.NewLockWatcher(t, pool).Wait(t, 1)
	b, err := store.InsertIssueBlock(ctx, pull, store.IssueFields{Scope: p.Scope, Title: "pulled", Content: "x"}, []string{p.Scope})
	if err != nil {
		t.Fatalf("the pull: %v", err)
	}
	if err := store.InsertSyncMap(ctx, pull, store.SyncMap{ProjectID: p.ID, EntityKind: "issue", ForgeID: 5, BlockID: b.ID, BaseHash: "base"}); err != nil {
		t.Fatalf("the pull: %v", err)
	}
	if err := pull.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatalf("the start: %v", err)
	}
	if _, err := store.SettleSyncMapAhead(ctx, pool); err != nil {
		t.Fatal(err)
	}
	wantAheadInStep(t, pool, "after both")
}

// TestMigration213BesideAnAutovacuum: an autovacuum of the mappings gives way to
// the start after PostgreSQL's deadlock_timeout of a second. Without the file's
// first lock no wait of it was that long, and every start failed with 55P03 until
// the vacuum was done.
func TestMigration213BesideAnAutovacuum(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupTestDBUpTo(t, 212)
	ctx := context.Background()
	seedSyncMaps(t, pool, "m213v", "4000")
	// One page, then a pause: it runs for as long as the test does.
	syncMapExec(t, pool,
		`ALTER TABLE context_project_sync_map SET (autovacuum_vacuum_cost_delay = 100, autovacuum_vacuum_cost_limit = 1, autovacuum_vacuum_threshold = 1, autovacuum_vacuum_scale_factor = 0, autovacuum_analyze_threshold = 1000000000)`,
		`ALTER SYSTEM SET autovacuum_naptime = '1s'`, `SELECT pg_reload_conf()`,
		`UPDATE context_project_sync_map SET metadata = metadata || '{"written": true}'`)
	defer syncMapExec(t, pool, `ALTER SYSTEM RESET autovacuum_naptime`, `SELECT pg_reload_conf()`)
	running := func() (n int) {
		t.Helper()
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity WHERE backend_type = 'autovacuum worker'
			AND query LIKE '%context_project_sync_map%' AND datname = current_database()`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	for end := time.Now().Add(time.Minute); running() == 0; time.Sleep(50 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("no autovacuum of the mappings came")
		}
	}
	start := time.Now()
	if err := store.RunMigrations(ctx, pool); err != nil {
		t.Fatalf("the start beside the autovacuum: %v after %s", err, time.Since(start).Round(time.Millisecond))
	}
	if took := time.Since(start); took < 900*time.Millisecond {
		t.Errorf("the start took %s: it did not meet the autovacuum", took)
	}
}

// m213Pulled makes an issue of the project with a mapping in sync, as a pull
// does: both in one transaction.
func m213Pulled(t *testing.T, pool *pgxpool.Pool, p store.ProjectRow, title string, number int64) string {
	t.Helper()
	ctx := context.Background()
	var id string
	if err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		b, err := store.InsertIssueBlock(ctx, tx, store.IssueFields{Scope: p.Scope, Title: title, Content: "text"}, []string{p.Scope})
		if err != nil {
			return err
		}
		id = b.ID
		return store.InsertSyncMap(ctx, tx, store.SyncMap{ProjectID: p.ID, EntityKind: "issue", ForgeID: number, BlockID: id, BaseHash: "base", BaseFields: json.RawMessage(`{"title":"t"}`)})
	}); err != nil {
		t.Fatal(err)
	}
	return id
}

// m213Reset is the reset of the forge stamps of p's mappings, one page, in tx,
// with stamped given a stamp to reset first.
func m213Reset(ctx context.Context, pool *pgxpool.Pool, tx pgx.Tx, p store.ProjectRow, stamped string) error {
	if stamped != "" {
		if _, err := pool.Exec(ctx, `UPDATE context_project_sync_map SET forge_updated_at = now() WHERE block_id = $1::uuid`, stamped); err != nil {
			return err
		}
	}
	page, last, err := store.NextStamped(ctx, pool, p.ID, store.StampedMapping{})
	if err != nil {
		return err
	}
	if n, err := store.ResetForgeStamps(ctx, tx, p.ID, page); err != nil || n == 0 || !last {
		return fmt.Errorf("the reset changed %d mappings, the last page %v: %w", n, last, err)
	}
	return nil
}

// TestSyncMapAheadFollowsEveryWriter: every way a block of a mapping and the
// mapping itself are written, by the production code; then by hand, as an
// instance of an older release beside this schema or an operator writes them.
// After each step the column of every mapping of the store is what block and
// base say. internal/testdb checks the same at the end of every other test.
func TestSyncMapAheadFollowsEveryWriter(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	tenant, p := m213Project(t, pool, "m213w")
	const other = "m213w:other"
	if _, err := store.AssignTenantScope(ctx, pool, tenant, other, nil); err != nil {
		t.Fatal(err)
	}
	writable := []string{p.Scope, other}
	reg := blocktype.NewRegistry()
	reg.Boot(ctx, pool)
	set := reg.SnapshotForTenant(ctx, tenant)
	number := int64(100)
	tx := func(f func(tx pgx.Tx, id string) error) func(*testing.T, string) {
		return func(t *testing.T, id string) {
			t.Helper()
			if err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error { return f(tx, id) }); err != nil {
				t.Fatal(err)
			}
		}
	}
	hand := func(sql string) func(*testing.T, string) {
		return tx(func(tx pgx.Tx, id string) error { _, err := tx.Exec(ctx, sql, id); return err })
	}
	update := func(d store.UpdateBlockData) func(*testing.T, string) {
		return func(t *testing.T, id string) {
			t.Helper()
			if b, _, err := store.UpdateBlock(ctx, pool, id, d, writable); err != nil || b == nil {
				t.Fatalf("update: %v, %v", b, err)
			}
		}
	}
	must := func(t *testing.T, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	text, moved := "text of another length", other
	holds, not := func(*store.Block) string { return "sent" }, func(*store.Block) string { return "written meanwhile" }
	at := func(tx pgx.Tx, id string) (u time.Time, err error) {
		err = tx.QueryRow(ctx, `SELECT updated_at FROM context_blocks WHERE id = $1::uuid FOR NO KEY UPDATE`, id).Scan(&u)
		return u, err
	}
	edited, gated, flagged, draft := update(store.UpdateBlockData{Content: &text}),
		hand(`UPDATE context_project_sync_map SET synced_at = 'infinity' WHERE block_id = $1::uuid`),
		tx(func(tx pgx.Tx, id string) error { return store.FlagSyncMapConflict(ctx, tx, id, time.Now(), nil) }),
		hand(`UPDATE context_project_sync_map SET forge_id = 0 WHERE block_id = $1::uuid`)
	none := func(*testing.T, string) {}
	resolve := func(r store.SyncMapResolution) func(*testing.T, string) {
		return tx(func(tx pgx.Tx, id string) error {
			ok, err := store.ResolveSyncMapConflict(ctx, tx, id, r)
			if err == nil && !ok {
				err = errors.New("not flagged")
			}
			return err
		})
	}

	for _, c := range []struct {
		name          string
		before, write func(*testing.T, string)
		ahead         bool
	}{
		{"pulled", none, none, false},

		// The writers of a block.
		{"an update of the text", none, edited, true},
		{"an update of the tags", none, update(store.UpdateBlockData{Tags: []string{"a"}}), true},
		{"an update of the metadata", none, update(store.UpdateBlockData{Metadata: map[string]any{"k": "v"}}), true},
		{"a move to another scope", none, update(store.UpdateBlockData{Scope: &moved}), true},
		{"an issue update", none, tx(func(tx pgx.Tx, id string) error {
			_, err := store.UpdateIssueBlock(ctx, tx, id, store.IssueUpdate{Content: &text}, set, writable)
			return err
		}), true},
		{"a parent", none, tx(func(tx pgx.Tx, id string) error {
			parent, err := store.InsertIssueBlock(ctx, tx, store.IssueFields{Scope: p.Scope, Title: "a parent", Content: "x"}, writable)
			if err != nil {
				return err
			}
			return store.PutBlockParent(ctx, tx, id, parent.ID, writable)
		}), true},
		{"the archive of a block that is ahead", edited, func(t *testing.T, id string) {
			_, err := store.DeleteBlock(ctx, pool, id, writable)
			must(t, err)
		}, false},
		{"a guard resolution that archives", edited, func(t *testing.T, id string) {
			_, err := store.GuardResolve(ctx, pool, id, "archive", writable)
			must(t, err)
		}, false},
		{"a guard resolution that keeps", none, func(t *testing.T, id string) {
			_, err := store.GuardResolve(ctx, pool, id, "keep", writable)
			must(t, err)
		}, true},
		{"a guard resolution of several", none, func(t *testing.T, id string) {
			second := m213Pulled(t, pool, p, "second of "+t.Name(), number+1)
			hand(`UPDATE context_blocks SET guard_status = 'possible_duplicate' WHERE id = $1::uuid`)(t, id)
			hand(`UPDATE context_blocks SET guard_status = 'possible_duplicate' WHERE id = $1::uuid`)(t, second)
			got, skipped, err := store.GuardResolveBatch(ctx, pool, []string{id, second}, "keep", writable)
			must(t, err)
			if len(got) != 2 {
				t.Fatalf("resolved %d, skipped %v", len(got), skipped)
			}
			if !saysAhead(t, pool, second) {
				t.Error("the second one is not ahead")
			}
		}, true},
		{"the forge state stamped", none, tx(func(tx pgx.Tx, id string) error {
			return store.StampForgeState(ctx, tx, id, json.RawMessage(`{"state":"closed"}`))
		}), false},
		{"a vector", none, func(t *testing.T, id string) {
			must(t, store.StoreEmbedding(ctx, pool, id, "test-embed", make([]float32, 1024)))
		}, false},

		// The writers of a mapping.
		{"a base at the version the pull wrote", edited, tx(func(tx pgx.Tx, id string) error {
			u, err := at(tx, id)
			if err != nil {
				return err
			}
			return store.UpdateSyncMapBase(ctx, tx, id, "next", nil, nil, &u)
		}), false},
		{"a base the block has moved past", none, tx(func(tx pgx.Tx, id string) error {
			return store.UpdateSyncMapBase(ctx, tx, id, "next", nil, nil, nil)
		}), true},
		{"a push advance that holds", edited, tx(func(tx pgx.Tx, id string) error {
			_, _, err := store.AdvancePushBase(ctx, tx, id, "base", "sent", nil, nil, true, holds)
			return err
		}), false},
		{"a push advance over a write meanwhile", edited, tx(func(tx pgx.Tx, id string) error {
			_, _, err := store.AdvancePushBase(ctx, tx, id, "base", "sent", nil, nil, true, not)
			return err
		}), true},
		{"a created issue", draft, func(t *testing.T, id string) {
			must(t, store.FinalizePushCreateIssue(ctx, pool, p.ID, id, number+500, "sent", nil, nil, holds))
		}, false},
		{"a created issue, written meanwhile", draft, func(t *testing.T, id string) {
			must(t, store.FinalizePushCreateIssue(ctx, pool, p.ID, id, number+500, "sent", nil, nil, not))
		}, true},
		{"a draft", none, draft, true},
		{"the gate over a version not taken in", edited, func(t *testing.T, id string) {
			must(t, store.GateSyncMap(ctx, pool, id, "unread", nil))
		}, false},
		{"the gate over an entity that is gone", edited, func(t *testing.T, id string) {
			_, err := store.GateMissingEntity(ctx, pool, id, "base", nil)
			must(t, err)
		}, false},
		{"an edit behind the gate", gated, edited, false},
		{"the gate opened", gated, tx(func(tx pgx.Tx, id string) error {
			_, err := store.OpenPullGate(ctx, tx, id)
			return err
		}), true},
		{"a flag resolved to the local version", flagged, resolve(store.SyncMapResolution{BaseHash: "forge"}), true},
		{"a flag resolved to the remote version", flagged, resolve(store.SyncMapResolution{BaseHash: "forge", PullGate: true}), false},
		{"a stamp reset", none, tx(func(tx pgx.Tx, id string) error { return m213Reset(ctx, pool, tx, p, id) }), false},
		{"a stamp reset of one that is ahead", edited, tx(func(tx pgx.Tx, id string) error { return m213Reset(ctx, pool, tx, p, id) }), true},

		// By hand.
		{"a write that leaves updated_at", none, hand(`UPDATE context_blocks SET quality_score = 0.5 WHERE id = $1::uuid`), false},
		{"archived and back, updated_at left", edited, func(t *testing.T, id string) {
			hand(`UPDATE context_blocks SET is_archived = true WHERE id = $1::uuid`)(t, id)
			wantAheadInStep(t, pool, "archived")
			hand(`UPDATE context_blocks SET is_archived = false WHERE id = $1::uuid`)(t, id)
		}, true},
		{"written and set back in one transaction", none, tx(func(tx pgx.Tx, id string) error {
			var was time.Time
			if err := tx.QueryRow(ctx, `SELECT updated_at FROM context_blocks WHERE id = $1::uuid`, id).Scan(&was); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `UPDATE context_blocks SET updated_at = now() WHERE id = $1::uuid`, id); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, `UPDATE context_blocks SET updated_at = $2 WHERE id = $1::uuid`, id, was)
			return err
		}), false},
		{"the mark taken away by hand", edited, hand(`UPDATE context_project_sync_map SET ahead = false WHERE block_id = $1::uuid`), true},
		{"the mark set by hand", none, hand(`UPDATE context_project_sync_map SET ahead = true WHERE block_id = $1::uuid`), false},
		{"moved to a block that was written since", none, tx(func(tx pgx.Tx, id string) error {
			b, err := store.InsertIssueBlock(ctx, tx, store.IssueFields{Scope: p.Scope, Title: "taken over", Content: "x"}, writable)
			if err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `UPDATE context_blocks SET updated_at = now() + interval '1 second' WHERE id = $1::uuid`, b.ID); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `UPDATE context_project_sync_map SET block_id = $2::uuid WHERE block_id = $1::uuid`, id, b.ID); err != nil {
				return err
			}
			_, err = tx.Exec(ctx, `UPDATE context_project_sync_map SET metadata = jsonb_build_object('was', $1::text) WHERE block_id = $2::uuid`, id, b.ID)
			return err
		}), true},
	} {
		t.Run(c.name, func(t *testing.T) {
			number += 10
			id := m213Pulled(t, pool, p, t.Name(), number)
			c.before(t, id)
			wantAheadInStep(t, pool, "before it")
			c.write(t, id)
			wantAheadInStep(t, pool, "after it")
			var ahead bool
			if err := pool.QueryRow(ctx, `SELECT ahead FROM context_project_sync_map WHERE block_id = $1::uuid OR metadata->>'was' = $1::text`, id).Scan(&ahead); err != nil {
				t.Fatal(err)
			}
			if ahead != c.ahead {
				t.Errorf("ahead %v, want %v", ahead, c.ahead)
			}
		})
	}

	t.Run("the mappings set aside and taken up", func(t *testing.T) {
		r := store.ForgeRepository{Target: "t", ID: "1"}
		must(t, store.RecordForgeRepository(ctx, pool, p.ID, r, false))
		forge := func(repo string) json.RawMessage {
			return json.RawMessage(`{"type":"github","owner":"o","repo":"` + repo + `"}`)
		}
		_, _, err := store.UpdateProject(ctx, pool, p.ID, nil, forge("first"), "")
		must(t, err)
		_, _, err = store.UpdateProject(ctx, pool, p.ID, nil, forge("second"), store.ForgeHistoryNew)
		must(t, err)
		wantAheadInStep(t, pool, "set aside")
		must(t, store.RecordForgeRepository(ctx, pool, p.ID, r, false))
		wantAheadInStep(t, pool, "taken up")
	})
}

// TestSyncMapAheadBesideAWriter: a write of the block and one of its mapping
// that overlap leave no mapping that is ahead and does not say so. Each case is
// the order the two take the rows in; the second waits, or does not see the
// first.
func TestSyncMapAheadBesideAWriter(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	_, p := m213Project(t, pool, "m213b")
	const edit = `UPDATE context_blocks SET content = content || '.', updated_at = clock_timestamp() WHERE id = $1::uuid`
	// The base of the version the block has now, without its lock.
	const base = `UPDATE context_project_sync_map SET synced_at = (SELECT updated_at FROM context_blocks WHERE id = $1::uuid) WHERE block_id = $1::uuid`
	const mapIt = `INSERT INTO context_project_sync_map (project_id, entity_kind, forge_id, block_id, base_hash, synced_at)
		SELECT p.id, 'issue', 7, b.id, 'base', b.updated_at FROM context_blocks b JOIN context_projects p ON p.scope = b.scope WHERE b.id = $1::uuid`
	const unmapIt = `DELETE FROM context_project_sync_map WHERE block_id = $1::uuid`
	for _, c := range []struct {
		name, before, first string
		second              [][]string // the statements of each transaction
		waits               bool
	}{
		{"the base while the block's write is open", edit, edit, [][]string{{base}}, true},
		{"the block while the base's write is open", edit, base, [][]string{{edit}}, true},
		{"a new mapping while the block's write is open", unmapIt, edit, [][]string{{mapIt}}, false},
		{"a new mapping and its base while the block's write is open", unmapIt, edit, [][]string{{mapIt, base}}, false},
		{"a new mapping, then its base, while the block's write is open", unmapIt, edit, [][]string{{mapIt}, {base}}, false},
		{"the block while a new mapping is open", unmapIt, mapIt, [][]string{{edit}}, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			id := m213Pulled(t, pool, p, t.Name(), 7)
			defer m212Exec(t, pool, `DELETE FROM context_blocks WHERE id = '`+id+`'`)
			if _, err := pool.Exec(ctx, c.before, id); err != nil {
				t.Fatal(err)
			}
			watch := testdb.NewLockWatcher(t, pool)
			open, err := pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = open.Rollback(ctx) }()
			if _, err := open.Exec(ctx, c.first, id); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() {
				var errs []error
				for _, stmts := range c.second {
					errs = append(errs, pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
						for _, sql := range stmts {
							if _, err := tx.Exec(ctx, sql, id); err != nil {
								return err
							}
						}
						return nil
					}))
				}
				done <- errors.Join(errs...)
			}()
			if c.waits {
				watch.Wait(t, 1)
			} else if err := <-done; err != nil {
				t.Fatal(err)
			}
			if err := open.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			if c.waits {
				if err := <-done; err != nil {
					t.Fatal(err)
				}
			}
			var lost bool
			if err := pool.QueryRow(ctx, `SELECT NOT m.ahead AND (`+aheadTruth+`) FROM context_project_sync_map m JOIN context_blocks b ON b.id = m.block_id WHERE b.id = $1::uuid`, id).Scan(&lost); err != nil {
				t.Fatal(err)
			}
			if lost {
				t.Error("the write is never pushed: the mapping does not say that it is ahead")
			}
		})
	}
}

// TestSyncMapAheadUnderRandomWriters: transactions of one to four random writes
// of a few blocks and their mappings, some rolled back to a savepoint, side by
// side. They take the rows in no order, so some end in a deadlock and count for
// nothing. At no time is a mapping ahead without saying so.
func TestSyncMapAheadUnderRandomWriters(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	_, p := m213Project(t, pool, "m213r")
	var ids []string
	for i := range 6 {
		ids = append(ids, m213Pulled(t, pool, p, fmt.Sprintf("issue %d", i), int64(i+1)))
	}
	writes := []string{
		`UPDATE context_blocks SET content = content || '.', updated_at = clock_timestamp() WHERE id = $1::uuid`,
		`UPDATE context_blocks SET is_archived = NOT is_archived WHERE id = $1::uuid`,
		`SELECT 1 FROM context_blocks WHERE id = $1::uuid FOR NO KEY UPDATE`,
		`UPDATE context_project_sync_map SET synced_at = (SELECT updated_at FROM context_blocks WHERE id = $1::uuid) WHERE block_id = $1::uuid`,
		`UPDATE context_project_sync_map SET synced_at = CASE WHEN synced_at = 'infinity' THEN '-infinity' ELSE 'infinity' END::timestamptz WHERE block_id = $1::uuid`,
		`UPDATE context_project_sync_map SET ahead = false WHERE block_id = $1::uuid`,
		`DELETE FROM context_project_sync_map WHERE block_id = $1::uuid`,
		`INSERT INTO context_project_sync_map (project_id, entity_kind, forge_id, block_id, base_hash, synced_at)
		   SELECT p.id, 'issue', 7, b.id, 'base', b.updated_at FROM context_blocks b JOIN context_projects p ON p.scope = b.scope WHERE b.id = $1::uuid ON CONFLICT DO NOTHING`,
	}
	// A deadlock is looked for at once: after the default second it holds up
	// every other writer of these few rows.
	quick := testdb.WithSessionSettings(t, pool, map[string]string{"deadlock_timeout": "2ms"})
	var committed, deadlocks atomic.Int64
	var wg sync.WaitGroup
	end := time.Now().Add(3 * time.Second)
	for w := range 8 {
		wg.Go(func() {
			r := rand.New(rand.NewPCG(uint64(w), 213))
			for time.Now().Before(end) {
				err := pgx.BeginFunc(ctx, quick, func(tx pgx.Tx) error {
					id := ids[r.IntN(len(ids))]
					for range 1 + r.IntN(4) {
						if r.IntN(4) == 0 {
							id = ids[r.IntN(len(ids))]
						}
						sub, err := tx.Begin(ctx)
						if err != nil {
							return err
						}
						if _, err := sub.Exec(ctx, writes[r.IntN(len(writes))], id); err != nil {
							return err
						}
						if r.IntN(5) == 0 {
							err = sub.Rollback(ctx)
						} else {
							err = sub.Commit(ctx)
						}
						if err != nil {
							return err
						}
					}
					return nil
				})
				switch {
				case err == nil:
					committed.Add(1)
				case pgxdb.SerializationConflict(err):
					deadlocks.Add(1)
				default:
					t.Errorf("a writer: %v", err)
					return
				}
			}
		})
	}
	// In every snapshot: a later write may put a mark right that was lost.
	looks := 0
	for ; time.Now().Before(end); looks++ {
		var lost int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM context_project_sync_map m JOIN context_blocks b ON b.id = m.block_id WHERE NOT m.ahead AND (`+aheadTruth+`)`).Scan(&lost); err != nil || lost != 0 {
			t.Errorf("look %d: %d mappings are ahead and do not say so, %v", looks, lost, err)
			break
		}
	}
	wg.Wait()
	t.Logf("%d transactions, %d deadlocks, %d looks", committed.Load(), deadlocks.Load(), looks)
}

// TestWriterOfSeveralBlocksBesideAProjectsMappings: a transaction that writes two
// mapped blocks takes their mappings one after the other, and whoever writes the
// project's mappings meets it in no deadlock, in either order of the two.
func TestWriterOfSeveralBlocksBesideAProjectsMappings(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	repo := store.ForgeRepository{Target: "t", ID: "9"}
	n := 0
	for _, w := range []struct {
		name          string
		before, write func(p store.ProjectRow, tenant string) error
	}{
		{"a stamp reset", nil, func(p store.ProjectRow, _ string) error {
			return pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
				if ok, err := store.LockProjectForCursor(ctx, tx, p.ID); err != nil || !ok {
					return fmt.Errorf("project %v: %w", ok, err)
				}
				return m213Reset(ctx, pool, tx, p, "")
			})
		}},
		{"the pending holds", func(p store.ProjectRow, _ string) error {
			_, err := pool.Exec(ctx, `UPDATE context_project_sync_map SET conflict = true, metadata = '{"hold_pending": null}' WHERE project_id = $1::uuid`, p.ID)
			return err
		}, func(p store.ProjectRow, _ string) error {
			return pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
				if _, err := store.LockProjectForCursor(ctx, tx, p.ID); err != nil {
					return err
				}
				_, err := store.LockPendingHolds(ctx, tx, p.ID)
				return err
			})
		}},
		{"another repository", nil, func(p store.ProjectRow, _ string) error {
			_, _, err := store.UpdateProject(ctx, pool, p.ID, nil, json.RawMessage(`{"type":"github","owner":"o","repo":"next"}`), store.ForgeHistoryNew)
			return err
		}},
		{"the way back to it", func(p store.ProjectRow, _ string) error {
			if err := store.RecordForgeRepository(ctx, pool, p.ID, repo, false); err != nil {
				return err
			}
			_, _, err := store.UpdateProject(ctx, pool, p.ID, nil, json.RawMessage(`{"type":"github","owner":"o","repo":"next"}`), store.ForgeHistoryNew)
			return err
		}, func(p store.ProjectRow, _ string) error {
			return store.RecordForgeRepository(ctx, pool, p.ID, repo, false)
		}},
		{"the project's delete", nil, func(p store.ProjectRow, _ string) error {
			_, err := store.DeleteProject(ctx, pool, p.ID)
			return err
		}},
	} {
		for _, order := range []string{"ASC", "DESC"} {
			t.Run(w.name+", "+order, func(t *testing.T) {
				n++
				tenant, p := m213Project(t, pool, fmt.Sprintf("m213d%d", n))
				if _, _, err := store.UpdateProject(ctx, pool, p.ID, nil, json.RawMessage(`{"type":"github","owner":"o","repo":"first"}`), ""); err != nil {
					t.Fatal(err)
				}
				for i := range 2 {
					m213Pulled(t, pool, p, fmt.Sprintf("issue %d", i), int64(i+1))
				}
				m212Exec(t, pool, `UPDATE context_project_sync_map SET forge_updated_at = now()`)
				if w.before != nil {
					if err := w.before(p, tenant); err != nil {
						t.Fatal(err)
					}
				}
				var ids []string
				if err := pool.QueryRow(ctx, `SELECT array_agg(id::text ORDER BY id `+order+`) FROM context_blocks WHERE scope = $1`, p.Scope).Scan(&ids); err != nil {
					t.Fatal(err)
				}
				watch := testdb.NewLockWatcher(t, pool)
				blocks, err := pool.Begin(ctx)
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = blocks.Rollback(ctx) }()
				const edit = `UPDATE context_blocks SET content = content || '.', updated_at = clock_timestamp() WHERE id = $1::uuid`
				if _, err := blocks.Exec(ctx, edit, ids[0]); err != nil {
					t.Fatal(err)
				}
				done := make(chan error, 1)
				go func() { done <- w.write(p, tenant) }()
				watch.Wait(t, 1)
				if _, err := blocks.Exec(ctx, edit, ids[1]); err != nil {
					t.Fatalf("the writer of the blocks: %v", err)
				}
				if err := blocks.Commit(ctx); err != nil {
					t.Fatal(err)
				}
				if err := <-done; err != nil {
					t.Fatalf("the writer of the mappings: %v", err)
				}
				wantAheadInStep(t, pool, "after both")
			})
		}
	}
}

// TestPushCreateBesideAProjectsMappings: the finalize of a created issue writes
// its mapping twice, once by the trigger of the rename. It has the project row
// and the lock of the project's mappings before the first, or it met whoever has
// one of them and waits for the other: after the POST, so the draft would be
// created a second time.
func TestPushCreateBesideAProjectsMappings(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	for i, w := range []struct {
		name  string
		write func(p store.ProjectRow) error
	}{
		{"a stamp reset", func(p store.ProjectRow) error {
			return pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
				if _, err := store.LockProjectForCursor(ctx, tx, p.ID); err != nil {
					return err
				}
				return m213Reset(ctx, pool, tx, p, "")
			})
		}},
		{"another repository", func(p store.ProjectRow) error {
			_, _, err := store.UpdateProject(ctx, pool, p.ID, nil, json.RawMessage(`{"type":"github","owner":"o","repo":"next"}`), store.ForgeHistoryNew)
			return err
		}},
		{"the project's delete", func(p store.ProjectRow) error {
			_, err := store.DeleteProject(ctx, pool, p.ID)
			return err
		}},
	} {
		t.Run(w.name, func(t *testing.T) {
			_, p := m213Project(t, pool, fmt.Sprintf("m213f%d", i))
			if _, _, err := store.UpdateProject(ctx, pool, p.ID, nil, json.RawMessage(`{"type":"github","owner":"o","repo":"first"}`), ""); err != nil {
				t.Fatal(err)
			}
			id := m213Pulled(t, pool, p, "a draft", 0)
			m212Exec(t, pool, `UPDATE context_project_sync_map SET forge_updated_at = now()`)
			watch := testdb.NewLockWatcher(t, pool)
			// The finalize stands at its mapping with everything it took before.
			held, err := pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = held.Rollback(ctx) }()
			if _, err := held.Exec(ctx, `SELECT 1 FROM context_project_sync_map WHERE block_id = $1::uuid FOR NO KEY UPDATE`, id); err != nil {
				t.Fatal(err)
			}
			created, wrote := make(chan error, 1), make(chan error, 1)
			go func() {
				created <- store.FinalizePushCreateIssue(ctx, pool, p.ID, id, 7, "sent", nil, nil, func(*store.Block) string { return "sent" })
			}()
			watch.Wait(t, 1)
			go func() { wrote <- w.write(p) }()
			watch.Wait(t, 2)
			if err := held.Rollback(ctx); err != nil {
				t.Fatal(err)
			}
			if err := <-created; err != nil {
				t.Fatalf("the finalize: %v", err)
			}
			if err := <-wrote; err != nil {
				t.Fatalf("%s: %v", w.name, err)
			}
			wantAheadInStep(t, pool, "after both")
		})
	}
}

// TestDraftedCommentsThatWaitTakeNoPlace: the drafted comments of an issue without
// a number and of one behind the push gate are not listed, and one that can be
// sent comes in the first place although it is the last draft.
func TestDraftedCommentsThatWaitTakeNoPlace(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	_, p := m213Project(t, pool, "m213c")
	comment := func(parent, body string) (id string) {
		t.Helper()
		if err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
			c, err := store.InsertCommentBlock(ctx, tx, parent, store.CommentFields{Content: body}, []string{p.Scope})
			if err != nil {
				return err
			}
			id = c.ID
			return store.InsertSyncMap(ctx, tx, store.SyncMap{ProjectID: p.ID, EntityKind: "comment", BlockID: c.ID, BaseHash: "base"})
		}); err != nil {
			t.Fatal(err)
		}
		return id
	}
	draft, gated, sent := m213Pulled(t, pool, p, "a draft", 0), m213Pulled(t, pool, p, "gone", 7), m213Pulled(t, pool, p, "sent", 8)
	if _, err := store.GateMissingEntity(ctx, pool, gated, "base", nil); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		comment(draft, "waits for the number")
		comment(gated, "waits for a pull")
	}
	want := comment(sent, "can be sent")
	list := func(when string, limit int, want ...string) {
		t.Helper()
		got, err := store.ListCommentPushCandidates(ctx, pool, p.ID, limit)
		if err != nil {
			t.Fatal(err)
		}
		var ids []string
		for _, c := range got {
			if c.ParentForgeID == 0 {
				t.Errorf("%s: a comment without the number of its issue is listed: %q", when, c.Content)
			}
			ids = append(ids, c.BlockID)
		}
		if len(want) > 0 && !slices.Equal(ids, want) {
			t.Errorf("%s: listed %v, want %v", when, ids, want)
		}
	}
	list("with two that wait of each", 1, want)
	if err := store.FinalizePushCreateIssue(ctx, pool, p.ID, draft, 9, "sent", nil, nil, func(*store.Block) string { return "sent" }); err != nil {
		t.Fatal(err)
	}
	m212Exec(t, pool, `UPDATE context_project_sync_map SET synced_at = '-infinity' WHERE synced_at = 'infinity'`)
	if got, err := store.ListCommentPushCandidates(ctx, pool, p.ID, 10); err != nil || len(got) != 5 {
		t.Errorf("with a number and the gate open %d are listed, %v; want all 5", len(got), err)
	}
}

// TestPushCandidatesReadNoMappingInSync: what a push reads to find its
// candidates, and the gated and flagged ones, does not grow with the mappings of
// the project that are in sync.
func TestPushCandidatesReadNoMappingInSync(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	project := seedSyncMaps(t, pool, "m213c", "4000")
	one := onePool(t, pool)
	read := func(what string, most int64, want int, f func() (int, error)) {
		t.Helper()
		for range 2 { // the first one reads the catalogs' relation sizes too
			before := syncMapBuffers(t, one)
			n, err := f()
			if err != nil || n != want {
				t.Fatalf("%s: %d, %v; want %d", what, n, err, want)
			}
			if got := syncMapBuffers(t, one) - before; got > most {
				t.Errorf("%s reads %d buffers over 4 000 mappings, want at most %d", what, got, most)
			}
		}
	}
	read("the issue candidates", 60, 0, func() (int, error) {
		c, err := store.ListIssuePushCandidates(ctx, one, project, 500)
		return len(c), err
	})
	read("the comment candidates", 60, 0, func() (int, error) {
		c, err := store.ListCommentPushCandidates(ctx, one, project, 500)
		return len(c), err
	})
	// 200 gated and 200 flagged: a page reads its own 10, three levels of index a
	// block and its row.
	read("a page of the gated", 120, 10, func() (int, error) {
		m, err := store.ListGatedSyncMaps(ctx, one, project, "m213c", "", 10)
		return len(m), err
	})
	read("a page of the flagged", 120, 10, func() (int, error) {
		m, err := store.ListFlaggedSyncMaps(ctx, one, project, "m213c", "", 10)
		return len(m), err
	})
}

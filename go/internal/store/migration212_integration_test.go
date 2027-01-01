//go:build integration

// Migration 212 (issue #536, point 9): context_blocks.embed_parked is true
// exactly while the block has a regular embed memo with next_attempt_at =
// 'infinity', whoever wrote the memo, and the indexes the backfill picks from
// leave such a block out.
//
//	go test -tags=integration -p 1 ./internal/store/ -run 'TestMigration212|TestEmbedParked' -count=1 -v
package store_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

var m212Indexes = []string{"idx_blocks_embed_parked", "idx_embedding_pending_scope_sens", "idx_embedding_pending_sens"}

// m212Exec runs statements, each by itself.
func m212Exec(t *testing.T, pool *pgxpool.Pool, stmts ...string) {
	t.Helper()
	for _, s := range stmts {
		if _, err := pool.Exec(context.Background(), s); err != nil {
			t.Fatalf("%.80s: %v", s, err)
		}
	}
}

// wantParkedInStep checks the invariant of the column over the whole store and
// that it holds for want blocks.
func wantParkedInStep(t *testing.T, pool *pgxpool.Pool, when string, want int) {
	t.Helper()
	var wrong, parked int
	if err := pool.QueryRow(context.Background(), `SELECT
		count(*) FILTER (WHERE b.embed_parked <> EXISTS (SELECT 1 FROM context_embed_failures f
			WHERE f.block_id = b.id AND f.migration_id IS NULL AND f.next_attempt_at = 'infinity')),
		count(*) FILTER (WHERE b.embed_parked) FROM context_blocks b`).Scan(&wrong, &parked); err != nil {
		t.Fatal(err)
	}
	if wrong != 0 || parked != want {
		t.Errorf("%s: %d blocks marked, want %d; %d blocks whose mark is not their memo's", when, parked, want, wrong)
	}
}

// m212Pick is the block the arm's pick finds in the scope, "" for none.
func m212Pick(t *testing.T, pool *pgxpool.Pool, scope string) string {
	t.Helper()
	cl := store.NewPendingClasses()
	for _, sens := range []string{"public", "internal", "personal", "credentials"} {
		cl.PairScopes, cl.PairLevels = append(cl.PairScopes, scope), append(cl.PairLevels, sens)
	}
	var title string
	err := pool.QueryRow(context.Background(), store.PendingPickSQL("title", false, store.EmbedFailureExcludedPredicate), append(cl.Args(), []string{})...).Scan(&title)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		t.Fatal(err)
	}
	return title
}

// wantIndexes212 checks that the three indexes stand with the definitions of
// this release and that nothing of their builds is left.
func wantIndexes212(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	got := readIndexes(t, pool, append([]string{"idx_embedding_pending_scope_sens_new", "idx_embedding_pending_sens_new"}, m212Indexes...)...)
	for _, name := range m212Indexes {
		if r := got[name]; !r.valid || r.def != m210Def(name) {
			t.Errorf("%s: valid=%v, definition\n %s\nwant\n %s", name, r.valid, r.def, m210Def(name))
		}
	}
	if len(got) != len(m212Indexes) {
		t.Errorf("an unfinished successor is left: %v", got)
	}
}

func TestMigration212(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	ctx := context.Background()

	t.Run("an empty store gets the indexes from the file", func(t *testing.T) {
		pool := testdb.SetupTestDB(t)
		wantIndexes212(t, pool)
		settle(t, pool, true, 0)
	})

	// Memos of every kind before the upgrade; only the regular ones without an
	// end are parks. Then the daemon's step, beside a reader first.
	t.Run("a store with blocks", func(t *testing.T) {
		pool := testdb.SetupTestDBUpTo(t, 211)
		m212Exec(t, pool,
			`INSERT INTO context_embed_models (model_key, family, native_dims, stored_dims) VALUES ('m212', 'test', 1024, 1024)`,
			`INSERT INTO context_embed_migrations (from_model, to_model, to_backend, status) VALUES ('qwen3-embedding-8b', 'm212', 'b', 'running')`,
			`INSERT INTO context_blocks (category, title, content, scope, created_at)
			   SELECT 'c', x, 'b', 'm212', now() - interval '1 hour' + o * interval '1 minute'
			     FROM unnest(ARRAY['oversize', 'wire by hand', 'archived', 'of a migration', 'backoff', 'none']) WITH ORDINALITY AS u(x, o)`,
			`UPDATE context_blocks SET is_archived = true WHERE title = 'archived'`,
			`INSERT INTO context_embed_failures (block_id, migration_id, last_error, last_class, next_attempt_at)
			   SELECT b.id, CASE WHEN b.title = 'of a migration' THEN m.id END, 'x', CASE WHEN b.title LIKE 'wire%' THEN 'wire' ELSE 'oversize' END,
			          CASE WHEN b.title = 'backoff' THEN now() + interval '1 hour' ELSE 'infinity' END
			     FROM context_blocks b, context_embed_migrations m WHERE b.title <> 'none'`)
		if err := store.RunMigrations(ctx, pool); err != nil {
			t.Fatal(err)
		}
		var marked int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM context_blocks WHERE embed_parked`).Scan(&marked); err != nil || marked != 0 {
			t.Errorf("the file marked %d blocks, %v; want none", marked, err)
		}
		// On the indexes of 211, which the file left.
		if got := m212Pick(t, pool, "m212"); got != "of a migration" {
			t.Errorf("before the daemon's step the pick finds %q, want the oldest block that is not parked", got)
		}
		if n, err := store.SettleEmbedParked(ctx, pool); n != 3 || err != nil {
			t.Errorf("marked %d, %v; want 3", n, err)
		}
		wantParkedInStep(t, pool, "after the daemon's marks", 3)
		if got := m212Pick(t, pool, "m212"); got != "of a migration" {
			t.Errorf("with the marks the pick finds %q", got)
		}
		settle(t, pool, false, 0) // contract.build_indexes off
		snap, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := snap.Exec(ctx, `SELECT count(*) FROM context_blocks`); err != nil {
			t.Fatal(err)
		}
		if n, err := store.SettleIndexes(ctx, pool, true, 0); n != 1 || err == nil || !strings.Contains(err.Error(), "_new") {
			t.Errorf("beside a reader: %d settled, %v; want the new index alone and an error for the two that take a name", n, err)
		}
		for name, r := range readIndexes(t, pool, m212Indexes...) {
			if !r.valid {
				t.Errorf("%s is left invalid", name)
			}
		}
		if err := snap.Rollback(ctx); err != nil {
			t.Fatal(err)
		}
		settle(t, pool, true, 2)
		wantIndexes212(t, pool)
		settle(t, pool, true, 0)
		if got := m212Pick(t, pool, "m212"); got != "of a migration" {
			t.Errorf("after it the pick finds %q", got)
		}
	})

	// A dump holds ACCESS SHARE on every table to its end.
	t.Run("beside a dump the file gives up after its lock_timeout", func(t *testing.T) {
		pool := testdb.SetupTestDBUpTo(t, 211)
		m210Seed(t, pool, 50)
		dump, err := pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = dump.Rollback(ctx) }()
		if _, err := dump.Exec(ctx, `LOCK TABLE context_blocks IN ACCESS SHARE MODE`); err != nil {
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
		if err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_attribute WHERE attrelid = 'context_blocks'::regclass AND attname = 'embed_parked')
			OR EXISTS (SELECT 1 FROM _migrations WHERE version = 212)`).Scan(&there); err != nil || there {
			t.Errorf("the refused file left something: %v, %v", there, err)
		}
		if err := dump.Rollback(ctx); err != nil {
			t.Fatal(err)
		}
		if err := store.RunMigrations(ctx, pool); err != nil {
			t.Fatalf("the next start: %v", err)
		}
		settle(t, pool, true, len(m212Indexes))
		wantIndexes212(t, pool)
	})

	// A name another index holds is left alone, and so are two that changed
	// between the build of the successor and the swap: the confirm of a re-embed
	// migration renames the columns they stand on.
	t.Run("another index of the name stays", func(t *testing.T) {
		pool := testdb.SetupTestDBUpTo(t, 211)
		m210Seed(t, pool, 50)
		m212Exec(t, pool, `DROP INDEX idx_embedding_pending_sens`, `CREATE INDEX idx_embedding_pending_sens ON context_blocks (sensitivity)`)
		if err := store.RunMigrations(ctx, pool); err != nil {
			t.Fatal(err)
		}
		if n, err := store.SettleIndexes(ctx, pool, true, 0); n != 2 || err == nil || !strings.Contains(err.Error(), "idx_embedding_pending_sens: the name is held") {
			t.Errorf("settled %d, %v; want the other two and an error that names the third", n, err)
		}
		m212Exec(t, pool, `DROP INDEX idx_embedding_pending_sens`)
		settle(t, pool, true, 1)
		wantIndexes212(t, pool)

		m212Exec(t, pool, `CREATE INDEX idx_embedding_pending_sens_new ON context_blocks (sensitivity, created_at, id)
			WHERE embedding_next IS NULL AND NOT is_archived AND NOT embed_excluded AND NOT embed_parked`)
		if err := store.SwapPendingSensIndexForTest(ctx, pool); err == nil || !strings.Contains(err.Error(), "changed meanwhile") {
			t.Errorf("the swap over changed indexes: %v; want it refused", err)
		}
		m212Exec(t, pool, `DROP INDEX idx_embedding_pending_sens_new`)
		wantIndexes212(t, pool)
	})
}

// TestEmbedParkedFollowsTheMemo: every way a memo becomes or ceases to be a
// park, and every write of a parked block that leaves its memo, by the
// production code; then the same by hand, as an instance of an older release
// beside this schema or an operator writes it. After each step the column is
// its memo's for every block of the store.
func TestEmbedParkedFollowsTheMemo(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	tn, err := store.CreateTenant(ctx, pool, "m212", "m212")
	if err != nil {
		t.Fatal(err)
	}
	const scope, other = "m212:data", "m212:other"
	for _, sc := range []string{scope, other} {
		if _, err := store.AssignTenantScope(ctx, pool, tn.ID, sc, nil); err != nil {
			t.Fatal(err)
		}
	}
	writable := []string{scope, other}
	const base, limit = time.Minute, time.Hour
	msg := store.NormalizeEmbedError(store.EmbedFailureOversize, store.OversizeEstimateMessage(9, 1))
	block := func(t *testing.T, content string) string {
		t.Helper()
		b, err := store.UpsertBlock(ctx, pool, "learnings", "m212 "+t.Name(), content, nil, nil, scope, true, store.SensitivityWrite{}, "knowledge")
		if err != nil {
			t.Fatal(err)
		}
		return b.ID
	}
	// park is the arm's: the row first, then the memo.
	park := func(t *testing.T, id string) {
		t.Helper()
		if err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `SELECT 1 FROM context_blocks WHERE id = $1 FOR NO KEY UPDATE`, id); err != nil {
				return err
			}
			return store.RecordEmbedFailure(ctx, tx, id, store.EmbedFailureOversize, msg, base, limit)
		}); err != nil {
			t.Fatal(err)
		}
	}
	release := func(t *testing.T, r store.BackfillRelease) {
		t.Helper()
		dry, err := store.ReleaseBackfillMemos(ctx, pool, r)
		if err != nil || dry.Counted != 1 {
			t.Fatalf("dry run: %+v, %v", dry, err)
		}
		r.Confirm, r.AsOf = &dry.Counted, &dry.AsOf
		if res, err := store.ReleaseBackfillMemos(ctx, pool, r); err != nil || res.Released != 1 {
			t.Fatalf("release: %+v, %v", res, err)
		}
	}
	update := func(t *testing.T, id string, d store.UpdateBlockData) {
		t.Helper()
		if _, _, err := store.UpdateBlock(ctx, pool, id, d, writable); err != nil {
			t.Fatal(err)
		}
	}
	hand := func(sql string) func(*testing.T, string) {
		return func(t *testing.T, id string) {
			t.Helper()
			if _, err := pool.Exec(ctx, sql, id); err != nil {
				t.Fatal(err)
			}
		}
	}
	text, typ, moved := "text of another length", "checkpoint", other
	parked, free := 1, 0

	for _, c := range []struct {
		name   string
		write  func(*testing.T, string)
		want   int
		pick   bool // the pick finds the block afterwards
		before func(*testing.T, string)
	}{
		{"nothing written", func(*testing.T, string) {}, parked, false, park},
		{"the park of the query path", func(t *testing.T, id string) {
			if ok, err := store.RecordEmbedFailureIfUnchanged(ctx, pool, id, "m212 "+t.Name(), "text", store.EmbedFailureOversize, msg, base, limit); err != nil || !ok {
				t.Fatalf("written %v, %v", ok, err)
			}
		}, parked, false, func(*testing.T, string) {}},
		{"a backoff", func(t *testing.T, id string) {
			if err := store.RecordEmbedFailure(ctx, pool, id, store.EmbedFailureWire, "wire: x", base, limit); err != nil {
				t.Fatal(err)
			}
		}, free, false, func(*testing.T, string) {}},
		{"a park after a backoff", park, parked, false, func(t *testing.T, id string) {
			if err := store.RecordEmbedFailure(ctx, pool, id, store.EmbedFailureWire, "wire: x", base, limit); err != nil {
				t.Fatal(err)
			}
		}},
		{"the release of a server-admin", func(t *testing.T, _ string) {
			release(t, store.BackfillRelease{Class: store.EmbedFailureOversize, AllTenants: true})
		}, free, true, park},
		{"the release of a tenant-admin", func(t *testing.T, _ string) {
			release(t, store.BackfillRelease{Class: store.EmbedFailureOversize, TenantID: tn.ID, Hold: time.Hour})
		}, free, true, park},
		{"the release of one block", func(t *testing.T, id string) {
			release(t, store.BackfillRelease{BlockID: id, TenantID: tn.ID, Hold: time.Hour})
		}, free, true, park},
		{"a park after a release", func(t *testing.T, id string) {
			release(t, store.BackfillRelease{BlockID: id, TenantID: tn.ID, Hold: time.Hour})
			park(t, id)
		}, parked, false, park},
		{"a new text by a store", func(t *testing.T, _ string) { block(t, text) }, free, true, park},
		{"a new text by an update", func(t *testing.T, id string) { update(t, id, store.UpdateBlockData{Content: &text}) }, free, true, park},
		{"the same text stored again", func(t *testing.T, _ string) { block(t, "text") }, parked, false, park},
		{"another scope", func(t *testing.T, id string) { update(t, id, store.UpdateBlockData{Scope: &moved}) }, parked, false, park},
		{"a type that is never embedded", func(t *testing.T, id string) { update(t, id, store.UpdateBlockData{Type: &typ}) }, parked, false, park},
		{"archived and back", func(t *testing.T, id string) {
			hand(`UPDATE context_blocks SET is_archived = true WHERE id = $1`)(t, id)
			hand(`UPDATE context_blocks SET is_archived = false WHERE id = $1`)(t, id)
		}, parked, false, park},
		{"a vector", func(t *testing.T, id string) {
			if err := store.StoreEmbedding(ctx, pool, id, "test-embed", make([]float32, 1024)); err != nil {
				t.Fatal(err)
			}
		}, parked, false, park},
		{"the delete of the block", hand(`DELETE FROM context_blocks WHERE id = $1`), free, false, park},

		// By hand, and by a release before 212: its park, its two releases, its
		// invalidation.
		{"a memo written by hand", hand(`INSERT INTO context_embed_failures (block_id, last_error, last_class, next_attempt_at) VALUES ($1, 'ops', 'wire', 'infinity')`), parked, false, func(*testing.T, string) {}},
		{"a memo released by an older release", hand(`UPDATE context_embed_failures SET next_attempt_at = now() WHERE block_id = $1 AND migration_id IS NULL`), free, true, park},
		{"a memo deleted by an older release", hand(`DELETE FROM context_embed_failures WHERE block_id = $1 AND migration_id IS NULL`), free, true, park},
		{"a park by an older release", hand(`UPDATE context_embed_failures SET attempts = attempts + 1, next_attempt_at = 'infinity' WHERE block_id = $1 AND migration_id IS NULL`), parked, false, func(t *testing.T, id string) {
			if err := store.RecordEmbedFailure(ctx, pool, id, store.EmbedFailureWire, "wire: x", base, limit); err != nil {
				t.Fatal(err)
			}
		}},
		{"every memo gone at once", func(t *testing.T, _ string) { m212Exec(t, pool, `TRUNCATE context_embed_failures`) }, free, true, park},
	} {
		t.Run(c.name, func(t *testing.T) {
			id := block(t, "text")
			c.before(t, id)
			c.write(t, id)
			wantParkedInStep(t, pool, "after it", c.want)
			got := m212Pick(t, pool, scope) + m212Pick(t, pool, other)
			if picked := got != ""; picked != c.pick {
				t.Errorf("the pick finds %q, want found %v", got, c.pick)
			}
			hand(`DELETE FROM context_blocks WHERE id = $1`)(t, id)
			wantParkedInStep(t, pool, "after the delete of the block", 0)
		})
	}

	// A migration's memo is no park of the regular backfill.
	t.Run("the memo of a migration", func(t *testing.T) {
		m212Exec(t, pool, `INSERT INTO context_embed_models (model_key, family, native_dims, stored_dims) VALUES ('m212', 'test', 1024, 1024)`)
		var mig string
		if err := pool.QueryRow(ctx, `INSERT INTO context_embed_migrations (from_model, to_model, to_backend, status) VALUES ('qwen3-embedding-8b', 'm212', 'b', 'running') RETURNING id::text`).Scan(&mig); err != nil {
			t.Fatal(err)
		}
		id := block(t, "text")
		if err := store.RecordEmbedFailureForMigration(ctx, pool, id, mig, store.EmbedFailureOversize, msg, base, limit); err != nil {
			t.Fatal(err)
		}
		wantParkedInStep(t, pool, "after it", 0)
		park(t, id)
		wantParkedInStep(t, pool, "with a regular one beside it", 1)
		hand(`DELETE FROM context_embed_failures WHERE block_id = $1 AND migration_id IS NOT NULL`)(t, id)
		wantParkedInStep(t, pool, "after the delete of the migration's", 1)
	})

	// A scope purge and a tenant's delete take the blocks with their memos.
	t.Run("purge and tenant delete", func(t *testing.T) {
		park(t, block(t, "text"))
		q := store.PurgeQuery{Scope: scope, AllTenants: true}
		dry, err := store.PurgeScope(ctx, pool, q)
		if err != nil {
			t.Fatal(err)
		}
		q.ConfirmBlocks = &dry.Counted.Blocks
		if _, err := store.PurgeScope(ctx, pool, q); err != nil {
			t.Fatal(err)
		}
		wantParkedInStep(t, pool, "after the purge", 0)
		park(t, block(t, "text"))
		if err := store.PruneTenant(ctx, pool, tn.ID, store.AuditStamp{}); err != nil {
			t.Fatal(err)
		}
		wantParkedInStep(t, pool, "after the tenant's delete", 0)
	})
}

// TestEmbedParkedKeepsTheStaleVector: a block that is parked while it holds the
// vector of its earlier text (a re-embed migration rolled back over a block that
// did not fit its model) keeps it and stays in the search. The pick leaves it
// out by the column, and a release hands it back.
func TestEmbedParkedKeepsTheStaleVector(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	const scope = "private"
	vec := make([]float32, 1024)
	for i := range vec {
		vec[i] = 0.03125
	}
	b, err := store.UpsertBlock(ctx, pool, "learnings", "m212 stale", "text", nil, nil, scope, true, store.SensitivityWrite{}, "knowledge")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.StoreEmbedding(ctx, pool, b.ID, "test-embed", vec); err != nil {
		t.Fatal(err)
	}
	changed := "another text"
	if _, _, err := store.UpdateBlock(ctx, pool, b.ID, store.UpdateBlockData{Content: &changed}, []string{scope}); err != nil {
		t.Fatal(err)
	}
	if got := m212Pick(t, pool, scope); got != "m212 stale" {
		t.Fatalf("the stale block is not pending: %q", got)
	}
	m212Exec(t, pool, `INSERT INTO context_embed_failures (block_id, last_error, last_class, next_attempt_at) SELECT id, 'x', 'oversize', 'infinity' FROM context_blocks`)
	wantParkedInStep(t, pool, "parked", 1)
	if got := m212Pick(t, pool, scope); got != "" {
		t.Errorf("the pick finds the parked block %q", got)
	}
	var found string
	if err := pool.QueryRow(ctx, `SELECT title FROM context_blocks WHERE NOT is_archived AND embedding IS NOT NULL
		ORDER BY embedding::halfvec(1024) <=> (SELECT embedding FROM context_blocks LIMIT 1)::halfvec(1024) LIMIT 1`).Scan(&found); err != nil || found != "m212 stale" {
		t.Errorf("the search finds %q, %v; want the parked block by its earlier vector", found, err)
	}
	rel := store.BackfillRelease{Class: store.EmbedFailureOversize, AllTenants: true}
	dry, err := store.ReleaseBackfillMemos(ctx, pool, rel)
	if err != nil || dry.Counted != 1 {
		t.Fatalf("dry run: %+v, %v", dry, err)
	}
	rel.Confirm, rel.AsOf = &dry.Counted, &dry.AsOf
	if _, err := store.ReleaseBackfillMemos(ctx, pool, rel); err != nil {
		t.Fatal(err)
	}
	wantParkedInStep(t, pool, "released", 0)
	if got := m212Pick(t, pool, scope); got != "m212 stale" {
		t.Errorf("after the release the pick finds %q", got)
	}
}

// TestEmbedParkedReleaseSkipsAHeldBlock: the release of a parked memo writes
// the block's row, so it takes that row as it takes the memo, without waiting:
// a transaction that holds the block and writes its memo next would close a
// wait cycle with one that waited.
func TestEmbedParkedReleaseSkipsAHeldBlock(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	tn, err := store.CreateTenant(ctx, pool, "m212-h", "m212-h")
	if err != nil {
		t.Fatal(err)
	}
	const scope = "m212-h:data"
	if _, err := store.AssignTenantScope(ctx, pool, tn.ID, scope, nil); err != nil {
		t.Fatal(err)
	}
	ids := make([]string, 2)
	for i, title := range []string{"held", "free"} {
		b, err := store.UpsertBlock(ctx, pool, "learnings", title, "text", nil, nil, scope, true, store.SensitivityWrite{}, "knowledge")
		if err != nil {
			t.Fatal(err)
		}
		ids[i] = b.ID
	}
	for _, rel := range []store.BackfillRelease{
		{Class: store.EmbedFailureOversize, AllTenants: true},
		{Class: store.EmbedFailureOversize, TenantID: tn.ID, Hold: time.Hour},
	} {
		m212Exec(t, pool, `TRUNCATE context_embed_failures`,
			`INSERT INTO context_embed_failures (block_id, last_error, last_class, next_attempt_at) SELECT id, 'x', 'oversize', 'infinity' FROM context_blocks`)
		dry, err := store.ReleaseBackfillMemos(ctx, pool, rel)
		if err != nil || dry.Counted != 2 {
			t.Fatalf("dry run: %+v, %v", dry, err)
		}
		writer, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := writer.Exec(ctx, `SELECT 1 FROM context_blocks WHERE id = $1 FOR NO KEY UPDATE`, ids[0]); err != nil {
			t.Fatal(err)
		}
		rel.Confirm, rel.AsOf = &dry.Counted, &dry.AsOf
		bounded, cancel := context.WithTimeout(ctx, 5*time.Second)
		res, err := store.ReleaseBackfillMemos(bounded, pool, rel)
		cancel()
		if err != nil || res.Released != 1 || res.Remaining != 1 {
			t.Errorf("beside a transaction that holds one block: %+v, %v; want the free one released and one remaining", res, err)
		}
		if err := store.InvalidateEmbeddingTx(ctx, writer, ids[0]); err != nil {
			t.Errorf("the writer: %v", err)
		}
		if err := writer.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		wantParkedInStep(t, pool, "after both", 0)
	}
}

// TestSettleEmbedParked: a start marks what is parked without the mark and
// takes the mark from what is not, page by page, passes over a block somebody
// holds and says so. Beside it a memo written the other way round, memo before
// block, ends in step as well: the trigger waits for the settling transaction
// and writes the mark after it.
func TestSettleEmbedParked(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	const n = store.EmbedParkedPageForTest + 5
	m212Exec(t, pool,
		fmt.Sprintf(`INSERT INTO context_blocks (category, title, content, scope) SELECT 'c', 't' || g, 'b', 'private' FROM generate_series(1, %d) g`, n+3),
		`ALTER TABLE context_embed_failures DISABLE TRIGGER USER`,
		fmt.Sprintf(`INSERT INTO context_embed_failures (block_id, last_error, last_class, next_attempt_at) SELECT id, 'x', 'oversize', 'infinity' FROM context_blocks WHERE substr(title, 2)::int <= %d`, n),
		`ALTER TABLE context_embed_failures ENABLE TRIGGER USER`,
		fmt.Sprintf(`UPDATE context_blocks SET embed_parked = true WHERE substr(title, 2)::int > %d`, n))
	holder, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := holder.Exec(ctx, `SELECT 1 FROM context_blocks WHERE title = 't1' FOR NO KEY UPDATE`); err != nil {
		t.Fatal(err)
	}
	if got, err := store.SettleEmbedParked(ctx, pool); got != n+2 || err == nil {
		t.Errorf("beside a held block: %d, %v; want %d changed and an error", got, err, n+2)
	}
	if err := holder.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if got, err := store.SettleEmbedParked(ctx, pool); got != 1 || err != nil {
		t.Errorf("after it: %d, %v; want the one left", got, err)
	}
	wantParkedInStep(t, pool, "settled", n)
	if got, err := store.SettleEmbedParked(ctx, pool); got != 0 || err != nil {
		t.Errorf("again: %d, %v; want nothing to do", got, err)
	}

	// A mark on its way in another transaction, and the memo deleted beside it.
	m212Exec(t, pool, `ALTER TABLE context_embed_failures DISABLE TRIGGER USER`, `UPDATE context_blocks SET embed_parked = false WHERE title = 't2'`, `ALTER TABLE context_embed_failures ENABLE TRIGGER USER`)
	settling, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := settling.Exec(ctx, `UPDATE context_blocks SET embed_parked = true WHERE title = 't2'`); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := pool.Exec(ctx, `DELETE FROM context_embed_failures WHERE block_id = (SELECT id FROM context_blocks WHERE title = 't2')`)
		done <- err
	}()
	select {
	case err := <-done:
		t.Errorf("the delete of the memo did not wait for the block: %v", err)
		done <- err
	case <-time.After(300 * time.Millisecond):
	}
	if err := settling.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	wantParkedInStep(t, pool, "after the delete beside it", n-1)
}

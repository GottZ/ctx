//go:build integration

// What the indexes and columns of migration 210 are for: the statements that
// read them, at a size where the form before them read the corpus.
//
//	go test -tags=integration -p 1 ./internal/store/ -run 'TestM210' -count=1 -v
package store_test

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// eachPlan runs f for every random_page_cost and both kinds of plan.
func eachPlan(t *testing.T, pool *pgxpool.Pool, sql string, args []any, f func(plan string, c testdb.PlanCost)) {
	t.Helper()
	for _, rpc := range testdb.RandomPageCosts {
		p := testdb.WithRandomPageCost(t, pool, rpc)
		f("custom, random_page_cost "+rpc, testdb.ExplainCustom(t, p, sql, args...))
		f("generic, random_page_cost "+rpc, testdb.ExplainGeneric(t, p, sql, args...))
	}
}

// m210Corpus: 300 blocks of the scope own older than 40 000 of another, and
// 300 of late behind them; every tenth foreign block is stale, all of another
// type than the stale ones of own.
func m210Corpus(ctx context.Context, pool *pgxpool.Pool) error {
	for _, s := range []string{
		`INSERT INTO context_blocks (category, title, content, scope, type_name, created_at, sensitivity)
		   SELECT 'c-' || i % 3, 'own ' || i, 'b', 'm210-own', 'knowledge', '2026-01-01'::timestamptz + i * interval '1 second', 'internal' FROM generate_series(1, 300) i`,
		`INSERT INTO context_blocks (category, title, content, scope, type_name, created_at, sensitivity)
		   SELECT 'c-' || i % 3, 'other ' || i, 'b', 'm210-other', 'reference', '2026-02-01'::timestamptz + i * interval '1 second', 'internal' FROM generate_series(1, 40000) i`,
		`INSERT INTO context_blocks (category, title, content, scope, type_name, created_at, sensitivity)
		   SELECT 'c-' || i % 3, 'late ' || i, 'b', 'm210-late', 'knowledge', '2026-03-01'::timestamptz + i * interval '1 second', 'internal' FROM generate_series(1, 300) i`,
		`UPDATE context_blocks SET embedding_stale = true, embedding = array_fill(0.1::real, ARRAY[1024])::vector
		  WHERE scope IN ('m210-own', 'm210-other') AND right(title, 1) = '7'`,
	} {
		if _, err := pool.Exec(ctx, s); err != nil {
			return fmt.Errorf("%s: %w", s[:60], err)
		}
	}
	_, err := pool.Exec(ctx, `VACUUM ANALYZE context_blocks`)
	return err
}

func m210Pool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	return testdb.SetupSeededTestDB(t, "m210-corpus-40600", m210Corpus)
}

// TestM210IdentityLookupReadsOneDescent (issues #525, #569): the lookup of a
// live block by its identity, taken before every store, is one descent of the
// identity's index and never the trigram index of the title.
func TestM210IdentityLookupReadsOneDescent(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := m210Pool(t)
	sql := `SELECT id::text FROM context_blocks WHERE ` + store.LiveIdentitySQL("$1", "$2", "$3") + ` FOR NO KEY UPDATE`
	for _, title := range []string{"other 39000", "own 12", "nobody has this title"} {
		eachPlan(t, pool, sql, []any{"c-0", title, "m210-other"}, func(plan string, c testdb.PlanCost) {
			if c.Buffers > 8 || !strings.Contains(c.Plan, `"uq_blocks_identity"`) {
				t.Errorf("%q, %s: %d buffers, want one descent of uq_blocks_identity:\n%s", title, plan, c.Buffers, c.Plan)
			}
		})
	}
}

// TestM210ClassifyPick (issue #536): the credentials detector's pick pages
// through its scope oldest first, each page the scope's own range, whether
// 40 000 blocks of another tenant lie before or behind it. A block of an
// infinite created_at is picked like any other.
func TestM210ClassifyPick(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := m210Pool(t)
	ctx := context.Background()
	for _, scope := range []string{"m210-own", "m210-late", "m210-other"} {
		var after store.ClassifyCursor
		var got []string
		for {
			page, err := store.PickClassifyCandidates(ctx, pool, scope, after, 200)
			if err != nil {
				t.Fatal(err)
			}
			if len(got) == 0 || len(page) < 200 || len(got) == 20000 { // the first, a deep and the last page
				args := []any{scope, after.CreatedAt.Time, after.ID, 200}
				if after.ID == "" {
					args = []any{scope, time.Unix(0, 0), "00000000-0000-0000-0000-000000000000", 200}
				}
				eachPlan(t, pool, store.PickClassifySQLForTest, args, func(plan string, c testdb.PlanCost) {
					if c.Buffers > 120 {
						t.Errorf("%s after %d blocks, %s: %d buffers for a page of 200:\n%s", scope, len(got), plan, c.Buffers, c.Plan)
					}
				})
			}
			for _, b := range page {
				got = append(got, b.ID)
				after = store.ClassifyCursor{CreatedAt: b.CreatedAt, ID: b.ID}
			}
			if len(page) < 200 {
				break
			}
		}
		var want []string
		if err := pool.QueryRow(ctx, `SELECT array_agg(id::text ORDER BY created_at, id) FROM context_blocks WHERE scope = $1`, scope).Scan(&want); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(got, want) {
			t.Errorf("%s: the drain returned %d blocks, want the scope's %d in their order", scope, len(got), len(want))
		}
	}

	small := testdb.SetupTestDB(t)
	if _, err := small.Exec(ctx, `INSERT INTO context_blocks (category, title, content, scope, sensitivity, created_at) VALUES
		('c', 'first', 'b', 's', 'internal', '-infinity'), ('c', 'second', 'b', 's', 'internal', now()), ('c', 'last', 'b', 's', 'internal', 'infinity')`); err != nil {
		t.Fatal(err)
	}
	var titles []string
	var after store.ClassifyCursor
	for range 5 {
		page, err := store.PickClassifyCandidates(ctx, small, "s", after, 1)
		if err != nil {
			t.Fatal(err)
		}
		for _, b := range page {
			titles = append(titles, b.Title)
			after = store.ClassifyCursor{CreatedAt: b.CreatedAt, ID: b.ID}
		}
	}
	if !slices.Equal(titles, []string{"first", "second", "last"}) {
		t.Errorf("one block a page: %v", titles)
	}
}

// TestM210StaleMark (issue #536): the reconcile's stale pass reads the stale
// blocks of its name in its scope, not those of other names, and marks a block
// of an infinite created_at, whose value the keyset before could not hold.
func TestM210StaleMark(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := m210Pool(t)
	ctx := context.Background()
	// The statement's own transaction settings (embedExcludedBatchNoSort).
	noSort := testdb.WithSessionSettings(t, pool, map[string]string{"enable_sort": "off", "enable_incremental_sort": "off"})
	eachPlan(t, noSort, store.MarkStaleSQLForTest, []any{"issue", "m210-other", "00000000-0000-0000-0000-000000000000", 1000}, func(plan string, c testdb.PlanCost) {
		if c.Buffers > 20 {
			t.Errorf("no stale block of the name in a scope of 4 000 stale ones, %s: %d buffers:\n%s", plan, c.Buffers, c.Plan)
		}
	})

	small := testdb.SetupTestDB(t)
	reconcile(t, small)
	ownerTenant(t, small, "m210-st", "m210-st")
	ids := ownerSeed(t, small, "m210-st", "m210-type", 3)
	if _, err := small.Exec(ctx, `UPDATE context_blocks SET embedding = array_fill(0.1::real, ARRAY[1024])::vector, embedding_stale = true WHERE id = ANY($1::uuid[])`, ids); err != nil {
		t.Fatal(err)
	}
	if _, err := small.Exec(ctx, `UPDATE context_blocks SET created_at = 'infinity' WHERE id = $1`, ids[1]); err != nil {
		t.Fatal(err)
	}
	createType(t, small, "m210-type", "m210-st", "excluded")
	if res := reconcile(t, small); res.Done != res.Names {
		t.Errorf("an entry stayed queued: %+v", res)
	}
	for _, id := range ids {
		if !marker(t, small, id) {
			t.Errorf("block %s is not marked", id)
		}
	}
}

// TestM210MarkLeft: the left check finds a single block of its name and scope,
// pending or stale: the comparisons of both halves include the pair itself.
func TestM210MarkLeft(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	id := ownerSeed(t, pool, "m210-left", "m210-left-type", 1)[0]
	left := func(what string, want bool) {
		t.Helper()
		got, err := store.EmbedExcludedLeftForTest(ctx, pool, "m210-left-type", "m210-left")
		if err != nil || got != want {
			t.Errorf("%s: left = %v, %v; want %v", what, got, err, want)
		}
	}
	left("one pending block", true)
	if _, err := pool.Exec(ctx, `UPDATE context_blocks SET embedding = array_fill(0.1::real, ARRAY[1024])::vector WHERE id = $1`, id); err != nil {
		t.Fatal(err)
	}
	left("the block embedded", false)
	if _, err := pool.Exec(ctx, `UPDATE context_blocks SET embedding_stale = true WHERE id = $1`, id); err != nil {
		t.Fatal(err)
	}
	left("the block stale", true)
}

// TestM210BlobListsReadTheirPage (issue #536): the newest blobs of a scope come
// from its own range, and scopes are merged by the time of the write.
func TestM210BlobListsReadTheirPage(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `INSERT INTO context_blobs (category, title, filename, mime_type, file_size, data, scope, tags, updated_at)
		SELECT 'c-' || i % 3, 'blob ' || i, 'f' || i, 'text/plain', 1, 'x'::bytea, 'blob-' || i % 2, ARRAY['t' || i % 5], '2026-01-01'::timestamptz + (i / 4) * interval '1 minute' FROM generate_series(1, 20000) i`); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `VACUUM ANALYZE context_blobs`); err != nil {
		t.Fatal(err)
	}
	eachPlan(t, pool, store.NewestBlobsSQLForTest(""), []any{[]string{"blob-0", "blob-1", "blob-none"}, 50}, func(plan string, c testdb.PlanCost) {
		if c.Buffers > 40 {
			t.Errorf("%s: %d buffers for the 50 newest of two scopes of 10 000:\n%s", plan, c.Buffers, c.Plan)
		}
	})
	list := func(blobs []store.BlobMeta, err error) []string {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		titles := make([]string, len(blobs))
		for i, b := range blobs {
			titles[i] = b.Title
		}
		return titles
	}
	reference := func(where string, limit int) (titles []string) {
		t.Helper()
		if err := pool.QueryRow(ctx, `SELECT COALESCE(array_agg(title), '{}') FROM (SELECT title FROM context_blobs WHERE `+where+` ORDER BY updated_at DESC, id DESC LIMIT $1) x`, limit).Scan(&titles); err != nil {
			t.Fatal(err)
		}
		return titles
	}
	both := []string{"blob-1", "blob-0", "blob-1"}
	if got, want := list(store.ListBlobs(ctx, pool, both, 30)), reference("true", 30); !slices.Equal(got, want) {
		t.Errorf("ListBlobs over two scopes, one named twice: %v, want %v", got, want)
	}
	if got, want := list(store.ListBlobs(ctx, pool, []string{"blob-1"}, 0)), reference("scope = 'blob-1'", 50); !slices.Equal(got, want) {
		t.Errorf("ListBlobs over one scope: %v, want %v", got, want)
	}
	if got, want := list(store.SearchBlobs(ctx, pool, both, "c-1", []string{"t2", "t3"}, "text/plain", 25)), reference("category = 'c-1' AND tags && '{t2,t3}'", 25); !slices.Equal(got, want) {
		t.Errorf("SearchBlobs with every filter: %v, want %v", got, want)
	}
	if got := list(store.SearchBlobs(ctx, pool, both, "", nil, "image/png", 25)); len(got) != 0 {
		t.Errorf("SearchBlobs for a type nobody stored: %v", got)
	}
}

// TestM210ReleaseHoldCountsReleases (issue #536): a tenant reader's first
// release of a block is never held, however often the block failed before it was
// parked; from the second on the hold doubles with each release.
func TestM210ReleaseHoldCountsReleases(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	tenant := ownerTenant(t, pool, "m210-rel", "m210-rel")
	id := ownerSeed(t, pool, "m210-rel", "knowledge", 1)[0]
	fail := func(class store.EmbedFailureClass) {
		t.Helper()
		if err := store.RecordEmbedFailure(ctx, pool, id, class, "x", time.Minute, time.Hour); err != nil {
			t.Fatal(err)
		}
	}
	fail(store.EmbedFailureWire)
	fail(store.EmbedFailureWire)
	fail(store.EmbedFailureOversize)
	rel := store.BackfillRelease{Class: store.EmbedFailureOversize, TenantID: tenant, Hold: time.Hour, HoldCap: 24 * time.Hour}
	release := func(when string, held int64, hold time.Duration) {
		t.Helper()
		dry, err := store.ReleaseBackfillMemos(ctx, pool, rel)
		if err != nil {
			t.Fatal(err)
		}
		if dry.Held != held || dry.Counted != 1-held {
			t.Fatalf("%s: %d held, %d counted; want %d held", when, dry.Held, dry.Counted, held)
		}
		if held == 1 {
			var since time.Time
			if err := pool.QueryRow(ctx, `SELECT first_seen FROM context_embed_failures WHERE block_id = $1`, id).Scan(&since); err != nil {
				t.Fatal(err)
			}
			if got := dry.HeldUntil.Sub(since); got != hold {
				t.Errorf("%s: the hold is %v, want %v", when, got, hold)
			}
			if _, err := pool.Exec(ctx, `UPDATE context_embed_failures SET first_seen = first_seen - interval '30 hours' WHERE block_id = $1`, id); err != nil {
				t.Fatal(err)
			}
			if dry, err = store.ReleaseBackfillMemos(ctx, pool, rel); err != nil {
				t.Fatal(err)
			}
		}
		confirm := rel
		confirm.Confirm, confirm.AsOf = &dry.Counted, &dry.AsOf
		if res, err := store.ReleaseBackfillMemos(ctx, pool, confirm); err != nil || res.Released != 1 {
			t.Fatalf("%s: released %d, %v", when, res.Released, err)
		}
		fail(store.EmbedFailureOversize)
	}
	release("first release after three failures", 0, 0)
	release("second release", 1, time.Hour)
	release("third release", 1, 2*time.Hour)
	release("fourth release", 1, 4*time.Hour)
}

// TestM193BuildsBelowItsThreshold: 193 builds inline at one row below 500 000
// and warns at exactly 500 000, by the count it is given.
func TestM193BuildsBelowItsThreshold(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	ctx := context.Background()
	for rows, built := range map[int]bool{499999: true, 500000: false} {
		pool := testdb.SetupTestDBUpTo(t, 192)
		if _, err := pool.Exec(ctx, fmt.Sprintf(`CREATE OR REPLACE FUNCTION ctx_migration_rows(p_rel regclass, p_threshold bigint) RETURNS bigint LANGUAGE sql AS 'SELECT %d::bigint'`, rows)); err != nil {
			t.Fatal(err)
		}
		if err := store.RunMigrationsUpTo(ctx, pool, 193); err != nil {
			t.Fatal(err)
		}
		if _, stands := readIndexes(t, pool, "idx_embedding_pending_type_scope")["idx_embedding_pending_type_scope"]; stands != built {
			t.Errorf("at %d rows the index stands: %v, want %v", rows, stands, built)
		}
	}
}

// TestTextChangeWritesTheMetadataOnce (issue #452): an update that changes a
// block's title or content and its metadata writes the document once, though
// the guard's marks end with the text; one that sends the text the row holds
// keeps them.
func TestTextChangeWritesTheMetadataOnce(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	for _, s := range []string{
		`CREATE TABLE m210_metadata_writes (id uuid, had_mark boolean, has_mark boolean)`,
		`CREATE FUNCTION m210_note() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN
		   INSERT INTO m210_metadata_writes VALUES (NEW.id, OLD.metadata ? 'guard_checked_at', NEW.metadata ? 'guard_checked_at'); RETURN NULL; END $$`,
		`CREATE TRIGGER m210_note AFTER UPDATE ON context_blocks FOR EACH ROW WHEN (OLD.metadata IS DISTINCT FROM NEW.metadata) EXECUTE FUNCTION m210_note()`,
	} {
		if _, err := pool.Exec(ctx, s); err != nil {
			t.Fatal(err)
		}
	}
	mark := func(id string) {
		t.Helper()
		if _, err := pool.Exec(ctx, `UPDATE context_blocks SET metadata = metadata || '{"guard_checked_at": "2026-12-22T00:00:00Z", "guard_verdict": "keep"}' WHERE id = $1`, id); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `TRUNCATE m210_metadata_writes`); err != nil {
			t.Fatal(err)
		}
	}
	check := func(what, id string, marked bool) {
		t.Helper()
		var writes int
		var has bool
		if err := pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM m210_metadata_writes WHERE id = $1), metadata ? 'guard_checked_at' OR metadata ? 'guard_verdict' FROM context_blocks WHERE id = $1`, id).Scan(&writes, &has); err != nil {
			t.Fatal(err)
		}
		if writes != 1 || has != marked {
			t.Errorf("%s: the metadata was written %d times and holds a mark: %v; want once, %v", what, writes, has, marked)
		}
	}
	str := func(s string) *string { return &s }
	b := storeTyped(t, pool, "m210-md", "one", "knowledge")
	for _, c := range []struct {
		what   string
		data   store.UpdateBlockData
		marked bool
	}{
		{"another title with a merge", store.UpdateBlockData{Title: str("two"), MetadataMerge: map[string]any{"k": 1}}, false},
		{"another content with a merge", store.UpdateBlockData{Content: str("other"), MetadataMerge: map[string]any{"k": 2}}, false},
		{"another title with a document", store.UpdateBlockData{Title: str("three"), Metadata: map[string]any{"k": 3}}, false},
		{"the same title with a merge", store.UpdateBlockData{Title: str("three"), MetadataMerge: map[string]any{"k": 4}}, true},
		{"a merge alone", store.UpdateBlockData{MetadataMerge: map[string]any{"k": 5}}, true},
	} {
		mark(b.ID)
		if _, _, err := store.UpdateBlock(ctx, pool, b.ID, c.data, []string{"m210-md"}); err != nil {
			t.Fatalf("%s: %v", c.what, err)
		}
		check(c.what, b.ID, c.marked)
	}

	var issue string
	if err := pool.QueryRow(ctx, `INSERT INTO context_blocks (category, title, content, scope, type_name, workflow_status)
		VALUES ('issue', '#7 seven', 'b', 'm210-md', 'issue', 'backlog') RETURNING id::text`).Scan(&issue); err != nil {
		t.Fatal(err)
	}
	mark(issue)
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := store.UpdateIssueBlock(ctx, tx, issue, store.IssueUpdate{Title: str("eight"), Metadata: map[string]any{"k": 1}}, nil, []string{"m210-md"}); err != nil {
		t.Fatalf("issue: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	check("an issue's title with metadata", issue, false)
}

// TestNoTitleIsComparedByLanguage (issue #525): no btree of context_blocks holds
// the title in the database's collation, and ANALYZE sorts no sample of it. On a
// cluster of a glibc locale one title of emoji or CJK extension characters
// costs either of them up to seconds.
func TestNoTitleIsComparedByLanguage(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	var byLanguage []string
	if err := pool.QueryRow(ctx, `SELECT COALESCE(array_agg(c.relname::text), '{}')
		  FROM pg_index i JOIN pg_class c ON c.oid = i.indexrelid JOIN pg_am am ON am.oid = c.relam
		  JOIN LATERAL unnest(i.indkey::int2[], i.indcollation::oid[]) AS k(att, coll) ON true
		  JOIN pg_attribute a ON a.attrelid = i.indrelid AND a.attnum = k.att
		 WHERE i.indrelid = 'context_blocks'::regclass AND am.amname = 'btree' AND a.attname = 'title'
		   AND k.coll <> (SELECT oid FROM pg_collation WHERE collname = 'C')`).Scan(&byLanguage); err != nil {
		t.Fatal(err)
	}
	if len(byLanguage) != 0 {
		t.Errorf("btrees that compare the title in the database's collation: %v", byLanguage)
	}
	var target *int
	if err := pool.QueryRow(ctx, `SELECT attstattarget FROM pg_attribute WHERE attrelid = 'context_blocks'::regclass AND attname = 'title'`).Scan(&target); err != nil || target == nil || *target != 0 {
		t.Errorf("statistics target of the title: %v, %v; want 0", target, err)
	}
}

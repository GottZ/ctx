//go:build integration

package store_test

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// datePass runs the date pass over every block, writing unless dry, and returns
// the titles of the blocks it found stale with whether their rows were.
func datePass(t *testing.T, pool *pgxpool.Pool, dry bool) map[string]bool {
	t.Helper()
	ctx := context.Background()
	stale := map[string]bool{}
	for after := ""; ; {
		blocks, err := store.PickDatedBlocks(ctx, pool, after, 2) // several batches
		if err != nil {
			t.Fatal(err)
		}
		for _, b := range blocks {
			after = b.ID
			times, rows := b.Stale()
			if !times && !rows {
				continue
			}
			stale[b.Title] = rows
			if dry {
				continue
			}
			if applied, err := b.Redate(ctx, pool, times, rows); err != nil || !applied {
				t.Fatalf("redate %q: applied %v, %v", b.Title, applied, err)
			}
		}
		if len(blocks) < 2 {
			return stale
		}
	}
}

// TestDatePassFindsAndWritesOnlyOtherDates (#451): of blocks written and
// reviewed under an earlier extraction (one that knew no year past 2039, as the
// one before issue #437, and one that yielded a date more) and under the one in
// force, the pass finds those whose
// dates are not the content's now, writes them, and finds none after that. A
// review that covers the extraction in force stands with the dates the LLM
// found; one that does not goes, and the block is due again.
func TestDatePassFindsAndWritesOnlyOtherDates(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	earlier := func(content string) (out []time.Time) {
		for _, at := range store.ExtractDates(content) {
			if at.Year() < 2040 {
				out = append(out, at)
			}
		}
		return out
	}
	day := func(s string) time.Time {
		at, err := time.Parse("2006-01-02", s)
		if err != nil {
			t.Fatal(err)
		}
		return at
	}
	const text = "first on 2031-02-03, then on 2045-06-07"
	write := func(title, content string) *store.Block {
		t.Helper()
		b, err := store.UpsertBlock(ctx, pool, "c", title, content, nil, nil, "private", true, store.SensitivityWrite{}, "")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.RefreshBlockTemporal(ctx, pool, b); err != nil {
			t.Fatal(err)
		}
		return b
	}
	review := func(b *store.Block, found ...time.Time) {
		t.Helper()
		if applied, err := store.PopulateTemporalReview(ctx, pool, b.ID, b.Title, b.Content, found, b.CreatedAt); err != nil || !applied {
			t.Fatalf("review %q: %v %v", b.Title, applied, err)
		}
	}
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	llm := day("2033-01-01")

	restore := store.SetTemporalExtractionForTest(earlier)
	old := write("written under the earlier extraction", text)
	oldReview := write("reviewed under the earlier extraction", text)
	review(oldReview, day("2031-02-03"), llm)
	newReview := write("written earlier, reviewed now", text)
	unrecorded := write("reviewed before reviews recorded their extraction", "on 2031-02-03")
	review(unrecorded, day("2031-02-03"), llm)
	exec(`UPDATE context_temporal_reviews SET extraction = NULL WHERE block_id = $1`, unrecorded.ID)
	restore()
	restore = store.SetTemporalExtractionForTest(func(content string) []time.Time {
		return append(store.ExtractDates(content), day("2019-08-09"))
	})
	wider := write("reviewed under an extraction that yielded a date more", text)
	review(wider, day("2031-02-03"), day("2045-06-07"), day("2019-08-09"), llm)
	restore()
	review(newReview, day("2031-02-03"), day("2045-06-07"), llm)

	current := write("written now", text)
	reviewed := write("reviewed now", text)
	review(reviewed, day("2031-02-03"), day("2045-06-07"), llm)
	rowless := write("without rows", text)
	exec(`DELETE FROM context_temporal WHERE block_id = $1`, rowless.ID)
	leftover := write("with the rows of an earlier content", text)
	exec(`INSERT INTO context_temporal (block_id, dimension, value, source_time) VALUES ($1, 'year', '2030', '2030-01-01')`, leftover.ID)
	dateless := write("without a date", "nothing")
	mapped := write("a generated map", text)
	exec(`UPDATE context_blocks SET type_name = 'system-meta', content_times = NULL WHERE id = $1`, mapped.ID)
	archived := write("archived", text)
	exec(`UPDATE context_blocks SET is_archived = true, content_times = NULL WHERE id = $1`, archived.ID)
	exec(`UPDATE context_blocks SET updated_at = '2026-01-01'`)

	want := map[string]bool{old.Title: true, oldReview.Title: true, newReview.Title: false, wider.Title: true, rowless.Title: true, leftover.Title: true}
	check := func(what string, got, want map[string]bool) {
		t.Helper()
		for title, rows := range want {
			if r, ok := got[title]; !ok || r != rows {
				t.Errorf("%s: %q found stale %v, its rows %v; want true, %v", what, title, ok, r, rows)
			}
		}
		for title := range got {
			if _, ok := want[title]; !ok {
				t.Errorf("%s: %q was found stale", what, title)
			}
		}
	}
	check("dry run", datePass(t, pool, true), want)
	testdb.WantBlockDates(t, pool, old.ID, "after a dry run", []string{"2031-02-03"})
	check("live run", datePass(t, pool, false), want)
	check("the run after it", datePass(t, pool, true), nil)

	both := []string{"2031-02-03", "2045-06-07"}
	for _, b := range []*store.Block{old, oldReview, wider, rowless, leftover, current} {
		testdb.WantBlockDates(t, pool, b.ID, b.Title, both)
	}
	for _, b := range []*store.Block{newReview, reviewed} {
		testdb.WantBlockDates(t, pool, b.ID, b.Title, both, append([]string{"2033-01-01"}, both...))
	}
	testdb.WantBlockDates(t, pool, unrecorded.ID, unrecorded.Title, []string{"2031-02-03"}, []string{"2031-02-03", "2033-01-01"})
	testdb.WantBlockDates(t, pool, dateless.ID, dateless.Title, nil)
	due := map[string]bool{}
	rows, err := pool.Query(ctx, `SELECT title, `+store.TemporalReviewDueCol+` FROM context_blocks WHERE id = ANY($1::uuid[])`,
		[]string{oldReview.ID, wider.ID, newReview.ID, unrecorded.ID, reviewed.ID})
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var title string
		var d bool
		if err := rows.Scan(&title, &d); err != nil {
			t.Fatal(err)
		}
		due[title] = d
	}
	for b, want := range map[*store.Block]bool{oldReview: true, wider: true, newReview: false, unrecorded: false, reviewed: false} {
		if due[b.Title] != want {
			t.Errorf("%q: review due %v, want %v", b.Title, due[b.Title], want)
		}
	}
	var moved int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM context_blocks WHERE updated_at <> '2026-01-01'`).Scan(&moved); err != nil || moved != 0 {
		t.Errorf("the pass moved updated_at of %d blocks (%v)", moved, err)
	}
}

// TestDatePassLeavesWhatIsWrittenMeanwhile: a content written between the
// pass's read of a block and its write keeps its own dates, on both of the
// pass's writes; a review written there stands with the dates the LLM found;
// and a block deleted there is no error.
func TestDatePassLeavesWhatIsWrittenMeanwhile(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	write := func(content string) *store.Block {
		t.Helper()
		b, err := store.UpsertBlock(ctx, pool, "c", "raced", content, nil, nil, "private", true, store.SensitivityWrite{}, "")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.RefreshBlockTemporal(ctx, pool, b); err != nil {
			t.Fatal(err)
		}
		return b
	}
	pick := func() store.DatedBlock {
		t.Helper()
		read, err := store.PickDatedBlocks(ctx, pool, "", 10)
		if err != nil || len(read) != 1 {
			t.Fatalf("read %d blocks, %v", len(read), err)
		}
		return read[0]
	}
	for _, rows := range []bool{true, false} {
		b := write("on 2031-02-03")
		read := pick()
		write("on 2032-05-04")
		if applied, err := read.Redate(ctx, pool, true, rows); err != nil || applied {
			t.Errorf("rows %v: applied %v, %v, over a content written meanwhile", rows, applied, err)
		}
		testdb.WantBlockDates(t, pool, b.ID, "the content written meanwhile", []string{"2032-05-04"})
		if _, err := pool.Exec(ctx, `DELETE FROM context_blocks WHERE id = $1`, b.ID); err != nil {
			t.Fatal(err)
		}
		if applied, err := read.Redate(ctx, pool, true, rows); err != nil || applied {
			t.Errorf("rows %v: applied %v, %v, over a deleted block", rows, applied, err)
		}
	}

	b := write("on 2031-02-03")
	if _, err := pool.Exec(ctx, `UPDATE context_blocks SET content_times = NULL WHERE id = $1`, b.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `DELETE FROM context_temporal WHERE block_id = $1`, b.ID); err != nil {
		t.Fatal(err)
	}
	read := pick()
	found := append(store.ExtractDates(b.Content), time.Date(2033, 1, 1, 0, 0, 0, 0, time.UTC))
	if applied, err := store.PopulateTemporalReview(ctx, pool, b.ID, b.Title, b.Content, found, b.CreatedAt); err != nil || !applied {
		t.Fatalf("review: %v %v", applied, err)
	}
	if applied, err := read.Redate(ctx, pool, true, true); err != nil || !applied {
		t.Errorf("applied %v, %v, beside a review written meanwhile", applied, err)
	}
	testdb.WantBlockDates(t, pool, b.ID, "the block reviewed meanwhile", []string{"2031-02-03"}, []string{"2031-02-03", "2033-01-01"})
	var due bool
	if err := pool.QueryRow(ctx, `SELECT `+store.TemporalReviewDueCol+` FROM context_blocks WHERE id = $1`, b.ID).Scan(&due); err != nil || due {
		t.Errorf("the review written meanwhile is gone (due %v, %v)", due, err)
	}
}

// TestFinishBlockTemporalOutlivesItsCaller: the afterwork of a write no request
// waits for runs on after the caller's context ended; the block is committed,
// and nothing would run it again.
func TestFinishBlockTemporalOutlivesItsCaller(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	b, err := store.UpsertBlock(context.Background(), pool, "c", "left", "on 2031-02-03", nil, nil, "private", true, store.SensitivityWrite{}, "")
	if err != nil {
		t.Fatal(err)
	}
	gone, cancel := context.WithCancel(context.Background())
	cancel()
	store.FinishBlockTemporal(gone, pool, b)
	testdb.WantBlockDates(t, pool, b.ID, "a caller that is gone", []string{"2031-02-03"})
	store.FinishBlockTemporal(gone, pool, nil) // no block, no write
}

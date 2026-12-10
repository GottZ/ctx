//go:build integration

// Issue #451 (perf section): the temporal writers build their rows with
// BuildTemporalBatch, which since that issue writes all of a block's rows with
// ONE insert (temporalInsertSQL) instead of a statement per row, and they send
// the content's hash in the place of the content. These tests hold the
// acceptance of the issue: the rows of every temporal writer are the rows the
// statement-per-row batch wrote, over a corpus of 0 to 155 dates, and the hash
// the writers compute is the block row's content_hash.
//
//	go test -tags=integration ./internal/store/ -run 'TestTemporalBatch|TestContentHashHex' -count=1 -v
package store_test

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// statementPerRowBatch is BuildTemporalBatch as it was before issue #451, the
// reference of the differential: the DELETE, then one INSERT … ON CONFLICT DO
// NOTHING per row.
func statementPerRowBatch(blockID string, times []time.Time, links ...[]string) *pgx.Batch {
	const insert = `INSERT INTO context_temporal (block_id, dimension, value, source_time)
		VALUES ($1, $2, $3, $4) ON CONFLICT DO NOTHING`
	batch := &pgx.Batch{}
	batch.Queue(`DELETE FROM context_temporal WHERE block_id = $1`, blockID)
	var linkTargets []string
	if len(links) > 0 {
		linkTargets = links[0]
	}
	sentinel := time.Unix(0, 0).UTC()
	if len(times) == 0 && len(linkTargets) == 0 {
		batch.Queue(insert, blockID, "_none", "", sentinel)
		return batch
	}
	for _, t := range times {
		for _, dim := range store.ExpandDimensions(t) {
			batch.Queue(insert, blockID, dim.Dimension, dim.Value, t)
		}
	}
	for _, target := range linkTargets {
		if target != "" {
			batch.Queue(insert, blockID, "link", target, sentinel)
		}
	}
	return batch
}

func i451Send(t *testing.T, pool *pgxpool.Pool, batch *pgx.Batch) {
	t.Helper()
	if err := pool.SendBatch(context.Background(), batch).Close(); err != nil {
		t.Fatalf("send batch: %v", err)
	}
}

// i451Rows is every dimension row of a block, "dimension|value|source_time",
// sorted.
func i451Rows(t *testing.T, pool *pgxpool.Pool, id string) []string {
	t.Helper()
	rows, err := pool.Query(context.Background(),
		`SELECT dimension, value, source_time FROM context_temporal WHERE block_id = $1`, id)
	if err != nil {
		t.Fatalf("read rows: %v", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var dim, val string
		var src time.Time
		if err := rows.Scan(&dim, &val, &src); err != nil {
			t.Fatalf("scan: %v", err)
		}
		out = append(out, dim+"|"+val+"|"+src.UTC().Format(time.RFC3339Nano))
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows: %v", err)
	}
	slices.Sort(out)
	return out
}

// i451Content is a content with n dates, one of them written twice.
func i451Content(n int) string {
	var b strings.Builder
	b.WriteString("Changelog of the wave.\n")
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for i := range n {
		fmt.Fprintf(&b, "- %s: entry %d, port %d.\n", start.AddDate(0, 0, 3*i).Format("2006-01-02"), i, 2040+i)
	}
	if n > 0 {
		fmt.Fprintf(&b, "Again: %s.\n", start.Format("2006-01-02"))
	}
	return b.String()
}

func i451Block(t *testing.T, pool *pgxpool.Pool, title, content string) *store.Block {
	t.Helper()
	b, err := store.UpsertBlock(context.Background(), pool, "i451", title, content, nil, nil, "private", false, store.SensitivityWrite{}, "")
	if err != nil {
		t.Fatalf("upsert %s: %v", title, err)
	}
	return b
}

// TestTemporalBatchRowsOfEveryWriterMatchTheStatementPerRowBatch runs every
// temporal writer over the corpus and compares its rows with the rows the
// statement-per-row batch writes from the same anchors into a block of its
// own.
func TestTemporalBatchRowsOfEveryWriterMatchTheStatementPerRowBatch(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()

	type check struct {
		name   string
		target *store.Block
		ref    *store.Block
		times  []time.Time
		at     time.Time
	}
	var checks []check
	var backfilled []check
	for _, n := range []int{0, 1, 2, 11, 21, 70, 155} {
		content := i451Content(n)
		times := store.ExtractDates(content)
		if want := n; len(times) != want {
			t.Fatalf("corpus of %d dates: ExtractDates found %d", n, len(times))
		}
		mk := func(writer string) check {
			name := fmt.Sprintf("%s/%d", writer, n)
			c := check{name: name, target: i451Block(t, pool, "i451-"+name, content), ref: i451Block(t, pool, "i451-ref-"+name, content), times: times}
			c.at = c.target.CreatedAt
			return c
		}

		c := mk("refresh")
		if applied, err := store.RefreshTemporal(ctx, pool, c.target.ID, content, c.at); err != nil || !applied {
			t.Fatalf("%s: applied=%v err=%v", c.name, applied, err)
		}
		checks = append(checks, c)

		// The creation time on a content date: a (source_time, dimension)
		// conflict inside the one insert, which ON CONFLICT DO NOTHING skips.
		c = mk("refresh-created-on-a-date")
		if n > 0 {
			c.at = times[0]
		}
		if applied, err := store.RefreshTemporal(ctx, pool, c.target.ID, content, c.at); err != nil || !applied {
			t.Fatalf("%s: applied=%v err=%v", c.name, applied, err)
		}
		checks = append(checks, c)

		c = mk("refresh-block")
		if applied, err := store.RefreshBlockTemporal(ctx, pool, c.target); err != nil || !applied {
			t.Fatalf("%s: applied=%v err=%v", c.name, applied, err)
		}
		checks = append(checks, c)

		c = mk("populate")
		if applied, err := store.PopulateTemporal(ctx, pool, c.target.ID, content, times, c.at); err != nil || !applied {
			t.Fatalf("%s: applied=%v err=%v", c.name, applied, err)
		}
		checks = append(checks, c)

		c = mk("review")
		if applied, err := store.PopulateTemporalReview(ctx, pool, c.target.ID, c.target.Title, content, times, c.at); err != nil || !applied {
			t.Fatalf("%s: applied=%v err=%v", c.name, applied, err)
		}
		checks = append(checks, c)

		backfilled = append(backfilled, mk("backfill"))
	}

	// The reference rows; every reference block holds rows before the
	// backfill runs, so the backfill writes the backfill targets only.
	for _, c := range append(slices.Clone(checks), backfilled...) {
		i451Send(t, pool, statementPerRowBatch(c.ref.ID, store.TemporalAnchorsForTest(c.times, c.at)))
	}
	n, err := store.BackfillTemporal(ctx, pool)
	if err != nil {
		t.Fatalf("backfill: %v", err)
	}
	if n != len(backfilled) {
		t.Fatalf("backfill wrote %d blocks, want the %d backfill targets", n, len(backfilled))
	}
	checks = append(checks, backfilled...)

	for _, c := range checks {
		got, want := i451Rows(t, pool, c.target.ID), i451Rows(t, pool, c.ref.ID)
		if len(want) == 0 {
			t.Fatalf("%s: the reference wrote no row", c.name)
		}
		if !slices.Equal(got, want) {
			t.Errorf("%s: %d rows, the statement-per-row batch wrote %d; first difference %s",
				c.name, len(got), len(want), firstDifference(got, want))
		}
	}
}

func firstDifference(got, want []string) string {
	for i := range min(len(got), len(want)) {
		if got[i] != want[i] {
			return fmt.Sprintf("at %d: %q vs %q", i, got[i], want[i])
		}
	}
	return fmt.Sprintf("lengths %d vs %d", len(got), len(want))
}

// TestTemporalBatchMatchesTheStatementPerRowBatch compares the two batches
// where no writer reaches today: the links (BuildTemporalBatch's variadic
// argument has no production caller), an anchor repeated, links of only empty
// strings.
func TestTemporalBatchMatchesTheStatementPerRowBatch(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupTestDB(t)
	day := time.Date(2026, 3, 29, 0, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		name  string
		times []time.Time
		links [][]string
	}{
		{"no anchor", nil, nil},
		{"an anchor repeated", []time.Time{day, day.Add(time.Hour), day}, nil},
		{"links beside dates", []time.Time{day}, [][]string{{"Projektnotiz", "", "Architecture"}}},
		{"links only", nil, [][]string{{"A", "B"}}},
		{"links of only empty strings", nil, [][]string{{"", ""}}},
	} {
		t.Run(c.name, func(t *testing.T) {
			b := i451Block(t, pool, "i451-batch-"+c.name, "x")
			ref := i451Block(t, pool, "i451-batch-ref-"+c.name, "x")
			batch, _ := store.BuildTemporalBatch(b.ID, c.times, c.links...)
			i451Send(t, pool, batch)
			i451Send(t, pool, statementPerRowBatch(ref.ID, c.times, c.links...))
			if got, want := i451Rows(t, pool, b.ID), i451Rows(t, pool, ref.ID); !slices.Equal(got, want) {
				t.Errorf("rows %q, the statement-per-row batch wrote %q", got, want)
			}
		})
	}
}

// TestContentHashHexIsTheStoredContentHash: the hash the temporal writers
// send is the generated column's value for the same content, and the review's
// mark is the version the due check reads off the block row.
func TestContentHashHexIsTheStoredContentHash(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	for i, content := range []string{
		"plain ASCII",
		"Grüße aus Köln, März 2026",
		"e\u0301 combining, 部署, 🚀",
		"CRLF\r\nline\ttab",
		strings.Repeat("50 KB of text, 2026-01-01. ", 1900),
	} {
		b := i451Block(t, pool, fmt.Sprintf("i451-hash-%d", i), content)
		var stored string
		if err := pool.QueryRow(ctx, `SELECT content_hash FROM context_blocks WHERE id = $1`, b.ID).Scan(&stored); err != nil {
			t.Fatalf("read content_hash: %v", err)
		}
		if got := store.ContentHashHexForTest(content); got != stored {
			t.Errorf("content %d: contentHashHex %s, content_hash %s", i, got, stored)
		}
		if applied, err := store.PopulateTemporalReview(ctx, pool, b.ID, b.Title, content, store.ExtractDates(content), b.CreatedAt); err != nil || !applied {
			t.Fatalf("content %d: review applied=%v err=%v", i, applied, err)
		}
		var due bool
		if err := pool.QueryRow(ctx, `SELECT `+store.TemporalReviewDueCol+` FROM context_blocks WHERE id = $1`, b.ID).Scan(&due); err != nil {
			t.Fatalf("content %d: read due: %v", i, err)
		}
		if due {
			t.Errorf("content %d: the block is due for review right after its review: the mark is not the block's version", i)
		}
	}
}

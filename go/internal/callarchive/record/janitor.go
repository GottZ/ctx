package record

import (
	"context"
	"fmt"
	"log/slog"
	"math"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// janitorStats is the janitor's last run.
type janitorStats struct {
	at     time.Time
	oldest time.Time
	err    string
	// chunks and chunksRead: the archive's chunks at the last measurement,
	// and how many of them it read (the young and the changed ones).
	chunks, chunksRead int
}

// Run is the janitor loop: once at the start, then every JanitorEvery until
// ctx ends.
func (r *Recorder) Run(ctx context.Context) {
	t := time.NewTicker(r.opts.JanitorEvery)
	defer t.Stop()
	for {
		r.janitorOnce(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (r *Recorder) janitorOnce(ctx context.Context) {
	var err error
	func() {
		defer func() {
			if p := recover(); p != nil {
				err = fmt.Errorf("call archive: janitor panicked: %v", p)
			}
		}()
		err = r.Janitor(ctx)
	}()
	r.jmu.Lock()
	r.jstats.at = time.Now()
	r.jstats.err = ""
	if err != nil {
		r.jstats.err = "janitor failed (see the log)"
	}
	r.jmu.Unlock()
	if err != nil {
		slog.Warn("call archive: janitor failed", "error", err)
	}
}

// presentSQL: the table exists (a schema before migration 204 has none).
const presentSQL = `SELECT to_regclass('context_call_archive') IS NOT NULL`

// chunksSQL lists the archive's chunks, oldest first, with their end.
const chunksSQL = `SELECT range_end FROM timescaledb_information.chunks
 WHERE hypertable_schema = current_schema() AND hypertable_name = 'context_call_archive'
 ORDER BY range_end`

// strataLostSQL counts the strata (pipeline, prompt version, outcome class)
// whose every row lies before $1, the end of the chunks about to be dropped:
// what the archive will no longer hold an example of (ENTWURF §E6, the
// measure the durable sample of a later wave would hang on).
const strataLostSQL = `WITH doomed AS (
   SELECT DISTINCT pipeline, coalesce(prompt_version, '') AS v,
          CASE WHEN status IS NULL THEN coalesce(error_class, 'none')
               WHEN status BETWEEN 200 AND 299 THEN 'ok' ELSE 'http_' || status::text END AS outcome
     FROM context_call_archive WHERE created_at < $1)
 SELECT count(*)::bigint FROM doomed d
  WHERE NOT EXISTS (
   SELECT 1 FROM context_call_archive a
    WHERE a.created_at >= $1 AND a.pipeline = d.pipeline AND coalesce(a.prompt_version, '') = d.v
      AND CASE WHEN a.status IS NULL THEN coalesce(a.error_class, 'none')
               WHEN a.status BETWEEN 200 AND 299 THEN 'ok' ELSE 'http_' || a.status::text END = d.outcome)`

// dropSQL drops every chunk that ends at or before $1.
const dropSQL = `SELECT count(*)::bigint FROM drop_chunks('context_call_archive', older_than => $1::timestamptz)`

// Janitor is one run: drop the chunks past archive.retention_days, then —
// as a fallback, since the writer keeps the budget at the admission — the
// oldest chunks while the archive holds more than archive.max_bytes (never
// the newest chunk); count the strata whose last row went with a dropped
// chunk; measure the stored bytes per pipeline for the writer's running sum.
func (r *Recorder) Janitor(ctx context.Context) error {
	r.janitorRun.Lock()
	defer r.janitorRun.Unlock()
	pool := r.opts.Pool
	if pool == nil {
		return nil
	}
	var present bool
	if err := pool.QueryRow(ctx, presentSQL).Scan(&present); err != nil {
		return fmt.Errorf("call archive: janitor: %w", err)
	}
	if !present {
		return nil
	}
	pol := r.policy()
	if pol.RetentionDays > 0 {
		if _, err := r.dropBefore(ctx, pool, retentionCutoff(time.Now(), pol.RetentionDays)); err != nil {
			return err
		}
	}
	if err := r.measure(ctx, pool); err != nil {
		return err
	}
	for pol.MaxBytes > 0 && r.budget.total() > pol.MaxBytes {
		ends, err := chunkEnds(ctx, pool)
		if err != nil {
			return err
		}
		if len(ends) < 2 {
			break // the newest chunk stays
		}
		dropped, err := r.dropBefore(ctx, pool, ends[0])
		if err != nil {
			return err
		}
		if dropped == 0 {
			break // nothing more this run can drop: no loop on a chunk that stays
		}
		if err := r.measure(ctx, pool); err != nil {
			return err
		}
	}
	var oldest *time.Time
	if err := pool.QueryRow(ctx, `SELECT min(created_at) FROM context_call_archive`).Scan(&oldest); err != nil {
		return fmt.Errorf("call archive: janitor: oldest: %w", err)
	}
	r.jmu.Lock()
	r.jstats.oldest = time.Time{}
	if oldest != nil {
		r.jstats.oldest = *oldest
	}
	r.jmu.Unlock()
	return nil
}

// durationDays is how many whole days a time.Duration holds (about 292
// years).
const durationDays = int(math.MaxInt64 / (24 * time.Hour))

// retentionCutoff is days before now. A setting past durationDays reads as
// durationDays: the product would wrap and put the cutoff into the future,
// where every chunk is due, the newest included (#698 point 5). No row is
// that old, so the setting still means what it says: nothing is due.
func retentionCutoff(now time.Time, days int) time.Time {
	return now.Add(-time.Duration(min(days, durationDays)) * 24 * time.Hour)
}

func chunkEnds(ctx context.Context, pool *pgxpool.Pool) ([]time.Time, error) {
	rows, err := pool.Query(ctx, chunksSQL)
	if err != nil {
		return nil, fmt.Errorf("call archive: janitor: chunks: %w", err)
	}
	defer rows.Close()
	var out []time.Time
	for rows.Next() {
		var t time.Time
		if err := rows.Scan(&t); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// dropBefore drops the chunks that end at or before cutoff, counting the
// strata that lose their last row first; it returns how many it dropped.
func (r *Recorder) dropBefore(ctx context.Context, pool *pgxpool.Pool, cutoff time.Time) (int64, error) {
	ends, err := chunkEnds(ctx, pool)
	if err != nil {
		return 0, err
	}
	var edge time.Time
	for _, e := range ends {
		if !e.After(cutoff) {
			edge = e
		}
	}
	if edge.IsZero() {
		return 0, nil
	}
	var lost int64
	if err := pool.QueryRow(ctx, strataLostSQL, edge).Scan(&lost); err != nil {
		return 0, fmt.Errorf("call archive: janitor: strata: %w", err)
	}
	var dropped int64
	if err := pool.QueryRow(ctx, dropSQL, edge).Scan(&dropped); err != nil {
		return 0, fmt.Errorf("call archive: janitor: drop chunks: %w", err)
	}
	r.cnt.chunksDropped.Add(dropped)
	r.cnt.strataLost.Add(lost)
	if dropped > 0 {
		slog.Info("call archive: chunks dropped", "chunks", dropped, "before", edge, "strata_lost", lost)
	}
	return dropped, nil
}

// measure replaces the budget's base with the stored bytes per pipeline.
// What the writer counted before the measurement began is in it; what it
// writes meanwhile stays counted on top (at worst a row twice until the
// next run — the error falls on the safe side).
//
// It reads the table chunk by chunk and keeps the sums of a chunk that is
// older than hotChunkAge (rows land only in the chunk of a call's start, so
// such a chunk takes no new rows) for as long as the chunk's insert, update
// and delete counters (pg_stat_all_tables) stand where they stood: a purge,
// a clear or a tenant delete moves them, and the next run reads that chunk
// again. So a run reads the young chunks and the changed ones, not the
// whole heap — with archive.retention_days 0 the table grows without a
// time limit, and the reads must not grow with it (review F7 of #689). A
// counter that is not flushed yet when a run reads it keeps an old sum one
// run longer: deletes in an old chunk count one run late, on the safe side
// of the budget.
func (r *Recorder) measure(ctx context.Context, pool *pgxpool.Pool) error {
	r.budget.mu.Lock()
	snap := make(map[string]int64, len(r.budget.since))
	for k, v := range r.budget.since {
		snap[k] = v
	}
	r.budget.mu.Unlock()

	chunks, err := chunkStats(ctx, pool)
	if err != nil {
		return err
	}
	hotEdge := time.Now().Add(-hotChunkAge)
	base := map[string]int64{}
	keep := make(map[string]chunkSums, len(chunks))
	read := 0
	for _, c := range chunks {
		sums, ok := r.chunkCache[c.name]
		if !ok || c.end.After(hotEdge) || sums.version != c.version {
			if sums.bytes, err = chunkSizes(ctx, pool, c.schema, c.table); err != nil {
				return err
			}
			sums.version = c.version
			read++
		}
		keep[c.name] = sums
		for p, n := range sums.bytes {
			base[p] += n
		}
	}
	r.chunkCache = keep
	r.jmu.Lock()
	r.jstats.chunksRead, r.jstats.chunks = read, len(chunks)
	r.jmu.Unlock()

	r.budget.mu.Lock()
	r.budget.base = base
	for k, v := range snap {
		r.budget.since[k] -= v
		if r.budget.since[k] == 0 {
			delete(r.budget.since, k)
		}
	}
	r.budget.mu.Unlock()
	return nil
}

// hotChunkAge: a chunk whose end lies less than this in the past may still
// take rows (a call that started before midnight, its insert queued) and is
// read on every run.
const hotChunkAge = 36 * time.Hour

// chunkSums are a chunk's stored bytes per pipeline and the counters they
// were read at.
type chunkSums struct {
	version [3]int64
	bytes   map[string]int64
}

// chunkInfo is one chunk of the archive: its name, end and counters.
type chunkInfo struct {
	name, schema, table string
	end                 time.Time
	version             [3]int64
}

// chunkStatsSQL lists the archive's chunks with the insert, update and
// delete counters of each.
const chunkStatsSQL = `SELECT c.chunk_schema, c.chunk_name, c.range_end,
       coalesce(s.n_tup_ins, 0), coalesce(s.n_tup_upd, 0), coalesce(s.n_tup_del, 0)
  FROM timescaledb_information.chunks c
  LEFT JOIN pg_stat_all_tables s ON s.schemaname = c.chunk_schema AND s.relname = c.chunk_name
 WHERE c.hypertable_schema = current_schema() AND c.hypertable_name = 'context_call_archive'`

func chunkStats(ctx context.Context, pool *pgxpool.Pool) ([]chunkInfo, error) {
	rows, err := pool.Query(ctx, chunkStatsSQL)
	if err != nil {
		return nil, fmt.Errorf("call archive: janitor: chunks: %w", err)
	}
	defer rows.Close()
	var out []chunkInfo
	for rows.Next() {
		var c chunkInfo
		if err := rows.Scan(&c.schema, &c.table, &c.end, &c.version[0], &c.version[1], &c.version[2]); err != nil {
			return nil, err
		}
		c.name = c.schema + "." + c.table
		out = append(out, c)
	}
	return out, rows.Err()
}

// chunkSizes reads one chunk's stored bytes per pipeline.
func chunkSizes(ctx context.Context, pool *pgxpool.Pool, schema, table string) (map[string]int64, error) {
	q := `SELECT pipeline, coalesce(sum(stored_bytes), 0)::bigint FROM ` +
		pgx.Identifier{schema, table}.Sanitize() + ` GROUP BY pipeline`
	rows, err := pool.Query(ctx, q)
	if err != nil {
		return nil, fmt.Errorf("call archive: janitor: sizes of %s: %w", table, err)
	}
	defer rows.Close()
	out := map[string]int64{}
	for rows.Next() {
		var p string
		var n int64
		if err := rows.Scan(&p, &n); err != nil {
			return nil, err
		}
		out[p] = n
	}
	return out, rows.Err()
}

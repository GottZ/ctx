package record

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/pgxdb"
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

// presentSQL: the table exists (a schema before migration 204 has none), and
// the catalog of its files (before 216 there is none); and the database's
// clock, which the rows' times and the retention are on.
const presentSQL = `SELECT to_regclass('context_call_archive') IS NOT NULL, to_regclass('context_call_archive_cold') IS NOT NULL, now()`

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

// droppedDaysSQL enters in the catalog of the archive's files (migration 216)
// that the days before $1 have left the table: a packed file is what is left of
// its day, and the rows that came after it was read, which the catalog has as
// the day's next part without an attempt (internal/callarchive/cold), went with
// the chunk.
const droppedDaysSQL = `WITH late AS (
   DELETE FROM context_call_archive_cold WHERE state = 'packing' AND attempt IS NULL AND range_end <= $1)
 UPDATE context_call_archive_cold SET state = 'cold', cold_at = statement_timestamp() WHERE state = 'packed' AND range_end <= $1`

// Janitor is one run: drop the chunks past archive.retention_days, on the
// database's clock (#698 point L), measure the stored bytes per pipeline for
// the writer's running sum, then — as a fallback, since the writer keeps the
// budget at the admission — drop the oldest chunk while the archive holds
// more than archive.max_bytes (never the newest chunk); count the strata
// whose last row went with a dropped chunk.
//
// A chunk is a day of every tenant's rows, so an eviction is decided on what
// the table holds and on nothing else: the running sum counts a row twice
// that was written while a measurement ran, and the measurement keeps the
// old sum of a chunk whose counters have not reached the statistics yet (a
// clear a moment ago; track_counts off: always). Above the limit by that sum,
// the run reads every chunk once more and drops one only when the stored
// bytes themselves are above it (#698 points 1 and 3).
func (r *Recorder) Janitor(ctx context.Context) error {
	r.janitorRun.Lock()
	defer r.janitorRun.Unlock()
	pool := r.opts.Pool
	if pool == nil {
		return nil
	}
	var present, catalog bool
	var now time.Time
	if err := pool.QueryRow(ctx, presentSQL).Scan(&present, &catalog, &now); err != nil {
		return fmt.Errorf("call archive: janitor: %w", err)
	}
	if !present {
		return nil
	}
	if days := r.policy().RetentionDays; days > 0 {
		if _, err := r.dropBefore(ctx, pool, catalog, retentionCutoff(now, days)); err != nil {
			return err
		}
	}
	if _, err := r.measure(ctx, pool, false); err != nil {
		return err
	}
	over := func(bytes int64) bool {
		limit := r.policy().MaxBytes // as it is now: raised meanwhile, it saves the chunk
		return limit > 0 && bytes > limit
	}
	for over(r.budget.total()) {
		stored, err := r.measure(ctx, pool, true)
		if err != nil {
			return err
		}
		if !over(stored) {
			break
		}
		ends, err := chunkEnds(ctx, pool)
		if err != nil {
			return err
		}
		if len(ends) < 2 {
			break // the newest chunk stays
		}
		dropped, err := r.dropBefore(ctx, pool, catalog, ends[0])
		if err != nil {
			return err
		}
		if dropped == 0 {
			break // nothing more this run can drop: no loop on a chunk that stays
		}
		if _, err := r.measure(ctx, pool, false); err != nil {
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
//
// With a catalog of files it takes the erase lock first, exclusively, as
// everything does that moves a day (internal/store/call_archive_erasure.go):
// no deletion or report runs beside it, and what they see of the catalog is what
// they see of the table. If it does not get its locks within LockWait it drops
// nothing, and the next run tries again.
func (r *Recorder) dropBefore(ctx context.Context, pool *pgxpool.Pool, catalog bool, cutoff time.Time) (int64, error) {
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
	err = pgxdb.Write(ctx, pool, pgxdb.At("call archive: janitor: drop"), func(tx pgx.Tx) error {
		if !catalog {
			return tx.QueryRow(ctx, dropSQL, edge).Scan(&dropped)
		}
		if _, err := tx.Exec(ctx, fmt.Sprintf(`SET LOCAL lock_timeout = %d`, LockWait.Milliseconds())); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('ctx:archive-erase'), 0)`); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, dropSQL, edge).Scan(&dropped); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, droppedDaysSQL, edge)
		return err
	})
	var pg *pgconn.PgError
	if errors.As(err, &pg) && pg.Code == lockNotAvailable {
		slog.Warn("call archive: days are due to be dropped and something holds the archive, the next run tries again", "before", edge, "error", err)
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("call archive: janitor: drop chunks: %w", err)
	}
	r.cnt.chunksDropped.Add(dropped)
	r.cnt.strataLost.Add(lost)
	if dropped > 0 {
		slog.Info("call archive: chunks dropped", "chunks", dropped, "before", edge, "strata_lost", lost)
	}
	return dropped, nil
}

// ensureMeasured makes sure that one measurement of the table succeeded
// before a row is decided against the budget (#698 point 2): after a start
// the running sum is empty, and rows admitted against it could take an
// archive at its limit over it, for which a later run of the janitor would
// drop the oldest day. The writer waits for a measurement that is running
// (the janitor's first) or makes it itself, and the rows behind it wait in
// the queue. It waits once and no longer than an insert may take: a table
// that cannot be measured in that time, or at all right now, costs no row.
// The writer then goes on with the sum it has, as before, until the janitor's
// next measurement. Without a byte limit nothing is measured here.
func (r *Recorder) ensureMeasured(pol Policy) {
	if pol.MaxBytes <= 0 || r.measured.Load() || r.unmeasured.Load() || r.opts.Pool == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), r.opts.InsertTimeout)
	defer cancel()
	if _, err := r.measureUnless(ctx, r.opts.Pool, false, &r.measured); err != nil {
		r.unmeasured.Store(true)
		slog.Warn("call archive: no measurement of the stored bytes before the first row; rows are admitted without it until the janitor measures", "error", err)
	}
}

// measure is measureLocked while no other measurement runs.
func (r *Recorder) measure(ctx context.Context, pool *pgxpool.Pool, fresh bool) (int64, error) {
	return r.measureUnless(ctx, pool, fresh, new(atomic.Bool))
}

// measureUnless is measure, but for nothing once done is set.
func (r *Recorder) measureUnless(ctx context.Context, pool *pgxpool.Pool, fresh bool, done *atomic.Bool) (int64, error) {
	select {
	case r.measureRun <- struct{}{}:
	case <-ctx.Done():
		return 0, ctx.Err()
	}
	defer func() { <-r.measureRun }()
	if done.Load() {
		return 0, nil
	}
	return r.measureLocked(ctx, pool, fresh)
}

// measureLocked replaces the budget's base with the stored bytes per
// pipeline and returns their sum. What the writer counted before the
// measurement began is in it; what it writes meanwhile stays counted on top
// (at worst a row twice until the next run — on the safe side of the
// admission, and never of an eviction: Janitor).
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
// of the admission. fresh reads every chunk and keeps no sum of an earlier
// run.
func (r *Recorder) measureLocked(ctx context.Context, pool *pgxpool.Pool, fresh bool) (int64, error) {
	r.budget.mu.Lock()
	snap := make(map[string]int64, len(r.budget.since))
	for k, v := range r.budget.since {
		snap[k] = v
	}
	r.budget.mu.Unlock()

	chunks, err := chunkStats(ctx, pool)
	if err != nil {
		return 0, err
	}
	base := map[string]int64{}
	var stored int64
	keep := make(map[string]chunkSums, len(chunks))
	read := 0
	for _, c := range chunks {
		sums, ok := r.chunkCache[c.name]
		if fresh || !ok || c.young || sums.version != c.version {
			if sums.bytes, err = chunkSizes(ctx, pool, c.schema, c.table); err != nil {
				return 0, err
			}
			sums.version = c.version
			read++
		}
		keep[c.name] = sums
		for p, n := range sums.bytes {
			base[p] += n
			stored += n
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
	r.measured.Store(true)
	return stored, nil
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

// chunkInfo is one chunk of the archive: its name, whether it may still take
// rows (hotChunkAge) and its counters.
type chunkInfo struct {
	name, schema, table string
	young               bool
	version             [3]int64
}

// chunkStatsSQL lists the archive's chunks with the insert, update and
// delete counters of each, and whether it ended after now() − $1.
const chunkStatsSQL = `SELECT c.chunk_schema, c.chunk_name, c.range_end > now() - $1::interval,
       coalesce(s.n_tup_ins, 0), coalesce(s.n_tup_upd, 0), coalesce(s.n_tup_del, 0)
  FROM timescaledb_information.chunks c
  LEFT JOIN pg_stat_all_tables s ON s.schemaname = c.chunk_schema AND s.relname = c.chunk_name
 WHERE c.hypertable_schema = current_schema() AND c.hypertable_name = 'context_call_archive'`

func chunkStats(ctx context.Context, pool *pgxpool.Pool) ([]chunkInfo, error) {
	rows, err := pool.Query(ctx, chunkStatsSQL, hotChunkAge)
	if err != nil {
		return nil, fmt.Errorf("call archive: janitor: chunks: %w", err)
	}
	defer rows.Close()
	var out []chunkInfo
	for rows.Next() {
		var c chunkInfo
		if err := rows.Scan(&c.schema, &c.table, &c.young, &c.version[0], &c.version[1], &c.version[2]); err != nil {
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

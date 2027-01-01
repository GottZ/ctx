package record

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math"
	"slices"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/callarchive"
	"github.com/GottZ/ctx/internal/store"
)

// janitorStats is the janitor's last run.
type janitorStats struct {
	at     time.Time
	oldest time.Time
	err    string
	// chunks and chunksRead: the archive's chunks at the last measurement,
	// and how many of them it read (the young and the changed ones).
	chunks, chunksRead int
	skipped            time.Time // the last drop that gave up behind a lock
	keptDays           []KeptDay // never changed in place, as the next two
	owedDays           []store.OwedArchiveDay
	keptFiles          map[string]callarchive.KeptFile
	fileCheck          callarchive.FileCheck
	unfitFiles         []callarchive.UnfitFile  // never changed in place
	orderCopies        *callarchive.OrderCopies // as well
}

// Run is the janitor loop: once at the start, then every JanitorEvery until
// ctx ends. Between two of them it copies the erasure orders that this instance gave.
func (r *Recorder) Run(ctx context.Context) {
	t := time.NewTicker(r.opts.JanitorEvery)
	defer t.Stop()
	for {
		r.janitorOnce(ctx)
		r.copyOrders(ctx)
		r.checkFiles(ctx)
		for due := false; !due; {
			select {
			case <-ctx.Done():
				return
			case <-r.ordersGiven:
				r.copyOrders(ctx)
			case <-t.C:
				due = true
			}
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
		if r.opts.Tidy != nil {
			kept, err := r.opts.Tidy(ctx)
			if kept != nil {
				r.jmu.Lock()
				r.jstats.keptFiles = kept
				r.jmu.Unlock()
			}
			if err != nil && !errors.Is(err, ErrSilent) { // that has been said when it fell silent
				slog.Warn("call archive: its directory could not be looked after, so what a stopped packing run left, if anything, is still there; the next run tries again", "error", err)
			}
		}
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

// checkFiles has one of the archive's files checked again, behind the janitor's own work:
// nothing of that waits for it. What does not pass is named in the log when this instance
// sees it for the first time, and in the status for as long as it is so.
func (r *Recorder) checkFiles(ctx context.Context) {
	if r.opts.Check == nil {
		return
	}
	defer func() {
		if p := recover(); p != nil {
			slog.Error("call archive: the check of a file panicked", "panic", p)
		}
	}()
	last, unfit, err := r.opts.Check(ctx)
	r.jmu.Lock()
	before := r.jstats.fileCheck
	switch {
	case err == nil:
		r.jstats.fileCheck = last
	case !errors.Is(err, ErrBusy) && !errors.Is(err, ErrSilent): // the next run comes to it
		r.jstats.fileCheck.Error = err.Error()
	}
	now := r.jstats.fileCheck
	if unfit != nil {
		r.jstats.unfitFiles = unfit
	}
	r.jmu.Unlock()
	if now.Error != before.Error && now.Error != "" && ctx.Err() == nil {
		slog.Warn("call archive: no file of the archive can be checked", "error", err)
	}
	if unfit == nil {
		return
	}
	named := map[string]callarchive.UnfitFile{}
	for _, f := range unfit {
		if was, known := r.unfitNamed[f.File]; !known || was.State != f.State {
			slog.Warn("call archive: a file does not pass its check, and nothing is removed or replaced for it", "file", f.File, "day", f.Day, "state", f.State, "since", f.Since, "only_copy", f.OnlyCopy, "reason", f.Reason)
		}
		named[f.File] = f
	}
	for file, f := range r.unfitNamed {
		if _, still := named[file]; !still {
			slog.Info("call archive: a file that did not pass its check is in order again, or not one of the archive any more", "file", file, "day", f.Day, "was", f.State)
		}
	}
	r.unfitNamed = named
}

// presentSQL: the table exists (a schema before migration 204 has none), and
// the catalog of its files (before 216 there is none); and the database's
// clock, which the rows' times and the retention are on.
const presentSQL = `SELECT to_regclass('context_call_archive') IS NOT NULL, to_regclass('context_call_archive_cold') IS NOT NULL, now()`

// Janitor is one run: drop the chunks past archive.retention_days, on the
// database's clock (#698 point L), measure the stored bytes per pipeline for
// the writer's running sum, then — as a fallback, since the writer keeps the
// budget at the admission — drop the oldest chunk while the archive holds
// more than archive.max_bytes (never the newest chunk); count the strata
// whose last row went with a dropped chunk. How a day is dropped follows from
// what the archive has of it in a file, and from whether it has a directory for
// files at all (dropDay).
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
	if err := r.lookAround(ctx, pool, catalog); err != nil {
		return err
	}
	held := false                  // something holds the archive: no more drops in this run
	kept := map[time.Time]string{} // why
	defer func() {
		var days []KeptDay
		for _, day := range slices.SortedFunc(maps.Keys(kept), time.Time.Compare) {
			days = append(days, KeptDay{Day: day.UTC(), Reason: kept[day]})
		}
		r.jmu.Lock()
		r.jstats.keptDays, r.jstats.owedDays = days, r.owed
		r.jmu.Unlock()
	}()
	if days := r.policy().RetentionDays; days > 0 {
		var err error
		if held, err = r.dropAged(ctx, pool, catalog, retentionCutoff(now, days), kept); err != nil {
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
	for !held && over(r.budget.total()) {
		stored, err := r.measure(ctx, pool, true)
		if err != nil {
			return err
		}
		if !over(stored) {
			break
		}
		days, err := r.archiveDays(ctx, pool, catalog)
		if err != nil {
			return err
		}
		// The oldest day but the newest, and none whose rows came after its file:
		// they are few, in no file, and nothing packs them yet. A packed day that
		// has to stay ends the run, and so does one that is owed a file, or that no file
		// has where there is a directory: the next one in turn may be in no file.
		i := slices.IndexFunc(days, func(d archiveDay) bool { return d.file != fileLate })
		if i < 0 || i >= len(days)-1 {
			i = len(days) - 1
		}
		for _, d := range days[:max(i, 0)] {
			kept[d.start] = lateRows
		}
		if i == len(days)-1 {
			break
		}
		lost, err := strataOf(ctx, pool, days[i:i+1])
		if err != nil {
			return err
		}
		if dropped, _, err := r.dropDay(ctx, pool, catalog, days[i], lost, kept); err != nil {
			return err
		} else if !dropped {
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

// lookAround reads what the days of a run are held against: whether the archive has a
// directory for its files (r.dir), and the days that are owed one.
func (r *Recorder) lookAround(ctx context.Context, pool *pgxpool.Pool, catalog bool) (err error) {
	if r.dir, err = r.directory(ctx, pool, catalog); err != nil {
		return fmt.Errorf("call archive: janitor: %w", err)
	}
	return r.findOwed(ctx, pool, catalog)
}

// findOwed reads the days that were to be packed and have no file (r.owed). Each is
// named in the log when this instance sees it for the first time, long before it is
// due: until it is packed it takes the room of new rows. Not one with an attempt while a
// run is at work, which can be its packing, unless that run is silent.
func (r *Recorder) findOwed(ctx context.Context, pool *pgxpool.Pool, catalog bool) error {
	if !catalog {
		return nil
	}
	days, err := store.OwedArchiveDays(ctx, pool, nil, nil)
	if err != nil {
		return fmt.Errorf("call archive: janitor: %w", err)
	}
	r.jmu.Lock()
	files := r.jstats.keptFiles
	r.jmu.Unlock()
	named, silent := map[time.Time]bool{}, r.silent()
	for i := range days {
		d := &days[i]
		d.Explain(r.opts.DropPacked != nil, files)
		if silent != nil {
			d.Reason = fmt.Sprintf("the run at work has been %s, so nothing packs the day or clears what a stopped run left of it until that one moves again or has ended. Of the day itself: %s", silent, d.Reason)
		}
		if named[d.Day] = r.owedNamed[d.Day] || !d.Working || silent != nil; named[d.Day] && !r.owedNamed[d.Day] {
			slog.Warn("call archive: a day waits to be packed, and stays in the table until it is", "day", d.Day, "since", d.Since, "reason", d.Reason)
		}
	}
	r.owed, r.owedNamed = days, named
	return nil
}

// silent is the run over the archive's files that is silent now; nil: none is.
func (r *Recorder) silent() *callarchive.SilentRun {
	if r.opts.Silent == nil {
		return nil
	}
	return r.opts.Silent()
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
			sums.bytes, err = chunkSizes(ctx, pool, c.schema, c.table)
			var pg *pgconn.PgError
			if errors.As(err, &pg) && pg.Code == undefinedTable {
				continue // dropped since the chunks were listed
			}
			if err != nil {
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

// undefinedTable is the SQLSTATE of a table that is not there.
const undefinedTable = "42P01"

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

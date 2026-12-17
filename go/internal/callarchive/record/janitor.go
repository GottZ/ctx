package record

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// janitorStats is the janitor's last run.
type janitorStats struct {
	at     time.Time
	oldest time.Time
	err    string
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

// sizesSQL measures the stored bytes per pipeline.
const sizesSQL = `SELECT pipeline, coalesce(sum(stored_bytes), 0)::bigint FROM context_call_archive GROUP BY pipeline`

// Janitor is one run: drop the chunks past archive.retention_days, then —
// as a fallback, since the writer keeps the budget at the admission — the
// oldest chunks while the archive holds more than archive.max_bytes (never
// the newest chunk); count the strata whose last row went with a dropped
// chunk; measure the stored bytes per pipeline for the writer's running sum.
func (r *Recorder) Janitor(ctx context.Context) error {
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
		cutoff := time.Now().Add(-time.Duration(pol.RetentionDays) * 24 * time.Hour)
		if _, err := r.dropBefore(ctx, pool, cutoff); err != nil {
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
func (r *Recorder) measure(ctx context.Context, pool *pgxpool.Pool) error {
	r.budget.mu.Lock()
	snap := make(map[string]int64, len(r.budget.since))
	for k, v := range r.budget.since {
		snap[k] = v
	}
	r.budget.mu.Unlock()
	rows, err := pool.Query(ctx, sizesSQL)
	if err != nil {
		return fmt.Errorf("call archive: janitor: sizes: %w", err)
	}
	defer rows.Close()
	base := map[string]int64{}
	for rows.Next() {
		var p string
		var n int64
		if err := rows.Scan(&p, &n); err != nil {
			return err
		}
		base[p] = n
	}
	if err := rows.Err(); err != nil {
		return err
	}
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

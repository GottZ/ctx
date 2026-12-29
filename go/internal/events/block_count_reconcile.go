package events

import (
	"context"
	"log/slog"
	"time"

	"github.com/GottZ/ctx/internal/store"
)

// blockCountReconcileFirstDelay is how long after a boot the first pass of a
// store comes that never had one: a boot is no reason to recount at once. A
// later pass counts from the last one, whichever process ran it (armTurns).
const blockCountReconcileFirstDelay = time.Hour

// blockCountFoldInterval is the cadence of the delta fold (migration 170): the
// block-count delta rows written since the last fold are what every stats read
// sums on top of the counter rows, so the fold bounds that tail to the writes
// of a few seconds. A constant (pendingWriteEvictInterval precedent): one fold
// is a single statement over a table that holds only those few seconds of
// writes, and no operator decision depends on its cadence.
const blockCountFoldInterval = 5 * time.Second

// blockCountReconcileInterval reads the hot cadence of the reconcile pass.
func (s *Scheduler) blockCountReconcileInterval() time.Duration {
	return s.cfg.Snapshot().Scheduler.BlockCountReconcileInterval //nolint:forbidigo // issue #266 background: the block-counter reconcile is one process-wide pass over every tenant's scopes; its cadence is a server-global policy knob (global-only), like the overview-rebuild cadence.
}

// runBlockCountReconcile is the slow repair arm of the block counters (issue
// #266): every scheduler.block_count_reconcile_interval it runs
// store.ReconcileBlockCounts over every scope — the same pass as the manage
// action stats-reconcile. The interval counts from the last pass, not from the
// boot (armTurns, issue #838); a store that never had one gets it
// blockCountReconcileFirstDelay (or one interval, if shorter) after the boot. A scope
// without drift is one read; a scope with drift is corrected under its
// advisory lock, which also serializes the passes of several ctx processes on
// one database. A failing scope is logged and the pass goes on.
func (s *Scheduler) runBlockCountReconcile(ctx context.Context) {
	defer guardPanic("block count reconcile")
	turns := armTurns{
		s: s, arm: "block count reconcile", began: time.Now(),
		interval:   s.blockCountReconcileInterval,
		firstDelay: blockCountReconcileFirstDelay,
	}
	for turns.next(ctx) {
		start := time.Now()
		res, err := store.ReconcileBlockCounts(ctx, s.pool, "")
		turns.done(ctx)
		if ctx.Err() != nil {
			return
		}
		if res == nil {
			slog.Warn("scheduler: block count reconcile failed", "error", err)
			continue
		}
		slog.Info("scheduler: block count reconcile",
			"scopes", res.Scopes, "corrections", len(res.Corrections), "pruned", res.Pruned,
			"failed", len(res.Failed), "duration", time.Since(start))
	}
}

// runBlockCountFold folds the block-count delta rows into the counter rows
// every blockCountFoldInterval. Several ctx processes on one database each run
// it; a fold that finds another fold at work skips its turn.
func (s *Scheduler) runBlockCountFold(ctx context.Context) {
	defer guardPanic("block count fold")
	t := time.NewTicker(blockCountFoldInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		if _, err := store.FoldBlockCountDeltas(ctx, s.pool); err != nil && ctx.Err() == nil {
			slog.Warn("scheduler: block count fold failed", "error", err)
		}
	}
}

//go:build integration

package events

import (
	"context"
	"time"

	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/dream"
	"github.com/GottZ/ctx/internal/embedmigration"
)

// The test doors of the migration arm: one cycle with an injected router and
// config (backfillOneEmbedding test convention), and one round of one block.

// runEmbedMigrationCycle is embedMigrationCycle without the full flag, on
// the injected router's floor as it is (keepRouterFloor).
func (s *Scheduler) runEmbedMigrationCycle(ctx context.Context, router *dream.Router, cfg *config.Config) error {
	_, err := s.embedMigrationCycle(ctx, router, cfg, keepRouterFloor)
	return err
}

// keepRouterFloor is the floor step of a test cycle with an injected router:
// the router keeps the floor the test gave it (the production step,
// migrationFloor, folds every tenant's rows; issue #750).
func keepRouterFloor(context.Context, *dream.Router, *config.Config) error { return nil }

// migrateOneEmbedding is one round of one block outside a cycle (the tests'
// door to the single path): the round of a run with one unit and a quota of
// one, from cursor. Its outcome is the block's fate; an empty peek is the
// queue end, a pick that found nothing or a deferred block is deferred.
func (s *Scheduler) migrateOneEmbedding(ctx context.Context, router *dream.Router, cfg *config.Config, mig *embedmigration.Migration, cursor *time.Time) (migrateResult, error) {
	wire, cancel := context.WithCancel(ctx)
	defer cancel()
	m := *mig
	m.CursorCreatedAt = cursor
	run := &migrateRun{
		s: s, router: router, cfg: cfg, mig: &m, wire: wire, cancelWire: cancel,
		maxItems: 1, deadline: time.Now().Add(embedMigrateInterval),
		ledger: newPickLedger(cursor), quota: 1,
	}
	s.migrateRound(ctx, run)
	switch {
	case run.err != nil:
		return migrateResult{kind: migrateOutcomeDeferred}, run.err
	case run.stop == stopHalted:
		return migrateResult{kind: migrateOutcomeDeferred}, errMigrationServedModelMismatch
	case run.sawEmpty:
		return migrateResult{kind: migrateOutcomeQueueEnd}, nil
	}
	at := run.ledger.cursor()
	switch {
	case run.migrated == 1 && at != nil:
		return migrateResult{kind: migrateOutcomeMigrated, pickedAt: *at}, nil
	case run.skipped == 1 && at != nil:
		return migrateResult{kind: migrateOutcomeSkipped, pickedAt: *at}, nil
	case run.failed == 1 && at != nil:
		return migrateResult{kind: migrateOutcomeFailed, pickedAt: *at}, nil
	}
	return migrateResult{kind: migrateOutcomeDeferred}, nil
}

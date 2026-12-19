package events

import (
	"context"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/llm"
)

// Hooks for the external tests of this package (package events_test). The
// background tests of issue #750 write their settings through the settings
// API of package handler, which imports this package: only an external test
// can import both. Each hook runs a background place as Run starts it.

// RunEmbedBackfillArmForTest runs the embed-backfill arm
// (runEmbedBackfillLoop) until ctx ends.
func (s *Scheduler) RunEmbedBackfillArmForTest(ctx context.Context) { s.runEmbedBackfillLoop(ctx) }

// RunDreamLoopForTest runs the dream loop (runDreamLoop: its inline backfill
// and its cycles) until ctx ends.
func (s *Scheduler) RunDreamLoopForTest(ctx context.Context) { s.runDreamLoop(ctx) }

// RunGuardVerdictsForTest runs one guard verdict pass (runGuardVerdicts).
func (s *Scheduler) RunGuardVerdictsForTest(ctx context.Context) { s.runGuardVerdicts(ctx) }

// SetClassifyForTest answers the sensitivity audit's two questions with
// answer instead of the classify chain.
func (s *Scheduler) SetClassifyForTest(answer func(question, title string) (bool, error)) {
	s.classify = func(_ context.Context, _ *pgxpool.Pool, _ *backends.Pool, question, title, _, _, _ string, _ llm.Admission) (bool, error) {
		return answer(question, title)
	}
}

package events

import (
	"context"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/llm"
	"github.com/GottZ/ctx/internal/store"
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

// LabelTopicsForTest runs one tick of the topic-label arm (labelTopicsOnce)
// for every tenant of the overview loop's list, and returns each tick's
// labelling state.
func (s *Scheduler) LabelTopicsForTest(ctx context.Context) []string {
	var states []string
	for _, bt := range s.overviewTenants(ctx) {
		s.labelTopicsOnce(ctx, bt)
		st, _, _ := s.LabelingState()
		states = append(states, st.State)
	}
	return states
}

// DailyReportsForTest writes the day's report of every tenant, as the 03:00
// tick of runDailySynthesis does.
func (s *Scheduler) DailyReportsForTest(ctx context.Context) { s.dailyReports(ctx) }

// RunEmbedMigrationForTest runs one cycle of the re-embed migration arm as its
// loop does (runEmbedMigration), the verify gate synchronous.
func (s *Scheduler) RunEmbedMigrationForTest(ctx context.Context) bool {
	s.embedVerifySync = true
	return s.runEmbedMigration(ctx)
}

// SetTenantlessForTest makes the background take its tenant-less pass: one
// pass over every scope under the base generation, as when the tenant
// register cannot be read (backgroundTenants' fallback).
func (s *Scheduler) SetTenantlessForTest() {
	s.backgroundTenantsFn = func(context.Context) []backgroundTenant {
		return []backgroundTenant{{scope: store.GlobalScope}}
	}
}

// SetClassifyForTest answers the sensitivity audit's two questions with
// answer instead of the classify chain.
func (s *Scheduler) SetClassifyForTest(answer func(question, title string) (bool, error)) {
	s.classify = func(_ context.Context, _ *pgxpool.Pool, _ *backends.Pool, question, title, _, _, _ string, _ int, _ llm.Admission) (bool, error) {
		return answer(question, title)
	}
}

//go:build integration

package dream

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/llmlog"
	"github.com/GottZ/ctx/internal/promptguard"
	"github.com/GottZ/ctx/internal/store"
)

// Issue #745, the two dream calls that read the database themselves: their
// prompts are held to the window of the rows that serve them.
//
//	go test -tags=integration -p 1 ./internal/dream/ -run 'TestTemporalReviewAsksOnly|TestDailyReportIsHeld' -count=1 -v

// windowOf sets the window of every row of r's pool.
func windowOf(r *Router, window int) {
	rows := r.Pool.Snapshot()
	for i := range rows {
		rows[i].NumCtx = window
	}
	r.Pool.SeedSnapshotForTest(rows)
}

// TestTemporalReviewAsksOnlyOnAWindowThatHoldsTheBlock: a review records the
// version it read, so a block the smallest window cannot show whole is not
// asked about and stays due; a window that holds it gets the prompt. Base:
// the prompt went out over the window, and what an engine that truncates had
// read of it was recorded as the review of the block.
func TestTemporalReviewAsksOnlyOnAWindowThatHoldsTheBlock(t *testing.T) {
	ctx, pool, _, _ := aplSetup(t)
	w := aplBackend(t, aplCompletion(`{"dates":[],"directions":[],"false_positives":[]}`, "stop"))
	r := aplRouter(t, ctx, pool, w.srv.URL)
	block := aplBlock(t, ctx, pool, r, aplScopeA1, "Umstellung", strings.Repeat("Am 2026-12-01 wurde das Modell gewechselt. ", 90), backends.SensInternal)
	reviewed := func() bool {
		t.Helper()
		var n int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM context_temporal_reviews WHERE block_id = $1::uuid`, block.ID).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n == 1
	}
	for _, tc := range []struct {
		window, calls int
	}{{2048, 0}, {8192, 1}} {
		windowOf(r, tc.window)
		if dropped, err := ValidateTemporal(ctx, pool, r, DreamOptions(), &block); err != nil || dropped {
			t.Fatalf("window %d: dropped %v, err %v", tc.window, dropped, err)
		}
		sent, _ := w.calls()
		if len(sent) != tc.calls || reviewed() != (tc.calls > 0) {
			t.Errorf("window %d: %d calls, reviewed %v; want %d calls and the review recorded only with one", tc.window, len(sent), reviewed(), tc.calls)
		}
	}
}

// TestDailyReportIsHeldToItsBudget: a scope whose own link classes outgrow
// the report's prompt gets a report whose prompt stays within the ceiling,
// or within the window of a smaller row, with the llmlog row counting the
// lines left out, and the report links the new blocks its prompt showed.
// Base: 600 classes rendered over 17 000 runes, on every row.
func TestDailyReportIsHeldToItsBudget(t *testing.T) {
	for _, tc := range []struct{ window, budget int }{
		{0, promptguard.BudgetDailyReport},
		{1024, promptguard.RuneBudget(1024)},
	} {
		t.Run(fmt.Sprintf("window %d", tc.window), func(t *testing.T) {
			ctx, pool, _, _ := aplSetup(t)
			w := aplBackend(t, aplCompletion("Ein Tag mit vielen Verknüpfungen.", "stop"))
			r := aplRouter(t, ctx, pool, w.srv.URL)
			windowOf(r, tc.window)
			a := aplBlock(t, ctx, pool, r, aplScopeA1, "Router-Umbau", "eins", backends.SensInternal)
			b := aplBlock(t, ctx, pool, r, aplScopeA1, "Embedding-Wechsel", "zwei", backends.SensInternal)
			tx, err := pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
			for i := range 600 {
				if err := store.PutStructuralLink(ctx, tx, store.StructuralLink{SourceID: a.ID, TargetID: b.ID,
					LinkClass: fmt.Sprintf("acme-class-%04d", i), Origin: "sync"}, []string{aplScopeA1}); err != nil {
					t.Fatal(err)
				}
			}
			if err := tx.Commit(ctx); err != nil {
				t.Fatal(err)
			}

			report, err := GenerateDailyReport(ctx, pool, r, aplScopeA1)
			if err != nil {
				t.Fatal(err)
			}
			sent, _ := w.calls()
			if len(sent) != 1 {
				t.Fatalf("%d calls, want 1", len(sent))
			}
			sys, usr := aplMessages(t, sent[0])
			if n := budgetRunes(sys, usr); n > tc.budget {
				t.Errorf("%d runes on the wire, the budget is %d", n, tc.budget)
			}
			shown := strings.Count(usr, "acme-class-")
			if shown == 0 || shown == 600 || !strings.Contains(usr, a.Title) || !strings.Contains(usr, b.Title) {
				t.Errorf("%d classes shown of 600, titles shown %v/%v; want classes left out and both new blocks shown",
					shown, strings.Contains(usr, a.Title), strings.Contains(usr, b.Title))
			}
			sctx, cancel := context.WithTimeout(ctx, 10*time.Second)
			defer cancel()
			if err := llmlog.Settle(sctx, pool); err != nil {
				t.Fatal(err)
			}
			var dropped int
			if err := pool.QueryRow(ctx, `SELECT COALESCE((metadata->>'promptguard_dropped')::int, 0) FROM context_llm_log
			  WHERE pipeline = 'dream-daily-synthesis'`).Scan(&dropped); err != nil && !errors.Is(err, pgx.ErrNoRows) {
				t.Fatal(err)
			}
			if dropped != 600-shown {
				t.Errorf("the row counts %d lines left out, the prompt misses %d", dropped, 600-shown)
			}
			var links int
			if err := pool.QueryRow(ctx, `SELECT count(*) FROM context_structural_links WHERE source_block_id = $1::uuid AND link_class = 'references'`, report).Scan(&links); err != nil {
				t.Fatal(err)
			}
			if links != 2 {
				t.Errorf("the report references %d blocks, want the 2 its prompt showed", links)
			}
		})
	}
}

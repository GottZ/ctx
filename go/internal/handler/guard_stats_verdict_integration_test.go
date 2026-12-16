//go:build integration

package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/GottZ/ctx/internal/guard"
	"github.com/GottZ/ctx/internal/store"
)

// TestGuardStatsVerdictArchived (review A1 of #635, round 2): manage
// guard-stats answers verdict_archived, as docs/api.md says — the number of
// blocks the guard's LLM verdict archived in the caller's read scopes. The
// fixture is written through the production paths: two near blocks
// (store.UpsertBlock, store.StoreEmbedding), flagged by the guard batch under
// guard.verdict=llm, the newer archived by guard.ApplyVerdict.
func TestGuardStatsVerdictArchived(t *testing.T) {
	f := newGuardStatsFixture(t)
	set := f.reg.Snapshot()
	vec := guardStatsVec()
	write := func(title, content string) string {
		t.Helper()
		b, err := store.UpsertBlock(f.ctx, f.pool, "learnings", title, content, nil, nil, "private", true, store.SensitivityWrite{}, "")
		if err != nil {
			t.Fatal(err)
		}
		if err := store.StoreEmbedding(f.ctx, f.pool, b.ID, "a1", vec); err != nil {
			t.Fatal(err)
		}
		return b.ID
	}
	c := write("Schwelle", "Die Schwelle liegt bei 0,98.")
	n := write("Schwelle gemessen", "Gemessen: die Schwelle liegt bei 0,98.")
	if _, err := guard.RunGuardBatch(f.ctx, f.pool, set, 10, guard.Search{EfSearch: 800, ExactMaxCandidates: 400, LLMVerdict: true}); err != nil {
		t.Fatal(err)
	}
	bl, err := guard.LoadVerdictBlocks(f.ctx, f.pool, []string{n, c})
	if err != nil {
		t.Fatal(err)
	}
	var status string
	if err := f.pool.QueryRow(f.ctx, `SELECT guard_status FROM context_blocks WHERE id = $1::uuid`, n).Scan(&status); err != nil || status != "needs_review" {
		t.Fatalf("setup: N's status %q (%v), want needs_review", status, err)
	}
	if _, err := guard.ApplyVerdict(f.ctx, f.pool, set, guard.VerdictPlan{BlockID: n, Block: bl[n].State(), ContentHash: bl[n].ContentHash, Archive: 0,
		Pairs: []guard.PairVerdict{{CandidateID: c, Candidate: bl[c].State(), Similarity: 1, Verdict: guard.VerdictSame,
			Action: guard.VerdictActionArchive, Source: guard.VerdictSourceLLM, Detail: map[string]any{}}}}); err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodPost, "/api/manage", strings.NewReader(`{"action":"guard-stats"}`))
	req.Header.Set("Content-Type", "application/json")
	req = req.WithContext(context.WithValue(req.Context(), authResultKey, f.auth(f.adminKey())))
	rec := httptest.NewRecorder()
	f.h.HandleManage(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("guard-stats: %d %s", rec.Code, rec.Body.String())
	}
	var m map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
		t.Fatal(err)
	}
	if v, ok := m["verdict_archived"].(float64); !ok || v != 1 {
		t.Fatalf("guard-stats verdict_archived = %v (present %v), want 1: %s", m["verdict_archived"], ok, rec.Body.String())
	}
	if v, ok := m["archived_dups"].(float64); !ok || v != 1 {
		t.Errorf("guard-stats archived_dups = %v, want 1 (every block the guard archived as a duplicate)", m["archived_dups"])
	}
}

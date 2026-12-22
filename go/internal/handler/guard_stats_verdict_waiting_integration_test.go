//go:build integration

package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/guard"
	"github.com/GottZ/ctx/internal/store"
)

// guardStatsAnswer is manage guard-stats as the server-admin key gets it.
func (f *guardStatsFixture) guardStatsAnswer(t *testing.T) map[string]any {
	t.Helper()
	return f.guardStatsAnswerOf(t, f.adminKey())
}

// guardStatsAnswerOf is manage guard-stats as the key with the raw secret
// raw gets it.
func (f *guardStatsFixture) guardStatsAnswerOf(t *testing.T, raw string) map[string]any {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/api/manage", strings.NewReader(`{"action":"guard-stats"}`))
	req.Header.Set("Content-Type", "application/json")
	req = req.WithContext(context.WithValue(req.Context(), authResultKey, f.auth(raw)))
	rec := httptest.NewRecorder()
	f.h.HandleManage(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("guard-stats: %d %s", rec.Code, rec.Body.String())
	}
	var m map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
		t.Fatal(err)
	}
	return m
}

// TestGuardStatsVerdictWaiting (issue #673): guard-stats says how many blocks
// still wait for the guard's LLM verdict — flagged, not exhausted, not
// decided by a person — including a block inside a retry pause, which the
// pass takes again when the pause ends. Before, the number had to be read
// off needs_review minus verdict_exhausted, and a busy instance whose pass
// judged nothing showed no sign of it. Four near blocks are flagged by the
// guard batch under guard.verdict=llm; one has used up its attempts
// (sixteen counted deferrals), one waits out a pause after one, one a
// person keeps, one waits plainly.
func TestGuardStatsVerdictWaiting(t *testing.T) {
	f := newGuardStatsFixture(t)
	vec := guardStatsVec()
	var ids []string
	for _, title := range []string{"Schwelle a", "Schwelle b", "Schwelle c", "Schwelle d"} {
		b, err := store.UpsertBlock(f.ctx, f.pool, "learnings", title, "Die Schwelle liegt bei 0,98: "+title, nil, nil, "private", true, store.SensitivityWrite{}, "")
		if err != nil {
			t.Fatal(err)
		}
		if err := store.StoreEmbedding(f.ctx, f.pool, b.ID, "w673", vec); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, b.ID)
	}
	if _, err := guard.RunGuardBatch(f.ctx, f.pool, f.reg.Snapshot(), 10, guard.Search{EfSearch: 800, ExactMaxCandidates: 400, LLMVerdict: true}); err != nil {
		t.Fatal(err)
	}
	for range store.GuardVerdictAttemptsMax {
		if err := guard.DeferVerdict(f.ctx, f.pool, ids[0], time.Minute, guard.VerdictDeferBackend, true); err != nil {
			t.Fatal(err)
		}
	}
	if err := guard.DeferVerdict(f.ctx, f.pool, ids[1], time.Hour, guard.VerdictDeferBackend, true); err != nil {
		t.Fatal(err)
	}
	if _, err := store.GuardResolve(f.ctx, f.pool, ids[2], "keep", []string{"private"}); err != nil {
		t.Fatal(err)
	}
	m := f.guardStatsAnswer(t)
	if v, _ := m["needs_review"].(float64); v != 3 {
		t.Fatalf("setup: needs_review = %v, want 3: %v", m["needs_review"], m)
	}
	if v, _ := m["verdict_exhausted"].(float64); v != 1 {
		t.Fatalf("setup: verdict_exhausted = %v, want 1", m["verdict_exhausted"])
	}
	if v, ok := m["verdict_waiting"].(float64); !ok || v != 2 {
		t.Errorf("guard-stats verdict_waiting = %v (present %v), want 2 — the paused block and the plain one", m["verdict_waiting"], ok)
	}
}

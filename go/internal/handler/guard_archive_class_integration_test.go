//go:build integration

// A class of blocks the duplicate guard should not compare — chat archives of
// one source, which an embedding model can lay at cosines of near-duplicates
// although each differs (SCHWELLEN measurement, docs/operations.md migration
// 202) — needs no special case: a type of its own with guard.check=false and
// guard.candidate=false, created through manage type-create, and the blocks
// moved onto it through manage update. Its blocks are then neither checked
// nor a candidate of another block's check, and under guard.verdict=llm no
// block waits for a verdict against them. A control pair of the same cosines
// on type knowledge is caught.
//
//	go test -tags=integration ./internal/handler/ -run TestGuardArchiveClassLeavesTheGuard -count=1 -v
package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	pgvec "github.com/pgvector/pgvector-go"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/guard"
)

func TestGuardArchiveClassLeavesTheGuard(t *testing.T) {
	pool, reg, serverAdmin, _ := t565Fixture(t)
	ctx := context.Background()
	mh := NewManageHandler(pool, nil, nil, backends.NewPool(pool, nil), nil, nil, nil, reg)
	send := func(t *testing.T, body map[string]any) {
		t.Helper()
		raw, _ := json.Marshal(body)
		req := httptest.NewRequest(http.MethodPost, "/api/manage", bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		req = req.WithContext(context.WithValue(req.Context(), authResultKey, serverAdmin))
		rec := httptest.NewRecorder()
		mh.HandleManage(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("%v: %d %s", body["action"], rec.Code, rec.Body.String())
		}
	}
	vec := func(axis, other int, cos float64) []float32 {
		v := make([]float32, 1024)
		v[axis] = float32(cos)
		if other >= 0 {
			v[other] = float32(math.Sqrt(1 - cos*cos))
		}
		return v
	}
	n := 0
	insert := func(t *testing.T, v []float32) string {
		t.Helper()
		n++
		var id string
		if err := pool.QueryRow(ctx,
			`INSERT INTO context_blocks (category, title, content, scope, sensitivity, embedding, lifecycle_state, type_name, created_at, updated_at)
			 VALUES ('learnings', $1, 'body', 'private', 'internal', $2, 'knowledge', 'knowledge', $3, $3) RETURNING id::text`,
			fmt.Sprintf("archive-class-%d", n), pgvec.NewVector(v), time.Date(2026, 12, 17, 6, 0, 0, 0, time.UTC).Add(time.Duration(n)*time.Minute)).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	type state struct {
		checked  bool
		archived bool
		status   string
	}
	read := func(t *testing.T, id string) state {
		t.Helper()
		var s state
		if err := pool.QueryRow(ctx, `SELECT metadata ? 'guard_checked_at', is_archived, COALESCE(metadata->>'guard_status', '')
			FROM context_blocks WHERE id = $1::uuid`, id).Scan(&s.checked, &s.archived, &s.status); err != nil {
			t.Fatal(err)
		}
		return s
	}

	send(t, map[string]any{"action": "type-create", "data": map[string]any{"name": "chat-archive",
		"config": map[string]any{"v": 1, "guard": map[string]any{"check": false, "candidate": false}}}})

	for _, c := range []struct {
		name      string
		search    guard.Search
		axis      int
		newStatus string // the control's newer block
		archived  bool
	}{
		{"threshold verdicts", guard.Search{EfSearch: 800, ExactMaxCandidates: 400}, 0, "near_duplicate", true},
		{"guard.verdict=llm", guard.Search{EfSearch: 800, ExactMaxCandidates: 400, LLMVerdict: true}, 20, "needs_review", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			// Two archive blocks at 0.975 to each other, moved onto the type.
			a := insert(t, vec(c.axis, -1, 1))
			b := insert(t, vec(c.axis, c.axis+1, 0.975))
			for _, id := range []string{a, b} {
				send(t, map[string]any{"action": "update", "id": id, "data": map[string]any{"type": "chat-archive"}})
			}
			// A new knowledge block at 0.99 to one of them, and a control
			// pair of the same cosines on type knowledge.
			k := insert(t, vec(c.axis, c.axis+2, 0.99))
			ctrlOld := insert(t, vec(c.axis+10, -1, 1))
			ctrlNew := insert(t, vec(c.axis+10, c.axis+11, 0.99))
			if _, err := guard.RunGuardBatch(ctx, pool, reg.Snapshot(), 50, c.search); err != nil {
				t.Fatal(err)
			}
			for _, id := range []string{a, b} {
				if s := read(t, id); s.checked || s.archived {
					t.Errorf("archive block %s: %+v, want unchecked (guard.check=false)", id, s)
				}
			}
			if s := read(t, k); !s.checked || s.archived || s.status != "clean" {
				t.Errorf("knowledge block at 0.99 to an archive block: %+v, want checked clean (no candidate)", s)
			}
			// One of the control pair carries the verdict (the batch checks the
			// older first): that one in the verdict's status and archive state,
			// the other checked and left standing (issue #651, point 17: the
			// fallback did not read the archive state of either).
			s, s2 := read(t, ctrlNew), read(t, ctrlOld)
			newer := s.checked && s.archived == c.archived && s.status == c.newStatus && s2.checked && !s2.archived
			older := s2.checked && s2.archived == c.archived && s2.status == c.newStatus && s.checked && !s.archived
			if !newer && !older {
				t.Errorf("control pair on knowledge: newer %+v, older %+v; want one of them %q, archived %v, the other checked and standing",
					s, s2, c.newStatus, c.archived)
			}
		})
	}
}

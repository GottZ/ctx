//go:build integration

package dream

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/llm"
	"github.com/GottZ/ctx/internal/testdb"
)

// TestDecideSeriesReadsNoBlockTextAfterItsFirstCall pins the premise the
// shared nonce of a decide series rests on (evaluateRelationshipsDecide): every
// text of the series is fixed before its first call — decideOnePair and
// confirmRecurrenceDecide build each pair's prompt from the BlockInfo and the
// recurrenceCandidate they are handed and read no block text after the series
// began. The stored blocks are rewritten during the first call; a pair that
// reloads a source or candidate block from the store (by any query, before or
// after its wire call) carries the rewritten text into a later prompt of the
// same series, under the nonce the earlier prompts already showed.
//
//	go test -tags=integration ./internal/dream/ -run TestDecideSeriesReadsNoBlockTextAfterItsFirstCall -count=1 -v
func TestDecideSeriesReadsNoBlockTextAfterItsFirstCall(t *testing.T) {
	resetDecideIncapable()
	t.Cleanup(resetDecideIncapable)
	pool := testdb.SetupTestDB(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	src, cands := srcBlock(uuidA), []BlockInfo{candBlock(uuidB), candBlock(uuidC), candBlock(uuidD)}
	recs := []recurrenceCandidate{recCand(uuidB), recCand(uuidC), recCand(uuidD)}
	for _, b := range append([]BlockInfo{src}, cands...) {
		if _, err := pool.Exec(ctx,
			`INSERT INTO context_blocks (id, category, title, content, scope, created_at, updated_at)
			 VALUES ($1::uuid, $2, $3 || ' ' || $1, $4, $5, $6, $7)`,
			b.ID, b.Category, b.Title, b.Content, b.Scope, b.CreatedAt, b.UpdatedAt); err != nil {
			t.Fatalf("insert %s: %v", b.ID, err)
		}
	}
	const rewritten = "REWRITTEN AFTER THE SERIES BEGAN"
	ids := []string{uuidA, uuidB, uuidC, uuidD}

	run := func(series func(), answer *llm.ChatResponse) []string {
		t.Helper()
		if _, err := pool.Exec(ctx, `UPDATE context_blocks SET title = 'restored ' || id::text, content = 'restored' WHERE id = ANY($1::uuid[])`, ids); err != nil {
			t.Fatal(err)
		}
		var users []string
		mockChatJSON(t, func(_ context.Context, _, _, _ string, _ *bool, sys, usr string, _ llm.Options, _ time.Duration) (*llm.ChatResponse, error) {
			if len(users) == 0 {
				if _, err := pool.Exec(ctx, `UPDATE context_blocks SET title = $2 || ' ' || id::text, content = $2 WHERE id = ANY($1::uuid[])`, ids, rewritten); err != nil {
					t.Errorf("rewrite: %v", err)
				}
			}
			users = append(users, sys+"\n"+usr)
			return answer, nil
		})
		series()
		return users
	}
	check := func(name string, prompts []string, want int) {
		t.Helper()
		if len(prompts) != want {
			t.Fatalf("%s: %d calls, want %d", name, len(prompts), want)
		}
		for i, p := range prompts {
			if strings.Contains(p, rewritten) || strings.Contains(p, "restored") {
				t.Errorf("%s: pair %d carries block text read from the store during the series", name, i)
			}
		}
	}

	check("link series", run(func() {
		if _, err := EvaluateRelationships(ctx, pool, decideRouter(DecideModeEval), DreamOptions(), src, cands); err != nil {
			t.Fatal(err)
		}
	}, decideResp(map[string]float64{"E": 0.9, "D": 0.1})), len(cands))

	check("recurrence series", run(func() {
		confirmRecurrences(ctx, pool, decideRouter(DecideModeAll), DreamOptions(), src, recs)
	}, decideResp(map[string]float64{"C": 0.9, "A": 0.1})), len(recs))
}

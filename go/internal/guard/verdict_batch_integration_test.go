//go:build integration

package guard_test

import (
	"context"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/guard"
	"github.com/GottZ/ctx/internal/testdb"
)

// TestRunGuardBatch_LLMVerdictNeverArchives pins the batch's half of
// guard.verdict=llm (decision 2026-12-16, GUARD-LLM.md): an identical pair —
// cosine 1.0, far above the 0.98 duplicate threshold, archived by the batch in
// mode off (TestRunGuardBatch_NearDuplicatePath) — is NOT archived; the block
// is flagged needs_review and waits for the verdict pass, visible. Both check
// paths: through ctx_guard_check and the exact statement.
//
//	go test -tags=integration ./internal/guard/ -run TestRunGuardBatch_LLMVerdictNeverArchives -count=1 -v
func TestRunGuardBatch_LLMVerdictNeverArchives(t *testing.T) {
	for _, tc := range []struct {
		name   string
		search guard.Search
	}{
		{"index", guard.Search{EfSearch: 800, ExactMaxCandidates: 0, LLMVerdict: true}},
		{"exact", guard.Search{EfSearch: 800, ExactMaxCandidates: 400, LLMVerdict: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pool := testdb.SetupTestDB(t)
			ctx := context.Background()
			emb := unitVec1024(0, 1.0)
			tEarly := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
			insertGuardBlock(t, pool, gNearAID, "verdict-anchor", emb, tEarly)
			insertGuardBlock(t, pool, gNearBID, "verdict-clone", emb, tEarly.Add(time.Hour))

			processed, err := guard.RunGuardBatch(ctx, pool, gitSet(), 10, tc.search)
			if err != nil {
				t.Fatalf("RunGuardBatch: %v", err)
			}
			if processed != 2 {
				t.Fatalf("processed: want 2, got %d", processed)
			}
			for _, id := range []string{gNearAID, gNearBID} {
				st := readGuardState(t, pool, id)
				if st.IsArchived {
					t.Errorf("%s archived under guard.verdict=llm: %+v", id, st)
				}
				if st.GuardStatus != "needs_review" || st.MetaStatus != "needs_review" {
					t.Errorf("%s: guard_status %q / metadata %q, want needs_review (waits for the verdict)", id, st.GuardStatus, st.MetaStatus)
				}
			}
		})
	}
}

//go:build integration

package dream

import (
	"context"
	"strconv"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/llm"
	"github.com/GottZ/ctx/internal/llmlog"
	"github.com/GottZ/ctx/internal/promptguard"
	"github.com/GottZ/ctx/internal/testdb"
)

// TestDreamEvalRowCountsWhatTheBudgetLeftOut: a link evaluation whose budget
// pass leaves candidates out of the prompt says so on its llmlog row,
// metadata.promptguard_dropped, written by the call itself (evalAttempt,
// llm.StampBudget) through the dream router. Issue #745, point 6: without
// the stamp every -short test of the package stayed green.
//
//	go test -tags=integration ./internal/dream/ -run TestDreamEvalRowCountsWhatTheBudgetLeftOut -count=1 -v
func TestDreamEvalRowCountsWhatTheBudgetLeftOut(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	mockChatJSON(t, constResp("[]"))
	src, cands := budgetBlock(0, budgetKinds["quote"], 1), budgetCandidates(budgetKinds["quote"], 1)
	req, err := buildEvalRequest(src, cands, 0, promptguard.BudgetDreamEval)
	if err != nil {
		t.Fatal(err)
	}
	want := req.budget.Dropped + req.budget.Truncated
	if req.budget.Dropped == 0 {
		t.Fatalf("premise: the budget leaves no candidate out (%+v)", req.budget)
	}
	ctx := context.Background()
	if _, unevaluated, err := evaluateRelationships(ctx, pool, newTestRouter(), llm.Options{}, src, cands, 0); err != nil ||
		len(unevaluated) != req.budget.Dropped {
		t.Fatalf("evaluate: %d left out, err %v; want %d left out, no error", len(unevaluated), err, req.budget.Dropped)
	}
	sctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	if err := llmlog.Settle(sctx, pool); err != nil {
		t.Fatal(err)
	}
	var got *string
	if err := pool.QueryRow(ctx,
		`SELECT metadata->>'promptguard_dropped' FROM context_llm_log WHERE pipeline = 'dream-eval'`).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if got == nil || *got != strconv.Itoa(want) {
		t.Errorf("metadata.promptguard_dropped = %v, want %d (left out %d, cut %d)", got, want, req.budget.Dropped, req.budget.Truncated)
	}
}

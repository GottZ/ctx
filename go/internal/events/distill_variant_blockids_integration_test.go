//go:build integration

package events

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/dispatch"
	"github.com/GottZ/ctx/internal/llmlog"
	"github.com/GottZ/ctx/internal/promptguard"
	"github.com/GottZ/ctx/internal/testdb"
)

// TestDistillRowNamesTheBlocksItsSentPromptCarried: the block ids of a
// distill row are its egress trace (a credentials row keeps no prompt text),
// so they name the blocks the prompts that reached a row carried — the
// variant's rendering when the answering row picks the variant and the
// budget bound its pass harder, not the body's. A walk that sent both
// renderings (the variant's row fails, the body's answers) names every block
// either carried: the rule of the synthesis's wireBlockIDs.
//
//	go test -tags=integration ./internal/events/ -run TestDistillRowNamesTheBlocksItsSentPromptCarried -count=1 -v
func TestDistillRowNamesTheBlocksItsSentPromptCarried(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	items, dropped := dvDroppingItems(t)
	_, user, shown, _, err := distillBuildPromptWith(items, distillSystemPrompt, dvNonce, promptguard.BudgetDistill)
	if err != nil {
		t.Fatal(err)
	}
	_, builds := distillVariantPrompts(items, dvNonce, user, shown.blockIDs, promptguard.BudgetDistill)
	variantIDs := builds["source-language"].shown.blockIDs
	pick := map[string]string{promptDistill.ID: "source-language"}

	pool := testdb.SetupTestDB(t)
	run := func(rows ...backends.Backend) []string {
		t.Helper()
		if _, err := pool.Exec(context.Background(), `DELETE FROM context_llm_log WHERE pipeline = $1`, distillPipeline); err != nil {
			t.Fatal(err)
		}
		bpool := backends.NewPool(nil, nil)
		bpool.SeedSnapshotForTest(rows)
		d := dispatch.New(nil, dispatch.DefaultSettings())
		t.Cleanup(d.Close)
		s := &Scheduler{pool: pool, backendPool: bpool, distillBreak: &distillBreaker{}, dispatcher: d}
		res := &distillExtractResult{rejects: map[string]int{}, g3: map[string]int{}}
		tick := distillTick{opts: distillCallOpts{numPredict: 1536, timeout: 5 * time.Second, breakerFailures: 3, breakerCooldown: time.Minute}}
		s.distillOneCall(context.Background(), tick, items, promptguard.BudgetDistill, res, &distillRuneMeter{})
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := llmlog.Settle(ctx, pool); err != nil {
			t.Fatal(err)
		}
		var ids []string
		if err := pool.QueryRow(ctx, `SELECT COALESCE(block_ids,'{}'::uuid[])::text[] FROM context_llm_log WHERE pipeline = $1`,
			distillPipeline).Scan(&ids); err != nil {
			t.Fatal(err)
		}
		return ids
	}
	ok := newDVEngine(t, http.StatusOK, `{"insights":[]}`)
	busy := newDVEngine(t, http.StatusServiceUnavailable, "")

	if got := run(dvRow("variant", ok.srv.URL, 100, pick)); strings.Join(got, ",") != strings.Join(variantIDs, ",") {
		t.Errorf("variant answered: block_ids %v, want the variant's %v (not %s, which its prompt did not carry)", got, variantIDs, dropped)
	}
	if got := run(dvRow("body", ok.srv.URL, 100, nil)); strings.Join(got, ",") != strings.Join(shown.blockIDs, ",") {
		t.Errorf("body answered: block_ids %v, want the body's %v", got, shown.blockIDs)
	}
	got := run(dvRow("variant", busy.srv.URL, 100, pick), dvRow("body", ok.srv.URL, 50, nil))
	slices.Sort(got)
	if strings.Join(got, ",") != strings.Join(shown.blockIDs, ",") {
		t.Errorf("variant failed, body answered: block_ids %v, want every block either rendering carried %v", got, shown.blockIDs)
	}
}

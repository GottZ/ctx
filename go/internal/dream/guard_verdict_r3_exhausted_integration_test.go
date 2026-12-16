//go:build integration

package dream

import (
	"context"
	"errors"
	"testing"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/blocktype"
	"github.com/GottZ/ctx/internal/llm"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// TestGuardVerdictR3_C3_OnlyAModelRequestCounts: N needs a backend that may
// see credentials, the dream chain has none. Seventeen passes ask no model;
// they pause N but do not count against its attempts, so once a backend of
// full trust is admitted, N is judged.
func TestGuardVerdictR3_C3_OnlyAModelRequestCounts(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	set := blocktype.NewRegistry().Snapshot()
	gvSeed(t, pool)
	if _, err := pool.Exec(ctx, `UPDATE context_blocks SET sensitivity = 'credentials' WHERE id = $1::uuid`, gvNew); err != nil {
		t.Fatal(err)
	}
	router := func(trust backends.Trust) *Router {
		p := backends.NewPool(nil, nil)
		p.SeedSnapshotForTest([]backends.Backend{{ID: "b", Name: "test-backend", Host: "http://x", APIKey: "k", Protocol: "openai",
			Trust: trust, Locality: "lan", Roles: []string{backends.RoleDream},
			ModelMap: map[string]backends.ModelSpec{"default": {Model: "m"}}, Priority: 100, Enabled: true}})
		return &Router{Pool: p, Admit: testAdmit()}
	}
	calls := gvR2Seam(t, func(int, string) (*llm.ChatResponse, error) { return gvLetter("F"), nil })
	opts := GuardVerdictOptions{Batch: 10, Candidates: 3, EfSearch: 800}
	run := func(r *Router) GuardVerdictStats {
		t.Helper()
		gvR2Due(t, pool, gvNew)
		st, err := RunGuardVerdicts(ctx, pool, r, set, []string{"private"}, opts)
		if err != nil {
			t.Fatal(err)
		}
		return st
	}
	for i := 0; i < 17; i++ {
		run(router(backends.TrustNoCredentials))
	}
	if w := gvR2Waiting(t, pool, gvNew); *calls != 0 || w.attempts != 0 || w.retry == "" || w.deferred != "no_backend" {
		t.Errorf("17 passes without an eligible backend: %d calls, wait %+v — want paused as no_backend, no attempt counted", *calls, w)
	}
	if st := run(router(backends.TrustFull)); st.Picked != 1 || *calls != 1 {
		t.Fatalf("with a backend of full trust: %+v, %d calls — want N judged", st, *calls)
	}
}

// TestGuardVerdictR3_C3_AnExhaustedBlockIsVisibleAndComesBack: a block that
// used up its attempts (the model was down) is listed under
// status=verdict_exhausted, and guard-resolve retry — by id and in a batch —
// puts it back into the verdict pass with a fresh count.
func TestGuardVerdictR3_C3_AnExhaustedBlockIsVisibleAndComesBack(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	scopes := []string{"private"}
	gvSeed(t, pool)
	down := gvR2Seam(t, func(int, string) (*llm.ChatResponse, error) { return nil, errors.New("down") })
	for i := 0; i < 20; i++ {
		gvRun(t, pool)
		gvR2Due(t, pool, gvNew)
	}
	if w := gvR2Waiting(t, pool, gvNew); w.attempts != 16 || *down != 16 {
		t.Fatalf("setup: %d calls, wait %+v — want 16 attempts", *down, w)
	}
	list, err := store.GuardList(ctx, pool, scopes, "", "verdict_exhausted", nil, 50)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 || list[0].ID != gvNew {
		t.Errorf("guard list verdict_exhausted = %+v, want N", list)
	}
	b, err := store.GuardResolve(ctx, pool, gvNew, "retry", scopes)
	if err != nil || b == nil {
		t.Fatalf("guard-resolve retry: %v %v", b, err)
	}
	if w := gvR2Waiting(t, pool, gvNew); w.attempts != 0 || w.retry != "" || w.deferred != "" {
		t.Errorf("after retry: %+v, want a fresh count", w)
	}
	ok := gvR2Seam(t, func(int, string) (*llm.ChatResponse, error) { return gvLetter("F"), nil })
	if st := gvRun(t, pool); st.Picked != 1 || *ok != 1 {
		t.Fatalf("after retry: %+v, %d calls — want N judged", st, *ok)
	}
	if n := gvRead(t, pool, gvNew); n.status != "clean" || n.archived {
		t.Fatalf("N after retry and a verdict: %+v", n)
	}
	// The batch form; a block that is not waiting is skipped.
	resolved, skipped, err := store.GuardResolveBatch(ctx, pool, []string{gvNew, "kaputt"}, "retry", scopes)
	if err != nil || len(resolved) != 0 || len(skipped) != 2 {
		t.Fatalf("batch retry of a judged block: resolved %+v skipped %+v (%v) — want both skipped", resolved, skipped, err)
	}
}

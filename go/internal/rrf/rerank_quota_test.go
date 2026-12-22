package rrf

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/promptguard"
)

// TestRerankJudgeQuotaGated (GHSA 2026-10-31 §4): the LLM judge resolves the
// synthesis chain through ChainCall, which gates it by the caller tenant's
// quota. A tenant over its call budget keeps the pre-rerank order (the judge
// stays fail-open, and says why — issue #483) and the judge backend is never
// reached; an un-quota'd scope runs the judge.
func TestRerankJudgeQuotaGated(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		fmt.Fprint(w, `{"message":{"role":"assistant","content":"[1, 5, 10]"},"eval_count":1,"prompt_eval_count":1}`)
	}))
	defer srv.Close()
	bpool := backends.NewPool(nil, nil)
	bpool.SeedSnapshotForTest([]backends.Backend{{
		ID: "judge", Name: "judge", Host: srv.URL, Protocol: backends.ProtocolOllama,
		Trust: backends.TrustFull, Enabled: true, Priority: 1,
		Roles:    []string{backends.RoleSynthesis},
		ModelMap: map[string]backends.ModelSpec{"default": {Model: "m"}},
	}})
	zero := 0
	acc := backends.NewQuotaAccountant(nil, 0)
	acc.SeedForTest("t-over", backends.TenantQuota{DailyCalls: &zero, Enabled: true, OnExceed: backends.QuotaExceedExternalOff}, 0, 0)

	results := []SearchResult{rc("A", 0.008, "a"), rc("B", 0.006, "b"), rc("C", 0.004, "c")}
	out, err := Rerank(context.Background(), nil, bpool, acc, "t-over", backends.SensPublic, "q", results, "", 0, rerankTestAdmission(t))
	var quotaErr *backends.ErrQuotaExceeded
	if !errors.As(err, &quotaErr) {
		t.Fatalf("Rerank on a quota stop: err = %v, want the quota stop handed out", err)
	}
	if n := hits.Load(); n != 0 {
		t.Fatalf("judge hits = %d; want 0 — the call budget must stop the judge before the wire", n)
	}
	if out[0].ID != "A" || out[0].RerankScore != nil {
		t.Errorf("a gated judge must keep the pre-rerank order unscored, got first=%s score=%v", out[0].ID, out[0].RerankScore)
	}

	// Control: the same accountant, a scope without a policy — the judge runs.
	results = []SearchResult{rc("A", 0.008, "a"), rc("B", 0.006, "b"), rc("C", 0.004, "c")}
	out, err = Rerank(context.Background(), nil, bpool, acc, "t-free", backends.SensPublic, "q", results, "", 0, rerankTestAdmission(t))
	if err != nil || hits.Load() != 1 || out[0].RerankScore == nil {
		t.Fatalf("control: judge should run once and score (hits=%d err=%v)", hits.Load(), err)
	}
}

// TestRerankPromptIsBuiltForTheRowsTheQuotaLeaves (#745): a tenant whose cost
// budget drops the external row gets a judge prompt for the small row that is
// left, not one for the large row it can no longer reach, which would fit
// nowhere.
func TestRerankPromptIsBuiltForTheRowsTheQuotaLeaves(t *testing.T) {
	const window = 4096
	external, local := newJudgeStub(t), newJudgeStub(t)
	row := func(id string, j *judgeStub, w int, locality string, prio int) backends.Backend {
		return backends.Backend{ID: id, Name: id, Host: j.srv.URL, Protocol: backends.ProtocolOllama, Locality: locality,
			Trust: backends.TrustFull, Enabled: true, Priority: prio, NumCtx: w, Roles: []string{backends.RoleSynthesis},
			ModelMap: map[string]backends.ModelSpec{"default": {Model: "m"}}}
	}
	bpool := backends.NewPool(nil, nil)
	bpool.SeedSnapshotForTest([]backends.Backend{
		row("external", external, 393216, backends.LocalityExternal, 2), row("local", local, window, backends.LocalityLAN, 1)})
	budget := 1.0
	acc := backends.NewQuotaAccountant(nil, 0)
	acc.SeedForTest("t-over", backends.TenantQuota{DailyCostUSD: &budget, Enabled: true, OnExceed: backends.QuotaExceedExternalOff}, 0, 2)
	if _, err := Rerank(context.Background(), nil, bpool, acc, "t-over", backends.SensPublic, "q", judgeWorstDocs(judgeKinds["prose"], 1), "", 0, rerankTestAdmission(t)); err != nil {
		t.Fatalf("Rerank: %v", err)
	}
	if external.runs != 0 || local.docs == 0 || local.runs > promptguard.RuneBudget(window) {
		t.Errorf("external row %d runes, local row %d runes with %d documents; want the local one alone, within %d",
			external.runs, local.runs, local.docs, promptguard.RuneBudget(window))
	}
}

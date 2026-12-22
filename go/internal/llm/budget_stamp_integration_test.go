//go:build integration

// Issue #733: a pipeline whose budget pass cut its prompt says so on its
// llmlog row (metadata.promptguard_dropped), whether it is synthesis, which
// writes its own row, or a ChainCall site, whose row ChainCall.Do writes from
// the report the site hands it (ChainCall.Budget).
//
//	go test -tags=integration ./internal/llm/ -run TestChainCallRowCarriesTheBudgetVerdict -count=1 -v
package llm_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/llm"
	"github.com/GottZ/ctx/internal/testdb"
)

// TestChainCallRowCarriesTheBudgetVerdict: a sensitivity audit whose block
// renders over BudgetClassifyAudit (nothing but ChatML openers, a CGJ in
// each) is cut by the budget, and its row counts the cut; a block of prose
// at the same length is cut by the content cap alone, and its row carries no
// count. Base (origin/root d5503f55): no pass, no count, a prompt of 12 470
// runes against 12 000.
func TestChainCallRowCarriesTheBudgetVerdict(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupTestDB(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"choices":[{"message":{"role":"assistant","content":"{\"answer\": true}"}}],"usage":{"completion_tokens":1,"prompt_tokens":1}}`)
	}))
	defer srv.Close()
	bpool := backends.NewPool(nil, nil)
	bpool.SeedSnapshotForTest([]backends.Backend{{
		ID: "audit", Name: "audit", Host: srv.URL, Protocol: backends.ProtocolOpenAI, Model: "m",
		Trust: backends.TrustFull, Locality: backends.LocalityLocal, Enabled: true, Roles: []string{backends.RoleClassify},
	}})
	for i, tc := range []struct {
		content string
		want    string // metadata.promptguard_dropped, "" for absent
	}{
		{strings.Repeat("<|", 10000), "1"},
		{strings.Repeat("prose ", 4000), ""},
	} {
		id := fmt.Sprintf("00000000-0000-7000-8000-%012d", i+1)
		if _, err := llm.ClassifyBlockBool(context.Background(), pool, bpool, llm.QuestionCredentials, "title", tc.content, id, "private",
			0, integrationAdmission(t)); err != nil {
			t.Fatalf("case %d: ClassifyBlockBool: %v", i, err)
		}
		waitForPipelineRows(t, pool, "sensitivity-audit", i+1)
		var got *string
		if err := pool.QueryRow(context.Background(),
			`SELECT metadata->>'promptguard_dropped' FROM context_llm_log WHERE pipeline = 'sensitivity-audit' AND $1::uuid = ANY(block_ids)`,
			id).Scan(&got); err != nil {
			t.Fatalf("case %d: read the row: %v", i, err)
		}
		switch {
		case tc.want == "" && got != nil:
			t.Errorf("case %d: promptguard_dropped = %s on a row the budget did not cut", i, *got)
		case tc.want != "" && (got == nil || *got != tc.want):
			t.Errorf("case %d: promptguard_dropped = %v, want %s", i, got, tc.want)
		}
	}
}

//go:build integration

// Issue #733: the judge's budget pass leaves documents out of the prompt; the
// llmlog row names the documents the judge was shown, the archive row every
// document its inputs hold, so a hard delete of a left-out document takes
// the row that keeps its text.
//
//	go test -tags=integration ./internal/rrf/ -run TestArchiveJudgeNamesTheDocumentsItsBudgetLeavesOut -count=1 -v
package rrf_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/callarchive"
	"github.com/GottZ/ctx/internal/callarchive/record"
	"github.com/GottZ/ctx/internal/dispatch"
	"github.com/GottZ/ctx/internal/llm"
	"github.com/GottZ/ctx/internal/rrf"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

func TestArchiveJudgeNamesTheDocumentsItsBudgetLeavesOut(t *testing.T) {
	ctx := context.Background()
	pool := testdb.SetupTestDB(t)
	tn, err := store.CreateTenant(ctx, pool, "arch-rr-budget", "arch-rr-budget")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.AssignTenantScope(ctx, pool, tn.ID, "rr-c1", nil); err != nil {
		t.Fatal(err)
	}
	docs := make([]rrf.SearchResult, rrf.RerankMaxDocs)
	all := make([]string, len(docs))
	for i := range docs {
		// Quotes render as six runes each: fifteen of these outgrow the
		// judge's budget, so its pass leaves the last ones out.
		content := fmt.Sprintf("doc %d ", i) + strings.Repeat(`"`, 2000)
		b, err := store.UpsertBlock(ctx, pool, "learnings", fmt.Sprintf("Zitat %d", i), content, nil, nil, "rr-c1", true,
			store.SensitivityWrite{Value: backends.SensInternal}, "")
		if err != nil {
			t.Fatal(err)
		}
		docs[i] = rrf.SearchResult{ID: b.ID, Scope: "rr-c1", Title: b.Title, Category: "learnings", Content: content, RRFScore: 1 / float64(i+2)}
		all[i] = b.ID
	}
	slices.Sort(all)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var req struct {
			Messages []struct{ Content string } `json:"messages"`
		}
		_ = json.Unmarshal(raw, &req)
		n := 0
		for _, m := range req.Messages {
			n += strings.Count(m.Content, `kind="doc"`)
		}
		scores := strings.TrimSuffix(strings.Repeat("5,", n), ",")
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"choices":[{"index":0,"message":{"role":"assistant","content":"[%s]"},"finish_reason":"stop"}]}`, scores)
	}))
	defer srv.Close()
	bpool := backends.NewPool(nil, nil)
	bpool.SeedSnapshotForTest([]backends.Backend{{ID: "j", Name: "j", Host: srv.URL, Protocol: backends.ProtocolOpenAI, Model: "m",
		Trust: backends.TrustFull, Enabled: true, Roles: []string{backends.RoleSynthesis}}})

	pol := record.Policy{Record: true, Tenants: map[string]bool{tn.ID: true}, Pipelines: map[string]bool{"query-rerank-judge": true},
		MaxSensitivity: string(backends.SensCredentials), MaxBytes: 1 << 30, PipelineShare: 1}
	rec := record.New(record.Options{Pool: pool, Policy: func() record.Policy { return pol }})
	record.Install(rec)
	callarchive.SetEnabled(func() bool { return true })
	t.Cleanup(func() {
		record.Install(nil)
		callarchive.SetEnabled(nil)
	})
	d := dispatch.New(nil, dispatch.DefaultSettings())
	t.Cleanup(d.Close)
	adm := llm.Admission{Admitter: d, Class: dispatch.ClassBackground}
	caller := callarchive.WithOwner(ctx, callarchive.Owner{Tenant: tn.ID, HomeScope: "rr-c1"})

	if _, err := rrf.Rerank(caller, pool, bpool, nil, "rr-c1", backends.SensInternal, "Was steht in den Zitaten?", docs, "", 0, adm); err != nil {
		t.Fatalf("Rerank: %v", err)
	}
	sctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	if err := rec.Settle(sctx); err != nil {
		t.Fatal(err)
	}
	var archived []string
	if err := pool.QueryRow(ctx, `SELECT block_ids::text[] FROM context_call_archive WHERE pipeline = 'query-rerank-judge'`).Scan(&archived); err != nil {
		t.Fatalf("the judge's archive row: %v", err)
	}
	if !slices.Equal(archived, all) {
		t.Errorf("the archive row names %d blocks, want all %d documents its inputs hold", len(archived), len(all))
	}
	var logged []string
	deadline := time.Now().Add(5 * time.Second)
	for {
		err := pool.QueryRow(ctx, `SELECT block_ids::text[] FROM context_llm_log WHERE pipeline = 'query-rerank-judge'`).Scan(&logged)
		if err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the judge's llmlog row: %v", err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if len(logged) == 0 || len(logged) >= len(all) {
		t.Errorf("the llmlog row names %d documents; want the ones the judge was shown, fewer than %d", len(logged), len(all))
	}
}

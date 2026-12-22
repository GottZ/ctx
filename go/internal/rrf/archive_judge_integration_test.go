//go:build integration

// The call archive (#680, layer 1) on the rerank judge: a caller of a
// recording tenant leaves one row that names the judged documents' scopes
// and ids next to the caller's home scope, whose inputs render the prompt
// sent again; documents of a tenant that does not record keep the call out.
//
// External test package: internal/callarchive/record → store → rrf.
//
//	go test -tags=integration ./internal/rrf/ -run TestArchiveJudge -count=1 -v
package rrf_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/callarchive"
	"github.com/GottZ/ctx/internal/callarchive/record"
	"github.com/GottZ/ctx/internal/dispatch"
	"github.com/GottZ/ctx/internal/llm"
	"github.com/GottZ/ctx/internal/rrf"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

func TestArchiveJudgeShowsItsDocumentsScopes(t *testing.T) {
	ctx := context.Background()
	pool := testdb.SetupTestDB(t)
	tenant := func(slug string, scopes ...string) string {
		tn, err := store.CreateTenant(ctx, pool, slug, slug)
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range scopes {
			if _, err := store.AssignTenantScope(ctx, pool, tn.ID, s, nil); err != nil {
				t.Fatal(err)
			}
		}
		return tn.ID
	}
	a := tenant("arch-rr-a", "rr-a1", "rr-a2")
	tenant("arch-rr-b", "rr-b1")
	doc := func(scope, title, content string) rrf.SearchResult {
		b, err := store.UpsertBlock(ctx, pool, "learnings", title, content, nil, nil, scope, true,
			store.SensitivityWrite{Value: backends.SensInternal}, "")
		if err != nil {
			t.Fatal(err)
		}
		return rrf.SearchResult{ID: b.ID, Scope: scope, Title: title, Category: "learnings", Content: content, RRFScore: 0.5}
	}
	docsA := []rrf.SearchResult{doc("rr-a1", "Port", "Der Dienst lauscht auf Port 8080."),
		doc("rr-a2", "Host", "Er läuft auf dem Host gottz."), doc("rr-a1", "Pfad", "Das Repo liegt unter /compose.")}
	docsB := []rrf.SearchResult{docsA[0], docsA[1], doc("rr-b1", "Fremd", "Ein Block des Mandanten B.")}

	var mu sync.Mutex
	var received [][]byte
	var calls atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		mu.Lock()
		received = append(received, raw)
		mu.Unlock()
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"choices":[{"index":0,"message":{"role":"assistant","content":"[9, 3, 1]"},"finish_reason":"stop"}]}`)
	}))
	defer srv.Close()
	bpool := backends.NewPool(nil, nil)
	bpool.SeedSnapshotForTest([]backends.Backend{{ID: "j", Name: "j", Host: srv.URL, Protocol: backends.ProtocolOpenAI, Model: "m",
		Trust: backends.TrustFull, Enabled: true, Roles: []string{backends.RoleSynthesis}}})

	pol := record.Policy{Record: true, Tenants: map[string]bool{a: true}, Pipelines: map[string]bool{"query-rerank-judge": true},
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
	caller := callarchive.WithOwner(ctx, callarchive.Owner{Tenant: a, HomeScope: "rr-a1"})
	settle := func() {
		t.Helper()
		sctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		if err := rec.Settle(sctx); err != nil {
			t.Fatal(err)
		}
	}

	if _, err := rrf.Rerank(caller, pool, bpool, nil, "rr-a1", backends.SensInternal, "Welcher Port?", docsA, "", 0, adm); err != nil {
		t.Fatalf("Rerank: %v", err)
	}
	settle()
	var scopes, blockIDs, nonces []string
	var reqZ, inZ []byte
	if err := pool.QueryRow(ctx, `SELECT scopes, block_ids::text[], nonces, request_z, inputs_z FROM context_call_archive
	  WHERE pipeline = 'query-rerank-judge'`).Scan(&scopes, &blockIDs, &nonces, &reqZ, &inZ); err != nil {
		t.Fatalf("the judge's row: %v", err)
	}
	if !slices.Equal(scopes, []string{"rr-a1", "rr-a2"}) || len(nonces) != 1 {
		t.Errorf("scopes %v nonces %v", scopes, nonces)
	}
	want := []string{docsA[0].ID, docsA[1].ID, docsA[2].ID}
	slices.Sort(want)
	if !slices.Equal(blockIDs, want) {
		t.Errorf("block_ids %v, want %v", blockIDs, want)
	}
	dec, _ := zstd.NewReader(nil)
	defer dec.Close()
	req, _ := dec.DecodeAll(reqZ, nil)
	in, _ := dec.DecodeAll(inZ, nil)
	mu.Lock()
	sentBody := received[0]
	mu.Unlock()
	if string(req) != string(sentBody) {
		t.Error("request_z is not the body the backend received")
	}
	var inputs struct {
		Query string `json:"query"`
		Docs  []struct {
			ID, Scope, Category, Title, Content string
		} `json:"docs"`
		Budget int `json:"budget"`
	}
	if err := json.Unmarshal(in, &inputs); err != nil {
		t.Fatal(err)
	}
	var docs []rrf.SearchResult
	for _, d := range inputs.Docs {
		docs = append(docs, rrf.SearchResult{ID: d.ID, Scope: d.Scope, Category: d.Category, Title: d.Title, Content: d.Content})
	}
	system, user := rrf.BuildRerankJudgePromptWithForTest(nonces[0], inputs.Query, docs, inputs.Budget)
	var sent struct {
		Messages []struct{ Content string } `json:"messages"`
	}
	if err := json.Unmarshal(sentBody, &sent); err != nil || len(sent.Messages) != 2 {
		t.Fatalf("request %s", sentBody)
	}
	if system != sent.Messages[0].Content || user != sent.Messages[1].Content {
		t.Error("the archived inputs do not render the prompt sent")
	}

	before := calls.Load()
	if _, err := rrf.Rerank(caller, pool, bpool, nil, "rr-a1", backends.SensInternal, "Welcher Port?", docsB, "", 0, adm); err != nil {
		t.Fatalf("Rerank: %v", err)
	}
	settle()
	if calls.Load() != before+1 {
		t.Fatal("the backend got no call for B's documents")
	}
	var n int
	if err := pool.QueryRow(ctx, `SELECT count(*)::int FROM context_call_archive`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Errorf("%d rows, want only the first call's: a document of tenant B, which does not record", n)
	}
	if s := rec.Stats(); s.SkippedTenant != 1 {
		t.Errorf("stats %+v, want one skipped for the tenant", s)
	}

	// A judged document without a known scope (#716 round 2, P8; the
	// reviewer's H-1): the row would name fewer scopes than the prompt shows
	// text of, so the call gets no call context and writes no row, though
	// its other documents are the listed tenant's.
	noScope := docsA[2]
	noScope.Scope = ""
	before = calls.Load()
	if _, err := rrf.Rerank(caller, pool, bpool, nil, "rr-a1", backends.SensInternal, "Welcher Port?",
		[]rrf.SearchResult{docsA[0], docsA[1], noScope}, "", 0, adm); err != nil {
		t.Fatalf("Rerank: %v", err)
	}
	settle()
	if calls.Load() != before+1 {
		t.Fatal("the backend got no call for the documents with one scope unknown")
	}
	if err := pool.QueryRow(ctx, `SELECT count(*)::int FROM context_call_archive`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Errorf("%d rows, want no row for a judged document without a scope", n)
	}
	if s := rec.Stats(); s.SkippedNoContext != 1 || s.Recorded != 1 {
		t.Errorf("stats %+v, want the call without a call context", s)
	}
}

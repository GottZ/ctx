//go:build integration

// Every model call of a query, for the MCP `query` tool's `sensitivity`
// (mcp_query_sensitivity_test.go has every combination of default, field and
// text, up to the search): translation, temporal check, embedding, rerank (the
// cross-encoder, and the LLM judge where no backend has the rerank role) and
// synthesis go to a backend that takes the raised level, the model-call log
// says that level, and a scope floor above the field stays.
//
//	go test -tags=integration ./internal/handler/ -run TestMCPQuerySensitivityReachesEveryStage -count=1 -v
package handler

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/auth"
	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/blocktype"
	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/llm"
	"github.com/GottZ/ctx/internal/llmlog"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

func TestMCPQuerySensitivityReachesEveryStage(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	ctx := context.Background()
	pool := testdb.SetupTestDB(t)
	for j := range 3 {
		b, err := store.UpsertBlock(ctx, pool, "learnings", fmt.Sprintf("Kitchen note %02d", j),
			fmt.Sprintf("Kitchen note %02d: potatoes, onions, a pot of soup.", j), nil, nil, titleFloorScope, true,
			store.SensitivityWrite{Value: backends.SensPublic, Manual: true}, "knowledge")
		if err != nil {
			t.Fatalf("seed %d: %v", j, err)
		}
		if err := store.StoreEmbedding(ctx, pool, b.ID, "stub-tf507", titleFloorVec(0.90-0.02*float64(j), j)); err != nil {
			t.Fatalf("seed %d: embedding: %v", j, err)
		}
	}

	// One backend of each trust for each role, the least trusted first in the
	// chain. The model of a call names both.
	var (
		mu  sync.Mutex
		got []string
	)
	qvec := make([]float64, 1024)
	qvec[0] = 1
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Model     string   `json:"model"`
			Documents []string `json:"documents"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		mu.Lock()
		got = append(got, req.Model)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/embed":
			_ = json.NewEncoder(w).Encode(map[string]any{"embeddings": [][]float64{qvec}})
		case "/v1/rerank":
			res := make([]map[string]any, len(req.Documents))
			for i := range req.Documents {
				res[i] = map[string]any{"index": i, "relevance_score": 3.0 - float64(i)}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"model": req.Model, "object": "list", "results": res})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"message": map[string]any{"role": "assistant", "content": "The notes describe a pot of soup [1]."},
				"done":    true, "eval_count": 1, "prompt_eval_count": 1,
			})
		}
	}))
	t.Cleanup(srv.Close)
	var rows, judged []backends.Backend // judged: without the rerank role
	for i, tier := range mqsTiers {
		for _, role := range []string{backends.RoleEmbed, backends.RoleTranslate, backends.RoleRerank, backends.RoleSynthesis} {
			proto := backends.ProtocolOllama
			if role == backends.RoleRerank {
				proto = "rerank"
			}
			id := role + "@" + tier.level
			row := backends.Backend{ID: id, Name: id, Host: srv.URL, Protocol: proto, Model: id, NumCtx: 32768,
				Trust: tier.trust, Enabled: true, Priority: len(mqsTiers) - i, Roles: []string{role}}
			rows = append(rows, row)
			if role != backends.RoleRerank {
				judged = append(judged, row)
			}
		}
	}

	n := 0
	for _, c := range []struct {
		name, field string
		floor       config.ScopeFloor
		question    string // the level the question's own stages run at
		sources     string // the level the stages that send the blocks run at
	}{
		{"no_field", ``, nil, "internal", "internal"},
		{"below_the_default", `,"sensitivity":"public"`, nil, "internal", "internal"},
		{"at_the_default", `,"sensitivity":"internal"`, nil, "internal", "internal"},
		{"personal", `,"sensitivity":"personal"`, nil, "personal", "personal"},
		{"credentials", `,"sensitivity":"credentials"`, nil, "credentials", "credentials"},
		{"below_the_scope_floor", `,"sensitivity":"public"`, config.ScopeFloor{titleFloorScope: backends.SensCredentials}, "internal", "credentials"},
		{"raised_and_below_the_scope_floor", `,"sensitivity":"personal"`, config.ScopeFloor{titleFloorScope: backends.SensCredentials}, "personal", "credentials"},
		{"above_the_scope_floor", `,"sensitivity":"credentials"`, config.ScopeFloor{titleFloorScope: backends.SensPersonal}, "credentials", "credentials"},
	} {
		for _, judge := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/judge_%v", c.name, judge), func(t *testing.T) {
				cfg := bw2Config()
				cfg.Query = config.Defaults().Query
				cfg.Query.Timezone = time.UTC
				rerankAt(0.5)(cfg)
				cfg.Pool.DefaultQuerySensitivity = backends.SensInternal
				cfg.Pool.ScopeSensitivityFloor = c.floor
				bpool := backends.NewPool(nil, nil)
				bpool.SeedSnapshotForTest(rows)
				if judge {
					bpool.SeedSnapshotForTest(judged)
				}
				h := NewQueryHandler(pool, config.NewStore(cfg), bpool, nil, blocktype.NewRegistry(), snapshotTestAdmitter(t))
				callCtx := context.WithValue(ctx, authResultKey, &auth.AuthResult{HomeScope: titleFloorScope, ReadScopes: []string{titleFloorScope}, IsValid: true})

				// A new question each time: the embed cache answers a repeated one.
				n++
				question := fmt.Sprintf("Wie lautete neulich das Rezept Nummer %d für die Suppe?", n)
				if !llm.NeedsTranslation(question) || !llm.HasTemporalIntent(question) || llm.NormalizeTemporalRules(question, time.Now()) != nil {
					t.Fatal("premise: the question asks for the translation and for the temporal check by the model")
				}
				if _, err := pool.Exec(ctx, `DELETE FROM context_llm_log`); err != nil {
					t.Fatal(err)
				}
				mu.Lock()
				got = nil
				mu.Unlock()
				res, _, err := mcpQueryHandler(MCPConfig{QueryHandler: http.HandlerFunc(h.HandleQuery)})(callCtx, nil,
					typeFilterArgs[queryInput](t, fmt.Sprintf(`{"question":%q%s}`, question, c.field)))
				if err != nil {
					t.Fatalf("query tool: transport error %v", err)
				}
				if res.IsError || !strings.Contains(mcpTextOf(res), "Kitchen note") {
					t.Fatalf("premise: the answer names its sources, got IsError=%v %q", res.IsError, mcpTextOf(res))
				}

				// "<pipeline> <backend> <required level>" of each model call.
				want := []string{
					"query-embed embed@" + c.question + " " + c.question,
					"query-rerank rerank@" + c.sources + " " + c.sources,
					"query-synthesize synthesis@" + c.sources + " " + c.sources,
					"query-temporal translate@" + c.question + " " + c.question,
					"query-translate translate@" + c.question + " " + c.question,
				}
				if judge {
					want[1] = "query-rerank-judge synthesis@" + c.sources + " " + c.sources
				}
				var wantCalls []string
				for _, w := range want {
					wantCalls = append(wantCalls, strings.Fields(w)[1])
				}
				slices.Sort(wantCalls)
				mu.Lock()
				calls := slices.Clone(got)
				mu.Unlock()
				slices.Sort(calls)
				if !slices.Equal(calls, wantCalls) {
					t.Errorf("calls %v, want %v", calls, wantCalls)
				}

				sctx, cancel := context.WithTimeout(ctx, 20*time.Second)
				defer cancel()
				if err := llmlog.Settle(sctx, pool); err != nil {
					t.Fatal(err)
				}
				var logged []string
				if err := pool.QueryRow(ctx, `SELECT coalesce(array_agg(concat_ws(' ', pipeline, backend_name, required_sensitivity) ORDER BY pipeline COLLATE "C"), '{}')
					FROM context_llm_log WHERE pipeline LIKE 'query-%'`).Scan(&logged); err != nil {
					t.Fatal(err)
				}
				if !slices.Equal(logged, want) {
					t.Errorf("model-call log %q, want %q", logged, want)
				}
			})
		}
	}
}

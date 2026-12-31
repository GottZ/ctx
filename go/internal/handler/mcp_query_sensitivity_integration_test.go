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

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/auth"
	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/blocktype"
	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/llm"
	"github.com/GottZ/ctx/internal/llmlog"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// questionStages is a corpus of public blocks and one backend of each trust for
// each role of a query, the least trusted first in the chain. The model of a
// call names the role and the level.
type questionStages struct {
	pool         *pgxpool.Pool
	rows, judged []backends.Backend // judged: without the rerank role
	asked        int

	mu  sync.Mutex
	got []string
}

func newQuestionStages(t *testing.T) *questionStages {
	t.Helper()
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

	s := &questionStages{pool: pool}
	qvec := make([]float64, 1024)
	qvec[0] = 1
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Model     string   `json:"model"`
			Documents []string `json:"documents"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		s.mu.Lock()
		s.got = append(s.got, req.Model)
		s.mu.Unlock()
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
	for i, tier := range mqsTiers {
		for _, role := range []string{backends.RoleEmbed, backends.RoleTranslate, backends.RoleRerank, backends.RoleSynthesis} {
			proto := backends.ProtocolOllama
			if role == backends.RoleRerank {
				proto = "rerank"
			}
			id := role + "@" + tier.level
			row := backends.Backend{ID: id, Name: id, Host: srv.URL, Protocol: proto, Model: id, NumCtx: 32768,
				Trust: tier.trust, Enabled: true, Priority: len(mqsTiers) - i, Roles: []string{role}}
			s.rows = append(s.rows, row)
			if role != backends.RoleRerank {
				s.judged = append(s.judged, row)
			}
		}
	}
	return s
}

// stagesConfig is a configuration under which a query runs every stage.
func stagesConfig() *config.Config {
	cfg := bw2Config()
	cfg.Query = config.Defaults().Query
	cfg.Query.Timezone = time.UTC
	rerankAt(0.5)(cfg)
	return cfg
}

// check asks one question through ask, which returns the answer's text, and
// expects the question's own stages (translation, temporal check, embedding)
// at the level question and the ones that send the blocks too at sources: on
// the wire and in the model-call log. judge: no backend has the rerank role.
func (s *questionStages) check(t *testing.T, cfg ConfigStore, judge bool, question, sources string, ask func(h *QueryHandler, text string) string) {
	t.Helper()
	ctx := context.Background()
	bpool := backends.NewPool(nil, nil)
	bpool.SeedSnapshotForTest(s.rows)
	if judge {
		bpool.SeedSnapshotForTest(s.judged)
	}
	h := NewQueryHandler(s.pool, cfg, bpool, nil, blocktype.NewRegistry(), snapshotTestAdmitter(t))

	// A new question each time: the embed cache answers a repeated one.
	s.asked++
	text := fmt.Sprintf("Wie lautete neulich das Rezept Nummer %d für die Suppe?", s.asked)
	if !llm.NeedsTranslation(text) || !llm.HasTemporalIntent(text) || llm.NormalizeTemporalRules(text, time.Now()) != nil {
		t.Fatal("premise: the question asks for the translation and for the temporal check by the model")
	}
	if _, err := s.pool.Exec(ctx, `DELETE FROM context_llm_log`); err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	s.got = nil
	s.mu.Unlock()
	if answer := ask(h, text); !strings.Contains(answer, "Kitchen note") {
		t.Fatalf("premise: the answer names its sources, got %q", answer)
	}

	// "<pipeline> <backend> <required level>" of each model call.
	want := []string{
		"query-embed embed@" + question + " " + question,
		"query-rerank rerank@" + sources + " " + sources,
		"query-synthesize synthesis@" + sources + " " + sources,
		"query-temporal translate@" + question + " " + question,
		"query-translate translate@" + question + " " + question,
	}
	if judge {
		want[1] = "query-rerank-judge synthesis@" + sources + " " + sources
	}
	var wantCalls []string
	for _, w := range want {
		wantCalls = append(wantCalls, strings.Fields(w)[1])
	}
	slices.Sort(wantCalls)
	s.mu.Lock()
	calls := slices.Clone(s.got)
	s.mu.Unlock()
	slices.Sort(calls)
	if !slices.Equal(calls, wantCalls) {
		t.Errorf("calls %v, want %v", calls, wantCalls)
	}

	sctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	if err := llmlog.Settle(sctx, s.pool); err != nil {
		t.Fatal(err)
	}
	var logged []string
	if err := s.pool.QueryRow(ctx, `SELECT coalesce(array_agg(concat_ws(' ', pipeline, backend_name, required_sensitivity) ORDER BY pipeline COLLATE "C"), '{}')
		FROM context_llm_log WHERE pipeline LIKE 'query-%'`).Scan(&logged); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(logged, want) {
		t.Errorf("model-call log %q, want %q", logged, want)
	}
}

func TestMCPQuerySensitivityReachesEveryStage(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	s := newQuestionStages(t)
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
				cfg := stagesConfig()
				cfg.Pool.DefaultQuerySensitivity = backends.SensInternal
				cfg.Pool.ScopeSensitivityFloor = c.floor
				callCtx := context.WithValue(context.Background(), authResultKey, &auth.AuthResult{HomeScope: titleFloorScope, ReadScopes: []string{titleFloorScope}, IsValid: true})
				s.check(t, config.NewStore(cfg), judge, c.question, c.sources, func(h *QueryHandler, text string) string {
					res, _, err := mcpQueryHandler(MCPConfig{QueryHandler: http.HandlerFunc(h.HandleQuery)})(callCtx, nil,
						typeFilterArgs[queryInput](t, fmt.Sprintf(`{"question":%q%s}`, text, c.field)))
					if err != nil {
						t.Fatalf("query tool: transport error %v", err)
					}
					if res.IsError {
						t.Fatalf("query tool: %s", mcpTextOf(res))
					}
					return mcpTextOf(res)
				})
			})
		}
	}
}

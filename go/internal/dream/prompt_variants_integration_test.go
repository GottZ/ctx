//go:build integration

// Prompt variants (a model_map entry's prompts) on the recorded rows: a
// dream-eval decide row and the dream-daily-synthesis row say which text was
// sent — prompt_variant and the variant's own version next to the body's id,
// the system prompt actually sent, and per attempt in metadata.chain — and a
// fallback to a row without a pick records the body. The rows are the
// production ones: the stages against a stubbed model, written by
// llmlog.Record and read back from the table.
//
//	go test -tags=integration ./internal/dream/ -run 'TestPromptVariantRows' -count=1 -v
package dream_test

import (
	"context"
	"encoding/json"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/blocktype"
	"github.com/GottZ/ctx/internal/dispatch"
	"github.com/GottZ/ctx/internal/dream"
	"github.com/GottZ/ctx/internal/httpx"
	"github.com/GottZ/ctx/internal/llm"
	"github.com/GottZ/ctx/internal/llmlog"
	"github.com/GottZ/ctx/internal/testdb"
)

// variantRow is one recorded llmlog row, the fields this file reads.
type variantRow struct {
	system   string
	metadata map[string]any
}

func readVariantRows(t *testing.T, pool *pgxpool.Pool, pipeline string) []variantRow {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := llmlog.Settle(ctx, pool); err != nil {
		t.Fatal(err)
	}
	rows, err := pool.Query(ctx, `SELECT COALESCE(request_system, ''), metadata FROM context_llm_log WHERE pipeline = $1`, pipeline)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []variantRow
	for rows.Next() {
		var r variantRow
		var raw []byte
		if err := rows.Scan(&r.system, &raw); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(raw, &r.metadata); err != nil {
			t.Fatal(err)
		}
		out = append(out, r)
	}
	return out
}

// chainVariants is metadata.chain's prompt_variant per attempt ("" absent).
func chainVariants(md map[string]any) []string {
	var out []string
	chain, _ := md["chain"].([]any)
	for _, a := range chain {
		m, _ := a.(map[string]any)
		v, _ := m["prompt_variant"].(string)
		out = append(out, v)
	}
	return out
}

func variantDreamRow(id, host string, prio int, picks map[string]string) backends.Backend {
	b := dreamBackend(id, host, prio)
	b.Roles = []string{backends.RoleDream, backends.RoleDigest}
	b.ModelMap = map[string]backends.ModelSpec{"default": {Model: "m-" + id, Prompts: picks}}
	return b
}

func variantRouter(t *testing.T, rows ...backends.Backend) *dream.Router {
	t.Helper()
	p := backends.NewPool(nil, nil)
	p.SeedSnapshotForTest(rows)
	d := dispatch.New(nil, dispatch.DefaultSettings())
	t.Cleanup(d.Close)
	return &dream.Router{Pool: p, Admit: llm.Admission{Admitter: d, Class: dispatch.ClassBackground}, DecideMode: dream.DecideModeEval}
}

// TestPromptVariantRowsDecide: a decide call on a row picking
// none-by-default leaves a dream-eval row that names the variant and carries
// its text; the same call falling over to a row without a pick leaves a row
// naming the body, with the variant on the failed attempt of its chain.
func TestPromptVariantRowsDecide(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	pick := map[string]string{"dream.decideEvalSystemPrompt": "none-by-default"}
	swapChatJSON(t, func(_ context.Context, host, _, _ string, _ *bool, _, _ string, _ llm.Options, _ time.Duration) (*llm.ChatResponse, error) {
		if host == "http://down:1" {
			return nil, &httpx.StatusError{Code: 503}
		}
		return &llm.ChatResponse{Message: llm.Message{Role: "assistant", Content: "E"}, EvalCount: 1, PromptTokens: 100, FinishReason: "length",
			TopLogprobs: []llm.TokenLogprob{{Token: "E", Logprob: math.Log(0.9)}, {Token: "D", Logprob: math.Log(0.1)}}}, nil
	})
	src := dream.BlockInfo{ID: "019d0000-0000-7000-9000-000000062601", Title: "source", Content: "source text", Scope: "private", Sensitivity: backends.SensInternal}
	cand := dream.BlockInfo{ID: "019d0000-0000-7000-9000-000000062602", Title: "candidate", Content: "candidate text", Scope: "private", Sensitivity: backends.SensInternal}

	// One row, picking: the row names the variant.
	if _, err := dream.EvaluateRelationships(context.Background(), pool, variantRouter(t, variantDreamRow("up", "http://up:1", 100, pick)), dream.DreamOptions(), src, []dream.BlockInfo{cand}); err != nil {
		t.Fatal(err)
	}
	// Two rows: the picking one fails, the one without a pick answers.
	if _, err := dream.EvaluateRelationships(context.Background(), pool, variantRouter(t,
		variantDreamRow("down", "http://down:1", 100, pick), variantDreamRow("up2", "http://up:1", 50, nil)),
		dream.DreamOptions(), src, []dream.BlockInfo{cand}); err != nil {
		t.Fatal(err)
	}
	rows := readVariantRows(t, pool, "dream-eval")
	if len(rows) != 2 {
		t.Fatalf("%d dream-eval rows, want 2", len(rows))
	}
	// The single-row walk has one attempt, the fallback walk two (the inserts
	// are asynchronous, so the table order says nothing).
	if len(chainVariants(rows[0].metadata)) == 2 {
		rows[0], rows[1] = rows[1], rows[0]
	}
	v := rows[0]
	if v.metadata["prompt_id"] != "dream.decideEvalSystemPrompt" || v.metadata["prompt_variant"] != "none-by-default" || v.metadata["prompt_version"] != "2026-12-14" {
		t.Errorf("variant row metadata %v", v.metadata)
	}
	if !strings.Contains(v.system, "Default: if you are not sure that both blocks treat the same specific topic, use none.") {
		t.Errorf("variant row does not carry the variant's text")
	}
	if got := chainVariants(v.metadata); len(got) != 1 || got[0] != "none-by-default" {
		t.Errorf("variant row chain variants %v", got)
	}
	b := rows[1]
	if _, ok := b.metadata["prompt_variant"]; ok || b.metadata["prompt_version"] != "2026-09-20" {
		t.Errorf("fallback row metadata %v, want the body", b.metadata)
	}
	if !strings.Contains(b.system, "doesn't clearly fit a stronger type, use topical.") {
		t.Errorf("fallback row does not carry the body's text")
	}
	if got := chainVariants(b.metadata); len(got) != 2 || got[0] != "none-by-default" || got[1] != "" {
		t.Errorf("fallback row chain variants %v, want the variant on the failed attempt only", got)
	}
}

// TestPromptVariantRowsDailyReport: the daily report on a row picking
// plain-prose is sent the variant, and its row says so.
func TestPromptVariantRowsDailyReport(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	seedDecisionRows(t, pool, reportScope)
	seedSynthesisBlock(t, pool, reportScope)
	var sent string
	swapChatJSON(t, func(_ context.Context, _, _, _ string, _ *bool, sys, _ string, _ llm.Options, _ time.Duration) (*llm.ChatResponse, error) {
		sent = sys
		return &llm.ChatResponse{Message: llm.Message{Role: "assistant", Content: "Bericht."}, EvalCount: 10, PromptTokens: 100}, nil
	})
	r := variantRouter(t, variantDreamRow("digest", "http://up:1", 100, map[string]string{"dream.dailySynthesisSystemPrompt": "plain-prose"}))
	reg := blocktype.NewRegistry()
	reg.Boot(ctx, pool)
	r.Blocktypes = reg
	if _, err := dream.GenerateDailyReport(ctx, pool, r, reportScope); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(sent, "ohne Überschrift, ohne Listen und ohne Markdown-Auszeichnung") {
		t.Fatalf("the picking row was sent %q", sent)
	}
	rows := readVariantRows(t, pool, "dream-daily-synthesis")
	if len(rows) != 1 {
		t.Fatalf("%d rows", len(rows))
	}
	if rows[0].system != sent || rows[0].metadata["prompt_variant"] != "plain-prose" || rows[0].metadata["prompt_id"] != "dream.dailySynthesisSystemPrompt" {
		t.Errorf("row %q / %v", rows[0].system, rows[0].metadata)
	}
}

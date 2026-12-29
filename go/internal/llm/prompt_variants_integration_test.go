//go:build integration

// Prompt variants on the recorded rows of the two llm pipelines that carry
// them: the query translation (a ChainCall — Do restamps its slim row) and
// the synthesis (its own row, with bodies). A row picking a variant leaves a
// row naming it (prompt_variant, the variant's version, per attempt in
// metadata.chain, and on the synthesis row the system prompt sent); a
// fallback to a row without a pick leaves the body's identity.
//
//	go test -tags=integration ./internal/llm/ -run 'TestPromptVariantRows' -count=1 -v
package llm_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/dispatch"
	"github.com/GottZ/ctx/internal/llm"
	"github.com/GottZ/ctx/internal/llmlog"
	"github.com/GottZ/ctx/internal/testdb"
)

type pvRow struct {
	system   string
	metadata map[string]any
}

func pvRows(t *testing.T, pool *pgxpool.Pool, pipeline string) []pvRow {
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
	var out []pvRow
	for rows.Next() {
		var r pvRow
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

func pvChain(md map[string]any) []string {
	var out []string
	chain, _ := md["chain"].([]any)
	for _, a := range chain {
		m, _ := a.(map[string]any)
		v, _ := m["prompt_variant"].(string)
		out = append(out, v)
	}
	return out
}

func pvBackend(name, host, role string, prio int, picks map[string]string) backends.Backend {
	return backends.Backend{
		ID: name, Name: name, Host: host, Protocol: backends.ProtocolOpenAI, NumCtx: 8192,
		Trust: backends.TrustFull, Locality: backends.LocalityLAN, Enabled: true, Priority: prio, Roles: []string{role},
		ModelMap: map[string]backends.ModelSpec{"default": {Model: "m", Prompts: picks}},
	}
}

func pvAdmission(t *testing.T) llm.Admission {
	t.Helper()
	d := dispatch.New(nil, dispatch.DefaultSettings())
	t.Cleanup(d.Close)
	return llm.Admission{Admitter: d, Class: dispatch.ClassBackground}
}

func TestPromptVariantRows(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupTestDB(t)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"choices":[{"message":{"role":"assistant","content":"An answer"}}],"usage":{"completion_tokens":1,"prompt_tokens":1}}`)
	}))
	defer up.Close()
	down := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "busy", http.StatusServiceUnavailable)
	}))
	defer down.Close()

	// Translation: one picking row, then picking row down + row without a pick.
	tr := map[string]string{"llm.translationSystemPrompt": "copy-identifiers"}
	for _, rows := range [][]backends.Backend{
		{pvBackend("t-up", up.URL, backends.RoleTranslate, 100, tr)},
		{pvBackend("t-down", down.URL, backends.RoleTranslate, 100, tr), pvBackend("t-up2", up.URL, backends.RoleTranslate, 50, nil)},
	} {
		bpool := backends.NewPool(nil, nil)
		bpool.SeedSnapshotForTest(rows)
		if _, err := llm.TranslateQuery(context.Background(), pool, bpool, nil, "", backends.SensInternal, "Wie geht das", "", 0, pvAdmission(t)); err != nil {
			t.Fatal(err)
		}
	}
	rows := pvRows(t, pool, "query-translate")
	if len(rows) != 2 {
		t.Fatalf("%d query-translate rows", len(rows))
	}
	if len(pvChain(rows[0].metadata)) == 2 {
		rows[0], rows[1] = rows[1], rows[0]
	}
	if md := rows[0].metadata; md["prompt_variant"] != "copy-identifiers" || md["prompt_version"] != "2026-12-14" || md["prompt_id"] != "llm.translationSystemPrompt" {
		t.Errorf("picking row %v", md)
	}
	if md := rows[1].metadata; md["prompt_variant"] != nil || md["prompt_version"] != "2026-11-24" {
		t.Errorf("fallback row %v, want the body", md)
	}
	if got := pvChain(rows[1].metadata); len(got) != 2 || got[0] != "copy-identifiers" || got[1] != "" {
		t.Errorf("fallback chain %v", got)
	}

	// Synthesis: one picking row — its row carries the variant's text.
	bpool := backends.NewPool(nil, nil)
	bpool.SeedSnapshotForTest([]backends.Backend{pvBackend("s-up", up.URL, backends.RoleSynthesis, 100, map[string]string{"llm.systemPromptV52": "plain-text"})})
	settings := llm.SynthesisSettings{ScoreThreshold: 0.001, ConfidentThreshold: 0.008, PromptVersion: llm.PromptVersionV52}
	// An internal source: a source without a class counts as credentials, and
	// a credentials row keeps no bodies (Entry.Slimmed).
	sources := []llm.Source{{ID: "00000000-0000-0000-0000-000000000001", Title: "t", Category: "c", Content: "body", Score: 0.5, AgeDays: 1, Sensitivity: backends.SensInternal}}
	if _, err := llm.Synthesize(context.Background(), pool, bpool, nil, settings, backends.SensInternal, "q", sources, nil, "", "", pvAdmission(t)); err != nil {
		t.Fatal(err)
	}
	srows := pvRows(t, pool, "query-synthesize")
	if len(srows) != 1 {
		t.Fatalf("%d query-synthesize rows", len(srows))
	}
	if md := srows[0].metadata; md["prompt_variant"] != "plain-text" || md["prompt_id"] != "llm.systemPromptV52" || md["prompt_version"] != "2026-12-14" {
		t.Errorf("synthesis row %v", md)
	}
	if !strings.HasSuffix(srows[0].system, "</format>") {
		t.Errorf("synthesis row does not carry the variant's text: …%q", srows[0].system[max(0, len(srows[0].system)-80):])
	}
}

//go:build integration

// Issue #604: every dream-keywords row of context_llm_log names the shape the
// answer came in (metadata.parse_format) and how many keywords it gave
// (metadata.keywords_parsed), as the dream-eval rows do with parse_format and
// links_parsed. Before, counting the answer shapes of a prompt version took a
// replay of the recorded answers by hand. The rows are the production ones:
// GenerateKeywords against a stubbed model, written by llmlog.Record and read
// back from the table.
//
// Run with:
//
//	go test -tags=integration ./internal/dream/ -run 'TestDreamKeywordsRows' -count=1 -v
package dream_test

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/dispatch"
	"github.com/GottZ/ctx/internal/dream"
	"github.com/GottZ/ctx/internal/llm"
	"github.com/GottZ/ctx/internal/llmlog"
	"github.com/GottZ/ctx/internal/testdb"
)

// TestDreamKeywordsRowsNameTheAnswerShape: three attempts — too few keywords
// in an array, an answer without any, the wrapped array — leave three rows.
// The first names its shape and its two keywords, the second neither (there
// was no keyword answer to name), the third its shape and its four keywords.
func TestDreamKeywordsRowsNameTheAnswerShape(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	p := backends.NewPool(nil, nil)
	p.SeedSnapshotForTest([]backends.Backend{dreamBackend("kw604-it-gpu", "http://kw604-it:8089", 100)})
	d := dispatch.New(nil, dispatch.DefaultSettings())
	t.Cleanup(d.Close)
	r := &dream.Router{Pool: p, Admit: llm.Admission{Admitter: d, Class: dispatch.ClassBackground}}

	answers := []string{
		`["Reverse Proxy","Traefik"]`,
		`not json`,
		`{"keywords":["Reverse Proxy","Traefik","TLS Termination","ACME"]}`,
	}
	var calls atomic.Int32
	swapChatJSON(t, func(context.Context, string, string, string, *bool, string, string, llm.Options, time.Duration) (*llm.ChatResponse, error) {
		n := int(calls.Add(1)) - 1
		return &llm.ChatResponse{Message: llm.Message{Role: "assistant", Content: answers[min(n, len(answers)-1)]}, EvalCount: 20, PromptTokens: 200}, nil
	})

	blk := dream.BlockInfo{ID: "019d0000-0000-7000-9000-000000006041", Title: "Reverse Proxy Setup",
		Content: "Traefik terminates TLS for the backend servers.", Scope: "private", Sensitivity: backends.SensInternal}
	kws, err := dream.GenerateKeywords(context.Background(), pool, r, &blk)
	if err != nil {
		t.Fatalf("GenerateKeywords: %v", err)
	}
	if len(kws) != 4 || calls.Load() != 3 {
		t.Fatalf("keywords %q after %d calls, want the four of the third answer", kws, calls.Load())
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := llmlog.Settle(ctx, pool); err != nil {
		t.Fatal(err)
	}

	rows, err := pool.Query(ctx, `
		SELECT (metadata->>'attempt')::int, COALESCE(metadata->>'parse_format', ''),
		       COALESCE((metadata->>'keywords_parsed')::int, -1), metadata ? 'keywords_parsed'
		  FROM context_llm_log
		 WHERE pipeline = 'dream-keywords'
		 ORDER BY 1`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	type row struct {
		attempt int
		format  string
		parsed  int
		hasKey  bool
	}
	var got []row
	for rows.Next() {
		var x row
		if err := rows.Scan(&x.attempt, &x.format, &x.parsed, &x.hasKey); err != nil {
			t.Fatal(err)
		}
		got = append(got, x)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	want := []row{{1, "array", 2, true}, {2, "", -1, false}, {3, "wrapped", 4, true}}
	if len(got) != len(want) {
		t.Fatalf("dream-keywords rows = %+v, want %+v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("row %d = %+v, want %+v", i+1, got[i], want[i])
		}
	}
}

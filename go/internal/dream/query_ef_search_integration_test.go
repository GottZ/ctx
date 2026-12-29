//go:build integration

// The dream's candidate search reads the same index with the same kind of
// vector as a question and runs at the same depth (query.ef_search, #694).
//
//	go test -tags=integration ./internal/dream/ -run TestDreamCandidateSearchRunsAtTheQueryDepth -count=1 -v
package dream_test

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/blocktype"
	"github.com/GottZ/ctx/internal/dispatch"
	"github.com/GottZ/ctx/internal/dream"
	"github.com/GottZ/ctx/internal/llm"
	"github.com/GottZ/ctx/internal/testdb"
)

func TestDreamCandidateSearchRunsAtTheQueryDepth(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	baSeedCorpus(t, pool, time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	backend := baBackend()
	baSeedKeywordEmbed(t, pool, backend)
	p := backends.NewPool(nil, nil)
	p.SeedSnapshotForTest([]backends.Backend{backend})
	reg := blocktype.NewRegistry()
	reg.Boot(ctx, pool)
	d := dispatch.New(nil, dispatch.DefaultSettings())
	t.Cleanup(d.Close)
	swapChatJSON(t, func(context.Context, string, string, string, *bool, string, string, llm.Options, time.Duration) (*llm.ChatResponse, error) {
		return &llm.ChatResponse{Message: llm.Message{Role: "assistant", Content: `[]`}, EvalCount: 8, PromptTokens: 400}, nil
	})

	watched, w := testdb.WatchSetting(t, pool, 4, "hnsw.ef_search", func(sql string) bool { return strings.Contains(sql, "FROM ctx_rrf(") })
	r := &dream.Router{Pool: p, Blocktypes: reg, EfSearch: 123,
		Admit: llm.Admission{Admitter: d, Class: dispatch.ClassBackground}}
	backoff := dream.BackoffConfig{Mode: "exp", Factor: 1.6, Grace: 0, MinHours: 12, CapHours: 1080, InertOffset: 7}
	if _, err := dream.RunDreamCycle(ctx, watched, r, dream.DreamOptions(), backoff, []string{baScope}, dream.NoThrottle); err != nil {
		t.Fatalf("RunDreamCycle: %v", err)
	}
	if got := w.Take(); !slices.Equal(got, []string{"123"}) {
		t.Errorf("hnsw.ef_search at the candidate search = %v, want [123]", got)
	}
}

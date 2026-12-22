//go:build integration

package dream

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/blocktype"
	"github.com/GottZ/ctx/internal/llm"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
	"github.com/GottZ/ctx/internal/testrefused"
)

type gvR2Wait struct {
	attempts        int
	retry, deferred string
}

func gvR2Waiting(t *testing.T, pool *pgxpool.Pool, id string) gvR2Wait {
	t.Helper()
	var w gvR2Wait
	if err := pool.QueryRow(context.Background(), `SELECT COALESCE((metadata->>'guard_verdict_attempts')::int, 0),
			COALESCE(metadata->>'guard_verdict_retry_at', ''), COALESCE(metadata->>'guard_verdict_deferred', '')
		FROM context_blocks WHERE id = $1::uuid`, id).Scan(&w.attempts, &w.retry, &w.deferred); err != nil {
		t.Fatal(err)
	}
	return w
}

func gvR2HTTPRouter(url string) *Router {
	p := backends.NewPool(nil, nil)
	p.SeedSnapshotForTest([]backends.Backend{{ID: "b", Name: "test-backend", Host: url, APIKey: "k", Protocol: "openai",
		Trust: backends.TrustFull, Locality: "lan", Roles: []string{backends.RoleDream},
		ModelMap: map[string]backends.ModelSpec{"default": {Model: "m"}}, Priority: 100, Enabled: true}})
	return &Router{Pool: p, Admit: testAdmit()}
}

// captureLog sends slog's default logger to a buffer for the test.
func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	var mu sync.Mutex
	saved := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(lockedWriter{&mu, &buf}, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(saved) })
	return &buf
}

type lockedWriter struct {
	mu *sync.Mutex
	w  io.Writer
}

func (l lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

var gvR2DeferCodes = map[string]bool{"backend": true, "cut": true, "no_backend": true, "no_letter": true, "rejected": true, "stale": true, "store": true}

// TestGuardVerdictR2_B2_DeferredHoldsACodeOnly: a backend error lands on the
// block as a fixed reason code — never the backend's text, which can carry the
// prompt (a 400 that quotes the input) or an internal address — and the
// server log holds no block content either. A reader through a grant of
// another tenant sees no deferral key at all; one of the own scope sees the
// code.
func TestGuardVerdictR2_B2_DeferredHoldsACodeOnly(t *testing.T) {
	ctx := context.Background()
	set := blocktype.NewRegistry().Snapshot()
	opts := GuardVerdictOptions{Batch: 10, Candidates: 3, EfSearch: 800}
	const secret = "Die Schwelle liegt bei 0,98"
	t.Run("error body quotes the prompt", func(t *testing.T) {
		pool := testdb.SetupTestDB(t)
		gvSeed(t, pool)
		logs := captureLog(t)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			s := string(raw)
			i := strings.Index(s, secret)
			if i < 0 {
				i = 0
			}
			// A 500 the model ran into: it counts, and the body quotes the input.
			w.WriteHeader(500)
			_, _ = io.WriteString(w, `{"error":"internal error, input: `+s[i:]+`"}`)
		}))
		defer srv.Close()
		if _, err := RunGuardVerdicts(ctx, pool, gvR2HTTPRouter(srv.URL), set, []string{"private"}, opts); err != nil {
			t.Fatal(err)
		}
		w := gvR2Waiting(t, pool, gvNew)
		if w.deferred != "backend" || w.attempts != 1 || w.retry == "" {
			t.Errorf("stored deferral %+v — want the code backend, counted, paused", w)
		}
		own, err := store.GetBlock(ctx, pool, set, gvNew, []string{"private"}, nil)
		if err != nil || own == nil {
			t.Fatal(err)
		}
		if v := own.Metadata["guard_verdict_deferred"]; v != "backend" {
			t.Errorf("own reader sees guard_verdict_deferred %v, want the code backend", v)
		}
		foreign, err := store.GetBlock(ctx, pool, set, gvNew, []string{"gvforeign"}, []string{gvNew})
		if err != nil || foreign == nil {
			t.Fatal(err)
		}
		if v, has := foreign.Metadata["guard_verdict_deferred"]; has {
			t.Errorf("a reader through a grant sees guard_verdict_deferred %q of a block whose match it cannot read", v)
		}
		if strings.Contains(logs.String(), secret) {
			t.Errorf("the server log holds block content from the backend's error body")
		}
	})
	t.Run("host unreachable", func(t *testing.T) {
		pool := testdb.SetupTestDB(t)
		gvSeed(t, pool)
		url := testrefused.URL(t)
		if _, err := RunGuardVerdicts(ctx, pool, gvR2HTTPRouter(url), set, []string{"private"}, opts); err != nil {
			t.Fatal(err)
		}
		if w := gvR2Waiting(t, pool, gvNew); w.deferred != "no_backend" || strings.Contains(w.deferred, url) {
			t.Errorf("stored deferral %+v — want the code no_backend (no model reached), no address", w)
		}
	})
	t.Run("legacy raw text is not served", func(t *testing.T) {
		// A value written before the codes (the first form of #635 stored the
		// error text): every read path drops it.
		pool := testdb.SetupTestDB(t)
		gvSeed(t, pool)
		if _, err := pool.Exec(ctx, `UPDATE context_blocks SET metadata = metadata || jsonb_build_object('guard_verdict_deferred', $2::text) WHERE id = $1::uuid`,
			gvNew, `dream: guard verdict: Post "http://10.0.0.9:30000/v1/chat/completions": `+secret); err != nil {
			t.Fatal(err)
		}
		own, err := store.GetBlock(ctx, pool, set, gvNew, []string{"private"}, nil)
		if err != nil || own == nil {
			t.Fatal(err)
		}
		if v, has := own.Metadata["guard_verdict_deferred"]; has {
			t.Errorf("own reader sees a legacy guard_verdict_deferred %q", v)
		}
		if !strings.Contains(own.Content, "Gemessen") {
			t.Errorf("the block itself is served unchanged: %q", own.Content)
		}
	})
	t.Run("every reason is a code", func(t *testing.T) {
		for name, answer := range map[string]*llm.ChatResponse{
			"down":      nil,
			"no letter": {Message: llm.Message{Content: "Ich denke, die Blöcke"}, Thought: true},
			"cut":       {Message: llm.Message{Content: "A"}, Thought: true, FinishReason: "length"},
		} {
			t.Run(name, func(t *testing.T) {
				pool := testdb.SetupTestDB(t)
				gvSeed(t, pool)
				gvSeam(t, answer)
				gvRun(t, pool)
				if w := gvR2Waiting(t, pool, gvNew); !gvR2DeferCodes[w.deferred] {
					t.Errorf("guard_verdict_deferred = %q, want one of the fixed codes", w.deferred)
				}
			})
		}
	})
}

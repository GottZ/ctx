//go:build integration

package events

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/guard"
	"github.com/GottZ/ctx/internal/store"
)

// TestGuardVerdictPassIsAnnounced (issue #691, point 4): a pass that starts
// says so to every session that listens, with the time of the database's
// clock, before it judges a block. Base: nothing was sent, and guard-stats of
// one ctxd answered for its own passes alone.
func TestGuardVerdictPassIsAnnounced(t *testing.T) {
	f := newGYFixture(t, 1, false)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	conn, err := pgx.Connect(ctx, f.pool.Config().ConnString())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close(context.Background()) }()
	if _, err := conn.Exec(ctx, `LISTEN ctx_guard_verdict_start`); err != nil {
		t.Fatal(err)
	}
	var before, after time.Time
	if err := f.pool.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&before); err != nil {
		t.Fatal(err)
	}
	f.s.runGuardVerdicts(ctx)
	if err := f.pool.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&after); err != nil {
		t.Fatal(err)
	}
	wait, stop := context.WithTimeout(ctx, 5*time.Second)
	defer stop()
	n, err := conn.WaitForNotification(wait)
	if err != nil {
		t.Fatalf("a pass ran (%d calls) and announced nothing: %v", len(f.model.arrivals()), err)
	}
	at, err := time.Parse(time.RFC3339Nano, n.Payload)
	if err != nil || at.Before(before.Add(-time.Millisecond)) || at.After(after) {
		t.Errorf("announced %q (%v), want a time between %v and %v", n.Payload, err, before, after)
	}
	// The container shares the host's clock.
	if calls := f.model.arrivals(); len(calls) != 1 || at.After(calls[0]) {
		t.Errorf("announced at %v, the model was asked at %v; want the announcement first", at, calls)
	}
}

// TestGuardVerdictPassOfAnotherInstanceIsHeard: the listener ctxd runs takes
// the announcement of another process: the last pass is that one, and the
// passes this process has skipped stay counted. A payload that is no time
// changes nothing.
func TestGuardVerdictPassOfAnotherInstanceIsHeard(t *testing.T) {
	f := newGYFixture(t, 0, false)
	own := time.Date(2026, 12, 20, 8, 0, 0, 0, time.UTC)
	guard.NoteVerdictPass(own)
	guard.NoteVerdictPassSkipped(own.Add(time.Minute))
	t.Cleanup(guard.NoteVerdictPassOff)

	l := NewPgxlistenListener(f.pool.Config().ConnString(), time.Second, f.s, f.pool, f.s.cfg, nil, nil, nil)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); _ = l.Listen(ctx) }()
	t.Cleanup(func() { cancel(); <-done })

	other := own.Add(90 * time.Second)
	deadline := time.Now().Add(20 * time.Second)
	for { // the listener may not listen yet: say it again until it is heard
		for _, payload := range []string{other.Format(time.RFC3339), "no time"} {
			if _, err := f.pool.Exec(ctx, `SELECT pg_notify('ctx_guard_verdict_start', $1)`, payload); err != nil {
				t.Fatal(err)
			}
		}
		last, skipped := guard.VerdictPasses()
		if last.Equal(other) {
			if skipped != 1 {
				t.Errorf("skipped passes = %d after another instance's pass, want this process's 1", skipped)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("last pass = %v, want the announced %v", last, other)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// TestGuardVerdictPassReadsTheRowsWindow (issue #674, point 1): the
// scheduler's pass sends a long pair whole to a row whose num_ctx holds it,
// and cut, as before, to one that declares none; the operator's floor for
// such rows (pool.external_num_ctx_fallback) sends no row more. The model is
// an OpenAI-compatible server that keeps the prompts it gets.
func TestGuardVerdictPassReadsTheRowsWindow(t *testing.T) {
	for name, tc := range map[string]struct {
		window, fallback int
		whole            bool
	}{"declared": {131072, 0, true}, "not declared": {0, 131072, false}} {
		t.Run(name, func(t *testing.T) {
			f := newGYFixture(t, 0, false)
			prompts := make(chan string, 8)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var req struct {
					Messages []struct {
						Content string `json:"content"`
					} `json:"messages"`
				}
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Messages) == 0 {
					t.Errorf("request: %v, %d messages", err, len(req.Messages))
					return
				}
				prompts <- req.Messages[len(req.Messages)-1].Content
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprint(w, wgChoice("D", map[string]float64{"D": 0.99, "F": 0.01}))
			}))
			t.Cleanup(srv.Close)
			f.s.backendPool.SeedSnapshotForTest([]backends.Backend{{
				ID: "gy-674", Name: "gy-674", Host: srv.URL, Protocol: backends.ProtocolOpenAI, ProviderClass: backends.ProviderLlamaCpp,
				Trust: backends.TrustFull, Locality: "lan", Roles: []string{backends.RoleDream},
				ModelMap: map[string]backends.ModelSpec{"default": {Model: "m-674"}}, NumCtx: tc.window, Priority: 100, Enabled: true,
			}})
			cfg := *f.s.cfg.Snapshot()
			cfg.Pool.ExternalNumCtxFallback = tc.fallback
			f.s.cfg = config.NewStore(&cfg)

			ctx := context.Background()
			vec := make([]float32, 1024)
			vec[0] = 1
			words := []string{"Absatz", "Abschnitt"}
			for _, word := range words {
				var text strings.Builder
				for i := range 400 {
					fmt.Fprintf(&text, "%s %d: der Lauf endete ohne Befund, das Protokoll liegt bei den anderen. ", word, i+1)
				}
				b, err := store.UpsertBlock(ctx, f.pool, "learnings", "Reihe "+word, text.String(), nil, nil, "private", true, store.SensitivityWrite{}, "")
				if err != nil {
					t.Fatal(err)
				}
				if err := store.StoreEmbedding(ctx, f.pool, b.ID, "e-674", vec); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := guard.RunGuardBatch(ctx, f.pool, f.reg.Snapshot(), 100, guard.Search{EfSearch: 800, ExactMaxCandidates: 400, LLMVerdict: true}); err != nil {
				t.Fatal(err)
			}
			f.s.runGuardVerdicts(ctx)
			if len(prompts) == 0 {
				t.Fatal("no verdict call")
			}
			prompt := <-prompts
			for _, word := range words {
				if got := strings.Contains(prompt, word+" 400:"); got != tc.whole {
					t.Errorf("the prompt shows the end of the block %q: %v, want %v (%d runes)", word, got, tc.whole, utf8.RuneCountInString(prompt))
				}
			}
		})
	}
}

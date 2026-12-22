//go:build integration

// The cost of the call archive (#680, layer 1) per pipeline: the added time
// of a whole chain call with recording on against off, and the stored bytes
// of a row. Synthetic and local: a backend on 127.0.0.1 answers at once, so
// what is measured is ctx's own work on the call path (the call context, the
// inputs' JSON, the tap's copies), not a model. Rounds alternate off and on
// (ABBA) so drift of the host falls on both.
//
// query-translate, query-temporal and query-synthesize run their own
// functions; the other pipelines run a ChainCall of their prompt's size —
// prompt and answer lengths from the 30-day averages of the production
// llmlog (INVENTUR §5: prompt tokens × 4 characters), the inputs as large
// as the prompt they render. The pipeline's own builder is not measured
// there; its cost does not depend on the archive.
//
//	CTX_ARCHIVE_MEASURE=1 go test -tags=integration ./internal/llm/ -run TestMeasureArchivePipelines -count=1 -v
package llm_test

import (
	"context"
	"fmt"
	"math/rand/v2"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/callarchive"
	"github.com/GottZ/ctx/internal/llm"
	"github.com/GottZ/ctx/internal/prompts"
)

func TestMeasureArchivePipelines(t *testing.T) {
	if os.Getenv("CTX_ARCHIVE_MEASURE") == "" {
		t.Skip("CTX_ARCHIVE_MEASURE not set")
	}
	f := newArchFix(t)
	pol := *f.pol.Load()
	pol.Pipelines = map[string]bool{}
	for _, p := range []string{"query-translate", "query-temporal", "query-synthesize", "query-rerank-judge", "cluster-label",
		"distill-insights", "sensitivity-audit", "dream-keywords", "dream-temporal", "dream-daily-synthesis", "dream-eval", "dream-recurrence"} {
		pol.Pipelines[p] = true
	}
	pol.RowsPerMinute = 0
	f.pol.Store(&pol)
	// Text of a natural language's compressibility: words drawn from a
	// fixed vocabulary of 3 000 (seeded, so runs compare); a repeated
	// sentence would compress far better than a prompt does and understate
	// the stored bytes.
	rng := rand.New(rand.NewPCG(680, 1))
	vocab := make([]string, 3000)
	for i := range vocab {
		w := make([]byte, 3+rng.IntN(9))
		for j := range w {
			w[j] = "abcdefghijklmnopqrstuvwxyzäöüß"[rng.IntN(26)]
		}
		vocab[i] = string(w)
	}
	text := func(n int) string {
		var b strings.Builder
		for b.Len() < n {
			b.WriteString(vocab[rng.IntN(len(vocab))])
			b.WriteByte(' ')
		}
		return b.String()[:n]
	}
	answers := map[string]string{}
	b := newWireBackend(t, func(r *http.Request) []byte {
		return []byte(answers[r.Header.Get("X-Measure")])
	}, nil)
	row := backends.Backend{ID: "m", Name: "m", Host: b.srv.URL, Protocol: backends.ProtocolOpenAI, Model: "m", NumCtx: 262144,
		Trust: backends.TrustFull, Enabled: true, ExtraHeaders: map[string]string{},
		Roles: []string{backends.RoleTranslate, backends.RoleSynthesis, backends.RoleDigest, backends.RoleClassify, backends.RoleDream}}
	answer := func(name string, chars int) string {
		content := text(chars)
		if name == "query-temporal" { // the normalisation reads JSON
			content = `{"dates":[],"note":"` + text(chars-24) + `"}`
		}
		return fmt.Sprintf(`{"id":"m1","choices":[{"index":0,"message":{"role":"assistant","content":%q},"finish_reason":"stop"}],"usage":{"prompt_tokens":100,"completion_tokens":%d}}`,
			content, chars/4)
	}
	adm := integrationAdmission(t)
	// Off is the archive switched off for the call sites (callarchive.Enabled
	// false: no call site builds a call context, the tap admits nothing);
	// on records the call of a caller of the listed tenant. The writer's
	// policy stays on, so a row queued in an on round is written while the
	// next round runs off.
	var enabled atomic.Bool
	callarchive.SetEnabled(enabled.Load)
	ctxOf := func(on bool) context.Context {
		enabled.Store(on)
		if on {
			return owner(f.a, "al-a1")
		}
		return context.Background()
	}

	type pipelineCase struct {
		name   string
		answer int
		call   func(ctx context.Context, p *backends.Pool) error
	}
	chainCase := func(name, role string, system, user, inputs int, answerChars int, blocks int) pipelineCase {
		var ids []string
		for i := range blocks {
			ids = append(ids, f.block(t, "al-a1", fmt.Sprintf("%s %d", name, i), text(200)))
		}
		sys, usr, in := text(system), text(user), text(inputs)
		return pipelineCase{name: name, answer: answerChars, call: func(ctx context.Context, p *backends.Pool) error {
			_, err := llm.ChainCall{Pool: p, Role: role, Required: backends.SensInternal, Pipeline: name,
				Prompt: prompts.Identity{ID: "measure." + name, Version: "2026-12-18"},
				System: sys, User: usr, DefTimeout: 10 * time.Second, BlockIDs: ids,
				Archive: &llm.Archive{Inputs: map[string]string{"text": in}, Nonces: []string{"0123456789abcdef"}, Scopes: []string{"al-a1"}},
			}.Do(ctx, f.pool, adm)
			return err
		}}
	}
	var synthSources []llm.Source
	for i := range 8 {
		c := text(1500)
		synthSources = append(synthSources, llm.Source{ID: f.block(t, "al-a1", fmt.Sprintf("synth %d", i), c), Scope: "al-a1",
			Title: fmt.Sprintf("Quelle %d", i), Category: "learnings", Content: c, Score: 0.5, AgeDays: 3, Sensitivity: backends.SensInternal})
	}
	settings := llm.SynthesisSettings{ScoreThreshold: 0.001, ConfidentThreshold: 0.008, PromptVersion: llm.PromptVersionV52, MaxSourceRunes: 1500}
	now := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)
	cases := []pipelineCase{
		{name: "query-translate", answer: 96, call: func(ctx context.Context, p *backends.Pool) error {
			_, err := llm.TranslateQuery(ctx, f.pool, p, nil, "al-a1", backends.SensInternal, text(160), "", 0, adm)
			return err
		}},
		{name: "query-temporal", answer: 224, call: func(ctx context.Context, p *backends.Pool) error {
			_, err := llm.NormalizeTemporal(ctx, f.pool, p, nil, "al-a1", backends.SensInternal, text(160), now, "", 0, adm)
			return err
		}},
		{name: "query-synthesize", answer: 312, call: func(ctx context.Context, p *backends.Pool) error {
			_, err := llm.Synthesize(ctx, f.pool, p, nil, settings, backends.SensInternal, text(160), synthSources, nil, "", "al-a1", adm)
			return err
		}},
		chainCase("query-rerank-judge", backends.RoleSynthesis, 700, 6600, 22600, 60, 15),
		chainCase("cluster-label", backends.RoleDigest, 1000, 1600, 1600, 56, 24),
		chainCase("distill-insights", backends.RoleDigest, 4000, 15200, 15200, 1944, 6),
		chainCase("sensitivity-audit", backends.RoleClassify, 600, 8000, 8000, 12, 1),
		chainCase("dream-keywords", backends.RoleDream, 900, 1300, 1300, 200, 1),
		chainCase("dream-temporal", backends.RoleDream, 1600, 3000, 3000, 576, 1),
		chainCase("dream-daily-synthesis", backends.RoleDigest, 1400, 1000, 1200, 2672, 10),
		chainCase("dream-eval", backends.RoleDream, 2400, 6000, 9000, 400, 6),
		chainCase("dream-recurrence", backends.RoleDream, 1600, 2700, 3500, 300, 2),
	}
	rounds := 400
	if v := os.Getenv("CTX_ARCHIVE_MEASURE_ROUNDS"); v != "" {
		_, _ = fmt.Sscan(v, &rounds)
	}
	for _, c := range cases {
		answers[c.name] = answer(c.name, c.answer)
		r := row
		r.ExtraHeaders = map[string]string{"X-Measure": c.name}
		p := seedPool(r)
		var off, on []time.Duration
		one := func(rec bool) {
			start := time.Now()
			if err := c.call(ctxOf(rec), p); err != nil {
				t.Fatalf("%s: %v", c.name, err)
			}
			d := time.Since(start)
			if rec {
				on = append(on, d)
			} else {
				off = append(off, d)
			}
		}
		for i := range rounds {
			if i%2 == 0 {
				one(false)
				one(true)
			} else {
				one(true)
				one(false)
			}
		}
		f.settle(t)
		var n, med, total, inputs int
		if err := f.pool.QueryRow(context.Background(), `SELECT count(*)::int,
		    coalesce(percentile_disc(0.5) WITHIN GROUP (ORDER BY stored_bytes), 0)::int,
		    coalesce(percentile_disc(0.5) WITHIN GROUP (ORDER BY request_bytes + coalesce(response_bytes, 0)), 0)::int,
		    coalesce(percentile_disc(0.5) WITHIN GROUP (ORDER BY octet_length(inputs_z)), 0)::int
		  FROM context_call_archive WHERE pipeline = $1`, c.name).Scan(&n, &med, &total, &inputs); err != nil {
			t.Fatal(err)
		}
		pct := func(d []time.Duration, q float64) time.Duration {
			s := slices.Clone(d)
			slices.Sort(s)
			return s[int(q*float64(len(s)-1))]
		}
		t.Logf("%-22s rows %4d  stored p50 %6d B (wire %6d B raw, inputs %6d B zstd)  p50 off %9s on %9s (%9s)  p99 off %9s on %9s (%9s)",
			c.name, n, med, total, inputs, pct(off, .5), pct(on, .5), pct(on, .5)-pct(off, .5), pct(off, .99), pct(on, .99), pct(on, .99)-pct(off, .99))
		if n != rounds {
			t.Errorf("%s: %d rows, want %d (one per recorded call); stats %+v", c.name, n, rounds, f.rec.Stats())
		}
	}
}

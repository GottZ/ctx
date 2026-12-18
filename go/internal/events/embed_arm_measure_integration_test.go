//go:build integration

// Measurement, not a gate (embed-parallel, part B): throughput of the
// re-embed migration arm against stand-ins of llama.cpp embedding servers.
// A stand-in has P slots and a rate R in tokens/s; every text of a request is
// a sequence of its own, the sequences in its slots share each ubatch of 2048
// tokens equally, the others wait for a slot — one request in flight already
// uses the whole rate, as measured on spark2 (harrier-server-messung.md §4).
// The blocks follow the length distribution of the live corpus (§7: classes
// and their shares, 3.43 characters per token on average). The same driver
// runs the arm of root (redswap) and of this branch: cycles back to back, and
// for root also one cycle per 15 s tick (the arm as it runs today).
//
//	CTX_EMBED_ARM_MEASURE=1 go test -tags=integration -run TestMeasureEmbedArms -v -timeout 30m ./internal/events/
package events

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/dispatch"
	"github.com/GottZ/ctx/internal/embed"
	"github.com/GottZ/ctx/internal/embedcache"
	"github.com/GottZ/ctx/internal/testdb"
)

// gpuSim is one stand-in engine: slots sequences at once, rate tokens/s,
// each ubatch shared equally among the sequences in the slots.
type gpuSim struct {
	rate   float64
	slots  int
	mu     sync.Mutex
	active []*simSeq
	queue  []*simSeq
	wake   chan struct{}
	tokens atomic.Int64
}

type simSeq struct {
	left int
	done chan struct{}
}

const simUbatch = 2048

func newGPUSim(ctx context.Context, rate float64, slots int) *gpuSim {
	g := &gpuSim{rate: rate, slots: slots, wake: make(chan struct{}, 1)}
	go g.run(ctx)
	return g
}

func (g *gpuSim) run(ctx context.Context) {
	for ctx.Err() == nil {
		g.mu.Lock()
		for len(g.active) < g.slots && len(g.queue) > 0 {
			g.active, g.queue = append(g.active, g.queue[0]), g.queue[1:]
		}
		if len(g.active) == 0 {
			g.mu.Unlock()
			select {
			case <-g.wake:
			case <-ctx.Done():
			}
			continue
		}
		share := max(simUbatch/len(g.active), 1)
		step := 0
		var finished []*simSeq
		kept := g.active[:0]
		for _, s := range g.active {
			n := min(s.left, share)
			s.left -= n
			step += n
			if s.left == 0 {
				finished = append(finished, s)
			} else {
				kept = append(kept, s)
			}
		}
		g.active = kept
		g.mu.Unlock()
		time.Sleep(time.Duration(float64(step) / g.rate * float64(time.Second)))
		g.tokens.Add(int64(step))
		for _, s := range finished {
			close(s.done)
		}
	}
}

// submit runs one request's sequences and returns when all are done.
func (g *gpuSim) submit(ctx context.Context, tokens []int) bool {
	seqs := make([]*simSeq, len(tokens))
	g.mu.Lock()
	for i, n := range tokens {
		seqs[i] = &simSeq{left: max(n, 1), done: make(chan struct{})}
		g.queue = append(g.queue, seqs[i])
	}
	g.mu.Unlock()
	select {
	case g.wake <- struct{}{}:
	default:
	}
	for _, s := range seqs {
		select {
		case <-s.done:
		case <-ctx.Done():
			return false
		}
	}
	return true
}

// simServer serves the ollama wire on a gpuSim after a fixed network delay.
func simServer(t *testing.T, ctx context.Context, rate float64, slots int, rtt time.Duration) (*httptest.Server, *gpuSim, *atomic.Int64) {
	t.Helper()
	g := newGPUSim(ctx, rate, slots)
	var texts atomic.Int64
	vec := make([]float64, embed.TargetDims)
	for i := range vec {
		vec[i] = float64((i % 2) * 2)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Input json.RawMessage `json:"input"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		var inputs []string
		if err := json.Unmarshal(req.Input, &inputs); err != nil {
			var one string
			_ = json.Unmarshal(req.Input, &one)
			inputs = []string{one}
		}
		toks := make([]int, len(inputs))
		sum := 0
		for i, in := range inputs {
			toks[i] = int(float64(len(in)) / 3.43)
			sum += toks[i]
		}
		time.Sleep(rtt / 2)
		if !g.submit(r.Context(), toks) {
			return
		}
		time.Sleep(rtt / 2)
		texts.Add(int64(len(inputs)))
		embs := make([][]float64, len(inputs))
		for i := range embs {
			embs[i] = vec
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"embeddings": embs, "prompt_eval_count": sum})
	}))
	t.Cleanup(srv.Close)
	return srv, g, &texts
}

// corpusLength draws a block length (characters) from the live corpus'
// length classes (harrier-server-messung.md §7).
func corpusLength(r *rand.Rand) int {
	classes := []struct {
		share  float64
		lo, hi int
	}{
		{0.156, 200, 1543}, {0.372, 1543, 6576}, {0.047, 6577, 27514},
		{0.008, 27515, 35999}, {0.413, 36000, 36700}, {0.004, 36701, 50000},
	}
	x := r.Float64()
	for _, c := range classes {
		if x < c.share {
			return c.lo + r.IntN(c.hi-c.lo)
		}
		x -= c.share
	}
	return 4000
}

type measureTargetSpec struct {
	name  string
	rate  float64
	slots int
	rtt   time.Duration
}

type measureOutcome struct {
	blocks   int64
	tokens   int64
	dur      time.Duration
	perRow   map[string]int64
	queryLat []time.Duration
}

type armMeasureKey struct{}

func measureArm(t *testing.T, s *Scheduler, specs []measureTargetSpec, d time.Duration, tick time.Duration, queryEvery time.Duration, nBlocks, batch int) measureOutcome {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	resetMigrationFixture(t, s.pool)
	seedMigrationRow(t, s.pool, "running")
	rng := rand.New(rand.NewPCG(1, 2))
	for i := range nBlocks {
		n := corpusLength(rng)
		content := strings.Repeat("lorem ipsum dolor sit amet ", n/27+1)[:n]
		seedMigratableBlock(t, s.pool, fmt.Sprintf("m-%05d", i), content, "internal", time.Duration(nBlocks-i)*time.Second)
	}
	var rows []backends.Backend
	texts := map[string]*atomic.Int64{}
	sims := map[string]*gpuSim{}
	slots := map[string]int{}
	for k, sp := range specs {
		srv, g, n := simServer(t, ctx, sp.rate, sp.slots, sp.rtt)
		name := sp.name
		if k == 0 {
			name = "embed-a" // the migration's to_backend
		}
		rows = append(rows, embedNextPoolRow(name, srv.URL, 100))
		texts[name], sims[name] = n, g
		slots[srv.URL] = sp.slots
	}
	bpool := backends.NewPool(nil, nil)
	bpool.SeedSnapshotForTest(rows)
	disp := slotDispatcher(t, slots)
	s.SetDispatcher(disp)
	defer s.SetDispatcher(nil)
	router := backfillRouter(bpool, disp)
	cfg := migCfg(batch, 24000)

	// Interactive query embeds against the same rows while the arm runs.
	dispatch.SetPrincipalHook(func(c context.Context) dispatch.Principal {
		if v, _ := c.Value(armMeasureKey{}).(bool); v {
			return dispatch.Principal{ApiKeyID: "measure", TenantID: "t", HomeScope: "s"}
		}
		return dispatch.Principal{}
	})
	defer dispatch.SetPrincipalHook(nil)
	var latMu sync.Mutex
	var lat []time.Duration
	qctx, qcancel := context.WithCancel(ctx)
	var qwg sync.WaitGroup
	if queryEvery > 0 {
		chain, _ := bpool.Chain(backends.RoleEmbed, backends.SensPublic, "")
		ia := embedcache.Admission{Admitter: disp, Class: dispatch.ClassInteractive}
		qwg.Go(func() {
			tk := time.NewTicker(queryEvery)
			defer tk.Stop()
			for i := 0; ; i++ {
				select {
				case <-qctx.Done():
					return
				case <-tk.C:
				}
				ic := context.WithValue(qctx, armMeasureKey{}, true)
				arrived := disp.InteractiveArrived()
				start := time.Now()
				_, _, _, _, err := embedcache.EmbedChain(ic, nil, chain, "embed", fmt.Sprintf("query %d about something", i), embed.PrefixQuery, nil, ia)
				arrived()
				if err == nil {
					latMu.Lock()
					lat = append(lat, time.Since(start))
					latMu.Unlock()
				}
			}
		})
	}

	start := time.Now()
	deadline := start.Add(d)
	var tokens0 int64
	for _, g := range sims {
		tokens0 += g.tokens.Load()
	}
	for time.Now().Before(deadline) {
		cycleStart := time.Now()
		if err := s.runEmbedMigrationCycle(ctx, router, cfg); err != nil {
			t.Fatalf("cycle: %v", err)
		}
		if countNextEmbedded(t, s.pool) >= int64(nBlocks) {
			t.Logf("queue drained before the end of the measurement")
			break
		}
		if tick > 0 {
			if rest := tick - time.Since(cycleStart); rest > 0 && time.Now().Add(rest).Before(deadline) {
				time.Sleep(rest)
			} else if rest > 0 {
				time.Sleep(time.Until(deadline))
			}
		}
	}
	dur := time.Since(start)
	qcancel()
	qwg.Wait()
	out := measureOutcome{dur: dur, perRow: map[string]int64{}, queryLat: lat}
	out.blocks = countNextEmbedded(t, s.pool)
	for name, n := range texts {
		out.perRow[name] = n.Load()
	}
	for _, g := range sims {
		out.tokens += g.tokens.Load()
	}
	out.tokens -= tokens0
	return out
}

func latPct(ds []time.Duration, p int) time.Duration {
	if len(ds) == 0 {
		return 0
	}
	s := slices.Clone(ds)
	slices.Sort(s)
	return s[(len(s)*p+99)/100-1]
}

func TestMeasureEmbedArms(t *testing.T) {
	if os.Getenv("CTX_EMBED_ARM_MEASURE") != "1" {
		t.Skip("measurement: set CTX_EMBED_ARM_MEASURE=1")
	}
	// The pool ctxd runs on: the arm's workers as in production, not as
	// the host's cores give them (ctxdSizedPool).
	pool := ctxdSizedPool(t, testdb.SetupTestDB(t))
	s := NewScheduler(pool, config.NewStore(&config.Config{}), backends.NewPool(nil, nil), StartupConfig{})
	s.embedVerifySync = true
	d := 30 * time.Second
	if v := os.Getenv("CTX_EMBED_ARM_MEASURE_SECONDS"); v != "" {
		var sec int
		if _, err := fmt.Sscan(v, &sec); err == nil && sec > 0 {
			d = time.Duration(sec) * time.Second
		}
	}
	spark2 := measureTargetSpec{"spark2", 20500, 4, 2 * time.Millisecond}
	spark := measureTargetSpec{"spark", 10000, 2, 2 * time.Millisecond}
	hth := measureTargetSpec{"hth", 10000, 2, 25 * time.Millisecond}
	sparkFull := measureTargetSpec{"spark", 20500, 2, 2 * time.Millisecond}
	hthFull := measureTargetSpec{"hth", 20500, 2, 25 * time.Millisecond}
	cases := []struct {
		label string
		specs []measureTargetSpec
		tick  time.Duration
		query time.Duration
		batch int
	}{
		{"1 Ziel (spark2 P4 20,5k)", []measureTargetSpec{spark2}, 0, 0, 256},
		{"2 Ziele (+spark P2 10k)", []measureTargetSpec{spark2, spark}, 0, 0, 256},
		{"3 Ziele (+hth P2 10k, 25 ms)", []measureTargetSpec{spark2, spark, hth}, 0, 0, 256},
		{"3 Ziele, alle 20,5k", []measureTargetSpec{spark2, sparkFull, hthFull}, 0, 0, 256},
		{"3 Ziele, Abfrage alle 500 ms", []measureTargetSpec{spark2, spark, hth}, 0, 500 * time.Millisecond, 256},
		{"1 Ziel, 15-s-Takt, 8 je Zyklus (Arm wie heute betrieben)", []measureTargetSpec{spark2}, embedMigrateInterval, 0, 8},
		{"1 Ziel, 8 je Zyklus, ohne Takt", []measureTargetSpec{spark2}, 0, 0, 8},
		{"3 Ziele, 8 je Zyklus, ohne Takt", []measureTargetSpec{spark2, spark, hth}, 0, 0, 8},
		{"3 Ziele, Abfrage alle 500 ms, 8 je Zyklus", []measureTargetSpec{spark2, spark, hth}, 0, 500 * time.Millisecond, 8},
	}
	if only := os.Getenv("CTX_EMBED_ARM_MEASURE_CASES"); only != "" {
		var keep []int
		for _, f := range strings.Split(only, ",") {
			var i int
			if _, err := fmt.Sscan(f, &i); err == nil {
				keep = append(keep, i)
			}
		}
		var sel = cases[:0:0]
		for _, i := range keep {
			if i >= 0 && i < len(cases) {
				sel = append(sel, cases[i])
			}
		}
		cases = sel
	}
	for _, c := range cases {
		// Enough blocks that the queue never drains: the fastest case at
		// ≈ 60 000 tokens/s and ≈ 5 200 tokens per block does ≈ 12 blocks/s.
		n := int(d.Seconds()*14) + 50
		r := measureArm(t, s, c.specs, d, c.tick, c.query, n, c.batch)
		secs := r.dur.Seconds()
		t.Logf("%-46s %6.2f Blöcke/s  %8.0f Tokens/s  %6.0f Blöcke/min  verteilt %v  Abfragen n=%d p50=%v p95=%v",
			c.label, float64(r.blocks)/secs, float64(r.tokens)/secs, float64(r.blocks)/secs*60, r.perRow,
			len(r.queryLat), latPct(r.queryLat, 50).Round(time.Millisecond), latPct(r.queryLat, 95).Round(time.Millisecond))
	}
}

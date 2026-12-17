//go:build integration

// Issue #673: with guard.verdict = llm on an instance that answers queries
// all the time, the verdict pass judged nothing. It looked once per tick at
// the interactive demand and returned for the whole tick when a request was
// in the house; an instance with a steady trickle of queries skipped every
// tick. The pass now leaves the waiting to the dispatcher where the
// dispatcher enforces (the call waits at its target in a background lease,
// is admitted at the first gap and is preempted by interactive work that
// has to wait), and waits for a gap itself where it does not — before the
// pass and before each block, so a pass that found a gap does not run on
// through the requests that come after it. A call that interactive work
// preempts is a wait of the block, not an attempt: it does not use the
// block up, and the next pass asks again.
//
// Everything runs on the production path: the blocks are written through
// store.UpsertBlock and flagged by the guard batch in llm mode, the pass is
// the scheduler's (runGuardVerdicts → dream.RunGuardVerdicts), the
// dispatcher is the real one with the policy derived from the backend row
// (DispatchBackendRows), and only the model is a stand-in: an
// OpenAI-compatible httptest server.
//
//	go test -tags=integration ./internal/events/ -run 'TestGuardVerdictPass' -count=1 -v
package events

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/blocktype"
	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/dispatch"
	"github.com/GottZ/ctx/internal/guard"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// gyModel is the stand-in for the dream role's model. Every request is
// recorded with the time it arrived; hook, when set, runs before the answer
// and may hold the request — it returns false when the request is not to be
// answered (the client went away). The answer is "D" (overlap) from
// logprobs: the verdict keeps the block and writes no link, one call per
// block.
type gyModel struct {
	srv  *httptest.Server
	mu   sync.Mutex
	at   []time.Time
	hook func(i int, r *http.Request) bool
}

func newGYModel(t *testing.T) *gyModel {
	t.Helper()
	m := &gyModel{}
	m.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		m.mu.Lock()
		i := len(m.at)
		m.at = append(m.at, time.Now())
		hook := m.hook
		m.mu.Unlock()
		if hook != nil && !hook(i, r) {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, wgChoice("D", map[string]float64{"D": 0.99, "F": 0.01}))
	}))
	t.Cleanup(m.srv.Close)
	return m
}

func (m *gyModel) setHook(h func(i int, r *http.Request) bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.hook = h
}

// arrivals returns the arrival times of the requests so far.
func (m *gyModel) arrivals() []time.Time {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]time.Time(nil), m.at...)
}

// gyFixture is a scheduler with guard.verdict = llm over a fresh database in
// which `pairs` blocks wait for their verdict, and the real dispatcher.
type gyFixture struct {
	pool    *pgxpool.Pool
	s       *Scheduler
	d       *dispatch.Dispatcher
	model   *gyModel
	reg     *blocktype.Registry
	waiting []string
	pairs   int // pairs written so far: the next pair's vector axis
}

// newGYFixture builds the fixture. enforcing derives the dispatcher's policy
// from the backend row — one slot, preempt_background, a local llama.cpp
// target — so the dispatcher enforces; otherwise the policy stays empty and
// Acquire is a pass-through (the fallback regime).
func newGYFixture(t *testing.T, pairs int, enforcing bool) *gyFixture {
	t.Helper()
	return newGYFixtureBatch(t, pairs, enforcing, 0)
}

// newGYFixtureBatch is newGYFixture with guard.verdict_batch = batch (0: the
// default).
func newGYFixtureBatch(t *testing.T, pairs int, enforcing bool, batch int) *gyFixture {
	t.Helper()
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	model := newGYModel(t)
	row := backends.Backend{
		ID: "gy-673", Name: "gy-673", Host: model.srv.URL, Protocol: backends.ProtocolOpenAI,
		ProviderClass: backends.ProviderLlamaCpp,
		Trust:         backends.TrustFull, Locality: "lan",
		Roles:    []string{backends.RoleDream},
		ModelMap: map[string]backends.ModelSpec{"default": {Model: "m-673"}},
		Limits:   map[string]any{"slots": float64(1), "preempt_background": true},
		Priority: 100, Enabled: true,
	}
	bpool := backends.NewPool(nil, nil)
	bpool.SeedSnapshotForTest([]backends.Backend{row})

	cfg := config.Defaults()
	cfg.Guard.Verdict = guard.VerdictLLM
	cfg.Scheduler.ReadScopes = []string{"private"}
	if batch > 0 {
		cfg.Guard.VerdictBatch = batch
	}
	reg := blocktype.NewRegistry()
	reg.Boot(ctx, pool)
	if reg.Health() != blocktype.HealthOK {
		t.Fatalf("registry boot degraded: %s", reg.Health())
	}
	s := NewScheduler(pool, config.NewStore(cfg), bpool, StartupConfig{})
	s.SetBlocktypeRegistry(reg)
	s.backgroundTenantsFn = func(context.Context) []backgroundTenant {
		return []backgroundTenant{{scope: store.GlobalScope}}
	}
	d := dispatch.New(nil, dispatch.DefaultSettings())
	t.Cleanup(d.Close)
	if enforcing {
		d.UpdatePolicy(dispatch.DerivePolicy(DispatchBackendRows([]backends.Backend{row}), nil))
	}
	s.SetDispatcher(d)
	if s.enforcing() != enforcing {
		t.Fatalf("fixture: enforcing() = %v, want %v", s.enforcing(), enforcing)
	}

	f := &gyFixture{pool: pool, s: s, d: d, model: model, reg: reg}
	f.waiting = f.addWaiting(t, pairs)
	return f
}

// addWaiting writes n pairs of near blocks, each pair on a vector axis of
// its own, flags them through the guard batch in llm mode and lets a person
// keep the older block of each pair: the newer ones wait for their verdict,
// fresh (no pass has tried them). It returns the newer ones.
func (f *gyFixture) addWaiting(t *testing.T, n int) []string {
	t.Helper()
	ctx := context.Background()
	write := func(title, content string, vec []float32) string {
		t.Helper()
		b, err := store.UpsertBlock(ctx, f.pool, "learnings", title, content, nil, nil, "private", true, store.SensitivityWrite{}, "")
		if err != nil {
			t.Fatal(err)
		}
		if err := store.StoreEmbedding(ctx, f.pool, b.ID, "e-673", vec); err != nil {
			t.Fatal(err)
		}
		return b.ID
	}
	var older, newer []string
	for range n {
		i := f.pairs
		f.pairs++
		vec := make([]float32, 1024)
		vec[i] = 1
		older = append(older, write(fmt.Sprintf("Schwelle %d", i), fmt.Sprintf("Die Schwelle %d liegt bei 0,98.", i), vec))
		newer = append(newer, write(fmt.Sprintf("Schwelle %d gemessen", i), fmt.Sprintf("Gemessen: Schwelle %d bei 0,98, neu 0,995.", i), vec))
	}
	if _, err := guard.RunGuardBatch(ctx, f.pool, f.reg.Snapshot(), 100, guard.Search{EfSearch: 800, ExactMaxCandidates: 400, LLMVerdict: true}); err != nil {
		t.Fatal(err)
	}
	// The older block of each pair is flagged against the newer one as well;
	// a person keeps it, so the pass judges the newer block only.
	for _, id := range older {
		if _, err := store.GuardResolve(ctx, f.pool, id, "keep", []string{"private"}); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range newer {
		if st := f.state(t, id); st.status != "needs_review" {
			t.Fatalf("fixture: block %s is %q after the guard batch, want needs_review", id, st.status)
		}
	}
	return newer
}

// gyState is what the pass left on a block.
type gyState struct {
	status          string
	judged          bool
	attempts, waits int
	deferred        string
	paused          bool // a retry pause in the future
}

func (f *gyFixture) state(t *testing.T, id string) gyState {
	t.Helper()
	var s gyState
	if err := f.pool.QueryRow(context.Background(),
		`SELECT guard_status, metadata ? 'guard_verdict',
		        COALESCE((metadata->>'guard_verdict_attempts')::int, 0), COALESCE((metadata->>'guard_verdict_waits')::int, 0),
		        COALESCE(metadata->>'guard_verdict_deferred', ''),
		        COALESCE((metadata->>'guard_verdict_retry_at')::timestamptz > now(), false)
		   FROM context_blocks WHERE id = $1::uuid`, id).
		Scan(&s.status, &s.judged, &s.attempts, &s.waits, &s.deferred, &s.paused); err != nil {
		t.Fatal(err)
	}
	return s
}

// setYield sets the cadence the pass looks for a gap at in the fallback.
func setYield(t *testing.T, d time.Duration) {
	t.Helper()
	prev := guardYieldWait
	guardYieldWait = d
	t.Cleanup(func() { guardYieldWait = prev })
}

// shortYield shortens the cadence the pass looks for a gap at.
func shortYield(t *testing.T) {
	t.Helper()
	setYield(t, 20*time.Millisecond)
}

// TestGuardVerdictPassJudgesBesideStandingDemand: interactive demand stands
// when the pass starts and ends 400 ms later. Before #673 the pass looked
// once, met the demand, and returned for its whole interval: no call, no
// verdict. Now the block gets its verdict in this pass, and its call starts
// only after the demand ended: under an enforcing dispatcher because the
// call waits at the target until the dispatcher admits background work
// again, in the fallback because the pass waits for the gap itself. Under
// the enforcing dispatcher the fallback's cadence is set to 5 s: the call
// starts within a second of the gap, so the pass did not look for the gap
// on a cadence of its own.
func TestGuardVerdictPassJudgesBesideStandingDemand(t *testing.T) {
	for _, enforcing := range []bool{true, false} {
		name := map[bool]string{true: "enforcing", false: "fallback"}[enforcing]
		t.Run(name, func(t *testing.T) {
			if enforcing {
				setYield(t, 5*time.Second)
			} else {
				shortYield(t)
			}
			f := newGYFixture(t, 1, enforcing)
			done := f.d.InteractiveArrived()
			released := make(chan time.Time, 1)
			go func() {
				time.Sleep(400 * time.Millisecond)
				at := time.Now()
				done()
				released <- at
			}()
			f.s.runGuardVerdicts(context.Background())
			end := <-released
			st := f.state(t, f.waiting[0])
			calls := f.model.arrivals()
			t.Logf("%s: calls %d, block %+v", name, len(calls), st)
			if !st.judged || len(calls) != 1 {
				t.Fatalf("the pass met interactive demand and judged nothing (calls %d, block %+v): a pass at every tick of a busy instance skips forever", len(calls), st)
			}
			if calls[0].Before(end) {
				t.Errorf("the verdict call started %v before the interactive demand ended", end.Sub(calls[0]))
			}
			if enforcing && calls[0].Sub(end) > time.Second {
				t.Errorf("the verdict call started %v after the gap opened: under an enforcing dispatcher the lease is admitted at the gap, not at the pass's next look", calls[0].Sub(end))
			}
		})
	}
}

// TestGuardVerdictPassUsesAShortGapUnderEnforcing: under an enforcing
// dispatcher demand stands for a second, drops to zero for 50 ms and stands again until
// the pass is over. The fallback's cadence is 5 s. A look of the pass's own
// misses so short a gap; the lease waiting at the target is admitted in it
// (the dispatcher wakes every target when demand drops to zero), and the
// block gets its verdict although demand stands again.
func TestGuardVerdictPassUsesAShortGapUnderEnforcing(t *testing.T) {
	setYield(t, 5*time.Second)
	f := newGYFixture(t, 1, true)
	done := f.d.InteractiveArrived()
	var again func()
	gap := make(chan time.Time, 1)
	go func() {
		time.Sleep(time.Second) // the pass's call waits at the target by then
		at := time.Now()
		done()
		time.Sleep(50 * time.Millisecond)
		again = f.d.InteractiveArrived()
		gap <- at
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	f.s.runGuardVerdicts(ctx)
	opened := <-gap
	again()
	st := f.state(t, f.waiting[0])
	calls := f.model.arrivals()
	t.Logf("calls %d, block %+v", len(calls), st)
	if !st.judged || len(calls) != 1 {
		t.Fatalf("a 50 ms gap in the demand passed without the verdict call (calls %d, block %+v)", len(calls), st)
	}
	if calls[0].Before(opened) {
		t.Errorf("the verdict call started %v before the gap", opened.Sub(calls[0]))
	}
}

// TestGuardVerdictPassYieldsBetweenBlocks: two blocks wait, no demand when
// the pass starts; while the first block's call is answered an interactive
// request comes in and stays 400 ms. The second block's call starts only
// after it left. In the fallback (no dispatcher admission) the pass looks
// for a gap before each block itself — before #673 it looked once and ran
// on through the request; under an enforcing dispatcher the call waits at
// the target (a pin of the dispatcher's part, green before as well).
func TestGuardVerdictPassYieldsBetweenBlocks(t *testing.T) {
	for _, enforcing := range []bool{false, true} {
		name := map[bool]string{true: "enforcing", false: "fallback"}[enforcing]
		t.Run(name, func(t *testing.T) {
			shortYield(t)
			f := newGYFixture(t, 2, enforcing)
			released := make(chan time.Time, 1)
			f.model.setHook(func(i int, _ *http.Request) bool {
				if i == 0 {
					done := f.d.InteractiveArrived()
					go func() {
						time.Sleep(400 * time.Millisecond)
						at := time.Now()
						done()
						released <- at
					}()
				}
				return true
			})
			f.s.runGuardVerdicts(context.Background())
			var end time.Time
			select {
			case end = <-released:
			case <-time.After(5 * time.Second):
				t.Fatal("fixture: the first call never came")
			}
			calls := f.model.arrivals()
			for _, id := range f.waiting {
				if st := f.state(t, id); !st.judged {
					t.Errorf("block %s not judged: %+v", id, st)
				}
			}
			if len(calls) != 2 {
				t.Fatalf("calls %d, want 2", len(calls))
			}
			if calls[1].Before(end) {
				t.Errorf("the second block's call started %v before the interactive request that came during the first one ended: the pass ran on through it", end.Sub(calls[1]))
			}
		})
	}
}

// gyLog keeps the scheduler's records about the verdict pass.
type gyLog struct {
	mu   sync.Mutex
	recs []slog.Record
}

func (l *gyLog) Enabled(context.Context, slog.Level) bool { return true }
func (l *gyLog) Handle(_ context.Context, r slog.Record) error {
	if strings.HasPrefix(r.Message, "scheduler: guard verdict") {
		l.mu.Lock()
		l.recs = append(l.recs, r.Clone())
		l.mu.Unlock()
	}
	return nil
}
func (l *gyLog) WithAttrs([]slog.Attr) slog.Handler { return l }
func (l *gyLog) WithGroup(string) slog.Handler      { return l }

// skipLines returns the records at info or above that report skipped
// passes, with the count each carries.
func (l *gyLog) skipLines() []int64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []int64
	for _, r := range l.recs {
		if r.Level < slog.LevelInfo {
			continue
		}
		r.Attrs(func(a slog.Attr) bool {
			if a.Key == "skipped" {
				out = append(out, a.Value.Int64())
			}
			return true
		})
	}
	return out
}

// TestGuardVerdictPassSkipsAreLoggedOncePerStretch: in the fallback, a pass
// whose interval passes without a gap in the demand is skipped. Two passes
// meet demand that stands for both of them; neither asks the model. When
// the demand is gone the third pass judges the block, and the stretch of
// two skipped passes is in the log once, at info, with its count — before
// #673 each skip was a debug line and nothing counted them.
func TestGuardVerdictPassSkipsAreLoggedOncePerStretch(t *testing.T) {
	shortYield(t)
	logs := &gyLog{}
	prevLog := slog.Default()
	slog.SetDefault(slog.New(logs))
	t.Cleanup(func() { slog.SetDefault(prevLog) })

	f := newGYFixture(t, 1, false)
	f.s.verdictInterval = 150 * time.Millisecond
	done := f.d.InteractiveArrived()
	f.s.runGuardVerdicts(context.Background())
	f.s.runGuardVerdicts(context.Background())
	if calls := f.model.arrivals(); len(calls) != 0 {
		t.Fatalf("%d verdict calls while interactive demand stood (fallback: no dispatcher admission)", len(calls))
	}
	if lines := logs.skipLines(); len(lines) != 0 {
		t.Errorf("skip lines %v while the stretch lasts, want none yet (one line per stretch, at its end)", lines)
	}
	done()
	f.s.runGuardVerdicts(context.Background())
	if st := f.state(t, f.waiting[0]); !st.judged {
		t.Fatalf("the pass after the demand did not judge the block: %+v", st)
	}
	lines := logs.skipLines()
	t.Logf("skip lines: %v", lines)
	if len(lines) != 1 || lines[0] != 2 {
		t.Errorf("skip lines %v, want one line for the stretch with skipped=2", lines)
	}
}

// TestGuardVerdictPassPreemptedCallIsNoAttempt: under an enforcing dispatcher
// with preempt_background, interactive work that has to wait for the
// target's one slot preempts the verdict call on the wire. The block comes
// with one counted attempt and one wait from earlier passes (their pause
// over). Before #673 the preempted call counted as an attempt (attempts 2,
// reason backend, a 30-minute pause): sixteen preempts used a healthy block
// up for good. Booked as a wait it would have doubled every later pause.
// Now it leaves the reason preempted and a fixed two-minute pause, no count
// — attempts 1, waits 1 — and the pass after the pause judges the block.
func TestGuardVerdictPassPreemptedCallIsNoAttempt(t *testing.T) {
	// An interactive acquire needs a principal (B8): the hook resolves the
	// demand's contexts only (demandPrincipalKey, the #661 fixture).
	dispatch.SetPrincipalHook(func(ctx context.Context) dispatch.Principal {
		p, _ := ctx.Value(demandPrincipalKey{}).(dispatch.Principal)
		return p
	})
	t.Cleanup(func() { dispatch.SetPrincipalHook(nil) })
	f := newGYFixture(t, 1, true)
	ctx := context.Background()
	if err := guard.DeferVerdict(ctx, f.pool, f.waiting[0], time.Minute, guard.VerdictDeferBackend, true); err != nil {
		t.Fatal(err)
	}
	if err := guard.DeferVerdict(ctx, f.pool, f.waiting[0], time.Minute, guard.VerdictDeferNoBackend, false); err != nil {
		t.Fatal(err)
	}
	// The pause of the earlier passes is over.
	if _, err := f.pool.Exec(ctx, `UPDATE context_blocks SET metadata = metadata - 'guard_verdict_retry_at' WHERE id = $1::uuid`, f.waiting[0]); err != nil {
		t.Fatal(err)
	}
	var demand *interactiveDemand
	preempted := make(chan bool, 1)
	f.model.setHook(func(i int, r *http.Request) bool {
		if i != 0 {
			return true
		}
		demand = startInteractiveDemand(f.d, f.model.srv.URL, 1)
		preempted <- awaitPreempts(f.d, 1)
		select {
		case <-r.Context().Done(): // the preempt ended the call
		case <-time.After(5 * time.Second):
		}
		return false
	})
	f.s.runGuardVerdicts(context.Background())
	select {
	case ok := <-preempted:
		if !ok {
			t.Fatal("fixture: no preempt within 5 s")
		}
	case <-time.After(6 * time.Second):
		t.Fatal("fixture: the verdict call never reached the model")
	}
	demand.end()
	st := f.state(t, f.waiting[0])
	t.Logf("after the preempted call: %+v", st)
	if st.attempts != 1 || st.waits != 1 || st.deferred != "preempted" {
		t.Errorf("a preempted call left attempts %d, waits %d, reason %q — want 1, 1, preempted: interactive work is no fault of the block, and a wait would double its later pauses", st.attempts, st.waits, st.deferred)
	}
	var pause float64
	if err := f.pool.QueryRow(ctx, `SELECT COALESCE(EXTRACT(EPOCH FROM ((metadata->>'guard_verdict_retry_at')::timestamptz - now())), 0)::float8
		FROM context_blocks WHERE id = $1::uuid`, f.waiting[0]).Scan(&pause); err != nil {
		t.Fatal(err)
	}
	// Fixed, never doubled: with one attempt and one wait, a doubled pause
	// from the 15-minute base would be 30 minutes.
	if pause < 90 || pause > 150 {
		t.Errorf("a preempted call paused the block %.0f s, want the fixed two minutes", pause)
	}
	// The pause ends; the next pass asks again and judges the block.
	if _, err := f.pool.Exec(ctx, `UPDATE context_blocks SET metadata = metadata - 'guard_verdict_retry_at' WHERE id = $1::uuid`, f.waiting[0]); err != nil {
		t.Fatal(err)
	}
	f.model.setHook(nil)
	f.s.runGuardVerdicts(ctx)
	if st := f.state(t, f.waiting[0]); !st.judged {
		t.Errorf("the next pass did not judge the block after its call was preempted: %+v", st)
	}
}

// TestGuardVerdictPassFinishesItsPickBesideSteadyInflow (issue #673 with
// #675): the pick holds a quarter for the deferred blocks whose pause has
// ended and answers them after the fresh ones. In the fallback the pass
// waits for a gap before each block; when that wait ended the pass at its
// interval, a pass cut after its first block left exactly that quarter out,
// and with fresh blocks flagged before every pass a due deferred block was
// never judged again. Here D was deferred once and is due; before each of
// four passes three fresh blocks are flagged (batch 4: three fresh, D last);
// while the first call of a pass is answered an interactive request comes
// and stays 400 ms, twice the pass's interval. The pass must wait for the
// gap and finish its pick: D is judged in the first pass.
func TestGuardVerdictPassFinishesItsPickBesideSteadyInflow(t *testing.T) {
	shortYield(t)
	f := newGYFixtureBatch(t, 1, false, 4)
	f.s.verdictInterval = 200 * time.Millisecond
	ctx := context.Background()
	deferred := f.waiting[0]
	if err := guard.DeferVerdict(ctx, f.pool, deferred, time.Minute, guard.VerdictDeferBackend, true); err != nil {
		t.Fatal(err)
	}
	if _, err := f.pool.Exec(ctx, `UPDATE context_blocks SET metadata = metadata - 'guard_verdict_retry_at' WHERE id = $1::uuid`, deferred); err != nil {
		t.Fatal(err)
	}
	var firstOfPass atomic.Bool
	f.model.setHook(func(int, *http.Request) bool {
		if firstOfPass.CompareAndSwap(true, false) {
			done := f.d.InteractiveArrived()
			time.AfterFunc(400*time.Millisecond, done)
		}
		return true
	})
	for round := range 4 {
		f.addWaiting(t, 3)
		firstOfPass.Store(true)
		before := len(f.model.arrivals())
		f.s.runGuardVerdicts(ctx)
		calls := len(f.model.arrivals()) - before
		st := f.state(t, deferred)
		t.Logf("round %d: %d calls, deferred block %+v", round, calls, st)
		if st.judged {
			if calls != 4 {
				t.Errorf("round %d: %d calls, want the whole pick of 4", round, calls)
			}
			return
		}
		// Let the request of a cut pass end before the next round.
		time.Sleep(450 * time.Millisecond)
	}
	t.Fatalf("four passes beside a steady inflow and one long interactive request each: the due deferred block was never judged — a pass cut by its wait for a gap leaves the pick's quarter for the deferred out")
}

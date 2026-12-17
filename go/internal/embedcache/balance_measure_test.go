package embedcache

// Measurement, not a gate (balance.md §C): throughput of a background embed
// load over one, two and three equal rows against stand-in servers with a
// known latency, the share each row serves, and the latency of interactive
// embeds that arrive during the load. Runs only with CTX_BALANCE_MEASURE=1:
//
//	CTX_BALANCE_MEASURE=1 go test -run TestMeasureEqualPriorityBalance -v ./internal/embedcache/

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/dispatch"
	"github.com/GottZ/ctx/internal/embed"
)

type measureTarget struct {
	name    string
	slots   int
	latency time.Duration
}

type measureResult struct {
	perSec      float64
	served      map[string]int
	interactive []time.Duration
}

func measureRun(t *testing.T, targets []measureTarget, distinctPriorities bool, d, every time.Duration) measureResult {
	t.Helper()
	disp := dispatch.New(nil, dispatch.DefaultSettings())
	defer disp.Close()
	pol := dispatch.Policy{Targets: map[string]dispatch.TargetPolicy{}}
	var chain []backends.Backend
	servers := map[string]*embedServer{}
	workers := 0
	for k, tg := range targets {
		srv := newEmbedServer(t, 0, http.StatusOK)
		lat := tg.latency
		srv.gate = func(string) { time.Sleep(lat) }
		servers[tg.name] = srv
		o, err := dispatch.NormalizeOrigin(srv.srv.URL)
		if err != nil {
			t.Fatal(err)
		}
		pol.Targets[o] = dispatch.TargetPolicy{Slots: tg.slots}
		prio := 50
		if distinctPriorities {
			prio = 50 - k
		}
		chain = append(chain, peerRow(tg.name, srv.srv.URL, prio))
		workers += tg.slots
	}
	disp.UpdatePolicy(pol)
	dispatch.SetPrincipalHook(func(ctx context.Context) dispatch.Principal {
		if v, _ := ctx.Value(measureKey{}).(bool); v {
			return dispatch.Principal{ApiKeyID: "measure", TenantID: "t", HomeScope: "s"}
		}
		return dispatch.Principal{}
	})
	defer dispatch.SetPrincipalHook(nil)
	bg := Admission{Admitter: disp, Class: dispatch.ClassBackground}
	ia := Admission{Admitter: disp, Class: dispatch.ClassInteractive}

	ctx, cancel := context.WithTimeout(context.Background(), d)
	defer cancel()
	var done atomic.Int64
	var wg sync.WaitGroup
	// As many background workers as the rows have slots (the parallel arm's rule).
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for ctx.Err() == nil {
				if _, _, _, _, err := EmbedChain(ctx, nil, chain, "embed", "bg", embed.PrefixDocument, nil, bg); err == nil {
					done.Add(1)
				}
			}
		}()
	}
	var mu sync.Mutex
	var lat []time.Duration
	wg.Add(1)
	go func() {
		defer wg.Done()
		if every <= 0 {
			return
		}
		tick := time.NewTicker(every)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				ictx := context.WithValue(context.Background(), measureKey{}, true)
				arrived := disp.InteractiveArrived()
				start := time.Now()
				_, _, _, _, err := EmbedChain(ictx, nil, chain, "embed", "query", embed.PrefixQuery, nil, ia)
				arrived()
				if err == nil {
					mu.Lock()
					lat = append(lat, time.Since(start))
					mu.Unlock()
				}
			}
		}
	}()
	wg.Wait()
	res := measureResult{perSec: float64(done.Load()) / d.Seconds(), served: map[string]int{}, interactive: lat}
	for name, s := range servers {
		res.served[name] = s.hits()
	}
	return res
}

type measureKey struct{}

func pct(ds []time.Duration, p int) time.Duration {
	if len(ds) == 0 {
		return 0
	}
	s := slices.Clone(ds)
	slices.Sort(s)
	return s[(len(s)*p+99)/100-1]
}

func TestMeasureEqualPriorityBalance(t *testing.T) {
	if os.Getenv("CTX_BALANCE_MEASURE") != "1" {
		t.Skip("measurement: set CTX_BALANCE_MEASURE=1")
	}
	const d = 4 * time.Second
	fast := func(n string) measureTarget { return measureTarget{n, 2, 40 * time.Millisecond} }
	cases := []struct {
		label    string
		targets  []measureTarget
		distinct bool
	}{
		{"1 Ziel (2 Plätze, 40 ms)", []measureTarget{fast("a")}, false},
		{"2 Ziele gleicher Prio", []measureTarget{fast("a"), fast("b")}, false},
		{"3 Ziele gleicher Prio", []measureTarget{fast("a"), fast("b"), fast("c")}, false},
		{"3 Ziele, c langsam (1 Platz, 120 ms)", []measureTarget{fast("a"), fast("b"), {"c", 1, 120 * time.Millisecond}}, false},
		{"3 Ziele verschiedener Prio (vorher)", []measureTarget{fast("a"), fast("b"), fast("c")}, true},
	}
	for _, every := range []time.Duration{0, 250 * time.Millisecond, 50 * time.Millisecond} {
		t.Logf("interaktive Abfrage alle %v (0 = keine)", every)
		for _, c := range cases {
			r := measureRun(t, c.targets, c.distinct, d, every)
			t.Logf("  %-40s %7.1f/s  verteilt %v  interaktiv n=%d p50=%v p95=%v max=%v", c.label, r.perSec,
				fmt.Sprint(r.served), len(r.interactive), pct(r.interactive, 50).Round(time.Millisecond),
				pct(r.interactive, 95).Round(time.Millisecond), pct(r.interactive, 100).Round(time.Millisecond))
		}
	}
}

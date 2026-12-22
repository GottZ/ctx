//go:build integration

package handler

// ctx's side of the hourly comparison is told apart by origin (#732): a row
// of the same name on another origin, and a row that moved to one within the
// hour, count there and nowhere else. Driven through the production path on
// both ends: llmlog.Record writes the calls (with the rollup's trigger), rows
// → foreignLoadTargets → kick → status row reads them.

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/dispatch"
	"github.com/GottZ/ctx/internal/llmlog"
	"github.com/GottZ/ctx/internal/testdb"
	"github.com/jackc/pgx/v5/pgxpool"
)

// flLoggedCalls writes calls through the production writer and returns the
// hour they are logged in. Rows get the database's now(): where the hour
// turned between two of them, all of them are written again.
func flLoggedCalls(t *testing.T, pool *pgxpool.Pool, calls map[*backends.Backend]int) time.Time {
	t.Helper()
	ctx := context.Background()
	for {
		if _, err := pool.Exec(ctx, `TRUNCATE context_llm_log, context_llm_usage_hourly`); err != nil {
			t.Fatal(err)
		}
		for b, n := range calls {
			for range n {
				llmlog.Record(pool, llmlog.Entry{Pipeline: "query-synthesize", Model: "m", Host: b.Host, BackendName: b.Name, Duration: 800 * time.Millisecond})
			}
			// A call that never reached the backend is no request of it.
			llmlog.Record(pool, llmlog.Entry{Pipeline: "query-synthesize", Host: b.Host, BackendName: b.Name, NoWireCall: true})
		}
		sctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		err := llmlog.Settle(sctx, pool)
		cancel()
		if err != nil {
			t.Fatal(err)
		}
		var first, last time.Time
		if err := pool.QueryRow(ctx, `SELECT min(created_at), max(created_at) FROM context_llm_log`).Scan(&first, &last); err != nil {
			t.Fatal(err)
		}
		if h := first.UTC().Truncate(time.Hour); h.Equal(last.UTC().Truncate(time.Hour)) {
			return h
		}
	}
}

func TestForeignLoadHourlyCountsPerOrigin(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	engine := func() (*flCounter, string) {
		c := &flCounter{}
		srv := httptest.NewServer(http.HandlerFunc(c.serve))
		t.Cleanup(srv.Close)
		return c, srv.URL
	}
	row := func(id, name, host, scope string, probed bool) backends.Backend {
		b := backends.Backend{ID: id, Name: name, Host: host, Scope: scope, Enabled: true}
		if probed {
			b.Metadata = map[string]any{"foreign_load_probe": "sglang"}
		}
		return b
	}
	for _, c := range []struct {
		name string
		// rows are the pool at the first boundary and from the half hour on;
		// calls what ctx logged within the hour; engineA/engineB what the two
		// engines answered.
		rows             func(a, b string) (before, after []backends.Backend)
		calls            func(a, b string) map[*backends.Backend]int
		engineA, engineB int64
		// wantCtx is ctx's side per probed engine, suspect the verdict.
		wantA, wantB       int64
		suspectA, suspectB bool
	}{
		{
			// A tenant names its row like the operator's: its calls must not
			// hide 60 foreign requests on the operator's GPU.
			name: "a row of the same name in another scope on another origin",
			rows: func(a, b string) (before, after []backends.Backend) {
				r := []backends.Backend{row("1", "engine-chat", a, backends.GlobalScope, true), row("2", "engine-chat", b, "acme", false)}
				return r, r
			},
			calls: func(a, b string) map[*backends.Backend]int {
				return map[*backends.Backend]int{{Name: "engine-chat", Host: a}: 40, {Name: "engine-chat", Host: b}: 70}
			},
			engineA: 100, wantA: 40, suspectA: true,
		},
		{
			// The row moves to the other engine within the hour: 10 calls on
			// the old one, 30 on the new one, and 25 foreign requests on each.
			name: "a row that moves to another origin",
			rows: func(a, b string) (before, after []backends.Backend) {
				keepA, keepB := row("1", "keep-a", a, backends.GlobalScope, true), row("2", "keep-b", b, backends.GlobalScope, true)
				return []backends.Backend{keepA, keepB, row("3", "mover", a, backends.GlobalScope, false)},
					[]backends.Backend{keepA, keepB, row("3", "mover", b, backends.GlobalScope, false)}
			},
			calls: func(a, b string) map[*backends.Backend]int {
				return map[*backends.Backend]int{{Name: "mover", Host: a}: 10, {Name: "mover", Host: b}: 30}
			},
			engineA: 35, engineB: 55, wantA: 10, wantB: 30, suspectA: true, suspectB: true,
		},
		{
			// What was right before stays: every row on the origin counts,
			// under any spelling of its base_url, a renamed and a deleted one
			// and a call logged without a backend name included.
			name: "every call on the origin counts",
			rows: func(a, _ string) (before, after []backends.Backend) {
				return []backends.Backend{row("1", "old-name", a, backends.GlobalScope, true), row("2", "gone", a+"/", backends.GlobalScope, false)},
					[]backends.Backend{row("1", "new-name", a, backends.GlobalScope, true)}
			},
			calls: func(a, _ string) map[*backends.Backend]int {
				return map[*backends.Backend]int{{Name: "old-name", Host: a}: 5, {Name: "new-name", Host: a}: 6, {Name: "gone", Host: a + "/"}: 7, {Host: a}: 8}
			},
			engineA: 26, wantA: 26,
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			engA, a := engine()
			engB, b := engine()
			hour := flLoggedCalls(t, pool, c.calls(a, b))
			before, after := c.rows(a, b)

			var clock time.Time
			d := newForeignLoadDetector(pool, nil)
			d.logger = slog.New(slog.DiscardHandler)
			d.now = func() time.Time { return clock }
			set := foreignLoadSettings{timeout: 5 * time.Second, hysteresis: 2, minAbs: 5, minRatio: 0.01, grace: 7 * time.Second}
			tick := func(at time.Duration, rows []backends.Backend, respA, respB int64) {
				t.Helper()
				clock = hour.Add(at)
				engA.set(respA, 0)
				engB.set(respB, 0)
				d.kick(context.Background(), foreignLoadTargets(rows, nil), set)
				for deadline := time.Now().Add(20 * time.Second); d.inflight.Load(); time.Sleep(time.Millisecond) {
					if time.Now().After(deadline) {
						t.Fatal("the round did not end")
					}
				}
			}
			tick(time.Second, before, 1000, 5000)
			tick(30*time.Minute, after, 1000, 5000)
			tick(time.Hour+time.Second, after, 1000+c.engineA, 5000+c.engineB)
			tick(time.Hour+10*time.Second, after, 1000+c.engineA, 5000+c.engineB)

			raw, err := json.Marshal(d.section())
			if err != nil {
				t.Fatal(err)
			}
			var rows []struct {
				Target          string           `json:"target"`
				SuspectedHourly bool             `json:"suspected_hourly"`
				Hourly          *foreignLoadHour `json:"hourly"`
			}
			if err := json.Unmarshal(raw, &rows); err != nil {
				t.Fatal(err)
			}
			originA, _ := dispatch.NormalizeOrigin(a)
			for _, r := range rows {
				engineN, want, suspect := c.engineB, c.wantB, c.suspectB
				if r.Target == originA {
					engineN, want, suspect = c.engineA, c.wantA, c.suspectA
				}
				if r.Hourly == nil {
					t.Fatalf("%s: no hour evaluated: %s", r.Target, raw)
				}
				if r.Hourly.EngineRequests != engineN || r.Hourly.CtxRequests != want || r.SuspectedHourly != suspect {
					t.Errorf("%s: engine %d ctx %d suspected %v, want %d %d %v", r.Target,
						r.Hourly.EngineRequests, r.Hourly.CtxRequests, r.SuspectedHourly, engineN, want, suspect)
				}
			}
		})
	}
}

//go:build integration

// Issue #754, the embed cache: an embed through a chain the pool built before
// a coupled topology change (a host or protocol of an embed row, an embed row
// a profile ejects) can answer after the flush that change triggers. Its row
// must not stay in context_embed_cache when the host that made it no longer
// feeds the cache, and must stay when it still does.
//
//	go test -tags=integration ./internal/embedcache/ -run TestEmbedCacheWriteAfterACoupledChange -count=1 -v
package embedcache_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/dispatch"
	"github.com/GottZ/ctx/internal/embed"
	"github.com/GottZ/ctx/internal/embedcache"
	"github.com/GottZ/ctx/internal/testdb"
)

func TestEmbedCacheWriteAfterACoupledChange_Integration(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	db := testdb.SetupTestDB(t)
	ctx := context.Background()

	d := dispatch.New(nil, dispatch.DefaultSettings())
	t.Cleanup(d.Close)
	dispatch.SetPrincipalHook(func(context.Context) dispatch.Principal {
		return dispatch.Principal{ApiKeyID: "k1", TenantID: "t1", HomeScope: "s"}
	})
	t.Cleanup(func() { dispatch.SetPrincipalHook(nil) })
	adm := embedcache.Admission{Admitter: d, Class: dispatch.ClassInteractive}

	// host answers every embed with a vector whose even components (phase 1)
	// or odd components (phase 0) are set, so the two hosts' vectors tell
	// apart at component 0; its first call signals enter and waits for
	// release when held.
	host := func(phase int, held bool) (url string, enter, release chan struct{}, calls *atomic.Int32) {
		enter, release, calls = make(chan struct{}), make(chan struct{}), new(atomic.Int32)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			if calls.Add(1) == 1 && held {
				close(enter)
				<-release
			}
			raw := make([]float64, embed.TargetDims)
			for i := range raw {
				raw[i] = float64(((i + phase) % 2) * 2)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"embeddings": [][]float64{raw}})
		}))
		t.Cleanup(srv.Close)
		return srv.URL, enter, release, calls
	}
	const model = "m-coupled"
	row := func(id, url string, prio int) backends.Backend {
		return backends.Backend{
			ID: id, Name: id, Host: url, Scope: backends.GlobalScope, Priority: prio, Enabled: true,
			Trust: backends.TrustFull, Roles: []string{backends.RoleEmbed},
			ModelMap: map[string]backends.ModelSpec{"default": {Model: model}},
		}
	}

	for _, tc := range []struct {
		name string
		// change publishes the topology after the change; old is the row the
		// held embed runs on, other the row of a second host.
		change func(p *backends.Pool, old, other backends.Backend)
		stays  bool
		// atWrite lands the change and its flush after the embed answered,
		// right before its cache write, instead of during the wire call.
		atWrite bool
		// callerGone ends the caller's context once the write committed,
		// before the row's check: the client went away at that moment.
		callerGone bool
	}{
		{"host_replaced", func(p *backends.Pool, _, other backends.Backend) {
			p.SeedSnapshotForTest([]backends.Backend{other})
		}, false, false, false},
		{"host_ejected_by_a_profile", func(p *backends.Pool, old, other backends.Backend) {
			p.SeedSnapshotDisabledByForTest([]backends.Backend{old, other}, map[string]string{old.ID: "eject"})
		}, false, false, false},
		{"host_stays_beside_a_new_one", func(p *backends.Pool, old, other backends.Backend) {
			p.SeedSnapshotForTest([]backends.Backend{old, other})
		}, true, false, false},
		// The change lands between the answer and the write: a check of the
		// topology before the write would still see the old one.
		{"host_replaced_right_before_the_write", func(p *backends.Pool, _, other backends.Backend) {
			p.SeedSnapshotForTest([]backends.Backend{other})
		}, false, true, false},
		{"host_replaced_and_the_caller_gone_after_the_write", func(p *backends.Pool, _, other backends.Backend) {
			p.SeedSnapshotForTest([]backends.Backend{other})
		}, false, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			text := "a question embedded across a topology change: " + tc.name
			key := embedcache.HashKey(embed.PrefixQuery, embed.PrefixQuery.Builtin(), text)
			oldURL, enter, release, _ := host(0, true)   // component 0 is 0
			otherURL, _, _, otherCalls := host(1, false) // component 0 is set
			old, other := row("old-"+tc.name, oldURL, 20), row("other-"+tc.name, otherURL, 10)

			// Every check of an answering row must find the row written
			// already: a check before the write's commit would see the old
			// topology and let the write land after the flush.
			var checks, beforeWrite atomic.Int32
			callCtx, cancelCall := context.WithCancel(ctx)
			defer cancelCall()
			t.Cleanup(embedcache.SetFeedCheckForTest(func(b *backends.Backend) bool {
				if tc.callerGone {
					cancelCall()
				}
				checks.Add(1)
				if _, hit, err := embedcache.PeekByHash(ctx, db, key, model); err != nil || !hit {
					beforeWrite.Add(1)
				}
				return b.FeedsEmbedCacheNow()
			}))

			p := backends.NewPool(nil, nil)
			p.SeedSnapshotForTest([]backends.Backend{old})
			chain, err := p.Chain(backends.RoleEmbed, backends.SensPublic, backends.GlobalScope)
			if err != nil || len(chain) != 1 {
				t.Fatalf("premise: a chain of the old row; got %d rows, err %v", len(chain), err)
			}
			type answer struct {
				vec []float32
				err error
			}
			done := make(chan answer, 1)
			go func() {
				vec, _, _, _, err := embedcache.EmbedChain(callCtx, db, chain, backends.RoleEmbed, text, embed.PrefixQuery, nil, adm)
				done <- answer{vec, err}
			}()
			changeAndFlush := func() {
				tc.change(p, old, other)
				if _, err := embedcache.Flush(ctx, db); err != nil { // the listener's flush after the reload
					t.Errorf("flush: %v", err)
				}
			}
			if tc.atWrite {
				var once sync.Once
				t.Cleanup(embedcache.SetCacheWriteHookForTest(func() { once.Do(changeAndFlush) }))
				close(release)
			} else {
				<-enter // the embed is on the wire to the old host
				changeAndFlush()
				close(release)
			}
			if a := <-done; a.err != nil || len(a.vec) == 0 || a.vec[0] != 0 {
				t.Fatalf("premise: the held embed answers with the old host's vector; err %v", a.err)
			}

			if checks.Load() == 0 || beforeWrite.Load() != 0 {
				t.Errorf("checks of the answering row: %d, %d of them before the row was written; want at least one, all after the write", checks.Load(), beforeWrite.Load())
			}
			vec, hit, err := embedcache.PeekByHash(ctx, db, key, model)
			if err != nil {
				t.Fatalf("peek: %v", err)
			}
			if tc.stays {
				if !hit || vec[0] != 0 {
					t.Errorf("the row of a host that still feeds the cache is gone (hit=%v)", hit)
				}
				return
			}
			if hit {
				t.Errorf("the old host's vector (component 0 = %v) is cached after the flush of a change that took the host out of the topology", vec[0])
			}
			after, err := p.Chain(backends.RoleEmbed, backends.SensPublic, backends.GlobalScope)
			if err != nil {
				t.Fatalf("chain after the change: %v", err)
			}
			got, _, _, wired, err := embedcache.EmbedChain(ctx, db, after, backends.RoleEmbed, text, embed.PrefixQuery, nil, adm)
			if err != nil {
				t.Fatalf("embed after the change: %v", err)
			}
			if !wired || otherCalls.Load() != 1 || got[0] == 0 {
				t.Errorf("the embed after the change was answered from the old host's row (wired=%v, other host calls=%d)", wired, otherCalls.Load())
			}
		})
	}
}

//go:build integration

package handler

import (
	"context"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/llmusage"
	"github.com/GottZ/ctx/internal/testdb"
)

// TestStatusColdStartOutlivesTheCallerThatStartedIt: the caller that starts
// the first snapshot leaves while it is read. The snapshot the callers after
// it are served is a whole one: cut off, its sections were missing and it was
// served, as degraded, until the next refresh.
func TestStatusColdStartOutlivesTheCallerThatStartedIt(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupTestDB(t)
	c := NewStatusCollector(pool, backends.NewPool(nil, nil), fakeDreamMode{}, config.NewStore(&config.Config{}), nil, nil)
	release := lockedTx(t, pool, `LOCK TABLE context_embed_migrations IN ACCESS EXCLUSIVE MODE`)
	first, leave := context.WithCancel(context.Background())
	left := make(chan struct{})
	go func() { defer close(left); c.Snapshot(first) }()
	waitLockWaiters(t, pool, 1)
	leave()
	recvWithin(t, left, "the caller that left")
	release()
	c.Snapshot(context.Background())
	if snap := c.cache.Load(); snap == nil || snap.degraded || snap.lastGoodAt.IsZero() {
		t.Errorf("the caller after it is served %+v, want a snapshot whose reads were all answered", snap)
	}
}

// TestGenerationWaitEndsWithTheCaller: a request that waits for a generation
// another request builds stops waiting when its own context ends, for the
// rollup of GET /api/usage/consumers and the gateway counts of
// GET /api/status.
func TestGenerationWaitEndsWithTheCaller(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupTestDB(t)
	f := seedUsageFixture(t, pool)
	usage := NewUsageHandler(pool, nil, nil)
	status := NewStatusCollector(pool, backends.NewPool(nil, nil), fakeDreamMode{}, config.NewStore(&config.Config{}), nil, nil)
	feed := &GatewayFeed{Split: func(time.Time) ([]llmusage.SplitRow, error) { return nil, nil }}
	for _, tc := range []struct {
		name, table string
		generation  func(context.Context) bool // reports whether it got one
	}{
		{"usage consumers", "context_llm_usage_hourly", func(ctx context.Context) bool {
			g, err := usage.generation(ctx, f.tenantA, []string{f.a1, f.a2})
			return g != nil && err == nil
		}},
		{"gateway counts", "context_model_consumers", func(ctx context.Context) bool {
			return status.gatewayGenNow(ctx, feed) != nil
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			release := lockedTx(t, pool, `LOCK TABLE `+tc.table+` IN ACCESS EXCLUSIVE MODE`)
			building, waited := make(chan bool, 1), make(chan bool, 1)
			go func() { building <- tc.generation(context.Background()) }()
			waitLockWaiters(t, pool, 1)
			short, cancel := context.WithTimeout(context.Background(), shortAnswer)
			defer cancel()
			go func() { waited <- tc.generation(short) }()
			select {
			case got := <-waited:
				if got {
					t.Error("the caller that ended got a generation nobody has built")
				}
			case <-time.After(answerEndBound):
				t.Errorf("still waiting %v after its context ended", answerEndBound-shortAnswer)
			}
			release()
			if !recvWithin(t, building, "the caller that builds") {
				t.Error("the caller that builds got no generation")
			}
		})
	}
}

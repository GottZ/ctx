//go:build integration

package events

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/settings"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// TestListenerWriteBudgetReachesTheTenantsOtherScopes (issue #597): the
// generation of every scope of a tenant holds the tenant's strictest
// query.rate_limit_write, so a write of the key at one of them, or its removal,
// has to reach the cached generations of the others on every instance. The
// handler gets the notification the row's trigger sent; the store is the one
// of an instance that did not write the row. A write of another key drops the
// written scope's generation alone, as before.
//
//	go test -tags=integration ./internal/events/ -run TestListenerWriteBudget -count=1 -v
func TestListenerWriteBudgetReachesTheTenantsOtherScopes(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	base := envBaseConfig(t)
	tn, err := store.CreateTenant(ctx, pool, "lwb", "lwb")
	if err != nil {
		t.Fatal(err)
	}
	const main, group = "lwb:main", "lwb:c1"
	for _, s := range []string{main, group} {
		if _, err := pool.Exec(ctx, `INSERT INTO context_tenant_scopes (scope, tenant_id) VALUES ($1, $2::uuid) ON CONFLICT DO NOTHING`, s, tn.ID); err != nil {
			t.Fatal(err)
		}
	}
	st := config.NewStore(base)
	st.SetOverlay(settings.TenantOverlay(pool))
	h := NewSettingsWriteHandler(pool, st, nil, nil)

	lc, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer lc.Release()
	if _, err := lc.Exec(ctx, "LISTEN "+channelSettingsWrite); err != nil {
		t.Fatal(err)
	}
	// write runs stmt and hands the notification it sent to the listener.
	write := func(stmt string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, stmt, args...); err != nil {
			t.Fatal(err)
		}
		wctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		n, err := lc.Conn().WaitForNotification(wctx)
		if err != nil {
			t.Fatalf("no notification for %s: %v", stmt, err)
		}
		if err := h.HandleNotification(ctx, &pgconn.Notification{Channel: channelSettingsWrite, Payload: n.Payload}, nil); err != nil {
			t.Fatal(err)
		}
	}
	budgets := func(what string, wantMain, wantGroup int) {
		t.Helper()
		if m, g := st.SnapshotForTenant(ctx, main).Query.RateLimitWrite, st.SnapshotForTenant(ctx, group).Query.RateLimitWrite; m != wantMain || g != wantGroup {
			t.Errorf("%s: budget %d at %s and %d at %s, want %d and %d", what, m, main, g, group, wantMain, wantGroup)
		}
	}
	const upsert = `INSERT INTO context_settings (key, scope, value) VALUES ($1, $2, $3) ON CONFLICT (key, scope) DO UPDATE SET value = EXCLUDED.value`

	budgets("no row", 100, 100)
	write(upsert, settings.WriteBudgetKey, main, json.RawMessage(`40`))
	budgets("lowered at the owner's scope", 40, 40)
	write(upsert, settings.WriteBudgetKey, main, json.RawMessage(`60`))
	budgets("changed", 60, 60)
	write(`DELETE FROM context_settings WHERE key = $1 AND scope = $2`, settings.WriteBudgetKey, main)
	budgets("removed", 100, 100)

	kept := st.SnapshotForTenant(ctx, group)
	write(upsert, "query.score_threshold", main, json.RawMessage(`0.5`))
	if st.SnapshotForTenant(ctx, group) != kept {
		t.Error("a write of another key dropped the generation of a scope it does not reach")
	}
}

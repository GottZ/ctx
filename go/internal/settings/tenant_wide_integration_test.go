//go:build integration

package settings

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// twGenerations answers the generation a scope is given, and the fallback to
// base for every other one.
type twGenerations struct {
	base *config.Config
	at   map[string]*config.Config
}

func (g twGenerations) SnapshotForTenantResolved(_ context.Context, scope string) (*config.Config, bool) {
	if c, ok := g.at[scope]; ok {
		return c, true
	}
	return g.base, false
}

// TestReadTenantViewFollowsTheFold: the settings API's view of a floor agrees
// with the fold that applies it where a row reads well and its generation does
// not hold it. A generation that refused the row (all rows withdrawn, issue
// #758) stops the tenant's sends: the row is named as unread, and no value of
// it is shown. A generation that did not build leaves nothing to show. The
// values are checked over the API
// (handler.TestTenantWideRowIsNamedAndLifted).
//
//	go test -tags=integration ./internal/settings/ -run TestReadTenantView -count=1 -v
func TestReadTenantViewFollowsTheFold(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	resetEnv(t)
	base, _ := envBuild(t)
	made, err := store.CreateTenant(ctx, pool, "tw-a", "tw-a")
	if err != nil {
		t.Fatal(err)
	}
	const home, side = "tw-a:main", "tw-a:side"
	for _, s := range []string{home, side} {
		if _, err := pool.Exec(ctx, `INSERT INTO context_tenant_scopes (scope, tenant_id) VALUES ($1, $2::uuid) ON CONFLICT DO NOTHING`, s, made.ID); err != nil {
			t.Fatal(err)
		}
	}
	upsertScopeIT(t, pool, AuditMinKey, side, `"credentials"`)
	view := func(gens Generations) (TenantView, error) {
		return ReadTenantView(ctx, pool, gens, base, AuditMinKey, made.ID, home)
	}

	refused, _ := config.Build([]config.Override{{Key: AuditMinKey, Refused: true}}, nil)
	stopped := twGenerations{base: base, at: map[string]*config.Config{side: refused}}
	if _, err := OwnerAuditMin(ctx, pool, stopped, backends.SensInternal, home); !errors.Is(err, ErrOwnerConfigFallback) {
		t.Fatalf("premise: the fold over a generation that refused the row answers %v", err)
	}
	if v, err := view(stopped); err != nil || !slices.Equal(v.Unread, []string{side}) || v.Rows != nil || v.Config != base {
		t.Errorf("a generation that refused the row: %+v %v, want it unread and the scope's own value", v, err)
	}
	if v, err := view(twGenerations{base: base}); !errors.Is(err, ErrOwnerConfigFallback) {
		t.Errorf("a generation that did not build: %+v %v, want ErrOwnerConfigFallback", v, err)
	}

	t.Setenv(EnvDisable, "1") // the override layer off: no row is read
	if v, err := ReadTenantView(ctx, nil, stopped, base, AuditMinKey, made.ID, home); err != nil || v.Config != base || v.Rows != nil || v.Unread != nil {
		t.Errorf("with %s: %+v %v, want base's value", EnvDisable, v, err)
	}
}

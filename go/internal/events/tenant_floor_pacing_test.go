package events

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/config"
)

// TestBackfillArmHoldsATenantWhoseFloorCannotBeRead (issue #750): a tenant
// whose floor cannot be read sends nothing on its turn and is held for one
// interval, as a tenant whose backend failed; the arm does not take its
// error wait for it, so the other tenants are served at once.
//
// RED without the hold: the turn answers backfillArmErrorWait and records
// nothing, and the tenant is due again on the next turn.
func TestBackfillArmHoldsATenantWhoseFloorCannotBeRead(t *testing.T) {
	ctx := context.Background()
	s := NewScheduler(deadPool(t), config.NewStore(captureTestConfig(t, 12)), backends.NewPool(nil, nil), StartupConfig{})
	asked := 0
	s.tenantFloorFn = func(context.Context, *config.Config, backgroundTenant) (config.ScopeFloor, error) {
		asked++
		return nil, fmt.Errorf("%w: probe", errTenantFloor)
	}
	bt := backgroundTenant{scope: "tenant-a", owned: []string{"tenant-a"}, id: "a"}
	s.backgroundTenantsFn = func(context.Context) []backgroundTenant { return []backgroundTenant{bt} }
	pace := newBackfillArmPace()
	const iv = time.Minute

	if wait := s.backfillArmTurn(ctx, pace, iv); wait != 0 {
		t.Fatalf("turn of a tenant whose floor cannot be read waits %s, want 0 (the other tenants go on)", wait)
	}
	if asked != 1 {
		t.Fatalf("the floor was asked for %d times, want 1", asked)
	}
	if h, ok := pace.held[bt.scope]; !ok || !h.failed {
		t.Fatalf("hold of the tenant = %+v, %v; want a failed hold for one interval", h, ok)
	}
	if wait := s.backfillArmTurn(ctx, pace, iv); wait <= 0 || asked != 1 {
		t.Fatalf("next turn: wait %s, floor asked %d times; want a wait and no second try within the interval", wait, asked)
	}
}

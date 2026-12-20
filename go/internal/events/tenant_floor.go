package events

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/dream"
	"github.com/GottZ/ctx/internal/settings"
	"github.com/GottZ/ctx/internal/store"
)

// errTenantFloor marks a background run of a tenant that sends nothing: the
// floor of the tenant's rows could not be read (issue #750).
var errTenantFloor = errors.New("scheduler: the tenant's sensitivity floor could not be read")

// tenantFloor is the scope floor the background applies for the iterated
// tenant bt (issue #750): the floor of its configuration (cfg, the iterated
// generation, as before) raised by the floor of every row the tenant keeps on
// pool.scope_sensitivity_floor at one of its scopes. A tenant admin writes at
// its key's home scope, which need not be the scope the background resolves
// the tenant's configuration under (its first owned scope, _global for the
// default tenant): read from the configuration alone, such a row held on the
// query path and nowhere in the background.
//
// It is the owner fold of the query path (settings.OwnerFloor), one rule for
// both: over bt.owned, the scopes the background's picks of the tenant are
// bound to; for the tenant-less pass (owned nil), whose picks reach every
// scope, over every scope (settings.OwnerFloorEveryScope). It only raises:
// cfg's floor stays in the fold. The cost is one statement
// (store.ScopeOwnerConfigs over the tenant's scopes) and config.Store's
// cached generations, one per scope of the tenant that holds a row.
//
// A generation of a row that does not build, a configuration with a row of
// its own that falls back to the base, a generation on which a floor row did
// not take effect (settings.RefusedRow, issue #758; the fold reads cfg's own
// generation when it has a row, the base when it inherits), or a failed
// statement is an error wrapping errTenantFloor: the caller sends nothing for
// this tenant in this round, and never sends on the lower floor of cfg alone.
// cfg's floor holds the _global floor as its lower bound (config.MergeMax,
// issue #750), and so does the fold.
func (s *Scheduler) tenantFloor(ctx context.Context, cfg *config.Config, bt backgroundTenant) (config.ScopeFloor, error) {
	var f config.ScopeFloor
	var err error
	if bt.owned == nil {
		f, err = settings.OwnerFloorEveryScope(ctx, s.pool, s.cfg, cfg.Pool.ScopeSensitivityFloor)
	} else {
		f, err = settings.OwnerFloor(ctx, s.pool, s.cfg, cfg.Pool.ScopeSensitivityFloor, bt.owned)
	}
	if err != nil {
		return nil, fmt.Errorf("%w (tenant scope %s): %w", errTenantFloor, bt.scope, err)
	}
	return f, nil
}

// tenantRouter is newRouter for the iterated tenant bt with the floor of
// tenantFloor (tenantFloorFn) and the scopes it names (Router.FloorScopes):
// the router of the embed arm, of the dream loop (its inline backfill and its
// cycle), of the guard verdicts and of the daily report. An error is
// tenantFloor's; the caller skips the tenant for this round.
func (s *Scheduler) tenantRouter(ctx context.Context, cfg *config.Config, bt backgroundTenant) (*dream.Router, error) {
	f, err := s.tenantFloorFn(ctx, cfg, bt)
	if err != nil {
		return nil, err
	}
	r := s.newRouter(cfg, bt.scope)
	r.Floor = f.Apply
	if bt.owned == nil {
		// Only the pick that reaches every scope reads them (backfillClasses);
		// a bound pick leaves a lifted scope out by its owned list.
		r.FloorScopes = slices.Sorted(maps.Keys(f))
	}
	return r, nil
}

// migrationFloorFn raises a migration cycle's router to the floor its sends
// take (embedMigrationCycle).
type migrationFloorFn func(ctx context.Context, router *dream.Router, cfg *config.Config) error

// migrationFloor is the floor of the re-embed migration (issue #750): the
// migration is no per-tenant iteration, its rounds pick the blocks of every
// scope and its space check embeds an anchor block of any scope, so its
// router takes the fold over every scope (tenantFloor for the tenant-less
// pass: cfg's floor raised by the floor of every row of every tenant). An
// error wraps errTenantFloor; the cycle then sends nothing.
func (s *Scheduler) migrationFloor(ctx context.Context, router *dream.Router, cfg *config.Config) error {
	f, err := s.tenantFloorFn(ctx, cfg, backgroundTenant{scope: store.GlobalScope})
	if err != nil {
		return err
	}
	router.Floor = f.Apply
	return nil
}

// dreamRouter is the dream loop's router for the iterated tenant bt
// (tenantRouter), for its inline backfill and its cycle. When the tenant's
// floor cannot be read it says so, takes the idle wait and answers false: the
// tenant's round sends nothing, no backfill, no pick, no call on a lower
// floor.
func (s *Scheduler) dreamRouter(ctx context.Context, cfg *config.Config, bt backgroundTenant) (*dream.Router, bool) {
	r, err := s.tenantRouter(ctx, cfg, bt)
	if err != nil {
		if ctx.Err() == nil {
			slog.Error("scheduler: dream round of a tenant skipped, its sensitivity floor could not be read", "tenant_scope", bt.scope, "error", err)
		}
		waitDreamIdle(ctx, cfg)
		return nil, false
	}
	return r, true
}

// tenantAuditMin is the floor of the audit verdict for the blocks of scope,
// the scope the iterated tenant's audit drains: cfg's
// pool.llm_audit_min_sensitivity raised by the value of every row the tenant
// that owns scope keeps on that key (settings.OwnerAuditMin, the rule of
// tenantFloor for this key), and by the base's value, the lower bound (issue
// #750). An error wraps errTenantFloor; the audit then skips the tenant for
// this run. That includes a row on the key that did not take effect in cfg
// (issue #758): OwnerAuditMin reads the base and the owner's generations,
// not cfg itself (for a scope no tenant owns — the unbounded pass drains
// scheduler.home_scope, which need not be owned — it reads no owner), so cfg
// is checked here.
func (s *Scheduler) tenantAuditMin(ctx context.Context, cfg *config.Config, scope string) (backends.Sensitivity, error) {
	if err := settings.RefusedRow(cfg, scope, settings.AuditMinKey); err != nil {
		return "", fmt.Errorf("%w (audit scope %s): %w", errTenantFloor, scope, err)
	}
	l, err := settings.OwnerAuditMin(ctx, s.pool, s.cfg, cfg.Pool.LLMAuditMinSensitivity, scope)
	if err != nil {
		return "", fmt.Errorf("%w (audit scope %s): %w", errTenantFloor, scope, err)
	}
	return l, nil
}

package settings

// The build of a tenant generation (issue #750: the _global floor is a lower
// bound) and the record of a row that did not take effect (issue #758), at
// the settings layer: toOverrides passes every row of the floor key, and a
// row it reads and cannot use; the owner fold refuses a generation that
// records one.

import (
	"context"
	"errors"
	"testing"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/store"
)

func buildTenant(t *testing.T, rows ...store.SettingOverride) *config.Config {
	t.Helper()
	cfg, issues := buildWith(rows, nil, []string{store.GlobalScope, testTenant})
	if config.HasErrors(issues) {
		t.Fatalf("issues: %v", issues)
	}
	return cfg
}

// TestTenantGenerationKeepsTheGlobalFloor: a tenant row on the floor key that
// names a scope lower than _global, or leaves it out, keeps the _global level
// for that scope; it raises what it names higher. RED before: the tenant row
// replaced the _global map.
func TestTenantGenerationKeepsTheGlobalFloor(t *testing.T) {
	resetEnv(t)
	cfg := buildTenant(t,
		row(ScopeFloorKey, `"{\"a\":\"internal\",\"b\":\"personal\",\"c\":\"public\"}"`),
		tenantRow(ScopeFloorKey, testTenant, `"{\"a\":\"public\",\"c\":\"credentials\"}"`),
	)
	f := cfg.Pool.ScopeSensitivityFloor
	if f["a"] != backends.SensInternal || f["b"] != backends.SensPersonal || f["c"] != backends.SensCredentials {
		t.Errorf("floor = %v, want a internal (not lowered), b personal (not dropped), c credentials (raised)", f)
	}
	if cfg.Source(ScopeFloorKey) != config.SourceTenant || cfg.RowRefused(ScopeFloorKey) {
		t.Errorf("source %q refused %v, want tenant, false", cfg.Source(ScopeFloorKey), cfg.RowRefused(ScopeFloorKey))
	}
	// The three scalar sensitivity keys (issue #750, after #762): a tenant row
	// below the _global row, or without one below the default, keeps that
	// level; one above raises it. RED before: the tenant row replaced it.
	cfg = buildTenant(t,
		row(AuditMinKey, `"personal"`),
		tenantRow(AuditMinKey, testTenant, `"internal"`),
		tenantRow("pool.default_query_sensitivity", testTenant, `"public"`),
		row("pool.default_block_sensitivity", `"internal"`),
		tenantRow("pool.default_block_sensitivity", testTenant, `"personal"`),
	)
	if p := cfg.Pool; p.LLMAuditMinSensitivity != backends.SensPersonal ||
		p.DefaultQuerySensitivity != backends.SensPersonal || p.DefaultBlockSensitivity != backends.SensPersonal {
		t.Errorf("audit min %s, default query %s, default block %s; want personal (the _global row), personal (the default), personal (raised)",
			p.LLMAuditMinSensitivity, p.DefaultQuerySensitivity, p.DefaultBlockSensitivity)
	}
}

// TestRowThatDidNotTakeEffectIsRecorded: a row the build reads and cannot use
// is recorded on the generation (config.Config.RowRefused), whether its value
// is not a scalar or names an unknown level, at the tenant's scope or at
// _global. On a merge:"max" key every row is read: a _global row a readable
// tenant row would have shadowed before (B6 of the check of #762) is recorded.
// RED before: nothing recorded it.
func TestRowThatDidNotTakeEffectIsRecorded(t *testing.T) {
	resetEnv(t)
	for _, c := range []struct {
		name    string
		key     string
		rows    []store.SettingOverride
		refused bool
	}{
		{"floor_tenant_unknown_level", ScopeFloorKey, []store.SettingOverride{
			row(ScopeFloorKey, `"{\"a\":\"internal\"}"`),
			tenantRow(ScopeFloorKey, testTenant, `"{\"a\":\"bogus\"}"`)}, true},
		{"floor_tenant_not_a_scalar", ScopeFloorKey, []store.SettingOverride{
			tenantRow(ScopeFloorKey, testTenant, `{"a":"internal"}`)}, true},
		{"floor_global_unknown_level", ScopeFloorKey, []store.SettingOverride{
			row(ScopeFloorKey, `"{\"a\":\"bogus\"}"`),
			tenantRow(ScopeFloorKey, testTenant, `"{\"b\":\"internal\"}"`)}, true},
		{"audit_tenant_not_a_scalar_falls_to_global", AuditMinKey, []store.SettingOverride{
			row(AuditMinKey, `"internal"`),
			tenantRow(AuditMinKey, testTenant, `{"x":1}`)}, true},
		{"audit_tenant_unknown_level", AuditMinKey, []store.SettingOverride{
			tenantRow(AuditMinKey, testTenant, `"bogus"`)}, true},
		{"audit_global_not_a_scalar_beside_a_tenant_row", AuditMinKey, []store.SettingOverride{
			row(AuditMinKey, `{"x":1}`),
			tenantRow(AuditMinKey, testTenant, `"personal"`)}, true},
		{"default_global_unknown_level_beside_a_tenant_row", "pool.default_query_sensitivity", []store.SettingOverride{
			row("pool.default_query_sensitivity", `"bogus"`),
			tenantRow("pool.default_query_sensitivity", testTenant, `"internal"`)}, true},
		{"readable", ScopeFloorKey, []store.SettingOverride{
			row(ScopeFloorKey, `"{\"a\":\"internal\"}"`),
			tenantRow(ScopeFloorKey, testTenant, `"{\"a\":\"personal\"}"`)}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			cfg, _ := buildWith(c.rows, nil, []string{store.GlobalScope, testTenant})
			if cfg.RowRefused(c.key) != c.refused {
				t.Errorf("RowRefused(%s) = %v, want %v", c.key, cfg.RowRefused(c.key), c.refused)
			}
		})
	}
}

// TestGlobalSensitivityBesideTheTenantsRow: the build of a tenant's generation
// from the rows keeps the _global value of a sensitivity key apart from what the
// tenant's row makes of it, also where that row holds no scalar.
func TestGlobalSensitivityBesideTheTenantsRow(t *testing.T) {
	resetEnv(t)
	const key = "pool.default_query_sensitivity"
	for _, c := range []struct {
		name string
		rows []store.SettingOverride
		want backends.Sensitivity
	}{
		{"tenant_above", []store.SettingOverride{row(key, `"internal"`), tenantRow(key, testTenant, `"credentials"`)}, backends.SensInternal},
		{"tenant_not_a_scalar", []store.SettingOverride{row(key, `"internal"`), tenantRow(key, testTenant, `{"x":1}`)}, backends.SensInternal},
		{"tenant_not_a_scalar_no_global_row", []store.SettingOverride{tenantRow(key, testTenant, `{"x":1}`)}, backends.SensPersonal},
		{"global_not_a_scalar", []store.SettingOverride{row(key, `{"x":1}`), tenantRow(key, testTenant, `"internal"`)}, backends.SensCredentials},
		{"global_null", []store.SettingOverride{row(key, `null`), tenantRow(key, testTenant, `"internal"`)}, backends.SensCredentials},
	} {
		t.Run(c.name, func(t *testing.T) {
			cfg, _ := buildWith(c.rows, nil, []string{store.GlobalScope, testTenant})
			if got := cfg.GlobalSensitivity(key); got != c.want || cfg.Pool.DefaultQuerySensitivity != backends.SensCredentials {
				t.Errorf("at _global %q, value %q; want %q, credentials", got, cfg.Pool.DefaultQuerySensitivity, c.want)
			}
		})
	}
}

// TestOwnerFoldRefusesAGenerationWithARefusedRow: the fold reads a
// generation that builds while a row on its key did not take effect, at an
// owner's configuration or at the base, as ErrOwnerConfigFallback, never as
// the floor it holds. RED before: the fold took it.
func TestOwnerFoldRefusesAGenerationWithARefusedRow(t *testing.T) {
	resetEnv(t)
	ctx := context.Background()
	refused, _ := config.Build([]config.Override{{Key: ScopeFloorKey, Value: `{"acme":"bogus"}`}}, nil)
	readable, _ := config.Build([]config.Override{{Key: ScopeFloorKey, Value: `{"acme":"internal"}`}}, nil)
	if !refused.RowRefused(ScopeFloorKey) || readable.RowRefused(ScopeFloorKey) {
		t.Fatal("premise: the two generations do not record what they should")
	}
	overlay := func(g *config.Config) config.TenantOverlay {
		return func(context.Context, *config.Config, string) (*config.Config, error) { return g, nil }
	}

	cs := config.NewStore(readable)
	cs.SetOverlay(overlay(refused))
	if f, err := newOwnerFold(ctx, cs, ScopeFloorKey, nil).floorOf("acme", true); !errors.Is(err, ErrOwnerConfigFallback) {
		t.Errorf("owner's generation: floorOf = %v, %v; want ErrOwnerConfigFallback", f, err)
	}
	cs = config.NewStore(refused)
	cs.SetOverlay(overlay(readable))
	if f, err := newOwnerFold(ctx, cs, ScopeFloorKey, nil).floorOf(store.GlobalScope, false); !errors.Is(err, ErrOwnerConfigFallback) {
		t.Errorf("base: floorOf = %v, %v; want ErrOwnerConfigFallback", f, err)
	}
	// The audit key's fold does not read the scope floor's record.
	if _, err := newOwnerFold(ctx, cs, AuditMinKey, nil).generation(store.GlobalScope, false); err != nil {
		t.Errorf("audit fold over a base with a refused floor row: %v, want none", err)
	}
	// Control: readable generations fold.
	cs = config.NewStore(readable)
	cs.SetOverlay(overlay(readable))
	if f, err := newOwnerFold(ctx, cs, ScopeFloorKey, nil).floorOf("acme", true); err != nil || f["acme"] != backends.SensInternal {
		t.Errorf("control: floorOf = %v, %v; want acme internal", f, err)
	}
	if err := RefusedRow(refused, "acme", ScopeFloorKey); !errors.Is(err, ErrOwnerConfigFallback) {
		t.Errorf("RefusedRow = %v, want ErrOwnerConfigFallback", err)
	}
	if err := RefusedRow(readable, "acme", ScopeFloorKey); err != nil {
		t.Errorf("RefusedRow of a readable generation = %v", err)
	}
}

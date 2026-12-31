package config

// Tests for the merge tag (issue #750: the _global floor is a lower bound for
// every tenant) and for the refused-row record (issue #758: a row the binary
// cannot read is not "no floor").

import (
	"reflect"
	"strings"
	"testing"

	"github.com/GottZ/ctx/internal/backends"
)

const floorKey = "pool.scope_sensitivity_floor"

// TestMergeMaxRaisesTheFloorPerScope: two rows of the floor key, the operator's
// first and the tenant's after it (the order settings.toOverrides passes
// them). The tenant row raises a scope, cannot lower one, and cannot drop one
// it leaves out. The tenant is the source. RED before: the tenant row
// replaced the operator's map.
func TestMergeMaxRaisesTheFloorPerScope(t *testing.T) {
	resetBuildEnv(t)
	c, issues := Build([]Override{
		{Key: floorKey, Value: `{"lower":"internal","omitted":"personal","raised":"public"}`},
		{Key: floorKey, Value: `{"lower":"public","raised":"credentials","own":"internal"}`, Source: SourceTenant},
	}, nil)
	if HasErrors(issues) {
		t.Fatalf("issues: %v", issues)
	}
	want := ScopeFloor{"lower": backends.SensInternal, "omitted": backends.SensPersonal,
		"raised": backends.SensCredentials, "own": backends.SensInternal}
	if !reflect.DeepEqual(c.Pool.ScopeSensitivityFloor, want) {
		t.Errorf("floor = %v, want %v (per scope the higher of both rows)", c.Pool.ScopeSensitivityFloor, want)
	}
	if c.Source(floorKey) != SourceTenant {
		t.Errorf("source = %q, want tenant (the last row)", c.Source(floorKey))
	}
	if c.RowRefused(floorKey) {
		t.Error("two readable rows recorded as refused")
	}
}

// TestKeyWithoutMergeKeepsTheLastRow: the control. A key without the tag
// takes the last override, as before, a Raise mark on it changes nothing.
func TestKeyWithoutMergeKeepsTheLastRow(t *testing.T) {
	resetBuildEnv(t)
	c, _ := Build([]Override{
		{Key: "rerank.blend_weight", Value: "0.6"},
		{Key: "rerank.blend_weight", Value: "0.2", Source: SourceTenant, Raise: true},
	}, nil)
	if c.Rerank.BlendWeight != 0.2 {
		t.Errorf("blend weight = %v, want 0.2 (the last row replaces)", c.Rerank.BlendWeight)
	}
	if MergesByMax("rerank.blend_weight") || !MergesByMax(floorKey) || MergesByMax("no.such.key") {
		t.Error("MergesByMax names a key without the tag")
	}
}

// The three sensitivity keys that carry merge:"max" next to the floor (issue
// #750, after #762).
const (
	auditMinKey     = "pool.llm_audit_min_sensitivity"
	defaultQueryKey = "pool.default_query_sensitivity"
	defaultBlockKey = "pool.default_block_sensitivity"
)

// TestMergeMaxKeysAreTheFourSensitivityKeys: the keys a start that did not
// read the settings marks refused (settings.Bootstrap) are exactly these.
func TestMergeMaxKeysAreTheFourSensitivityKeys(t *testing.T) {
	want := []string{defaultQueryKey, defaultBlockKey, floorKey, auditMinKey}
	if got := MergeMaxKeys(); !reflect.DeepEqual(got, want) {
		t.Errorf("MergeMaxKeys = %v, want %v", got, want)
	}
}

// TestMergeMaxRaisesASensitivity: on a scalar sensitivity key a tenant row
// (Raise, as settings.toOverrides marks it) raises the _global value and
// cannot lower it; without a _global row its lower bound is the default. The
// operator's own row sets the value, also below the default. RED before: the
// tenant row replaced the _global value and the default.
func TestMergeMaxRaisesASensitivity(t *testing.T) {
	resetBuildEnv(t)
	tenant := func(key, v string) Override { return Override{Key: key, Value: v, Source: SourceTenant, Raise: true} }
	for _, c := range []struct {
		name      string
		overrides []Override
		key       string
		want      backends.Sensitivity
	}{
		{"tenant_lower_than_global", []Override{{Key: auditMinKey, Value: "personal"}, tenant(auditMinKey, "internal")}, auditMinKey, backends.SensPersonal},
		{"tenant_higher_than_global", []Override{{Key: auditMinKey, Value: "personal"}, tenant(auditMinKey, "credentials")}, auditMinKey, backends.SensCredentials},
		{"tenant_lower_than_the_default", []Override{tenant(defaultQueryKey, "public")}, defaultQueryKey, backends.SensPersonal},
		{"operator_lower_than_the_default", []Override{{Key: defaultBlockKey, Value: "internal"}}, defaultBlockKey, backends.SensInternal},
		{"tenant_lower_than_the_operator_below_the_default", []Override{{Key: defaultBlockKey, Value: "internal"}, tenant(defaultBlockKey, "public")}, defaultBlockKey, backends.SensInternal},
	} {
		t.Run(c.name, func(t *testing.T) {
			cfg, issues := Build(c.overrides, nil)
			if HasErrors(issues) {
				t.Fatalf("issues: %v", issues)
			}
			got, _ := RenderValue(cfg, c.key)
			if got != string(c.want) {
				t.Errorf("%s = %v, want %s", c.key, got, c.want)
			}
			if cfg.RowRefused(c.key) {
				t.Error("readable rows recorded as refused")
			}
		})
	}
}

// TestRefusedSensitivityIsCredentials: a row on a scalar sensitivity key that
// does not take effect leaves the value unknown; the generation holds
// credentials and records the key, whatever the readable rows beside it say.
// A refused floor keeps its readable rows (its readers check RowRefused).
func TestRefusedSensitivityIsCredentials(t *testing.T) {
	resetBuildEnv(t)
	for _, c := range []struct {
		name      string
		overrides []Override
	}{
		{"global_row_refused_beside_a_tenant_row", []Override{
			{Key: defaultQueryKey, Refused: true},
			{Key: defaultQueryKey, Value: "internal", Source: SourceTenant, Raise: true},
		}},
		{"unknown_level", []Override{{Key: auditMinKey, Value: "bogus"}}},
		{"not_read", []Override{{Key: defaultBlockKey, Refused: true}}},
	} {
		t.Run(c.name, func(t *testing.T) {
			cfg, _ := Build(c.overrides, nil)
			key := c.overrides[0].Key
			got, _ := RenderValue(cfg, key)
			if got != string(backends.SensCredentials) || !cfg.RowRefused(key) {
				t.Errorf("%s = %v, RowRefused %v; want credentials, true", key, got, cfg.RowRefused(key))
			}
		})
	}
}

// TestGlobalSensitivityIsTheValueWithoutTheTenantRow: a generation names the
// value a sensitivity key has at _global next to the one the tenant's row makes
// of it: the _global row's, else the default. credentials where the _global row
// did not take effect; a tenant row that did not leaves the value known.
func TestGlobalSensitivityIsTheValueWithoutTheTenantRow(t *testing.T) {
	resetBuildEnv(t)
	tenant := func(o Override) Override {
		o.Key, o.Source, o.Raise = defaultQueryKey, SourceTenant, true
		return o
	}
	global := func(v string) Override { return Override{Key: defaultQueryKey, Value: v} }
	for _, c := range []struct {
		name        string
		overrides   []Override
		want, value backends.Sensitivity
	}{
		{"no_row", nil, backends.SensPersonal, backends.SensPersonal},
		{"global_row", []Override{global("public")}, backends.SensPublic, backends.SensPublic},
		{"tenant_above_the_default", []Override{tenant(Override{Value: "credentials"})}, backends.SensPersonal, backends.SensCredentials},
		{"tenant_above", []Override{global("public"), tenant(Override{Value: "personal"})}, backends.SensPublic, backends.SensPersonal},
		{"tenant_below", []Override{global("internal"), tenant(Override{Value: "public"})}, backends.SensInternal, backends.SensInternal},
		{"tenant_unknown_level", []Override{global("internal"), tenant(Override{Value: "bogus"})}, backends.SensInternal, backends.SensCredentials},
		{"tenant_empty", []Override{global("internal"), tenant(Override{Value: ""})}, backends.SensInternal, backends.SensCredentials},
		{"tenant_refused_by_the_caller", []Override{global("internal"), tenant(Override{Refused: true})}, backends.SensInternal, backends.SensCredentials},
		{"tenant_refused_without_a_global_row", []Override{tenant(Override{Refused: true})}, backends.SensPersonal, backends.SensCredentials},
		{"global_unknown_level", []Override{global("bogus")}, backends.SensCredentials, backends.SensCredentials},
		{"global_empty", []Override{global("")}, backends.SensCredentials, backends.SensCredentials},
		{"global_unknown_level_beside_a_tenant_row", []Override{global("bogus"), tenant(Override{Value: "public"})}, backends.SensCredentials, backends.SensCredentials},
		{"global_refused_by_the_caller", []Override{{Key: defaultQueryKey, Refused: true}, tenant(Override{Value: "internal"})}, backends.SensCredentials, backends.SensCredentials},
		{"both_refused", []Override{global("bogus"), tenant(Override{Refused: true})}, backends.SensCredentials, backends.SensCredentials},
		{"both_refused_the_other_way_round", []Override{tenant(Override{Refused: true}), global("bogus")}, backends.SensCredentials, backends.SensCredentials},
	} {
		t.Run(c.name, func(t *testing.T) {
			cfg, issues := Build(c.overrides, nil)
			if HasErrors(issues) {
				t.Fatalf("issues: %v", issues)
			}
			if got := cfg.GlobalSensitivity(defaultQueryKey); got != c.want || cfg.Pool.DefaultQuerySensitivity != c.value {
				t.Errorf("at _global %q, value %q; want %q, %q", got, cfg.Pool.DefaultQuerySensitivity, c.want, c.value)
			}
			// The row of one key says nothing of another.
			if got := cfg.GlobalSensitivity(auditMinKey); got != cfg.Pool.LLMAuditMinSensitivity {
				t.Errorf("%s at _global = %q, want its value %q", auditMinKey, got, cfg.Pool.LLMAuditMinSensitivity)
			}
		})
	}
	for _, key := range []string{"no.such.key", "rerank.blend_weight", floorKey} {
		if got := Defaults().GlobalSensitivity(key); got != backends.SensCredentials {
			t.Errorf("%s, which holds no sensitivity: %q, want credentials", key, got)
		}
	}
}

// TestGlobalSensitivityOnTheWithdrawalOfAllOverrides: a generation that
// withdrew every override does not hold the _global row's level, so its value
// at _global is credentials; with a tenant row alone it is still the default.
func TestGlobalSensitivityOnTheWithdrawalOfAllOverrides(t *testing.T) {
	resetBuildEnv(t)
	t.Setenv("CTX_SCORE_THRESHOLD", "0.001")
	t.Setenv("CTX_CONFIDENT_THRESHOLD", "0.02")
	withdrawn := Override{Key: "query.confident_threshold", Value: "0.0005"}
	tenant := Override{Key: defaultQueryKey, Value: "credentials", Source: SourceTenant, Raise: true}
	for _, c := range []struct {
		name      string
		overrides []Override
		want      backends.Sensitivity
	}{
		{"a_global_row", []Override{withdrawn, {Key: defaultQueryKey, Value: "internal"}, tenant}, backends.SensCredentials},
		{"a_tenant_row_alone", []Override{withdrawn, tenant}, backends.SensPersonal},
	} {
		t.Run(c.name, func(t *testing.T) {
			cfg, issues := Build(c.overrides, nil)
			warnFor(t, issues, "settings", "withdrawing all")
			if got := cfg.GlobalSensitivity(defaultQueryKey); got != c.want || cfg.Pool.DefaultQuerySensitivity != backends.SensCredentials {
				t.Errorf("at _global %q, value %q; want %q, credentials", got, cfg.Pool.DefaultQuerySensitivity, c.want)
			}
		})
	}
}

// TestRowRefusedRecordsEveryRefusal: a row that does not take effect is
// recorded on the generation, whichever stage refused it; a readable row is
// not. RED before: the generation had no record, and an unknown level read
// as the default floor {}.
func TestRowRefusedRecordsEveryRefusal(t *testing.T) {
	resetBuildEnv(t)
	for _, c := range []struct {
		name      string
		overrides []Override
		refused   bool
	}{
		{"unknown_level", []Override{{Key: floorKey, Value: `{"x":"bogus"}`}}, true},
		{"not_a_map", []Override{{Key: floorKey, Value: `internal`}}, true},
		{"refused_by_the_caller", []Override{{Key: floorKey, Refused: true}}, true},
		{"tenant_row_refused_beside_a_readable_one", []Override{
			{Key: floorKey, Value: `{"x":"internal"}`},
			{Key: floorKey, Value: `{"x":"bogus"}`, Source: SourceTenant},
		}, true},
		{"readable", []Override{{Key: floorKey, Value: `{"x":"internal"}`}}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			cfg, _ := Build(c.overrides, nil)
			if cfg.RowRefused(floorKey) != c.refused {
				t.Errorf("RowRefused = %v, want %v", cfg.RowRefused(floorKey), c.refused)
			}
			if cfg.RowRefused("rerank.blend_weight") {
				t.Error("a key without rows recorded as refused")
			}
		})
	}
	// The readable row of the pair still counts: the generation holds it.
	cfg, _ := Build([]Override{
		{Key: floorKey, Value: `{"x":"internal"}`},
		{Key: floorKey, Value: `{"x":"bogus"}`, Source: SourceTenant},
	}, nil)
	if cfg.Pool.ScopeSensitivityFloor["x"] != backends.SensInternal {
		t.Errorf("floor = %v, want the readable row's x internal", cfg.Pool.ScopeSensitivityFloor)
	}
}

// TestRowRefusedOnAValidationDrop: an override that parses but fails
// validation is dropped and recorded; the healthy one beside it is not.
func TestRowRefusedOnAValidationDrop(t *testing.T) {
	resetBuildEnv(t)
	cfg, issues := Build([]Override{
		{Key: "rerank.blend_weight", Value: "1.5"}, // parses, V9 SeverityError
		{Key: "digest.mode", Value: "db-mode"},
	}, nil)
	warnFor(t, issues, "rerank.blend_weight", "settings override dropped")
	if !cfg.RowRefused("rerank.blend_weight") || cfg.RowRefused("digest.mode") {
		t.Errorf("RowRefused: blend_weight %v (want true), digest.mode %v (want false)",
			cfg.RowRefused("rerank.blend_weight"), cfg.RowRefused("digest.mode"))
	}
}

// TestRowRefusedOnTheWithdrawalOfAllOverrides: a cross-field error no
// override carries withdraws every override (TestBuildCrossFieldWithdrawsAll
// Overrides); the floor row beside them is withdrawn too and recorded, and
// the generation's floor is the default {} it would otherwise read as no
// floor.
func TestRowRefusedOnTheWithdrawalOfAllOverrides(t *testing.T) {
	resetBuildEnv(t)
	t.Setenv("CTX_SCORE_THRESHOLD", "0.001")
	t.Setenv("CTX_CONFIDENT_THRESHOLD", "0.02")
	c, issues := Build([]Override{
		{Key: "query.confident_threshold", Value: "0.0005"},
		{Key: floorKey, Value: `{"x":"internal"}`},
	}, nil)
	warnFor(t, issues, "settings", "withdrawing all")
	if len(c.Pool.ScopeSensitivityFloor) != 0 || !c.RowRefused(floorKey) || !c.RowRefused("query.confident_threshold") {
		t.Errorf("floor %v, RowRefused floor %v, threshold %v; want {}, true, true",
			c.Pool.ScopeSensitivityFloor, c.RowRefused(floorKey), c.RowRefused("query.confident_threshold"))
	}
}

type mergeOnScalarGroup struct {
	Level float64 `key:"t.level" env:"-" default:"0.5" mut:"hot" merge:"max" tenancy:"tenant-overridable"`
}

type mergeOnSensitivityGroup struct {
	Level backends.Sensitivity `key:"t.level" env:"-" default:"internal" mut:"hot" merge:"max" tenancy:"tenant-overridable"`
}

type mergeOnGlobalOnlyGroup struct {
	Floor ScopeFloor `key:"t.floor" env:"-" default:"{}" mut:"hot" merge:"max" tenancy:"global-only"`
}

type mergeUnknownGroup struct {
	Floor ScopeFloor `key:"t.floor" env:"-" default:"{}" mut:"hot" merge:"min" tenancy:"tenant-overridable"`
}

// TestMergeTagIsBoundToATenantScopeFloor: the tag is refused anywhere but on
// a tenant-overridable scope floor or sensitivity (the compositions exist for
// those types).
func TestMergeTagIsBoundToATenantScopeFloor(t *testing.T) {
	for name, typ := range map[string]reflect.Type{
		"scalar":      reflect.TypeOf(mergeOnScalarGroup{}),
		"global_only": reflect.TypeOf(mergeOnGlobalOnlyGroup{}),
		"unknown":     reflect.TypeOf(mergeUnknownGroup{}),
	} {
		if _, err := buildRegistry(typ); err == nil || !strings.Contains(err.Error(), "merge tag") {
			t.Errorf("%s: buildRegistry = %v, want the merge tag refused", name, err)
		}
	}
	if _, err := buildRegistry(reflect.TypeOf(mergeOnSensitivityGroup{})); err != nil {
		t.Errorf("sensitivity: buildRegistry = %v, want the merge tag admitted", err)
	}
}

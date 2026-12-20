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
// takes the last override, as before (pool.llm_audit_min_sensitivity, the
// other key that only raises a level, is not covered by the decision).
func TestKeyWithoutMergeKeepsTheLastRow(t *testing.T) {
	resetBuildEnv(t)
	c, _ := Build([]Override{
		{Key: "pool.llm_audit_min_sensitivity", Value: "personal"},
		{Key: "pool.llm_audit_min_sensitivity", Value: "internal", Source: SourceTenant},
	}, nil)
	if c.Pool.LLMAuditMinSensitivity != backends.SensInternal {
		t.Errorf("audit min = %s, want internal (the last row replaces)", c.Pool.LLMAuditMinSensitivity)
	}
	if MergesByMax("pool.llm_audit_min_sensitivity") || !MergesByMax(floorKey) || MergesByMax("no.such.key") {
		t.Error("MergesByMax names a key other than pool.scope_sensitivity_floor")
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
	Level backends.Sensitivity `key:"t.level" env:"-" default:"internal" mut:"hot" merge:"max" tenancy:"tenant-overridable"`
}

type mergeOnGlobalOnlyGroup struct {
	Floor ScopeFloor `key:"t.floor" env:"-" default:"{}" mut:"hot" merge:"max" tenancy:"global-only"`
}

type mergeUnknownGroup struct {
	Floor ScopeFloor `key:"t.floor" env:"-" default:"{}" mut:"hot" merge:"min" tenancy:"tenant-overridable"`
}

// TestMergeTagIsBoundToATenantScopeFloor: the tag is refused anywhere but on
// a tenant-overridable scope floor (the composition exists for that type).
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
}

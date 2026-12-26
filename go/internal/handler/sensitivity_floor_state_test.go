package handler

// Unit gates of the sensitivity bound keys' state on /health and in
// /api/status (issue #750, sensitivity_floor_state.go).

import (
	"testing"

	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/store"
)

// TestFoldSensitivityFloorStatus: "unreadable" makes ok and degraded
// degraded and never lowers unhealthy (a database that is down stays a 503);
// "ok" changes nothing.
func TestFoldSensitivityFloorStatus(t *testing.T) {
	for _, c := range []struct{ status, floor, want string }{
		{"ok", sensitivityFloorUnreadable, "degraded"},
		{"degraded", sensitivityFloorUnreadable, "degraded"},
		{"unhealthy", sensitivityFloorUnreadable, "unhealthy"},
		{"ok", sensitivityFloorOK, "ok"},
		{"unhealthy", sensitivityFloorOK, "unhealthy"},
	} {
		if got := foldSensitivityFloorStatus(c.status, c.floor); got != c.want {
			t.Errorf("fold(%s, %s) = %s, want %s", c.status, c.floor, got, c.want)
		}
	}
}

// TestSensitivityFloorStateOfTheBase: a base whose rows took effect is ok and
// has no status section; a refused sensitivity key is unreadable and named
// with scope _global; a refused key that bounds no sensitivity is neither.
func TestSensitivityFloorStateOfTheBase(t *testing.T) {
	// No override reads the environment of the host into a refusal (a
	// generation without rows refuses nothing); the refused ones are marked
	// by the caller, as a start without settings and toOverrides mark them.
	readable, _ := config.Build(nil, nil)
	if sensitivityFloorHealthValue(readable, tenantFloorRows{}) != sensitivityFloorOK || buildSensitivityFloorStatus(readable, tenantFloorRows{}) != nil {
		t.Errorf("readable base: %s, %+v; want ok and no section", sensitivityFloorHealthValue(readable, tenantFloorRows{}), buildSensitivityFloorStatus(readable, tenantFloorRows{}))
	}
	other, _ := config.Build([]config.Override{{Key: "rerank.blend_weight", Refused: true}}, nil)
	if sensitivityFloorHealthValue(other, tenantFloorRows{}) != sensitivityFloorOK || buildSensitivityFloorStatus(other, tenantFloorRows{}) != nil {
		t.Errorf("a refused key that bounds no sensitivity counts")
	}
	refused, _ := config.Build([]config.Override{{Key: "pool.llm_audit_min_sensitivity", Refused: true}}, nil)
	st := buildSensitivityFloorStatus(refused, tenantFloorRows{})
	if sensitivityFloorHealthValue(refused, tenantFloorRows{}) != sensitivityFloorUnreadable || st == nil || len(st.Refused) != 1 ||
		st.Refused[0] != (refusedRow{Key: "pool.llm_audit_min_sensitivity", Scope: "_global"}) || st.SettingsUnread {
		t.Errorf("refused base: %s, %+v; want unreadable and the audit key at _global", sensitivityFloorHealthValue(refused, tenantFloorRows{}), st)
	}
	// The tenants' rows: one that cannot be read is named with its scope, and
	// a read of them that failed is not taken for rows that took effect.
	tenant := tenantFloorRows{refused: []store.SettingRowRef{{Key: "pool.scope_sensitivity_floor", Scope: "acme:x"}}}
	st = buildSensitivityFloorStatus(readable, tenant)
	if sensitivityFloorHealthValue(readable, tenant) != sensitivityFloorUnreadable || st == nil || len(st.Refused) != 1 ||
		st.Refused[0] != (refusedRow{Key: "pool.scope_sensitivity_floor", Scope: "acme:x"}) || st.RowsUnread {
		t.Errorf("a refused tenant row: %+v; want unreadable and the row named", st)
	}
	st = buildSensitivityFloorStatus(readable, tenantFloorRows{unread: true})
	if sensitivityFloorHealthValue(readable, tenantFloorRows{unread: true}) != sensitivityFloorUnreadable || st == nil || !st.RowsUnread {
		t.Errorf("unread tenant rows: %+v; want unreadable and rows_unread", st)
	}
}

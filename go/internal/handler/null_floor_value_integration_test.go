//go:build integration

// Issue #750, B7 of the check of #762: the value "null" on
// pool.scope_sensitivity_floor decoded to an empty map and counted as "no
// floor": a PUT of it was accepted, and a stored row of it took effect as
// {}. It is no floor map: a PUT is a 422, and a stored row is a row that does
// not take effect, so the sends on the floor stand as for any other value
// the binary cannot read.
//
// Fixture: lbSetup; the operator's row through PUT /api/settings, then set
// to "null" by SQL (a value stored before this change, or by SQL or an
// import beside the API).
//
// RED before the change (689c3d82): put_null (200), stored_null_global_row
// (the public-only embed backend receives the block of tfr:x, the fold
// answers without an error). The control put_empty_map passes before and
// after.
//
//	go test -tags=integration ./internal/handler/ -run TestNullIsNoFloorValue -count=1 -v
package handler

import (
	"encoding/json"
	"errors"
	"net/http"
	"testing"

	"github.com/GottZ/ctx/internal/auth"
	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/settings"
	"github.com/GottZ/ctx/internal/store"
)

func TestNullIsNoFloorValue(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	put := func(t *testing.T, f *tfrFixture, ar *auth.AuthResult, value string) int {
		t.Helper()
		body, _ := json.Marshal(map[string]any{"value": value})
		return f.api.as(ar).do(t, http.MethodPut, "/api/settings/"+settings.ScopeFloorKey, string(body)).Code
	}

	t.Run("put_null", func(t *testing.T) {
		f := lbSetup(t)
		if code := put(t, f, operatorAR(), "null"); code != http.StatusUnprocessableEntity {
			t.Errorf("PUT null as the operator: status %d, want 422", code)
		}
		f.setGlobal(t, map[string]string{tfrFloored: string(backends.SensInternal)})
		if code := put(t, f, f.admin, "null"); code != http.StatusUnprocessableEntity {
			t.Errorf("PUT null as a tenant admin beside the operator's row: status %d, want 422", code)
		}
	})

	t.Run("put_empty_map", func(t *testing.T) {
		f := lbSetup(t)
		if code := put(t, f, operatorAR(), "{}"); code != http.StatusOK {
			t.Errorf("PUT {} as the operator: status %d, want 200 (no floor is written {})", code)
		}
	})

	// A stored "null" at _global: the fold refuses, and the public-only embed
	// backend does not receive the block of tfr:x.
	t.Run("stored_null_global_row", func(t *testing.T) {
		f, rec := lbSetup(t), ownfNewRecorder(t)
		f.setGlobal(t, map[string]string{tfrFloored: string(backends.SensInternal)})
		lbBreakRow(t, f, settings.ScopeFloorKey, store.GlobalScope, `"null"`)
		reader := f.key(t, "tfr-null-reader", tfrFirst, []string{tfrFloored}, f.tenant, auth.RoleMember)
		if _, err := lbStage(t, f, reader, tfrFloored, false); !errors.Is(err, settings.ErrOwnerConfigFallback) {
			t.Errorf("the fold over a stored null _global row = %v, want ErrOwnerConfigFallback", err)
		}
		lbQuery(t, f, rec, reader, true, false, bw2GoldenQuery)
		if rec.received(tfrTitle) || f.embedded(t, tfrTitle) {
			t.Errorf("the public-only embed backend received %q under a stored null _global floor row", tfrTitle)
		}
	})
}

//go:build integration

// Issue #750, after #762: the _global value is a lower bound for
// pool.llm_audit_min_sensitivity too. A tenant row on that key replaced the
// _global value, so a row at a tenant's configuration scope took the audit's
// floor below the operator's level; and a valid tenant row shadowed an
// unreadable _global row (B6 of the check of #762), which was then neither
// read nor refused.
//
// Fixture: bgSetup; the operator writes at _global as a server admin, tfb's
// admin with its home at tfb:a (the configuration scope the background
// resolves for tfb) writes there, both through PUT /api/settings; a lower
// value with the confirm flag the guard asks for. The broken row is broken by
// SQL afterwards, and the base reloaded as the listener does.
//
// RED before the change (a01ba0a9): audit_config_row_below_global (tfb's
// block is stored internal under the operator's personal) and
// audit_tenant_row_beside_an_unreadable_global_row (tfb's block is audited
// on the tenant's row). The control tfc (no rows) is audited before and after.
//
//	go test -tags=integration ./internal/events/ -run TestGlobalValueIsALowerBoundForTheAuditFloor -count=1 -v
package events_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/store"
)

// putConfirmed is put with confirm_sensitivity_downgrade set.
func (f *bgFixture) putConfirmed(t *testing.T, plain, key, value, wantScope string) {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"value": value, "confirm_sensitivity_downgrade": true})
	req := httptest.NewRequest(http.MethodPut, "/api/settings/"+key, strings.NewReader(string(body)))
	req.Header.Set("Authorization", "Bearer "+plain)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	f.router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT %s: status %d, body %s", key, rec.Code, rec.Body.String())
	}
	var n int
	if err := f.pool.QueryRow(context.Background(),
		`SELECT count(*) FROM context_settings WHERE key = $1 AND scope = $2`, key, wantScope).Scan(&n); err != nil || n != 1 {
		t.Fatalf("premise: the row of %s is not at %s (%d, %v)", key, wantScope, n, err)
	}
}

func TestGlobalValueIsALowerBoundForTheAuditFloor(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	// run audits tfb's block (tfb:a) and tfc's (tfc:a) with a classifier that
	// says no to everything (verdict internal, the floor decides) and returns
	// each block's level and source, and the audit's last error.
	run := func(t *testing.T, f *bgFixture, tfb, tfc string) (tfbLevel, tfbSrc, tfcLevel, tfcSrc, lastErr string) {
		t.Helper()
		s := f.scheduler(t, bgNewWire(t))
		s.SetClassifyForTest(func(string, string) (bool, error) { return false, nil })
		if err := s.StartSensitivityAudit(false, 0); err != nil {
			t.Fatal(err)
		}
		deadline := time.Now().Add(30 * time.Second)
		for s.SensitivityAuditStatus().Running && time.Now().Before(deadline) {
			time.Sleep(50 * time.Millisecond)
		}
		st := s.SensitivityAuditStatus()
		if st.Running || st.Aborted {
			t.Fatalf("audit did not finish: %+v", st)
		}
		level := func(id string) (string, string) {
			var sens, src string
			if err := f.pool.QueryRow(context.Background(),
				`SELECT sensitivity, sensitivity_source FROM context_blocks WHERE id = $1::uuid`, id).Scan(&sens, &src); err != nil {
				t.Fatal(err)
			}
			return sens, src
		}
		tfbLevel, tfbSrc = level(tfb)
		tfcLevel, tfcSrc = level(tfc)
		return tfbLevel, tfbSrc, tfcLevel, tfcSrc, st.LastError
	}

	// The tenant's row at its configuration scope is below the operator's: the
	// verdict keeps the operator's personal. The control tfc as well.
	t.Run("audit_config_row_below_global", func(t *testing.T) {
		f := bgSetup(t)
		tfb := f.block(t, bgFirst, "bg gv audit tfb", store.SensitivityWrite{}, nil)
		tfc := f.block(t, bgLoose, "bg gv audit tfc", store.SensitivityWrite{}, nil)
		f.put(t, f.operatorKey(t), bgAuditMinKey, "personal", store.GlobalScope)
		f.putConfirmed(t, f.adminKey(t, "tfb-admin-a", bgFirst, f.tenant), bgAuditMinKey, "internal", bgFirst)
		bl, bs, cl, cs, _ := run(t, f, tfb, tfc)
		if cl != string(backends.SensPersonal) || cs != "llm-audit" {
			t.Fatalf("premise: tfc's block stored %s from %s, want personal from llm-audit (the operator's floor)", cl, cs)
		}
		if bl != string(backends.SensPersonal) || bs != "llm-audit" {
			t.Errorf("tfb's block stored %s from %s, want personal from llm-audit: the tenant's internal is below the operator's personal", bl, bs)
		}
	})

	// B6: the operator's row cannot be read; tfb's own row at its
	// configuration scope is valid. tfb is not audited on its own row alone.
	t.Run("audit_tenant_row_beside_an_unreadable_global_row", func(t *testing.T) {
		f := bgSetup(t)
		tfb := f.block(t, bgFirst, "bg gv b6 tfb", store.SensitivityWrite{}, nil)
		tfc := f.block(t, bgLoose, "bg gv b6 tfc", store.SensitivityWrite{}, nil)
		f.put(t, f.operatorKey(t), bgAuditMinKey, "internal", store.GlobalScope)
		f.put(t, f.adminKey(t, "tfb-admin-a", bgFirst, f.tenant), bgAuditMinKey, "personal", bgFirst)
		f.breakRow(t, bgAuditMinKey, store.GlobalScope, `"bogus"`)
		bl, bs, _, cs, lastErr := run(t, f, tfb, tfc)
		if bs != "default" {
			t.Errorf("the operator's audit floor row cannot be read, and tfb's block was stored %s from %s on the tenant's row alone", bl, bs)
		}
		if cs != "default" {
			t.Errorf("tfc has no row of its own and the operator's cannot be read, and its block was stored from %s", cs)
		}
		if !strings.Contains(lastErr, "tenant floor") {
			t.Errorf("audit last error %q does not say why it stored nothing", lastErr)
		}
	})
}

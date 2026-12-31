//go:build integration

package handler

import (
	"encoding/json"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/GottZ/ctx/internal/auth"
	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/settings"
	"github.com/GottZ/ctx/internal/store"
)

// snConfirm is a value a PUT sends with the confirm of a lowering.
type snConfirm string

// snDo sends a settings request as who that has to answer want, and decodes
// the answer without what differs from run to run.
func snDo(t *testing.T, f *tfrFixture, who *auth.AuthResult, method, path string, value any, want int) map[string]any {
	t.Helper()
	body := ""
	if value != nil {
		_, confirm := value.(snConfirm)
		b, _ := json.Marshal(map[string]any{"value": value, "confirm_sensitivity_downgrade": confirm})
		body = string(b)
	}
	rec := f.api.as(who).do(t, method, "/api/settings"+path, body)
	var resp map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil || rec.Code != want {
		t.Fatalf("%s %s as %s: %d %s, want %d", method, path, who.HomeScope, rec.Code, rec.Body.String(), want)
	}
	audit, _ := resp["audit"].([]any)
	for _, a := range audit {
		delete(a.(map[string]any), "created_at")
	}
	return resp
}

// TestSettingsFloorIsNoOracle: the tenant's rows on the scope floor name scopes
// of others, one that another tenant owns and one that nobody does. No answer
// a key of the tenant gets, tenant_rows and in_effect included, depends on
// whether the operator floors them: each is the same beside an operator's row
// that holds them higher and beside one that does not name them.
func TestSettingsFloorIsNoOracle(t *testing.T) {
	const key = "/" + settings.ScopeFloorKey
	run := func(operator string) (answers []map[string]any) {
		f := lbSetup(t)
		first := f.key(t, "sn-first-admin", tfrFirst, nil, f.tenant, auth.RoleAdmin)
		owner := f.key(t, "sn-owner", tfrFirst, nil, f.tenant, auth.RoleOwner)
		// An owner of the tenant homed at another one: the row of the scope it
		// names is its own tenant's. It reads its home scope, so it knows the
		// operator's level there.
		away := f.key(t, "sn-owner-away", tfrOther, nil, f.tenant, auth.RoleOwner)
		ask := func(who *auth.AuthResult, method, path string, value any) map[string]any {
			t.Helper()
			resp := snDo(t, f, who, method, path, value, http.StatusOK)
			if list, ok := resp["settings"].([]any); ok {
				for _, s := range list {
					if m := s.(map[string]any); m["key"] == settings.ScopeFloorKey {
						resp = m
					}
				}
			}
			answers = append(answers, resp)
			return resp
		}
		all := func() {
			for _, who := range []*auth.AuthResult{f.admin, first, owner} {
				ask(who, http.MethodGet, key, nil)
				ask(who, http.MethodGet, "", nil)
			}
			ask(owner, http.MethodGet, key+"?scope="+tfrHome, nil)
		}
		snDo(t, f, operatorAR(), http.MethodPut, key, operator, http.StatusOK)
		all()
		// A row at one scope alone: the other keys have none at their own.
		ask(f.admin, http.MethodPut, key, `{"`+snFree+`":"public","`+tfrFirst+`":"personal"}`)
		all()
		ask(first, http.MethodPut, key, `{"`+snFree+`":"internal","`+tfrOther+`":"internal","`+tfrHome+`":"personal"}`)
		all()

		// What they say: per scope the strictest level of the two rows, the
		// scopes of others included, since each row binds every key of the
		// tenant (rule 1 of issue #750).
		m := func(s string) (v any) {
			if err := json.Unmarshal([]byte(s), &v); err != nil {
				t.Fatal(err)
			}
			return v
		}
		rows := m(`[{"scope":"` + tfrFirst + `","value":{"` + snFree + `":"internal","` + tfrOther + `":"internal","` + tfrHome + `":"personal"},"in_effect":true},
			{"scope":"` + tfrHome + `","value":{"` + snFree + `":"public","` + tfrFirst + `":"personal"},"in_effect":true}]`)
		for _, c := range []struct {
			who         *auth.AuthResult
			path, value string
		}{
			{f.admin, key, `{"` + snFree + `":"internal","` + tfrOther + `":"internal","` + tfrFirst + `":"personal","` + tfrHome + `":"personal","` + tfrFloored + `":"internal"}`},
			{first, key, `{"` + snFree + `":"internal","` + tfrOther + `":"internal","` + tfrFirst + `":"personal","` + tfrHome + `":"personal","` + tfrFloored + `":"internal"}`},
			{away, key + "?scope=" + tfrHome, `{"` + snFree + `":"internal","` + tfrFirst + `":"personal","` + tfrHome + `":"personal","` + tfrFloored + `":"internal"}`},
		} {
			resp := snDo(t, f, c.who, http.MethodGet, c.path, nil, http.StatusOK)
			got := resp["setting"].(map[string]any)
			if c.who == away {
				delete(got["value"].(map[string]any), tfrOther)
			}
			if !reflect.DeepEqual(got["value"], m(c.value)) || !reflect.DeepEqual(got["tenant_rows"], rows) {
				t.Errorf("GET %s as %s: %v, rows %v; want %s and %v", c.path, c.who.HomeScope, got["value"], got["tenant_rows"], c.value, rows)
			}
			if a := resp["audit"].([]any); len(a) == 0 || a[0].(map[string]any)["new_value"] == nil {
				t.Errorf("GET %s as %s: the history of the tenant's own row has no value: %v", c.path, c.who.HomeScope, a)
			}
		}

		// Nor whether a write needs the confirm, nor what the refusal says.
		for _, value := range []any{nil, `{"` + tfrFirst + `":"personal","` + tfrHome + `":"personal"}`, `{"` + snFree + `":"internal","` + tfrOther + `":"public","` + tfrHome + `":"personal"}`} {
			method := http.MethodPut
			if value == nil {
				method = http.MethodDelete
			}
			answers = append(answers, snDo(t, f, first, method, key, value, http.StatusUnprocessableEntity))
		}
		ask(owner, http.MethodPut, key+"?scope="+tfrHome, snConfirm(`{"`+tfrOther+`":"internal"}`))
		ask(owner, http.MethodDelete, key+"?scope="+tfrHome+"&"+twConfirmed, nil)
		all()
		ask(first, http.MethodDelete, key+"?"+twConfirmed, nil)
		all()
		// A row that names nothing but a scope of others: in_effect is about
		// that level alone.
		ask(f.admin, http.MethodPut, key, `{"`+tfrOther+`":"public"}`)
		all()
		if got := snDo(t, f, f.admin, http.MethodGet, key, nil, http.StatusOK)["setting"].(map[string]any)["tenant_rows"]; !reflect.DeepEqual(got, m(`[{"scope":"`+tfrHome+`","value":{"`+tfrOther+`":"public"},"in_effect":true}]`)) {
			t.Errorf("the row that names a scope of others alone: %v", got)
		}
		return answers
	}
	silent := run(`{"` + tfrFloored + `":"internal"}`)
	holds := run(`{"` + tfrFloored + `":"internal","` + tfrOther + `":"credentials","` + snFree + `":"credentials"}`)
	if len(silent) != len(holds) {
		t.Fatalf("%d and %d answers", len(silent), len(holds))
	}
	for i := range silent {
		if !reflect.DeepEqual(silent[i], holds[i]) {
			a, _ := json.Marshal(silent[i])
			b, _ := json.Marshal(holds[i])
			t.Errorf("answer %d tells what the operator holds:\n%s\nbeside a row that does not name the scopes:\n%s", i, b, a)
		}
	}
}

// TestSettingsRowBesideAnUnreadableOperatorRow: while the row at _global cannot
// be read nothing is sent on the floor. The answers say so of that row alone:
// the tenant's rows are read and listed, a scope of others that the own row
// names stays in its value, so writing the value back does not drop it, and no
// answer calls a row of the tenant one that cannot be read.
func TestSettingsRowBesideAnUnreadableOperatorRow(t *testing.T) {
	const key = "/" + settings.ScopeFloorKey
	f := lbSetup(t)
	first := f.key(t, "sn-first-admin", tfrFirst, nil, f.tenant, auth.RoleAdmin)
	row := `{"` + snFree + `":"internal","` + tfrHome + `":"personal"}`
	snDo(t, f, operatorAR(), http.MethodPut, key, `{"`+tfrFloored+`":"internal"}`, http.StatusOK)
	snDo(t, f, first, http.MethodPut, key, `{"`+tfrFirst+`":"personal"}`, http.StatusOK)
	snDo(t, f, f.admin, http.MethodPut, key, row, http.StatusOK)
	lbBreakRow(t, f, settings.ScopeFloorKey, store.GlobalScope, `"{\"`+tfrOther+`\":\"classified\"}"`)
	// What the tenant's rows say, both of them.
	want := map[string]any{snFree: "internal", tfrHome: "personal", tfrFirst: "personal"}
	// The second time with the override layer off: the base has no row then,
	// and the tenant's generation reads the one at _global all the same.
	for _, off := range []string{"", "1"} {
		t.Setenv(settings.EnvDisable, off)
		if err := settings.Reload(t.Context(), f.pool, f.api.cfg); err != nil {
			t.Fatal(err)
		}
		got := snDo(t, f, f.admin, http.MethodGet, key, nil, http.StatusOK)["setting"].(map[string]any)
		rows, _ := got["tenant_rows"].([]any)
		refused, _ := got["refused"].(map[string]any)
		if !reflect.DeepEqual(got["value"], want) || len(rows) != 2 || !reflect.DeepEqual(refused["scopes"], []any{store.GlobalScope}) {
			t.Errorf("GET: %v, rows %v, refused %v; want %v, both rows and _global alone", got["value"], rows, refused, want)
		}
		back, _ := json.Marshal(got["value"])
		resp := snDo(t, f, f.admin, http.MethodPut, key, string(back), http.StatusOK)
		warnings, _ := resp["warnings"].([]any)
		if len(warnings) != 1 || !strings.Contains(warnings[0].(string), "the row at "+store.GlobalScope+" does not take effect") {
			t.Errorf("PUT of what was read warns %v, want the row at _global alone", warnings)
		}
		if previous := resp["previous"].(map[string]any)["value"]; !reflect.DeepEqual(previous, want) || !reflect.DeepEqual(resp["value"], want) {
			t.Errorf("PUT of what was read: %v after %v, want %v", resp["value"], previous, want)
		}
	}
}

// TestSettingsGuestWritesNoFilteredViewBack: an admin's key homed in a scope of
// another tenant reads that tenant's row without the names it does not know,
// the row in tenant_rows as well. What it reads it cannot write back: that
// would drop them (finding N1 of the check of PR #810). The row stays as the
// tenant wrote it. So on every key whose value names scopes and that a tenant
// sets.
func TestSettingsGuestWritesNoFilteredViewBack(t *testing.T) {
	f := lbSetup(t)
	const secret = "tfo:secret"
	host := f.key(t, "sn-host", tfrOther, nil, f.other, auth.RoleAdmin)
	guest := f.key(t, "sn-guest", tfrOther, nil, f.tenant, auth.RoleAdmin)
	rows := map[string]string{
		settings.ScopeFloorKey:  `{"` + tfrOther + `":"personal","` + secret + `":"credentials"}`,
		"scheduler.read_scopes": tfrOther + "," + secret,
		"scheduler.home_scope":  secret,
	}
	for key := range settingNames {
		if info, _ := config.KeyByName(key); info.Tenancy == config.TenancyOverridable && rows[key] == "" {
			t.Errorf("%s names scopes, a tenant sets it, and no row of it is here", key)
		}
	}
	for key, row := range rows {
		t.Run(key, func(t *testing.T) {
			snDo(t, f, host, http.MethodPut, "/"+key, row, http.StatusOK)
			before, _ := scopeRowValue(t, f.pool, key, tfrOther)
			got := snDo(t, f, guest, http.MethodGet, "/"+key, nil, http.StatusOK)
			if b, _ := json.Marshal(got); strings.Contains(string(b), secret) {
				t.Errorf("%s: the guest reads %s", key, b)
			}
			var back any
			switch v := got["setting"].(map[string]any)["value"].(type) {
			case map[string]any: // the floor, as a PUT takes it
				b, _ := json.Marshal(v)
				back = string(b)
			case []any:
				back = v[0]
			default: // a single scope the guest does not know: ""
				back = v
			}
			for _, method := range []string{http.MethodPut, http.MethodDelete} {
				if rec := f.api.as(guest).do(t, method, "/api/settings/"+key, mustBody(back)); rec.Code != http.StatusForbidden || strings.Contains(rec.Body.String(), "tfo:") {
					t.Errorf("%s of %s by the guest: %d %s, want 403 without a scope", method, key, rec.Code, rec.Body.String())
				}
				if now, _ := scopeRowValue(t, f.pool, key, tfrOther); now != before {
					t.Fatalf("%s of %s by the guest: the tenant's row is %s, want %s", method, key, now, before)
				}
			}
		})
	}
}

// mustBody is the body of a PUT of value.
func mustBody(value any) string {
	b, _ := json.Marshal(map[string]any{"value": value})
	return string(b)
}

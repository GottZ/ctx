//go:build integration

package handler

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/GottZ/ctx/internal/auth"
	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/settings"
	"github.com/GottZ/ctx/internal/store"
)

// snFree is a scope no tenant owns: its name is not the caller's either.
const snFree = "snf:free"

// TestSettingsNameNoOtherTenant (#698 point 18, finding L3 of the check of PR
// #810): the operator's value of each key in settingNames names both tenants
// of the fixture. Every answer of the settings routes that a tenant-admin
// gets — GET, the list, PUT with its previous value and its warnings, DELETE,
// a refusal, the history — tells of it what concerns its own tenant, and
// nothing about the other one: no tenant id, no scope, no level. The server
// admin reads all of it.
func TestSettingsNameNoOtherTenant(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	const (
		internal, personal = "internal", "personal"
		credentials        = "credentials" // the operator's level of the other tenant's scope
	)
	f := lbSetup(t)
	op := operatorAR()
	otherAdmin := f.key(t, "sn-other-admin", tfrOther, nil, f.other, auth.RoleAdmin)
	do := func(t *testing.T, who *auth.AuthResult, method, key, body string, want int) *httptest.ResponseRecorder {
		t.Helper()
		rec := f.api.as(who).do(t, method, "/api/settings/"+key, body)
		if rec.Code != want {
			t.Fatalf("%s %s as %s: %d %s, want %d", method, key, who.HomeScope, rec.Code, rec.Body.String(), want)
		}
		return rec
	}
	put := func(v any) string {
		b, _ := json.Marshal(map[string]any{"value": v})
		return string(b)
	}
	// clean fails when an answer for f.admin names the other tenant, one of
	// its scopes or a scope of nobody.
	clean := func(t *testing.T, rec *httptest.ResponseRecorder, what string) *httptest.ResponseRecorder {
		t.Helper()
		for _, name := range []string{f.other, tfrOther, snFree} {
			if strings.Contains(rec.Body.String(), name) {
				t.Errorf("%s names %q: %s", what, name, rec.Body.String())
			}
		}
		return rec
	}
	field := func(t *testing.T, rec *httptest.ResponseRecorder, path ...string) any {
		t.Helper()
		var v any
		if err := json.Unmarshal(rec.Body.Bytes(), &v); err != nil {
			t.Fatalf("decode %s: %v", rec.Body.String(), err)
		}
		for _, p := range path {
			m, _ := v.(map[string]any)
			v = m[p]
		}
		return v
	}
	floor := `{"` + tfrFloored + `":"internal","` + tfrOther + `":"credentials","` + snFree + `":"personal"}`
	keys := []struct {
		key, value string
		all        any // what the server admin reads
		mine       any // what f.admin reads
		theirs     any // what the other tenant's admin reads
		own        any // a value f.admin writes, "" for a global-only key
		written    any // and reads back
	}{
		{key: "archive.tenants", value: f.other + "," + f.tenant,
			all: f.other + "," + f.tenant, mine: f.tenant, theirs: f.other},
		{key: "distill.scope", value: tfrOther, all: tfrOther, mine: "", theirs: tfrOther},
		{key: "scheduler.home_scope", value: tfrOther, all: tfrOther, mine: "", theirs: tfrOther, own: tfrHome, written: tfrHome},
		{key: "scheduler.read_scopes", value: tfrFloored + "," + tfrOther + "," + snFree,
			all: []any{tfrFloored, tfrOther, snFree}, mine: []any{tfrFloored}, theirs: []any{tfrOther},
			own: tfrFirst + "," + tfrHome, written: []any{tfrFirst, tfrHome}},
		{key: settings.ScopeFloorKey, value: floor,
			all:  map[string]any{tfrFloored: internal, tfrOther: credentials, snFree: personal},
			mine: map[string]any{tfrFloored: internal}, theirs: map[string]any{tfrOther: credentials},
			own: `{"` + tfrHome + `":"personal"}`, written: map[string]any{tfrFloored: internal, tfrHome: personal}},
	}
	if len(keys) != len(settingNames) {
		t.Errorf("%d keys here, %d in settingNames", len(keys), len(settingNames))
	}
	for _, k := range keys {
		do(t, op, http.MethodPut, k.key, put(k.value), http.StatusOK)
	}

	for _, k := range keys {
		t.Run(k.key, func(t *testing.T) {
			same := func(what string, got, want any) {
				t.Helper()
				if !reflect.DeepEqual(got, want) {
					t.Errorf("%s: %v, want %v", what, got, want)
				}
			}
			get := func(who *auth.AuthResult) *httptest.ResponseRecorder {
				return do(t, who, http.MethodGet, k.key, "", http.StatusOK)
			}
			same("the server admin's GET", field(t, get(op), "setting", "value"), k.all)
			same("the other tenant's GET", field(t, get(otherAdmin), "setting", "value"), k.theirs)
			same("GET", field(t, clean(t, get(f.admin), "GET"), "setting", "value"), k.mine)

			if k.own == nil {
				// A global-only key: no write, and a row that is at the
				// tenant's scope anyway (an old one, a change in SQL) shows
				// no name either, in its history or when it goes.
				clean(t, do(t, f.admin, http.MethodPut, k.key, put("x"), http.StatusUnprocessableEntity), "the refused PUT")
				clean(t, do(t, f.admin, http.MethodDelete, k.key, "", http.StatusNotFound), "DELETE without a row")
				stray := `"` + tfrHome + `"`
				if k.key == "archive.tenants" {
					stray = `"` + f.other + `, ` + f.tenant + `"`
				}
				lbInsertRow(t, f, k.key, tfrHome, stray)
				rec := clean(t, get(f.admin), "GET beside a row at the tenant's scope")
				if n, _ := field(t, rec, "audit").([]any); len(n) != 1 {
					t.Errorf("the history of the row: %v, want its insert", n)
				}
				same("DELETE", field(t, clean(t, do(t, f.admin, http.MethodDelete, k.key, "", http.StatusOK), "DELETE"), "value"), k.mine)
				clean(t, get(f.admin), "GET after the DELETE")
				return
			}
			rec := clean(t, do(t, f.admin, http.MethodPut, k.key, put(k.own), http.StatusOK), "PUT")
			same("PUT", field(t, rec, "value"), k.written)
			same("PUT, the previous value", field(t, rec, "previous", "value"), k.mine)
			same("GET of the own row", field(t, clean(t, get(f.admin), "GET of the own row"), "setting", "value"), k.written)
			if k.key == settings.ScopeFloorKey {
				clean(t, do(t, f.admin, http.MethodDelete, k.key, "", http.StatusUnprocessableEntity), "the refused DELETE")
			}
			same("DELETE", field(t, clean(t, do(t, f.admin, http.MethodDelete, k.key+"?"+twConfirmed, "", http.StatusOK), "DELETE"), "value"), k.mine)
		})
	}

	t.Run("the_list", func(t *testing.T) {
		rec := f.api.as(f.admin).do(t, http.MethodGet, "/api/settings", "")
		if rec.Code != http.StatusOK {
			t.Fatalf("the list: %d %s", rec.Code, rec.Body.String())
		}
		clean(t, rec, "the list")
		list, _ := field(t, rec, "settings").([]any)
		for _, k := range keys {
			for _, s := range list {
				if m, _ := s.(map[string]any); m["key"] == k.key && !reflect.DeepEqual(m["value"], k.mine) {
					t.Errorf("%s in the list: %v, want %v", k.key, m["value"], k.mine)
				}
			}
		}
	})

	// A floor that names scopes of others in the tenant's own row: the answer
	// says what the row says, never that the operator holds a higher level.
	t.Run("a_guessed_scope", func(t *testing.T) {
		own := map[string]any{tfrOther: "public", tfrFloored: "public"}
		inner, _ := json.Marshal(own)
		want := map[string]any{tfrOther: "public", tfrFloored: internal}
		rec := do(t, f.admin, http.MethodPut, settings.ScopeFloorKey, put(string(inner)), http.StatusOK)
		if got := field(t, rec, "value"); !reflect.DeepEqual(got, want) {
			t.Errorf("PUT answers %v, want %v", got, want)
		}
		if w := rec.Body.String(); !strings.Contains(w, tfrFloored+" stays internal") || strings.Contains(w, tfrOther+" stays") || strings.Contains(w, credentials) {
			t.Errorf("PUT warnings: %s; want the tenant's scope alone", w)
		}
		if got := field(t, do(t, f.admin, http.MethodGet, settings.ScopeFloorKey, "", http.StatusOK), "setting", "value"); !reflect.DeepEqual(got, want) {
			t.Errorf("GET answers %v, want %v", got, want)
		}
		// The effective floor is the operator's all the same.
		cfg := config.NewStore(config.Defaults())
		cfg.SetOverlay(settings.TenantOverlay(f.pool))
		if got := cfg.SnapshotForTenant(t.Context(), tfrHome).Pool.ScopeSensitivityFloor[tfrOther]; string(got) != credentials {
			t.Errorf("the floor in effect at %s is %q, want the operator's", tfrOther, got)
		}
		do(t, f.admin, http.MethodDelete, settings.ScopeFloorKey, "", http.StatusOK)
	})

	// A scope of others in the tenant's own row of a single name or a list is
	// its own word too, and stays; one it would have from the operator goes.
	t.Run("an_own_name", func(t *testing.T) {
		for key, want := range map[string]any{"scheduler.home_scope": tfrOther, "scheduler.read_scopes": []any{tfrOther}} {
			if got := field(t, do(t, f.admin, http.MethodPut, key, put(tfrOther), http.StatusOK), "value"); !reflect.DeepEqual(got, want) {
				t.Errorf("PUT %s answers %v, want %v", key, got, want)
			}
			clean(t, do(t, f.admin, http.MethodDelete, key, "", http.StatusOK), "DELETE "+key)
		}
	})

	// A scope another tenant granted is one the key reads: its name and its
	// floor are the caller's to know, and no other scope of that tenant is.
	t.Run("a_granted_scope", func(t *testing.T) {
		if _, err := store.CreateTenantGrant(t.Context(), f.pool, f.other, tfrFloored, ""); err != nil {
			t.Fatal(err)
		}
		granted := f.key(t, "sn-granted-admin", tfrOther, nil, f.other, auth.RoleAdmin)
		got := field(t, do(t, granted, http.MethodGet, settings.ScopeFloorKey, "", http.StatusOK), "setting", "value")
		if want := (map[string]any{tfrOther: credentials, tfrFloored: internal}); !reflect.DeepEqual(got, want) {
			t.Errorf("GET with the grant: %v, want %v", got, want)
		}
	})

	// A key homed in a scope of another tenant (only a server-admin mints
	// one): the row there is that tenant's, and so are the names in it. The
	// key learns the scope it is homed at and nothing more, from the value as
	// from the history.
	t.Run("a_home_of_another_tenant", func(t *testing.T) {
		guest := f.key(t, "sn-guest-admin", tfrOther, nil, f.tenant, auth.RoleAdmin)
		const secret = "tfo:secret"
		for _, c := range []struct {
			key, row string
			want     any
		}{
			{settings.ScopeFloorKey, `{"` + tfrOther + `":"credentials","` + secret + `":"credentials"}`, map[string]any{tfrFloored: internal, tfrOther: credentials}},
			{"scheduler.read_scopes", tfrOther + "," + secret, []any{tfrOther}},
			{"scheduler.home_scope", secret, ""},
		} {
			rec := do(t, otherAdmin, http.MethodPut, c.key, put(c.row), http.StatusOK)
			if !strings.Contains(rec.Body.String(), secret) {
				t.Errorf("%s: the tenant that owns the row does not read it: %s", c.key, rec.Body.String())
			}
			rec = do(t, guest, http.MethodGet, c.key, "", http.StatusOK)
			if got := field(t, rec, "setting", "value"); !reflect.DeepEqual(got, c.want) {
				t.Errorf("%s: the guest reads %v, want %v", c.key, got, c.want)
			}
			if n, _ := field(t, rec, "audit").([]any); len(n) == 0 || strings.Contains(rec.Body.String(), secret) {
				t.Errorf("%s: the guest's answer has %d entries and names %s: %s", c.key, len(n), secret, rec.Body.String())
			}
			do(t, otherAdmin, http.MethodDelete, c.key+"?"+twConfirmed, "", http.StatusOK)
		}
	})

	// The operator's row cannot be read, and the reason it gives names a
	// scope: a refused write of the tenant gives the reason of its own value.
	t.Run("a_refusal", func(t *testing.T) {
		lbBreakRow(t, f, settings.ScopeFloorKey, store.GlobalScope, `"{\"`+tfrOther+`\":\"classified\"}"`)
		rec := clean(t, do(t, f.admin, http.MethodPut, settings.ScopeFloorKey, put(`{"`+tfrHome+`":"bogus"}`), http.StatusUnprocessableEntity), "the refusal")
		if !strings.Contains(rec.Body.String(), "bogus") {
			t.Errorf("the refusal does not name the value written: %s", rec.Body.String())
		}
	})

	// The operator's row has two levels that cannot be read: each build quotes
	// one of them, not always the same, so the finding of the build with the
	// write is new to the one without. It is no warning of this write.
	t.Run("a_warning_about_the_operators_row", func(t *testing.T) {
		lbBreakRow(t, f, settings.ScopeFloorKey, store.GlobalScope, `"{\"`+tfrOther+`\":\"classified\",\"`+snFree+`\":\"secret\"}"`)
		for range 20 {
			clean(t, do(t, f.admin, http.MethodPut, "query.translate", put("auto"), http.StatusOK), "a PUT of another key")
			clean(t, do(t, f.admin, http.MethodPut, settings.ScopeFloorKey, put(`{"`+tfrHome+`":"personal"}`), http.StatusOK), "a PUT of the floor")
			if t.Failed() {
				return
			}
		}
	})
}

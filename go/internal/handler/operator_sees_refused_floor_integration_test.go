//go:build integration

// Issue #750, B4 of the check of #762: what the operator sees while a _global
// row on a sensitivity bound key cannot be read and every send on it stands.
// GET /api/settings showed the operator the default ({} from "default" for
// the floor), a valid tenant PUT answered 200 without a warning, and /health
// stayed ok.
//
// Fixture: lbSetup. The operator's row is written through PUT /api/settings
// and broken by SQL afterwards; the API's configuration store reloads as the
// listener does. The start that does not read the settings is the
// production one (settings.Bootstrap on a context that ended first).
//
// RED before the change (5575739e): every case but the controls (the field
// refused, the PUT warning, sensitivity_floor on /health and its degraded
// status, the sensitivity_floor section of /api/status).
//
//	go test -tags=integration ./internal/handler/ -run TestOperatorSeesARefusedSensitivityRow -count=1 -v
package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/GottZ/ctx/internal/auth"
	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/schemacontract"
	"github.com/GottZ/ctx/internal/settings"
	"github.com/GottZ/ctx/internal/store"
)

// osHealth is /health over cs with reachable backends and a schema contract
// that holds, decoded.
func osHealth(t *testing.T, f *tfrFixture, cs ConfigStore) (status, floor string) {
	t.Helper()
	schemacontract.StoreReport(schemacontract.Report{Status: schemacontract.StatusOK, Mode: schemacontract.ModeWarn})
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }))
	t.Cleanup(up.Close)
	rec := httptest.NewRecorder()
	NewHealthHandler(f.pool, cs, healthTestPool(up.URL, up.URL, up.URL), nil).Health(rec, httptest.NewRequest(http.MethodGet, "/health", nil))
	var body struct {
		Status           string `json:"status"`
		SensitivityFloor string `json:"sensitivity_floor"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode /health %s: %v", rec.Body.String(), err)
	}
	return body.Status, body.SensitivityFloor
}

// osStatusFloor is the sensitivity_floor section of the server admin's
// /api/status frame over cs ("" when absent).
func osStatusFloor(t *testing.T, f *tfrFixture, cs *config.Store) string {
	t.Helper()
	col := NewStatusCollector(f.pool, backends.NewPool(nil, nil), fakeDreamMode{}, cs, nil, nil)
	b, err := json.Marshal(col.refreshForBroadcast(context.Background()))
	if err != nil {
		t.Fatal(err)
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(b, &top); err != nil {
		t.Fatal(err)
	}
	return string(top["sensitivity_floor"])
}

// osRefused is the refused field of GET /api/settings/{key} as ar.
type osRefused struct {
	Scopes         []string `json:"scopes"`
	SettingsUnread bool     `json:"settings_unread"`
}

func osGetRefused(t *testing.T, f *tfrFixture, key string) *osRefused {
	t.Helper()
	return osGetRefusedAs(t, f, operatorAR(), key)
}

// osGetRefusedAs is osGetRefused as ar.
func osGetRefusedAs(t *testing.T, f *tfrFixture, ar *auth.AuthResult, key string) *osRefused {
	t.Helper()
	rec := f.api.as(ar).do(t, http.MethodGet, "/api/settings/"+key, "")
	var get struct {
		Setting struct {
			Refused *osRefused `json:"refused"`
		} `json:"setting"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &get); err != nil || rec.Code != http.StatusOK {
		t.Fatalf("GET %s: status %d, body %s (%v)", key, rec.Code, rec.Body.String(), err)
	}
	return get.Setting.Refused
}

func TestOperatorSeesARefusedSensitivityRow(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	floorKey := settings.ScopeFloorKey

	t.Run("unreadable_global_row", func(t *testing.T) {
		f := lbSetup(t)
		f.setGlobal(t, map[string]string{tfrFloored: string(backends.SensInternal)})
		// Control: readable rows show nothing.
		if r := osGetRefused(t, f, floorKey); r != nil {
			t.Fatalf("premise: a readable row shows refused %+v", r)
		}
		st, fl := osHealth(t, f, f.api.cfg)
		if st != "ok" {
			t.Fatalf("premise: /health over readable rows is %s, want ok", st)
		}
		if fl != "ok" {
			t.Errorf("/health over readable rows carries sensitivity_floor %q, want ok", fl)
		}
		if got := osStatusFloor(t, f, f.api.cfg); got != "" {
			t.Fatalf("premise: /api/status carries sensitivity_floor %s over readable rows", got)
		}

		lbBreakRow(t, f, floorKey, store.GlobalScope, `"{\"`+tfrFloored+`\":\"bogus\"}"`)
		if err := settings.Reload(context.Background(), f.pool, f.api.cfg); err != nil {
			t.Fatal(err)
		}
		r := osGetRefused(t, f, floorKey)
		if r == nil || len(r.Scopes) != 1 || r.Scopes[0] != store.GlobalScope || r.SettingsUnread {
			t.Errorf("GET %s as the operator: refused %+v, want scopes [_global], settings_unread false", floorKey, r)
		}
		rec := f.api.as(operatorAR()).do(t, http.MethodGet, "/api/settings", "")
		var list struct {
			Settings []struct {
				Key     string     `json:"key"`
				Refused *osRefused `json:"refused"`
			} `json:"settings"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil || rec.Code != http.StatusOK {
			t.Fatalf("GET /api/settings: status %d, body %s (%v)", rec.Code, rec.Body.String(), err)
		}
		listed := false
		for _, s := range list.Settings {
			listed = listed || s.Key == floorKey
			if s.Key == floorKey && s.Refused == nil {
				t.Errorf("GET /api/settings: %s carries no refused field", floorKey)
			}
			if s.Key != floorKey && s.Refused != nil {
				t.Errorf("GET /api/settings: %s carries refused %+v without a refused row", s.Key, s.Refused)
			}
		}
		if !listed {
			t.Errorf("GET /api/settings: no %s in a list of %d", floorKey, len(list.Settings))
		}

		// A valid tenant write beside it: 200, and a warning that names the
		// scope whose row does not take effect.
		inner, _ := json.Marshal(map[string]string{tfrFloored: string(backends.SensCredentials)})
		body, _ := json.Marshal(map[string]any{"value": string(inner)})
		rec = f.api.as(f.admin).do(t, http.MethodPut, "/api/settings/"+floorKey, string(body))
		var put struct {
			Warnings []string `json:"warnings"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &put); err != nil || rec.Code != http.StatusOK {
			t.Fatalf("tenant PUT: status %d, body %s (%v)", rec.Code, rec.Body.String(), err)
		}
		if !slicesContainsSubstring(put.Warnings, "row at _global does not take effect") {
			t.Errorf("tenant PUT beside an unreadable _global row warns %q, want the _global row named", put.Warnings)
		}
		// On the floor nothing is sent; it holds no level in place of the
		// row, as a default sensitivity does (#750, after #766).
		if !slicesContainsSubstring(put.Warnings, "nothing is sent on it") || slicesContainsSubstring(put.Warnings, "holds credentials") {
			t.Errorf("tenant PUT beside an unreadable _global floor row warns %q; want nothing sent on it, no credentials held", put.Warnings)
		}

		if st, fl := osHealth(t, f, f.api.cfg); st != "degraded" || fl != "unreadable" {
			t.Errorf("/health is %s with sensitivity_floor %q, want degraded, unreadable", st, fl)
		}
		if got := osStatusFloor(t, f, f.api.cfg); got != `{"refused":[{"key":"pool.scope_sensitivity_floor","scope":"_global"}],"settings_unread":false}` {
			t.Errorf("/api/status sensitivity_floor = %s", got)
		}
	})

	// A tenant's own row that cannot be read, no generation of the tenant
	// built: its sends stand and so do the passes over every scope, and up to
	// 5.103.123 the log alone said so. A row beside it that can be read, and an
	// unreadable one on another key, do not count.
	t.Run("unreadable_tenant_row", func(t *testing.T) {
		f := lbSetup(t)
		f.setFloor(t, f.admin, map[string]string{tfrFloored: string(backends.SensInternal)}, tfrHome)
		if st, fl := osHealth(t, f, f.api.cfg); st != "ok" || fl != "ok" {
			t.Fatalf("premise: /health over readable tenant rows is %s, %s", st, fl)
		}
		if got := osStatusFloor(t, f, f.api.cfg); got != "" {
			t.Fatalf("premise: /api/status carries sensitivity_floor %s over readable tenant rows", got)
		}
		lbBreakRow(t, f, floorKey, tfrHome, `"{\"`+tfrFloored+`\":\"bogus\"}"`)
		if _, err := f.pool.Exec(context.Background(), `INSERT INTO context_settings (key, scope, value) VALUES
			('pool.default_block_sensitivity', $1, '"bogus"'), ('pool.llm_audit_min_sensitivity', $1, '"internal"'), ('rerank.enabled', $1, '"bogus"')`, tfrOther); err != nil {
			t.Fatal(err)
		}
		cs := bootStore(t, f, false, true)
		if st, fl := osHealth(t, f, cs); st != "degraded" || fl != "unreadable" {
			t.Errorf("/health is %s with sensitivity_floor %q, want degraded, unreadable", st, fl)
		}
		if got, want := osStatusFloor(t, f, cs), `{"refused":[{"key":"pool.default_block_sensitivity","scope":"`+tfrOther+`"},{"key":"pool.scope_sensitivity_floor","scope":"`+tfrHome+`"}],"settings_unread":false}`; got != want {
			t.Errorf("/api/status sensitivity_floor = %s, want %s", got, want)
		}
		// Fixed by hand, past the API: the next look sees it.
		if _, err := f.pool.Exec(context.Background(), `UPDATE context_settings SET value = CASE key WHEN $1 THEN '"{}"'::jsonb ELSE '"internal"'::jsonb END
			WHERE key IN ($1, 'pool.default_block_sensitivity') AND scope <> '_global'`, floorKey); err != nil {
			t.Fatal(err)
		}
		if st, fl := osHealth(t, f, cs); st != "ok" || fl != "ok" {
			t.Errorf("/health after the rows were fixed is %s, %s; want ok, ok", st, fl)
		}
	})

	// A tenant PUT on a scalar key whose _global row cannot be read: the
	// current value is credentials because of the refusal, not because the
	// operator set it; the guard's refusal and the warnings say so, and no
	// warning calls credentials the _global value.
	t.Run("put_beside_an_unreadable_scalar_row", func(t *testing.T) {
		f := lbSetup(t)
		const key = "pool.default_query_sensitivity"
		body := func(v string, confirm bool) string {
			b, _ := json.Marshal(map[string]any{"value": v, "confirm_sensitivity_downgrade": confirm})
			return string(b)
		}
		if rec := f.api.as(operatorAR()).do(t, http.MethodPut, "/api/settings/"+key, body("personal", false)); rec.Code != http.StatusOK {
			t.Fatalf("operator PUT: status %d, body %s", rec.Code, rec.Body.String())
		}
		lbBreakRow(t, f, key, store.GlobalScope, `"bogus"`)
		if err := settings.Reload(context.Background(), f.pool, f.api.cfg); err != nil {
			t.Fatal(err)
		}
		rec := f.api.as(f.admin).do(t, http.MethodPut, "/api/settings/"+key, body("internal", false))
		if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), "does not take effect") {
			t.Errorf("tenant PUT without confirm: status %d, body %s; want 422 saying the current credentials come from a row that does not take effect", rec.Code, rec.Body.String())
		}
		rec = f.api.as(f.admin).do(t, http.MethodPut, "/api/settings/"+key, body("internal", true))
		var put struct {
			Warnings []string `json:"warnings"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &put); err != nil || rec.Code != http.StatusOK {
			t.Fatalf("tenant PUT with confirm: status %d, body %s (%v)", rec.Code, rec.Body.String(), err)
		}
		if !slicesContainsSubstring(put.Warnings, "row at _global does not take effect") {
			t.Errorf("warnings %q do not name the _global row that does not take effect", put.Warnings)
		}
		if slicesContainsSubstring(put.Warnings, "stays credentials") {
			t.Errorf("warnings %q call credentials the _global value; it comes from the refusal", put.Warnings)
		}
		// A default sensitivity holds credentials and its sends go on (#750,
		// after #766): the warning does not say that nothing is sent.
		if slicesContainsSubstring(put.Warnings, "nothing is sent") || !slicesContainsSubstring(put.Warnings, "holds credentials") {
			t.Errorf("warnings %q; want the default sensitivity named as holding credentials, not as sending nothing", put.Warnings)
		}
	})

	// A start that did not read the settings: every sensitivity bound key is
	// refused at _global, settings_unread says why; a reload lifts it.
	t.Run("unread_start", func(t *testing.T) {
		f := lbSetup(t)
		// tfr's admin keeps a floor row of its own: its request generation is
		// built from the rows, not the stopped base.
		f.setFloor(t, f.admin, map[string]string{tfrFloored: string(backends.SensInternal)}, tfrHome)
		envCfg, envIssues := config.FromEnv()
		envIssues = append(envIssues, config.Validate(envCfg)...)
		cctx, cancel := context.WithCancel(context.Background())
		cancel()
		boot, _ := settings.Bootstrap(cctx, f.pool, envCfg, envIssues)
		cs := config.NewStore(boot)
		cs.SetOverlay(settings.TenantOverlay(f.pool))
		if st, fl := osHealth(t, f, cs); st != "degraded" || fl != "unreadable" {
			t.Errorf("/health after an unread start is %s with sensitivity_floor %q, want degraded, unreadable", st, fl)
		}
		// No scope: the start read no row, so it can name none.
		want := `{"refused":[{"key":"pool.default_query_sensitivity"},{"key":"pool.default_block_sensitivity"},` +
			`{"key":"pool.scope_sensitivity_floor"},{"key":"pool.llm_audit_min_sensitivity"}],"settings_unread":true}`
		if got := osStatusFloor(t, f, cs); got != want {
			t.Errorf("/api/status sensitivity_floor after an unread start = %s, want %s", got, want)
		}
		// The settings API over that store: the operator sees the floor key
		// refused without a refused row, and why.
		api := &tenantAPI{cfg: cs, pool: f.pool}
		router := chi.NewRouter()
		router.Use(func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				next.ServeHTTP(w, req.WithContext(context.WithValue(req.Context(), authResultKey, api.ar)))
			})
		})
		MountSettings(router, NewSettingsHandler(f.pool, cs))
		api.router = router
		saved := f.api
		f.api = api
		r := osGetRefused(t, f, floorKey)
		// The tenant admin's own generation reads its rows and holds no
		// refusal, yet its sends on the floor stand (every fold reads the
		// stopped base): it sees the stop as well.
		rt := osGetRefusedAs(t, f, f.admin, floorKey)
		f.api = saved
		if r == nil || len(r.Scopes) != 0 || !r.SettingsUnread {
			t.Errorf("GET %s after an unread start: refused %+v, want no scopes and settings_unread true", floorKey, r)
		}
		if rt == nil || !rt.SettingsUnread {
			t.Errorf("GET %s as a tenant admin with a row of its own after an unread start: refused %+v, want settings_unread true", floorKey, rt)
		}
		if err := settings.Reload(context.Background(), f.pool, cs); err != nil {
			t.Fatal(err)
		}
		if st, fl := osHealth(t, f, cs); st != "ok" || fl != "ok" {
			t.Errorf("/health after the reload is %s with sensitivity_floor %q, want ok, ok", st, fl)
		}
	})
}

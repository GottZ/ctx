//go:build integration

// Issue #750, the owner's decision of 2026-12-19: a floor the operator sets on
// pool.scope_sensitivity_floor at _global is a lower bound. A tenant makes its
// scopes stricter with a row of its own; it cannot take a scope below the
// operator's level, neither by naming it lower nor by leaving it out of its
// map. Before, a tenant row replaced the _global map (precedence per key) in
// every generation built with it: the configuration a request of a key with
// that home scope gets, and the configuration the owner fold reads for the
// tenant.
//
// Issue #758: a stored floor row whose value the binary cannot read (an
// unknown level, a value that is not a JSON scalar) counted as no floor: the
// generation built, its floor was the next scope's, the environment's or the
// default, and the owner fold took it.
//
// Fixture: tenant tfr owns tfr:a (its configuration scope), tfr:m and tfr:x;
// tenant tfo owns tfo:o and reads tfr:x through a grant. The operator floors
// tfr:x and private to internal through PUT /api/settings as a server admin
// (the row lands at _global); the tenant admins write through the same API.
// The rows #758 needs are written past the API, by SQL, as a rollback to an
// older image or a manual write leaves them. The configurations are the
// production config.Store as boot builds it (the environment plus the _global
// rows, settings.Reload) with the production tenant overlay.
//
// RED before the change (origin/root 87cfed51). Lower bound: the stage of
// the key whose home is the configuration scope (config_row_lower,
// config_row_omits, arm on and off) and its embed on the wire; the request
// generation of every key whose home holds a row; the grantee floor; the
// settings API answer (value and warning). #758: every stage (no error,
// public) and the wire (the public-only embed backend receives the block, the
// public-only synthesis backend answers), for a row of an unknown level, a row
// that is not a scalar, a _global row of an unknown level and a row at a
// key's home scope no tenant owns. The controls pass before and after.
//
//	go test -tags=integration ./internal/handler/ -run 'TestGlobalFloorIsALowerBound|TestFloorRowThatDidNotTakeEffect' -count=1 -v
package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/GottZ/ctx/internal/auth"
	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/settings"
	"github.com/GottZ/ctx/internal/store"
)

const lbUnowned = "lbl:home" // a scope no tenant owns, the home of one reader

// lbSetup is tfrSetup over a clean environment: the configurations are built
// from it (lbStore), so no variable of the host may reach them.
func lbSetup(t *testing.T) *tfrFixture {
	t.Helper()
	for _, v := range config.EnvVars() {
		t.Setenv(v, "")
	}
	t.Setenv(settings.EnvDisable, "")
	return tfrSetup(t)
}

// lbStore is the production config.Store as boot builds it: the environment
// plus the _global rows (settings.Reload), with the production tenant
// overlay. armOn sets embed_backfill.interval through the environment, so the
// base and every tenant generation read the same.
func lbStore(t *testing.T, f *tfrFixture, armOn bool) *config.Store {
	t.Helper()
	interval := "0"
	if armOn {
		interval = "15"
	}
	t.Setenv("CTX_EMBED_BACKFILL_INTERVAL", interval)
	envCfg, envIssues := config.FromEnv()
	envIssues = append(envIssues, config.Validate(envCfg)...)
	if config.HasErrors(envIssues) {
		t.Fatalf("env fixture invalid: %v", envIssues)
	}
	cs := config.NewStore(envCfg)
	if err := settings.Reload(context.Background(), f.pool, cs); err != nil {
		t.Fatalf("reload: %v", err)
	}
	cs.SetOverlay(settings.TenantOverlay(f.pool))
	return cs
}

// lbPublicQuestions is publicQuestions for lbStore, with the default of a key
// at home in tfr, in tfo or in lbUnowned at credentials: a step that takes it in
// place of the request's level does not run at public.
func (f *tfrFixture) lbPublicQuestions(t *testing.T) {
	t.Helper()
	f.publicQuestions(t)
	for _, home := range []string{tfrFirst, tfrHome, tfrFloored, tfrOther, lbUnowned} {
		qlSetDefault(t, f.pool, home, backends.SensCredentials)
	}
}

// lbStage is the level at which the query path sends a public block of scope
// on for the key ar (backfillFloor over its read scopes, the caller's floor
// from its own configuration), or the fold's error.
func lbStage(t *testing.T, f *tfrFixture, ar *auth.AuthResult, scope string, everyScope bool) (backends.Sensitivity, error) {
	t.Helper()
	cs := lbStore(t, f, !everyScope)
	keyCtx := context.WithValue(context.Background(), authResultKey, ar)
	h := NewQueryHandler(f.pool, cs, nil, nil, f.reg, nil)
	floor, err := h.backfillFloor(keyCtx, cs.SnapshotForRequest(keyCtx).Pool.ScopeSensitivityFloor, ar.ReadScopes, everyScope)
	if err != nil {
		return "", err
	}
	return floor.Apply(backends.SensPublic, scope), nil
}

// lbRequestFloor is the level the request generation of ar applies to a
// public block of scope: what every reader of that generation reads.
func lbRequestFloor(t *testing.T, f *tfrFixture, ar *auth.AuthResult, scope string) backends.Sensitivity {
	t.Helper()
	cs := lbStore(t, f, true)
	keyCtx := context.WithValue(context.Background(), authResultKey, ar)
	return cs.SnapshotForRequest(keyCtx).Pool.ScopeSensitivityFloor.Apply(backends.SensPublic, scope)
}

// lbQuery runs one POST /api/query as ar against a public-only embed backend
// and, when synth is set, a public-only synthesis backend, both on rec.
func lbQuery(t *testing.T, f *tfrFixture, rec *ownfRecorder, ar *auth.AuthResult, armOn, synth bool, q string) string {
	t.Helper()
	f.lbPublicQuestions(t)
	rows := []backends.Backend{
		{ID: "e", Name: "lb-embed", Host: rec.srv.URL, Protocol: backends.ProtocolOllama,
			Model: "test-embed", Trust: backends.TrustPublic, Enabled: true, Priority: 1,
			Roles: []string{backends.RoleEmbed}},
		{ID: "t", Name: "lb-translate", Host: rec.srv.URL, Protocol: backends.ProtocolOllama,
			Model: "test-chat", Trust: backends.TrustFull, Enabled: true, Priority: 1,
			Roles: []string{backends.RoleTranslate}},
	}
	if synth {
		rows = append(rows, backends.Backend{ID: "s", Name: "lb-synthesis", Host: rec.srv.URL, Protocol: backends.ProtocolOllama,
			Model: "test-chat", Trust: backends.TrustPublic, Enabled: true, Priority: 1,
			NumCtx: 8192, Roles: []string{backends.RoleSynthesis}})
	}
	bpool := backends.NewPool(nil, nil)
	bpool.SeedSnapshotForTest(rows)
	h := NewQueryHandler(f.pool, lbStore(t, f, armOn), bpool, nil, f.reg, snapshotTestAdmitter(t))
	raw, _ := json.Marshal(map[string]any{"query": q, "synthesize": synth, "sensitivity": "public"})
	keyCtx := context.WithValue(context.Background(), authResultKey, ar)
	req := httptest.NewRequest(http.MethodPost, "/api/query", strings.NewReader(string(raw))).WithContext(keyCtx)
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.HandleQuery(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("query as %s: status %d, body %s", ar.HomeScope, w.Code, w.Body.String())
	}
	return strings.TrimSpace(w.Body.String())
}

// setGlobal floors scopes at _global as the operator, through the API.
func (f *tfrFixture) setGlobal(t *testing.T, floor map[string]string) {
	t.Helper()
	f.setFloor(t, operatorAR(), floor, store.GlobalScope)
}

// lbBreakRow sets the value of the row on key at scope, past the API.
func lbBreakRow(t *testing.T, f *tfrFixture, key, scope, value string) {
	t.Helper()
	tag, err := f.pool.Exec(context.Background(),
		`UPDATE context_settings SET value = $3::jsonb WHERE key = $1 AND scope = $2`, key, scope, value)
	if err != nil || tag.RowsAffected() != 1 {
		t.Fatalf("premise: break the row of %s at %s: %v (%d rows)", key, scope, err, tag.RowsAffected())
	}
}

// lbInsertRow writes a row on key at scope, past the API.
func lbInsertRow(t *testing.T, f *tfrFixture, key, scope, value string) {
	t.Helper()
	if _, err := f.pool.Exec(context.Background(),
		`INSERT INTO context_settings (key, scope, value) VALUES ($1, $2, $3::jsonb)`, key, scope, value); err != nil {
		t.Fatalf("premise: insert the row of %s at %s: %v", key, scope, err)
	}
}

func TestGlobalFloorIsALowerBound(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	internal := string(backends.SensInternal)
	public := string(backends.SensPublic)

	// The tenant's configuration row names the scope lower, or leaves it out.
	// Every reader of tfr:x keeps the operator's internal; the key whose home
	// is the configuration scope read the tenant's row in place of the
	// operator's on both arm modes.
	for _, c := range []struct {
		name string
		row  map[string]string
	}{
		{"config_row_lower", map[string]string{tfrFloored: public}},
		{"config_row_omits", map[string]string{"tfr:y": string(backends.SensPersonal)}},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := lbSetup(t)
			f.setGlobal(t, map[string]string{tfrFloored: internal})
			firstAdmin := f.key(t, "tfr-admin-a", tfrFirst, []string{tfrFloored}, f.tenant, auth.RoleAdmin)
			f.setFloor(t, firstAdmin, c.row, tfrFirst)
			readers := []struct {
				name string
				ar   *auth.AuthResult
			}{
				{"configuration_scope_key", firstAdmin},
				{"other_key_same_tenant", f.key(t, "tfr-x", tfrFloored, nil, f.tenant, auth.RoleMember)},
				{"granted_other_tenant", f.grantedReader(t, tfrFloored)},
			}
			for _, r := range readers {
				for _, m := range armModes {
					got, err := lbStage(t, f, r.ar, tfrFloored, m.everyScope)
					if err != nil {
						t.Fatalf("%s, %s: %v", r.name, m.name, err)
					}
					if got != backends.SensInternal {
						t.Errorf("%s, %s: a public block of %s goes on at %s, want internal (the operator's floor)", r.name, m.name, tfrFloored, got)
					}
				}
			}
		})
	}

	// Every reader of a generation reads the bound: the request generation of
	// a key whose home scope holds a row lower than the operator's (the
	// configuration scope, another scope of the tenant, a scope of the default
	// tenant), and the grantee floor of a grant read from it.
	t.Run("request_generation", func(t *testing.T) {
		f := lbSetup(t)
		f.setGlobal(t, map[string]string{tfrFloored: internal, "private": internal})
		firstAdmin := f.key(t, "tfr-admin-a", tfrFirst, []string{tfrFloored}, f.tenant, auth.RoleAdmin)
		f.setFloor(t, firstAdmin, map[string]string{tfrFloored: public}, tfrFirst)
		f.setFloor(t, f.admin, map[string]string{tfrFloored: public}, tfrHome)
		f.setFloor(t, f.defAdm, map[string]string{"private": public}, "private")
		for _, r := range []struct {
			name  string
			ar    *auth.AuthResult
			scope string
		}{
			{"home_at_the_configuration_scope", firstAdmin, tfrFloored},
			{"home_at_another_scope", f.admin, tfrFloored},
			{"default_tenant_home", f.defAdm, "private"},
		} {
			if got := lbRequestFloor(t, f, r.ar, r.scope); got != backends.SensInternal {
				t.Errorf("%s: the request generation floors %s at %s, want internal (the operator's floor)", r.name, r.scope, got)
			}
		}
		cs := lbStore(t, f, true)
		keyCtx := context.WithValue(context.Background(), authResultKey, f.admin)
		h := NewQueryHandler(f.pool, cs, nil, nil, f.reg, nil)
		if got := h.granteeScopeFloor(keyCtx, f.tenant, cs.SnapshotForRequest(keyCtx).Pool.ScopeSensitivityFloor); got != backends.SensInternal {
			t.Errorf("grantee floor of tfr for its key with home %s = %s, want internal (the operator's floor on tfr:x)", tfrHome, got)
		}
	})

	// On the wire: the key whose home is the configuration scope, a public-only
	// embed backend. Without the operator's floor the block goes there (the
	// premise that the query path reaches it at all).
	for _, withGlobal := range []bool{false, true} {
		for _, armOn := range []bool{true, false} {
			name := "embed_configuration_scope_key"
			if !withGlobal {
				name = "embed_control_no_operator_floor"
			}
			if armOn {
				name += "_arm_on"
			} else {
				name += "_arm_off"
			}
			t.Run(name, func(t *testing.T) {
				f, rec := lbSetup(t), ownfNewRecorder(t)
				if withGlobal {
					f.setGlobal(t, map[string]string{tfrFloored: internal})
				}
				firstAdmin := f.key(t, "tfr-admin-a", tfrFirst, []string{tfrFloored}, f.tenant, auth.RoleAdmin)
				f.setFloor(t, firstAdmin, map[string]string{tfrFloored: public}, tfrFirst)
				lbQuery(t, f, rec, firstAdmin, armOn, false, bw2GoldenQuery)
				reached := rec.received(tfrTitle) || f.embedded(t, tfrTitle)
				if !withGlobal && !reached {
					t.Fatal("premise: without the operator's floor the query path embeds the block for this key")
				}
				if withGlobal && reached {
					t.Errorf("a public-only embed backend received %q, which the operator floored to internal at _global", tfrTitle)
				}
			})
		}
	}

	// What the tenant admin sees: a PUT below the operator's level is
	// accepted, the row holds what was written, the answer's value is the
	// effective map and a warning names the scope the operator's level holds;
	// GET shows the same effective value.
	t.Run("settings_api", func(t *testing.T) {
		f := lbSetup(t)
		f.setGlobal(t, map[string]string{tfrFloored: internal})
		inner, _ := json.Marshal(map[string]string{tfrFloored: public, "tfr:y": string(backends.SensPersonal)})
		body, _ := json.Marshal(map[string]any{"value": string(inner)})
		rec := f.api.as(f.admin).do(t, http.MethodPut, "/api/settings/"+settings.ScopeFloorKey, string(body))
		if rec.Code != http.StatusOK {
			t.Fatalf("PUT as the tenant admin: status %d, body %s (a value below the operator's is accepted)", rec.Code, rec.Body.String())
		}
		var put struct {
			Value    map[string]string `json:"value"`
			Source   string            `json:"source"`
			Warnings []string          `json:"warnings"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &put); err != nil {
			t.Fatalf("decode %s: %v", rec.Body.String(), err)
		}
		if row := lbRowFloor(t, f, tfrHome); row[tfrFloored] != public {
			t.Errorf("the row at %s holds %v, want the value as written (tfr:x public)", tfrHome, row)
		}
		if put.Value[tfrFloored] != internal || put.Value["tfr:y"] != string(backends.SensPersonal) || put.Source != "tenant" {
			t.Errorf("PUT answers value %v source %q, want the effective map (tfr:x internal, tfr:y personal) from tenant", put.Value, put.Source)
		}
		if !slicesContainsSubstring(put.Warnings, tfrFloored+" stays internal") {
			t.Errorf("PUT warnings %q do not name %s and the operator's level that holds", put.Warnings, tfrFloored)
		}
		rec = f.api.as(f.admin).do(t, http.MethodGet, "/api/settings/"+settings.ScopeFloorKey, "")
		var get struct {
			Setting struct {
				Value  map[string]string `json:"value"`
				Source string            `json:"source"`
			} `json:"setting"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &get); err != nil {
			t.Fatalf("decode %s: %v", rec.Body.String(), err)
		}
		if get.Setting.Value[tfrFloored] != internal || get.Setting.Source != "tenant" {
			t.Errorf("GET answers %v from %q, want the effective tfr:x internal from tenant", get.Setting.Value, get.Setting.Source)
		}
		// Control: a value at or above the operator's gets no warning.
		inner, _ = json.Marshal(map[string]string{tfrFloored: string(backends.SensCredentials), "tfr:y": string(backends.SensPersonal)})
		body, _ = json.Marshal(map[string]any{"value": string(inner)})
		rec = f.api.as(f.admin).do(t, http.MethodPut, "/api/settings/"+settings.ScopeFloorKey, string(body))
		if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "stays") {
			t.Errorf("PUT credentials: status %d, body %s; want 200 without the lower-bound warning", rec.Code, rec.Body.String())
		}
	})
}

// lbRowFloor is the floor map the row at scope holds.
func lbRowFloor(t *testing.T, f *tfrFixture, scope string) map[string]string {
	t.Helper()
	raw, ok := scopeRowValue(t, f.pool, settings.ScopeFloorKey, scope)
	if !ok {
		t.Fatalf("premise: no floor row at %s", scope)
	}
	var inner string
	var m map[string]string
	if err := json.Unmarshal([]byte(raw), &inner); err != nil {
		t.Fatalf("row at %s: %v", scope, err)
	}
	if err := json.Unmarshal([]byte(inner), &m); err != nil {
		t.Fatalf("row at %s: %v", scope, err)
	}
	return m
}

func slicesContainsSubstring(list []string, sub string) bool {
	for _, s := range list {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}

func TestFloorRowThatDidNotTakeEffect(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	internal := string(backends.SensInternal)

	// The row at tfr:m floors tfr:x; its value is then broken past the API.
	// The fold reads the row's generation, which builds, and its floor is not
	// the row's: the readers of tfr:x get an error, never public.
	for _, c := range []struct{ name, value string }{
		{"unknown_level", `"{\"` + tfrFloored + `\":\"bogus\"}"`},
		{"not_a_scalar", `{"` + tfrFloored + `":"internal"}`},
	} {
		t.Run("stage_"+c.name, func(t *testing.T) {
			f := lbSetup(t)
			f.setFloor(t, f.admin, map[string]string{tfrFloored: internal}, tfrHome)
			lbBreakRow(t, f, settings.ScopeFloorKey, tfrHome, c.value)
			for _, r := range []struct {
				name string
				ar   *auth.AuthResult
			}{
				{"other_key_same_tenant", f.key(t, "tfr-x", tfrFloored, nil, f.tenant, auth.RoleMember)},
				{"granted_other_tenant", f.grantedReader(t, tfrFloored)},
			} {
				for _, m := range armModes {
					got, err := lbStage(t, f, r.ar, tfrFloored, m.everyScope)
					if err == nil {
						t.Errorf("%s, %s: the fold answered %s for a public block of %s; want an error, the row's value could not be read", r.name, m.name, got, tfrFloored)
					}
				}
			}
		})
	}

	// Through the API: a tenant admin's PUT of a value the binary cannot read
	// is a 422, also beside the operator's row (the candidate reads every row
	// of the key, and the _global row's source is "settings"), and no row is
	// stored. That keeps the state above out of the API's reach.
	for _, withGlobal := range []bool{false, true} {
		name := "put_unreadable_value_no_operator_row"
		if withGlobal {
			name = "put_unreadable_value_beside_the_operator_row"
		}
		t.Run(name, func(t *testing.T) {
			f := lbSetup(t)
			if withGlobal {
				f.setGlobal(t, map[string]string{tfrFloored: internal})
			}
			for _, value := range []string{`{"` + tfrFloored + `":"bogus"}`, "internal", `["internal"]`} {
				body, _ := json.Marshal(map[string]any{"value": value})
				rec := f.api.as(f.admin).do(t, http.MethodPut, "/api/settings/"+settings.ScopeFloorKey, string(body))
				if rec.Code != http.StatusUnprocessableEntity {
					t.Errorf("PUT %s as the tenant admin: status %d, body %s; want 422", value, rec.Code, rec.Body.String())
				}
				if _, ok := scopeRowValue(t, f.pool, settings.ScopeFloorKey, tfrHome); ok {
					t.Fatalf("PUT %s stored a row at %s", value, tfrHome)
				}
			}
		})
	}

	// The operator's row of an unknown level: the base generation builds
	// without it, and every fold reads the base.
	t.Run("stage_global_row", func(t *testing.T) {
		f := lbSetup(t)
		f.setGlobal(t, map[string]string{tfrFloored: internal})
		lbBreakRow(t, f, settings.ScopeFloorKey, store.GlobalScope, `"{\"`+tfrFloored+`\":\"bogus\"}"`)
		reader := f.key(t, "tfr-x", tfrFloored, nil, f.tenant, auth.RoleMember)
		for _, m := range armModes {
			if got, err := lbStage(t, f, reader, tfrFloored, m.everyScope); err == nil {
				t.Errorf("%s: the fold answered %s; want an error, the operator's row could not be read", m.name, got)
			}
		}
	})

	// On the wire, arm on and off: the public-only embed backend does not get
	// the block, and the candidates count as credentials for synthesis.
	for _, armOn := range []bool{true, false} {
		name := "wire_unknown_level_arm_on"
		if !armOn {
			name = "wire_unknown_level_arm_off"
		}
		t.Run(name, func(t *testing.T) {
			f, rec := lbSetup(t), ownfNewRecorder(t)
			f.setFloor(t, f.admin, map[string]string{tfrFloored: internal}, tfrHome)
			lbBreakRow(t, f, settings.ScopeFloorKey, tfrHome, `"{\"`+tfrFloored+`\":\"bogus\"}"`)
			reader := f.key(t, "tfr-x", tfrFloored, nil, f.tenant, auth.RoleMember)
			lbQuery(t, f, rec, reader, armOn, false, bw2GoldenQuery)
			if rec.received(tfrTitle) || f.embedded(t, tfrTitle) {
				t.Errorf("a public-only embed backend received %q, whose tenant's floor row could not be read", tfrTitle)
			}
		})
	}

	// The key's home scope is no tenant's: the owner fold never reads its row,
	// the request's own configuration is the only place it holds. Control: a
	// readable row holds there.
	for _, broken := range []bool{false, true} {
		name := "wire_row_at_an_unowned_home_control"
		if broken {
			name = "wire_row_at_an_unowned_home"
		}
		t.Run(name, func(t *testing.T) {
			f, rec := lbSetup(t), ownfNewRecorder(t)
			value := `"{\"` + tfrFloored + `\":\"internal\"}"`
			if broken {
				value = `"{\"` + tfrFloored + `\":\"bogus\"}"`
			}
			lbInsertRow(t, f, settings.ScopeFloorKey, lbUnowned, value)
			if _, err := store.CreateTenantGrant(context.Background(), f.pool, f.other, tfrFloored, ""); err != nil {
				t.Fatal(err)
			}
			reader := f.key(t, "lbl-home", lbUnowned, nil, f.other, auth.RoleMember)
			if !contains(reader.ReadScopes, tfrFloored) {
				t.Fatalf("premise: the key reads %v, want %s among them", reader.ReadScopes, tfrFloored)
			}
			lbQuery(t, f, rec, reader, true, false, bw2GoldenQuery)
			if rec.received(tfrTitle) || f.embedded(t, tfrTitle) {
				t.Errorf("a public-only embed backend received %q, which the key's own floor row names", tfrTitle)
			}
		})
	}

	// The same key with the block already embedded and a public-only
	// synthesis backend: the annotation of the candidates reads the request's
	// own floor as well. Control: the readable row annotates internal.
	for _, broken := range []bool{false, true} {
		name := "synthesis_row_at_an_unowned_home_control"
		if broken {
			name = "synthesis_row_at_an_unowned_home"
		}
		t.Run(name, func(t *testing.T) {
			f, rec := lbSetup(t), ownfNewRecorder(t)
			ctx := context.Background()
			value := `"{\"` + tfrFloored + `\":\"internal\"}"`
			want := internal
			if broken {
				value = `"{\"` + tfrFloored + `\":\"bogus\"}"`
				want = string(backends.SensCredentials)
			}
			lbInsertRow(t, f, settings.ScopeFloorKey, lbUnowned, value)
			if _, err := store.CreateTenantGrant(ctx, f.pool, f.other, tfrFloored, ""); err != nil {
				t.Fatal(err)
			}
			reader := f.key(t, "lbl-home", lbUnowned, nil, f.other, auth.RoleMember)
			vec := make([]float32, 1024)
			for i := range vec {
				vec[i] = float32((i % 2) * 2)
			}
			var id string
			if err := f.pool.QueryRow(ctx, `SELECT id::text FROM context_blocks WHERE title = $1`, tfrTitle).Scan(&id); err != nil {
				t.Fatal(err)
			}
			if err := store.StoreEmbedding(ctx, f.pool, id, "test-embed", vec); err != nil {
				t.Fatal(err)
			}
			body := lbQuery(t, f, rec, reader, true, true, tfrTitle)
			if !strings.Contains(body, `"error_code":"no_eligible_backend"`) || !strings.Contains(body, `"required_sensitivity":"`+want+`"`) {
				t.Errorf("answer %s: want no_eligible_backend at %s (the block went to a public-only synthesis backend, or was not a candidate)", body, want)
			}
		})
	}
}

// TestSearchCeilingFloorRowThatDidNotTakeEffect: the sensitivity ceiling of
// POST /api/search (#744) reads the caller's own floor row again from its
// generation. A key whose home scope no tenant owns has no owner fold for that
// row: a row there that did not take effect (issue #758) left the ceiling
// without the floor it names, and a public ceiling answered the block. Now the
// search with a ceiling answers no page. Control: the readable row keeps the
// block out with 200.
func TestSearchCeilingFloorRowThatDidNotTakeEffect(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	for _, broken := range []bool{false, true} {
		name := "control_readable_row"
		if broken {
			name = "row_unknown_level"
		}
		t.Run(name, func(t *testing.T) {
			f := lbSetup(t)
			value := `"{\"` + tfrFloored + `\":\"internal\"}"`
			if broken {
				value = `"{\"` + tfrFloored + `\":\"bogus\"}"`
			}
			lbInsertRow(t, f, settings.ScopeFloorKey, lbUnowned, value)
			if _, err := store.CreateTenantGrant(context.Background(), f.pool, f.other, tfrFloored, ""); err != nil {
				t.Fatal(err)
			}
			reader := f.key(t, "lbl-home", lbUnowned, nil, f.other, auth.RoleMember)
			keyCtx := context.WithValue(context.Background(), authResultKey, reader)
			h := NewSearchHandler(f.pool, lbStore(t, f, true), f.reg)
			code, got := ceilSearch(t, h, keyCtx, map[string]any{"category": "tfr", "limit": 50, "sensitivity": "public"})
			if !broken {
				if code != http.StatusOK || contains(got, tfrTitle) {
					t.Fatalf("status %d, rows %v: want 200 without %q (the key's own floor row names it internal)", code, got, tfrTitle)
				}
				// Premise: without the ceiling the key reads the block.
				if _, all := ceilSearch(t, h, keyCtx, map[string]any{"category": "tfr", "limit": 50}); !contains(all, tfrTitle) {
					t.Fatalf("premise: the key does not read %q at all: %v", tfrTitle, all)
				}
				return
			}
			if code != http.StatusInternalServerError || len(got) != 0 {
				t.Errorf("status %d, rows %v: want 500 and no row, the key's floor row could not be read", code, got)
			}
		})
	}
}

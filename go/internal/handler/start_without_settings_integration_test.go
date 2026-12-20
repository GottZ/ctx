//go:build integration

// Issue #750, after #762: a start whose settings read fails, on the request
// path. settings.Bootstrap went on with the environment's values when
// loadOverrideRows failed: the base carried no _global floor row and nothing
// marked refused, so the query path's backfill and the annotation of its
// candidates applied no floor to a scope the operator floored at _global
// until the first reload.
//
// The configuration store is the one boot builds: config.NewStore over what
// settings.Bootstrap returns (its read failing on a context that ended before
// it, the branch of an unreachable database or a missing table) with the
// production tenant overlay. The operator's floor is written through PUT
// /api/settings before the start.
//
// RED before the change (origin/root fc7cc9ca): unread_start on both arm
// modes (the public-only embed backend receives the block of tfr:x). The
// control
// readable_start_no_rows passes before and after.
//
//	go test -tags=integration ./internal/handler/ -run TestStartWithoutSettingsOnTheRequestPath -count=1 -v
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
	"github.com/GottZ/ctx/internal/settings"
)

// bootStore is config.NewStore over what settings.Bootstrap returns, its read
// of the rows failing when unread is set, with the production tenant overlay;
// armOn as lbStore.
func bootStore(t *testing.T, f *tfrFixture, unread, armOn bool) *config.Store {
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
	ctx := context.Background()
	if unread {
		cctx, cancel := context.WithCancel(ctx)
		cancel()
		ctx = cctx
	}
	cfg, _ := settings.Bootstrap(ctx, f.pool, envCfg, envIssues)
	cs := config.NewStore(cfg)
	cs.SetOverlay(settings.TenantOverlay(f.pool))
	return cs
}

// bootQuery is lbQuery over the store cs: one POST /api/query as ar against
// a public-only embed backend on rec.
func bootQuery(t *testing.T, f *tfrFixture, rec *ownfRecorder, cs *config.Store, ar *auth.AuthResult, q string) {
	t.Helper()
	rows := []backends.Backend{
		{ID: "e", Name: "boot-embed", Host: rec.srv.URL, Protocol: backends.ProtocolOllama,
			Model: "test-embed", Trust: backends.TrustPublic, Enabled: true, Priority: 1,
			Roles: []string{backends.RoleEmbed}},
		{ID: "t", Name: "boot-translate", Host: rec.srv.URL, Protocol: backends.ProtocolOllama,
			Model: "test-chat", Trust: backends.TrustFull, Enabled: true, Priority: 1,
			Roles: []string{backends.RoleTranslate}},
	}
	bpool := backends.NewPool(nil, nil)
	bpool.SeedSnapshotForTest(rows)
	h := NewQueryHandler(f.pool, cs, bpool, nil, f.reg, snapshotTestAdmitter(t))
	raw, _ := json.Marshal(map[string]any{"query": q, "synthesize": false, "sensitivity": "public"})
	keyCtx := context.WithValue(context.Background(), authResultKey, ar)
	req := httptest.NewRequest(http.MethodPost, "/api/query", strings.NewReader(string(raw))).WithContext(keyCtx)
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.HandleQuery(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("query as %s: status %d, body %s", ar.HomeScope, w.Code, w.Body.String())
	}
}

func TestStartWithoutSettingsOnTheRequestPath(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	for _, c := range []struct {
		name           string
		global, unread bool
	}{
		{"unread_start", true, true},
		{"readable_start_no_rows", false, false},
	} {
		for _, m := range armModes {
			t.Run(c.name+"_"+m.name, func(t *testing.T) {
				f, rec := lbSetup(t), ownfNewRecorder(t)
				if c.global {
					f.setGlobal(t, map[string]string{tfrFloored: string(backends.SensInternal)})
				}
				reader := f.key(t, "tfr-boot-reader", tfrFirst, []string{tfrFloored}, f.tenant, auth.RoleMember)
				cs := bootStore(t, f, c.unread, !m.everyScope)
				bootQuery(t, f, rec, cs, reader, bw2GoldenQuery)
				reached := rec.received(tfrTitle) || f.embedded(t, tfrTitle)
				if !c.global {
					if !reached {
						t.Fatal("premise: a start that read the settings and found no floor row sends the block on this path")
					}
					return
				}
				if reached {
					t.Errorf("a public-only backend received %q before the settings were read; the operator floored it to internal", tfrTitle)
				}
				// A reload that reads the rows: the operator's floor holds.
				if err := settings.Reload(context.Background(), f.pool, cs); err != nil {
					t.Fatal(err)
				}
				bootQuery(t, f, rec, cs, reader, bw2GoldenQuery)
				if rec.received(tfrTitle) || f.embedded(t, tfrTitle) {
					t.Errorf("after the reload a public-only backend received %q, which the operator floored to internal", tfrTitle)
				}
			})
		}
	}
}

// swsAPI is the production settings router over cs, the caller set per
// request with as (tenantAPI).
func swsAPI(f *tfrFixture, cs *config.Store) *tenantAPI {
	api := &tenantAPI{cfg: cs, pool: f.pool}
	router := chi.NewRouter()
	router.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			next.ServeHTTP(w, req.WithContext(context.WithValue(req.Context(), authResultKey, api.ar)))
		})
	})
	MountSettings(router, NewSettingsHandler(f.pool, cs))
	api.router = router
	return api
}

// TestStartWithoutSettingsNamesNoRow (#750, after #766): a start whose
// settings read failed holds the two default sensitivities at credentials
// without any row. A PUT below that answered 422 with "a settings row on the
// key does not take effect", and with the confirm flag warned "lowered
// credentials → personal" as if a row had set credentials. Both say now that
// the settings were not read at start.
//
// Beside it, a pin of what docs/operations.md says of such a start: a key
// whose home scope holds a settings row of its own gets a configuration built
// from the rows, the _global rows among them, and holds what they set; the
// base holds credentials.
//
// RED before the change (origin/root c47afc33): the 422 text and the
// warning. The pin passes before and after.
//
//	go test -tags=integration ./internal/handler/ -run TestStartWithoutSettingsNamesNoRow -count=1 -v
func TestStartWithoutSettingsNamesNoRow(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	f := lbSetup(t)
	gvMustPut(t, f, operatorAR(), gvBlockKey, "personal", true)
	// tfr's admin keeps a row of its own at its home (the query default at
	// its default level).
	gvMustPut(t, f, f.admin, gvQueryKey, "personal", false)
	cs := bootStore(t, f, true, true)

	base := cs.Snapshot().Pool
	if base.DefaultBlockSensitivity != backends.SensCredentials || base.DefaultQuerySensitivity != backends.SensCredentials {
		t.Fatalf("premise: the base of a start without settings holds block %s, query %s; want credentials, credentials",
			base.DefaultBlockSensitivity, base.DefaultQuerySensitivity)
	}
	own := cs.SnapshotForRequest(context.WithValue(context.Background(), authResultKey, f.admin)).Pool
	if own.DefaultBlockSensitivity != backends.SensPersonal || own.DefaultQuerySensitivity != backends.SensPersonal {
		t.Errorf("a key whose home holds a row of its own: block %s, query %s; want personal, personal (what the rows set, the operator's _global row among them)",
			own.DefaultBlockSensitivity, own.DefaultQuerySensitivity)
	}

	api := swsAPI(f, cs)
	rec := api.as(operatorAR()).do(t, http.MethodPut, "/api/settings/"+gvBlockKey, `{"value":"personal"}`)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("premise: a PUT below the credentials of a start without settings needs the confirm flag: status %d, body %s", rec.Code, rec.Body.String())
	}
	if body := rec.Body.String(); strings.Contains(body, "settings row") || !strings.Contains(body, "the settings were not read at start") {
		t.Errorf("422 of a PUT in a start without settings: %s; want it to say the settings were not read, not name a row", body)
	}

	rec = api.as(operatorAR()).do(t, http.MethodPut, "/api/settings/"+gvBlockKey, `{"value":"personal","confirm_sensitivity_downgrade":true}`)
	var put struct {
		Warnings []string `json:"warnings"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &put); err != nil || rec.Code != http.StatusOK {
		t.Fatalf("PUT with confirm: status %d, body %s (%v)", rec.Code, rec.Body.String(), err)
	}
	if !slicesContainsSubstring(put.Warnings, "the settings were not read at start") {
		t.Errorf("warnings %q of the confirmed PUT; want credentials named as what a start without settings holds, not a row's value", put.Warnings)
	}
}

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

// bootQuery is lbQuery over the store cs: one POST /api/query as ar, which
// names level for the question q, against a public-only embed backend on rec
// and, behind it, the two it returns: one that takes everything but
// credentials and one that takes everything. The question counts as
// credentials while the settings are unread, whatever level the request names,
// and as personal (the default) or the higher level it names after that.
func bootQuery(t *testing.T, f *tfrFixture, rec *ownfRecorder, cs *config.Store, ar *auth.AuthResult, q string, level backends.Sensitivity) (noCred, full *ownfRecorder) {
	t.Helper()
	noCred, full = ownfNewRecorder(t), ownfNewRecorder(t)
	rows := []backends.Backend{
		{ID: "e", Name: "boot-embed", Host: rec.srv.URL, Protocol: backends.ProtocolOllama,
			Model: "test-embed", Trust: backends.TrustPublic, Enabled: true, Priority: 3,
			Roles: []string{backends.RoleEmbed}},
		{ID: "n", Name: "boot-embed-nocred", Host: noCred.srv.URL, Protocol: backends.ProtocolOllama,
			Model: "test-embed", Trust: backends.TrustNoCredentials, Enabled: true, Priority: 2,
			Roles: []string{backends.RoleEmbed}},
		{ID: "f", Name: "boot-embed-full", Host: full.srv.URL, Protocol: backends.ProtocolOllama,
			Model: "test-embed", Trust: backends.TrustFull, Enabled: true, Priority: 1,
			Roles: []string{backends.RoleEmbed}},
		{ID: "t", Name: "boot-translate", Host: rec.srv.URL, Protocol: backends.ProtocolOllama,
			Model: "test-chat", Trust: backends.TrustFull, Enabled: true, Priority: 1,
			Roles: []string{backends.RoleTranslate}},
	}
	bpool := backends.NewPool(nil, nil)
	bpool.SeedSnapshotForTest(rows)
	h := NewQueryHandler(f.pool, cs, bpool, nil, f.reg, snapshotTestAdmitter(t))
	raw, _ := json.Marshal(map[string]any{"query": q, "synthesize": false, "sensitivity": level})
	keyCtx := context.WithValue(context.Background(), authResultKey, ar)
	req := httptest.NewRequest(http.MethodPost, "/api/query", strings.NewReader(string(raw))).WithContext(keyCtx)
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.HandleQuery(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("query as %s: status %d, body %s", ar.HomeScope, w.Code, w.Body.String())
	}
	return noCred, full
}

// bootAboveTheDefault asks a question as ar at credentials, a level above the
// default of the settings cs has read: the question is embedded at the level
// its request names, not at the default. Only settings that are read tell the
// two apart: before that the default is credentials, and no level is above it.
func bootAboveTheDefault(t *testing.T, f *tfrFixture, rec *ownfRecorder, cs *config.Store, ar *auth.AuthResult) {
	t.Helper()
	keyCtx := context.WithValue(context.Background(), authResultKey, ar)
	if level := cs.SnapshotForRequest(keyCtx).Pool.DefaultQuerySensitivity; !backends.TrustNoCredentials.Allows(level) {
		t.Fatalf("premise: the default is %s, want a level below credentials", level)
	}
	// Not the question asked before: its vector is cached and goes to no backend.
	const q = bw2GoldenQuery + " above the default"
	noCred, full := bootQuery(t, f, rec, cs, ar, q, backends.SensCredentials)
	if rec.received(q) || noCred.received(q) {
		t.Error("an embed backend that takes no credentials received a question its request names credentials")
	}
	if !full.received(q) {
		t.Error("the embed backend that takes credentials did not receive the question")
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
				bootQuery(t, f, rec, cs, reader, bw2GoldenQuery, backends.SensPublic)
				if !c.global {
					if !rec.received(tfrTitle) {
						t.Fatal("premise: a start that read the settings and found no floor row sends the block on this path")
					}
					bootAboveTheDefault(t, f, rec, cs, reader)
					return
				}
				if rec.received(tfrTitle) || f.embedded(t, tfrTitle) {
					t.Errorf("a backend received %q before the settings were read; the operator floored it to internal", tfrTitle)
				}
				// A reload that reads the rows: the operator's floor holds.
				if err := settings.Reload(context.Background(), f.pool, cs); err != nil {
					t.Fatal(err)
				}
				bootQuery(t, f, rec, cs, reader, bw2GoldenQuery, backends.SensPublic)
				if rec.received(tfrTitle) {
					t.Errorf("after the reload a public-only backend received %q, which the operator floored to internal", tfrTitle)
				}
				if !f.embedded(t, tfrTitle) {
					t.Errorf("after the reload %q has no vector although a backend takes its level", tfrTitle)
				}
				bootAboveTheDefault(t, f, rec, cs, reader)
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

// TestStartWithoutSettingsGuardsWithTheRows (#750): a start whose settings read
// failed holds the two default sensitivities at credentials without any row.
// The downgrade guard compared a PUT with that placeholder, so writing exactly
// the value the rows hold needed the confirm flag. It compares with the rows
// the request reads: the value they hold passes without the flag and without a
// warning, one below it is refused and names the value they hold.
//
// Beside it, a pin of what docs/operations.md says of such a start: a key
// whose home scope holds a settings row of its own gets a configuration built
// from the rows, the _global rows among them, and holds what they set; the
// base holds credentials.
//
// RED before the change (origin/root cc1effc9): the PUT of the stored value
// (422) and the level the refusal names. The pin passes before and after.
//
//	go test -tags=integration ./internal/handler/ -run TestStartWithoutSettingsGuardsWithTheRows -count=1 -v
func TestStartWithoutSettingsGuardsWithTheRows(t *testing.T) {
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
	rec := api.as(operatorAR()).do(t, http.MethodPut, "/api/settings/"+gvBlockKey, `{"value":"internal"}`)
	if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), "lowering personal → internal") {
		t.Errorf("PUT below the stored value: status %d, body %s; want 422 naming personal", rec.Code, rec.Body.String())
	}
	rec = api.as(operatorAR()).do(t, http.MethodPut, "/api/settings/"+gvBlockKey, `{"value":"personal"}`)
	var put struct {
		Value    string   `json:"value"`
		Warnings []string `json:"warnings"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &put); err != nil || rec.Code != http.StatusOK {
		t.Fatalf("PUT of the stored value: status %d, body %s (%v); want 200 without the confirm flag", rec.Code, rec.Body.String(), err)
	}
	if put.Value != "personal" || slicesContainsSubstring(put.Warnings, "lowered") {
		t.Errorf("PUT of the stored value: value %q, warnings %q; want personal and nothing lowered", put.Value, put.Warnings)
	}
}

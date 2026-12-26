//go:build integration

// Rule 1 of the owner's decision of 2026-12-21 on issue #750: a floor a
// tenant sets for a scope another tenant shares with it holds for every key of
// the tenant, not for the keys homed where the row lies alone.
//
// Tenant tfr shares tfr:x with tenant tfo. An admin of tfo homed at tfo:o
// floors tfr:x to credentials; the reader is a key of tfo homed at tfo:b. The
// owner fold (settings.OwnerFloor) reads a row for the scopes of the row's own
// tenant, and the reader's configuration is the one of tfo:b, so neither read
// the row, and every path below sent the blocks of tfr:x on.
//
// Each path is one a key of tfo has to give the text of a block of tfr:x to a
// backend, read at the wire (the search ceiling: to its caller). The backends
// take everything below credentials.
//
//	go test -tags=integration ./internal/handler/ -run 'TestFloorForASharedScope' -count=1 -v
package handler

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/GottZ/ctx/internal/auth"
	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/chat"
	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/dispatch"
	"github.com/GottZ/ctx/internal/settings"
	"github.com/GottZ/ctx/internal/store"
)

const (
	fssHome  = "tfo:b"      // the reader's home scope; the row lies at tfrOther (tfo:o)
	fssToken = "zebrafinch" // in every block of tfr:x
)

// fssFixture is lbSetup with a second scope of tfo, four blocks at tfr:x (the
// judges of a rerank ask for three candidates) with a vector and one without,
// and the two admins of tfo.
type fssFixture struct {
	*tfrFixture
	ownerAdmin *auth.AuthResult // of tfo, homed at tfo:o
}

func fssSetup(t *testing.T) *fssFixture {
	t.Helper()
	f := &fssFixture{tfrFixture: lbSetup(t)}
	mintGateMapScope(t, f.pool, fssHome, f.other)
	for _, title := range fssTitles {
		f.block(t, tfrFloored, title)
		f.afEmbed(t, title)
	}
	f.ownerAdmin = f.key(t, "fss-admin", tfrOther, nil, f.other, auth.RoleAdmin)
	return f
}

var fssTitles = []string{"fss zebrafinch one", "fss zebrafinch two", "fss zebrafinch three", "fss zebrafinch four"}

// share grants tfo read on tfr:x and returns a key of tfo homed at home.
func (f *fssFixture) share(t *testing.T, home string) *auth.AuthResult {
	t.Helper()
	ctx := context.Background()
	var there bool
	if err := f.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM context_tenant_grants WHERE grantee_tenant = $1::uuid AND granted_scope = $2)`,
		f.other, tfrFloored).Scan(&there); err != nil {
		t.Fatal(err)
	}
	if !there {
		if _, err := store.CreateTenantGrant(ctx, f.pool, f.other, tfrFloored, ""); err != nil {
			t.Fatal(err)
		}
	}
	ar := f.key(t, "fss-reader-"+home, home, nil, f.other, auth.RoleMember)
	if !contains(ar.ReadScopes, tfrFloored) {
		t.Fatalf("premise: the key reads %v, want %s among them", ar.ReadScopes, tfrFloored)
	}
	return ar
}

// backends is every backend role on rec, each taking all below credentials. With
// crossEncoder a rerank row, else the rerank stage asks the synthesis chain.
func (f *fssFixture) backends(rec *tfrWire, crossEncoder bool) *backends.Pool {
	row := func(id, model string, protocol backends.Protocol, role string) backends.Backend {
		return backends.Backend{ID: id, Name: "fss-" + role, Host: rec.srv.URL, Protocol: protocol, Model: model,
			Trust: backends.TrustNoCredentials, Enabled: true, Priority: 1, NumCtx: 32768, Roles: []string{role}}
	}
	rows := []backends.Backend{
		row("e", "test-embed", backends.ProtocolOllama, backends.RoleEmbed),
		row("t", "test-chat", backends.ProtocolOllama, backends.RoleTranslate),
		row("s", "test-chat", backends.ProtocolOllama, backends.RoleSynthesis),
	}
	if crossEncoder {
		rows = append(rows, row("r", "test-rerank", "rerank", backends.RoleRerank))
	}
	p := backends.NewPool(nil, nil)
	p.SeedSnapshotForTest(rows)
	return p
}

// fssRun is one path run: whose key, on which configuration store.
type fssRun struct {
	f  *fssFixture
	cs ConfigStore
	ar *auth.AuthResult
}

func (r fssRun) queryHandler(t *testing.T, rec *tfrWire, crossEncoder bool) *QueryHandler {
	return NewQueryHandler(r.f.pool, r.cs, r.f.backends(rec, crossEncoder), nil, r.f.reg, snapshotTestAdmitter(t))
}

// query runs POST /api/query and returns its answer.
func (r fssRun) query(t *testing.T, rec *tfrWire, crossEncoder, synthesize bool, q string) string {
	t.Helper()
	raw, _ := json.Marshal(map[string]any{"query": q, "synthesize": synthesize, "sensitivity": "public"})
	req := httptest.NewRequest(http.MethodPost, "/api/query", strings.NewReader(string(raw))).
		WithContext(context.WithValue(context.Background(), authResultKey, r.ar))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.queryHandler(t, rec, crossEncoder).HandleQuery(w, req)
	return strings.TrimSpace(w.Body.String())
}

// turn runs one web chat turn whose first answer calls tool with args, on the
// executor the chat handler builds with the query runner it wires, and returns
// the chat backend and the turn's events.
func (r fssRun) turn(t *testing.T, rec *tfrWire, crossEncoder bool, tool, args string) (*chatLLM, string) {
	t.Helper()
	ctx := context.WithValue(context.Background(), authResultKey, r.ar)
	llm := afChatLLM(t, tool, args)
	bpool := backends.NewPool(nil, nil)
	bpool.SeedSnapshotForTest([]backends.Backend{{ID: "c", Name: "fss-chat", Host: llm.srv.URL, Model: "m",
		Trust: backends.TrustNoCredentials, Roles: []string{backends.RoleChat}, Enabled: true, Priority: 1}})
	h := &ChatHandler{pool: r.f.pool, cfg: r.cs, blocktypes: r.f.reg,
		queryRunner: &chatQueryRunner{handler: http.HandlerFunc(r.queryHandler(t, rec, crossEncoder).HandleQuery), cfg: r.cs}}
	ex := h.turnExecutor(ctx, r.cs.SnapshotForRequest(ctx))
	d := dispatch.New(nil, dispatch.DefaultSettings())
	t.Cleanup(d.Close)
	eng := chat.NewEngine(r.f.pool, chat.NewPoolProvider(bpool, nil), ex, chat.Config{}, d)
	sess, err := store.CreateSession(ctx, r.f.pool, r.ar.HomeScope, r.ar.ReadScopes, r.ar.ApiKeyID, "")
	if err != nil {
		t.Fatal(err)
	}
	ev := &chatEvents{}
	if err := eng.RunTurn(ctx, r.ar, sess, "what does the block say?", backends.SensPublic, true, ev); err != nil {
		t.Fatalf("turn: %v", err)
	}
	if llm.calls() == 0 || !strings.Contains(ev.String(), "tool_result") {
		t.Fatalf("premise: the model did not call %s:\n%s", tool, ev)
	}
	return llm, ev.String()
}

const fssAsk = `{"query":"zebrafinch","limit":5}`

// fssPath is one way a key gives the text of a block of tfr:x away: run
// reports whether it did.
type fssPath struct {
	name string
	// armOff runs the configuration without the background embed arm.
	armOff bool
	// home is the home scope of the key, "" for fssHome.
	home string
	// grant prepares the read of the block instead of a grant on tfr:x.
	grant func(t *testing.T, f *fssFixture)
	run   func(t *testing.T, r fssRun) bool
}

func fssPaths() []fssPath {
	body := "body of fss zebrafinch"
	embedSent := func(rec *tfrWire) bool { return rec.got("/api/embed", tfrTitle) }
	return []fssPath{
		{name: "query_synthesis", run: func(t *testing.T, r fssRun) bool {
			rec := tfrNewWire(t)
			t.Setenv("CTX_RERANK_ENABLED", "false")
			r.query(t, rec, false, true, fssToken)
			return rec.got("/api/chat", body)
		}},
		{name: "query_rerank_cross_encoder", run: func(t *testing.T, r fssRun) bool {
			rec := tfrNewWire(t)
			r.query(t, rec, true, false, fssToken)
			return rec.got("/v1/rerank", body)
		}},
		{name: "query_rerank_judge", run: func(t *testing.T, r fssRun) bool {
			rec := tfrNewWire(t)
			r.query(t, rec, false, false, fssToken)
			return rec.got("/api/chat", fssTitles[0])
		}},
		{name: "query_backfill_arm_on", run: func(t *testing.T, r fssRun) bool {
			rec := tfrNewWire(t)
			r.query(t, rec, false, false, fssToken)
			return embedSent(rec)
		}},
		{name: "query_backfill_arm_off", armOff: true, run: func(t *testing.T, r fssRun) bool {
			rec := tfrNewWire(t)
			r.query(t, rec, false, false, fssToken)
			return embedSent(rec)
		}},
		// The key's own home is the shared scope (only a server-admin mints
		// such a key): its configuration is tfr's.
		{name: "query_synthesis_homed_in_the_shared_scope", home: tfrFloored, run: func(t *testing.T, r fssRun) bool {
			rec := tfrNewWire(t)
			r.query(t, rec, false, true, fssToken)
			return rec.got("/api/chat", body)
		}},
		{name: "daily_report_homed_in_the_shared_scope", home: tfrFloored, run: func(t *testing.T, r fssRun) bool {
			rec := tfrNewWire(t)
			r.f.daily(t, r.cs, rec, r.ar)
			return rec.got("/api/chat", fssTitles[0]) || rec.got("/api/chat", tfrTitle)
		}},
		// One block of tfr:x granted to tfo, no grant on the scope: the block
		// takes the floor its scope has for the grantee.
		{name: "query_block_grant", grant: func(t *testing.T, f *fssFixture) {
			if _, err := store.CreateBlockGrant(context.Background(), f.pool, f.idOf(t, fssTitles[0]), f.other, ""); err != nil {
				t.Fatal(err)
			}
		}, run: func(t *testing.T, r fssRun) bool {
			rec := tfrNewWire(t)
			r.query(t, rec, false, true, fssToken)
			return rec.got("/api/chat", "body of "+fssTitles[0])
		}},
		{name: "mcp_query", run: func(t *testing.T, r fssRun) bool {
			rec := tfrNewWire(t)
			h := NewMCPHandler(MCPConfig{Pool: r.f.pool, Cfg: r.cs, Blocktypes: r.f.reg,
				QueryHandler: http.HandlerFunc(r.queryHandler(t, rec, false).HandleQuery)})
			req := httptest.NewRequestWithContext(context.WithValue(context.Background(), authResultKey, r.ar), http.MethodPost, "/mcp",
				strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"query","arguments":{"question":"zebrafinch"}}}`))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Accept", "application/json, text/event-stream")
			w := httptest.NewRecorder()
			h.ServeHTTP(w, req)
			if w.Code != http.StatusOK {
				t.Fatalf("mcp query: %d %s", w.Code, w.Body.String())
			}
			return rec.got("/api/chat", body)
		}},
		{name: "chat_ctx_get", run: func(t *testing.T, r fssRun) bool {
			llm, _ := r.turn(t, tfrNewWire(t), false, "ctx_get", `{"id":"`+r.f.idOf(t, fssTitles[0])+`"}`)
			return llm.got("body of " + fssTitles[0])
		}},
		{name: "chat_ctx_search", run: func(t *testing.T, r fssRun) bool {
			llm, _ := r.turn(t, tfrNewWire(t), false, "ctx_search", `{"query":"zebrafinch"}`)
			return llm.got(fssTitles[0])
		}},
		{name: "chat_ctx_query_result", run: func(t *testing.T, r fssRun) bool {
			llm, _ := r.turn(t, tfrNewWire(t), false, "ctx_query", fssAsk)
			return llm.got(body)
		}},
		// What the ctx_query tool sends before it answers the model: the
		// rerank and the embed backfill of the query it runs.
		{name: "chat_ctx_query_rerank_cross_encoder", run: func(t *testing.T, r fssRun) bool {
			rec := tfrNewWire(t)
			r.turn(t, rec, true, "ctx_query", fssAsk)
			return rec.got("/v1/rerank", body)
		}},
		{name: "chat_ctx_query_rerank_judge", run: func(t *testing.T, r fssRun) bool {
			rec := tfrNewWire(t)
			r.turn(t, rec, false, "ctx_query", fssAsk)
			return rec.got("/api/chat", fssTitles[0])
		}},
		{name: "chat_ctx_query_backfill_arm_on", run: func(t *testing.T, r fssRun) bool {
			rec := tfrNewWire(t)
			r.turn(t, rec, false, "ctx_query", fssAsk)
			return embedSent(rec)
		}},
		{name: "chat_ctx_query_backfill_arm_off", armOff: true, run: func(t *testing.T, r fssRun) bool {
			rec := tfrNewWire(t)
			r.turn(t, rec, false, "ctx_query", fssAsk)
			return embedSent(rec)
		}},
		{name: "search_ceiling", run: func(t *testing.T, r fssRun) bool {
			h := NewSearchHandler(r.f.pool, r.cs, r.f.reg)
			_, titles := ceilSearch(t, h, context.WithValue(context.Background(), authResultKey, r.ar),
				map[string]any{"query": fssToken, "sensitivity": "personal"})
			return slices.Contains(titles, fssTitles[0])
		}},
	}
}

// store is the production configuration store of a run; with failing the
// generation of tfo:o, where the row lies, does not build.
func (f *fssFixture) store(t *testing.T, armOff, failing bool, failed *atomic.Int64) ConfigStore {
	t.Helper()
	t.Setenv("CTX_RERANK_ENABLED", "true")
	cs := lbStore(t, f.tfrFixture, !armOff)
	if failing {
		ov := settings.TenantOverlay(f.pool)
		cs.SetOverlay(func(ctx context.Context, base *config.Config, s string) (*config.Config, error) {
			if s == tfrOther {
				failed.Add(1)
				return nil, errors.New("fss: injected build failure")
			}
			return ov(ctx, base, s)
		})
	}
	return cs
}

// TestFloorForASharedScopeHoldsForEveryKey: on every path, first the send
// without a row of tfo (the premise), then with the row at tfo:o, then with a
// row there the binary cannot read (issue #758), then with a row whose
// configuration does not build. The last two answer nothing below credentials:
// a row that cannot be read is not skipped.
func TestFloorForASharedScopeHoldsForEveryKey(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	for _, p := range fssPaths() {
		t.Run(p.name, func(t *testing.T) {
			f := fssSetup(t)
			home := p.home
			if home == "" {
				home = fssHome
			}
			var ar *auth.AuthResult
			if p.grant != nil {
				p.grant(t, f)
				ar = f.key(t, "fss-reader", home, nil, f.other, auth.RoleMember)
				if contains(ar.ReadScopes, tfrFloored) {
					t.Fatalf("premise: the key reads %s itself", tfrFloored)
				}
			} else {
				ar = f.share(t, home)
			}
			var failed atomic.Int64
			run := func(failing bool) bool {
				// What an earlier run embedded is pending again.
				if _, err := f.pool.Exec(context.Background(), `UPDATE context_blocks SET embedding = NULL WHERE title = $1`, tfrTitle); err != nil {
					t.Fatal(err)
				}
				return p.run(t, fssRun{f: f, cs: f.store(t, p.armOff, failing, &failed), ar: ar})
			}
			if !run(false) {
				t.Fatal("premise: without a row of tfo the path did not send the block of tfr:x")
			}
			f.setFloor(t, f.ownerAdmin, map[string]string{tfrFloored: string(backends.SensCredentials)}, tfrOther)
			if run(false) {
				t.Error("a backend that takes nothing at credentials received a block of tfr:x, which tfo floors to credentials with a row at tfo:o")
			}
			if run(true) {
				t.Error("the block of tfr:x was sent although the configuration that holds tfo's floor row did not build")
			}
			if failed.Load() == 0 {
				t.Error("the path never asked for the configuration of tfo:o, which holds the floor row")
			}
			lbBreakRow(t, f.tfrFixture, settings.ScopeFloorKey, tfrOther, afStored(tfrFloored, "bogus"))
			if run(false) {
				t.Error("the block of tfr:x was sent although tfo's floor row holds a level this binary does not know")
			}
		})
	}
}

// level is the level at which the query path sends a public block of tfr:x
// for ar, by the same call HandleQuery makes.
func (f *fssFixture) level(t *testing.T, ar *auth.AuthResult) backends.Sensitivity {
	t.Helper()
	cs := lbStore(t, f.tfrFixture, true)
	ctx := context.WithValue(context.Background(), authResultKey, ar)
	h := NewQueryHandler(f.pool, cs, nil, nil, f.reg, nil)
	cfg := cs.SnapshotForRequest(ctx)
	floor, err := h.callerBackfillFloor(ctx, cfg, cfg.Pool.ScopeSensitivityFloor, ar.ReadScopes, false)
	if err != nil {
		t.Fatalf("floor of %s: %v", ar.HomeScope, err)
	}
	return floor.Apply(backends.SensPublic, tfrFloored)
}

// TestFloorForASharedScopeOnlyRaises: the stricter level holds, whoever set
// it, and a tenant's row binds the tenant's own keys alone: not the owner of
// the scope, not a third tenant that reads it, and not a key of the owner that
// is homed where the row lies beyond that row itself.
func TestFloorForASharedScopeOnlyRaises(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	public, internal, personal, credentials := backends.SensPublic, backends.SensInternal, backends.SensPersonal, backends.SensCredentials
	for _, c := range []struct {
		name string
		// rows by the scope they lie at: tfr:m is tfr's, tfo:o and tfo:c are
		// tfo's, _global the operator's. Each floors tfr:x.
		rows map[string]backends.Sensitivity
		// the level for a key of tfo homed at tfo:b, for one homed at tfo:o,
		// for a key of tfr, and for a key of a third tenant that reads tfr:x.
		sharee, atRow, owner, third backends.Sensitivity
	}{
		{"no_row", nil, public, public, public, public},
		{"sharee_raises", map[string]backends.Sensitivity{tfrOther: personal}, personal, personal, public, public},
		{"sharee_below_the_owner", map[string]backends.Sensitivity{tfrOther: internal, tfrHome: personal}, personal, personal, personal, personal},
		{"sharee_above_the_owner", map[string]backends.Sensitivity{tfrOther: credentials, tfrHome: internal}, credentials, credentials, internal, internal},
		{"sharee_below_the_operator", map[string]backends.Sensitivity{tfrOther: internal, store.GlobalScope: personal}, personal, personal, personal, personal},
		{"strictest_of_two_rows", map[string]backends.Sensitivity{tfrOther: internal, "tfo:c": credentials}, credentials, credentials, public, public},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := fssSetup(t)
			ctx := context.Background()
			mintGateMapScope(t, f.pool, "tfo:c", f.other)
			third := mintGateTenant(t, f.pool, "tft")
			mintGateMapScope(t, f.pool, "tft:a", third)
			if _, err := store.CreateTenantGrant(ctx, f.pool, third, tfrFloored, ""); err != nil {
				t.Fatal(err)
			}
			for _, scope := range slices.Sorted(maps.Keys(c.rows)) {
				lbInsertRow(t, f.tfrFixture, settings.ScopeFloorKey, scope, afStored(tfrFloored, string(c.rows[scope])))
			}
			for _, k := range []struct {
				who  string
				ar   *auth.AuthResult
				want backends.Sensitivity
			}{
				{"a key of tfo homed beside the row", f.share(t, fssHome), c.sharee},
				{"a key of tfo homed at the row", f.share(t, tfrOther), c.atRow},
				{"a key of tfr", f.key(t, "fss-owner", tfrFirst, []string{tfrFloored}, f.tenant, auth.RoleMember), c.owner},
				{"a key of a third tenant", f.key(t, "fss-third", "tft:a", nil, third, auth.RoleMember), c.third},
			} {
				if got := f.level(t, k.ar); got != k.want {
					t.Errorf("%s sends a public block of %s at %s, want %s", k.who, tfrFloored, got, k.want)
				}
			}
		})
	}
}

// TestSettingsShowTheFloorOfASharedScope: an admin of tfo homed beside the row
// reads in the settings API what its key is held to at tfr:x, above what the
// operator holds there, and a PUT of less says which row holds it.
func TestSettingsShowTheFloorOfASharedScope(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	f := fssSetup(t)
	f.share(t, fssHome)
	admin := f.key(t, "fss-second-admin", fssHome, nil, f.other, auth.RoleAdmin)
	f.setGlobal(t, map[string]string{tfrFloored: "internal"})
	f.setFloor(t, f.ownerAdmin, map[string]string{tfrFloored: "credentials"}, tfrOther)
	path := "/api/settings/" + settings.ScopeFloorKey
	var got struct {
		Setting twView `json:"setting"`
	}
	rec := f.api.as(admin).do(t, http.MethodGet, path, "")
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("%d %s: %v", rec.Code, rec.Body.String(), err)
	}
	if string(got.Setting.Value) != `{"tfr:x":"credentials"}` || got.Setting.Source != "tenant" ||
		string(got.Setting.TenantRows) != `[{"scope":"tfo:o","value":{"tfr:x":"credentials"},"in_effect":true}]` {
		t.Errorf("GET shows %s from %s, rows %s; want credentials at %s from the row at %s",
			got.Setting.Value, got.Setting.Source, got.Setting.TenantRows, tfrFloored, tfrOther)
	}
	rec = f.api.as(admin).do(t, http.MethodPut, path, `{"value":"{\"tfr:x\":\"personal\"}"}`)
	var put twAnswer
	if err := json.Unmarshal(rec.Body.Bytes(), &put); err != nil {
		t.Fatalf("%d %s: %v", rec.Code, rec.Body.String(), err)
	}
	if string(put.Value) != `{"tfr:x":"credentials"}` || len(put.Warnings) != 1 || !strings.Contains(put.Warnings[0], "tfr:x stays credentials (the row at tfo:o)") {
		t.Errorf("PUT of personal answers %s, warnings %q; want credentials held by the row at %s", put.Value, put.Warnings, tfrOther)
	}
}

// TestSettingsShowTheFloorOfAKeyHomedElsewhere: an admin of tfo homed in a
// scope nobody owns, or in one of tfr, is held to tfo's row all the same, and
// GET says so (finding 1 of the independent check of this change: it showed an
// empty floor).
func TestSettingsShowTheFloorOfAKeyHomedElsewhere(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	f := fssSetup(t)
	f.share(t, fssHome)
	f.setFloor(t, f.ownerAdmin, map[string]string{tfrFloored: "credentials"}, tfrOther)
	path := "/api/settings/" + settings.ScopeFloorKey
	for _, home := range []string{"later", "tfo:later", tfrHome} {
		admin := f.key(t, "fss-admin-"+home, home, nil, f.other, auth.RoleAdmin)
		if got := f.level(t, admin); got != backends.SensCredentials {
			t.Fatalf("premise: the key homed at %s sends a block of %s at %s", home, tfrFloored, got)
		}
		var got struct {
			Setting twView `json:"setting"`
		}
		rec := f.api.as(admin).do(t, http.MethodGet, path, "")
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
			t.Fatalf("%d %s: %v", rec.Code, rec.Body.String(), err)
		}
		if string(got.Setting.Value) != `{"tfr:x":"credentials"}` || got.Setting.Source != "tenant" || !strings.Contains(string(got.Setting.TenantRows), `"scope":"tfo:o"`) {
			t.Errorf("GET at %s shows %s from %s, rows %s; want credentials at %s from the row at %s",
				home, got.Setting.Value, got.Setting.Source, got.Setting.TenantRows, tfrFloored, tfrOther)
		}
	}
	// Where the key may write, a lower level says what holds it.
	rec := f.api.as(f.key(t, "fss-admin-put", "later", nil, f.other, auth.RoleAdmin)).do(t, http.MethodPut, path, `{"value":"{\"tfr:x\":\"internal\"}"}`)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "tfr:x stays credentials (the row at tfo:o)") {
		t.Errorf("PUT of internal: %d %s; want the row at %s named", rec.Code, rec.Body.String(), tfrOther)
	}
}

// TestCallerFloorCountsARowBeforeItsNotification: a row is committed, and the
// generation of its scope is still the one from before it, as on every instance
// until the notification of the write is through. The row counts.
func TestCallerFloorCountsARowBeforeItsNotification(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	f := fssSetup(t)
	ctx := context.WithValue(context.Background(), authResultKey, f.share(t, fssHome))
	cs := lbStore(t, f.tfrFixture, true)
	if g := cs.SnapshotForTenant(ctx, tfrOther); len(g.Pool.ScopeSensitivityFloor) != 0 {
		t.Fatalf("premise: %s has the floor %v", tfrOther, g.Pool.ScopeSensitivityFloor)
	}
	floor := func() (config.ScopeFloor, error) {
		cfg := cs.SnapshotForRequest(ctx)
		return callerFloor(ctx, cs, f.pool, cfg, cfg.Pool.ScopeSensitivityFloor)
	}
	lbInsertRow(t, f.tfrFixture, settings.ScopeFloorKey, tfrOther, afStored(tfrFloored, "credentials"))
	if got, err := floor(); err != nil || got[tfrFloored] != backends.SensCredentials {
		t.Errorf("the floor beside a row not yet in its configuration is %v, %v; want %s at credentials", got, err, tfrFloored)
	}
	lbBreakRow(t, f.tfrFixture, settings.ScopeFloorKey, tfrOther, afStored(tfrFloored, "bogus"))
	if got, err := floor(); !errors.Is(err, settings.ErrOwnerConfigFallback) {
		t.Errorf("the floor beside an unreadable row not yet in its configuration is %v, %v; want an error", got, err)
	}
}

// TestCallerFloorReadsEveryRowThatBindsTheKey: the web chat's ctx_query runs at
// the home scope of the session's owner under an AuthResult without a tenant,
// for the key that asks. The rows of the key's tenant, the one at the key's
// home and the one at the session's scope bind it, and no other.
func TestCallerFloorReadsEveryRowThatBindsTheKey(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	f := fssSetup(t)
	key := f.key(t, "fss-away", tfrHome, nil, f.other, auth.RoleMember)
	rows := map[string]string{tfrOther: "of:its-tenant", tfrHome: "of:its-home", lbUnowned: "of:the-session", tfrFirst: "of:nobody-it-is"}
	for scope, names := range rows {
		lbInsertRow(t, f.tfrFixture, settings.ScopeFloorKey, scope, afStored(names, "personal"))
	}
	// The session scope's own generation does not build when the request asks
	// for it, so the request runs on the base: its row counts all the same.
	var builds afBuilds
	cs := afCaller(t, f.tfrFixture, "caller_request_build_fails", lbUnowned, "", &builds)
	var got config.ScopeFloor
	runner := &chatQueryRunner{handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if ar := AuthResultFromContext(r.Context()); ar.TenantID != "" || ar.HomeScope != lbUnowned {
			t.Errorf("the tool's query runs for tenant %q at %s", ar.TenantID, ar.HomeScope)
		}
		cfg := cs.SnapshotForRequest(r.Context())
		var err error
		if got, err = callerFloor(r.Context(), cs, f.pool, cfg, cfg.Pool.ScopeSensitivityFloor); err != nil {
			t.Error(err)
		}
		_, _ = w.Write([]byte(`{}`))
	})}
	if _, err := runner.RunQuery(context.WithValue(context.Background(), authResultKey, key), lbUnowned, nil, backends.SensPersonal, "q", 1); err != nil {
		t.Fatal(err)
	}
	want := config.ScopeFloor{"of:its-tenant": backends.SensPersonal, "of:its-home": backends.SensPersonal, "of:the-session": backends.SensPersonal}
	if !maps.Equal(got, want) {
		t.Errorf("the floor of the tool's query is %v, want %v", got, want)
	}
}

//go:build integration

// The rules of #762 on the request paths #760 brought (issues #750, #758).
// #760 added readers of pool.scope_sensitivity_floor: the floor of the daily
// report (POST /api/synthesize/daily, dailyFloor), of a web chat tool result
// and of the ctx_update card (toolFloor), of the grant-mediated blocks of a
// query (granteeScopeFloor) and of the re-embed migration's endpoint probe
// (migrationFloor). Each subtest reads what a backend received on the wire.
//
//   - #758, rows the owner fold reads (tenant_row: the row tfr's admin keeps
//     at tfr:m; global_row: the operator's row at _global), their value
//     broken past the API to a level the binary cannot read: the path sends
//     nothing on that floor, or counts the blocks as credentials.
//   - #758, the caller's own row (caller_row_unknown_level): a row of the
//     request's key at a scope the owner fold does not read for the block,
//     its home scope, when the block is of a scope another tenant granted it
//     or its home is no tenant's. The fold reads a row for the scopes of the
//     row's own tenant only.
//   - B1 of the check of #760 (caller_fails): the generation of the caller's
//     home scope does not build, and config.Store answers the request with
//     the base without saying so. A floor row the caller keeps there fell
//     away; now the path reads that row from a generation that says it was
//     resolved (callerFloor, the rule searchCeilingFloor has since #744).
//     caller_request_build_fails: the builds the request starts itself
//     (SnapshotForRequest) fail and the one callerFloor starts
//     (SnapshotForTenantResolved) succeeds; the path takes the caller's floor
//     callerFloor read, not the request's generation.
//   - the lower bound (the owner's decision of 2026-12-19): the operator's
//     _global floor holds for the key whose home is the tenant's
//     configuration scope, where a tenant row that names the scope lower or
//     leaves it out replaced the _global map.
//
// RED on origin/root 3e1133cc (#760 without #762): every subtest except the
// controls and the probe's lower bound (the probe starts from the base). RED
// on 101b4017 (root merged into #762, before this change): the caller_row
// and caller_fails subtests of the chat tools, the ctx_update card and the
// daily report, caller_fails of the query's synthesis and backfill, and every
// caller_request_build_fails subtest.
//
//	go test -tags=integration ./internal/handler/ -run TestFloorOnTheRequestPathsOf760 -count=1 -v
package handler

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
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

// afStored is the stored form of the floor {scope: level}: a JSON string
// that holds the map, as PUT /api/settings writes it.
func afStored(scope, level string) string {
	inner, _ := json.Marshal(map[string]string{scope: level})
	raw, _ := json.Marshal(string(inner))
	return string(raw)
}

// afWrite floors scope to level where (tenant_row: tfr's admin, the row lands
// at tfr:m; global_row: the operator, at _global) through the API, and then
// breaks the row's level past it.
func afWrite(t *testing.T, f *tfrFixture, where, scope, level string) {
	t.Helper()
	at := tfrHome
	if where == "global_row" {
		at = store.GlobalScope
		f.setGlobal(t, map[string]string{scope: level})
	} else {
		f.setFloor(t, f.admin, map[string]string{scope: level}, tfrHome)
	}
	lbBreakRow(t, f, settings.ScopeFloorKey, at, afStored(scope, "bogus"))
}

// afBuilds counts the builds of the caller's home generation: failed and
// built.
type afBuilds struct{ failed, built atomic.Int64 }

// afCaller is the configuration store of a run whose caller keeps the floor
// row at home naming scope: mode caller_row_unknown_level breaks that row's
// level past the API; caller_fails keeps it readable and makes every build of
// home fail; caller_request_build_fails makes the builds the request starts
// itself fail and the one SnapshotForTenantResolved starts succeed. The two
// are told apart by a value of the context the build was started with
// (afStore). A failed build is not cached, so each later read builds again.
func afCaller(t *testing.T, f *tfrFixture, mode, home, scope string, n *afBuilds) ConfigStore {
	t.Helper()
	if mode == "caller_row_unknown_level" {
		lbBreakRow(t, f, settings.ScopeFloorKey, home, afStored(scope, "bogus"))
		return lbStore(t, f, true)
	}
	cs := lbStore(t, f, true)
	ov := settings.TenantOverlay(f.pool)
	cs.SetOverlay(func(ctx context.Context, base *config.Config, s string) (*config.Config, error) {
		if s == home {
			if resolvedRead := ctx.Value(afResolvedRead{}) != nil; mode == "caller_fails" || !resolvedRead {
				n.failed.Add(1)
				return nil, errors.New("af: injected build failure")
			}
			n.built.Add(1)
		}
		return ov(ctx, base, s)
	})
	return afStore{cs}
}

// afStore is a config.Store that marks the builds its
// SnapshotForTenantResolved starts with afResolvedRead.
type afStore struct{ *config.Store }

type afResolvedRead struct{}

func (s afStore) SnapshotForTenantResolved(ctx context.Context, tenantScope string) (*config.Config, bool) {
	return s.Store.SnapshotForTenantResolved(context.WithValue(ctx, afResolvedRead{}, true), tenantScope)
}

// afCallerModes are the ways the caller's own row can fail to hold.
var afCallerModes = []string{"caller_row_unknown_level", "caller_fails", "caller_request_build_fails"}

// afBuilt fails the test when a mode that fails builds never asked for the
// caller's generation.
func afBuilt(t *testing.T, mode string, n *afBuilds) {
	t.Helper()
	if mode != "caller_row_unknown_level" && n.failed.Load() == 0 {
		t.Fatal("premise: the path never asked for the caller's generation")
	}
}

// afResolved is checked after the wire: in mode caller_request_build_fails
// the caller's floor must have come from a build that succeeded, or the
// subtest cannot tell the caller's floor from an error.
func afResolved(t *testing.T, mode string, n *afBuilds) {
	t.Helper()
	if mode == "caller_request_build_fails" && n.built.Load() == 0 {
		t.Error("premise: no build of the caller's generation succeeded")
	}
}

// afChatLLM is chatLLM whose first answer calls tool with args (JSON).
func afChatLLM(t *testing.T, tool, args string) *chatLLM {
	t.Helper()
	c := &chatLLM{}
	frame := func(j string) string { return "data: " + j + "\n\n" }
	quoted, _ := json.Marshal(args)
	call := frame(`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"c1","type":"function","function":{"name":"`+tool+`","arguments":`+string(quoted)+`}}]},"finish_reason":null}]}`) +
		frame(`{"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`) +
		frame(`{"choices":[],"usage":{"prompt_tokens":20,"completion_tokens":8}}`) + "data: [DONE]\n\n"
	answer := frame(`{"choices":[{"index":0,"delta":{"content":"done"},"finish_reason":null}]}`) +
		frame(`{"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`) +
		frame(`{"choices":[],"usage":{"prompt_tokens":10,"completion_tokens":5}}`) + "data: [DONE]\n\n"
	c.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw := new(strings.Builder)
		_, _ = io.Copy(raw, r.Body)
		c.mu.Lock()
		c.bodies = append(c.bodies, raw.String())
		n := len(c.bodies)
		c.mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		if n == 1 {
			_, _ = w.Write([]byte(call))
			return
		}
		_, _ = w.Write([]byte(answer))
	}))
	t.Cleanup(c.srv.Close)
	return c
}

// afChatTurn is chatTurn with the stage runner the handler wires
// (NewChatHandler), so that ctx_update stages its card.
func (f *tfrFixture) afChatTurn(t *testing.T, cs ConfigStore, llm *chatLLM, ar *auth.AuthResult) string {
	t.Helper()
	ctx := context.WithValue(context.Background(), authResultKey, ar)
	bpool := backends.NewPool(nil, nil)
	bpool.SeedSnapshotForTest([]backends.Backend{{ID: "c", Name: "af-chat", Host: llm.srv.URL, Model: "m",
		Trust: backends.TrustNonPersonal, Roles: []string{backends.RoleChat}, Enabled: true, Priority: 1}})
	h := &ChatHandler{pool: f.pool, cfg: cs, blocktypes: f.reg}
	h.stageRunner = &chatStageRunner{pool: f.pool, cfg: cs, blocktypes: f.reg}
	ex := h.turnExecutor(ctx, cs.SnapshotForRequest(ctx))
	d := dispatch.New(nil, dispatch.DefaultSettings())
	t.Cleanup(d.Close)
	eng := chat.NewEngine(f.pool, chat.NewPoolProvider(bpool, nil), ex, chat.Config{}, d)
	sess, err := store.CreateSession(ctx, f.pool, ar.HomeScope, ar.ReadScopes, ar.ApiKeyID, "")
	if err != nil {
		t.Fatal(err)
	}
	ev := &chatEvents{}
	if err := eng.RunTurn(ctx, ar, sess, "what does the block say?", backends.SensPublic, true, ev); err != nil {
		t.Fatalf("turn: %v", err)
	}
	return ev.String()
}

// afEmbed gives the block titled title a vector of the query wire's model.
func (f *tfrFixture) afEmbed(t *testing.T, title string) {
	t.Helper()
	vec := make([]float32, 1024)
	for i := range vec {
		vec[i] = float32((i % 2) * 2)
	}
	if err := store.StoreEmbedding(context.Background(), f.pool, f.idOf(t, title), "test-embed", vec); err != nil {
		t.Fatal(err)
	}
}

// afUnownedReader is a key of tfo whose home scope no tenant owns and which
// reads tfr:x through a grant to tfo.
func (f *tfrFixture) afUnownedReader(t *testing.T) *auth.AuthResult {
	t.Helper()
	if _, err := store.CreateTenantGrant(context.Background(), f.pool, f.other, tfrFloored, ""); err != nil {
		t.Fatal(err)
	}
	ar := f.key(t, "af-unowned", lbUnowned, nil, f.other, auth.RoleMember)
	if !contains(ar.ReadScopes, tfrFloored) {
		t.Fatalf("premise: the key reads %v, want %s among them", ar.ReadScopes, tfrFloored)
	}
	return ar
}

// afDailyRefused fails the test unless the daily report answered that the
// floor could not be read and the digest backend did not get title.
func afDailyRefused(t *testing.T, w *httptest.ResponseRecorder, rec *tfrWire, title string) {
	t.Helper()
	if rec.got("/api/chat", title) {
		t.Errorf("the digest backend received %q, whose floor row could not take effect", title)
	}
	if w.Code != http.StatusInternalServerError || !strings.Contains(w.Body.String(), "sensitivity floor unreadable") {
		t.Errorf("answer %d %s: want 500 naming the unreadable floor", w.Code, w.Body.String())
	}
}

// afProbe runs the stored-space probe of the re-embed migration on cs (one
// row, taking public only, on p): the oldest stored block is of tfr:x, the
// next of tfr:a.
func (f *tfrFixture) afProbe(t *testing.T, p *probeWire, cs *config.Store) error {
	t.Helper()
	h := NewManageHandler(f.pool, cs, nil, backends.NewPool(f.pool, nil), nil, nil, nil, nil)
	h.SetAdmitter(snapshotTestAdmitter(t))
	probes, err := h.endpointProbes(context.Background(), emcBackendName, emcFromModel, emcToModel, storedOrText, nil)
	t.Logf("probes %d, error %v", len(probes), err)
	return err
}

// afProbeFixture seeds the probe's row on p and the stored vectors of the
// block of tfr:x and of a younger block of tfr:a.
func (f *tfrFixture) afProbeFixture(t *testing.T, p *probeWire) {
	t.Helper()
	emcSeedModels(t, f.pool)
	f.probeRow(t, p.srv.URL)
	f.stored(t, f.idOf(t, tfrTitle))
	f.stored(t, f.block(t, tfrFirst, "af stored block of tfr:a"))
}

func TestFloorOnTheRequestPathsOf760(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	internal, personal, credentials := string(backends.SensInternal), string(backends.SensPersonal), string(backends.SensCredentials)

	// #758 on the rows the owner fold reads.
	for _, where := range []string{"tenant_row", "global_row"} {
		t.Run("daily_report_"+where+"_unknown_level", func(t *testing.T) {
			f := lbSetup(t)
			f.block(t, tfrFirst, "af daily block of tfr:a")
			afWrite(t, f, where, tfrFirst, personal)
			rec := tfrNewWire(t)
			w := f.daily(t, lbStore(t, f, true), rec, f.key(t, "af-daily", tfrFirst, nil, f.tenant, auth.RoleMember))
			afDailyRefused(t, w, rec, "af daily block")
		})
		t.Run("chat_tools_"+where+"_unknown_level", func(t *testing.T) {
			f := lbSetup(t)
			afWrite(t, f, where, tfrFloored, personal)
			reader := f.key(t, "af-chat", tfrFirst, []string{tfrFirst, tfrFloored}, f.tenant, auth.RoleMember)
			llm := newChatLLM(t, f.idOf(t, tfrTitle))
			events := f.afChatTurn(t, lbStore(t, f, true), llm, reader)
			if llm.calls() == 0 || !strings.Contains(events, "tool_result") {
				t.Fatalf("premise: the model did not call ctx_get on the block:\n%s", events)
			}
			if llm.got("body of " + tfrTitle) {
				t.Error("the chat backend received the tool result of a block whose floor row could not take effect")
			}
		})
		t.Run("grantee_floor_"+where+"_unknown_level", func(t *testing.T) {
			f := lbSetup(t)
			f.lbPublicQuestions(t)
			id := f.block(t, tfrOther, "tfo granted block quuxgrant zebrafinch")
			if _, err := store.CreateBlockGrant(context.Background(), f.pool, id, f.tenant, ""); err != nil {
				t.Fatal(err)
			}
			afWrite(t, f, where, tfrFloored, credentials)
			rec := tfrNewWire(t)
			body := f.grantedQuery(t, lbStore(t, f, true), rec, f.key(t, "af-grantee", tfrFirst, nil, f.tenant, auth.RoleMember), "quuxgrant")
			if rec.got("/api/chat", "zebrafinch") {
				t.Error("the synthesis backend received the granted block although a floor row of the grantee could not take effect")
			}
			if !strings.Contains(body, `"required_sensitivity":"credentials"`) {
				t.Errorf("answer %s: want the granted block at credentials", body)
			}
		})
		t.Run("migration_probe_"+where+"_unknown_level", func(t *testing.T) {
			f, p := lbSetup(t), newProbeWire(t)
			f.afProbeFixture(t, p)
			afWrite(t, f, where, tfrFloored, internal)
			err := f.afProbe(t, p, lbStore(t, f, true))
			if p.got(tfrTitle) || p.got("af stored block of tfr:a") {
				t.Error("the probe embedded a stored block on a row that takes public only, with a floor row that could not take effect")
			}
			if err == nil || !strings.Contains(err.Error(), "sensitivity floor") {
				t.Errorf("error %v: want the probe refused for the floor it could not read", err)
			}
		})
	}

	// #758 and B1: the caller's own row, which the owner fold does not read.
	// tfo reads tfr:x through a grant; its admin raises tfr:x to credentials
	// with a row at tfo:o. Each subtest first shows the send without that row.
	for _, mode := range afCallerModes {
		t.Run("chat_tools_granted_scope_"+mode, func(t *testing.T) {
			f := lbSetup(t)
			reader := f.grantedReader(t, tfrFloored)
			id := f.idOf(t, tfrTitle)
			first := newChatLLM(t, id)
			f.afChatTurn(t, lbStore(t, f, true), first, reader)
			if !first.got("body of " + tfrTitle) {
				t.Fatal("premise: without a row of tfo the tool result did not reach the chat backend")
			}
			f.setFloor(t, f.key(t, "af-tfo-admin", tfrOther, nil, f.other, auth.RoleAdmin), map[string]string{tfrFloored: credentials}, tfrOther)
			var builds afBuilds
			cs := afCaller(t, f, mode, tfrOther, tfrFloored, &builds)
			llm := newChatLLM(t, id)
			events := f.afChatTurn(t, cs, llm, reader)
			afBuilt(t, mode, &builds)
			if llm.calls() == 0 || !strings.Contains(events, "tool_result") {
				t.Fatalf("premise: the model did not call ctx_get on the block:\n%s", events)
			}
			if llm.got("body of " + tfrTitle) {
				t.Error("the chat backend received the tool result of a block the caller's own row raises to credentials")
			}
			afResolved(t, mode, &builds)
		})

		// The ctx_update card of a block at the caller's home, which no tenant
		// owns; the caller's row there floors it to personal.
		t.Run("chat_update_card_unowned_home_"+mode, func(t *testing.T) {
			f := lbSetup(t)
			reader := f.key(t, "af-unowned", lbUnowned, nil, f.other, auth.RoleMember)
			const before, after = "af card block before the row", "af card block after the row"
			first := afChatLLM(t, "ctx_update", `{"id":"`+f.block(t, lbUnowned, before)+`","tags":["afcard"]}`)
			f.afChatTurn(t, lbStore(t, f, true), first, reader)
			if !first.got(before) {
				t.Fatal("premise: without a row the staged card did not reach the chat backend")
			}
			lbInsertRow(t, f, settings.ScopeFloorKey, lbUnowned, afStored(lbUnowned, personal))
			id := f.block(t, lbUnowned, after)
			var builds afBuilds
			cs := afCaller(t, f, mode, lbUnowned, lbUnowned, &builds)
			llm := afChatLLM(t, "ctx_update", `{"id":"`+id+`","tags":["afcard"]}`)
			events := f.afChatTurn(t, cs, llm, reader)
			afBuilt(t, mode, &builds)
			if !strings.Contains(events, "staged") {
				t.Fatalf("premise: the update was not staged:\n%s", events)
			}
			if llm.got(after) {
				t.Error("the chat backend received the staged card of a block the caller's own row floors to personal")
			}
			afResolved(t, mode, &builds)
		})

		t.Run("daily_report_unowned_home_"+mode, func(t *testing.T) {
			f := lbSetup(t)
			reader := f.key(t, "af-unowned", lbUnowned, nil, f.other, auth.RoleMember)
			f.block(t, lbUnowned, "af daily block of lbl:home")
			lbInsertRow(t, f, settings.ScopeFloorKey, lbUnowned, afStored(lbUnowned, personal))
			var builds afBuilds
			cs := afCaller(t, f, mode, lbUnowned, lbUnowned, &builds)
			rec := tfrNewWire(t)
			w := f.daily(t, cs, rec, reader)
			afBuilt(t, mode, &builds)
			if mode == "caller_request_build_fails" {
				// The caller's floor was read: personal, above the digest backend.
				if rec.got("/api/chat", "af daily block") {
					t.Error("the digest backend received a title the caller's own row floors to personal")
				}
				afResolved(t, mode, &builds)
				return
			}
			afDailyRefused(t, w, rec, "af daily block")
		})

		// The query path: the annotation of the candidates for synthesis (the
		// block has a vector) and the embed backfill (it has none).
		t.Run("query_synthesis_granted_scope_"+mode, func(t *testing.T) {
			f := lbSetup(t)
			f.lbPublicQuestions(t)
			reader := f.grantedReader(t, tfrFloored)
			f.afEmbed(t, tfrTitle)
			f.setFloor(t, f.key(t, "af-tfo-admin", tfrOther, nil, f.other, auth.RoleAdmin), map[string]string{tfrFloored: credentials}, tfrOther)
			var builds afBuilds
			cs := afCaller(t, f, mode, tfrOther, tfrFloored, &builds)
			rec := tfrNewWire(t)
			body := f.grantedQuery(t, cs, rec, reader, tfrTitle)
			afBuilt(t, mode, &builds)
			if rec.got("/api/chat", "body of "+tfrTitle) {
				t.Error("the synthesis backend received a block the caller's own row raises to credentials")
			}
			if !strings.Contains(body, `"required_sensitivity":"credentials"`) {
				t.Errorf("answer %s: want the candidate at credentials", body)
			}
			afResolved(t, mode, &builds)
		})
		// The backfill's fold covers the caller's read scopes, its home among
		// them: a home of its own tenant is read there. A home no tenant owns
		// is not.
		t.Run("query_backfill_unowned_home_"+mode, func(t *testing.T) {
			f := lbSetup(t)
			f.lbPublicQuestions(t)
			reader := f.afUnownedReader(t)
			lbInsertRow(t, f, settings.ScopeFloorKey, lbUnowned, afStored(tfrFloored, credentials))
			var builds afBuilds
			cs := afCaller(t, f, mode, lbUnowned, tfrFloored, &builds)
			rec := tfrNewWire(t)
			f.grantedQuery(t, cs, rec, reader, bw2GoldenQuery)
			afBuilt(t, mode, &builds)
			if rec.got("/api/embed", tfrTitle) || f.embedded(t, tfrTitle) {
				t.Error("the public embed backend received a block the caller's own row raises to credentials")
			}
			afResolved(t, mode, &builds)
		})
	}

	// The grantee floor takes the caller's floor callerFloor read: the
	// request's own builds of its home fail, the resolved read succeeds. The
	// key's home is no tenant's, so no owner fold reads its row.
	t.Run("grantee_floor_unowned_home_caller_request_build_fails", func(t *testing.T) {
		f := lbSetup(t)
		f.lbPublicQuestions(t)
		id := f.block(t, tfrFirst, "tfr granted block quuxgrant zebrafinch")
		if _, err := store.CreateBlockGrant(context.Background(), f.pool, id, f.other, ""); err != nil {
			t.Fatal(err)
		}
		reader := f.key(t, "af-unowned", lbUnowned, nil, f.other, auth.RoleMember)
		lbInsertRow(t, f, settings.ScopeFloorKey, lbUnowned, afStored(tfrOther, credentials))
		var builds afBuilds
		cs := afCaller(t, f, "caller_request_build_fails", lbUnowned, tfrOther, &builds)
		rec := tfrNewWire(t)
		body := f.grantedQuery(t, cs, rec, reader, "quuxgrant")
		afBuilt(t, "caller_request_build_fails", &builds)
		if rec.got("/api/chat", "zebrafinch") {
			t.Error("the synthesis backend received the granted block although the caller's own row floors the grantee's scope to credentials")
		}
		if !strings.Contains(body, `"required_sensitivity":"credentials"`) {
			t.Errorf("answer %s: want the granted block at credentials", body)
		}
		afResolved(t, "caller_request_build_fails", &builds)
	})

	// The controls of the caller subtests without the row: the daily report of
	// the unowned home, the backfill and the synthesis of the granted scope
	// send.
	t.Run("caller_controls_without_the_row", func(t *testing.T) {
		f := lbSetup(t)
		f.lbPublicQuestions(t)
		granted := f.grantedReader(t, tfrFloored)
		unowned := f.key(t, "af-unowned", lbUnowned, nil, f.other, auth.RoleMember)
		f.block(t, lbUnowned, "af daily block of lbl:home")
		rec := tfrNewWire(t)
		if w := f.daily(t, lbStore(t, f, true), rec, unowned); w.Code != http.StatusOK || !rec.got("/api/chat", "af daily block") {
			t.Errorf("premise: without a row the daily report of %s did not reach the digest backend (%d)", lbUnowned, w.Code)
		}
		rec = tfrNewWire(t)
		f.grantedQuery(t, lbStore(t, f, true), rec, unowned, bw2GoldenQuery)
		if !rec.got("/api/embed", tfrTitle) && !f.embedded(t, tfrTitle) {
			t.Error("premise: without a row the backfill did not embed the granted block")
		}
		rec = tfrNewWire(t)
		f.grantedQuery(t, lbStore(t, f, true), rec, granted, tfrTitle)
		if !rec.got("/api/chat", "body of "+tfrTitle) {
			t.Error("premise: without a row the synthesis backend did not receive the granted block")
		}
	})

	// The lower bound: the operator floors a scope at _global, and tfr's admin
	// whose home is tfr:a, the configuration scope, writes a row that names
	// the scope lower or leaves it out. The key reads with home tfr:a.
	for _, c := range []struct {
		name string
		row  func(scope string) map[string]string
	}{
		{"row_lower", func(scope string) map[string]string { return map[string]string{scope: string(backends.SensPublic)} }},
		{"row_omits", func(string) map[string]string { return map[string]string{"tfr:y": personal} }},
	} {
		lower := func(t *testing.T, f *tfrFixture, scope, level string) {
			t.Helper()
			f.setGlobal(t, map[string]string{scope: level})
			f.setFloor(t, f.key(t, "af-admin-a", tfrFirst, []string{tfrFloored}, f.tenant, auth.RoleAdmin), c.row(scope), tfrFirst)
		}
		t.Run("daily_report_keeps_the_global_floor_"+c.name, func(t *testing.T) {
			f := lbSetup(t)
			f.block(t, tfrFirst, "af daily block of tfr:a")
			caller := f.key(t, "af-daily", tfrFirst, nil, f.tenant, auth.RoleMember)
			first := tfrNewWire(t)
			if w := f.daily(t, lbStore(t, f, true), first, caller); w.Code != http.StatusOK || !first.got("/api/chat", "af daily block") {
				t.Fatalf("premise: without a floor the report did not reach the digest backend (%d)", w.Code)
			}
			lower(t, f, tfrFirst, personal)
			rec := tfrNewWire(t)
			f.daily(t, lbStore(t, f, true), rec, caller)
			if rec.got("/api/chat", "af daily block") {
				t.Error("the digest backend, which takes internal only, received a title of tfr:a, which the operator floored to personal")
			}
		})
		t.Run("chat_tools_keep_the_global_floor_"+c.name, func(t *testing.T) {
			f := lbSetup(t)
			lower(t, f, tfrFloored, personal)
			reader := f.key(t, "af-chat", tfrFirst, []string{tfrFirst, tfrFloored}, f.tenant, auth.RoleMember)
			llm := newChatLLM(t, f.idOf(t, tfrTitle))
			events := f.afChatTurn(t, lbStore(t, f, true), llm, reader)
			if llm.calls() == 0 || !strings.Contains(events, "tool_result") {
				t.Fatalf("premise: the model did not call ctx_get on the block:\n%s", events)
			}
			if llm.got("body of " + tfrTitle) {
				t.Error("the chat backend, which takes internal only, received a block of tfr:x, which the operator floored to personal")
			}
		})
		t.Run("grantee_floor_keeps_the_global_floor_"+c.name, func(t *testing.T) {
			f := lbSetup(t)
			f.lbPublicQuestions(t)
			id := f.block(t, tfrOther, "tfo granted block quuxgrant zebrafinch")
			if _, err := store.CreateBlockGrant(context.Background(), f.pool, id, f.tenant, ""); err != nil {
				t.Fatal(err)
			}
			lower(t, f, tfrFloored, credentials)
			rec := tfrNewWire(t)
			body := f.grantedQuery(t, lbStore(t, f, true), rec, f.key(t, "af-grantee", tfrFirst, nil, f.tenant, auth.RoleMember), "quuxgrant")
			if rec.got("/api/chat", "zebrafinch") {
				t.Error("the synthesis backend received the granted block although the operator floors a scope of the grantee to credentials")
			}
			if !strings.Contains(body, `"required_sensitivity":"credentials"`) {
				t.Errorf("answer %s: want the granted block at credentials", body)
			}
		})
		// A control: the probe started from the base before #762 as well.
		t.Run("migration_probe_keeps_the_global_floor_"+c.name, func(t *testing.T) {
			f, p := lbSetup(t), newProbeWire(t)
			f.afProbeFixture(t, p)
			lower(t, f, tfrFloored, internal)
			if err := f.afProbe(t, p, lbStore(t, f, true)); err != nil || !p.got("af stored block of tfr:a") {
				t.Errorf("premise: the probe did not embed the oldest stored block the row may see (error %v)", err)
			}
			if p.got(tfrTitle) {
				t.Errorf("the probe embedded %q on a row that takes public only, which the operator floored to internal", tfrTitle)
			}
		})
	}
}

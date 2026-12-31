//go:build integration

// Issue #750, the second wave: the request paths a tenant's floor did not
// reach after #747. The fixture is that of TestTenantFloorHoldsForEveryKey
// (tenant tfr owns tfr:a, its first scope, tfr:m and tfr:x; its tenant admin,
// home tfr:m, writes the rows through PUT /api/settings, so they land at
// tfr:m; tenant tfo owns tfo:o and has no rows). Each subtest reads what a
// backend received on the wire, and, where a floor can fail to be read, runs
// again with the generation of tfr:m failing: the path then sends nothing of
// tfr, its unfloored blocks included.
//
//   - daily_report: POST /api/synthesize/daily sent the titles of the
//     caller's new blocks to digest at a constant internal, with no floor at
//     all (a row at the caller's home scope included).
//   - migration_probe: the stored-space probe of create, status and confirm
//     embedded the oldest stored block a row may see by the base
//     configuration's floor alone.
//   - grantee_floor: a grant-mediated block took the grantee's strictest floor
//     from the caller's home generation alone (granteeScopeFloor), so a row
//     another admin of the grantee wrote at another scope did not hold, and
//     a lookup error gave the GrantFloorDefault.
//   - chat_tools: a web chat tool result took the blocks' stored level alone,
//     and the next model call of the turn sent it to a chat backend below the
//     block's floor.
//
// RED on origin/root 87cfed51: every subtest; the failing runs send tfr's
// unfloored block (the daily report and the chat turn), run the probe, or
// send the granted block at personal.
//
//	go test -tags=integration ./internal/handler/ -run TestTenantFloorHoldsOnTheRemainingRequestPaths -count=1 -v
package handler

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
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

// failingStore is configStore with the generation of tfr:m failing to
// build; builds counts the attempts.
func (f *tfrFixture) failingStore(armOn bool, builds *atomic.Int64) *config.Store {
	cs := f.configStore(armOn)
	ov := settings.TenantOverlay(f.pool)
	cs.SetOverlay(func(ctx context.Context, base *config.Config, scope string) (*config.Config, error) {
		if scope == tfrHome {
			builds.Add(1)
			return nil, errors.New("tfr: injected build failure")
		}
		return ov(ctx, base, scope)
	})
	return cs
}

// block writes a public block of scope through store.UpsertBlock and returns
// its id.
func (f *tfrFixture) block(t *testing.T, scope, title string) string {
	t.Helper()
	b, err := store.UpsertBlock(context.Background(), f.pool, "tfr", title, "body of "+title, nil, nil, scope, true,
		store.SensitivityWrite{Value: backends.SensPublic}, "")
	if err != nil {
		t.Fatalf("write %q: %v", title, err)
	}
	return b.ID
}

// idOf is the id of the block titled title.
func (f *tfrFixture) idOf(t *testing.T, title string) string {
	t.Helper()
	var id string
	if err := f.pool.QueryRow(context.Background(), `SELECT id::text FROM context_blocks WHERE title = $1`, title).Scan(&id); err != nil {
		t.Fatalf("id of %q: %v", title, err)
	}
	return id
}

// daily runs POST /api/synthesize/daily as ar on cs, against a digest
// backend on rec that takes internal and nothing above.
func (f *tfrFixture) daily(t *testing.T, cs ConfigStore, rec *tfrWire, ar *auth.AuthResult) *httptest.ResponseRecorder {
	t.Helper()
	bpool := backends.NewPool(nil, nil)
	bpool.SeedSnapshotForTest([]backends.Backend{{ID: "d", Name: "tfr-digest", Host: rec.srv.URL, Protocol: backends.ProtocolOllama,
		Model: "test-chat", Trust: backends.TrustNonPersonal, Enabled: true, Priority: 1, NumCtx: 8192, Roles: []string{backends.RoleDigest}}})
	h := NewSynthesizeHandler(f.pool, bpool, f.reg, snapshotTestAdmitter(t), cs)
	req := httptest.NewRequest(http.MethodPost, "/api/synthesize/daily", nil).
		WithContext(context.WithValue(context.Background(), authResultKey, ar))
	w := httptest.NewRecorder()
	h.HandleDaily(w, req)
	t.Logf("daily as %s: %d %s", ar.HomeScope, w.Code, strings.TrimSpace(w.Body.String()))
	return w
}

// probeWire is an embed endpoint that routes by model name (emcFromModel,
// emcToModel; any other name 404) and records every body.
type probeWire struct {
	srv    *httptest.Server
	mu     sync.Mutex
	bodies []string
}

func newProbeWire(t *testing.T) *probeWire {
	t.Helper()
	p := &probeWire{}
	p.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Model string `json:"model"`
			Input any    `json:"input"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		raw, _ := json.Marshal(req.Input)
		p.mu.Lock()
		p.bodies = append(p.bodies, string(raw))
		p.mu.Unlock()
		seed := 0
		switch req.Model {
		case emcFromModel:
			seed = 1
		case emcToModel:
			seed = 2
		default:
			http.Error(w, `{"error":"model not found"}`, http.StatusNotFound)
			return
		}
		vec := make([]float64, 1024)
		for i := range vec {
			vec[i] = float64((i*seed*7919)%13) - 6
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"embeddings": [][]float64{vec}})
	}))
	t.Cleanup(p.srv.Close)
	return p
}

func (p *probeWire) got(s string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, b := range p.bodies {
		if strings.Contains(b, s) {
			return true
		}
	}
	return false
}

// stored gives block id the vectors a migration from emcFromModel to
// emcToModel stores for it.
func (f *tfrFixture) stored(t *testing.T, id string) {
	t.Helper()
	ctx := context.Background()
	v := make([]float32, 1024)
	v[0] = 1
	if err := store.StoreEmbedding(ctx, f.pool, id, emcFromModel, v); err != nil {
		t.Fatal(err)
	}
	if err := store.StoreEmbeddingNext(ctx, f.pool, id, emcToModel, v); err != nil {
		t.Fatal(err)
	}
}

// probeRow writes the migration's target row at host, taking public only.
func (f *tfrFixture) probeRow(t *testing.T, host string) {
	t.Helper()
	ctx := context.Background()
	tx, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := store.CreateBackend(ctx, tx, &backends.Backend{
		Name: emcBackendName, Host: host, Protocol: backends.ProtocolOllama,
		ProviderClass: backends.ProviderGeneric, Trust: backends.TrustPublic,
		Locality: backends.LocalityLocal, Roles: []string{backends.RoleEmbed},
		ModelMap: map[string]backends.ModelSpec{
			"default": {Model: emcFromModel}, "embed": {Model: emcFromModel}, "embed_next": {Model: emcToModel},
		},
		Enabled: true, Scope: backends.GlobalScope,
	}, nil); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
}

// grantedQuery runs POST /api/query with synthesis as ar, against a public
// embed backend and a synthesis backend that takes personal and nothing
// above, both on rec. It returns the answer's body.
func (f *tfrFixture) grantedQuery(t *testing.T, cs ConfigStore, rec *tfrWire, ar *auth.AuthResult, q string) string {
	t.Helper()
	bpool := backends.NewPool(nil, nil)
	bpool.SeedSnapshotForTest([]backends.Backend{
		{ID: "e", Name: "tfr-embed", Host: rec.srv.URL, Protocol: backends.ProtocolOllama,
			Model: "test-embed", Trust: backends.TrustPublic, Enabled: true, Priority: 1, Roles: []string{backends.RoleEmbed}},
		{ID: "t", Name: "tfr-translate", Host: rec.srv.URL, Protocol: backends.ProtocolOllama,
			Model: "test-chat", Trust: backends.TrustFull, Enabled: true, Priority: 1, Roles: []string{backends.RoleTranslate}},
		{ID: "s", Name: "tfr-synthesis", Host: rec.srv.URL, Protocol: backends.ProtocolOllama,
			Model: "test-chat", Trust: backends.TrustNoCredentials, Enabled: true, Priority: 1, NumCtx: 8192, Roles: []string{backends.RoleSynthesis}},
	})
	h := NewQueryHandler(f.pool, cs, bpool, nil, f.reg, snapshotTestAdmitter(t))
	raw, _ := json.Marshal(map[string]any{"query": q, "synthesize": true, "sensitivity": "public"})
	req := httptest.NewRequest(http.MethodPost, "/api/query", strings.NewReader(string(raw))).
		WithContext(context.WithValue(context.Background(), authResultKey, ar))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.HandleQuery(w, req)
	body := strings.TrimSpace(w.Body.String())
	t.Logf("query as %s: %d %s", ar.HomeScope, w.Code, body)
	return body
}

// chatLLM is an OpenAI-compatible streaming chat backend: its first answer
// calls ctx_get on block, every later one answers. It records every body.
type chatLLM struct {
	srv    *httptest.Server
	mu     sync.Mutex
	bodies []string
}

func newChatLLM(t *testing.T, block string) *chatLLM {
	t.Helper()
	c := &chatLLM{}
	frame := func(j string) string { return "data: " + j + "\n\n" }
	args, _ := json.Marshal(`{"id":"` + block + `"}`)
	call := frame(`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"c1","type":"function","function":{"name":"ctx_get","arguments":`+string(args)+`}}]},"finish_reason":null}]}`) +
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

func (c *chatLLM) got(s string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, b := range c.bodies {
		if strings.Contains(b, s) {
			return true
		}
	}
	return false
}

func (c *chatLLM) calls() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.bodies)
}

// chatEvents records the turn's events by type.
type chatEvents struct {
	mu     sync.Mutex
	events []string
}

func (e *chatEvents) Event(typ string, data any) error {
	raw, _ := json.Marshal(data)
	e.mu.Lock()
	e.events = append(e.events, typ+" "+string(raw))
	e.mu.Unlock()
	return nil
}

func (e *chatEvents) String() string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return strings.Join(e.events, "\n")
}

// chatTurn runs one web chat turn of a session of ar (its home scope, its
// read scopes) on cs: the executor is the one the chat handler builds for a
// turn (turnExecutor), the provider the production pool provider over a chat
// backend on llm that takes internal and nothing above.
func (f *tfrFixture) chatTurn(t *testing.T, cs *config.Store, llm *chatLLM, ar *auth.AuthResult) string {
	t.Helper()
	ctx := context.WithValue(context.Background(), authResultKey, ar)
	bpool := backends.NewPool(nil, nil)
	bpool.SeedSnapshotForTest([]backends.Backend{{ID: "c", Name: "tfr-chat", Host: llm.srv.URL, Model: "m",
		Trust: backends.TrustNonPersonal, Roles: []string{backends.RoleChat}, Enabled: true, Priority: 1}})
	h := &ChatHandler{pool: f.pool, cfg: cs, blocktypes: f.reg}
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

func TestTenantFloorHoldsOnTheRemainingRequestPaths(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}

	// 7. POST /api/synthesize/daily: tfr's admin floors tfr:a, the caller's
	// home scope, from another home scope; the default tenant's admin floors
	// private at private, the caller's own home scope. tfo has no rows.
	t.Run("daily_report", func(t *testing.T) {
		f := tfrSetup(t)
		f.block(t, tfrFirst, "tfr daily block of tfr:a")
		f.block(t, tfrOther, "tfo daily block of tfo:o")
		f.setFloor(t, f.admin, map[string]string{tfrFirst: string(backends.SensPersonal)}, tfrHome)
		f.setFloor(t, f.defAdm, map[string]string{"private": string(backends.SensPersonal)}, "private")
		rec, cs := tfrNewWire(t), f.configStore(true)
		f.daily(t, cs, rec, f.key(t, "tfo-daily", tfrOther, nil, f.other, auth.RoleMember))
		if !rec.got("/api/chat", "tfo daily block") {
			t.Fatal("premise: the report of tfo (no rows) did not reach the digest backend")
		}
		f.daily(t, cs, rec, f.key(t, "tfr-daily", tfrFirst, nil, f.tenant, auth.RoleMember))
		f.daily(t, cs, rec, f.key(t, "default-daily", "private", nil, store.DefaultTenantID, auth.RoleMember))
		for _, title := range []string{"tfr daily block", tfrPrivate} {
			if rec.got("/api/chat", title) {
				t.Errorf("the digest backend, which takes internal only, received %q, whose scope its tenant floored to personal", title)
			}
		}
	})
	t.Run("daily_report_row_generation_fails", func(t *testing.T) {
		f := tfrSetup(t)
		f.block(t, tfrFirst, "tfr daily block of tfr:a")
		f.setFloor(t, f.admin, map[string]string{tfrFloored: string(backends.SensInternal)}, tfrHome) // tfr:a is not floored
		caller := f.key(t, "tfr-daily", tfrFirst, nil, f.tenant, auth.RoleMember)
		first := tfrNewWire(t)
		f.daily(t, f.configStore(true), first, caller)
		if !first.got("/api/chat", "tfr daily block") {
			t.Fatal("premise: tfr's report did not reach the digest backend while its floor could be read")
		}
		var builds atomic.Int64
		rec := tfrNewWire(t)
		w := f.daily(t, f.failingStore(true, &builds), rec, caller)
		if builds.Load() == 0 {
			t.Fatal("premise: the report never asked for the generation of tfr:m")
		}
		if rec.got("/api/chat", "tfr daily block") {
			t.Error("tfr's floor could not be read, and its report went to the digest backend all the same")
		}
		if w.Code != http.StatusInternalServerError || !strings.Contains(w.Body.String(), "sensitivity floor unreadable") {
			t.Errorf("answer %d %s: want 500 naming the unreadable floor", w.Code, w.Body.String())
		}
	})

	// 9. The stored-space probe of the re-embed migration: one row, taking
	// public only; the oldest stored block is of tfr:x, which tfr's admin
	// floors to internal, the next one of tfr:a.
	for _, failing := range []bool{false, true} {
		name := "migration_probe"
		if failing {
			name += "_row_generation_fails"
		}
		t.Run(name, func(t *testing.T) {
			f := tfrSetup(t)
			ctx := context.Background()
			emcSeedModels(t, f.pool)
			p := newProbeWire(t)
			f.probeRow(t, p.srv.URL)
			f.stored(t, f.idOf(t, tfrTitle))
			f.stored(t, f.block(t, tfrFirst, "tfr stored block of tfr:a"))
			f.setFloor(t, f.admin, map[string]string{tfrFloored: string(backends.SensInternal)}, tfrHome)
			var builds atomic.Int64
			cs := f.configStore(true)
			if failing {
				cs = f.failingStore(true, &builds)
			}
			h := NewManageHandler(f.pool, cs, nil, backends.NewPool(f.pool, nil), nil, nil, nil, nil)
			h.SetAdmitter(snapshotTestAdmitter(t))
			probes, err := h.endpointProbes(ctx, emcBackendName, emcFromModel, emcToModel, storedOrText, nil)
			t.Logf("probes %d, error %v", len(probes), err)
			if p.got(tfrTitle) {
				t.Errorf("the probe embedded %q on a row that takes public only, whose tenant floored its scope to internal", tfrTitle)
			}
			if !failing {
				if err != nil || !p.got("tfr stored block of tfr:a") {
					t.Errorf("premise: the probe did not embed the oldest stored block the row may see (error %v)", err)
				}
				return
			}
			if builds.Load() == 0 {
				t.Fatal("premise: the probe never asked for the generation of tfr:m")
			}
			if err == nil || !strings.Contains(err.Error(), "sensitivity floor") {
				t.Errorf("error %v: want the probe refused for the floor it could not read", err)
			}
			if p.got("tfr stored block of tfr:a") {
				t.Error("the floor could not be read, and the probe embedded a stored block all the same")
			}
		})
	}

	// 11. A block of tfo granted to tfr (a block grant): its egress floor is
	// the grantee's strictest, at whichever of its scopes the row sits.
	t.Run("grantee_floor", func(t *testing.T) {
		f := tfrSetup(t)
		f.publicQuestions(t)
		id := f.block(t, tfrOther, "tfo granted block quuxgrant zebrafinch")
		if _, err := store.CreateBlockGrant(context.Background(), f.pool, id, f.tenant, ""); err != nil {
			t.Fatal(err)
		}
		f.setFloor(t, f.admin, map[string]string{tfrFloored: string(backends.SensCredentials)}, tfrHome)
		rec := tfrNewWire(t)
		body := f.grantedQuery(t, askedPublic(t, f.configStore(true)), rec, f.key(t, "tfr-grantee", tfrFirst, nil, f.tenant, auth.RoleMember), "quuxgrant")
		if rec.got("/api/chat", "zebrafinch") {
			t.Error("the synthesis backend, which takes personal and below, received the granted block although the grantee floors one of its scopes to credentials")
		}
		if !strings.Contains(body, `"required_sensitivity":"credentials"`) {
			t.Errorf("answer %s: want the granted block at credentials", body)
		}
	})
	t.Run("grantee_floor_row_generation_fails", func(t *testing.T) {
		f := tfrSetup(t)
		f.publicQuestions(t)
		id := f.block(t, tfrOther, "tfo granted block quuxgrant zebrafinch")
		if _, err := store.CreateBlockGrant(context.Background(), f.pool, id, f.tenant, ""); err != nil {
			t.Fatal(err)
		}
		f.setFloor(t, f.admin, map[string]string{tfrFloored: string(backends.SensInternal)}, tfrHome)
		caller := f.key(t, "tfr-grantee", tfrFirst, nil, f.tenant, auth.RoleMember)
		first := tfrNewWire(t)
		f.grantedQuery(t, askedPublic(t, f.configStore(true)), first, caller, "quuxgrant")
		if !first.got("/api/chat", "zebrafinch") {
			t.Fatal("premise: the granted block did not reach the synthesis backend while the grantee's floor could be read")
		}
		var builds atomic.Int64
		rec := tfrNewWire(t)
		body := f.grantedQuery(t, askedPublic(t, f.failingStore(true, &builds)), rec, caller, "quuxgrant")
		if builds.Load() == 0 {
			t.Fatal("premise: the query never asked for the generation of tfr:m")
		}
		if rec.got("/api/chat", "zebrafinch") {
			t.Error("the grantee's floor could not be read, and the granted block went to the synthesis backend at the GrantFloorDefault")
		}
		if !strings.Contains(body, `"required_sensitivity":"credentials"`) {
			t.Errorf("answer %s: want the granted block at credentials", body)
		}
	})

	// 11, the other read: the grantee's scopes cannot be read (here: the
	// request has ended). The grant-mediated blocks count as credentials,
	// not as public with the GrantFloorDefault as the only bound.
	t.Run("grantee_floor_lookup_fails", func(t *testing.T) {
		f := tfrSetup(t)
		h := NewQueryHandler(f.pool, f.configStore(true), nil, nil, f.reg, nil)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if got := h.granteeScopeFloor(ctx, f.tenant, nil); got != backends.SensCredentials {
			t.Errorf("grantee floor with its lookup failing = %s, want credentials", got)
		}
	})

	// 12. A web chat turn: the model calls ctx_get on a block, and the tool
	// result goes back to the chat backend with the next call. The backend
	// takes internal and nothing above.
	t.Run("chat_tools", func(t *testing.T) {
		f := tfrSetup(t)
		f.setFloor(t, f.admin, map[string]string{tfrFloored: string(backends.SensPersonal)}, tfrHome)
		reader := f.key(t, "tfr-chat", tfrFirst, []string{tfrFirst, tfrFloored}, f.tenant, auth.RoleMember)
		if !contains(reader.ReadScopes, tfrFloored) {
			t.Fatalf("premise: the key reads %v, want %s among them", reader.ReadScopes, tfrFloored)
		}
		llm := newChatLLM(t, f.idOf(t, tfrTitle))
		events := f.chatTurn(t, f.configStore(true), llm, reader)
		t.Logf("events:\n%s", events)
		if llm.calls() == 0 || !strings.Contains(events, "tool_result") || !strings.Contains(events, tfrTitle) {
			t.Fatal("premise: the model did not call ctx_get on the block")
		}
		if llm.got("body of " + tfrTitle) {
			t.Errorf("the chat backend, which takes internal and below, received the content of a block its tenant floored to personal")
		}
	})
	t.Run("chat_tools_row_generation_fails", func(t *testing.T) {
		f := tfrSetup(t)
		f.setFloor(t, f.admin, map[string]string{tfrFloored: string(backends.SensInternal)}, tfrHome) // tfr:a is not floored
		const title = "tfr chat block of tfr:a"
		id := f.block(t, tfrFirst, title)
		reader := f.key(t, "tfr-chat", tfrFirst, nil, f.tenant, auth.RoleMember)
		first := newChatLLM(t, id)
		f.chatTurn(t, f.configStore(true), first, reader)
		if !first.got("body of " + title) {
			t.Fatal("premise: the tool result did not reach the chat backend while the floor could be read")
		}
		var builds atomic.Int64
		llm := newChatLLM(t, id)
		events := f.chatTurn(t, f.failingStore(true, &builds), llm, reader)
		t.Logf("events:\n%s", events)
		if builds.Load() == 0 {
			t.Fatal("premise: the turn never asked for the generation of tfr:m")
		}
		if llm.got("body of " + title) {
			t.Error("tfr's floor could not be read, and the tool result went to the chat backend all the same")
		}
	})
}

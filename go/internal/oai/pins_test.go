package oai_test

// Pinned model names (wave 1b of the harrier switch, pins.go): over the
// production route of each endpoint (the chat, embeddings and rerank rigs:
// registry, pool, real dispatcher and planner, federation, quota gate,
// limiter, row sink) and the model list. The scenario is the one that asked
// for it: a consumer stores vectors of the 8B under the alias "emb"; the
// embed role moves to harrier; the consumer must have been able to pin the
// 8B and keep it.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/pashagolub/pgxmock/v5"

	"github.com/GottZ/ctx/internal/auth"
	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/modelalias"
	"github.com/GottZ/ctx/internal/oai"
)

const (
	pin8B      = "qwen3-embedding-8b"
	pinHarrier = "harrier-oss-v1-0.6b"
)

// embedRow is an embedding row on e that serves role embed with model.
func embedRow(e *embedEngine, name, model string, prio int) backends.Backend {
	b := e.row(name, backends.ProtocolOpenAI, prio)
	b.ModelMap = map[string]backends.ModelSpec{"embed": {Model: model}}
	return b
}

// pinOnly is b offering model only pinned under embed: no role.
func pinOnly(b backends.Backend, model string) backends.Backend {
	b.Roles = nil
	b.ModelMap = map[string]backends.ModelSpec{backends.PinKeyPrefix + "embed": {Model: model}}
	return b
}

// switchRig is the embeddings rig over the two servers of the switch: before
// it the 8B serves the role and harrier nothing; switchTo moves the role.
type switchRig struct {
	*chatRig
	e8b, eh     *embedEngine
	before, aft []backends.Backend
}

func newSwitchRig(t *testing.T, opts ...rigOption) *switchRig {
	t.Helper()
	s := &switchRig{e8b: newEmbedEngine(t, 8), eh: newEmbedEngine(t, 8)}
	r8b := embedRow(s.e8b, "spark-8b", pin8B, 100)
	rh := embedRow(s.eh, "spark-harrier", pinHarrier, 200)
	idle := rh
	idle.Roles, idle.ModelMap = nil, nil
	s.before = []backends.Backend{r8b, idle}
	s.aft = []backends.Backend{pinOnly(r8b, pin8B), rh}
	s.chatRig = newEmbedRig(t, s.before, 4, 1, opts...)
	return s
}

func (s *switchRig) switchTo(rows []backends.Backend) { s.pool.SeedSnapshotForTest(rows) }

// served posts an embedding of model and returns the answer and which
// engines it reached.
func (s *switchRig) served(t *testing.T, model string) (chatAnswer, int64, int64) {
	t.Helper()
	b8, bh := s.e8b.hits.Load(), s.eh.hits.Load()
	a := s.postEmbed(t, embedBody(model, []string{"alpha", "beta"}))
	return a, s.e8b.hits.Load() - b8, s.eh.hits.Load() - bh
}

// TestPinSurvivesTheRoleSwitch (requirements 1 and 3): before the switch
// the alias and the pinned 8B both reach the 8B; after it — the role on
// harrier, the 8B behind a pin-only entry — the alias answers from harrier
// and the pinned name still from the 8B, with the pinned name in the body's
// model and Ctx-Model naming the model that served. Red: a membership by
// role (Pool.Chain for the pin) sends the pinned request to harrier after the
// switch; without pin-only entries (PinSpec reading only the role) it is a
// 404.
func TestPinSurvivesTheRoleSwitch(t *testing.T) {
	s := newSwitchRig(t)
	check := func(phase, model string, want8B bool, wantServed string) {
		t.Helper()
		a, h8, hh := s.served(t, model)
		rep := decodeEmbed(t, a)
		if rep.Model != model {
			t.Errorf("%s %s: body model %q, want %q", phase, model, rep.Model, model)
		}
		if got := a.header.Get(oai.HeaderModel); got != wantServed {
			t.Errorf("%s %s: %s %q, want %q", phase, model, oai.HeaderModel, got, wantServed)
		}
		if want8B && (h8 != 1 || hh != 0) || !want8B && (h8 != 0 || hh != 1) {
			t.Errorf("%s %s: engine hits 8B=%d harrier=%d, want the %v server", phase, model, h8, hh, map[bool]string{true: "8B", false: "harrier"}[want8B])
		}
	}
	check("before", "emb", true, pin8B)
	check("before", pin8B, true, pin8B)
	if a, _, _ := s.served(t, pinHarrier); a.status != http.StatusNotFound {
		t.Errorf("before: harrier pinned = %d, want 404 (no row serves it)", a.status)
	}
	s.switchTo(s.aft)
	check("after", "emb", false, pinHarrier)
	check("after", pin8B, true, pin8B)
	check("after", pinHarrier, false, pinHarrier)
	rows := s.rows.all()
	last := rows[len(rows)-2] // the pinned 8B request after the switch
	if last.Gateway.Alias != pin8B || last.Telemetry.Model != pin8B {
		t.Errorf("row of the pinned request: alias %q model %q, want both %q", last.Gateway.Alias, last.Telemetry.Model, pin8B)
	}
}

// TestPinNeverFailsOverToAnotherModel (requirement 1): the 8B row fails;
// the alias request fails over to harrier, the pinned request never does —
// it fails, harrier untouched — and with a second row of the same model the
// pinned request fails over to that one. Red: the pinned chain by role.
func TestPinNeverFailsOverToAnotherModel(t *testing.T) {
	eA, eB, eH := newEmbedEngine(t, 8), newEmbedEngine(t, 8), newEmbedEngine(t, 8)
	eA.setRespond(func(w http.ResponseWriter, _ *http.Request, _ int64, _ []string) bool {
		w.WriteHeader(http.StatusBadGateway) // a class the walk fails over on
		return true
	})
	a8 := embedRow(eA, "a-8b", pin8B, 300)
	h := embedRow(eH, "h-harrier", pinHarrier, 200)
	b8 := embedRow(eB, "b-8b", pin8B, 100)
	off := b8
	off.Roles, off.ModelMap = nil, nil
	rig := newEmbedRig(t, []backends.Backend{a8, h, off}, 4, 1)

	hh := eH.hits.Load()
	if a := rig.postEmbed(t, embedBody(pin8B, []string{"x"})); a.status == http.StatusOK {
		t.Fatalf("pinned request with its only row failing answered 200: %s", a.body)
	}
	if n := eH.hits.Load() - hh; n != 0 {
		t.Fatalf("the pinned request reached harrier %d time(s)", n)
	}
	if a := rig.postEmbed(t, embedBody("emb", []string{"x"})); a.status != http.StatusOK || a.header.Get(oai.HeaderModel) != pinHarrier {
		t.Fatalf("alias request = %d %s %q, want 200 from harrier (failover of an alias)", a.status, a.body, a.header.Get(oai.HeaderModel))
	}
	rig.pool.SeedSnapshotForTest([]backends.Backend{a8, h, b8})
	hh, hb := eH.hits.Load(), eB.hits.Load()
	a := rig.postEmbed(t, embedBody(pin8B, []string{"x"}))
	if a.status != http.StatusOK || eB.hits.Load()-hb != 1 || eH.hits.Load() != hh {
		t.Fatalf("pinned request with a second 8B row = %d %s (b-8b hits %d, harrier hits %d), want 200 from b-8b only",
			a.status, a.body, eB.hits.Load()-hb, eH.hits.Load()-hh)
	}
}

// TestPinGoneIsTheOne404AndUnreachableIs503 (requirement 1): a model no row
// offers any more — removed, or its row switched off — answers the one 404,
// byte for byte the answer to a name that never existed, its record without
// a resolved name; a model whose rows are only out of reach right now (a
// disable profile) answers 503 no_eligible_backend like an alias.
func TestPinGoneIsTheOne404AndUnreachableIs503(t *testing.T) {
	s := newSwitchRig(t)
	s.switchTo(s.aft)
	unknown := s.postEmbed(t, embedBody("never-was-a-model", []string{"x"}))
	if unknown.status != http.StatusNotFound {
		t.Fatalf("unknown model = %d", unknown.status)
	}
	drainRecs(s.chatRig)
	off := s.aft[0]
	off.Enabled = false
	for name, rows := range map[string][]backends.Backend{
		"removed":      {s.aft[1]},
		"switched off": {off, s.aft[1]},
	} {
		s.switchTo(rows)
		a := s.postEmbed(t, embedBody(pin8B, []string{"x"}))
		if a.status != http.StatusNotFound || !bytes.Equal(a.body, unknown.body) {
			t.Errorf("%s: %d %s, want the one 404 %s", name, a.status, a.body, unknown.body)
		}
		if rec := lastRec(t, s.chatRig); rec.Alias != "" {
			t.Errorf("%s: access record names %q, want no resolved name (_unresolved)", name, rec.Alias)
		}
	}
	s.pool.SeedSnapshotDisabledByForTest(s.aft, map[string]string{s.aft[0].ID: "maintenance"})
	a := s.postEmbed(t, embedBody(pin8B, []string{"x"}))
	if code, _, _ := a.envelope(t); a.status != http.StatusServiceUnavailable || code != oai.CodeNoEligibleBackend {
		t.Errorf("profile-disabled pin: %d %s, want 503 no_eligible_backend", a.status, a.body)
	}
}

// TestPinRevocationFollowsTheCarrier (requirement 2): a pin is released by
// its carrier's grant — withdrawn, it is the one 404; the carrier deleted,
// the next alias by name carries it and its grant decides; a grant withdrawn
// while the engine works ends the request at the check before the write.
// Red: a pin resolved without the carrier's grant probe.
func TestPinRevocationFollowsTheCarrier(t *testing.T) {
	s := newSwitchRig(t)
	s.switchTo(s.aft)
	ca := urgentApp()
	ca.AllModels = false
	s.ca.Store(ca)
	s.setGrant(idChatEmbed, true)
	status := func() int { a, _, _ := s.served(t, pin8B); return a.status }
	if got := status(); got != http.StatusOK {
		t.Fatalf("granted carrier: %d", got)
	}
	s.setGrant(idChatEmbed, false)
	if got := status(); got != http.StatusNotFound {
		t.Fatalf("carrier grant withdrawn: %d, want 404", got)
	}
	s.setGrant(idChatEmbed, true)
	var rest []chatAlias
	for _, a := range embedAliases() {
		if a.id != idChatEmbed {
			rest = append(rest, a)
		}
	}
	s.reg.reload(t, rest) // "emb" deleted: "emb1" (one input per block) carries the 8B now
	if got := status(); got != http.StatusNotFound {
		t.Fatalf("carrier deleted, next carrier not granted: %d, want 404", got)
	}
	s.setGrant(idEmbOne, true)
	if got := status(); got != http.StatusOK {
		t.Fatalf("next carrier granted: %d", got)
	}
	if n := len(s.e8b.allCalls()[len(s.e8b.allCalls())-1]); n != 1 {
		t.Errorf("the pin runs under emb1's policy (sub_batch 1): last call carried %d inputs", n)
	}
	s.e8b.setRespond(func(_ http.ResponseWriter, _ *http.Request, _ int64, _ []string) bool {
		s.setGrant(idEmbOne, false)
		return false
	})
	if got := status(); got != http.StatusNotFound {
		t.Fatalf("grant withdrawn during the call: %d, want 404 at the check before the write", got)
	}
}

// TestAliasOwnsItsName (requirement 5): an alias present under a model's
// name — even switched off — owns it: the pinned meaning never applies
// there, so switching the alias on cannot move a pinned consumer. The list
// shows the name only as what the alias is (pinned false).
func TestAliasOwnsItsName(t *testing.T) {
	s := newSwitchRig(t)
	s.switchTo(s.aft)
	owner := chatAlias{"00000000-0000-4000-8000-0000000e4b99", backends.GlobalScope, pin8B, "embedding", "embed", backends.SensCredentials, `{}`, false}
	s.reg.reload(t, append(embedAliases(), owner))
	if a, h8, _ := s.served(t, pin8B); a.status != http.StatusNotFound || h8 != 0 {
		t.Fatalf("disabled alias of the model's name: %d (8B hits %d), want 404", a.status, h8)
	}
	owner.enabled = true
	s.reg.reload(t, append(embedAliases(), owner))
	a, h8, hh := s.served(t, pin8B)
	if a.status != http.StatusOK || h8 != 0 || hh != 1 {
		t.Fatalf("enabled alias of the model's name: %d, 8B hits %d, harrier hits %d — want the alias (its role, harrier)", a.status, h8, hh)
	}
}

// TestAliasAnswerUnchangedByPins: an alias request answers byte for byte
// the same body — and the same headers but Ctx-Model — whether or not the
// pool carries pin-only entries and pinnable models; Ctx-Model names the
// model behind the alias.
func TestAliasAnswerUnchangedByPins(t *testing.T) {
	e := newEmbedEngine(t, 8)
	plain := e.row("spark-embed", backends.ProtocolOpenAI, 10)
	rig := newEmbedRig(t, []backends.Backend{plain}, 4, 1)
	body := embedBody("emb", []string{"one", "two"})
	before := rig.postEmbed(t, body)
	pinned := plain
	pinned.ModelMap = map[string]backends.ModelSpec{"embed": {Model: "EMBED-MODEL"}, backends.PinKeyPrefix + "embed": {Model: pin8B}}
	rig.pool.SeedSnapshotForTest([]backends.Backend{pinned})
	after := rig.postEmbed(t, body)
	if before.status != http.StatusOK || !bytes.Equal(before.body, after.body) {
		t.Fatalf("alias body changed:\n%s\n%s", before.body, after.body)
	}
	if rep := decodeEmbed(t, after); rep.Model != "emb" {
		t.Errorf("alias answer names %q in model, want the alias as before", rep.Model)
	}
	strip := func(h http.Header) http.Header {
		c := h.Clone()
		c.Del(oai.HeaderModel)
		return c
	}
	if !reflect.DeepEqual(strip(before.header), strip(after.header)) {
		t.Errorf("alias headers changed:\n%v\n%v", before.header, after.header)
	}
	if got := after.header.Get(oai.HeaderModel); got != "EMBED-MODEL" {
		t.Errorf("%s = %q, want the model behind the alias", oai.HeaderModel, got)
	}
}

// TestPinnedChatAndRerank (requirement 6): chat — non-streamed and streamed
// — and rerank take pins the same way: the upstream gets the pinned model,
// the answer names it; a row of a ctx peer offers no pin (its model is the
// peer's name). Red: the chat or rerank route resolving aliases only.
func TestPinnedChatAndRerank(t *testing.T) {
	u, peer := newUpstream(t, answerSGLang), newUpstream(t, answerSGLang)
	row := u.row("spark", backends.TrustFull, 10)
	row.ModelMap = map[string]backends.ModelSpec{"chat": {Model: "qwen38-27b"}}
	prow := peer.row("peer", backends.TrustFull, 5)
	prow.ProviderClass, prow.ModelMap = backends.ProviderCtx, map[string]backends.ModelSpec{"chat": {Model: "peer-chat"}}
	rig := newChatRig(t, []backends.Backend{row, prow}, 4, 1, withStreamSettings)
	a := rig.post(t, chatBody("qwen38-27b"))
	if a.status != http.StatusOK || !strings.Contains(string(a.body), `"model":"qwen38-27b"`) || a.header.Get(oai.HeaderModel) != "qwen38-27b" {
		t.Fatalf("pinned chat: %d %s %q", a.status, a.body, a.header.Get(oai.HeaderModel))
	}
	if m := u.lastBody(t)["model"]; m != "qwen38-27b" {
		t.Errorf("upstream got model %v", m)
	}
	chunk := `{"id":"x","object":"chat.completion.chunk","created":1,"model":"MODEL-CANARY","choices":[{"index":0,"delta":{"role":"assistant","content":"hi"},"finish_reason":"stop"}]}`
	u.setRespond(sseRespond([]sseStep{{data: chunk}, {data: chunk}, {data: "[DONE]"}}, nil, nil))
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	st := postStream(ctx, t, serveHTTP(t, rig.router), streamBody("qwen38-27b"))
	if st.status != http.StatusOK || strings.Count(st.raw, `"model":"qwen38-27b"`) != 2 || strings.Contains(st.raw, "MODEL-CANARY") || st.header.Get(oai.HeaderModel) != "" {
		t.Errorf("pinned stream: %d %q, Ctx-Model %q (want the pin in every chunk, no header)", st.status, st.raw, st.header.Get(oai.HeaderModel))
	}
	if m := u.lastBody(t)["model"]; m != "qwen38-27b" {
		t.Errorf("upstream of the stream got model %v", m)
	}
	if a := rig.post(t, chatBody("peer-chat")); a.status != http.StatusNotFound {
		t.Errorf("a ctx peer's model pinned: %d, want 404", a.status)
	}

	e := newRerankEngine(t)
	rr := e.row("spark-rerank", 10)
	rr.ModelMap = map[string]backends.ModelSpec{"rerank": {Model: "bge-reranker-v2-m3"}}
	rrig := newRerankRig(t, []backends.Backend{rr}, 4, 1)
	ra := rrig.postRerank(t, "/v1/rerank", rerankBody("bge-reranker-v2-m3", "q", rerankDocs(3)))
	if rep := decodeRerank(t, ra); rep.Model != "bge-reranker-v2-m3" || ra.header.Get(oai.HeaderModel) != "bge-reranker-v2-m3" {
		t.Errorf("pinned rerank: model %q, Ctx-Model %q", rep.Model, ra.header.Get(oai.HeaderModel))
	}
	if calls := e.allCalls(); len(calls) == 0 || calls[len(calls)-1].Model != "bge-reranker-v2-m3" {
		t.Errorf("rerank upstream calls %+v", calls)
	}
}

// pinListFixture: a chat alias, an embedding alias, a tenant rerank alias
// of acme and a switched-off alias named like a model of the pool.
func pinListFixture() []aliasRow {
	return []aliasRow{
		{idGlobalChat, "_global", "chat", "chat", `{}`, true},
		{idGlobalEmbed, "_global", "embed", "embedding", `{"embedding.native_dims":1024}`, true},
		{idTenantChat, tenantScope, "tonly", "rerank", `{}`, true},
		{idDisabled, "_global", "owned-model", "chat", `{}`, false},
	}
}

// pinListPool: the rows of the list tests (the fixture registry's role is
// its kind).
func pinListPool() *backends.Pool {
	row := func(name, scope string, roles []string, mm map[string]backends.ModelSpec, prio int) backends.Backend {
		return backends.Backend{ID: "id-" + name, Name: name, Host: "http://" + name + ":8000", Protocol: backends.ProtocolOpenAI,
			Trust: backends.TrustFull, Scope: scope, Roles: roles, ModelMap: mm, Priority: prio, Enabled: true}
	}
	m := func(role, model string) map[string]backends.ModelSpec {
		return map[string]backends.ModelSpec{role: {Model: model}}
	}
	peer := row("peer", "_global", []string{"chat"}, m("chat", "peer-model"), 300)
	peer.ProviderClass = backends.ProviderCtx
	off := row("off", "_global", []string{"chat"}, m("chat", "off-model"), 300)
	off.Enabled = false
	p := backends.NewPool(nil, nil)
	p.SeedSnapshotForTest([]backends.Backend{
		row("spark", "_global", []string{"chat"}, m("chat", "qwen38-27b"), 200),
		row("openrouter", "_global", []string{"chat"}, m("chat", "qwen/qwen3.6-27b"), 100),
		row("owned", "_global", []string{"chat"}, m("chat", "owned-model"), 50),
		row("harrier", "_global", []string{"embedding"}, m("embedding", pinHarrier), 200),
		row("old-8b", "_global", nil, m(backends.PinKeyPrefix+"embedding", pin8B), 100),
		row("beta-chat", foreignScope, []string{"chat"}, m("chat", "secret-model"), 100),
		row("acme-rr", tenantScope, []string{"rerank"}, m("rerank", "acme-reranker"), 100),
		peer, off,
	})
	return p
}

func listElements(t *testing.T, h http.Handler) map[string]string {
	t.Helper()
	a := get(t, h, "/v1/models")
	var l listBody
	if err := json.Unmarshal(a.body, &l); err != nil || a.status != http.StatusOK {
		t.Fatalf("list %d %s: %v", a.status, a.body, err)
	}
	out := map[string]string{}
	var ids []string
	for _, raw := range l.Data {
		var m modelBody
		_ = json.Unmarshal(raw, &m)
		out[m.ID] = string(raw)
		ids = append(ids, m.ID)
	}
	if !slices.IsSorted(ids) {
		t.Errorf("list not sorted by id: %v", ids)
	}
	return out
}

// TestModelListShowsPins (requirements 2, 4, 5): the list holds the aliases
// — pinned false, the real models each serves now in preference order —
// and the real names pinned through them — pinned true, via the carrier,
// the carrier's kind, created and policy values (its model facts only for a
// model it serves by its role: the 8B behind a pin-only entry names no
// dimension); nothing of the backend.
// Not there: a foreign tenant's model, a ctx peer's, a switched-off row's,
// a name an alias owns, a pin whose carrier the consumer may not use. The
// single element is the list's; a foreign tenant's model is the one 404.
// Red: a list of aliases only, or one without the visibility and release
// rules.
func TestModelListShowsPins(t *testing.T) {
	f := &fakeDeps{ca: appConsumer(), reg: fixtureRegistry(t, pinListFixture())}
	f.ca.AllModels = true
	d := f.deps()
	d.Pool = pinListPool()
	h := modelsRouter(d)
	want := map[string]string{
		"chat":             `{"id":"chat","object":"model","created":1793707200,"owned_by":"ctx","ctx":{"kind":"chat","pinned":false,"models":["qwen38-27b","qwen/qwen3.6-27b","owned-model"]}}`,
		"embed":            `{"id":"embed","object":"model","created":1793707200,"owned_by":"ctx","ctx":{"kind":"embedding","pinned":false,"models":["harrier-oss-v1-0.6b"],"dimensions":1024}}`,
		"tonly":            `{"id":"tonly","object":"model","created":1793707200,"owned_by":"ctx","ctx":{"kind":"rerank","pinned":false,"models":["acme-reranker"]}}`,
		"qwen38-27b":       `{"id":"qwen38-27b","object":"model","created":1793707200,"owned_by":"ctx","ctx":{"kind":"chat","pinned":true,"via":"chat"}}`,
		"qwen/qwen3.6-27b": `{"id":"qwen/qwen3.6-27b","object":"model","created":1793707200,"owned_by":"ctx","ctx":{"kind":"chat","pinned":true,"via":"chat"}}`,
		pinHarrier:         `{"id":"harrier-oss-v1-0.6b","object":"model","created":1793707200,"owned_by":"ctx","ctx":{"kind":"embedding","pinned":true,"via":"embed","dimensions":1024}}`,
		pin8B:              `{"id":"qwen3-embedding-8b","object":"model","created":1793707200,"owned_by":"ctx","ctx":{"kind":"embedding","pinned":true,"via":"embed"}}`,
		"acme-reranker":    `{"id":"acme-reranker","object":"model","created":1793707200,"owned_by":"ctx","ctx":{"kind":"rerank","pinned":true,"via":"tonly"}}`,
	}
	got := listElements(t, h)
	if !reflect.DeepEqual(got, want) {
		for id, w := range want {
			if got[id] != w {
				t.Errorf("element %s:\n got %s\nwant %s", id, got[id], w)
			}
		}
		for id := range got {
			if _, ok := want[id]; !ok {
				t.Errorf("unexpected element %s", got[id])
			}
		}
	}
	for id, w := range want {
		one := get(t, h, "/v1/models/"+strings.ReplaceAll(id, "/", "%2F"))
		if one.status != http.StatusOK || string(bytes.TrimSpace(one.body)) != w {
			t.Errorf("GET %s = %d %s, want %s", id, one.status, one.body, w)
		}
	}
	unknown := get(t, h, "/v1/models/never-was")
	for _, id := range []string{"secret-model", "peer-model", "off-model", "owned-model"} {
		a := get(t, h, "/v1/models/"+id)
		if a.status != http.StatusNotFound || !bytes.Equal(a.body, unknown.body) {
			t.Errorf("GET %s = %d %s, want the one 404", id, a.status, a.body)
		}
	}

	// Without all_models: only the pins whose carrier is granted.
	f.ca.AllModels, f.grants = false, map[string]bool{idGlobalEmbed: true}
	if got := slices.Sorted(maps.Keys(listElements(t, h))); !reflect.DeepEqual(got, []string{"embed", pinHarrier, pin8B}) {
		t.Errorf("grant on embed lists %v", got)
	}
	if a := get(t, h, "/v1/models/qwen38-27b"); a.status != http.StatusNotFound {
		t.Errorf("a pin of an ungranted carrier: %d", a.status)
	}

	// Another tenant sees its own model, not acme's; a ctx peer resolves in
	// _global only (no tenant alias carries a pin for it).
	f.ca.AllModels, f.grants = true, nil
	f.ca.TenantScope = foreignScope
	got = listElements(t, h)
	if _, ok := got["secret-model"]; !ok {
		t.Error("beta does not see its own row's model")
	}
	if _, ok := got["acme-reranker"]; ok {
		t.Error("beta sees acme's model")
	}
	f.ca.TenantScope, f.ca.Kind = tenantScope, auth.KindCtxPeer
	if _, ok := listElements(t, h)["acme-reranker"]; ok {
		t.Error("a ctx peer sees a pin carried by a tenant alias")
	}
}

// drainRecs empties the rig's access-record channel.
func drainRecs(r *chatRig) {
	for {
		select {
		case <-r.recs:
		default:
			return
		}
	}
}

// lastRec is the latest access record of the rig.
func lastRec(t *testing.T, r *chatRig) *oai.AccessRecord {
	t.Helper()
	var rec *oai.AccessRecord
	for {
		select {
		case x := <-r.recs:
			rec = x
		default:
			if rec == nil {
				t.Fatal("no access record")
			}
			return rec
		}
	}
}

// TestPinOfAnotherModelTakesNoModelFacts (fresh review B1): the carrier's
// embedding.native_dims describes the model its role serves (harrier, 8
// dimensions here); the 8B behind the pin-only entry answers with 16 — its
// pinned request is served with the dimension learned from the answer and
// takes no dimensions parameter, while harrier pinned and the alias keep the
// policy's facts. Red: the carrier's policy as it is — every pinned 8B
// request fails on the length check.
func TestPinOfAnotherModelTakesNoModelFacts(t *testing.T) {
	e8b, eh := newEmbedEngine(t, 16), newEmbedEngine(t, 8)
	rows := []backends.Backend{pinOnly(embedRow(e8b, "spark-8b", pin8B, 100), pin8B), embedRow(eh, "spark-harrier", pinHarrier, 200)}
	rig := newEmbedRig(t, rows, 4, 1)
	aliases := embedAliases()
	for i := range aliases {
		if aliases[i].id == idChatEmbed {
			aliases[i].policy = `{"embedding.native_dims":8,"embedding.matryoshka_min":4}`
		}
	}
	rig.reg.reload(t, aliases)
	rep := decodeEmbed(t, rig.postEmbed(t, embedBody(pin8B, []string{"x", "y"})))
	var v []float64
	if err := json.Unmarshal(rep.Data[0].Embedding, &v); err != nil || len(v) != 16 {
		t.Fatalf("pinned 8B vector: %d dimensions (%v), want the model's own 16", len(v), err)
	}
	a := rig.postEmbed(t, embedBody(pin8B, []string{"x"}, `"dimensions":8`))
	if code, param, _ := a.envelope(t); a.status != http.StatusBadRequest || code != "unsupported_value" || param != "dimensions" {
		t.Errorf("pinned 8B with dimensions: %d %s, want 400 unsupported_value at dimensions", a.status, a.body)
	}
	for _, model := range []string{pinHarrier, "emb"} {
		rep := decodeEmbed(t, rig.postEmbed(t, embedBody(model, []string{"x"}, `"dimensions":4`)))
		if err := json.Unmarshal(rep.Data[0].Embedding, &v); err != nil || len(v) != 4 {
			t.Errorf("%s with dimensions 4: %d dimensions, want 4 (the carrier's facts hold for its own model)", model, len(v))
		}
	}
}

// pinAlias is an alias row of the carrier tests: its sensitivity and
// creation time are the subject.
type pinAlias struct {
	id, name, role string
	sens           backends.Sensitivity
	created        time.Time
}

func pinRegistry(t *testing.T, rows []pinAlias) *modelalias.Registry {
	reg, _ := pinRegistryMock(t, rows)
	return reg
}

// pinRegistryMock is pinRegistry with its mock, for a test that reloads.
func pinRegistryMock(t *testing.T, rows []pinAlias) (*modelalias.Registry, pgxmock.PgxPoolIface) {
	t.Helper()
	mock, err := pgxmock.NewPool()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(mock.Close)
	reg := modelalias.NewRegistry(mock)
	if err := reloadPinAliases(reg, mock, rows); err != nil {
		t.Fatal(err)
	}
	return reg, mock
}

// reloadPinAliases publishes rows as the registry's next generation.
func reloadPinAliases(reg *modelalias.Registry, mock pgxmock.PgxPoolIface, rows []pinAlias) error {
	out := pgxmock.NewRows(aliasColumns)
	for _, r := range rows {
		out.AddRow(r.id, backends.GlobalScope, r.name, "chat", r.role, string(r.sens), []byte(`{}`), "", true, r.created, r.created)
	}
	mock.ExpectQuery(`SELECT .+ FROM context_model_aliases`).WillReturnRows(out)
	return reg.Reload(context.Background())
}

func pinChatPool(rows ...backends.Backend) *backends.Pool {
	p := backends.NewPool(nil, nil)
	p.SeedSnapshotForTest(rows)
	return p
}

func chatPinRow(name, model string, trust backends.Trust, prio int) backends.Backend {
	return backends.Backend{ID: "id-" + name, Name: name, Host: "http://" + name, Protocol: backends.ProtocolOpenAI, Trust: trust,
		Scope: backends.GlobalScope, Roles: []string{"chat"}, ModelMap: map[string]backends.ModelSpec{"chat": {Model: model}}, Priority: prio, Enabled: true}
}

// viaOf is the carrier the list names for id ("" = not listed).
func viaOf(t *testing.T, h http.Handler, id string) string {
	t.Helper()
	raw, ok := listElements(t, h)[id]
	if !ok {
		return ""
	}
	var m modelBody
	_ = json.Unmarshal([]byte(raw), &m)
	return fmt.Sprint(m.Ctx["via"])
}

// TestPinReachRespectsTheAliasFloor (fresh review B2): a row whose trust is
// below an alias's own sensitivity is in no chain of that alias, so it is
// not in its reach: the alias neither lists the row's model nor carries its
// pin — the alias that does reach it does. Red: reach without the floor
// makes the credentials alias (first by name) the carrier of a model it can
// never serve.
func TestPinReachRespectsTheAliasFloor(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	f := &fakeDeps{ca: appConsumer(), reg: pinRegistry(t, []pinAlias{
		{"00000000-0000-4000-8000-00000000aa01", "a-private", "chat", backends.SensCredentials, t0},
		{"00000000-0000-4000-8000-00000000aa02", "chat", "chat", backends.SensPublic, t0},
	})}
	f.ca.AllModels = true
	d := f.deps()
	d.Pool = pinChatPool(chatPinRow("local", "qwen38-27b", backends.TrustFull, 200), chatPinRow("openrouter", "qwen/qwen3.6-27b", backends.TrustPublic, 100))
	h := modelsRouter(d)
	if via := viaOf(t, h, "qwen/qwen3.6-27b"); via != "chat" {
		t.Errorf("qwen/qwen3.6-27b via %q, want chat (a-private's floor excludes the public row)", via)
	}
	if via := viaOf(t, h, "qwen38-27b"); via != "a-private" {
		t.Errorf("qwen38-27b via %q, want a-private", via)
	}
	if got := listElements(t, h)["a-private"]; strings.Contains(got, "qwen/qwen3.6-27b") {
		t.Errorf("a-private lists a model it can never serve: %s", got)
	}
}

// TestPinCarrierIsTheOldestAlias (fresh review B3): an alias created later
// never takes over a pin an older one carries, whatever its name — the pin
// keeps its carrier's grant and rules. Red: the carrier by name alone moves
// to the new alias "aa-new".
func TestPinCarrierIsTheOldestAlias(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	f := &fakeDeps{ca: appConsumer(), reg: pinRegistry(t, []pinAlias{
		{"00000000-0000-4000-8000-00000000bb01", "zz-old", "chat", backends.SensPublic, t0},
		{"00000000-0000-4000-8000-00000000bb02", "aa-new", "chat", backends.SensPublic, t0.Add(time.Hour)},
	})}
	f.ca.AllModels = true
	d := f.deps()
	d.Pool = pinChatPool(chatPinRow("local", "qwen38-27b", backends.TrustFull, 200))
	if via := viaOf(t, modelsRouter(d), "qwen38-27b"); via != "zz-old" {
		t.Errorf("qwen38-27b via %q, want the older zz-old", via)
	}
}

// TestGetModelReadsOneSnapshot (Copilot on PR #634, finding 2): an alias
// deleted and created again under its name while the grant of the old one
// is read answers GET /v1/models/{name} from the snapshot the resolution
// read — the granted alias with the models of its own role — and never
// joins it with the models the new alias's role serves, on which the
// consumer holds no grant. Red: a second registry read after the grant
// probe (b45916c3) lists "secret-model".
func TestGetModelReadsOneSnapshot(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	const oldID, newID = "00000000-0000-4000-8000-00000000cc01", "00000000-0000-4000-8000-00000000cc02"
	reg, mock := pinRegistryMock(t, []pinAlias{{oldID, "chat", "chat", backends.SensPublic, t0}})
	f := &fakeDeps{ca: appConsumer(), reg: reg, grants: map[string]bool{oldID: true}}
	d := f.deps()
	d.Pool = pinChatPool(chatPinRow("visible", "visible-model", backends.TrustFull, 100))
	snap := d.Pool.Snapshot()
	secret := chatPinRow("secret", "secret-model", backends.TrustFull, 100)
	secret.Roles, secret.ModelMap = []string{"secret"}, map[string]backends.ModelSpec{"secret": {Model: "secret-model"}}
	d.Pool.SeedSnapshotForTest(append(snap, secret))
	probe := d.HasGrant
	recreated := false
	d.HasGrant = func(ctx context.Context, consumerID, aliasID string) (bool, error) {
		granted, err := probe(ctx, consumerID, aliasID)
		if !recreated {
			recreated = true
			if rerr := reloadPinAliases(reg, mock, []pinAlias{{newID, "chat", "secret", backends.SensPublic, t0.Add(time.Hour)}}); rerr != nil {
				t.Error(rerr)
			}
		}
		return granted, err
	}
	a := get(t, modelsRouter(d), "/v1/models/chat")
	if a.status != http.StatusOK || strings.Contains(string(a.body), "secret-model") || !strings.Contains(string(a.body), "visible-model") {
		t.Fatalf("GET /v1/models/chat across a re-creation = %d %s, want the granted alias with its own models only", a.status, a.body)
	}
}

// TestPinFactsOnlyForTheCarriersOneModel (Copilot on PR #634, finding 4):
// during the switch the embed role carries two models — harrier preferred,
// the 8B as fallback — and the carrier's native_dims (8, harrier's) holds
// for neither pin: a pinned 8B request is served with the 8B's own 16
// dimensions, and a pinned harrier request takes no dimensions parameter,
// since the alias's facts are not a fact of one model while its role serves
// two. Red: inheriting the facts whenever the carrier's role serves the
// pinned model (byRole) — the pinned 8B fails on the length check.
func TestPinFactsOnlyForTheCarriersOneModel(t *testing.T) {
	e8b, eh := newEmbedEngine(t, 16), newEmbedEngine(t, 8)
	rows := []backends.Backend{embedRow(e8b, "spark-8b", pin8B, 100), embedRow(eh, "spark-harrier", pinHarrier, 200)}
	rig := newEmbedRig(t, rows, 4, 1)
	aliases := embedAliases()
	for i := range aliases {
		if aliases[i].id == idChatEmbed {
			aliases[i].policy = `{"embedding.native_dims":8,"embedding.matryoshka_min":4}`
		}
	}
	rig.reg.reload(t, aliases)
	rep := decodeEmbed(t, rig.postEmbed(t, embedBody(pin8B, []string{"x"})))
	var v []float64
	if err := json.Unmarshal(rep.Data[0].Embedding, &v); err != nil || len(v) != 16 {
		t.Fatalf("pinned 8B behind a two-model role: %d dimensions (%v), want its own 16", len(v), err)
	}
	a := rig.postEmbed(t, embedBody(pinHarrier, []string{"x"}, `"dimensions":4`))
	if code, param, _ := a.envelope(t); a.status != http.StatusBadRequest || code != "unsupported_value" || param != "dimensions" {
		t.Errorf("pinned harrier behind a two-model role with dimensions: %d %s, want 400 at dimensions (no fact holds)", a.status, a.body)
	}
	f := &fakeDeps{ca: urgentApp(), reg: rig.reg.reg}
	d := f.deps()
	d.Pool = rig.pool
	for _, id := range []string{pin8B, pinHarrier} {
		if el := listElements(t, modelsRouter(d))[id]; el == "" || strings.Contains(el, "dimensions") {
			t.Errorf("list element %s = %s, want it listed without the carrier's dimensions", id, el)
		}
	}
}

// TestPinFactsNotBesideAProviderPickedRow: a role served by a fixed row of M
// and by a row whose OpenRouter fallback list may answer with another model
// has no one model the alias's facts describe. Red: the second row counted as
// M, and the pin kept the facts.
func TestPinFactsNotBesideAProviderPickedRow(t *testing.T) {
	e := newEmbedEngine(t, 16)
	picked := embedRow(e, "picked", pin8B, 50)
	picked.ExtraBody = map[string]any{"models": []any{pin8B, "other/model"}}
	rig := newEmbedRig(t, []backends.Backend{embedRow(e, "fixed", pin8B, 100), picked}, 4, 1)
	aliases := embedAliases()
	for i := range aliases {
		if aliases[i].id == idChatEmbed {
			aliases[i].policy = `{"embedding.native_dims":16}`
		}
	}
	rig.reg.reload(t, aliases)
	f := &fakeDeps{ca: urgentApp(), reg: rig.reg.reg}
	d := f.deps()
	d.Pool = rig.pool
	if el := listElements(t, modelsRouter(d))[pin8B]; el == "" || strings.Contains(el, "dimensions") {
		t.Errorf("list element %s = %s, want it listed without the carrier's dimensions", pin8B, el)
	}
}

// TestPinVisionFromThePinsRows (Copilot on PR #634, finding 3): without
// policy.vision the door decides images for a pin by the rows of the pin —
// an image-capable model pinned behind a text-only role takes images and is
// served by its row; a text model pinned behind an image-capable role
// refuses them at the door; an explicit policy.vision of the carrier still
// decides. Red: the carrier's effective vision, resolved from its role's
// chain at load, refuses the image of the vision model.
func TestPinVisionFromThePinsRows(t *testing.T) {
	const param = "messages[0].content[1].image_url.url"
	text, vision := newUpstream(t, answerSGLang), newUpstream(t, answerSGLang)
	textRow := text.row("text-row", backends.TrustFull, 20)
	textRow.ModelMap = map[string]backends.ModelSpec{"chat": {Model: "text-model"}}
	visionRow := vision.row("vision-row", backends.TrustFull, 10)
	visionRow.Roles, visionRow.ModelMap = nil, map[string]backends.ModelSpec{backends.PinKeyPrefix + "chat": {Model: "vision-model"}}
	capable := withDeps(func(d *oai.Deps) { d.RowVision = func(b *backends.Backend) bool { return b.Name == "vision-row" } })
	rig := newChatRig(t, []backends.Backend{textRow, visionRow}, 4, 1, capable)

	rig.reg.reg.SetVisionView(doorView(false)) // the role's chain: text only
	rig.reg.reload(t, chatAliases())
	v0 := vision.hits.Load()
	if a := rig.post(t, imageBody("vision-model")); a.status != http.StatusOK || vision.hits.Load()-v0 != 1 {
		t.Fatalf("image to the pinned vision model behind a text role: %d %s (vision hits %d), want 200 from its row", a.status, a.body, vision.hits.Load()-v0)
	}

	rig.reg.reg.SetVisionView(doorView(true)) // the role's chain: image-capable
	rig.reg.reload(t, chatAliases())
	t0 := text.hits.Load()
	a := rig.post(t, imageBody("text-model"))
	if code, p, _ := a.envelope(t); a.status != http.StatusBadRequest || code != "unsupported_value" || p != param || text.hits.Load() != t0 {
		t.Errorf("image to the pinned text model behind an image role: %d %s, want 400 at %s, no upstream", a.status, a.body, param)
	}

	aliases := chatAliases()
	for i := range aliases {
		if aliases[i].id == idChat {
			aliases[i].policy = `{"vision":false}`
		}
	}
	rig.reg.reload(t, aliases)
	if a := rig.post(t, imageBody("vision-model")); a.status != http.StatusBadRequest {
		t.Errorf("carrier's policy.vision=false: image to the pinned vision model answered %d, want 400", a.status)
	}
}

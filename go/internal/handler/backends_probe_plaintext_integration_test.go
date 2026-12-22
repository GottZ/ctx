//go:build integration

// B24 on the probes of an UNSAVED row (#704 review, point A). backend-create
// refuses a plain http:// base_url whose api_key_ref holds a ctx model key
// (ctxm_) without confirm_plaintext_credential (backends_plaintext.go). The
// probes that run before the create — probe "window", which the seed and
// `ctx init` ask before they write a chat row, and probe "embed-equivalence",
// which the backend dialog asks before it saves an external embed row —
// resolved the same key and sent it to the same host first, with no check at
// all. They now apply the create's check, with its message and its confirm.
//
//	cd go && go test -tags=integration ./internal/handler/ -run 'TestProbePlaintext|TestSeedPlaintext' -count=1 -v
package handler

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/GottZ/ctx/internal/modelkey"
	"github.com/GottZ/ctx/internal/sealbox"
	"github.com/GottZ/ctx/internal/store"
)

// manageRaw posts one manage request and returns the status and the answer,
// whatever the envelope says.
func (sh *seedHarness) manageRaw(body map[string]any) (int, map[string]any) {
	sh.t.Helper()
	raw, _ := json.Marshal(body)
	resp, err := http.Post(sh.srv.URL+"/api/manage", "application/json", bytes.NewReader(raw))
	if err != nil {
		sh.t.Fatalf("manage %v: %v", body["action"], err)
	}
	defer func() { _ = resp.Body.Close() }()
	var out map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		sh.t.Fatalf("manage %v: decode: %v", body["action"], err)
	}
	return resp.StatusCode, out
}

// sealSecret stores value under name through the installation's secrets API,
// as `ctx secrets set` does.
func (sh *seedHarness) sealSecret(name, value string) {
	sh.t.Helper()
	raw, _ := json.Marshal(map[string]string{"value": value})
	req, _ := http.NewRequest(http.MethodPut, sh.srv.URL+"/api/secrets/"+name, bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		sh.t.Fatalf("seal %s: %v", name, err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		sh.t.Fatalf("seal %s: status %d", name, resp.StatusCode)
	}
}

func newModelKey(t *testing.T) string {
	t.Helper()
	k, err := modelkey.Generate()
	if err != nil {
		t.Fatalf("model key: %v", err)
	}
	return k.Plaintext()
}

// assertNoKeySent fails when any request the stand-in received carried key.
func assertNoKeySent(t *testing.T, srv *modelStandIn, key string) {
	t.Helper()
	for i, a := range srv.authHeaders() {
		if strings.Contains(a, key) {
			t.Errorf("request %q carried the model key over plain http without a confirm", srv.seen()[i])
		}
	}
}

// The seed (and `ctx init`, which runs the same seed) with a model key on a
// plain http:// chat host and no num_ctx: the window probe asked the host with
// the key before backend-create refused the row. Now the run stops at the
// probe with the create's refusal, and the host is asked nothing.
func TestSeedPlaintextModelKeyNeverReachesTheHostBeforeTheCreateRefuses(t *testing.T) {
	sh := newSeedHarness(t, seedTestKeyHex, false)
	srv := newModelStandIn(t, "openai", []string{"qwen4"}, []string{"embed"})
	srv.maxModelLen["qwen4"] = 32768
	key := newModelKey(t)

	spec := `{"chat":{"host":"` + srv.URL() + `","protocol":"openai","model":"qwen4","api_key":"` + key + `"},` +
		`"embed":{"host":"` + srv.URL() + `","protocol":"openai","model":"embed"}}`
	out, err := sh.seed("--file", sh.specFile(spec))
	if err == nil {
		t.Fatalf("a model key on plain http without a confirm must be refused, the seed succeeded: %s", out)
	}
	assertNoKeySent(t, srv, key)
	if n := len(srv.seen()); n != 0 {
		t.Errorf("the refused seed asked the host %d times: %v", n, srv.seen())
	}
	if !strings.Contains(err.Error(), plaintextModelKeyRefusal) {
		t.Errorf("the seed's error must be the create's refusal %q, got: %v", plaintextModelKeyRefusal, err)
	}
	if strings.Contains(err.Error(), "--num-ctx") {
		t.Errorf("a window given by hand meets the same refusal at backend-create; the error must not offer it: %v", err)
	}
	if strings.Contains(err.Error(), key) {
		t.Errorf("the refusal carries the key: %v", err)
	}
	if rows := sh.rows(); len(rows) != 0 {
		t.Fatalf("the refusal wrote rows: %v", rows)
	}
}

// The same seed with the confirm in its SeedSpec (#708 point 1): each leg
// names it for its own key, the window is read with the key, both rows are
// written, and the server's warning on each reaches the operator. A leg
// without it is refused although the other one has it.
func TestSeedPlaintextModelKeyWithTheConfirmOfTheSeedSpec(t *testing.T) {
	sh := newSeedHarness(t, seedTestKeyHex, false)
	srv := newModelStandIn(t, "openai", []string{"qwen4"}, []string{"embed"})
	srv.maxModelLen["qwen4"] = 32768
	key := newModelKey(t)
	srv.requireKey = key
	spec := func(chatConfirm, embedConfirm string) string {
		leg := func(model, confirm string) string {
			return `{"host":"` + srv.URL() + `","protocol":"openai","model":"` + model + `","api_key":"` + key + `"` + confirm + `}`
		}
		return `{"chat":` + leg("qwen4", chatConfirm) + `,"embed":` + leg("embed", embedConfirm) + `}`
	}
	const confirm = `,"confirm_plaintext_credential":true`

	if out, err := sh.seed("--file", sh.specFile(spec("", confirm))); err == nil || !strings.Contains(err.Error(), plaintextModelKeyRefusal) {
		t.Fatalf("the embed leg's confirm must not cover the chat leg: %v (%s)", err, out)
	}
	assertNoKeySent(t, srv, key)

	out, stderr, err := sh.seedWithStderr("--file", sh.specFile(spec(confirm, confirm)))
	if err != nil {
		t.Fatalf("confirmed seed: %v (%s)", err, out)
	}
	if got := sh.numCtxOf("chat-primary"); got != 32768 {
		t.Errorf("num_ctx = %d, want the window read with the confirmed key", got)
	}
	for _, name := range []string{"chat-primary", "embed-primary"} {
		if !strings.Contains(stderr, name+": warning: "+plaintextModelKeyWarning) {
			t.Errorf("%s: the server's warning is missing; stderr:\n%s", name, stderr)
		}
	}
	if strings.Contains(out+stderr, key) {
		t.Error("the seed printed the key")
	}
}

// probe "window" on an unsaved spec: without the confirm a 400 with the
// create's text and no request to the host; with it the probe runs with the
// key, as the confirmed row's calls will. A key that is no model key (a
// provider's) is not B24's business and passes, as on create.
func TestProbePlaintextWindowOfAnUnsavedSpec(t *testing.T) {
	sh := newSeedHarness(t, seedTestKeyHex, false)
	srv := newModelStandIn(t, "openai", []string{"qwen4"}, nil)
	srv.maxModelLen["qwen4"] = 32768
	key := newModelKey(t)
	sh.sealSecret("peer-key", key)
	sh.sealSecret("provider-key", "sk-not-a-model-key")

	spec := func(ref string, confirm bool) map[string]any {
		data := map[string]any{"probe": "window", "base_url": srv.URL(), "protocol": "openai",
			"model_map": map[string]any{"default": map[string]any{"model": "qwen4"}}, "api_key_ref": ref}
		if confirm {
			data["confirm_plaintext_credential"] = true
		}
		return map[string]any{"action": "backend-test", "data": data}
	}

	status, answer := sh.manageRaw(spec("peer-key", false))
	if status != http.StatusBadRequest || answer["error"] != plaintextModelKeyRefusal {
		t.Fatalf("unconfirmed: status %d, answer %v — want the create's 400 refusal", status, answer)
	}
	if n := len(srv.seen()); n != 0 {
		t.Fatalf("the refused probe asked the host %d times: %v", n, srv.seen())
	}

	status, answer = sh.manageRaw(spec("peer-key", true))
	window, _ := answer["window"].(map[string]any)
	if status != http.StatusOK || window["tokens"] != float64(32768) {
		t.Fatalf("confirmed: status %d, answer %v — want the window", status, answer)
	}
	if auths := srv.authHeaders(); len(auths) == 0 || auths[0] != "Bearer "+key {
		t.Errorf("the confirmed probe must carry the key as the row will: %v", auths)
	}

	status, answer = sh.manageRaw(spec("provider-key", false))
	if status != http.StatusOK || answer["failure"] != nil {
		t.Errorf("a provider key is not a model key: status %d, answer %v", status, answer)
	}
}

// probe "embed-equivalence" on an unsaved spec, the backend dialog's order
// (test before create). Before #704 this probe sent the resolved model key
// to the candidate's plain http:// host with every sample; it now refuses as
// the create does, before the reference or the candidate is asked.
func TestProbePlaintextEmbedEquivalenceOfAnUnsavedSpec(t *testing.T) {
	sh := newSeedHarness(t, seedTestKeyHex, false)
	ref := newModelStandIn(t, "openai", nil, []string{"embed"})
	cand := newModelStandIn(t, "openai", nil, []string{"embed"})
	sh.manage(map[string]any{"action": "backend-create", "data": map[string]any{
		"name": "embed-local", "base_url": ref.URL(), "protocol": "openai", "trust": "full-trust",
		"confirm_trust_elevation": true, "roles": []string{"embed"}, "locality": "local",
		"model_map": map[string]any{"default": map[string]any{"model": "embed"}},
	}})
	key := newModelKey(t)
	sh.sealSecret("peer-key", key)

	probe := map[string]any{"action": "backend-test", "data": map[string]any{
		"probe": "embed-equivalence", "base_url": cand.URL(), "protocol": "openai", "roles": []string{"embed"},
		"model_map": map[string]any{"default": map[string]any{"model": "embed"}}, "api_key_ref": "peer-key",
	}}
	status, answer := sh.manageRaw(probe)
	assertNoKeySent(t, cand, key)
	if status != http.StatusBadRequest || answer["error"] != plaintextModelKeyRefusal {
		t.Fatalf("status %d, answer %v — want the create's 400 refusal", status, answer)
	}
	if n := len(cand.seen()) + len(ref.seen()); n != 0 {
		t.Errorf("the refused probe sent %d requests (candidate %v, reference %v)", n, cand.seen(), ref.seen())
	}

	probe["data"].(map[string]any)["confirm_plaintext_credential"] = true
	if status, answer = sh.manageRaw(probe); status != http.StatusOK || answer["verified"] != true {
		t.Fatalf("confirmed: status %d, answer %v — want the probe to run", status, answer)
	}
	if auths := cand.authHeaders(); len(auths) == 0 || auths[0] != "Bearer "+key {
		t.Errorf("the confirmed probe must carry the key as the row will: %v", auths)
	}
}

// The backend dialog's edit sends its draft with the row's id: the write it
// precedes is backend-update, whose check arms only when the draft moves the
// key to another host or names another credential. A row confirmed at create
// is probed again without a second confirm; a draft that moves its key is
// refused as its update would be.
func TestProbePlaintextEditOfARowArmsAsTheUpdateDoes(t *testing.T) {
	sh := newSeedHarness(t, seedTestKeyHex, false)
	ref := newModelStandIn(t, "openai", nil, []string{"embed"})
	cand := newModelStandIn(t, "openai", nil, []string{"embed"})
	other := newModelStandIn(t, "openai", nil, []string{"embed"})
	key := newModelKey(t)
	sh.sealSecret("peer-key", key)
	sh.sealSecret("peer-key-2", newModelKey(t))
	for _, row := range []map[string]any{
		{"name": "embed-local", "base_url": ref.URL()},
		{"name": "embed-peer", "base_url": cand.URL(), "api_key_ref": "peer-key", "confirm_plaintext_credential": true},
	} {
		for k, v := range map[string]any{"protocol": "openai", "trust": "full-trust", "confirm_trust_elevation": true,
			"roles": []string{"embed"}, "locality": "local", "model_map": map[string]any{"default": map[string]any{"model": "embed"}}} {
			row[k] = v
		}
		sh.manage(map[string]any{"action": "backend-create", "data": row})
	}
	id := sh.idOf("embed-peer")
	probe := func(baseURL, keyRef string) (int, map[string]any) {
		return sh.manageRaw(map[string]any{"action": "backend-test", "id": id, "data": map[string]any{
			"probe": "embed-equivalence", "name": "embed-peer", "base_url": baseURL, "protocol": "openai",
			"model_map": map[string]any{"default": map[string]any{"model": "embed"}}, "api_key_ref": keyRef,
		}})
	}

	if status, answer := probe(cand.URL(), "peer-key"); status != http.StatusOK || answer["verified"] != true {
		t.Fatalf("unchanged transport of a confirmed row: status %d, answer %v — want the probe to run", status, answer)
	}
	if auths := cand.authHeaders(); len(auths) == 0 || auths[0] != "Bearer "+key {
		t.Errorf("the edit's probe carries the row's key as its calls do: %v", auths)
	}
	for _, c := range []struct{ name, baseURL, ref string }{
		{"moved_to_another_host", other.URL(), "peer-key"},
		{"another_credential", cand.URL(), "peer-key-2"},
	} {
		before := len(cand.seen())
		status, answer := probe(c.baseURL, c.ref)
		if status != http.StatusBadRequest || answer["error"] != plaintextModelKeyRefusal {
			t.Errorf("%s: status %d, answer %v — want the update's 400 refusal", c.name, status, answer)
		}
		if len(other.seen()) != 0 || len(cand.seen()) != before {
			t.Errorf("%s: the refused probe sent requests", c.name)
		}
	}
}

// An edit draft resolves its key in the edited row's scope, not in the one
// the draft names or leaves out (#704 review of 1f134551). A tenant row and
// _global can hold different secrets under the same api_key_ref; the
// dialog's draft carries no scope, so it resolved the operator's _global
// secret — here a model key — and, its host and ref unchanged, sent it to the
// tenant row's http:// host without a confirm. Now the draft resolves the
// tenant's own key, the one the row's calls send.
func TestProbePlaintextEditDraftResolvesInTheRowsScope(t *testing.T) {
	sh := newSeedHarness(t, seedTestKeyHex, false)
	globalKey := newModelKey(t)
	sh.sealSecret("shared-ref", globalKey)
	box, err := sealbox.New(seedTestKeyHex, "")
	if err != nil {
		t.Fatalf("sealbox: %v", err)
	}
	nonce, ct, err := box.Seal("shared-ref", "tenant-a", []byte("sk-tenant-own"))
	if err != nil {
		t.Fatalf("seal: %v", err)
	}
	tx, err := sh.pool.Begin(sh.ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	if _, err := store.PutSecret(sh.ctx, tx, "shared-ref", "tenant-a", nonce, ct, 1, nil); err != nil {
		t.Fatalf("put tenant secret: %v", err)
	}
	if err := tx.Commit(sh.ctx); err != nil {
		t.Fatalf("commit: %v", err)
	}
	const host = "http://tenant-host.example:8000"
	sh.manage(map[string]any{"action": "backend-create", "data": map[string]any{
		"name": "tenant-chat", "scope": "tenant-a", "base_url": host, "protocol": "openai", "trust": "full-trust",
		"confirm_trust_elevation": true, "roles": []string{"synthesis"}, "num_ctx": 8192, "api_key_ref": "shared-ref",
		"model_map": map[string]any{"default": map[string]any{"model": "m"}},
	}})
	id := sh.idOf("tenant-chat")

	h := NewManageHandler(sh.pool, sh.cfg, nil, sh.bp, nil, nil, nil, nil)
	baseURL, ref, protocol := host, "shared-ref", "openai"
	spec := &backendSpec{BaseURL: &baseURL, APIKeyRef: &ref, Protocol: &protocol}
	cand, failure := h.probeCandidate(sh.ctx, manageRequest{ID: id}, spec)
	if failure != "" || cand == nil {
		t.Fatalf("edit draft: failure %q", failure)
	}
	if cand.APIKey == globalKey || cand.APIKey != "sk-tenant-own" || cand.Scope != "tenant-a" {
		t.Errorf("edit draft resolved scope %q and %s, want tenant-a and the tenant's own key",
			cand.Scope, map[bool]string{true: "the operator's model key", false: "another key"}[cand.APIKey == globalKey])
	}
	if spec.Scope != nil {
		t.Errorf("the request's spec was written: scope %q", *spec.Scope)
	}
}

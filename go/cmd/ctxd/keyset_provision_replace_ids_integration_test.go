//go:build integration

// keyset-provision: replace_ids and client_ref (issue #601).
//
// replace_ids names the keys the caller verified: the set deactivates these
// and no other, and is refused (409, the label named, nothing created) while
// the label has another active key — one made between the caller's check and
// the commit, or by a repeat that overtook the first request. replace_label
// keeps deactivating whatever carries the label.
//
// client_ref is stored on the key and returned by api-key-list, so a caller
// whose answer was lost finds the key it made without the audit trail.
//
//	go test -tags=integration -p 1 -count=1 -run '^TestKeyset(ReplaceIDs|ClientRef)' ./cmd/ctxd/
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
)

// kriActive is the ids of the tenant's active keys with label, sorted.
func (w *c3World) kriActive(t *testing.T, label string) []string {
	t.Helper()
	var ids []string
	if err := w.pool.QueryRow(context.Background(),
		`SELECT coalesce(array_agg(id::text ORDER BY id::text), '{}') FROM context_api_keys WHERE tenant_id = $1::uuid AND label = $2 AND active`,
		w.tenantID, label).Scan(&ids); err != nil {
		t.Fatal(err)
	}
	return ids
}

// kriCreate makes a key with api-key-create, which checks no label — how
// another machine, or a hand, adds a second active key of one label.
func (w *c3World) kriCreate(t *testing.T, label string) string {
	t.Helper()
	r := w.manage(t, w.owner, map[string]any{"action": "api-key-create", "data": map[string]any{"label": label, "home_scope": "c3t:main"}}).must(t, "api-key-create "+label)
	id, _ := r.body["id"].(string)
	return id
}

func kriKey(label string, ids ...string) map[string]any {
	k := c3Key(label, "main", nil, nil, "required")
	if ids == nil {
		ids = []string{}
	}
	k["replace_ids"] = ids
	return k
}

func kriSorted(ids ...string) []string {
	slices.Sort(ids)
	return ids
}

// wantLabelRefusal: a 409 that names label under labels, like the refusal of
// a taken label without replace_label.
func (r c3Resp) wantLabelRefusal(t *testing.T, what, label string) {
	t.Helper()
	if got := fmt.Sprint(r.body["labels"]); r.status != http.StatusConflict || got != "["+label+"]" {
		t.Errorf("%s: HTTP %d %s, want 409 naming [%s]", what, r.status, r.raw, label)
	}
}

func TestKeysetReplaceIDsReplacesTheNamedKeysOnly(t *testing.T) {
	w := c3Setup(t)
	const label = "hermes:discord:601:members"
	_, ids, _ := c3KeysOf(w.provision(t, w.owner, nil, kriKey(label)).must(t, "an empty replace_ids on a free label"))
	first := ids[label]

	// Another machine made a second key of the label after the caller's check:
	// the caller names the first alone.
	second := w.kriCreate(t, label)
	scopes, labels := w.state(t)
	w.provision(t, w.owner, []string{"mods"}, kriKey(label, first), c3Key("kri-free", "mods", nil, nil, "required")).
		wantLabelRefusal(t, "an active key of the label that is not named", label)
	w.wantUnchanged(t, "after the refused set", scopes, labels)
	if got, want := w.kriActive(t, label), kriSorted(first, second); !slices.Equal(got, want) {
		t.Errorf("active keys after the refused set: %v, want both %v", got, want)
	}

	// An empty list verified nothing: a taken label refuses the set.
	w.provision(t, w.owner, nil, kriKey(label)).wantLabelRefusal(t, "an empty replace_ids on a taken label", label)

	// Both named: both go, the new key is the one active key of the label. A
	// key of another label stays, also with the same set replacing by label.
	other := w.kriCreate(t, "kri-other")
	byLabel := w.kriCreate(t, "kri-by-label")
	k := c3Key("kri-by-label", "main", nil, nil, "required")
	k["replace_label"] = true
	r := w.provision(t, w.owner, nil, kriKey(label, first, strings.ToUpper(second)), k).must(t, "both keys named")
	_, ids, _ = c3KeysOf(r)
	third := ids[label]
	if got := w.kriActive(t, label); !slices.Equal(got, []string{third}) {
		t.Errorf("active keys after the replacement: %v, want the new key %s alone", got, third)
	}
	if got := w.kriActive(t, "kri-other"); !slices.Equal(got, []string{other}) {
		t.Errorf("the key of another label: active %v, want %s", got, other)
	}
	if got := w.kriActive(t, "kri-by-label"); len(got) != 1 || got[0] == byLabel {
		t.Errorf("replace_label in the same set: active %v, want the new key alone (before: %s)", got, byLabel)
	}

	// A named key somebody deactivated meanwhile holds no label any more: it
	// is no obstacle, neither beside the active one nor alone.
	_, ids, _ = c3KeysOf(w.provision(t, w.owner, nil, kriKey(label, first, third)).must(t, "one named key inactive already"))
	fourth := ids[label]
	w.manage(t, w.owner, map[string]any{"action": "api-key-delete", "data": map[string]any{"id": fourth}}).must(t, "revoke")
	_, ids, _ = c3KeysOf(w.provision(t, w.owner, nil, kriKey(label, fourth)).must(t, "the only named key inactive already"))
	if got := w.kriActive(t, label); !slices.Equal(got, []string{ids[label]}) {
		t.Errorf("active keys: %v, want the new key %s alone", got, ids[label])
	}
}

// TestKeysetReplaceIDsLateRequest is the second case of #601: a request that
// keeps running after its caller gave up reaches ctx after the caller's
// repeat. Both name the key the caller had verified. The late one must not
// deactivate the key the repeat made — with replace_label it does (control).
func TestKeysetReplaceIDsLateRequest(t *testing.T) {
	w := c3Setup(t)
	const label = "hermes:discord:602:members"
	_, ids, _ := c3KeysOf(w.provision(t, w.owner, nil, c3Key(label, "main", nil, nil, "required")).must(t, "first set"))
	verified := ids[label]
	_, ids, plains := c3KeysOf(w.provision(t, w.owner, nil, kriKey(label, verified)).must(t, "the repeat"))
	saved := ids[label]

	w.provision(t, w.owner, nil, kriKey(label, verified)).wantLabelRefusal(t, "the late first request", label)
	if got := w.kriActive(t, label); !slices.Equal(got, []string{saved}) {
		t.Errorf("active keys after the late request: %v, want the saved one %s", got, saved)
	}
	w.whoami(t, plains[label])

	k := c3Key(label, "main", nil, nil, "required")
	k["replace_label"] = true
	w.provision(t, w.owner, nil, k).must(t, "control: replace_label")
	if got := w.kriActive(t, label); len(got) != 1 || got[0] == saved {
		t.Errorf("control: replace_label left %v active, want a new key alone", got)
	}
}

// TestKeysetReplaceIDsConcurrentSetsLeaveOneKey: two sets name the same
// verified key at the same time, round after round. One goes through, the
// other is refused, and the key the first answered is the active one.
func TestKeysetReplaceIDsConcurrentSetsLeaveOneKey(t *testing.T) {
	w := c3Setup(t)
	const label = "hermes:discord:603:members"
	_, ids, _ := c3KeysOf(w.provision(t, w.owner, nil, kriKey(label)).must(t, "first set"))
	verified := ids[label]
	for round := range 10 {
		var wg sync.WaitGroup
		start := make(chan struct{})
		answers := make([]c3Resp, 2)
		for i := range answers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				answers[i] = w.provision(t, w.owner, nil, kriKey(label, verified))
			}()
		}
		close(start)
		wg.Wait()
		won := slices.IndexFunc(answers, func(r c3Resp) bool { return r.status == http.StatusOK })
		if won < 0 {
			t.Fatalf("round %d: no set went through: %s / %s", round, answers[0].raw, answers[1].raw)
		}
		answers[1-won].wantLabelRefusal(t, fmt.Sprintf("round %d: the second set", round), label)
		_, ids, _ := c3KeysOf(answers[won])
		if got := w.kriActive(t, label); !slices.Equal(got, []string{ids[label]}) {
			t.Fatalf("round %d: active keys %v, want the answered key %s", round, got, ids[label])
		}
		verified = ids[label]
	}
}

// TestKeysetReplaceIDsRefusals: an id that is no key of the tenant with the
// label — another label's, another tenant's, nobody's — refuses the whole set
// with one answer, whichever it is; so does a key that is no member key. What
// is no id, and replace_ids beside replace_label, is a 400.
func TestKeysetReplaceIDsRefusals(t *testing.T) {
	w := c3Setup(t)
	const label = "hermes:discord:604:members"
	_, ids, _ := c3KeysOf(w.provision(t, w.owner, nil, kriKey(label)).must(t, "first set"))
	mine := ids[label]
	other := w.kriCreate(t, "kri-other")
	r := w.manage(t, c3AdminKey, map[string]any{"action": "tenant-create", "data": map[string]any{"slug": "c3z", "display_name": "C3 other"}}).must(t, "second tenant")
	foreignOwner, _ := r.body["owner_key"].(string)
	r = w.manage(t, foreignOwner, map[string]any{"action": "api-key-create", "data": map[string]any{"label": label, "home_scope": "c3z:main"}}).must(t, "the same label in another tenant")
	foreign, _ := r.body["id"].(string)
	scopes, labels := w.state(t)

	for what, id := range map[string]string{
		"a key of another label": other, "another tenant's key of the label": foreign, "nobody's key": "0195b0a0-0000-7000-8000-000000000601",
	} {
		r := w.provision(t, w.owner, []string{"mods"}, kriKey(label, mine, id))
		r.wantLabelRefusal(t, what, label)
		want := fmt.Sprintf(`replace_ids: %s is not a key of this tenant with the label "%s"`, id, label)
		if r.body["error"] != want {
			t.Errorf("%s: error %q, want %q", what, r.body["error"], want)
		}
		w.wantUnchanged(t, what, scopes, labels)
	}
	// Named under the wrong label: each key's list is its own.
	w.provision(t, w.owner, nil, kriKey(label, other), kriKey("kri-other", mine)).wantLabelRefusal(t, "two lists swapped", label)
	w.wantUnchanged(t, "two lists swapped", scopes, labels)

	for what, ids := range map[string][]string{"no uuid": {mine, "kri"}, "empty": {""}, "an id prefix": {mine[:13]}, "a urn": {"urn:uuid:" + mine}} {
		if r := w.provision(t, w.owner, nil, kriKey(label, ids...)); r.status != http.StatusBadRequest || !strings.Contains(r.raw, "keys[0]: replace_ids[") {
			t.Errorf("%s: HTTP %d %s, want 400 naming the entry", what, r.status, r.raw)
		}
	}
	both := kriKey(label, mine)
	both["replace_label"] = true
	if r := w.provision(t, w.owner, nil, both); r.status != http.StatusBadRequest {
		t.Errorf("replace_ids beside replace_label: HTTP %d %s, want 400", r.status, r.raw)
	}
	w.wantUnchanged(t, "after the malformed sets", scopes, labels)

	// The owner rules of api-key-delete hold: only member keys are replaced.
	w.manage(t, w.owner, map[string]any{"action": "api-key-update", "data": map[string]any{"id": other, "tenant_role": "admin"}}).must(t, "promote")
	w.provision(t, w.owner, nil, kriKey("kri-other", other)).wantLabelRefusal(t, "an admin key named", "kri-other")
	w.wantUnchanged(t, "after naming an admin key", scopes, labels)

	w.provision(t, w.owner, nil, kriKey(label, mine)).must(t, "control: the verified key")
}

// TestKeysetClientRef: the answer of the first set is thrown away; the caller
// finds its key in api-key-list by the reference it sent and replaces exactly
// that one.
func TestKeysetClientRef(t *testing.T) {
	w := c3Setup(t)
	const label = "hermes:discord:605:members"
	list := func() map[string]map[string]any {
		t.Helper()
		r := w.manage(t, w.owner, map[string]any{"action": "api-key-list"}).must(t, "api-key-list")
		keys, _ := r.body["keys"].([]any)
		byID := map[string]map[string]any{}
		for _, e := range keys {
			m, _ := e.(map[string]any)
			id, _ := m["id"].(string)
			byID[id] = m
		}
		return byID
	}
	ref := strings.Repeat("ü", 64) // 64 characters, 128 bytes
	k := c3Key(label, "main", nil, nil, "required")
	k["client_ref"] = ref
	r := w.provision(t, w.owner, nil, k, c3Key("kri-no-ref", "main", nil, nil, "required")).must(t, "a set with one reference")
	answered, _ := r.body["keys"].([]any)
	if len(answered) != 2 {
		t.Fatalf("answer: %s", r.raw)
	}
	withRef, _ := answered[0].(map[string]any)
	without, _ := answered[1].(map[string]any)
	if withRef["client_ref"] != ref {
		t.Errorf("the answer's key carries client_ref %v, want the one sent", withRef["client_ref"])
	}
	if _, ok := without["client_ref"]; ok {
		t.Errorf("a key without a reference answers client_ref: %v", without)
	}

	var found []string
	for id, m := range list() {
		if m["client_ref"] == ref {
			found = append(found, id)
		} else if v, ok := m["client_ref"]; ok {
			t.Errorf("key %s lists client_ref %v, none was sent", id, v)
		}
	}
	if len(found) != 1 || found[0] != withRef["id"] {
		t.Fatalf("api-key-list finds the reference on %v, want on the set's key %v", found, withRef["id"])
	}
	// An update keeps it and answers it; the audit trail does not hold it.
	u := w.manage(t, w.owner, map[string]any{"action": "api-key-update", "data": map[string]any{"id": found[0], "scope_narrowing": "optional"}}).must(t, "api-key-update")
	if m, _ := u.body["key"].(map[string]any); m["client_ref"] != ref {
		t.Errorf("api-key-update answers client_ref %v, want it kept: %s", m["client_ref"], u.raw)
	}
	a := w.do(t, http.MethodGet, "/api/audit?entity=api_key&id="+found[0], w.owner, nil).must(t, "audit")
	if rows, _ := a.body["rows"].([]any); len(rows) != 2 || strings.Contains(a.raw, "client_ref") {
		t.Errorf("the key's audit rows: %s, want create and update without the reference", a.raw)
	}

	next := kriKey(label, found[0])
	next["client_ref"] = "" // none
	r = w.provision(t, w.owner, nil, next).must(t, "the repeat replaces the key it found")
	if raw, _ := json.Marshal(r.body["keys"]); strings.Contains(string(raw), "client_ref") {
		t.Errorf("an empty client_ref is none, the answer carries one: %s", raw)
	}

	scopes, labels := w.state(t)
	for what, bad := range map[string]string{"65 characters": strings.Repeat("x", 65), "64 characters and a blank": strings.Repeat("x", 64) + " ", "a NUL": "a\x00b"} {
		k := c3Key("kri-bad-ref", "mods", nil, nil, "required")
		k["client_ref"] = bad
		if r := w.provision(t, w.owner, []string{"mods"}, k); r.status != http.StatusBadRequest {
			t.Errorf("client_ref of %s: HTTP %d %s, want 400", what, r.status, r.raw)
		}
		w.wantUnchanged(t, what, scopes, labels)
	}
}

//go:build integration

// keyset-provision without replace_label and a label an active key of the
// tenant already carries: the whole set is refused (409, naming the labels),
// nothing of it is created — no key, no scope. A deactivated key of the label
// does not count (a set after a revoke goes through); replace_label keeps
// replacing. Without the refusal two runs of the same set — two machines, or a
// repeated first run — would leave two active keys of one label, and a client
// that binds a key by its label (whoami.label) would take either.
//
//	go test -tags=integration -p 1 -count=1 -run '^TestC3ALabel' ./cmd/ctxd/
package main

import (
	"context"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"testing"
)

func TestC3ALabelAnActiveKeyCarriesRefusesTheSet(t *testing.T) {
	w := c3Setup(t)
	const label = "hermes:discord:444:members"
	r := w.provision(t, w.owner, []string{"members"}, c3Key(label, "members", nil, nil, "required")).must(t, "first set")
	_, ids, _ := c3KeysOf(r)
	w.provision(t, w.owner, nil, c3Key("c3-label-b", "members", nil, nil, "required")).must(t, "a second label")
	scopes, labels := w.state(t)

	// The same set again — plus a new scope and a key of a free label: the
	// whole set is refused, the new scope included.
	r = w.provision(t, w.owner, []string{"members", "mods"},
		c3Key(label, "members", nil, nil, "required"),
		c3Key("c3-label-free", "mods", nil, nil, "required"))
	if r.status != http.StatusConflict {
		t.Errorf("a set naming a label an active key carries: HTTP %d %s, want 409", r.status, r.raw)
	}
	if got := fmt.Sprint(r.body["labels"]); got != "["+label+"]" {
		t.Errorf("the refusal names labels %s, want [%s]", got, label)
	}
	if hex := regexp.MustCompile(`[0-9a-f]{64}`).FindString(r.raw); hex != "" {
		t.Errorf("the refusal carries a 64-hex token: %s", r.raw)
	}
	w.wantUnchanged(t, "after the refused set", scopes, labels)

	// Two taken labels: both named, sorted.
	r = w.provision(t, w.owner, nil, c3Key(label, "members", nil, nil, "required"), c3Key("c3-label-b", "members", nil, nil, "required"))
	if got := fmt.Sprint(r.body["labels"]); r.status != http.StatusConflict || got != "[c3-label-b "+label+"]" {
		t.Errorf("two taken labels: HTTP %d labels %s, want 409 and [c3-label-b %s]", r.status, got, label)
	}
	w.wantUnchanged(t, "after the second refused set", scopes, labels)

	// The label is checked before the set's scopes and limits: a set that
	// would also fail on another tenant's scope gets the label's 409, not the
	// scope's 403.
	r = w.manage(t, c3AdminKey, map[string]any{"action": "tenant-create", "data": map[string]any{"slug": "c3l", "display_name": "C3 other"}}).must(t, "second tenant")
	foreign, _ := r.body["scope"].(string)
	r = w.provision(t, w.owner, nil, c3Key(label, "members", []string{foreign}, nil, "required"))
	if got := fmt.Sprint(r.body["labels"]); r.status != http.StatusConflict || got != "["+label+"]" {
		t.Errorf("a taken label and a foreign scope: HTTP %d labels %s, want 409 and [%s] (the label first)", r.status, got, label)
	}
	w.wantUnchanged(t, "after the label-and-scope refusal", scopes, labels)

	// A deactivated key of the label does not count: after a revoke the set
	// goes through without replace_label (the rerun after a rotation).
	w.manage(t, w.owner, map[string]any{"action": "api-key-delete", "data": map[string]any{"id": ids[label]}}).must(t, "revoke the first key")
	w.provision(t, w.owner, nil, c3Key(label, "members", nil, nil, "required")).must(t, "control: the label of a revoked key")

	// replace_label keeps replacing the active key of the label.
	k := c3Key(label, "members", nil, nil, "required")
	k["replace_label"] = true
	w.provision(t, w.owner, nil, k).must(t, "control: replace_label")
	var n int
	if err := w.pool.QueryRow(context.Background(),
		`SELECT count(*) FROM context_api_keys WHERE tenant_id = $1::uuid AND label = $2 AND active`, w.tenantID, label).Scan(&n); err != nil || n != 1 {
		t.Errorf("%d active key(s) with the label (err %v), want 1", n, err)
	}

	// The column holds 100 characters, and PostgreSQL cuts blanks past them off
	// without an error: with a blank behind it the label would pass the check
	// and be stored as the one an active key carries.
	long := strings.Repeat("l", 100)
	w.provision(t, w.owner, nil, c3Key(long, "members", nil, nil, "required")).must(t, "a label of 100 characters")
	scopes, labels = w.state(t)
	if r := w.provision(t, w.owner, nil, c3Key(long+" ", "members", nil, nil, "required")); r.status != http.StatusBadRequest {
		t.Errorf("the label with a blank behind it: HTTP %d %s, want 400", r.status, r.raw)
	}
	w.wantUnchanged(t, "after the label with a blank", scopes, labels)
}

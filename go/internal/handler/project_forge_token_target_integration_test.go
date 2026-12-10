//go:build integration

// A project's forge token belongs to the forge target it was set for: the
// API base in its normal form, owner and repo (store.SameForgeTarget).
// Before, PATCH /api/project/{id} with another api_base (or another
// repository) kept the sealed token, and the next sync sent it there —
// whoever may change the forge config could have a token another admin set
// sent to a host of their choice. A PATCH that names another target drops
// the token in its transaction and says so (token_dropped, note); a PATCH
// that names the same target in another spelling keeps it. The sync side is
// in internal/forge (TestAForgeTokenIsNotSentToAnotherForge).
//
//	go test -tags=integration ./internal/handler/ -run TestAForgeTokenFollowsItsTarget -count=1 -v
package handler

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/GottZ/ctx/internal/forge"
	"github.com/GottZ/ctx/internal/sealbox"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

func TestAForgeTokenFollowsItsTarget(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	t.Setenv(sealbox.EnvKey, hex.EncodeToString([]byte(strings.Repeat("t", 32))))
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	sm := forge.NewSyncManager(pool, func(context.Context, string) (string, bool, error) { return "active", true, nil },
		func(context.Context, string) (bool, string) { return true, "" })

	const baseA = "https://ghe-a.example.com/api/v3"
	forgeOf := func(owner, repo, base string) map[string]any {
		f := map[string]any{"kind": "github", "owner": owner, "repo": repo}
		if base != "" {
			f["api_base"] = base
		}
		return f
	}
	tn := be5SeedTenant(t, pool, "tokt")
	admin := w4TenantAdmin(tn, "tokt:repo")
	rec := w4Do(t, pool, admin, http.MethodPost, "/api/project", map[string]any{
		"identity": "github:o/r", "scope": "repo", "forge": forgeOf("o", "r", baseA),
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("create: %d %s", rec.Code, rec.Body.String())
	}
	id := w4ProjectField(t, rec, "id")

	tokenSet := func(t *testing.T) bool {
		t.Helper()
		r := forgeManageDo(t, pool, sm, admin, map[string]any{"action": "forge-sync-status", "data": map[string]any{"project_id": id}})
		var body map[string]any
		if r.Code != http.StatusOK || json.Unmarshal(r.Body.Bytes(), &body) != nil {
			t.Fatalf("forge-sync-status: %d %s", r.Code, r.Body.String())
		}
		set, _ := body["token_set"].(bool)
		return set
	}
	setToken := func(t *testing.T) {
		t.Helper()
		r := forgeManageDo(t, pool, sm, admin, map[string]any{"action": "forge-token-set", "data": map[string]any{"project_id": id, "token": "pat-of-the-first-admin"}})
		if r.Code != http.StatusOK || !tokenSet(t) {
			t.Fatalf("forge-token-set: %d %s", r.Code, r.Body.String())
		}
	}
	patch := func(t *testing.T, body map[string]any) map[string]any {
		t.Helper()
		r := w4Do(t, pool, admin, http.MethodPatch, "/api/project/"+id, body)
		var resp map[string]any
		if r.Code != http.StatusOK || json.Unmarshal(r.Body.Bytes(), &resp) != nil {
			t.Fatalf("PATCH %v: %d %s", body, r.Code, r.Body.String())
		}
		return resp
	}

	for _, c := range []struct {
		name string
		body map[string]any
		drop bool
	}{
		// The same target, written another way: the token stays.
		{"display_name only", map[string]any{"display_name": "Renamed"}, false},
		{"the same forge again", map[string]any{"forge": forgeOf("o", "r", baseA)}, false},
		{"a trailing slash", map[string]any{"forge": forgeOf("o", "r", baseA+"/")}, false},
		{"the host in upper case", map[string]any{"forge": forgeOf("o", "r", "https://GHE-A.Example.COM/api/v3")}, false},
		{"the default port named", map[string]any{"forge": forgeOf("o", "r", "https://ghe-a.example.com:443/api/v3")}, false},
		{"owner and repo in another case", map[string]any{"forge": forgeOf("O", "R", baseA)}, false},
		// Another target: the token goes.
		{"another host", map[string]any{"forge": forgeOf("o", "r", "https://ghe-b.example.com/api/v3")}, true},
		{"another port", map[string]any{"forge": forgeOf("o", "r", "https://ghe-a.example.com:8443/api/v3")}, true},
		{"another path", map[string]any{"forge": forgeOf("o", "r", "https://ghe-a.example.com/other/api/v3")}, true},
		{"another owner", map[string]any{"forge": forgeOf("someone-else", "r", baseA)}, true},
		{"another repo", map[string]any{"forge": forgeOf("o", "private-repo", baseA)}, true},
		{"api_base left out (api.github.com)", map[string]any{"forge": forgeOf("o", "r", "")}, true},
		{"forge null", map[string]any{"forge": nil}, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			patch(t, map[string]any{"forge": forgeOf("o", "r", baseA)})
			setToken(t)
			resp := patch(t, c.body)
			if resp["token_dropped"] != c.drop {
				t.Errorf("token_dropped = %v, want %v (body %v)", resp["token_dropped"], c.drop, resp)
			}
			note, _ := resp["note"].(string)
			if c.drop != strings.Contains(note, "forge-token-set") {
				t.Errorf("note = %q, want a note naming forge-token-set exactly when the token was dropped", note)
			}
			if got := tokenSet(t); got == c.drop {
				t.Errorf("token_set after the PATCH = %v, want %v", got, !c.drop)
			}
			var secrets int
			if err := pool.QueryRow(ctx, `SELECT count(*) FROM context_secrets WHERE name = $1`, "forge.token."+id).Scan(&secrets); err != nil {
				t.Fatal(err)
			}
			if want := map[bool]int{true: 0, false: 1}[c.drop]; secrets != want {
				t.Errorf("sealed token secrets of the project = %d, want %d", secrets, want)
			}
		})
	}

	// An absent api_base and api.github.com named are one target.
	t.Run("api.github.com named and left out", func(t *testing.T) {
		patch(t, map[string]any{"forge": forgeOf("o", "r", "")})
		setToken(t)
		if resp := patch(t, map[string]any{"forge": forgeOf("o", "r", "https://api.github.com")}); resp["token_dropped"] != false {
			t.Errorf("token_dropped = %v, want false", resp["token_dropped"])
		}
		if !tokenSet(t) {
			t.Error("the token was dropped")
		}
	})

	// A re-init of the identity (POST again) leaves the stored forge, and
	// with it the token.
	t.Run("re-init with another forge", func(t *testing.T) {
		patch(t, map[string]any{"forge": forgeOf("o", "r", baseA)})
		setToken(t)
		r := w4Do(t, pool, admin, http.MethodPost, "/api/project", map[string]any{
			"identity": "github:o/r", "scope": "repo", "forge": forgeOf("o", "r", "https://ghe-b.example.com/api/v3"),
		})
		if r.Code != http.StatusOK || w4ProjectField(t, r, "id") != id {
			t.Fatalf("re-init: %d %s", r.Code, r.Body.String())
		}
		p, err := store.GetProjectByID(ctx, pool, id)
		if err != nil || p == nil || !store.SameForgeTarget(p.Forge, json.RawMessage(`{"kind":"github","owner":"o","repo":"r","api_base":"`+baseA+`"}`)) {
			t.Errorf("forge after the re-init: %v %v, want A unchanged", p, err)
		}
		if !tokenSet(t) {
			t.Error("the re-init dropped the token")
		}
	})

	// project-provision seals the token it carries for the forge it carries;
	// a later PATCH to another target drops it like any other.
	t.Run("provision", func(t *testing.T) {
		sa, _ := kaServerAdmin(ctx, t, pool)
		h := NewManageHandler(pool, nil, nil, nil, nil, nil, nil, nil)
		h.SetForgeController(sm)
		status, resp := kaManage(t, h, sa, "tokt-provision", map[string]any{
			"action": "project-provision", "data": map[string]any{
				"identity": "manual:tokt-prov", "forge": forgeOf("o", "r", baseA), "token": "pat-of-the-provision",
			},
		})
		if status != http.StatusOK || resp["token_set"] != true {
			t.Fatalf("provision: %d %v, want token_set true", status, resp)
		}
		pid, _ := resp["repo_id"].(string)
		saPatch := func(body map[string]any) map[string]any {
			r := w4Do(t, pool, sa, http.MethodPatch, "/api/project/"+pid, body)
			var out map[string]any
			if r.Code != http.StatusOK || json.Unmarshal(r.Body.Bytes(), &out) != nil {
				t.Fatalf("PATCH: %d %s", r.Code, r.Body.String())
			}
			return out
		}
		if out := saPatch(map[string]any{"forge": forgeOf("o", "r", baseA+"/")}); out["token_dropped"] != false {
			t.Errorf("PATCH in another spelling: token_dropped %v, want false", out["token_dropped"])
		}
		if out := saPatch(map[string]any{"forge": forgeOf("o", "r", "https://ghe-b.example.com/api/v3")}); out["token_dropped"] != true {
			t.Errorf("PATCH to another host: token_dropped %v, want true", out["token_dropped"])
		}
		p, err := store.GetProjectByID(ctx, pool, pid)
		if err != nil || p == nil || p.TokenSecret != nil {
			t.Errorf("token ref after the PATCH to another host: %v %v, want none", p, err)
		}
	})

	// A token set that meets a PATCH which changed the target answers 409.
	t.Run("token set over a changed target", func(t *testing.T) {
		r := forgeManageDo(t, pool, &mockForge{setTokenErr: store.ErrForgeTargetChanged}, admin,
			map[string]any{"action": "forge-token-set", "data": map[string]any{"project_id": id, "token": "pat"}})
		if r.Code != http.StatusConflict || !strings.Contains(r.Body.String(), "forge target changed") {
			t.Errorf("forge-token-set: %d %s, want 409 naming the changed target", r.Code, r.Body.String())
		}
	})
}

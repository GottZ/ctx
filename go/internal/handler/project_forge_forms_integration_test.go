//go:build integration

// Issue #509: a control character in a forge value reached the row (a NUL byte
// failed the jsonb write and answered 500 in the handler; in front of it the
// RefuseNUL middleware of issue #519 answers 400, as the manage door of
// project-provision does), and an api_base with a query or a fragment, or with
// a host form net/http maps to another address, was stored, as was an owner or
// a repo that is no plain name (review of PR #610). Each is a 422 from
// the handler on all three doors (the manage door keeps its 400 for a NUL
// byte); the unit lines of every form are in project_forge_forms_test.go.
//
//	go test -tags=integration ./internal/handler/ -run TestForgeValuesRefusedOnEveryDoor -count=1 -v
package handler

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/GottZ/ctx/internal/testdb"
)

func TestForgeValuesRefusedOnEveryDoor(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupTestDB(t)
	type forgeCase struct {
		name, owner, apiBase, want string
		// provisionNUL: the manage door refuses a NUL byte in its data with 400 before the action runs
		// (pre-existing); every other value reaches validateForge there as on the other doors.
		provisionNUL bool
		repo         string // "" = "ff"
	}
	cases := []forgeCase{
		{"NUL in owner", "a\x00", "", "forge.owner must not contain control characters", true, ""},
		{"other control character in owner", "a\x01", "", "forge.owner must not contain control characters", false, ""},
		{"fragment", "a", "https://ghe.example.com/api/v3#x", "query or a fragment", false, ""},
		{"query", "a", "https://ghe.example.com/api/v3?x=", "query or a fragment", false, ""},
		{"inet_aton form", "a", "https://127.1/api/v3", "plain ASCII DNS name or a canonical IP literal", false, ""},
		{"fullwidth digits", "a", "https://１２７．０．０．１/api/v3", "plain ASCII DNS name or a canonical IP literal", false, ""},
		// The client puts owner and repo into the request path (review of PR #610).
		{"fragment in owner", "a#", "", "forge.owner must be a GitHub owner name", false, ""},
		{"repo '..'", "a", "", "forge.repo must be a repository name", false, ".."},
	}
	forge := func(c forgeCase) map[string]any {
		f := map[string]any{"kind": "github", "owner": c.owner, "repo": "ff"}
		if c.repo != "" {
			f["repo"] = c.repo
		}
		if c.apiBase != "" {
			f["api_base"] = c.apiBase
		}
		return f
	}
	wantRefusal := func(t *testing.T, step string, code int, body, want string) {
		t.Helper()
		if code != http.StatusUnprocessableEntity || !strings.Contains(body, want) {
			t.Errorf("%s: status %d (body=%s), want 422 with %q", step, code, body, want)
		}
	}

	tn := be5SeedTenant(t, pool, "w509ff")
	admin := w4TenantAdmin(tn, "w509ff:repo")
	for _, c := range cases {
		rec := w4Do(t, pool, admin, http.MethodPost, "/api/project", map[string]any{
			"identity": "github:a/ff", "scope": "repo", "forge": forge(c),
		})
		wantRefusal(t, "create, "+c.name, rec.Code, rec.Body.String(), c.want)
	}
	rec := w4Do(t, pool, admin, http.MethodPost, "/api/project", map[string]any{"identity": "github:a/ff", "scope": "repo"})
	id := w4ProjectField(t, rec, "id")
	for _, c := range cases {
		pr := w4Do(t, pool, admin, http.MethodPatch, "/api/project/"+id, map[string]any{"forge": forge(c)})
		wantRefusal(t, "PATCH, "+c.name, pr.Code, pr.Body.String(), c.want)
	}

	h := t43Handler(pool)
	sa, _ := kaServerAdmin(context.Background(), t, pool)
	for i, c := range cases {
		status, resp := kaManage(t, h, sa, "w509-provision", map[string]any{
			"action": "project-provision", "data": map[string]any{
				"identity": "manual:w509-prov-" + string(rune('a'+i)),
				"forge":    forge(c),
			},
		})
		msg, _ := resp["error"].(string)
		if c.provisionNUL {
			if status != http.StatusBadRequest || !strings.Contains(msg, "NUL character") {
				t.Errorf("provision, %s: status %d (%s), want the manage door's 400 for a NUL byte", c.name, status, msg)
			}
			continue
		}
		wantRefusal(t, "provision, "+c.name, status, msg, c.want)
	}
}

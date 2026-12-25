//go:build integration

// PATCH /api/project/{id} with forge_history (issue #619): what the forge of
// the same request holds, "keep" or "new"; anything else, and the field
// without a forge, is a 422, and a sync that runs a 409 — each without a
// write. What the two values do to the sync is TestForgeHistory… in
// internal/forge.
//
//	go test -tags=integration ./internal/handler/ -run TestPatchForgeHistory -count=1 -v
package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

func TestPatchForgeHistory(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	p := w13Project(t, pool, "fhist")
	admin := w4TenantAdmin(p.TenantID, p.Scope)
	forge := func(repo string) map[string]any { return map[string]any{"kind": "github", "owner": "o", "repo": repo} }
	stored := func() store.ProjectRow {
		t.Helper()
		row, err := store.GetProjectByID(ctx, pool, p.ID)
		if err != nil || row == nil {
			t.Fatalf("project row: %v %v", row, err)
		}
		return *row
	}
	patch := func(body map[string]any, want int) map[string]any {
		t.Helper()
		rec := w4Do(t, pool, admin, http.MethodPatch, "/api/project/"+p.ID, body)
		var resp map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil || rec.Code != want {
			t.Fatalf("PATCH %v: %d %s, want %d", body, rec.Code, rec.Body.String(), want)
		}
		return resp
	}
	patch(map[string]any{"forge": forge("one")}, http.StatusOK)
	if err := store.SetProjectSyncCursor(ctx, pool, p.ID, json.RawMessage(`{"issues":{"etag":"e","since":"2026-03-01T00:00:00Z"},"backoff_n":3}`)); err != nil {
		t.Fatal(err)
	}
	// Issue #7 of the repository the project synced: something to decide over.
	if _, err := pool.Exec(ctx, `WITH b AS (
		    INSERT INTO context_blocks (category, title, content, scope, type_name, type_source, workflow_status)
		    VALUES ('issue', '#7 Crane', 'seven', $2, 'issue', 'manual', 'backlog') RETURNING id)
		  INSERT INTO context_project_sync_map (project_id, entity_kind, forge_id, block_id, base_hash)
		  SELECT $1::uuid, 'issue', 7, id, 'base' FROM b`, p.ID, p.Scope); err != nil {
		t.Fatal(err)
	}
	mapped := func() (has bool) {
		t.Helper()
		has, _, err := store.HasSyncedIssues(ctx, pool, p.ID)
		if err != nil {
			t.Fatal(err)
		}
		return has
	}
	before := stored()
	unchanged := func(after string) {
		t.Helper()
		if now := stored(); string(now.Forge) != string(before.Forge) || string(now.SyncCursor) != string(before.SyncCursor) {
			t.Errorf("%s wrote: forge %s, sync_cursor %s", after, now.Forge, now.SyncCursor)
		}
	}

	for name, body := range map[string]map[string]any{
		"another value":   {"forge": forge("two"), "forge_history": "reset"},
		"an empty value":  {"forge": forge("two"), "forge_history": ""},
		"no string":       {"forge": forge("two"), "forge_history": true},
		"without a forge": {"forge_history": "new"},
	} {
		patch(body, http.StatusUnprocessableEntity)
		unchanged(name)
	}
	run, err := store.StartSyncRun(ctx, pool, p.ID)
	if err != nil {
		t.Fatal(err)
	}
	if resp := patch(map[string]any{"forge": forge("two"), "forge_history": "new"}, http.StatusConflict); resp["error"] != projectSyncRunningMsg {
		t.Errorf("while a sync runs: %v, want %q", resp["error"], projectSyncRunningMsg)
	}
	unchanged("the PATCH while a sync ran")
	if err := store.FinishSyncRun(ctx, pool, run.ID, "done", "", nil); err != nil {
		t.Fatal(err)
	}

	type cursor struct {
		Issues     *struct{ Since string }
		BackoffN   int `json:"backoff_n"`
		Repository *store.ForgeRepository
	}
	read := func() (c cursor) {
		t.Helper()
		if err := json.Unmarshal(stored().SyncCursor, &c); err != nil {
			t.Fatal(err)
		}
		return c
	}
	target := func() string {
		s, _ := store.ForgeTargetText(stored().Forge)
		return s
	}
	patch(map[string]any{"forge": forge("two"), "forge_history": "keep"}, http.StatusOK)
	if c := read(); c.Issues == nil || c.Issues.Since != "2026-03-01T00:00:00Z" || c.Repository == nil || c.Repository.Target != target() || c.Repository.ID != "" || !mapped() {
		t.Errorf("after keep: sync_cursor %+v, #7 mapped %v", c, mapped())
	}
	patch(map[string]any{"forge": forge("three"), "forge_history": "new"}, http.StatusOK)
	if c := read(); c.Issues != nil || c.BackoffN != 3 || c.Repository == nil || c.Repository.Target != target() || mapped() {
		t.Errorf("after new: sync_cursor %+v, #7 mapped %v — want the backoff and the new target alone, and no mapping", c, mapped())
	}
}

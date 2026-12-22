//go:build integration

// Review of PR #610 (delta, B1): a run whose stored forge config the run
// refuses (repoRefFromForge, store.CheckForgeConfig) ends before its first
// request. It wrote its text to the run only — run.last_error and the run
// row — while the project kept the sync_status and last_error of its last
// run, the two fields GET /api/project/{id}/sync answers at the top and
// `ctx project issues sync --status` prints. A row with an http api_base had
// shown its error on the project before, through the failed first request.
// Every refusal now ends as a failed request does (handleWireError): the
// project reads sync_status error with the refusal in last_error and a
// backoff, and no request goes out. A PATCH that sets forge right lets the
// next run leave that state.
//
//	go test -tags=integration ./internal/forge/ -run TestARefusedForgeConfigShowsOnTheProject -count=1 -v
package forge

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/GottZ/ctx/internal/store"
)

func TestARefusedForgeConfigShowsOnTheProject(t *testing.T) {
	const notRun = "; the sync does not run: set forge again with PATCH /api/project/{id}"
	e := i491Setup(t, "rfp", "", fakeIssue{Title: "Crane", Body: "forge body"})
	m := e.i509Mgr(e.pool)
	ctx := context.Background()
	run := func(t *testing.T) (SyncStatus, *store.ProjectRow) {
		t.Helper()
		proj, err := store.GetProjectByID(ctx, e.pool, e.proj.ID)
		if err != nil || proj == nil {
			t.Fatalf("project row: %v", err)
		}
		if _, err := m.StartSync(ctx, *proj, false); err != nil {
			t.Fatalf("start: %v", err)
		}
		st := waitDone(t, m, proj.ID)
		got, err := store.GetProjectByID(ctx, e.pool, e.proj.ID)
		if err != nil || got == nil {
			t.Fatalf("project row after the run: %v", err)
		}
		return st, got
	}
	// The project has synced its forge, and the sync recorded the repository: a
	// repair that leads back to it is not asked about (issue #619; one without a
	// record is, TestForgeHistoryOfAProjectWithoutARecordAndAnUnreadForge).
	e.gh.setRepository(repositoryA)
	valid := json.RawMessage(`{"kind":"github","owner":"o","repo":"r","api_base":"` + fakeRowAPIBase + `"}`)
	if _, _, err := store.UpdateProject(ctx, e.pool, e.proj.ID, nil, valid, store.ForgeHistoryKeep); err != nil {
		t.Fatal(err)
	}
	if st, _ := run(t); st.LastError != "" {
		t.Fatalf("first sync: %q", st.LastError)
	}
	for _, c := range []struct {
		name              string
		owner, repo, base string
		want              string
	}{
		{"http", "o", "r", "http://ghe.example.com/api/v3", "forge: forge.api_base must be https" + notRun},
		{"host form", "o", "r", "https://127.1/api/v3", "forge: forge.api_base host must be a plain ASCII DNS name or a canonical IP literal (an internationalised name in its xn-- form)" + notRun},
		{"owner", "o#", "r", fakeRowAPIBase, errForgeOwnerRepo.msg},
		{"repo", "o", "..", fakeRowAPIBase, errForgeOwnerRepo.msg},
		{"query or fragment", "o", "r", "https://ghe.example.com/api/v3#x", errAPIBaseQueryFragment.msg},
	} {
		t.Run(c.name, func(t *testing.T) {
			raw, err := json.Marshal(map[string]string{"kind": "github", "owner": c.owner, "repo": c.repo, "api_base": c.base})
			if err != nil {
				t.Fatal(err)
			}
			// A row written before the rule existed (the API refuses it now).
			if _, err := e.pool.Exec(ctx, `UPDATE context_projects SET forge = $2::jsonb WHERE id = $1::uuid`, e.proj.ID, string(raw)); err != nil {
				t.Fatal(err)
			}
			e.gh.mu.Lock()
			e.gh.auths = nil
			e.gh.mu.Unlock()
			e.gh.syncCalls.Store(0)
			st, got := run(t)
			e.gh.mu.Lock()
			n := len(e.gh.auths)
			e.gh.mu.Unlock()
			if n != 0 || e.gh.syncCalls.Load() != 0 {
				t.Errorf("the run made %d request(s) and %d client call(s), want none", n, e.gh.syncCalls.Load())
			}
			if !st.Aborted || st.LastError != c.want {
				t.Errorf("run: aborted %v, last_error %q — want %q", st.Aborted, st.LastError, c.want)
			}
			if got.SyncStatus != "error" || got.LastError == nil || *got.LastError != c.want || got.BackoffUntil == nil {
				t.Errorf("project: sync_status %q, last_error %v, backoff_until %v — want error, %q and a backoff", got.SyncStatus, got.LastError, got.BackoffUntil, c.want)
			}
			if _, _, n := readCursor(got.SyncCursor); n != 1 {
				t.Errorf("project: backoff_n %d, want 1 (the run after a sync that succeeded)", n)
			}

			// The PATCH that sets forge right (store.UpdateProject is what PATCH
			// /api/project/{id} writes after validateForge) lets the next run
			// leave the error state: a run that syncs clears it.
			if _, _, err := store.UpdateProject(ctx, e.pool, e.proj.ID, nil, valid, ""); err != nil {
				t.Fatal(err)
			}
			st, got = run(t)
			if st.Aborted || got.SyncStatus != "idle" || got.LastError != nil || got.BackoffUntil != nil {
				t.Errorf("after the PATCH: aborted %v (%q), project sync_status %q, last_error %v, backoff_until %v — want idle without error or backoff", st.Aborted, st.LastError, got.SyncStatus, got.LastError, got.BackoffUntil)
			}
			if _, _, n := readCursor(got.SyncCursor); n != 0 {
				t.Errorf("after the PATCH: backoff_n %d, want 0", n)
			}
		})
	}
}

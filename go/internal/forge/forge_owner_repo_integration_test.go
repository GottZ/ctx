//go:build integration

// Review of PR #610: the forge client puts forge.owner and forge.repo into the
// request path (/repos/<owner>/<repo>/…). A row written before the project
// API checked them can name an owner or a repo with '/', '?', '#' or a dot
// segment, which sends the request, the project's token with it, to another
// path of the forge or into its query. The run checks a stored row as the API
// checks a write (store.CheckForgeConfig) and ends before its first request.
//
//	go test -tags=integration ./internal/forge/ -run TestARunRefusesAnOwnerOrRepoThatIsNoPlainName -count=1 -v
package forge

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/GottZ/ctx/internal/store"
)

func TestARunRefusesAnOwnerOrRepoThatIsNoPlainName(t *testing.T) {
	e := i491Setup(t, "ror", "", fakeIssue{Title: "Crane", Body: "forge body"})
	m := e.i509Mgr(e.pool)
	for _, c := range []struct{ owner, repo string }{
		{"o#", "r"},
		{"o", "r?x="},
		{"o", ".."},
		{"o/x", "r"},
		{"o", "r/issues/5"},
	} {
		raw, err := json.Marshal(map[string]string{"kind": "github", "owner": c.owner, "repo": c.repo, "api_base": fakeRowAPIBase})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.pool.Exec(context.Background(), `UPDATE context_projects SET forge = $2::jsonb WHERE id = $1::uuid`, e.proj.ID, string(raw)); err != nil {
			t.Fatal(err)
		}
		proj, err := store.GetProjectByID(context.Background(), e.pool, e.proj.ID)
		if err != nil || proj == nil {
			t.Fatalf("project row: %v", err)
		}
		e.gh.mu.Lock()
		e.gh.auths = nil // the setup's pull, the previous case
		e.gh.mu.Unlock()
		if _, err := m.StartSync(context.Background(), *proj, false); err != nil {
			t.Fatalf("owner %q, repo %q: start: %v", c.owner, c.repo, err)
		}
		st := waitDone(t, m, proj.ID)
		e.gh.mu.Lock()
		n := len(e.gh.auths)
		e.gh.mu.Unlock()
		if n != 0 {
			t.Errorf("owner %q, repo %q: the run made %d request(s), want none", c.owner, c.repo, n)
		}
		if !st.Aborted || st.LastError != errForgeOwnerRepo.msg {
			t.Errorf("owner %q, repo %q: aborted %v, last_error %q — want %q", c.owner, c.repo, st.Aborted, st.LastError, errForgeOwnerRepo.msg)
		}
	}
}

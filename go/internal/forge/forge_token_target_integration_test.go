//go:build integration

// A project's forge token belongs to the forge target it was set for. Before,
// a PATCH /api/project/{id} that changed only forge.api_base kept the sealed
// token, and the next sync sent it as a bearer header to the new host:
// whoever may change the forge config could have a token another admin set
// sent to a host of their choice. Two fake forges, A and B, behind the
// production client with the run's resolved token: the token set for A
// reaches A; after the PATCH to B no request with it reaches B.
//
//	go test -tags=integration ./internal/forge/ -run TestAForgeTokenIsNotSentToAnotherForge -count=1 -v
package forge

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/sealbox"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// targetForge is the production client with the run's token, sent to the
// fake that answers for the api_base the run read from its row (DNS and TLS
// in production). Only the issue listing is routed: the run below pulls
// without apply, comment leg or push.
type targetForge struct {
	Forge
	token  string
	routes map[string]*fakeGitHub
}

func (f targetForge) ListIssuesSince(ctx context.Context, repo RepoRef, since time.Time, etag string) (IssuePage, error) {
	gh, ok := f.routes[repo.APIBase]
	if !ok {
		return IssuePage{}, fmt.Errorf("target fake: no forge answers for api_base %q", repo.APIBase)
	}
	repo.APIBase = gh.srv.URL
	return (&githubClient{http: gh.http, token: f.token}).ListIssuesSince(ctx, repo, since, etag)
}

func TestAForgeTokenIsNotSentToAnotherForge(t *testing.T) {
	const (
		baseA = "https://forge-a.example.com/api/v3"
		baseB = "https://forge-b.example.com/api/v3"
	)
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	proj := seedIFProject(t, pool, "tokentarget")
	issue := fakeIssue{Number: 1, Updated: time.Date(2026, 1, 1, 0, 0, 1, 0, time.UTC)}
	a := newFakeGitHub(t, 100, quotedNext, issue)
	b := newFakeGitHub(t, 100, quotedNext, issue)
	box, err := sealbox.New(hex.EncodeToString([]byte(strings.Repeat("k", 32))), "")
	if err != nil {
		t.Fatal(err)
	}
	m := mgr(pool, okTenant, okPolicy, nil, nil)
	m.openBox = func() (*sealbox.Box, error) { return box, nil }
	m.newForge = func(token string) Forge {
		return targetForge{token: token, routes: map[string]*fakeGitHub{baseA: a, baseB: b}}
	}
	row := func(t *testing.T) store.ProjectRow {
		t.Helper()
		p, err := store.GetProjectByID(ctx, pool, proj.ID)
		if err != nil || p == nil {
			t.Fatalf("project row: %v", err)
		}
		return *p
	}
	// setBase is what PATCH /api/project/{id} {"forge": …} writes after
	// validateForge: the forge config with only api_base changed.
	setBase := func(t *testing.T, base string) bool {
		t.Helper()
		raw, err := json.Marshal(map[string]string{"kind": "github", "owner": "o", "repo": "r", "api_base": base})
		if err != nil {
			t.Fatal(err)
		}
		_, dropped, err := store.UpdateProject(ctx, pool, proj.ID, nil, raw, "")
		if err != nil {
			t.Fatalf("update project: %v", err)
		}
		return dropped
	}
	syncOnce := func(t *testing.T) SyncStatus {
		t.Helper()
		return syncRow(t, m, row(t))
	}
	auths := func(gh *fakeGitHub) []string {
		gh.mu.Lock()
		defer gh.mu.Unlock()
		return append([]string(nil), gh.auths...)
	}

	if setBase(t, baseA) {
		t.Fatal("setting the base of a project without a token dropped a token")
	}
	readForA := row(t)
	if err := m.SetToken(ctx, readForA, "pat-set-for-a"); err != nil {
		t.Fatalf("set token: %v", err)
	}
	withTokenForA := row(t)
	if st := syncOnce(t); st.Aborted {
		t.Fatalf("sync against A: %q", st.LastError)
	}
	if got := auths(a); len(got) != 1 || got[0] != "Bearer pat-set-for-a" {
		t.Fatalf("A received Authorization %q, want one request with the token set for A", got)
	}

	// The PATCH of the base alone drops the token; the run then syncs as a
	// project without a token does: an unauthenticated read.
	if !setBase(t, baseB) {
		t.Error("the PATCH to another API base reported no dropped token")
	}
	st := syncOnce(t)
	got := auths(b)
	t.Logf("after the PATCH to B: B received %d request(s), Authorization %q; run aborted %v %q", len(got), got, st.Aborted, st.LastError)
	if len(got) != 1 || got[0] != "" {
		t.Errorf("B received Authorization %q, want one request without a token", got)
	}
	var secrets int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM context_secrets WHERE name = $1`, "forge.token."+proj.ID).Scan(&secrets); err != nil || secrets != 0 {
		t.Errorf("sealed secrets of the project after the drop: %d (%v), want 0", secrets, err)
	}

	// A run started from the row read before the PATCH (forge A and the ref
	// of A's token, dropped since) ends before its first request: it does
	// not go on against A without a token either.
	st = syncRow(t, m, withTokenForA)
	if !st.Aborted || st.LastError != errRunTargetChanged {
		t.Errorf("run from the row read before the PATCH, its token dropped: aborted %v, last_error %q — want %q", st.Aborted, st.LastError, errRunTargetChanged)
	}
	if got := auths(a); len(got) != 1 {
		t.Errorf("A received Authorization %q from the run on the old row, want no request", got[1:])
	}

	// A token set with the row read before the PATCH is for A: refused, and
	// nothing is written.
	if err := m.SetToken(ctx, readForA, "pat-set-for-a"); !errors.Is(err, store.ErrForgeTargetChanged) {
		t.Errorf("token set with the row read before the PATCH: %v, want ErrForgeTargetChanged", err)
	}
	if p := row(t); p.TokenSecret != nil {
		t.Errorf("token ref after the refused set: %q, want none", *p.TokenSecret)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM context_secrets WHERE name = $1`, "forge.token."+proj.ID).Scan(&secrets); err != nil || secrets != 0 {
		t.Errorf("sealed secrets after the refused set: %d (%v), want 0", secrets, err)
	}

	// A token set for B is B's, and a write that names B in another spelling
	// keeps it.
	if err := m.SetToken(ctx, row(t), "pat-set-for-b"); err != nil {
		t.Fatalf("set token for B: %v", err)
	}
	if setBase(t, "https://FORGE-B.example.com:443/api/v3/") {
		t.Error("a PATCH that names B in another spelling dropped the token set for B")
	}
	if setBase(t, baseB) {
		t.Error("a PATCH back to B's spelling dropped the token set for B")
	}
	if st := syncOnce(t); st.Aborted {
		t.Fatalf("sync against B with its token: %q", st.LastError)
	}
	if got := auths(b); len(got) != 2 || got[1] != "Bearer pat-set-for-b" {
		t.Errorf("B received Authorization %q, want the token set for B on the second request", got)
	}
	if got := auths(a); len(got) != 1 {
		t.Errorf("A received %d request(s), want the first one only", len(got))
	}

	// A run started from the row read before the PATCH (forge A and its
	// token ref) finds the row naming B with B's token under the same secret
	// name: it sends that token nowhere and ends before its first request.
	st = syncRow(t, m, withTokenForA)
	if !st.Aborted || st.LastError != errRunTargetChanged {
		t.Errorf("run from the row read before the PATCH: aborted %v, last_error %q — want %q", st.Aborted, st.LastError, errRunTargetChanged)
	}
	if got := auths(a); len(got) != 1 {
		t.Errorf("A received Authorization %q from the run on the old row, want no request", got[1:])
	}

	// A token set for a project deleted since it was read writes nothing.
	gone := seedIFProject(t, pool, "tokentargetgone")
	if _, err := store.DeleteProject(ctx, pool, gone.ID); err != nil {
		t.Fatal(err)
	}
	if err := m.SetToken(ctx, gone, "pat-for-nothing"); !errors.Is(err, store.ErrForgeTargetChanged) {
		t.Errorf("token set for a deleted project: %v, want ErrForgeTargetChanged", err)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM context_secrets WHERE name = $1`, "forge.token."+gone.ID).Scan(&secrets); err != nil || secrets != 0 {
		t.Errorf("sealed secrets of the deleted project: %d (%v), want 0", secrets, err)
	}
}

// syncRow runs one sync of the row p as its caller read it and waits for
// the end of the run.
func syncRow(t *testing.T, m *SyncManager, p store.ProjectRow) SyncStatus {
	t.Helper()
	if _, err := m.StartSync(context.Background(), p, false); err != nil {
		t.Fatalf("start: %v", err)
	}
	return waitDone(t, m, p.ID)
}

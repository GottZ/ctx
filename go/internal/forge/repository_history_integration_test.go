//go:build integration

// A PATCH that names another forge target (issue #619): the fetch cursor and
// the mappings a project built are about one repository. A renamed or
// transferred one goes on with them, without a question. Another one stops
// the sync before its first listing, until a PATCH says with forge_history
// what it is: before, its issues were written onto the blocks of the old
// one's issues with the same numbers, its older issues never came, and the
// push sent the old one's edits to it. One that took over the name of the old
// one stops it in the same way, without a PATCH. store.ForgeRepository has the
// design.
//
//	go test -tags=integration ./internal/forge/ -run 'TestForgeHistory' -count=1 -v
package forge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/GottZ/ctx/internal/store"
)

// repoRoutes is the production client of the fake that answers for the
// repository the run read from its row.
type repoRoutes struct {
	rebasedForge
	routes map[string]*fakeGitHub // by owner/repo
}

func (f repoRoutes) to(repo RepoRef) (Forge, RepoRef, error) {
	gh, ok := f.routes[repo.Owner+"/"+repo.Repo]
	if !ok {
		return nil, repo, fmt.Errorf("repository fake: nothing answers for %s/%s", repo.Owner, repo.Repo)
	}
	return gh.client(), gh.repo(), nil
}

func (f repoRoutes) RepositoryID(ctx context.Context, repo RepoRef) (string, error) {
	c, r, err := f.to(repo)
	if err != nil {
		return "", err
	}
	return c.RepositoryID(ctx, r)
}

func (f repoRoutes) ListIssuesSince(ctx context.Context, repo RepoRef, since time.Time, etag string) (IssuePage, error) {
	c, r, err := f.to(repo)
	if err != nil {
		return IssuePage{}, err
	}
	return c.ListIssuesSince(ctx, r, since, etag)
}

func (f repoRoutes) ListIssuesPage(ctx context.Context, pageURL string) (IssuePage, error) {
	for _, gh := range f.routes {
		if strings.HasPrefix(pageURL, gh.srv.URL) {
			return gh.client().ListIssuesPage(ctx, pageURL)
		}
	}
	return IssuePage{}, fmt.Errorf("repository fake: nothing answers for %s", pageURL)
}

func (f repoRoutes) ListCommentsSince(ctx context.Context, repo RepoRef, since time.Time, etag string) (CommentPage, error) {
	c, r, err := f.to(repo)
	if err != nil {
		return CommentPage{}, err
	}
	return c.ListCommentsSince(ctx, r, since, etag)
}

const (
	repositoryB = `{"id":72,"created_at":"2024-01-02T03:04:05Z"}`
)

// historyEnv is a project that has synced repository A (o/r): issue #5 with a
// comment, the newest entry of a listing whose issue #1 is older.
type historyEnv struct {
	i491Env
	m    *SyncManager
	a, b *fakeGitHub
}

func newHistoryEnv(t *testing.T, slug string) historyEnv {
	t.Helper()
	at := func(day int) time.Time { return time.Date(2026, 3, day, 0, 0, 0, 0, time.UTC) }
	e := historyEnv{i491Env: i491Env{i486Env: i486Setup(t, slug, "")}}
	e.a = newFakeGitHub(t, 100, quotedNext,
		fakeIssue{Number: 1, Title: "Crane", Body: "a one", Updated: at(1)},
		fakeIssue{Number: 5, Title: "Quay", Body: "a five", Updated: at(20)})
	e.a.comments = []fakeComment{{ID: 900, Issue: 5, Body: "a comment", Updated: at(20)}}
	e.a.setRepository(repositoryA)
	e.b = newFakeGitHub(t, 100, quotedNext,
		fakeIssue{Number: 1, Title: "Lathe", Body: "b one", Updated: at(2)},
		fakeIssue{Number: 5, Title: "Forge", Body: "b five", Updated: at(25)})
	e.b.setRepository(repositoryB)
	e.gh = e.a
	e.m = e.i509Mgr(e.pool)
	e.m.newForge = func(string) Forge {
		return repoRoutes{routes: map[string]*fakeGitHub{"o/r": e.a, "org/moved": e.a, "o/other": e.b}}
	}
	e.patch(t, "o", "r", "")
	e.syncs(t)
	return e
}

func (e historyEnv) row(t *testing.T) store.ProjectRow {
	t.Helper()
	p, err := store.GetProjectByID(context.Background(), e.pool, e.proj.ID)
	if err != nil || p == nil {
		t.Fatalf("project row: %v %v", p, err)
	}
	return *p
}

// patch is what PATCH /api/project/{id} writes for a forge and a
// forge_history.
func (e historyEnv) patch(t *testing.T, owner, repo string, h store.ForgeHistory) {
	t.Helper()
	raw, err := json.Marshal(map[string]string{"kind": "github", "owner": owner, "repo": repo, "api_base": fakeRowAPIBase})
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = store.UpdateProject(context.Background(), e.pool, e.proj.ID, nil, raw, h)
	if err != nil {
		t.Fatalf("patch to %s/%s %q: %v", owner, repo, h, err)
	}
}

// syncs runs one sync that must end without an error.
func (e historyEnv) syncs(t *testing.T) {
	t.Helper()
	if st := syncRow(t, e.m, e.row(t)); st.Aborted || st.LastError != "" {
		t.Fatalf("sync: aborted %v, %q", st.Aborted, st.LastError)
	}
}

// stops runs one sync that must stop over the other repository, and checks
// that the project says so.
func (e historyEnv) stops(t *testing.T) {
	t.Helper()
	if st := syncRow(t, e.m, e.row(t)); !st.Aborted || st.LastError != errOtherRepository.msg {
		t.Errorf("sync of another repository: aborted %v, last_error %q — want %q", st.Aborted, st.LastError, errOtherRepository.msg)
	}
	if p := e.row(t); p.SyncStatus != "error" || p.LastError == nil || *p.LastError != errOtherRepository.msg {
		t.Errorf("project after it: sync_status %q, last_error %v", p.SyncStatus, p.LastError)
	}
}

// blockOf is the block issue n is mapped to, its title and its body.
func (e historyEnv) blockOf(t *testing.T, n int64) (id, title, body string) {
	t.Helper()
	_, _, id, _ = readMapping(t, e.pool, e.proj.ID, "issue", n)
	b := getBlock(t, e.pool, e.proj.Scope, id)
	return id, b.Title, b.Content
}

func (e historyEnv) issueBlocks(t *testing.T) (n int) {
	t.Helper()
	if err := e.pool.QueryRow(context.Background(), `SELECT count(*) FROM context_blocks WHERE scope = $1 AND type_name = 'issue'`, e.proj.Scope).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func (e historyEnv) wantBlock(t *testing.T, n int64, wantID, wantTitle, wantBody string) {
	t.Helper()
	id, title, body := e.blockOf(t, n)
	if (wantID != "" && id != wantID) || title != wantTitle || body != wantBody {
		t.Errorf("issue #%d is block %s %q %q, want %s %q %q", n, id, title, body, wantID, wantTitle, wantBody)
	}
}

func TestForgeHistoryOfARenamedRepositoryGoesOn(t *testing.T) {
	e := newHistoryEnv(t, "histmoved")
	one, _, _ := e.blockOf(t, 1)
	five, _, _ := e.blockOf(t, 5)
	since := decodeCursor(e.row(t).SyncCursor).Issues.Since
	e.a.editAt(t, 5, time.Date(2026, 3, 21, 0, 0, 0, 0, time.UTC), func(i *fakeIssue) { i.Title = "Quay wall" })

	e.patch(t, "org", "moved", "")
	e.syncs(t)

	e.wantBlock(t, 1, one, "#1 Crane", "a one")
	e.wantBlock(t, 5, five, "#5 Quay wall", "a five")
	if n := e.issueBlocks(t); n != 2 {
		t.Errorf("%d issue blocks after the rename, want the two there were", n)
	}
	c := decodeCursor(e.row(t).SyncCursor)
	target, _ := store.ForgeTargetText(e.row(t).Forge)
	if c.Repository == nil || c.Repository.Target != target || c.Repository.ID != "71 2020-01-02T03:04:05Z" || c.Issues.Since.Before(since) {
		t.Errorf("cursor after the rename: %+v, repository %+v — want the listing to go on from %s under %q", c.Issues, c.Repository, since, target)
	}
}

func TestForgeHistoryOfAnotherRepositoryStopsUntilItIsDecided(t *testing.T) {
	e := newHistoryEnv(t, "histother")
	ctx := context.Background()
	one, _, _ := e.blockOf(t, 1)
	five, _, _ := e.blockOf(t, 5)
	edited := "a five, edited here" // for A, not pushed yet
	e.edit(t, store.IssueUpdate{Content: &edited})
	seedLocalComment(t, e.pool, e.row(t), five, "#5.cL1", "drafted for A's #5")
	comments := func(gh *fakeGitHub) (bodies []string) {
		gh.mu.Lock()
		defer gh.mu.Unlock()
		for _, c := range gh.comments {
			bodies = append(bodies, c.Body)
		}
		return bodies
	}

	e.patch(t, "o", "other", "")
	for range 2 {
		e.stops(t)
	}
	e.wantBlock(t, 1, one, "#1 Crane", "a one")
	e.wantBlock(t, 5, five, "#5 Quay", "a five, edited here")
	if n := e.b.pagesServed.Load(); n != 0 {
		t.Errorf("%d issue listings of the other repository before the decision, want none", n)
	}

	// Another repository: its issues become blocks of their own, from its
	// first one on, and nothing of A's reaches it.
	e.patch(t, "o", "other", store.ForgeHistoryNew)
	e.syncs(t)
	e.wantBlock(t, 1, "", "#1 Lathe", "b one")
	e.wantBlock(t, 5, "", "#5 Forge", "b five")
	bOne, _, _ := e.blockOf(t, 1)
	for id, body := range map[string]string{one: "a one", five: "a five, edited here"} {
		if b := getBlock(t, e.pool, e.proj.Scope, id); b == nil || b.Content != body {
			t.Errorf("a block of the old repository after the switch: %+v, want it with %q", b, body)
		}
	}
	reset := func(id string) (found bool) {
		t.Helper()
		if err := pgx.BeginFunc(ctx, e.pool, func(tx pgx.Tx) (err error) {
			found, _, _, err = store.ResetForgeStamps(ctx, tx, e.proj.ID, e.proj.Scope, id)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return found
	}
	if reset(five) || !reset(bOne) {
		t.Errorf("a stamp reset finds the mapping of the old repository's issue, or not the new one's")
	}
	proj := enablePush(e.row(t))
	push := func(gh *fakeGitHub) {
		t.Helper()
		if _, err := e.pusher().PushProject(ctx, proj, gh.client(), gh.repo(), alwaysAllow); err != nil {
			t.Fatalf("push: %v", err)
		}
	}
	push(e.b)
	if p := e.b.landed(); len(p) != 0 {
		t.Errorf("the push sent %+v of the old repository's issues to the new one", p)
	}
	if c := comments(e.b); len(c) != 0 {
		t.Errorf("the push created %q at the new repository, drafts on the old one's issue", c)
	}

	// Back to A: its blocks are its issues again, the edit and the draft go
	// out, its comment is no second one, and B's stay as they are.
	e.patch(t, "o", "r", store.ForgeHistoryNew)
	e.syncs(t)
	e.wantBlock(t, 1, one, "#1 Crane", "a one")
	e.wantBlock(t, 5, five, "#5 Quay", "a five, edited here")
	if n := e.issueBlocks(t); n != 4 {
		t.Errorf("%d issue blocks after the way back, want A's two and B's two", n)
	}
	push(e.a)
	if p := e.a.landed(); len(p) != 1 || p[0].Number != 5 {
		t.Errorf("the push after the way back sent %+v, want the edit of #5", p)
	}
	if c := comments(e.a); len(c) != 2 || c[1] != "drafted for A's #5" {
		t.Errorf("A's comments after the way back: %q, want its own and the drafted one", c)
	}
	var commentBlocks int
	if err := e.pool.QueryRow(ctx, `SELECT count(*) FROM context_blocks WHERE scope = $1 AND type_name = 'comment'`, e.proj.Scope).Scan(&commentBlocks); err != nil || commentBlocks != 2 {
		t.Errorf("%d comment blocks after the way back (%v), want the pulled one and the drafted one", commentBlocks, err)
	}
	if b := getBlock(t, e.pool, e.proj.Scope, bOne); b == nil || b.Title != "#1 Lathe" {
		t.Errorf("B's #1 after the way back: %+v", b)
	}
}

func TestForgeHistoryKeptByThePatchGoesOn(t *testing.T) {
	e := newHistoryEnv(t, "histkeep")
	one, _, _ := e.blockOf(t, 1)
	five, _, _ := e.blockOf(t, 5)
	// An import: the same issues under the same numbers, another identity.
	e.b.mu.Lock()
	e.b.issues = []fakeIssue{
		{Number: 1, Title: "Crane", Body: "a one", Updated: time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)},
		{Number: 5, Title: "Quay", Body: "a five, after the import", Updated: time.Date(2026, 3, 26, 0, 0, 0, 0, time.UTC)},
	}
	e.b.mu.Unlock()

	e.patch(t, "o", "other", store.ForgeHistoryKeep)
	e.syncs(t)
	e.wantBlock(t, 1, one, "#1 Crane", "a one")
	e.wantBlock(t, 5, five, "#5 Quay", "a five, after the import")
	if c := decodeCursor(e.row(t).SyncCursor); c.Repository == nil || c.Repository.ID != "72 2024-01-02T03:04:05Z" {
		t.Errorf("repository after the import's first sync: %+v", c.Repository)
	}
	e.syncs(t)
}

// The way back to the first repository takes its mappings up again however it
// is said — or not said — when the other one gave the project no issue: a
// typing error in forge, an empty repository.
func TestForgeHistoryOnTheWayBackFromAnEmptyRepository(t *testing.T) {
	for _, back := range []store.ForgeHistory{store.ForgeHistoryUnsaid, store.ForgeHistoryKeep, store.ForgeHistoryNew} {
		for _, synced := range []bool{false, true} {
			t.Run(fmt.Sprintf("back %q, synced between %v", back, synced), func(t *testing.T) {
				e := newHistoryEnv(t, "histback")
				one, _, _ := e.blockOf(t, 1)
				five, _, _ := e.blockOf(t, 5)
				e.b.mu.Lock()
				e.b.issues = nil
				e.b.mu.Unlock()
				e.patch(t, "o", "other", store.ForgeHistoryNew)
				if synced {
					e.syncs(t)
				}
				e.patch(t, "o", "r", back)
				e.syncs(t)
				e.wantBlock(t, 1, one, "#1 Crane", "a one")
				e.wantBlock(t, 5, five, "#5 Quay", "a five")
				if n := e.issueBlocks(t); n != 2 {
					t.Errorf("%d issue blocks after the way back, want the two there were", n)
				}
			})
		}
	}
}

// Whatever a PATCH said on the way, no issue number of the repository the
// project syncs with has two mappings, and the way back to A with "new" ends at
// A's own blocks: after a "keep" that was wrong and after one no sync followed.
// A project that left A before a sync had A's identity gets blocks of its own
// for A's issues (apart): the name does not say that it is the same repository.
func TestForgeHistoryWaysBackEndAtTheFirstBlocks(t *testing.T) {
	const a, b, run = "r", "other", "sync"
	step := func(repo string, h store.ForgeHistory) [2]string { return [2]string{repo, string(h)} }
	for _, tc := range []struct {
		name     string
		unrecord bool
		steps    [][2]string
		apart    bool
	}{
		{"a wrong keep on the way back", false, [][2]string{step(b, "new"), {run}, step(a, "keep"), {run}, step(a, "new"), {run}}, false},
		{"a keep no sync followed", false, [][2]string{step(b, "keep"), step(a, "new"), {run}}, false},
		{"a keep no sync followed, and back without a word", false, [][2]string{step(b, "keep"), step(a, ""), {run}}, false},
		{"keep at the same repository first", false, [][2]string{step(a, "keep"), step(b, "new"), {run}, step(a, "new"), {run}}, false},
		{"no record yet", true, [][2]string{step(b, "new"), {run}, step(a, "new"), {run}}, true},
		{"no record yet, asked first", true, [][2]string{step(b, ""), {"stops"}, step(b, "new"), {run}, step(a, "new"), {run}}, true},
		{"no record yet, back after the question", true, [][2]string{step(b, ""), {"stops"}, step(a, "new"), {run}}, true},
		{"no record yet, back without a word", true, [][2]string{step(b, ""), {"stops"}, step(a, ""), {run}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newHistoryEnv(t, "histways")
			ctx := context.Background()
			one, _, _ := e.blockOf(t, 1)
			five, _, _ := e.blockOf(t, 5)
			if tc.unrecord { // as a release before the record left it
				if _, err := e.pool.Exec(ctx, `UPDATE context_projects SET sync_cursor = sync_cursor - 'repository' WHERE id = $1::uuid`, e.proj.ID); err != nil {
					t.Fatal(err)
				}
			}
			for i, s := range tc.steps {
				switch s[0] {
				case run:
					e.syncs(t)
				case "stops":
					e.stops(t)
				default:
					e.patch(t, "o", s[0], store.ForgeHistory(s[1]))
				}
				var twice int
				if err := e.pool.QueryRow(ctx, `SELECT count(*) FROM (SELECT 1 FROM context_project_sync_map
					  WHERE project_id = $1::uuid AND entity_kind IN ('issue', 'comment') AND forge_id > 0
					  GROUP BY entity_kind, forge_id HAVING count(*) > 1) d`, e.proj.ID).Scan(&twice); err != nil || twice != 0 {
					t.Fatalf("after step %d %v: %d numbers with two mappings (%v)", i+1, s, twice, err)
				}
			}
			if tc.apart {
				for id, body := range map[string]string{one: "a one", five: "a five"} {
					if b := getBlock(t, e.pool, e.proj.Scope, id); b == nil || b.Content != body {
						t.Errorf("a first block: %+v, want it with %q", b, body)
					}
				}
				if id, _, _ := e.blockOf(t, 1); id == one {
					t.Errorf("the first block of #1 is mapped again, and nothing said that it is the same repository")
				}
				return
			}
			e.wantBlock(t, 1, one, "#1 Crane", "a one")
			e.wantBlock(t, 5, five, "#5 Quay", "a five")
		})
	}
}

// A forge that does not say what the repository is ends every run before its
// listing and its push, also of a project that has no identity to compare: one
// that never synced with this record, and one of a release that went on without
// (issue #509). Before, the run went on: another repository that answers to the
// name so got the project's edits.
func TestForgeHistoryWithoutAnIdentity(t *testing.T) {
	for name, answer := range map[string]func(*fakeGitHub){
		"401":           func(f *fakeGitHub) { f.failRepository(http.StatusUnauthorized) },
		"403":           func(f *fakeGitHub) { f.failRepository(http.StatusForbidden) },
		"404":           func(f *fakeGitHub) { f.setRepository("") },
		"451":           func(f *fakeGitHub) { f.failRepository(http.StatusUnavailableForLegalReasons) },
		"no JSON":       func(f *fakeGitHub) { f.setRepository("<html>blocked</html>") },
		"no created_at": func(f *fakeGitHub) { f.setRepository(`{"id":71}`) },
	} {
		for _, cursor := range []string{`sync_cursor - 'repository'`, `jsonb_set(sync_cursor, '{repository,id}', '""')`} {
			t.Run(name+"/"+cursor, func(t *testing.T) {
				e := newHistoryEnv(t, "histnoid")
				e.pushes(t)
				body := "a five, edited here"
				e.edit(t, store.IssueUpdate{Content: &body})
				if _, err := e.pool.Exec(context.Background(), `UPDATE context_projects SET sync_cursor = `+cursor+` WHERE id = $1::uuid`, e.proj.ID); err != nil {
					t.Fatal(err)
				}
				e.takeName()
				answer(e.a)
				pages, comments, before := e.a.pagesServed.Load(), e.a.commentPages.Load(), decodeCursor(e.row(t).SyncCursor).Repository
				st := syncRow(t, e.m, e.row(t))
				if !st.BackoffSet || st.LastError != errRepositoryUnknown.msg {
					t.Errorf("the run: %q, backoff %v, want it ended with the question unanswered", st.LastError, st.BackoffSet)
				}
				if e.a.pagesServed.Load() != pages || e.a.commentPages.Load() != comments {
					t.Error("the run listed a repository nobody named")
				}
				if sent := e.a.landed(); len(sent) != 0 {
					t.Errorf("SENT TO A REPOSITORY NOBODY NAMED: %+v", sent)
				}
				if after := decodeCursor(e.row(t).SyncCursor).Repository; (after == nil) != (before == nil) || after != nil && *after != *before {
					t.Errorf("the run recorded %+v over %+v", after, before)
				}
			})
		}
	}
}

// pushes makes the project's runs push to A: a token, push_enabled, and the
// production push pass.
func (e historyEnv) pushes(t *testing.T) {
	t.Helper()
	e.m.newForge = func(string) Forge { return e.a.syncClient() }
	e.m.throttle = NewThrottle()
	e.m.SetPush(e.pusher().PushProject)
	e.i474Token(t, e.m)
	if _, err := e.pool.Exec(context.Background(), `UPDATE context_projects SET push_enabled = true WHERE id = $1::uuid`, e.proj.ID); err != nil {
		t.Fatal(err)
	}
}

// takeName lets another repository answer under A's name, as after a delete
// or a rename and a new one: an issue #1 newer than everything A had, and an
// older #5.
func (e historyEnv) takeName() {
	e.a.mu.Lock()
	e.a.issues = []fakeIssue{
		{Number: 1, Title: "Plan", Body: "a new one", Updated: time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)},
		{Number: 5, Title: "Five", Body: "another five", Updated: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)},
	}
	e.a.comments = nil
	e.a.mu.Unlock()
	e.a.setRepository(`{"id":99,"created_at":"2026-03-31T00:00:00Z"}`)
}

// A repository that took the name of the one the project synced with is the
// same target: no PATCH says so, and before, the run wrote its #1 onto the
// block of the old #1 and sent it the local edit of the old #5. Now every run
// stops before its first listing and its first write, and says so on the
// project, until a PATCH of the same forge says what it is.
func TestForgeHistoryOfARepositoryThatTookTheName(t *testing.T) {
	const edited = "a five, edited here"
	setup := func(t *testing.T) (e historyEnv, one, five string) {
		t.Helper()
		e = newHistoryEnv(t, "histtaken")
		e.pushes(t)
		one, _, _ = e.blockOf(t, 1)
		five, _, _ = e.blockOf(t, 5)
		body := edited
		e.edit(t, store.IssueUpdate{Content: &body})
		e.takeName()
		pages, comments := e.a.pagesServed.Load(), e.a.commentPages.Load()
		for range 2 {
			e.stops(t)
		}
		if p, c := e.a.pagesServed.Load()-pages, e.a.commentPages.Load()-comments; p != 0 || c != 0 {
			t.Errorf("the stopped runs listed %d pages of issues and %d of comments, want none", p, c)
		}
		e.wantBlock(t, 1, one, "#1 Crane", "a one")
		e.wantBlock(t, 5, five, "#5 Quay", edited)
		if p := e.a.landed(); len(p) != 0 {
			t.Fatalf("the runs sent %+v to the repository that took the name", p)
		}
		return e, one, five
	}
	t.Run("another repository", func(t *testing.T) {
		e, one, five := setup(t)
		e.patch(t, "o", "r", store.ForgeHistoryNew)
		e.syncs(t)
		e.wantBlock(t, 1, "", "#1 Plan", "a new one")
		e.wantBlock(t, 5, "", "#5 Five", "another five")
		for id, body := range map[string]string{one: "a one", five: edited} {
			if b := getBlock(t, e.pool, e.proj.Scope, id); b == nil || b.Content != body {
				t.Errorf("a block of the old repository: %+v, want it with %q", b, body)
			}
		}
		if p := e.a.landed(); len(p) != 0 {
			t.Errorf("the run after it sent %+v of the old repository's issues", p)
		}
	})
	t.Run("the same issues", func(t *testing.T) {
		e, one, five := setup(t)
		e.a.mu.Lock()
		e.a.issues[1].Body, e.a.issues[1].Title = "a five", "Quay"
		e.a.mu.Unlock()
		e.patch(t, "o", "r", store.ForgeHistoryKeep)
		e.syncs(t)
		e.syncs(t)
		e.wantBlock(t, 1, one, "#1 Plan", "a new one")
		e.wantBlock(t, 5, five, "#5 Quay", edited)
		if p := e.a.landed(); len(p) != 1 || p[0].Number != 5 {
			t.Errorf("the runs after \"keep\" sent %+v, want the edit of #5", p)
		}
		if c := decodeCursor(e.row(t).SyncCursor); c.Repository == nil || c.Repository.ID != "99 2026-03-31T00:00:00Z" || c.Repository.Was != "" {
			t.Errorf("repository after \"keep\": %+v, want the one found", c.Repository)
		}
	})
}

// A project that has only drafts so far does not send them to a repository
// that took the name either; a PATCH to another target takes them along, they
// are the project's.
func TestForgeHistoryKeepsDraftsFromARepositoryThatTookTheName(t *testing.T) {
	e := newHistoryEnv(t, "histdraft")
	e.pushes(t)
	if _, err := e.pool.Exec(context.Background(), `DELETE FROM context_blocks WHERE scope = $1`, e.proj.Scope); err != nil {
		t.Fatal(err)
	}
	seedLocalIssue(t, e.pool, e.row(t), 1, "drafted here", "for A")
	e.takeName()
	e.stops(t)
	issues := func() int {
		e.a.mu.Lock()
		defer e.a.mu.Unlock()
		return len(e.a.issues)
	}
	if n := issues(); n != 2 {
		t.Fatalf("the run created the draft at the repository that took the name: %d issues, want its two", n)
	}
	e.patch(t, "o", "r", store.ForgeHistoryNew)
	e.syncs(t)
	if n := issues(); n != 3 {
		t.Errorf("after \"new\": %d issues at the forge, want its two and the draft", n)
	}
}

// The identity costs one request a run, and a run whose forge does not give it
// this time neither pulls nor pushes: nothing says that the repository is the
// recorded one.
func TestForgeHistoryAsksOnceARun(t *testing.T) {
	e := newHistoryEnv(t, "histonce")
	e.pushes(t)
	asks := func() (repository, all int) {
		e.a.mu.Lock()
		defer e.a.mu.Unlock()
		return e.a.repoAsks, len(e.a.auths)
	}
	for range 3 {
		r0, a0 := asks()
		e.syncs(t)
		r1, a1 := asks()
		if r1-r0 != 1 || a1-a0 != 3 {
			t.Errorf("a run with nothing to push made %d requests, %d for the identity — want 3 (issues, comments, identity) and 1", a1-a0, r1-r0)
		}
	}
	body := "a five, edited here"
	e.edit(t, store.IssueUpdate{Content: &body})
	e.a.setRepository("") // a 404
	pages := e.a.pagesServed.Load()
	if st := syncRow(t, e.m, e.row(t)); !st.BackoffSet || st.LastError != errRepositoryUnknown.msg || e.a.pagesServed.Load() != pages || len(e.a.landed()) != 0 {
		t.Errorf("a run without the identity: %q, backoff %v, %d listings, sent %+v — want it ended before all of them",
			st.LastError, st.BackoffSet, e.a.pagesServed.Load()-pages, e.a.landed())
	}
	e.a.setRepository(repositoryA)
	e.syncs(t)
	if p := e.a.landed(); len(p) != 1 {
		t.Errorf("the next run sent %+v, want the edit", p)
	}
}

// A first sync whose forge fails to say what the repository is — down, or
// failing — records none and lists none: an identity left out for that would
// let a repository that takes the name pass as this one later.
func TestForgeHistoryOfAFirstSyncTheForgeFails(t *testing.T) {
	e := newHistoryEnv(t, "histfail")
	ctx := context.Background()
	if _, err := e.pool.Exec(ctx, `DELETE FROM context_blocks WHERE scope = $1`, e.proj.Scope); err != nil {
		t.Fatal(err)
	}
	if _, err := e.pool.Exec(ctx, `UPDATE context_projects SET sync_cursor = '{}' WHERE id = $1::uuid`, e.proj.ID); err != nil {
		t.Fatal(err)
	}
	e.a.failRepository(http.StatusBadGateway)
	pages := e.a.pagesServed.Load()
	if st := syncRow(t, e.m, e.row(t)); !st.BackoffSet || st.LastError != errRepositoryUnanswered.msg || e.a.pagesServed.Load() != pages || decodeCursor(e.row(t).SyncCursor).Repository != nil {
		t.Errorf("first sync with a failing forge: %q, backoff %v, %d listings, cursor %s — want it ended before the listing and nothing recorded",
			st.LastError, st.BackoffSet, e.a.pagesServed.Load()-pages, e.row(t).SyncCursor)
	}
	e.a.failRepository(0)
	e.syncs(t)
	e.takeName()
	e.stops(t)
}

// "new" back to a name whose repository gave no identity when the project
// synced with it, on a release that went on without: a repository created again
// under it has one, and neither its issues go onto the old blocks nor their
// edits to it.
func TestForgeHistoryNewToANameSyncedWithoutAnIdentity(t *testing.T) {
	e := newHistoryEnv(t, "histnameless")
	ctx := context.Background()
	if _, err := e.pool.Exec(ctx, `UPDATE context_projects SET sync_cursor = jsonb_set(sync_cursor, '{repository,id}', '""') WHERE id = $1::uuid`, e.proj.ID); err != nil {
		t.Fatal(err)
	}
	one, _, _ := e.blockOf(t, 1)
	five, _, _ := e.blockOf(t, 5)
	e.patch(t, "o", "other", store.ForgeHistoryNew)
	e.syncs(t)
	e.takeName()
	e.patch(t, "o", "r", store.ForgeHistoryNew)
	if _, err := e.pool.Exec(ctx, `UPDATE context_blocks SET content = 'edited here', updated_at = now() WHERE id = $1::uuid`, five); err != nil {
		t.Fatal(err)
	}
	e.pushes(t)
	e.syncs(t)
	e.wantBlock(t, 1, "", "#1 Plan", "a new one")
	for id, body := range map[string]string{one: "a one", five: "edited here"} {
		if b := getBlock(t, e.pool, e.proj.Scope, id); b == nil || b.Content != body {
			t.Errorf("a block of the first repository: %+v, want it with %q", b, body)
		}
	}
	if p := e.a.landed(); len(p) != 0 {
		t.Errorf("sent to the repository created again: %+v", p)
	}
}

// A project without a record whose stored forge no sync reads: nothing tells
// what its issues came from, so the sync after the PATCH asks, instead of
// writing the other repository's issues onto its blocks.
func TestForgeHistoryOfAProjectWithoutARecordAndAnUnreadForge(t *testing.T) {
	for name, forge := range map[string]string{
		"no owner":              `{"owner": ""}`,
		"an api_base on http":   `{"api_base": "http://ghe.example.com/api/v3"}`,
		"an unread api_base":    `{"api_base": "http://%zz"}`,
		"a key in two writings": `{"OWNER": "p"}`,
	} {
		t.Run(name, func(t *testing.T) {
			e := newHistoryEnv(t, "histunread")
			one, _, _ := e.blockOf(t, 1)
			five, _, _ := e.blockOf(t, 5)
			if _, err := e.pool.Exec(context.Background(), `UPDATE context_projects SET sync_cursor = sync_cursor - 'repository', forge = forge || $2::jsonb WHERE id = $1::uuid`, e.proj.ID, forge); err != nil {
				t.Fatal(err)
			}
			e.patch(t, "o", "other", "")
			e.stops(t)
			e.wantBlock(t, 1, one, "#1 Crane", "a one")
			e.wantBlock(t, 5, five, "#5 Quay", "a five")
			e.patch(t, "o", "r", store.ForgeHistoryKeep)
			e.syncs(t)
			e.wantBlock(t, 5, five, "#5 Quay", "a five")
			e.patch(t, "o", "other", store.ForgeHistoryNew)
			e.syncs(t)
			e.wantBlock(t, 1, "", "#1 Lathe", "b one")
			e.wantBlock(t, 5, "", "#5 Forge", "b five")
		})
	}
}

// Without a record, a cursor and no mapped issue: the listing of the other
// repository starts at its first issue, not where the old one's ended.
func TestForgeHistoryWithoutARecordAndAMappedIssueStartsAtTheFirstIssue(t *testing.T) {
	e := newHistoryEnv(t, "histnorec")
	ctx := context.Background()
	if _, err := e.pool.Exec(ctx, `DELETE FROM context_blocks WHERE scope = $1`, e.proj.Scope); err != nil {
		t.Fatal(err)
	}
	if _, err := e.pool.Exec(ctx, `UPDATE context_projects SET sync_cursor = sync_cursor - 'repository' WHERE id = $1::uuid`, e.proj.ID); err != nil {
		t.Fatal(err)
	}
	e.patch(t, "o", "other", "")
	e.syncs(t)
	e.wantBlock(t, 1, "", "#1 Lathe", "b one")
	e.wantBlock(t, 5, "", "#5 Forge", "b five")
}

// A first sync that is cut after a page it applied has recorded its
// repository: a PATCH to another one is asked about, not carried on.
func TestForgeHistoryIsRecordedBeforeTheFirstPage(t *testing.T) {
	e := newHistoryEnv(t, "histcut")
	ctx := context.Background()
	if _, err := e.pool.Exec(ctx, `UPDATE context_projects SET sync_cursor = '{}' WHERE id = $1::uuid`, e.proj.ID); err != nil {
		t.Fatal(err)
	}
	e.a.mu.Lock()
	e.a.pageSize = 1
	e.a.mu.Unlock()
	e.m.pageBound = 1
	if st := syncRow(t, e.m, e.row(t)); st.LastError != errPageBound.msg {
		t.Fatalf("the cut run: %q, want %q", st.LastError, errPageBound.msg)
	}
	e.patch(t, "o", "other", "")
	e.stops(t)
}

// A ctxd that boots beside this one closes the row of a run that goes on: the
// run is still seen, and a decision over the state it writes waits for its
// end.
func TestForgeHistoryIsNotDecidedOverARunAnotherBootClosed(t *testing.T) {
	e := newHistoryEnv(t, "histlive")
	ctx := context.Background()
	at := func(day int) time.Time { return time.Date(2026, 5, day, 0, 0, 0, 0, time.UTC) }
	e.a.mu.Lock()
	e.a.pageSize = 1
	e.a.issues = append(e.a.issues, fakeIssue{Number: 6, Title: "Six", Updated: at(1)}, fakeIssue{Number: 7, Title: "Seven", Updated: at(2)})
	e.a.mu.Unlock()
	held := make(chan struct{})
	let := sync.OnceFunc(func() { close(held) })
	t.Cleanup(let)
	e.a.holdPage(2, held)
	if _, err := e.m.StartSync(ctx, e.row(t), false); err != nil {
		t.Fatal(err)
	}
	if _, runs, err := store.NormalizeInterruptedSyncs(ctx, e.pool); err != nil || runs != 1 {
		t.Fatalf("the other process's boot closed %d runs, %v; want this one", runs, err)
	}
	forge := json.RawMessage(`{"kind":"github","owner":"o","repo":"other","api_base":"` + fakeRowAPIBase + `"}`)
	if _, _, err := store.UpdateProject(ctx, e.pool, e.proj.ID, nil, forge, store.ForgeHistoryNew); !errors.Is(err, store.ErrProjectSyncRunning) {
		t.Errorf("forge_history while the run goes on: %v, want ErrProjectSyncRunning", err)
	}
	let()
	if st := waitDone(t, e.m, e.proj.ID); st.LastError != "" {
		t.Errorf("the run: %q", st.LastError)
	}
	e.patch(t, "o", "other", store.ForgeHistoryNew)
	e.syncs(t)
	e.wantBlock(t, 1, "", "#1 Lathe", "b one")
}

// Nothing is asked where nothing is at stake: a project that has listed a
// repository and mapped none of its issues starts at the first issue of the
// other one.
func TestForgeHistoryWithoutAMappedIssueStartsAtTheFirstIssue(t *testing.T) {
	e := newHistoryEnv(t, "histnone")
	if _, err := e.pool.Exec(context.Background(), `DELETE FROM context_blocks WHERE scope = $1`, e.proj.Scope); err != nil {
		t.Fatal(err)
	}
	e.patch(t, "o", "other", "")
	e.syncs(t)
	e.wantBlock(t, 1, "", "#1 Lathe", "b one")
	e.wantBlock(t, 5, "", "#5 Forge", "b five")
}

// A decision over the state a running sync writes is refused, and changes
// nothing.
func TestForgeHistoryIsNotDecidedWhileASyncRuns(t *testing.T) {
	e := newHistoryEnv(t, "histrun")
	ctx := context.Background()
	run, err := store.StartSyncRun(ctx, e.pool, e.proj.ID)
	if err != nil {
		t.Fatal(err)
	}
	before := e.row(t)
	forge := json.RawMessage(`{"kind":"github","owner":"o","repo":"other","api_base":"` + fakeRowAPIBase + `"}`)
	for _, h := range []store.ForgeHistory{store.ForgeHistoryNew, store.ForgeHistoryKeep} {
		if _, _, err := store.UpdateProject(ctx, e.pool, e.proj.ID, nil, forge, h); !errors.Is(err, store.ErrProjectSyncRunning) {
			t.Errorf("forge_history %q while a sync runs: %v, want ErrProjectSyncRunning", h, err)
		}
	}
	if now := e.row(t); string(now.SyncCursor) != string(before.SyncCursor) || !store.SameForgeTarget(now.Forge, before.Forge) {
		t.Errorf("the refused PATCH wrote: cursor %s, forge %s", now.SyncCursor, now.Forge)
	}
	if err := store.FinishSyncRun(ctx, e.pool, run.ID, "done", "", nil); err != nil {
		t.Fatal(err)
	}
	e.patch(t, "o", "other", store.ForgeHistoryNew)
}

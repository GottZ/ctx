//go:build integration

// A new issue or comment the forge does not take ends no push but its own
// (issue #509): what is new stands ahead of every edit in the listing.
//
//	go test -tags=integration ./internal/forge/ -run 'CreateTheForge|CommentOnAnIssue|CreateRefusedForAll' -count=1 -v
package forge

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/store"
)

func TestPushGoesOnBehindACreateTheForgeRefuses(t *testing.T) {
	for _, tc := range []struct {
		name, entity string
		status       int
		comment      bool
	}{
		{"a new issue, 422", "issues", http.StatusUnprocessableEntity, false},
		{"a new issue, 400", "issues", http.StatusBadRequest, false},
		{"a new issue, 413", "issues", http.StatusRequestEntityTooLarge, false},
		{"a new comment, 422", "issues/6/comments", http.StatusUnprocessableEntity, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, m := notTakenEnv(t, "pcr")
			var id, what string
			if tc.comment {
				_, _, six, _ := readMapping(t, e.pool, e.proj.ID, entityKindIssue, 6)
				id = seedLocalComment(t, e.pool, e.proj, six, "#6.cL1", "a new one")
				what = "the new comment of block " + id
			} else {
				id = seedLocalIssue(t, e.pool, e.proj, 1, "Kettle", "a new one")
				what = "the new issue of block " + id
			}
			e.gh.refuse(tc.entity, tc.status)
			st, err := e.i509RunOn(m)
			if err == nil || st.Aborted || st.BackoffSet || st.Pushed != 4 || st.PushFailed != 1 || !strings.Contains(st.LastError, "the first: "+what+";") {
				t.Errorf("the run: %+v %v, want the four edits pushed, %s not taken, no backoff", st, err, what)
			}
			if on := e.gh.comment(t, 78).Body; on != "edited here" {
				t.Errorf("HELD UP: the forge holds %q behind it", on)
			}
			// It is tried again, and a draft whose block is archived is not.
			if st, err := e.i509RunOn(m); err == nil || st.Pushed != 0 || st.PushFailed != 1 {
				t.Errorf("the next run: %+v %v, want it tried again", st, err)
			}
			if tc.status == http.StatusBadRequest {
				if _, err := store.DeleteBlock(context.Background(), e.pool, id, []string{e.proj.Scope}); err != nil {
					t.Fatal(err)
				}
				if st, err := e.i509RunOn(m); err != nil || st.PushFailed != 0 {
					t.Errorf("the run once its block is archived: %+v %v", st, err)
				}
				return
			}
			e.gh.refuse(tc.entity, 0)
			if st, err := e.i509RunOn(m); err != nil || st.Pushed != 1 {
				t.Errorf("the run once the forge takes it: %+v %v", st, err)
			}
			if n, _, _ := mapByBlock(t, e.pool, id); n == 0 {
				t.Error("it is still a draft")
			}
		})
	}
}

// New comments on an issue the repository no longer holds wait behind the gate of
// that issue: the first asks for it, the others are not sent. The issue has no
// edit of its own, so nothing else found out.
func TestPushGoesOnBehindANewCommentOnAnIssueThatIsGone(t *testing.T) {
	for name, movedTo := range map[string]string{"deleted": "", "transferred": "/repos/o/elsewhere/issues/1"} {
		t.Run(name, func(t *testing.T) {
			e, m := notTakenEnv(t, "pcc")
			if st, err := e.i509RunOn(m); err != nil || st.Pushed != 4 {
				t.Fatalf("the edits: %+v %v", st, err)
			}
			_, _, five, _ := readMapping(t, e.pool, e.proj.ID, entityKindIssue, 5)
			first := seedLocalComment(t, e.pool, e.proj, five, "#5.cL1", "new one")
			seedLocalComment(t, e.pool, e.proj, five, "#5.cL2", "new two")
			_, _, on, _ := readMapping(t, e.pool, e.proj.ID, entityKindComment, 78)
			local := "edited again"
			if _, _, err := store.UpdateBlock(context.Background(), e.pool, on, store.UpdateBlockData{Content: &local}, []string{e.proj.Scope}); err != nil {
				t.Fatal(err)
			}
			gone := e.gh.issue(t, 5)
			e.gh.remove(t, 5, movedTo)
			e.gh.removeComment(77)
			st, err := e.i509RunOn(m)
			if err == nil || st.Aborted || st.BackoffSet || st.Pushed != 1 || st.PushFailed != 1 || !strings.Contains(st.LastError, "the first: the new comment of block ") {
				t.Errorf("the run: %+v %v, want the edit behind them pushed and one not taken", st, err)
			}
			if got := e.gh.comment(t, 78).Body; got != local {
				t.Errorf("HELD UP: the forge holds %q behind them", got)
			}
			if n := e.gatedCount(t); n != 1 {
				t.Errorf("%d gated, want the issue", n)
			}
			var refused bool
			if err := e.pool.QueryRow(context.Background(), `SELECT metadata ? 'push_refused' FROM context_project_sync_map WHERE block_id = $1::uuid`, first).Scan(&refused); err != nil || refused {
				t.Errorf("the comment that waits for its issue is noted as refused: %v %v", refused, err)
			}
			asked := len(e.gh.auths)
			if st, err := e.i509RunOn(m); err == nil || st.PushWaiting != 2 || st.PushFailed != 0 || st.Pushed != 0 || len(e.gh.auths) > asked+3 {
				t.Errorf("the next run: %+v %v with %d requests, want nothing sent and two comments named", st, err, len(e.gh.auths)-asked)
			}
			// The issue is back: the pull that lists it opens the gate, and both go.
			e.gh.addIssue(gone)
			e.gh.edit(t, 5, func(*fakeIssue) {})
			if st, err := e.i509RunOn(m); err != nil || st.Pushed != 2 || len(e.gh.posted("new one")) != 1 || len(e.gh.posted("new two")) != 1 {
				t.Errorf("the run with the issue back: %+v %v", st, err)
			}
			if n, _, _ := mapByBlock(t, e.pool, first); n == 0 {
				t.Error("the comment is still a draft")
			}
		})
	}
}

// A create refused for the token or the repository ends the push as before and
// takes no issue for deleted.
func TestPushEndsAtACreateRefusedForAll(t *testing.T) {
	for _, tc := range []struct {
		name, entity string
		status       int
		do           func(e i491Env)
	}{
		{"a comment on an issue the token may only read", "issues/5/comments", http.StatusNotFound, nil},
		{"a comment the token may not write", "issues/5/comments", http.StatusForbidden, nil},
		{"an issue the token may not write", "issues", http.StatusForbidden, nil},
		{"an issue where the repository has none", "issues", http.StatusGone, nil},
		{"a comment in another repository", "", 0, func(e i491Env) { e.gh.setRepository(repositoryB) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, m := notTakenEnv(t, "pca")
			if st, err := e.i509RunOn(m); err != nil || st.Pushed != 4 {
				t.Fatalf("the edits: %+v %v", st, err)
			}
			_, _, five, _ := readMapping(t, e.pool, e.proj.ID, entityKindIssue, 5)
			if tc.entity == "issues" {
				seedLocalIssue(t, e.pool, e.proj, 1, "Kettle", "a new one")
			} else {
				seedLocalComment(t, e.pool, e.proj, five, "#5.cL1", "a new one")
			}
			e.gh.refuse(tc.entity, tc.status)
			if tc.do != nil {
				// After the pass asked which repository it is, between that and the POST.
				inner := m.newForge
				m.newForge = func(token string) Forge {
					return beforeComment{inner(token), func() { e.gh.remove(t, 5, ""); tc.do(e) }}
				}
			}
			st, err := e.i509RunOn(m)
			if err == nil || !st.Aborted || st.PushFailed != 0 || st.Pushed != 0 || e.gatedCount(t) != 0 {
				t.Errorf("the run: %+v %v, %d gated, want it ended with nothing gated", st, err, e.gatedCount(t))
			}
			if n := len(e.gh.posted("a new one")); n != 0 {
				t.Errorf("%d comments were sent", n)
			}
		})
	}
}

// beforeComment runs before between a push's question about its repository and
// the POST of a comment.
type beforeComment struct {
	Forge
	before func()
}

func (f beforeComment) CreateComment(ctx context.Context, repo RepoRef, issue int64, body string) (int64, *time.Time, error) {
	f.before()
	return f.Forge.CreateComment(ctx, repo, issue, body)
}

// A write the forge redirects into another repository of its origin is not sent
// there (issue #509): the issue was transferred, and goes behind the gate as one
// GitHub answers for with 301.
func TestAPushFollowsNoRedirectIntoAnotherRepository(t *testing.T) {
	for _, code := range []int{http.StatusMovedPermanently, http.StatusTemporaryRedirect, http.StatusPermanentRedirect} {
		t.Run(http.StatusText(code), func(t *testing.T) {
			e, m := notTakenEnv(t, "prr")
			_, _, five, _ := readMapping(t, e.pool, e.proj.ID, entityKindIssue, 5)
			seedLocalComment(t, e.pool, e.proj, five, "#5.cL1", "a new one")
			e.gh.remove(t, 5, "/repos/o/elsewhere/issues/1")
			e.gh.removeComment(77)
			e.gh.setMovedStatus(code)
			if st, err := e.i509RunOn(m); err == nil || st.Aborted || st.Pushed != 2 || st.PushFailed != 2 || e.gatedCount(t) != 2 {
				t.Errorf("the run: %+v %v, %d gated, want the issue and its old comment gated and the others pushed", st, err, e.gatedCount(t))
			}
			if got := e.gh.elsewhereWrites(); len(got) != 0 {
				t.Errorf("SENT TO ANOTHER REPOSITORY: %v", got)
			}
		})
	}
}

//go:build integration

// An issue or a comment the forge does not take ends no push but its own (issue
// #509).
//
//	go test -tags=integration ./internal/forge/ -run 'TestPushGoesOn|TestPushEnds|TestAPushOfAnotherRepository' -count=1 -v
package forge

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/GottZ/ctx/internal/store"
)

// notTakenEnv is a project whose issues 5 and 6 and their comments 77 and 78
// each have a local edit, with a manager that pushes.
func notTakenEnv(t *testing.T, slug string) (i491Env, *SyncManager) {
	t.Helper()
	if testing.Short() {
		t.Skip("integration test")
	}
	e := i491Setup(t, slug, "", fakeIssue{Title: "Crane", Body: "five"})
	e.gh.addIssue(fakeIssue{Number: 6, Title: "Quay", Body: "six"})
	e.gh.addComment(77, 5, "on five")
	e.gh.addComment(78, 6, "on six")
	m := e.i509Mgr(e.pool)
	e.i474Token(t, m)
	m.SetPush(NewPusher(e.pool, e.reg.SnapshotForTenant).PushProject)
	if st, err := e.i509RunOn(m); err != nil {
		t.Fatalf("the first run: %+v %v", st, err)
	}
	for _, ent := range []struct {
		kind string
		n    int64
	}{{"issue", 5}, {"issue", 6}, {"comment", 77}, {"comment", 78}} {
		_, _, id, _ := readMapping(t, e.pool, e.proj.ID, ent.kind, ent.n)
		local := "edited here"
		if _, _, err := store.UpdateBlock(context.Background(), e.pool, id, store.UpdateBlockData{Content: &local}, []string{e.proj.Scope}); err != nil {
			t.Fatal(err)
		}
	}
	return e, m
}

func (e i491Env) gatedCount(t *testing.T) int {
	t.Helper()
	n, err := store.GatedCount(context.Background(), e.pool, e.proj.ID, e.proj.Scope)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func TestPushGoesOnBehindAnEntityTheForgeDoesNotTake(t *testing.T) {
	for _, tc := range []struct {
		name, first string
		pushed      int // of the four edits
		failed      int
		gated       int // of failed, those not sent again
		do          func(t *testing.T, e i491Env)
	}{
		{"a deleted issue with its comment", "issue #5", 2, 2, 2, func(t *testing.T, e i491Env) { e.gh.remove(t, 5, ""); e.gh.removeComment(77) }},
		{"a transferred issue with its comment", "issue #5", 2, 2, 2, func(t *testing.T, e i491Env) {
			e.gh.remove(t, 5, "/repos/o/elsewhere/issues/1")
			e.gh.removeComment(77)
		}},
		{"a deleted comment", "comment 77", 3, 1, 1, func(_ *testing.T, e i491Env) { e.gh.removeComment(77) }},
		{"an issue the forge refuses", "issue #5", 3, 1, 0, func(_ *testing.T, e i491Env) { e.gh.refuse("issues/5", http.StatusUnprocessableEntity) }},
		{"a comment too large for the forge", "comment 77", 3, 1, 0, func(_ *testing.T, e i491Env) {
			e.gh.refuse("issues/comments/77", http.StatusRequestEntityTooLarge)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, m := notTakenEnv(t, "pnt")
			tc.do(t, e)
			st, err := e.i509RunOn(m)
			if err == nil || st.Aborted || st.BackoffSet || st.Pushed != tc.pushed || st.PushFailed != tc.failed || !strings.Contains(st.LastError, "the first: "+tc.first+";") {
				t.Errorf("the run: %+v %v, want %d pushed, %d not taken, the first %s, and no backoff", st, err, tc.pushed, tc.failed, tc.first)
			}
			if six, on := e.gh.issue(t, 6).Body, e.gh.comment(t, 78).Body; six != "edited here" || on != "edited here" {
				t.Errorf("HELD UP: the forge holds %q and %q behind it", six, on)
			}
			if got := e.gatedCount(t); got != tc.gated {
				t.Errorf("%d gated, want %d", got, tc.gated)
			}
			// What is gone is not sent again, what was refused is.
			asked := len(e.gh.auths)
			st, err = e.i509RunOn(m)
			if again := tc.failed - tc.gated; st.Pushed != 0 || st.PushFailed != again || (err == nil) != (again == 0) {
				t.Errorf("the next run: %+v %v, want %d tried again (%d requests)", st, err, again, len(e.gh.auths)-asked)
			}
			if tc.gated > 0 {
				return
			}
			e.gh.refuse("issues/5", 0)
			e.gh.refuse("issues/comments/77", 0)
			if st, err := e.i509RunOn(m); err != nil || st.Pushed != 1 || st.PushFailed != 0 {
				t.Errorf("the run once the forge takes it: %+v %v", st, err)
			}
		})
	}
}

// What a forge gives back is pushed again: the pull that lists it opens the gate.
func TestPushGoesOnWithAnEntityThatCameBack(t *testing.T) {
	e, m := notTakenEnv(t, "pcb")
	five := e.gh.issue(t, 5)
	e.gh.remove(t, 5, "")
	if st, err := e.i509RunOn(m); err == nil || st.PushFailed != 1 || e.gatedCount(t) != 1 {
		t.Fatalf("the run without it: %+v %v", st, err)
	}
	e.gh.addIssue(five)
	e.gh.edit(t, 5, func(*fakeIssue) {})
	if st, err := e.i509RunOn(m); err != nil || st.Pushed != 1 || e.gh.issue(t, 5).Body != "edited here" || e.gatedCount(t) != 0 {
		t.Errorf("the run with it back: %+v %v, the forge holds %q", st, err, e.gh.issue(t, 5).Body)
	}

	// Back as it was, no listing names it: the local version is kept by hand.
	e.edit(t, store.IssueUpdate{Content: str("edited again")})
	five = e.gh.issue(t, 5)
	e.gh.edit(t, 6, func(it *fakeIssue) { it.Body = "newer than five" })
	e.gh.remove(t, 5, "")
	if st, err := e.i509RunOn(m); err == nil || st.PushFailed != 1 {
		t.Fatalf("the run without it: %+v %v", st, err)
	}
	e.gh.addIssue(five)
	if r := e.resolve(t, ResolveLocal); !r.Changed || r.Basis != "gate" {
		t.Fatalf("keeping the local version: %+v", r)
	}
	if st, err := e.i509RunOn(m); err != nil || st.Pushed != 1 || e.gh.issue(t, 5).Body != "edited again" {
		t.Errorf("the run after it: %+v %v, the forge holds %q", st, err, e.gh.issue(t, 5).Body)
	}
}

// The entity comes back between the forge's answer and the gate, and another
// instance's pull takes it in: the gate stays open, for no pull would open it.
func TestPushGoesOnAndGatesNothingAPullTookInMeanwhile(t *testing.T) {
	e, m := notTakenEnv(t, "pgm")
	five := e.gh.issue(t, 5)
	e.gh.remove(t, 5, "")
	other := e.otherInstance(t)
	e.gh.afterLook = func() {
		e.gh.addIssue(five)
		e.gh.edit(t, 5, func(*fakeIssue) {})
		if r, err := e.applier(other).ApplyIssues(context.Background(), e.proj, e.fetch(t)); err != nil || r.Conflicts != 0 {
			t.Errorf("the other instance's pull: %+v %v", r, err)
		}
	}
	if st, err := e.i509RunOn(m); err == nil || st.PushFailed != 1 || e.gatedCount(t) != 0 {
		t.Errorf("the run: %+v %v, %d gated, want the mapping left alone", st, err, e.gatedCount(t))
	}
	if st, err := e.i509RunOn(m); err != nil || st.Pushed != 1 || e.gh.issue(t, 5).Body != "edited here" {
		t.Errorf("the run after it: %+v %v, the forge holds %q", st, err, e.gh.issue(t, 5).Body)
	}
}

// A refusal that is not about the entity ends the push as before, and nothing
// goes behind the gate: the token may not write, the repository's issues are
// switched off, or the forge failed. Only the last is one to back off from: the
// webhook inbox waits for a backoff, and the pull does not depend on the token's
// right to write.
func TestPushEndsAtARefusalOfTheWholeRepository(t *testing.T) {
	for _, tc := range []struct {
		name    string
		backoff bool
		do      func(t *testing.T, e i491Env)
	}{
		{"404 for an issue the token may read", false, func(_ *testing.T, e i491Env) { e.gh.refuse("issues/5", http.StatusNotFound) }},
		{"403", false, func(_ *testing.T, e i491Env) { e.gh.refuse("issues/5", http.StatusForbidden) }},
		// #509: a secondary limit without a header was read as the token's.
		{"403 of a secondary limit", true, func(_ *testing.T, e i491Env) {
			e.gh.refuseWith("issues/5", http.StatusForbidden, `{"message":"You have exceeded a secondary rate limit. Please wait a few minutes before you try again."}`)
		}},
		{"issues switched off", false, func(t *testing.T, e i491Env) {
			e.gh.setRepository(strings.Replace(repositoryA, "{", `{"has_issues":false,`, 1))
			e.gh.remove(t, 5, "")
		}},
		{"502", true, func(_ *testing.T, e i491Env) { e.gh.refuse("issues/5", http.StatusBadGateway) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, m := notTakenEnv(t, "pnr")
			tc.do(t, e)
			for range 2 {
				st, err := e.i509RunOn(m)
				n, until, _ := e.i474Backoff(t)
				if err == nil || !st.Aborted || st.BackoffSet != tc.backoff || (until != nil) != tc.backoff || (n > 0) != tc.backoff || st.Pushed != 0 || st.PushFailed != 0 || e.gatedCount(t) != 0 {
					t.Errorf("the run: %+v %v, %d gated, backoff_n %d until %v; want it ended at the first, with a backoff: %v", st, err, e.gatedCount(t), n, until, tc.backoff)
				}
			}
		})
	}
}

// The repository goes, or another takes its name, while the run pulls: the push
// asks again before its first write, sends nothing and takes no entity for
// deleted.
func TestAPushOfAnotherRepositorySendsAndGatesNothing(t *testing.T) {
	for name, now := range map[string]string{"gone": "", "another one": repositoryB} {
		t.Run(name, func(t *testing.T) {
			e, m := notTakenEnv(t, "pna")
			e.gh.setCommentPages(100)
			asks := e.gh.repoAsks
			e.gh.seam(func() { t.Error("a PATCH was sent before the question") }, nil)
			e.gh.commentHold = func(int) { // the last listing of the pull
				if now == "" {
					e.gh.remove(t, 5, "")
				}
				e.gh.setRepository(now)
			}
			st, err := e.i509RunOn(m)
			if err == nil || !st.BackoffSet || st.PushFailed != 0 || e.gatedCount(t) != 0 || e.gh.repoAsks != asks+2 {
				t.Errorf("the run: %+v %v, %d gated, %d questions, want it ended at the second question", st, err, e.gatedCount(t), e.gh.repoAsks-asks)
			}
			if sent := e.gh.landed(); st.Pushed != 0 || len(sent) != 0 || e.gh.comment(t, 78).Body != "on six" {
				t.Errorf("SENT TO ANOTHER REPOSITORY: %d counted, %+v", st.Pushed, sent)
			}
		})
	}
}

// Another repository takes the name after the push asked: where it has no such
// issue, none is taken for deleted.
func TestAPushGatesNothingInAnotherRepository(t *testing.T) {
	e, m := notTakenEnv(t, "pnb")
	e.gh.seam(func() {
		e.gh.setRepository(repositoryB)
		e.gh.remove(t, 5, "")
	}, nil)
	if st, err := e.i509RunOn(m); err == nil || st.LastError != errOtherRepository.msg || st.Pushed != 0 || e.gatedCount(t) != 0 {
		t.Errorf("the run: %+v %v, %d gated, want it ended", st, err, e.gatedCount(t))
	}
}

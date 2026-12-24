//go:build integration

// A create whose answer is lost is made once, and has one block (issue #839).
//
//	go test -tags=integration ./internal/forge/ -run 'LostCreate|NeverArrived|OtherInstanceLists' -count=1 -v
package forge

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/store"
)

// lostEnv is a project that is in sync with #5, and its production sync.
func lostEnv(t *testing.T, slug string) (i491Env, *SyncManager) {
	t.Helper()
	if testing.Short() {
		t.Skip("integration test")
	}
	e := i491Setup(t, slug, "", fakeIssue{Title: "Crane", Body: "five", Created: time.Date(2025, 12, 1, 0, 0, 0, 0, time.UTC)})
	e.gh.account = 17
	return e, e.syncOn(t, e.pool)
}

// syncOn is the production sync of a ctxd instance on pool, after its first run.
func (e i491Env) syncOn(t *testing.T, pool *pgxpool.Pool) *SyncManager {
	t.Helper()
	m := e.i509Mgr(pool)
	e.i474Token(t, m)
	m.SetPush(NewPusher(pool, e.reg.SnapshotForTenant).PushProject)
	if st, err := e.i509RunOn(m); err != nil {
		t.Fatalf("the first run: %+v %v", st, err)
	}
	return m
}

var bothKinds = []string{entityKindIssue, entityKindComment}

// draft is a new issue, or a new comment on #5.
func (e i491Env) draft(t *testing.T, kind string) string {
	t.Helper()
	if kind == entityKindIssue {
		return seedLocalIssue(t, e.pool, e.proj, 1, "Kettle", "draft body")
	}
	return seedLocalComment(t, e.pool, e.proj, e.id(t), "#5.cL1", "draft body")
}

// copies is how often the draft is at the forge.
func (e i491Env) copies() int { return e.gh.titled("Kettle") + len(e.gh.posted("draft body")) }

// once checks that the draft of block id is at the forge once, under the number its
// one block is mapped to, and that nothing is left to be found out about it.
func (e i491Env) once(t *testing.T, id string) int64 {
	t.Helper()
	ctx := context.Background()
	if n := e.copies(); n != 1 {
		t.Errorf("%d COPIES of the draft at the forge", n)
	}
	var blocks, waiting int
	if err := e.pool.QueryRow(ctx, `SELECT count(*) FROM context_blocks WHERE scope = $1 AND NOT is_archived AND content LIKE '%draft body%'`, e.proj.Scope).Scan(&blocks); err != nil {
		t.Fatal(err)
	}
	if blocks != 1 {
		t.Errorf("%d BLOCKS of one entity", blocks)
	}
	if err := e.pool.QueryRow(ctx, `SELECT count(*) FROM context_project_sync_map WHERE metadata ? 'creating'`).Scan(&waiting); err != nil {
		t.Fatal(err)
	}
	if waiting != 0 {
		t.Errorf("%d drafts still wait for an answer", waiting)
	}
	n, _, conflict := mapByBlock(t, e.pool, id)
	if n == 0 || conflict {
		t.Errorf("the draft is mapped to %d (conflict %v)", n, conflict)
	}
	return n
}

// waited makes the create of every draft that waits for an answer an old one.
func (e i491Env) waited(t *testing.T) {
	t.Helper()
	if _, err := e.pool.Exec(context.Background(), `
		UPDATE context_project_sync_map SET metadata = jsonb_set(metadata, '{creating,at}', to_jsonb(now() - interval '1 hour'))
		 WHERE metadata ? 'creating'`); err != nil {
		t.Fatal(err)
	}
}

func TestALostCreateIsMadeOnce(t *testing.T) {
	for _, tc := range []struct {
		name string
		how  loss
	}{
		{"502", loss502},
		{"the connection ends", lossCut},
		{"no answer", lossSilence},
		{"half an answer", lossHalf},
	} {
		for _, kind := range bothKinds {
			for _, finder := range []string{"this instance", "another instance", "a push alone"} {
				t.Run(tc.name+", "+kind+", "+finder, func(t *testing.T) {
					e, m := lostEnv(t, "pcl")
					next := m
					if finder == "another instance" {
						next = e.syncOn(t, e.otherInstance(t))
					}
					id := e.draft(t, kind)
					if tc.how == lossSilence {
						e.gh.http.Timeout = 300 * time.Millisecond
					}
					e.gh.loseCreate(tc.how)
					st, err := e.i509RunOn(m)
					if err == nil || st.Pushed != 0 || e.copies() != 1 {
						t.Fatalf("the run whose answer is lost: %+v %v, %d at the forge", st, err, e.copies())
					}
					e.gh.http.Timeout = 0
					if finder == "a push alone" { // the listing the pull read did not carry it yet
						e.waited(t)
						if res := e.pushOn(t, e.pool); res.Pushed != 0 {
							t.Errorf("SENT AGAIN: %+v", res)
						}
					}
					for run := range 3 {
						if st, err := e.i509RunOn(next); err != nil || st.Pushed != 0 {
							t.Errorf("run %d after it: %+v %v", run+1, st, err)
						}
					}
					n := e.once(t, id)
					if kind == entityKindIssue && blockTitle(t, e.pool, id) != "#6 Kettle" {
						t.Errorf("#%d has the title %q", n, blockTitle(t, e.pool, id))
					}
					// It is one entity: an edit of either side reaches the other.
					body := "edited, was draft body"
					if _, _, err := store.UpdateBlock(context.Background(), e.pool, id, store.UpdateBlockData{Content: &body}, []string{e.proj.Scope}); err != nil {
						t.Fatal(err)
					}
					if st, err := e.i509RunOn(next); err != nil || st.Pushed != 1 {
						t.Errorf("the push of an edit: %+v %v", st, err)
					}
				})
			}
		}
	}
}

// A create the forge never carried out is sent again, once it can no longer be on
// its way, and then once.
func TestACreateThatNeverArrivedIsMadeOnce(t *testing.T) {
	for _, kind := range bothKinds {
		t.Run(kind, func(t *testing.T) {
			e, m := lostEnv(t, "pcn")
			id := e.draft(t, kind)
			e.gh.loseCreate(lossBefore)
			if st, err := e.i509RunOn(m); err == nil || e.copies() != 0 {
				t.Fatalf("the run whose create fails: %+v %v", st, err)
			}
			if st, err := e.i509RunOn(m); err != nil || st.PushSkipped != 1 || e.copies() != 0 {
				t.Errorf("a run while it can still arrive: %+v %v, %d at the forge", st, err, e.copies())
			}
			e.waited(t)
			if st, err := e.i509RunOn(m); err != nil || st.Pushed != 1 {
				t.Errorf("the run after it: %+v %v", st, err)
			}
			if st, err := e.i509RunOn(m); err != nil || st.Pushed != 0 {
				t.Errorf("the next one: %+v %v", st, err)
			}
			e.once(t, id)
		})
	}
}

// Another instance syncs between the landing of a create and the record of its
// number: it lists the entity and knows whose it is. What it pulls over it since, the
// record that comes last leaves alone.
func TestAnotherInstanceListsANewEntityBeforeItsNumber(t *testing.T) {
	for _, kind := range bothKinds {
		for _, edited := range []bool{false, true} {
			t.Run(map[bool]string{false: kind, true: kind + ", edited there"}[edited], func(t *testing.T) {
				e, m := lostEnv(t, "pco")
				other := e.syncOn(t, e.otherInstance(t))
				id := e.draft(t, kind)
				edit := func() {
					if kind == entityKindIssue {
						e.gh.edit(t, 6, func(it *fakeIssue) { it.Body = "said there: " + it.Body })
					} else {
						e.gh.editComment(t, 900, "said there: "+e.gh.comment(t, 900).Body)
					}
				}
				m.newForge = func(string) Forge {
					return afterCreate{e.gh.syncClient(), func() {
						if edited {
							edit()
						}
						if st, err := e.i509RunOn(other); err != nil || st.Pushed != 0 {
							t.Errorf("the other instance's run: %+v %v", st, err)
						}
					}}
				}
				if st, err := e.i509RunOn(m); err != nil || st.Pushed != 1 {
					t.Errorf("the run that creates: %+v %v", st, err)
				}
				for range 2 {
					if st, err := e.i509RunOn(other); err != nil || st.Pushed != 0 || st.Conflicts != 0 {
						t.Errorf("a run after it: %+v %v", st, err)
					}
				}
				var body string
				if err := e.pool.QueryRow(context.Background(), `SELECT content FROM context_blocks WHERE id = $1::uuid`, id).Scan(&body); err != nil {
					t.Fatal(err)
				}
				want := map[bool]string{false: "draft body", true: "said there: draft body"}[edited]
				if body != want {
					t.Errorf("the block holds %q, want %q", body, want)
				}
				if edited && kind == entityKindComment {
					if n := e.gh.posted(want); len(n) != 1 {
						t.Errorf("the forge holds %d of the edited comment", len(n))
					}
					return
				}
				e.once(t, id)
			})
		}
	}
}

// What somebody does to the entity before its number is known is an edit of the
// draft's entity like any other, and the block's own edits since are not lost.
func TestALostCreateThatIsEditedIsStillTheDrafts(t *testing.T) {
	for _, tc := range []struct {
		name             string
		there, here      bool
		body, title      string
		conflict, pushed bool
	}{
		{name: "there", there: true, body: "draft body", title: "#6 Kettle, renamed"},
		{name: "here", here: true, body: "draft body, more", title: "#6 Kettle", pushed: true},
		{name: "both", there: true, here: true, body: "draft body, more", title: "#6 Kettle", conflict: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, m := lostEnv(t, "pce")
			id := e.draft(t, entityKindIssue)
			e.gh.loseCreate(loss502)
			if _, err := e.i509RunOn(m); err == nil {
				t.Fatal("no answer was lost")
			}
			if tc.there {
				e.gh.edit(t, 6, func(it *fakeIssue) { it.Title, it.State = "Kettle, renamed", "closed" })
			}
			if tc.here {
				if _, _, err := store.UpdateBlock(context.Background(), e.pool, id, store.UpdateBlockData{Content: &tc.body}, []string{e.proj.Scope}); err != nil {
					t.Fatal(err)
				}
			}
			st, err := e.i509RunOn(m)
			if err != nil || (st.Conflicts == 1) != tc.conflict || (st.Pushed == 1) != tc.pushed {
				t.Errorf("the run after it: %+v %v", st, err)
			}
			b := e.issueBlock(t, 6)
			if b.ID != id || b.Title != tc.title || b.Content != tc.body {
				t.Errorf("#6 is block %s (the draft is %s): %q, %q", b.ID, id, b.Title, b.Content)
			}
			if n := e.gh.titled("Kettle") + e.gh.titled("Kettle, renamed"); n != 1 {
				t.Errorf("%d COPIES at the forge", n)
			}
		})
	}
}

// Somebody copies the text of the entity, the mark with it, and the copy is listed
// first: it is not the draft's.
func TestACopyOfALostCreateIsNotTheDrafts(t *testing.T) {
	for _, kind := range bothKinds {
		t.Run(kind, func(t *testing.T) {
			e, m := lostEnv(t, "pcc")
			e.gh.pageSize = 1
			e.gh.setCommentPages(1)
			id := e.draft(t, kind)
			e.gh.loseCreate(loss502)
			if _, err := e.i509RunOn(m); err == nil {
				t.Fatal("no answer was lost")
			}
			var own int64
			if kind == entityKindIssue {
				own = 6
				e.gh.addIssue(fakeIssue{Number: 7, Title: "a copy", Body: e.gh.issue(t, 6).Body, Updated: e.gh.issue(t, 6).Updated.Add(time.Second)})
				e.gh.edit(t, 6, func(it *fakeIssue) { it.Labels = []string{"seen"} })
			} else {
				own = 900
				e.gh.addComment(901, 5, e.gh.comment(t, 900).Body)
				e.gh.editComment(t, 900, e.gh.comment(t, 900).Body)
			}
			if st, err := e.i509RunOn(m); err != nil || st.Pushed != 0 {
				t.Errorf("the run after it: %+v %v", st, err)
			}
			if n, _, _ := mapByBlock(t, e.pool, id); n != own {
				t.Errorf("SOMEBODY ELSE'S: the draft is %s %d, not %d", kind, n, own)
			}
			if _, _, copied, _ := readMapping(t, e.pool, e.proj.ID, kind, own+1); copied == id {
				t.Errorf("the copy is the draft's block %q", id)
			}
		})
	}
}

// A copy on another issue is not the comment, also where no listing carries that
// one any more.
func TestACopyOnAnotherIssueIsNotTheDraftsComment(t *testing.T) {
	e, m := lostEnv(t, "pca")
	e.gh.addIssue(fakeIssue{Number: 6, Title: "Quay", Body: "six"})
	id := e.draft(t, entityKindComment)
	e.gh.loseCreate(loss502)
	if _, err := e.i509RunOn(m); err == nil {
		t.Fatal("no answer was lost")
	}
	e.gh.addComment(901, 6, e.gh.comment(t, 900).Body)
	e.gh.removeComment(900)
	e.waited(t)
	if st, err := e.i509RunOn(m); err != nil || st.Pushed != 1 {
		t.Errorf("the run after it: %+v %v, want the comment made again", st, err)
	}
	if n, _, _ := mapByBlock(t, e.pool, id); e.gh.comment(t, n).Issue != 5 {
		t.Errorf("the draft on #5 is comment %d on #%d", n, e.gh.comment(t, n).Issue)
	}
}

// The entity of a lost create cannot be read: its number can, and that is all it
// takes. The block of an archived draft does not come back.
func TestALostCreateIsFoundWhateverIsWrongWithIt(t *testing.T) {
	for _, kind := range bothKinds {
		t.Run(kind+", unreadable", func(t *testing.T) {
			e, m := lostEnv(t, "pcu")
			id := e.draft(t, kind)
			e.gh.loseCreate(loss502)
			if _, err := e.i509RunOn(m); err == nil {
				t.Fatal("no answer was lost")
			}
			e.gh.setEntry(func(it map[string]any) {
				if body, _ := it["body"].(string); strings.Contains(body, "draft body") {
					it["updated_at"] = 7
				}
			})
			e.waited(t)
			for range 2 {
				if st, err := e.i509RunOn(m); err == nil || st.PullFailed != 1 || st.Pushed != 0 {
					t.Errorf("a run while it is unreadable: %+v %v", st, err)
				}
			}
			e.gh.setEntry(nil)
			if st, err := e.i509RunOn(m); err != nil || st.Pushed != 0 {
				t.Errorf("the run once it is not: %+v %v", st, err)
			}
			e.once(t, id)
		})
		t.Run(kind+", archived", func(t *testing.T) {
			e, m := lostEnv(t, "pcv")
			id := e.draft(t, kind)
			e.gh.loseCreate(loss502)
			if _, err := e.i509RunOn(m); err == nil {
				t.Fatal("no answer was lost")
			}
			if _, err := store.DeleteBlock(context.Background(), e.pool, id, []string{e.proj.Scope}); err != nil {
				t.Fatal(err)
			}
			if st, err := e.i509RunOn(m); err != nil || st.Applied != 0 || st.Pushed != 0 {
				t.Errorf("the run after it: %+v %v", st, err)
			}
			if n, _, _ := mapByBlock(t, e.pool, id); n == 0 {
				t.Error("the archived block is still a draft")
			}
		})
	}
}

// A draft the forge refuses waits for nothing, and one of another project is not
// what a mark says.
func TestARefusedCreateLeavesNoMark(t *testing.T) {
	for _, status := range []int{http.StatusUnprocessableEntity, http.StatusForbidden, http.StatusNotFound, http.StatusTooManyRequests} {
		e, m := lostEnv(t, "pcm")
		e.draft(t, entityKindIssue)
		e.gh.refuse("issues", status)
		if st, err := e.i509RunOn(m); err == nil {
			t.Errorf("%d: the run whose create is refused: %+v", status, st)
		}
		var marked int
		if err := e.pool.QueryRow(context.Background(), `SELECT count(*) FROM context_project_sync_map WHERE metadata ? 'creating'`).Scan(&marked); err != nil || marked != 0 {
			t.Errorf("%d: %d drafts wait for the outcome of a create the forge refused: %v", status, marked, err)
		}
		e.gh.refuse("issues", 0)
		if st, err := e.i509RunOn(m); err != nil || st.Pushed != 1 {
			t.Errorf("%d: the run once the forge takes it: %+v %v", status, st, err)
		}
	}
}

// The search for an issue reads no further than to where the listing stood when it
// was created, and one that ends early proves nothing.
func TestTheSearchForALostCreateIsBounded(t *testing.T) {
	at := func(n int) time.Time { return time.Date(2026, 2, 1, 0, n, 0, 0, time.UTC) }
	gh := newFakeGitHub(t, 2, quotedNext)
	for n := 1; n <= 20; n++ {
		gh.addIssue(fakeIssue{Number: int64(n), Created: at(n), Updated: at(40 - n), PR: n%2 == 0})
	}
	for _, tc := range []struct {
		name  string
		since time.Time
		bound int
		pages int64
		whole bool
	}{
		{"to the cursor", at(17), 100, 3, true},
		{"without a cursor", time.Time{}, 100, 10, true},
		{"to the bound", at(1), 4, 4, false},
	} {
		before := gh.pagesServed.Load()
		early, err := eachNewIssue(context.Background(), gh.client(), gh.repo(), tc.since, tc.bound, func([]markedEntity) {})
		if n := gh.pagesServed.Load() - before; err != nil || (early == "") != tc.whole || n != tc.pages {
			t.Errorf("%s: %d pages, ended early %q, %v; want %d, whole %v", tc.name, n, early, err, tc.pages, tc.whole)
		}
	}
}

// The search of the push finds what the pull passed: the next run lists the entity
// from there, and what somebody wrote there meanwhile is pulled, or is a conflict
// with what was written here. Nothing is sent over it before.
func TestAPushThatFindsALostCreateHasItListedAgain(t *testing.T) {
	for _, tc := range []struct {
		kind string
		here bool
	}{{entityKindIssue, false}, {entityKindIssue, true}, {entityKindComment, false}, {entityKindComment, true}} {
		t.Run(fmt.Sprintf("%s, edited here: %v", tc.kind, tc.here), func(t *testing.T) {
			ctx, kind := context.Background(), tc.kind
			e, m := lostEnv(t, "pcg")
			id := e.draft(t, kind)
			e.gh.loseCreate(loss502)
			if _, err := e.i509RunOn(m); err == nil {
				t.Fatal("no answer was lost")
			}
			if kind == entityKindIssue {
				e.gh.edit(t, 6, func(it *fakeIssue) { it.Body = "said there: " + it.Body })
			} else {
				e.gh.editComment(t, 900, "said there: "+e.gh.comment(t, 900).Body)
			}
			said := func() string {
				if kind == entityKindIssue {
					return e.gh.issue(t, 6).Body
				}
				return e.gh.comment(t, 900).Body
			}
			text := "said there: draft body"
			if tc.here {
				text = "said here: draft body"
				if _, _, err := store.UpdateBlock(ctx, e.pool, id, store.UpdateBlockData{Content: &text}, []string{e.proj.Scope}); err != nil {
					t.Fatal(err)
				}
			}
			e.listedUpTo2027(t, kind)
			if st, err := e.i509RunOn(m); err != nil || st.Pushed != 0 || st.Applied != 0 {
				t.Errorf("the run whose push finds it: %+v %v", st, err)
			}
			if st, err := e.i509RunOn(m); err != nil || (st.Applied == 1) == tc.here || (st.Conflicts == 1) != tc.here || st.Pushed != 0 {
				t.Errorf("the run after it: %+v %v, want the edit pulled, or a conflict", st, err)
			}
			e.has(t, id, text)
			if at := said(); !strings.HasPrefix(at, "said there: ") {
				t.Errorf("SENT OVER an edit nobody saw: the forge holds %q", at)
			}
		})
	}
}

// listedUpTo2027 has the pull of kind begin behind everything the forge holds.
func (e i491Env) listedUpTo2027(t *testing.T, kind string) {
	t.Helper()
	if _, err := e.pool.Exec(context.Background(), `UPDATE context_projects SET sync_cursor = sync_cursor || jsonb_build_object($2::text, jsonb_build_object('etag', '', 'since', '2027-01-01T00:00:00Z'))
		WHERE id = $1::uuid`, e.proj.ID, legOf(kind)); err != nil {
		t.Fatal(err)
	}
}

// has checks the text of block id.
func (e i491Env) has(t *testing.T, id, want string) {
	t.Helper()
	var body string
	if err := e.pool.QueryRow(context.Background(), `SELECT content FROM context_blocks WHERE id = $1::uuid`, id).Scan(&body); err != nil || body != want {
		t.Errorf("block %s holds %q (%v), want %q", id, body, err, want)
	}
}

// A closed draft was created open, and its close goes out once it has its number.
func TestALostCreateOfAClosedDraftIsClosed(t *testing.T) {
	e, m := lostEnv(t, "pcq")
	id := e.draft(t, entityKindIssue)
	e.move(t, id, "done")
	e.gh.loseCreate(loss502)
	if _, err := e.i509RunOn(m); err == nil {
		t.Fatal("no answer was lost")
	}
	if st, err := e.i509RunOn(m); err != nil || st.Pushed != 1 || st.Conflicts != 0 {
		t.Errorf("the run after it: %+v %v", st, err)
	}
	if e.once(t, id) != 6 || e.gh.issue(t, 6).State != "closed" {
		t.Errorf("#6 is %s", e.gh.issue(t, 6).State)
	}
}

// An instance of a release before the marks makes a block of the entity: the draft
// is not sent again beside it, and takes the entity over once that block is gone.
func TestALostCreateAnOlderReleaseHasPulled(t *testing.T) {
	ctx := context.Background()
	e, m := lostEnv(t, "pcy")
	id := e.draft(t, entityKindIssue)
	e.gh.loseCreate(loss502)
	if _, err := e.i509RunOn(m); err == nil {
		t.Fatal("no answer was lost")
	}
	e.pullOn(t, e.pool) // the page as it is, without a look at its marks
	e.waited(t)
	for run := range 3 {
		before := e.gh.pagesServed.Load()
		if st, err := e.i509RunOn(m); err != nil || st.Pushed != 0 || st.PushSkipped != 1 || e.copies() != 1 {
			t.Errorf("a run beside the other block: %+v %v, %d at the forge", st, err, e.copies())
		}
		if n := e.gh.pagesServed.Load() - before; run > 0 && n != 1 {
			t.Errorf("run %d looks for what is found: %d pages", run+1, n)
		}
	}
	// What is written there meanwhile the other block takes, and no listing carries it
	// again on its own.
	e.gh.edit(t, 6, func(it *fakeIssue) { it.Body = "said there: " + it.Body })
	if st, err := e.i509RunOn(m); err != nil || st.Applied != 1 {
		t.Errorf("the pull of an edit: %+v %v", st, err)
	}
	_, _, other, _ := readMapping(t, e.pool, e.proj.ID, entityKindIssue, 6)
	if _, err := e.pool.Exec(ctx, `DELETE FROM context_blocks WHERE id = $1::uuid`, other); err != nil || other == id {
		t.Fatalf("delete block %s (the draft is %s): %v", other, id, err)
	}
	e.listedUpTo2027(t, entityKindIssue)
	for range 2 {
		if st, err := e.i509RunOn(m); err != nil || st.Pushed != 0 {
			t.Errorf("a run once it is gone: %+v %v", st, err)
		}
	}
	e.once(t, id)
	e.has(t, id, "said there: draft body")
}

// A mark says something to the project it is of.
func TestAMarkIsOfItsProjectAlone(t *testing.T) {
	ctx := context.Background()
	e, m := lostEnv(t, "pcz")
	other := seedIFProject(t, e.pool, "pczother")
	e.draft(t, entityKindIssue)
	e.gh.loseCreate(loss502)
	if _, err := e.i509RunOn(m); err == nil {
		t.Fatal("no answer was lost")
	}
	marks := marksIn(e.gh.issue(t, 6).Body)
	for project, want := range map[string]int{e.proj.ID: 1, other.ID: 0} {
		if got, err := store.PendingCreates(ctx, e.pool, project, entityKindIssue, marks, createTimeout); err != nil || len(got) != want {
			t.Errorf("project %s: %d drafts wait for %v: %v", project, len(got), marks, err)
		}
	}
}

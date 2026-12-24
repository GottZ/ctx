//go:build integration

// What a mark at the forge does not prove, and what a create that is looked for
// leaves alone (issue #839).
//
//	go test -tags=integration ./internal/forge/ -run 'AMarkIn|WaitingDraft|LateRecord' -count=1 -v
package forge

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/store"
)

// aroundCreate runs before while a create is about to go out, and after once the
// search for an issue has its first page.
type aroundCreate struct {
	Forge
	before, searched func()
	failing          error // what the search for an issue fails with, nil for not
}

func (f *aroundCreate) once(fn *func()) {
	if run := *fn; run != nil {
		*fn = nil
		run()
	}
}

func (f *aroundCreate) CreateIssue(ctx context.Context, repo RepoRef, c IssueCreate) (int64, *time.Time, error) {
	f.once(&f.before)
	return f.Forge.CreateIssue(ctx, repo, c)
}

func (f *aroundCreate) CreateComment(ctx context.Context, repo RepoRef, issue int64, body string) (int64, *time.Time, error) {
	f.once(&f.before)
	return f.Forge.CreateComment(ctx, repo, issue, body)
}

func (f *aroundCreate) ListIssuesNewest(ctx context.Context, repo RepoRef) (IssuePage, error) {
	if f.failing != nil {
		return IssuePage{}, f.failing
	}
	page, err := f.Forge.ListIssuesNewest(ctx, repo)
	f.once(&f.searched)
	return page, err
}

// Somebody puts the mark into an entity that is older than the draft's: one that was
// there long before, or one a stranger made just before the create went out. Its
// number is the lower one, and it is not the draft's.
func TestAMarkInAnOlderEntityIsNotTheDrafts(t *testing.T) {
	for _, kind := range bothKinds {
		for _, stranger := range []bool{false, true} {
			t.Run(kind+map[bool]string{false: ", from before", true: ", a stranger's"}[stranger], func(t *testing.T) {
				e, m := lostEnv(t, "pmo")
				own, older := int64(7), int64(6)
				if kind == entityKindComment {
					own, older = 901, 900
				}
				put := func() {
					if kind == entityKindIssue {
						at := e.gh.issue(t, 5).Updated.Add(time.Second)
						e.gh.addIssue(fakeIssue{Number: older, Title: "Quay", Body: "other", Updated: at, Created: at})
					} else {
						e.gh.addComment(older, 5, "other")
					}
				}
				if stranger {
					e.gh.stranger = 99
					m.newForge = func(string) Forge { return &aroundCreate{Forge: e.gh.syncClient(), before: put} }
				} else {
					e.gh.stranger = 17
					put()
					if st, err := e.i509RunOn(m); err != nil {
						t.Fatalf("the pull of the older one: %+v %v", st, err)
					}
				}
				id := e.draft(t, kind)
				e.gh.loseCreate(loss502)
				if _, err := e.i509RunOn(m); err == nil {
					t.Fatal("no answer was lost")
				}
				m.newForge = func(string) Forge { return e.gh.syncClient() }
				if kind == entityKindIssue {
					body := strings.Replace(e.gh.issue(t, own).Body, "draft body", "put there", 1)
					e.gh.edit(t, older, func(it *fakeIssue) { it.Body = body })
				} else {
					e.gh.editComment(t, older, strings.Replace(e.gh.comment(t, own).Body, "draft body", "put there", 1))
				}
				for range 2 {
					if st, err := e.i509RunOn(m); err != nil || st.Pushed != 0 {
						t.Errorf("a run after it: %+v %v", st, err)
					}
				}
				if n := e.once(t, id); n != own {
					t.Errorf("SOMEBODY ELSE'S: the draft is %s %d, not %d", kind, n, own)
				}
				e.has(t, id, "draft body")
			})
		}
	}
}

// The comment is where it was sent, whatever issue its block is on by now.
func TestAMarkInACommentIsFoundWhereItWasSent(t *testing.T) {
	e, m := lostEnv(t, "pmc")
	e.gh.addIssue(fakeIssue{Number: 6, Title: "Quay", Body: "six", Updated: time.Date(2026, 1, 1, 0, 0, 5, 0, time.UTC)})
	if st, err := e.i509RunOn(m); err != nil || st.Applied != 1 {
		t.Fatalf("the pull of #6: %+v %v", st, err)
	}
	id := e.draft(t, entityKindComment)
	e.gh.loseCreate(loss502)
	if _, err := e.i509RunOn(m); err == nil {
		t.Fatal("no answer was lost")
	}
	if _, err := e.pool.Exec(context.Background(), `UPDATE context_blocks SET parent_id = $2::uuid, updated_at = now() WHERE id = $1::uuid`, id, e.issueBlock(t, 6).ID); err != nil {
		t.Fatal(err)
	}
	e.waited(t)
	for range 2 {
		if st, err := e.i509RunOn(m); err != nil || st.Pushed != 0 {
			t.Errorf("a run after it: %+v %v", st, err)
		}
	}
	e.once(t, id)
}

// The block of a draft was moved out of the project before its number is known: the
// number is recorded, the block is not the project's to write.
func TestAWaitingDraftInAnotherScopeIsNotWritten(t *testing.T) {
	ctx := context.Background()
	e, m := lostEnv(t, "pmw")
	id := e.draft(t, entityKindIssue)
	e.gh.loseCreate(loss502)
	if _, err := e.i509RunOn(m); err == nil {
		t.Fatal("no answer was lost")
	}
	other := seedIFProject(t, e.pool, "pmwother")
	if _, err := e.pool.Exec(ctx, `UPDATE context_blocks SET scope = $2 WHERE id = $1::uuid`, id, other.Scope); err != nil {
		t.Fatal(err)
	}
	row := func() (state string) {
		if err := e.pool.QueryRow(ctx, `SELECT title || ' ' || updated_at || ' ' || metadata::text FROM context_blocks WHERE id = $1::uuid`, id).Scan(&state); err != nil {
			t.Fatal(err)
		}
		return state
	}
	before := row()
	for range 2 {
		if st, err := e.i509RunOn(m); err != nil || st.Pushed != 0 {
			t.Errorf("a run after it: %+v %v", st, err)
		}
	}
	if after := row(); after != before {
		t.Errorf("WROTE a block of another scope: %q, was %q", after, before)
	}
	if n, _, _ := mapByBlock(t, e.pool, id); n != 6 || e.copies() != 1 {
		t.Errorf("the draft is mapped to %d, %d at the forge", n, e.copies())
	}
}

// The title the number asks for is another block's: the run goes on, and the block
// keeps its old one.
func TestAWaitingDraftWhoseTitleIsTakenEndsNoRun(t *testing.T) {
	e, m := lostEnv(t, "pmt")
	id := e.draft(t, entityKindIssue)
	e.gh.loseCreate(loss502)
	if _, err := e.i509RunOn(m); err == nil {
		t.Fatal("no answer was lost")
	}
	e.other(t, "#6 Kettle")
	for range 2 {
		if st, err := e.i509RunOn(m); err != nil || st.Pushed != 0 {
			t.Errorf("a run after it: %+v %v", st, err)
		}
	}
	if n, _, _ := mapByBlock(t, e.pool, id); n != 6 || blockTitle(t, e.pool, id) != "#L1 Kettle" || e.copies() != 1 {
		t.Errorf("the draft is mapped to %d as %q, %d at the forge", n, blockTitle(t, e.pool, id), e.copies())
	}
}

// Two instances find that a create made nothing: the one that comes second does not
// send it as well.
func TestAWaitingDraftIsSentAgainByOneInstance(t *testing.T) {
	ctx := context.Background()
	e, m := lostEnv(t, "pmi")
	id := e.draft(t, entityKindIssue)
	e.gh.loseCreate(lossBefore)
	if _, err := e.i509RunOn(m); err == nil {
		t.Fatal("no create failed")
	}
	e.waited(t)
	push := func(client Forge) (PushResult, error) {
		return NewPusher(e.pool, e.reg.SnapshotForTenant).PushProject(ctx, e.proj, client, e.gh.repo(), alwaysAllow)
	}
	res, err := push(&aroundCreate{Forge: e.gh.client(), searched: func() {
		e.gh.loseCreate(loss502)
		if res, err := push(e.gh.client()); err == nil {
			t.Errorf("the first one's push lost no answer: %+v", res)
		}
	}})
	if err != nil || res.Pushed != 0 || res.Skipped != 1 || e.copies() != 1 {
		t.Errorf("SENT TWICE: %+v %v, %d at the forge", res, err, e.copies())
	}
	if st, err := e.i509RunOn(m); err != nil {
		t.Errorf("the run after it: %+v %v", st, err)
	}
	e.once(t, id)
}

// A search that shows no entity proves nothing while the create can be under way, or
// where the listing says that it left something out.
func TestAWaitingDraftIsNotSentOnHalfAProof(t *testing.T) {
	for _, kind := range bothKinds {
		t.Run(kind, func(t *testing.T) {
			ctx := context.Background()
			e, m := lostEnv(t, "pmh")
			id := e.draft(t, kind)
			e.gh.loseCreate(loss502)
			if _, err := e.i509RunOn(m); err == nil {
				t.Fatal("no answer was lost")
			}
			key := map[string]string{entityKindIssue: "number", entityKindComment: "id"}[kind]
			e.gh.setEntry(func(it map[string]any) {
				if body, _ := it["body"].(string); strings.Contains(body, "draft body") && !strings.Contains(body, "a copy") {
					it[key] = "none"
				}
			})
			e.waited(t)
			if res := e.pushOn(t, e.pool); res.Pushed != 0 || res.Skipped != 1 {
				t.Errorf("SENT AGAIN beside an entry without a number: %+v", res)
			}
			// A copy of the same account is the lowest number the listing shows, and
			// not the lowest there is.
			e.gh.stranger = 17
			if kind == entityKindIssue {
				e.gh.addIssue(fakeIssue{Number: 7, Title: "Quay", Body: "a copy: " + e.gh.issue(t, 6).Body})
			} else {
				e.gh.addComment(901, 5, "a copy: "+e.gh.comment(t, 900).Body)
			}
			if res := e.pushOn(t, e.pool); res.Pushed != 0 || res.Skipped != 1 {
				t.Errorf("the push beside a copy: %+v", res)
			}
			if n, _, _ := mapByBlock(t, e.pool, id); n != 0 {
				t.Errorf("A COPY'S: the draft is %s %d", kind, n)
			}
			e.gh.setEntry(func(it map[string]any) { it["body"] = "" }) // the forge does not list it yet
			if _, err := e.pool.Exec(ctx, `UPDATE context_project_sync_map SET metadata = jsonb_set(metadata, '{creating,at}', to_jsonb(now() - interval '50 seconds'))
				WHERE metadata ? 'creating'`); err != nil {
				t.Fatal(err)
			}
			if res := e.pushOn(t, e.pool); res.Pushed != 0 || res.Skipped != 1 {
				t.Errorf("SENT AGAIN while the first can be under way: %+v", res)
			}
		})
	}
}

// The pull lists the entity of a draft that waits, and the search that is to show
// whether it is the lowest with the mark fails: the pull takes the rest of the page in
// and this one not, neither as the draft's nor as a new block, until a run knows.
func TestAWaitingDraftWhoseSearchFailsHoldsUpNothingElse(t *testing.T) {
	for _, kind := range bothKinds {
		t.Run(kind, func(t *testing.T) {
			e, m := lostEnv(t, "pmv")
			id := e.draft(t, kind)
			e.gh.loseCreate(loss502)
			if _, err := e.i509RunOn(m); err == nil {
				t.Fatal("no answer was lost")
			}
			other := int64(7)
			if kind == entityKindIssue {
				at := e.gh.issue(t, 6).Updated.Add(time.Second)
				e.gh.addIssue(fakeIssue{Number: other, Title: "Quay", Body: "seven", Updated: at, Created: at})
				m.newForge = func(string) Forge {
					return &aroundCreate{Forge: e.gh.syncClient(), failing: &transportFailure{what: "forge: request failed", class: "timeout"}}
				}
			} else {
				other = 901
				e.gh.addComment(other, 5, "another")
				e.gh.setCommentsStatus(http.StatusBadGateway, 1)
			}
			pushes := func(on bool) { // the pull alone: a push that cannot search ends its run
				if _, err := e.pool.Exec(context.Background(), `UPDATE context_projects SET push_enabled = $2 WHERE id = $1::uuid`, e.proj.ID, on); err != nil {
					t.Fatal(err)
				}
			}
			pushes(false)
			st, err := e.i509RunOn(m)
			if err == nil || st.PullFailed != 1 || st.Applied != 1 || st.Pushed != 0 || !strings.Contains(st.LastError, "could not take in 1") {
				t.Errorf("the run whose search fails: %+v %v", st, err)
			}
			if _, _, block, _ := readMapping(t, e.pool, e.proj.ID, kind, other); block == "" {
				t.Error("the rest of the page is not taken in")
			}
			if n, _, _ := mapByBlock(t, e.pool, id); n != 0 {
				t.Errorf("the draft is %s %d", kind, n)
			}
			m.newForge = func(string) Forge { return e.gh.syncClient() }
			e.gh.setCommentsStatus(0, 0)
			pushes(true)
			for range 2 {
				if st, err := e.i509RunOn(m); err != nil || st.Pushed != 0 {
					t.Errorf("a run once it answers: %+v %v", st, err)
				}
			}
			e.once(t, id)
		})
	}
}

// Where the forge fails to say whose the token is, nothing is sent: the entity could
// not be told from another account's.
func TestAWaitingDraftIsNotSentByNobody(t *testing.T) {
	e, m := lostEnv(t, "pml")
	id := e.draft(t, entityKindIssue)
	e.gh.accountBad = http.StatusBadGateway
	if st, err := e.i509RunOn(m); err == nil || st.Pushed != 0 || st.PushSkipped != 0 || e.copies() != 0 {
		t.Errorf("the run without an account: %+v %v, %d at the forge", st, err, e.copies())
	}
	e.gh.accountBad = http.StatusForbidden // the token of an app
	if st, err := e.i509RunOn(m); err != nil || st.Pushed != 1 {
		t.Errorf("the run whose token does not say it: %+v %v", st, err)
	}
	e.once(t, id)
}

// What was found of one create is not written over the next: the draft was sent again
// since, and that is the create whose entity it waits for. And nothing is written
// before the next pull is told to list the entity.
func TestAWaitingDraftTakesTheNumberOfItsOwnCreate(t *testing.T) {
	for _, kind := range bothKinds {
		t.Run(kind, func(t *testing.T) {
			ctx := context.Background()
			e, m := lostEnv(t, "pmy")
			id := e.draft(t, kind)
			e.gh.loseCreate(loss502)
			if _, err := e.i509RunOn(m); err == nil {
				t.Fatal("no answer was lost")
			}
			body := ""
			if kind == entityKindIssue {
				body = e.gh.issue(t, 6).Body
			} else {
				body = e.gh.comment(t, 900).Body
			}
			marks := marksIn(body)
			ended := errors.New("ended")
			_, err := settleCreates(ctx, e.pool, e.gh.client(), e.gh.repo(), e.proj.ID, kind, marks, nil, 10, func(context.Context, time.Time) error { return ended })
			if n, _, _ := mapByBlock(t, e.pool, id); n != 0 || !errors.Is(err, ended) {
				t.Errorf("THE NUMBER BEFORE THE HOLD: %d, %v", n, err)
			}
			seen, err := store.PendingCreates(ctx, e.pool, e.proj.ID, kind, marks, createTimeout)
			if err != nil || len(seen) != 1 {
				t.Fatalf("%d drafts wait: %v", len(seen), err)
			}
			next := seen[0]
			next.Mark = "0b8f2a54-6d3e-4c1f-9a77-1c2d3e4f5a6b"
			if ok, err := store.MarkCreate(ctx, e.pool, legOf(kind), marks[0], next); err != nil || !ok {
				t.Fatalf("the next create: %v %v", ok, err)
			}
			for _, c := range []struct {
				of   store.PendingCreate
				want bool
			}{{seen[0], false}, {next, true}} {
				recorded, err := store.RecordFound(ctx, e.pool, e.proj.ID, kind, c.of, 999)
				if n, _, _ := mapByBlock(t, e.pool, id); err != nil || recorded != c.want || (n != 0) != c.want {
					t.Errorf("found for create %s: recorded %v, %v, the draft is %d", c.of.Mark, recorded, err, n)
				}
			}
		})
	}
}

// The issue a waiting comment was sent to is gone, or its comments cannot be read:
// neither ends the run, and the first is what the push finds out.
func TestAWaitingDraftOnAnIssueThatDoesNotAnswer(t *testing.T) {
	e, m := lostEnv(t, "pmg")
	e.gh.addIssue(fakeIssue{Number: 6, Title: "Quay", Body: "six"})
	id := e.draft(t, entityKindComment)
	e.gh.loseCreate(lossBefore)
	if _, err := e.i509RunOn(m); err == nil {
		t.Fatal("no create failed")
	}
	e.waited(t)
	e.gh.addComment(880, 5, "one")
	e.gh.addComment(881, 5, "two")
	e.gh.setCommentPages(1)
	for page := range 2 {
		e.gh.setCommentsStatus(http.StatusInternalServerError, page+1)
		if st, err := e.i509RunOn(m); err != nil || st.Pushed != 0 || st.PushSkipped != 1 {
			t.Errorf("a run whose search the forge fails on page %d: %+v %v", page+1, st, err)
		}
	}
	e.gh.setCommentsStatus(0, 0)
	e.gh.remove(t, 5, "")
	if st, err := e.i509RunOn(m); err == nil || st.PushFailed != 1 || e.gatedCount(t) != 1 {
		t.Errorf("the run once the issue is gone: %+v %v, %d gated", st, err, e.gatedCount(t))
	}
	if st, err := e.i509RunOn(m); err == nil || st.PushWaiting != 1 || st.Pushed != 0 || st.PushSkipped != 0 {
		t.Errorf("the one after it: %+v %v, want the comment named as one that waits for its issue", st, err)
	}
	if n, _, _ := mapByBlock(t, e.pool, id); n != 0 {
		t.Errorf("the draft is comment %d", n)
	}
}

// decide is what PATCH /api/project/{id} writes for forge_history h, once the last
// run gave its mark back.
func (e i491Env) decide(t *testing.T, h store.ForgeHistory) {
	t.Helper()
	forge := []byte(`{"kind":"github","owner":"o","repo":"r","api_base":"` + fakeRowAPIBase + `"}`)
	for range 100 {
		_, _, err := store.UpdateProject(context.Background(), e.pool, e.proj.ID, nil, forge, h)
		if err == nil {
			return
		}
		if !errors.Is(err, store.ErrProjectSyncRunning) {
			t.Fatal(err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("the last run never ended")
}

// another has the fake answer for another repository, which holds issues.
func (e i491Env) another(issues ...fakeIssue) {
	e.gh.mu.Lock()
	e.gh.issues, e.gh.comments = issues, nil
	e.gh.mu.Unlock()
	e.gh.setRepository(repositoryB)
}

// The project goes on with another repository while a draft waits: what was found out
// at the first one says nothing there, and the draft is created. Where the PATCH says
// that it is the same one, the entity is looked for there, whoever its author is by
// then.
func TestAWaitingDraftGoesWithTheProject(t *testing.T) {
	at := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
	for _, found := range []bool{false, true} {
		t.Run(fmt.Sprintf("another repository, found at the first: %v", found), func(t *testing.T) {
			e, m := lostEnv(t, "pmn")
			id := e.draft(t, entityKindIssue)
			e.gh.loseCreate(loss502)
			if _, err := e.i509RunOn(m); err == nil {
				t.Fatal("no answer was lost")
			}
			if found { // by a release before the marks
				e.pullOn(t, e.pool)
			}
			e.waited(t)
			if found {
				if st, err := e.i509RunOn(m); err != nil || st.PushSkipped != 1 {
					t.Fatalf("the run beside the other block: %+v %v", st, err)
				}
			}
			e.another(fakeIssue{Number: 6, Title: "Forge", Body: "b six", Updated: at, Created: at})
			e.decide(t, store.ForgeHistoryNew)
			for range 2 {
				if st, err := e.i509RunOn(m); err != nil {
					t.Errorf("a run there: %+v %v", st, err)
				}
			}
			if n, _, _ := mapByBlock(t, e.pool, id); n != 7 || e.copies() != 1 {
				t.Errorf("the draft is mapped to %d, %d at the forge", n, e.copies())
			}
			e.has(t, id, "draft body")
		})
	}
	t.Run("the same one, with other comment ids", func(t *testing.T) {
		ctx := context.Background()
		e, m := lostEnv(t, "pmj")
		id := e.draft(t, entityKindComment)
		e.gh.loseCreate(loss502)
		if _, err := e.i509RunOn(m); err == nil {
			t.Fatal("no answer was lost")
		}
		page, err := e.gh.client().ListCommentsSince(ctx, e.gh.repo(), time.Time{}, "")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.applier(e.pool).ApplyComments(ctx, e.proj, page.Comments); err != nil { // a release before the marks
			t.Fatal(err)
		}
		e.waited(t)
		if st, err := e.i509RunOn(m); err != nil || st.PushSkipped != 1 {
			t.Fatalf("the run beside the other block: %+v %v", st, err)
		}
		e.gh.mu.Lock()
		e.gh.comments[0].ID = 40
		e.gh.mu.Unlock()
		e.gh.setRepository(repositoryB)
		e.decide(t, store.ForgeHistoryKeep)
		if st, err := e.i509RunOn(m); err != nil || st.Pushed != 0 {
			t.Errorf("a run there: %+v %v", st, err)
		}
		if n, _, _ := mapByBlock(t, e.pool, id); n != 40 || e.copies() != 1 {
			t.Errorf("the draft is comment %d, %d at the forge", n, e.copies())
		}
	})
	for _, kind := range bothKinds {
		t.Run("the same one, "+kind, func(t *testing.T) {
			e, m := lostEnv(t, "pmk")
			id := e.draft(t, kind)
			e.gh.loseCreate(loss502)
			if _, err := e.i509RunOn(m); err == nil {
				t.Fatal("no answer was lost")
			}
			e.gh.mu.Lock()
			for i := range e.gh.issues {
				e.gh.issues[i].Author = 18
			}
			for i := range e.gh.comments {
				e.gh.comments[i].Author = 18
			}
			e.gh.mu.Unlock()
			e.gh.setRepository(repositoryB)
			e.decide(t, store.ForgeHistoryKeep)
			e.waited(t)
			for range 2 {
				if st, err := e.i509RunOn(m); err != nil || st.Pushed != 0 {
					t.Errorf("a run there: %+v %v", st, err)
				}
			}
			e.once(t, id)
		})
	}
}

// The other block that had the entity is gone, and so is the entity: the draft is
// created, not mapped to what was there.
func TestAWaitingDraftWhoseEntityIsGone(t *testing.T) {
	e, m := lostEnv(t, "pmx")
	id := e.draft(t, entityKindIssue)
	e.gh.loseCreate(loss502)
	if _, err := e.i509RunOn(m); err == nil {
		t.Fatal("no answer was lost")
	}
	e.pullOn(t, e.pool)
	e.waited(t)
	if st, err := e.i509RunOn(m); err != nil || st.PushSkipped != 1 {
		t.Fatalf("the run beside the other block: %+v %v", st, err)
	}
	if _, err := e.pool.Exec(context.Background(), `DELETE FROM context_blocks WHERE id = $1::uuid`, e.issueBlock(t, 6).ID); err != nil {
		t.Fatal(err)
	}
	e.gh.remove(t, 6, "")
	if st, err := e.i509RunOn(m); err != nil || st.Pushed != 1 {
		t.Errorf("the run after it: %+v %v", st, err)
	}
	e.once(t, id)
}

// A draft the forge refused is asked for again behind everything else. Where the
// answer to that is lost, it is looked for on this way as well: not sent beside its
// entity, sent again once it is known that nothing was made. Until then it is
// skipped, and neither refused nor left.
func TestAWaitingDraftThatWasRefusedIsNotSentBesideItsEntity(t *testing.T) {
	for _, kind := range bothKinds {
		for _, how := range []loss{loss502, lossBefore} {
			t.Run(kind+map[loss]string{loss502: ", it landed", lossBefore: ", it did not"}[how], func(t *testing.T) {
				ctx := context.Background()
				e, m := lostEnv(t, "pmf")
				id := e.draft(t, kind)
				entity := map[string]string{entityKindIssue: "issues", entityKindComment: "issues/5/comments"}[kind]
				e.gh.refuse(entity, http.StatusUnprocessableEntity)
				if st, err := e.i509RunOn(m); err == nil || st.PushRefused != 1 {
					t.Fatalf("the run whose create is refused: %+v %v", st, err)
				}
				e.gh.refuse(entity, 0)
				e.gh.loseCreate(how)
				st, err := e.i509RunOn(m)
				if err == nil || st.PushSkipped != 1 || st.PushRefused != 0 || st.PushLeft != 0 {
					t.Errorf("the run whose answer is lost: %+v %v", st, err)
				}
				refused, err := store.ListRefusedPushes(ctx, e.pool, e.proj.ID, nil, 10)
				if err != nil || len(refused) != 1 || refused[0].BlockID != id {
					t.Fatalf("the draft is not among the refused, so this is not their way: %+v %v", refused, err)
				}
				landed := e.copies()
				res := e.pushOn(t, e.pool) // no pull before it: the refused ones' way alone
				if res.Pushed != 0 || res.Skipped != 1 || res.Refused != 0 || res.Left != 0 || len(res.said) != 0 || e.copies() != landed {
					t.Errorf("SENT AGAIN: %+v, %d at the forge, %d before", res, e.copies(), landed)
				}
				e.waited(t)
				if how == lossBefore {
					if res := e.pushOn(t, e.pool); res.Pushed != 1 {
						t.Errorf("the push once nothing can be on its way: %+v", res)
					}
				}
				for range 2 {
					if st, err := e.i509RunOn(m); err != nil || st.Pushed != 0 || st.PushSkipped != 0 {
						t.Errorf("a run after it: %+v %v", st, err)
					}
				}
				e.once(t, id)
			})
		}
	}
}

// The comment of a lost create is found by the push, and the same push comes to it a
// second time: it lists the comments again once an issue the forge refused has its
// number. What somebody wrote into the comment meanwhile is not sent over; the next
// pull sees it, and it is a conflict with the edit here.
func TestAWaitingDraftThatIsFoundIsNotSentLaterInThePass(t *testing.T) {
	for _, refused := range []bool{false, true} {
		t.Run(map[bool]string{false: "found among the comments", true: "found among the refused"}[refused], func(t *testing.T) {
			e, m := lostEnv(t, "pmp")
			id := e.draft(t, entityKindComment)
			if refused {
				e.gh.refuse("issues/5/comments", http.StatusUnprocessableEntity)
				if st, err := e.i509RunOn(m); err == nil || st.PushRefused != 1 {
					t.Fatalf("the run whose comment is refused: %+v %v", st, err)
				}
				e.gh.refuse("issues/5/comments", 0)
			}
			seedLocalIssue(t, e.pool, e.proj, 2, "Quay", "refused at first")
			e.gh.refuse("issues", http.StatusUnprocessableEntity)
			e.gh.loseCreate(loss502)
			if st, err := e.i509RunOn(m); err == nil || st.PushRefused != 1 || e.copies() != 1 {
				t.Fatalf("the run whose issue is refused and whose comment gets no answer: %+v %v", st, err)
			}
			e.gh.refuse("issues", 0)
			there := strings.Replace(e.gh.comment(t, 900).Body, "draft body", "said there", 1)
			e.gh.editComment(t, 900, there)
			e.editComment(t, id, "said here")
			res := e.pushOn(t, e.pool)
			if n, _, _ := mapByBlock(t, e.pool, id); n != 900 || e.gh.titled("Quay") != 1 {
				t.Fatalf("the push finds the comment and creates the issue, or this shows nothing: comment %d, %+v", n, res)
			}
			if res.Pushed != 1 || res.Skipped != 1 {
				t.Errorf("the push: %+v, want the issue sent and the comment skipped", res)
			}
			if on := e.gh.comment(t, 900).Body; on != there {
				t.Errorf("SENT OVER an edit nobody saw: the forge holds %q", on)
			}
			if st, err := e.i509RunOn(m); err != nil || st.Conflicts != 1 || st.Pushed != 0 {
				t.Errorf("the run after it: %+v %v, want the conflict", st, err)
			}
		})
	}
}

// The issue of a new comment is one the push finds behind everything else: the
// comment goes out in the same push, as behind an issue it creates there.
func TestAWaitingDraftThatIsFoundTakesItsCommentsAlong(t *testing.T) {
	e, m := lostEnv(t, "pmq")
	id := e.draft(t, entityKindIssue)
	e.gh.refuse("issues", http.StatusUnprocessableEntity)
	if st, err := e.i509RunOn(m); err == nil || st.PushRefused != 1 {
		t.Fatalf("the run whose create is refused: %+v %v", st, err)
	}
	e.gh.refuse("issues", 0)
	e.gh.loseCreate(loss502)
	if _, err := e.i509RunOn(m); err == nil {
		t.Fatal("no answer was lost")
	}
	comment := seedLocalComment(t, e.pool, e.proj, id, "#L1.cL1", "on the draft")
	res := e.pushOn(t, e.pool)
	if n, _, _ := mapByBlock(t, e.pool, comment); n == 0 || res.Pushed != 1 || len(e.gh.posted("on the draft")) != 1 {
		t.Errorf("LEFT without a word: comment %d, %+v", n, res)
	}
}

// Two comments on an issue that turns out to be gone: one is skipped, because its
// create has no known outcome, and one waits for the issue. None is both.
func TestAWaitingDraftIsCountedOnce(t *testing.T) {
	e, m := lostEnv(t, "pmu")
	e.draft(t, entityKindComment)
	e.gh.loseCreate(lossBefore)
	if _, err := e.i509RunOn(m); err == nil {
		t.Fatal("no create failed")
	}
	seedLocalComment(t, e.pool, e.proj, e.id(t), "#5.cL2", "another")
	e.gh.remove(t, 5, "")
	if st, err := e.i509RunOn(m); err == nil || st.PushSkipped != 1 || st.PushWaiting != 1 {
		t.Errorf("COUNTED TWICE: %+v %v", st, err)
	}
	if st, err := e.i509RunOn(m); err == nil || st.PushSkipped != 0 || st.PushWaiting != 2 {
		t.Errorf("the run after it: %+v %v, want both to wait for the issue", st, err)
	}
}

// Another instance finds the entity of a closed draft while the one that creates it
// waits for the answer: that one reads the draft again, with its number, and the
// close goes out once.
func TestAWaitingDraftThatIsClosedIsClosedOnce(t *testing.T) {
	e, m := lostEnv(t, "pmd")
	other := e.syncOn(t, e.otherInstance(t))
	id := e.draft(t, entityKindIssue)
	e.move(t, id, "done")
	m.newForge = func(string) Forge {
		return afterCreate{e.gh.syncClient(), func() {
			if st, err := e.i509RunOn(other); err != nil || st.Pushed != 0 {
				t.Errorf("the other instance's run: %+v %v", st, err)
			}
			if n, _, _ := mapByBlock(t, e.pool, id); n != 6 {
				t.Errorf("the other instance recorded #%d", n)
			}
		}}
	}
	if st, err := e.i509RunOn(m); err != nil || st.Pushed != 1 {
		t.Errorf("the run that creates: %+v %v", st, err)
	}
	if n := len(e.gh.landed()); n != 1 || e.gh.issue(t, 6).State != "closed" {
		t.Errorf("%d PATCHes, #6 is %s", n, e.gh.issue(t, 6).State)
	}
	if st, err := e.i509RunOn(other); err != nil || st.Pushed != 0 || st.Conflicts != 0 {
		t.Errorf("the run after it: %+v %v", st, err)
	}
	e.once(t, id)
}

// The record of a create that comes after a pull found the entity changes nothing the
// pull decided; one with another number is an error, and changes nothing either.
func TestALateRecordOfACreateChangesNothing(t *testing.T) {
	ctx := context.Background()
	e, m := lostEnv(t, "pmr")
	id := e.draft(t, entityKindIssue)
	if st, err := e.i509RunOn(m); err != nil || st.Pushed != 1 {
		t.Fatalf("the run that creates: %+v %v", st, err)
	}
	if err := store.FlagPushConflict(ctx, e.pool, id, time.Now()); err != nil {
		t.Fatal(err)
	}
	_, base, _ := mapByBlock(t, e.pool, id)
	for n, wrong := range map[int64]bool{6: false, 8: true} {
		err := store.FinalizePushCreateIssue(ctx, e.pool, e.proj.ID, id, n, "sent", []byte(`{}`), nil, func(*store.Block) string { return "" })
		if (err != nil) != wrong {
			t.Errorf("the record of #%d: %v", n, err)
		}
		if now, b, conflict := mapByBlock(t, e.pool, id); now != 6 || b != base || !conflict {
			t.Errorf("after the record of #%d: #%d, base %q (was %q), conflict %v", n, now, b, base, conflict)
		}
	}
}

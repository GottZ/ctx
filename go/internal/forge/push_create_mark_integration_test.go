//go:build integration

// What a mark at the forge does not prove, and what a create that is looked for
// leaves alone (issue #839).
//
//	go test -tags=integration ./internal/forge/ -run 'AMarkIn|WaitingDraft|LateRecord' -count=1 -v
package forge

import (
	"context"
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
			e.draft(t, kind)
			e.gh.loseCreate(loss502)
			if _, err := e.i509RunOn(m); err == nil {
				t.Fatal("no answer was lost")
			}
			key := map[string]string{entityKindIssue: "number", entityKindComment: "id"}[kind]
			e.gh.setEntry(func(it map[string]any) {
				if body, _ := it["body"].(string); strings.Contains(body, "draft body") {
					it[key] = "none"
				}
			})
			e.waited(t)
			if res := e.pushOn(t, e.pool); res.Pushed != 0 || res.Skipped != 1 {
				t.Errorf("SENT AGAIN beside an entry without a number: %+v", res)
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
	e.gh.setCommentsStatus(http.StatusInternalServerError)
	if st, err := e.i509RunOn(m); err != nil || st.Pushed != 0 || st.PushSkipped != 1 {
		t.Errorf("a run whose search the forge fails: %+v %v", st, err)
	}
	e.gh.setCommentsStatus(0)
	e.gh.remove(t, 5, "")
	if st, err := e.i509RunOn(m); err == nil || st.PushFailed != 1 || e.gatedCount(t) != 1 {
		t.Errorf("the run once the issue is gone: %+v %v, %d gated", st, err, e.gatedCount(t))
	}
	if st, err := e.i509RunOn(m); err != nil || st.Pushed != 0 {
		t.Errorf("the one after it: %+v %v", st, err)
	}
	if n, _, _ := mapByBlock(t, e.pool, id); n != 0 {
		t.Errorf("the draft is comment %d", n)
	}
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

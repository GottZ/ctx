//go:build integration

// One issue or comment the pull cannot take in does not keep the rest of the
// project out: the pull goes on behind it, the sync's status names it, and
// every later run tries it again.
//
//	go test -tags=integration ./internal/forge/ -run 'TestPullTakes|TestARefused|TestACommentOnAnArchived|TestAnUnreadable' -count=1 -v
package forge

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/GottZ/ctx/internal/store"
)

// refuse makes the database refuse every block whose text holds word, until
// accept: what a rule of the schema does that the pull does not know.
func (e i491Env) refuse(t *testing.T, word string) (accept func()) {
	t.Helper()
	ctx := context.Background()
	for _, q := range []string{
		`CREATE FUNCTION test_refuse() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN
			RAISE EXCEPTION 'refused by the test' USING ERRCODE = '23514'; END $$`,
		`CREATE TRIGGER test_refuse BEFORE INSERT OR UPDATE ON context_blocks
			FOR EACH ROW WHEN (NEW.content LIKE '%` + word + `%') EXECUTE FUNCTION test_refuse()`,
	} {
		if _, err := e.pool.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	return func() {
		if _, err := e.pool.Exec(ctx, `DROP FUNCTION test_refuse CASCADE`); err != nil {
			t.Fatal(err)
		}
	}
}

// pullFailed is a run's count of the entities its pull could not write, as a
// status read serves it.
func pullFailed(t *testing.T, st SyncStatus) int {
	t.Helper()
	raw, err := json.Marshal(st)
	if err != nil {
		t.Fatal(err)
	}
	var out struct {
		N *int `json:"pull_failed"`
	}
	if err := json.Unmarshal(raw, &out); err != nil || out.N == nil {
		t.Fatalf("the status carries no pull_failed: %s", raw)
	}
	return *out.N
}

// mapped says whether entity n has a block.
func (e i491Env) mapped(t *testing.T, kind string, n int64) (yes bool) {
	t.Helper()
	if err := e.pool.QueryRow(context.Background(), `SELECT EXISTS (SELECT 1 FROM context_project_sync_map WHERE project_id = $1::uuid AND entity_kind = $2 AND forge_id = $3)`,
		e.proj.ID, kind, n).Scan(&yes); err != nil {
		t.Fatal(err)
	}
	return yes
}

// PostgreSQL's text and jsonb take no NUL, and a forge's JSON can carry one.
func TestPullTakesATextWithANUL(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	ctx := context.Background()
	e := i491Setup(t, "ptn", "", fakeIssue{Title: "Crane", Body: "b"})
	at := time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)
	whole := IssueRemote{Title: "T", Body: "b", State: "open", Milestone: "m", Labels: []string{"l"}, Assignees: []string{"a"}, UpdatedAt: at}
	var issues []IssueRemote
	for i, set := range []func(*IssueRemote){
		func(i *IssueRemote) { i.Title = "\x00T" },
		func(i *IssueRemote) { i.Body = "b\x00" },
		func(i *IssueRemote) { i.State = "op\x00en" },
		func(i *IssueRemote) { i.Milestone = "m\x00" },
		func(i *IssueRemote) { i.Labels = []string{"\x00l"} },
		func(i *IssueRemote) { i.Assignees = []string{"a\x00"} },
	} {
		iss := whole
		iss.Number = int64(10 + i)
		set(&iss)
		issues = append(issues, iss)
	}
	for run, want := range []int{len(issues), 0} {
		r, err := e.applier(e.pool).ApplyIssues(ctx, e.proj, issues)
		if err != nil || r.Applied != want || r.Conflicts != 0 {
			t.Fatalf("pull %d of the issues: %+v %v, want %d applied", run, r, err, want)
		}
	}
	for _, iss := range issues {
		b := e.issueBlock(t, iss.Number)
		if b.Title != fmt.Sprintf("#%d T", iss.Number) || b.Content != "b" || b.WorkflowStatus != "backlog" || b.Metadata["milestone"] != "m" ||
			fmt.Sprint(b.Metadata["labels"], b.Metadata["assignees"]) != "[l] [a]" {
			t.Errorf("issue #%d: %q %q %q %v", iss.Number, b.Title, b.Content, b.WorkflowStatus, b.Metadata)
		}
	}
	for run, want := range []int{1, 0} {
		r, err := e.applier(e.pool).ApplyComments(ctx, e.proj, []CommentRemote{{ID: 77, IssueNumber: 5, Body: "a\x00b", UpdatedAt: at}})
		if err != nil || r.Applied != want {
			t.Fatalf("pull %d of the comment: %+v %v, want %d applied", run, r, err, want)
		}
	}
	if _, _, c := e.i474mBlock(t, "comment", 77); c.Content != "ab" {
		t.Errorf("the comment holds %q", c.Content)
	}
}

// A comment on an issue whose block is archived has no thread to join: it is
// passed over as an edit of the issue itself is.
func TestACommentOnAnArchivedIssueDoesNotStopThePull(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	e := i491Setup(t, "cai", "", fakeIssue{Title: "Crane", Body: "b"})
	e.gh.addIssue(fakeIssue{Number: 6, Updated: e.gh.issue(t, 5).Updated, Title: "Heron", Body: "six"})
	e.i509MustRun(t)
	if _, err := e.pool.Exec(context.Background(), `UPDATE context_blocks SET is_archived = true WHERE id = $1::uuid`, e.id(t)); err != nil {
		t.Fatal(err)
	}
	e.gh.addComment(77, 5, "on the archived one")
	e.gh.addComment(78, 6, "on the other")
	if st := e.i509MustRun(t); st.Applied != 1 || pullFailed(t, st) != 0 || e.mapped(t, "comment", 77) || !e.mapped(t, "comment", 78) {
		t.Errorf("the sync: %+v, want the comment on #6 and nothing of #5", st)
	}
}

// A new issue the database refuses: the issues after it come, comments and
// push run, the status names it and stays an error without a backoff, and the
// first run the database takes it in brings it and its comment.
func TestARefusedIssueDoesNotStopTheProject(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	e, box := i474mSetup(t, "rin", 2)
	accept := e.refuse(t, "refuse-me")
	at := e.gh.nextUpdated()
	e.gh.addIssue(fakeIssue{Number: 20, Updated: at, Title: "Refused", Body: "refuse-me"})
	e.gh.addIssue(fakeIssue{Number: 21, Updated: at.Add(time.Second), Title: "After", Body: "b"})
	e.gh.addIssue(fakeIssue{Number: 22, Updated: at.Add(2 * time.Second), Title: "The page after", Body: "b"})
	e.gh.addComment(920, 20, "on the refused one")
	e.gh.addComment(921, 21, "on the other")
	e.i474mEditIssue(t, 6, "a local text")
	for run := range 2 {
		st, err := e.i509RunOn(e.i474mMgr(e.pool, box))
		if err == nil || !strings.Contains(st.LastError, "issue #20") || pullFailed(t, st) != 1 || st.Aborted || st.BackoffSet {
			t.Errorf("run %d: %+v, want one failed entity, #20, named and no backoff", run, st)
		}
		row, err := store.GetProjectByID(context.Background(), e.pool, e.proj.ID)
		if err != nil {
			t.Fatal(err)
		}
		if n, until, lastErr := e.i474Backoff(t); lastErr != st.LastError || n != 0 || until != nil || row.SyncStatus != "error" {
			t.Errorf("run %d: the project says %q %q, backoff %d %v", run, row.SyncStatus, lastErr, n, until)
		}
		last, err := store.LatestSyncRun(context.Background(), e.pool, e.proj.ID)
		for deadline := time.Now().Add(i452Wait); err == nil && last.Status == "running" && time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
			last, err = store.LatestSyncRun(context.Background(), e.pool, e.proj.ID) // written after the status says that the run ended
		}
		if err != nil || last.Status != "error" || !strings.Contains(string(last.Stats), `"pull_failed": 1`) {
			t.Errorf("run %d: the run's row %+v %v", run, last, err)
		}
	}
	if e.mapped(t, "issue", 20) || !e.mapped(t, "issue", 21) || !e.mapped(t, "issue", 22) || !e.mapped(t, "comment", 921) {
		t.Errorf("the entities around the refused one did not come")
	}
	if got := e.gh.issue(t, 6).Body; got != "a local text" {
		t.Errorf("the push did not run: #6 is %q", got)
	}
	accept()
	if st, err := e.i509RunOn(e.i474mMgr(e.pool, box)); err != nil || pullFailed(t, st) != 0 || !e.mapped(t, "issue", 20) || !e.mapped(t, "comment", 920) {
		t.Errorf("the run after it: %+v %v, want #20 and its comment, and no error", st, err)
	}
	if _, _, lastErr := e.i474Backoff(t); lastErr != "" {
		t.Errorf("the project keeps the error %q", lastErr)
	}
}

// gated counts the mappings the push leaves alone until a pull decided.
func (e i491Env) gated(t *testing.T) int {
	t.Helper()
	n, err := store.GatedCount(context.Background(), e.pool, e.proj.ID, e.proj.Scope)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// A new version of a mapped entity the database refuses: a local change made
// since is not pushed over it, and the pull that can write the version decides
// about the two.
func TestARefusedUpdateIsNotPushedOver(t *testing.T) {
	for _, kind := range []string{entityKindIssue, entityKindComment} {
		for _, edited := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, edited here %v", kind, edited), func(t *testing.T) {
				if testing.Short() {
					t.Skip("integration test")
				}
				e, box := i474mSetup(t, "ru"+kind[:1], 100)
				ent := cutEntity{i491Env: e, kind: kind, n: map[string]int64{entityKindIssue: 5, entityKindComment: 900}[kind]}
				accept := e.refuse(t, "refuse-me")
				ent.remoteEdit(t, "refuse-me, a new version")
				m := e.i474mMgr(e.pool, box)
				push := m.push
				m.push = func(ctx context.Context, p store.ProjectRow, c Forge, r RepoRef, allow func() bool) (PushResult, error) {
					if edited {
						ent.write(t, store.UpdateBlockData{Content: str("a local text")})
					}
					return push(ctx, p, c, r, allow)
				}
				if st, err := e.i509RunOn(m); err == nil || pullFailed(t, st) != 1 || st.Conflicts != 0 || st.Pushed != 0 {
					t.Errorf("the sync: %+v %v", st, err)
				}
				if got := ent.onForge(t); got != "refuse-me, a new version" {
					t.Errorf("the forge holds %q after the push", got)
				}
				if n := e.gated(t); n != 1 {
					t.Errorf("%d mappings wait for a pull, want the one", n)
				}
				accept()
				st, err := e.i509RunOn(e.i474mMgr(e.pool, box))
				if n := e.gated(t); n != 0 {
					t.Errorf("%d mappings still wait for a pull", n)
				}
				if b, flagged := ent.block(t); err != nil || pullFailed(t, st) != 0 || flagged != edited || !edited && b.Content != "refuse-me, a new version" {
					t.Errorf("the run after it: %+v %v, flagged %v, block %q", st, err, flagged, b.Content)
				}
			})
		}
	}
}

// A write that fails once over an entity the forge has not moved, as in a
// deadlock, keeps no local change back.
func TestARefusalOverAnUnmovedEntityHoldsNothing(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	ctx := context.Background()
	e, box := i474mSetup(t, "rou", 100)
	e.i474mEditIssue(t, 5, "a local text")
	e.gh.edit(t, 5, func(*fakeIssue) {}) // a new stamp, the same version
	for _, q := range []string{
		`CREATE FUNCTION test_deadlock() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'once' USING ERRCODE = '40P01'; END $$`,
		`CREATE TRIGGER test_deadlock BEFORE UPDATE ON context_project_sync_map FOR EACH ROW EXECUTE FUNCTION test_deadlock()`,
	} {
		if _, err := e.pool.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	if r := e.pullOn(t, e.pool); len(r.refused) != 1 || r.Conflicts != 0 {
		t.Errorf("the pull: %+v, want the one refusal", r)
	}
	if _, err := e.pool.Exec(ctx, `DROP FUNCTION test_deadlock CASCADE`); err != nil {
		t.Fatal(err)
	}
	if st, err := e.i509RunOn(e.i474mMgr(e.pool, box)); err != nil || st.Pushed != 1 || e.gh.issue(t, 5).Body != "a local text" {
		t.Errorf("the next sync: %+v %v, the forge holds %q", st, err, e.gh.issue(t, 5).Body)
	}
}

// A project deleted while its sync runs ends the run at the first entity.
func TestADeletedProjectEndsThePull(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	ctx := context.Background()
	e := i491Setup(t, "dep", "", fakeIssue{Title: "Crane", Body: "b"})
	if ok, err := store.DeleteProject(ctx, e.pool, e.proj.ID); err != nil || !ok {
		t.Fatalf("delete the project: %v %v", ok, err)
	}
	r, err := e.applier(e.pool).ApplyIssues(ctx, e.proj, []IssueRemote{{Number: 6, Title: "Heron", Body: "b", State: "open", UpdatedAt: time.Now()}})
	if err == nil || len(r.refused) != 0 {
		t.Errorf("the pull of a deleted project: %+v %v, want its end", r, err)
	}
}

// longSync is a project whose first sync takes several runs of three pages, one
// issue each, with issue #2 of 8 refused until accept.
func longSync(t *testing.T, slug string) (e i491Env, accept func(), run func() (SyncStatus, error)) {
	t.Helper()
	e = i491Env{i486Env: i486Setup(t, slug, "")}
	issues := i474Catalog(8)
	issues[1].Body = "refuse-me"
	e.gh = newFakeGitHub(t, 1, quotedNext, issues...)
	return e, e.refuse(t, "refuse-me"), func() (SyncStatus, error) {
		m := e.i509Mgr(e.pool)
		m.pageBound = 3
		return e.i509RunOn(m)
	}
}

// untilWhole runs until a sync ends without an error.
func untilWhole(t *testing.T, run func() (SyncStatus, error)) {
	t.Helper()
	for n := 0; ; n++ {
		if _, err := run(); err == nil {
			return
		} else if n == 12 {
			t.Fatalf("the sync still ends with %v", err)
		}
	}
}

// A comment on an issue an earlier run could not take in, listed by the run that
// reads the rest, comes with the issue.
func TestACommentOnAnIssueRefusedEarlierComesWithIt(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	e, accept, run := longSync(t, "rce")
	for e.count(t, "issue") < 6 {
		if _, err := run(); err == nil {
			t.Fatal("the first sync fits, the test shows nothing")
		}
	}
	e.gh.addComment(100, 2, "on the refused one")
	if st, err := run(); e.count(t, "issue") != 7 || pullFailed(t, st) != 0 || err == nil || !strings.Contains(err.Error(), "an earlier sync") {
		t.Fatalf("the run that reads the rest: %+v %v", st, err)
	}
	accept()
	untilWhole(t, run)
	if !e.mapped(t, "issue", 2) || !e.mapped(t, "comment", 100) {
		t.Errorf("mapped: the issue %v, its comment %v", e.mapped(t, "issue", 2), e.mapped(t, "comment", 100))
	}
}

// The forge can lose everything behind the entity the listing has passed: the
// sync turns back to it all the same.
func TestARefusedEntityIsTriedAgainAfterAnEmptyListing(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	e, accept, run := longSync(t, "rel")
	if _, err := run(); err == nil {
		t.Fatal("the first sync fits, the test shows nothing")
	}
	for n := int64(3); n <= 8; n++ {
		e.gh.remove(t, n, "")
	}
	accept()
	untilWhole(t, run)
	if !e.mapped(t, "issue", 2) {
		t.Error("the refused issue never came")
	}
}

// A listing longer than one run reads is read to its end behind a refused
// entity, and the entity is tried again after that.
func TestARefusedEntityDoesNotHoldALongListing(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	e, accept, run := longSync(t, "rll")
	e.gh.setCommentPages(1)
	for n := range int64(8) {
		body := "c"
		if n == 3 {
			body = "refuse-me"
		}
		e.gh.addComment(100+n, n+1, body) // 101 hangs on the refused issue #2
	}
	done := func() bool { return e.count(t, "issue") == 7 && e.count(t, "comment") == 6 }
	for n := 0; !done(); n++ {
		if n == 12 {
			t.Fatalf("after %d runs: %d issues, %d comments", n, e.count(t, "issue"), e.count(t, "comment"))
		}
		if st, err := run(); err == nil {
			t.Fatalf("run %d: %+v without an error", n, st)
		}
	}
	accept()
	for n := 0; e.count(t, "issue") != 8 || e.count(t, "comment") != 8; n++ {
		if n == 12 {
			t.Fatalf("%d runs after it could be written: %d issues, %d comments", n, e.count(t, "issue"), e.count(t, "comment"))
		}
		_, _ = run()
	}
	untilWhole(t, run)
}

// An entry of a listing the client cannot read is one failed entity.
func TestAnUnreadableEntryDoesNotStopThePull(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	e := i491Setup(t, "uep", "", fakeIssue{Title: "Crane", Body: "b"})
	at := e.gh.issue(t, 5).Updated
	e.gh.addIssue(fakeIssue{Number: 6, Updated: at.Add(time.Second), Title: "Unreadable", Body: "six"})
	e.gh.addIssue(fakeIssue{Number: 7, Updated: at.Add(2 * time.Second), Title: "After", Body: "seven"})
	e.gh.addComment(77, 5, "unreadable")
	e.gh.addComment(78, 5, "after")
	e.gh.setEntry(func(item map[string]any) {
		if item["title"] == "Unreadable" || item["body"] == "unreadable" {
			item["body"] = 6
		}
	})
	for run := range 2 {
		st, err := e.i509Run(e.pool)
		if err == nil || pullFailed(t, st) != 2 || !strings.Contains(st.LastError, "issue #6") || st.BackoffSet {
			t.Errorf("run %d: %+v %v, want the two entries named", run, st, err)
		}
	}
	if !e.mapped(t, "issue", 7) || !e.mapped(t, "comment", 78) {
		t.Errorf("what stands after them did not come")
	}
	e.gh.setEntry(nil)
	if st, err := e.i509Run(e.pool); err != nil || !e.mapped(t, "issue", 6) || !e.mapped(t, "comment", 77) {
		t.Errorf("once they can be read: %+v %v", st, err)
	}
}

// An entry the client cannot read is a version nobody has seen: a local change
// of the entity is not pushed over it.
func TestAnUnreadableEntryIsNotPushedOver(t *testing.T) {
	for _, kind := range []string{entityKindIssue, entityKindComment} {
		t.Run(kind, func(t *testing.T) {
			if testing.Short() {
				t.Skip("integration test")
			}
			e, box := i474mSetup(t, "uo"+kind[:1], 100)
			ent := cutEntity{i491Env: e, kind: kind, n: map[string]int64{entityKindIssue: 5, entityKindComment: 900}[kind]}
			ent.remoteEdit(t, "a new version")
			ent.write(t, store.UpdateBlockData{Content: str("a local text")})
			e.gh.setEntry(func(item map[string]any) {
				if item["body"] == "a new version" {
					item["body"] = 6
				}
			})
			for run := range 2 {
				if st, err := e.i509RunOn(e.i474mMgr(e.pool, box)); err == nil || pullFailed(t, st) != 1 || st.Conflicts != 0 || st.Pushed != 0 {
					t.Errorf("run %d: %+v %v", run, st, err)
				}
			}
			if n := e.gated(t); n != 1 || ent.onForge(t) != "a new version" {
				t.Errorf("%d mappings wait for a pull, the forge holds %q", n, ent.onForge(t))
			}
			e.gh.setEntry(nil)
			if st, err := e.i509RunOn(e.i474mMgr(e.pool, box)); err != nil || st.Conflicts != 1 || e.gated(t) != 0 {
				t.Errorf("once it can be read: %+v %v", st, err)
			}
		})
	}
}

// Where the forge has not moved, the local change goes out with the run that can
// read the entry again. An entry without a number names no mapping: a draft that
// was never pushed (forge id 0) stays what it is.
func TestAnUnreadableEntryHoldsNoOtherPush(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	ctx := context.Background()
	e, box := i474mSetup(t, "uho", 100)
	if err := pgx.BeginFunc(ctx, e.pool, func(tx pgx.Tx) error {
		b, err := store.InsertIssueBlock(ctx, tx, store.IssueFields{Scope: e.proj.Scope, Title: "Draft", Content: "d"}, []string{e.proj.Scope})
		if err != nil {
			return err
		}
		return store.InsertSyncMap(ctx, tx, store.SyncMap{ProjectID: e.proj.ID, EntityKind: entityKindIssue, BlockID: b.ID, BaseHash: "x"})
	}); err != nil {
		t.Fatal(err)
	}
	e.i474mEditIssue(t, 5, "a local text")
	e.gh.edit(t, 5, func(*fakeIssue) {})
	e.gh.addIssue(fakeIssue{Number: 20, Updated: e.gh.issue(t, 5).Updated, Title: "No number", Body: "b"})
	e.gh.addComment(920, 20, "on it")
	e.gh.setEntry(func(item map[string]any) {
		switch item["number"] {
		case int64(5):
			item["body"] = 6
		case int64(20):
			item["number"] = "twenty"
		}
	})
	m := e.i474mMgr(e.pool, box)
	m.push = nil
	if st, err := e.i509RunOn(m); err == nil || pullFailed(t, st) != 2 || e.gated(t) != 1 {
		t.Errorf("the pull: %+v %v, %d mappings wait, want #5's alone", st, err, e.gated(t))
	}
	e.gh.setEntry(nil)
	if st, err := e.i509RunOn(e.i474mMgr(e.pool, box)); err != nil || e.gh.issue(t, 5).Body != "a local text" || e.gated(t) != 0 || !e.mapped(t, "comment", 920) {
		t.Errorf("the next sync: %+v %v, the forge holds %q, the comment came %v", st, err, e.gh.issue(t, 5).Body, e.mapped(t, "comment", 920))
	}
}

// A pull that meets an unreadable version while a push of the entity is on the
// wire holds the next push back: the record of the running one leaves the gate.
func TestAnUnreadableEntryInsideAPushIsNotPushedOver(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	e, box := i474mSetup(t, "uip", 100)
	e.gh.setEntry(func(item map[string]any) {
		if item["body"] == "a version nobody read" {
			item["body"] = 6
		}
	})
	e.i474mEditIssue(t, 5, "the first local text")
	e.gh.seam(nil, func() {
		e.gh.edit(t, 5, func(f *fakeIssue) { f.Body = "a version nobody read" })
		m := e.i474mMgr(e.pool, box)
		m.push = nil
		if st, err := e.i509RunOn(m); err == nil || st.PullFailed != 1 {
			t.Errorf("the pull inside the push: %+v %v", st, err)
		}
		e.i474mEditIssue(t, 5, "the second local text")
	})
	if r := e.pushOn(t, e.pool); r.Pushed != 1 {
		t.Fatalf("the push: %+v", r)
	}
	if r := e.pushOn(t, e.pool); r.Pushed != 0 || e.gh.issue(t, 5).Body != "a version nobody read" {
		t.Errorf("the next push: %+v, the forge holds %q", r, e.gh.issue(t, 5).Body)
	}
	e.gh.setEntry(nil)
	if st, err := e.i509RunOn(e.i474mMgr(e.pool, box)); err != nil || st.Conflicts != 1 {
		t.Errorf("once it can be read: %+v %v, want the flag", st, err)
	}
}

// An entry without a number or an id it can read may be any mapped one: the run
// does not push, and the entry stands first in the next one.
func TestAnUnreadableEntryWithoutANumberHoldsThePush(t *testing.T) {
	for _, kind := range []string{entityKindIssue, entityKindComment} {
		t.Run(kind, func(t *testing.T) {
			if testing.Short() {
				t.Skip("integration test")
			}
			e, box := i474mSetup(t, "uwn"+kind[:1], 100)
			ent := cutEntity{i491Env: e, kind: kind, n: map[string]int64{entityKindIssue: 5, entityKindComment: 900}[kind]}
			ent.remoteEdit(t, "a new version")
			ent.write(t, store.UpdateBlockData{Content: str("a local text")})
			e.gh.setEntry(func(item map[string]any) {
				if item["body"] == "a new version" {
					for _, k := range []string{"number", "id"} {
						if _, ok := item[k]; ok {
							item[k] = "five"
						}
					}
				}
			})
			for run := range 2 {
				if st, err := e.i509RunOn(e.i474mMgr(e.pool, box)); err == nil || pullFailed(t, st) != 1 || st.Pushed != 0 {
					t.Errorf("run %d: %+v %v", run, st, err)
				}
			}
			if got := ent.onForge(t); got != "a new version" {
				t.Errorf("the forge holds %q", got)
			}
			e.gh.setEntry(nil)
			if st, err := e.i509RunOn(e.i474mMgr(e.pool, box)); err != nil || st.Conflicts != 1 {
				t.Errorf("once it can be read: %+v %v, want the flag", st, err)
			}
		})
	}
}

// A listing longer than one run reads ends with a run that has not met the entry
// itself: it knows whether one without a number was among those the listing
// passed, and pushes where none was.
func TestAnUnreadableEntryDoesNotHoldALongListing(t *testing.T) {
	for name, c := range map[string]struct {
		kind, field string
		value       any
		sent        int
	}{
		"an issue without a number": {entityKindIssue, "number", "five", 0},
		"an issue with its number":  {entityKindIssue, "body", 6, 1},
		"a comment without an id":   {entityKindComment, "id", "nine hundred", 0},
	} {
		t.Run(name, func(t *testing.T) {
			if testing.Short() {
				t.Skip("integration test")
			}
			e, box := i474mSetup(t, "uwl", 1)
			e.gh.setCommentPages(1)
			run := func() (SyncStatus, error) {
				m := e.i474mMgr(e.pool, box)
				m.pageBound = 3
				return e.i509RunOn(m)
			}
			ent, last := cutEntity{i491Env: e, kind: c.kind, n: 5}, int64(16)
			if c.kind == entityKindComment {
				ent.n, last = 900, 916
			}
			ent.remoteEdit(t, "a new version")
			for n := last - 6; n <= last; n++ {
				if c.kind == entityKindComment {
					e.gh.addComment(n, 6, "c")
				} else {
					e.gh.addIssue(fakeIssue{Number: n, Updated: e.gh.issue(t, 5).Updated.Add(time.Duration(n) * time.Second), Title: "New", Body: "b"})
				}
			}
			ent.write(t, store.UpdateBlockData{Content: str("a local text")})
			e.i474mEditIssue(t, 7, "another local text")
			e.gh.setEntry(func(item map[string]any) {
				if item["body"] == "a new version" {
					item[c.field] = c.value
				}
			})
			sent := 0
			for n := 0; !e.mapped(t, c.kind, last) || n < 5; n++ {
				if n == 12 {
					t.Fatal("the listing never came to its end")
				}
				st, err := run()
				if err == nil {
					t.Errorf("run %d: %+v without an error", n, st)
				}
				sent += st.Pushed
			}
			if sent != c.sent || ent.onForge(t) != "a new version" {
				t.Errorf("%d pushes, want %d; the forge holds %q", sent, c.sent, ent.onForge(t))
			}
			e.gh.setEntry(nil)
			untilWhole(t, run)
			if _, flagged := ent.block(t); !flagged || ent.onForge(t) != "a new version" || e.gh.issue(t, 7).Body != "another local text" {
				t.Errorf("once it can be read: flagged %v, the forge holds %q and %q", flagged, ent.onForge(t), e.gh.issue(t, 7).Body)
			}
		})
	}
}

// A pull that fetched before the version another one could not take in does not
// open the gate that one shut.
func TestAnOlderFetchLeavesTheGateOfARefusal(t *testing.T) {
	for _, kind := range []string{entityKindIssue, entityKindComment} {
		t.Run(kind, func(t *testing.T) {
			if testing.Short() {
				t.Skip("integration test")
			}
			ctx := context.Background()
			e, _ := i474mSetup(t, "ofg"+kind[:1], 100)
			ent := cutEntity{i491Env: e, kind: kind, n: map[string]int64{entityKindIssue: 5, entityKindComment: 900}[kind]}
			issues, comments := e.fetch(t), e.fetchComments(t)
			accept := e.refuse(t, "refuse-me")
			ent.remoteEdit(t, "refuse-me")
			e.pullAll(t)
			ent.write(t, store.UpdateBlockData{Content: str("a local text")})
			if _, err := e.applier(e.pool).ApplyIssues(ctx, e.proj, issues); err != nil {
				t.Fatal(err)
			}
			e.pullComments(t, comments)
			if r := e.pushOn(t, e.pool); e.gated(t) != 1 || r.Pushed != 0 || ent.onForge(t) != "refuse-me" {
				t.Errorf("%d gated, the push %+v, the forge holds %q", e.gated(t), r, ent.onForge(t))
			}
			accept()
			if r := e.pullAll(t); r.Conflicts != 1 {
				t.Errorf("once it can be written: %+v, want the flag", r)
			}
		})
	}
}

// Nor does it end the flag of a mapping whose block is back at the base.
func TestAnOlderFetchLeavesTheFlagOfARefusal(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	e := i491Setup(t, "off", "", fakeIssue{Title: "Crane", Body: "b"})
	e.edit(t, store.IssueUpdate{Content: str("a local text")})
	e.gh.edit(t, 5, func(f *fakeIssue) { f.Body = "another version" })
	if r := e.pullOn(t, e.pool); r.Conflicts != 1 {
		t.Fatalf("the pull: %+v", r)
	}
	e.edit(t, store.IssueUpdate{Content: str("b")})
	older := e.fetch(t)
	defer e.refuse(t, "refuse-me")()
	e.gh.edit(t, 5, func(f *fakeIssue) { f.Body = "refuse-me" })
	e.pullOn(t, e.pool)
	if _, err := e.applier(e.pool).ApplyIssues(context.Background(), e.proj, older); err != nil {
		t.Fatal(err)
	}
	e.edit(t, store.IssueUpdate{Content: str("a local text")})
	if r := e.pushOn(t, e.pool); r.Pushed != 0 || e.gh.issue(t, 5).Body != "refuse-me" {
		t.Errorf("the push: %+v, the forge holds %q", r, e.gh.issue(t, 5).Body)
	}
}

// Whether the forge moved past the base is asked of the row as it is when the
// version is refused: another instance can have moved it since the page was read.
func TestARefusalIsHeldAgainstTheBaseAsItIs(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	ctx := context.Background()
	e := i491Setup(t, "rab", "", fakeIssue{Title: "Crane", Body: "refuse-me"})
	read, err := store.GetSyncMapsByForge(ctx, e.pool, e.proj.ID, entityKindIssue, []int64{5})
	if err != nil {
		t.Fatal(err)
	}
	e.gh.edit(t, 5, func(f *fakeIssue) { f.Body = "another version" })
	e.pullAll(t)
	e.gh.edit(t, 5, func(f *fakeIssue) { f.Body = "refuse-me" })
	defer e.refuse(t, "refuse-me")()
	if _, err := e.applier(e.pool).applyIssue(ctx, e.proj, resolveIssuePolicy(e.set()), []string{e.proj.Scope}, e.fetch(t)[0], read[5], true); !entityRefused(err) {
		t.Fatalf("the pull over the mapping as it was: %v, want the refusal", err)
	}
	e.edit(t, store.IssueUpdate{Content: str("a local text")})
	if r := e.pushOn(t, e.pool); r.Pushed != 0 || e.gh.issue(t, 5).Body != "refuse-me" {
		t.Errorf("the push: %+v, the forge holds %q", r, e.gh.issue(t, 5).Body)
	}
}

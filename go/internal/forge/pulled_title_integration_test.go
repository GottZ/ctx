//go:build integration

// The title "#<number> <title>" of a pulled issue can be taken in its scope:
// the pull recognises the block of a deleted project as its own, and takes the
// next title beside any other block. It never stops there.
//
//	go test -tags=integration ./internal/forge/ -run 'TestTakenTitle|TestAProjectSetUpAgain|TestTwoInstances' -count=1 -v
package forge

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/GottZ/ctx/internal/store"
)

// other puts an ordinary block onto (issue, title) of the project's scope.
func (e i491Env) other(t *testing.T, title string) {
	t.Helper()
	if _, err := store.UpsertBlock(context.Background(), e.pool, "issue", title, "not an issue", nil, nil, e.proj.Scope, true, store.SensitivityWrite{}, ""); err != nil {
		t.Fatal(err)
	}
}

// issueBlock is the block of issue n.
func (e i491Env) issueBlock(t *testing.T, n int64) *store.Block {
	t.Helper()
	_, _, b := e.i474mBlock(t, "issue", n)
	return b
}

// count counts the live blocks of a type in the project's scope.
func (e i491Env) count(t *testing.T, typeName string) (n int) {
	t.Helper()
	if err := e.pool.QueryRow(context.Background(), `SELECT count(*) FROM context_blocks WHERE scope = $1 AND type_name = $2 AND NOT is_archived`, e.proj.Scope, typeName).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// A new issue and a renamed one take the next title; the ones after them on
// the page come too, and what the push sends carries none of it.
func TestTakenTitleDoesNotStopThePull(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	e := i491Setup(t, "ttp", "", fakeIssue{Title: "Crane", Body: "b"})
	for _, title := range []string{"#5 New", "#6 Taken", "#06 Taken"} {
		e.other(t, title)
	}
	at := e.gh.issue(t, 5).Updated
	e.gh.edit(t, 5, func(f *fakeIssue) { f.Title = "New" })
	e.gh.addIssue(fakeIssue{Number: 6, Updated: at.Add(time.Minute), Title: "Taken", Body: "six"})
	e.gh.addIssue(fakeIssue{Number: 7, Updated: at.Add(2 * time.Minute), Title: "After", Body: "seven"})
	if st := e.i509MustRun(t); st.Applied != 3 || st.Conflicts != 0 {
		t.Fatalf("the sync: %+v, want all three", st)
	}
	for n, want := range map[int64]string{5: "#05 New", 6: "#006 Taken", 7: "#7 After"} {
		if got := e.issueBlock(t, n).Title; got != want {
			t.Errorf("issue #%d is %q, want %q", n, got, want)
		}
	}
	if r := e.pullOn(t, e.pool); r.Applied+r.Conflicts != 0 {
		t.Errorf("the same versions again: %+v, want nothing", r)
	}

	// The number stands before the title a person writes, and before a
	// comment's.
	e.edit(t, store.IssueUpdate{Title: str("Heron")})
	if got := e.issueBlock(t, 5).Title; got != "#05 Heron" {
		t.Errorf("after a local rename: %q", got)
	}
	if r := e.pushOn(t, e.pool); r.Pushed != 1 || e.gh.issue(t, 5).Title != "Heron" {
		t.Errorf("the push of the rename: %+v, the forge holds %q", r, e.gh.issue(t, 5).Title)
	}
	e.gh.addComment(77, 5, "a comment")
	e.pullAll(t)
	if _, _, c := e.i474mBlock(t, "comment", 77); c.Title != "#05.cL1 anon" {
		t.Errorf("the comment is %q", c.Title)
	}

	// An edit beside the title leaves it, also where the plain number became
	// free; a new title takes that.
	if _, err := e.pool.Exec(context.Background(), `UPDATE context_blocks SET is_archived = true WHERE title = '#6 Taken'`); err != nil {
		t.Fatal(err)
	}
	e.gh.edit(t, 6, func(f *fakeIssue) { f.Body = "six, edited" })
	e.gh.edit(t, 5, func(f *fakeIssue) { f.Title = "Ibis" })
	e.pullOn(t, e.pool)
	if a, b := e.issueBlock(t, 6), e.issueBlock(t, 5); a.Title != "#006 Taken" || a.Content != "six, edited" || b.Title != "#5 Ibis" {
		t.Errorf("after the next edits: %q %q and %q", a.Title, a.Content, b.Title)
	}
}

// Nor is an issue block under the title taken for the issue's own when it is a
// local one that was renamed, or another project's.
func TestTakenTitleOfAnotherIssue(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	ctx := context.Background()
	e := i491Setup(t, "tto", "", fakeIssue{Title: "Crane", Body: "b"})
	other, _, err := store.CreateProject(ctx, e.pool, store.CreateProjectParams{TenantID: e.proj.TenantID, ScopeName: "tto:other", Identity: "github:a/tto-other"})
	if err != nil {
		t.Fatal(err)
	}
	five := e.id(t)
	if _, err := e.pool.Exec(ctx, `UPDATE context_project_sync_map SET project_id = $2::uuid WHERE block_id = $1::uuid`, five, other.ID); err != nil {
		t.Fatal(err)
	}
	var six *store.Block
	if err := pgx.BeginFunc(ctx, e.pool, func(tx pgx.Tx) (err error) {
		six, err = store.InsertIssueBlock(ctx, tx, store.IssueFields{Scope: e.proj.Scope, Title: "local", Content: "a local issue"}, []string{e.proj.Scope})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.UpdateBlock(ctx, e.pool, six.ID, store.UpdateBlockData{Title: str("#6 Heron")}, []string{e.proj.Scope}); err != nil {
		t.Fatal(err)
	}
	e.gh.addIssue(fakeIssue{Number: 6, Updated: e.gh.issue(t, 5).Updated, Title: "Heron", Body: "six"})
	if r := e.pullOn(t, e.pool); r.Applied != 2 || len(r.refused) != 0 {
		t.Fatalf("the pull: %+v, want both issues made", r)
	}
	if a, b := e.issueBlock(t, 5), e.issueBlock(t, 6); a.ID == five || b.ID == six.ID || a.Title != "#05 Crane" || b.Title != "#06 Heron" {
		t.Errorf("issue #5 is %q in block %s, #6 %q in %s", a.Title, a.ID, b.Title, b.ID)
	}
}

// A project deleted and set up again in its scope finds the blocks of its
// first pull and goes on with them: one block per issue and comment, in sync
// where both sides agree, flagged where they do not.
func TestAProjectSetUpAgainGoesOnWithItsBlocks(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	ctx := context.Background()
	e := i491Setup(t, "psa", "", fakeIssue{Title: "Crane", Body: "b"})
	at := e.gh.issue(t, 5).Updated
	e.gh.addIssue(fakeIssue{Number: 6, Updated: at, Title: "Heron", Body: longBody})
	e.gh.addIssue(fakeIssue{Number: 7, Updated: at, Title: "Ibis", Body: "seven"})
	e.gh.addComment(77, 5, "a comment")
	e.gh.addComment(78, 6, longBody)
	e.i509MustRun(t)
	type entity struct {
		kind string
		n    int64
	}
	ids := map[entity]string{{"issue", 5}: "", {"issue", 6}: "", {"issue", 7}: "", {"comment", 77}: "", {"comment", 78}: ""}
	for k := range ids {
		ids[k], _, _ = e.i474mBlock(t, k.kind, k.n)
	}
	e.other(t, "#8 Later")
	e.i474mEditIssue(t, 7, "a local text nobody pushed")

	if ok, err := store.DeleteProject(ctx, e.pool, e.proj.ID); err != nil || !ok {
		t.Fatalf("delete the project: %v %v", ok, err)
	}
	if err := e.pool.QueryRow(ctx, `INSERT INTO context_projects (tenant_id, scope, identity) VALUES ($1::uuid, $2, 'manual:again') RETURNING id::text`,
		e.proj.TenantID, e.proj.Scope).Scan(&e.proj.ID); err != nil {
		t.Fatal(err)
	}
	e.gh.addIssue(fakeIssue{Number: 8, Updated: at.Add(time.Hour), Title: "Later", Body: "eight"})
	st := e.i509MustRun(t)
	if st.Applied != 1 || st.Conflicts != 1 {
		t.Errorf("the first sync of the new project: %+v, want the one new issue and the one flag", st)
	}
	for k, want := range ids {
		if id, flagged, _ := e.i474mBlock(t, k.kind, k.n); id != want || flagged != (k == entity{"issue", 7}) {
			t.Errorf("%s %d: block %s, flagged %v, want its block %s", k.kind, k.n, id, flagged, want)
		}
	}
	if b := e.issueBlock(t, 7); b.Content != "a local text nobody pushed" {
		t.Errorf("the unpushed text became %q", b.Content)
	}
	if b := e.issueBlock(t, 8); b.Title != "#08 Later" {
		t.Errorf("the new issue is %q", b.Title)
	}
	if i, c := e.count(t, "issue"), e.count(t, "comment"); i != 4 || c != 2 {
		t.Errorf("%d issues and %d comments, want 4 and 2", i, c)
	}
	if st := e.i509MustRun(t); st.Applied+st.Conflicts != 0 {
		t.Errorf("the next sync: %+v, want nothing", st)
	}
}

// A block mapped again is not pushed before the pull has decided over it, as
// after a process that ended between the two.
func TestAProjectSetUpAgainPushesNothingBeforeThePull(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	ctx := context.Background()
	e := i491Setup(t, "psp", "", fakeIssue{Title: "Crane", Body: "b"})
	id := e.id(t)
	if _, err := e.pool.Exec(ctx, `DELETE FROM context_project_sync_map WHERE block_id = $1::uuid`, id); err != nil {
		t.Fatal(err)
	}
	if err := pgx.BeginFunc(ctx, e.pool, func(tx pgx.Tx) error {
		_, err := store.MapLeftBlock(ctx, tx, store.SyncMap{ProjectID: e.proj.ID, EntityKind: entityKindIssue, ForgeID: 5}, id)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	e.edit(t, store.IssueUpdate{Content: str("a local text")})
	if r := e.pushOn(t, e.pool); r.Pushed != 0 || e.gh.issue(t, 5).Body != "b" {
		t.Errorf("the push before the pull: %+v, the forge holds %q", r, e.gh.issue(t, 5).Body)
	}
	if r := e.pullOn(t, e.pool); r.Conflicts != 1 {
		t.Errorf("the pull: %+v, want the flag", r)
	}
}

// Two instances that list a new issue and its comment at once make one block
// of each.
func TestTwoInstancesPullANewIssueOnce(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	ctx := context.Background()
	e := i491Setup(t, "tip", "", fakeIssue{Title: "Crane", Body: "b"})
	at := e.gh.issue(t, 5).Updated
	issues := []IssueRemote{{Number: 6, Title: "Heron", Body: "six", State: "open", UpdatedAt: at}}
	comments := []CommentRemote{{ID: 77, IssueNumber: 5, Body: "a comment", UpdatedAt: at}}

	// Both have read that nothing is mapped when they come to write: the
	// blocks table keeps them out until both wait for it.
	hold, err := e.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = hold.Rollback(ctx) }()
	if _, err := hold.Exec(ctx, `LOCK TABLE context_blocks IN SHARE ROW EXCLUSIVE MODE`); err != nil {
		t.Fatal(err)
	}
	errs := make(chan error, 4)
	for range 2 {
		a := e.applier(e.otherInstance(t))
		go func() { _, err := a.ApplyIssues(ctx, e.proj, issues); errs <- err }()
		go func() { _, err := a.ApplyComments(ctx, e.proj, comments); errs <- err }()
	}
	watch := e.otherInstance(t)
	for deadline := time.Now().Add(i452Wait); ; time.Sleep(5 * time.Millisecond) {
		var waiting int
		if err := watch.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting == 4 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d of 4 writers wait", waiting)
		}
	}
	if err := hold.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	for range 4 {
		if err := <-errs; err != nil {
			t.Errorf("a pull: %v", err)
		}
	}
	if i, c := e.count(t, "issue"), e.count(t, "comment"); i != 2 || c != 1 {
		t.Errorf("%d issues and %d comments, want 2 and 1", i, c)
	}
}

//go:build integration

// Issue #452: a push-create records the version it sent. An edit that commits
// while the create is on the wire, and a state the create could not send, stay
// push candidates.
//
//	go test -tags=integration ./internal/forge/ -run TestPushCreateKeepsWhatItDidNotSend -count=1 -v
package forge

import (
	"context"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/store"
)

// afterCreate is a forge that runs after() between a create and its answer.
type afterCreate struct {
	Forge
	after func()
}

func (f afterCreate) CreateIssue(ctx context.Context, repo RepoRef, c IssueCreate) (int64, *time.Time, error) {
	n, at, err := f.Forge.CreateIssue(ctx, repo, c)
	f.after()
	return n, at, err
}

func (f afterCreate) CreateComment(ctx context.Context, repo RepoRef, issue int64, body string) (int64, *time.Time, error) {
	n, at, err := f.Forge.CreateComment(ctx, repo, issue, body)
	f.after()
	return n, at, err
}

func TestPushCreateKeepsWhatItDidNotSend(t *testing.T) {
	ctx := context.Background()
	push := func(t *testing.T, e i491Env, allow func() bool, after func()) PushResult {
		t.Helper()
		res, err := NewPusher(e.pool, e.reg.SnapshotForTenant).PushProject(ctx, e.proj, afterCreate{e.gh.client(), after}, e.gh.repo(), allow)
		if err != nil {
			t.Fatalf("push: %v", err)
		}
		return res
	}
	edit := func(t *testing.T, e i491Env, id, body string) {
		t.Helper()
		tx, err := e.pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		if _, err := store.UpdateIssueBlock(ctx, tx, id, store.IssueUpdate{Content: str(body)}, nil, []string{e.proj.Scope}); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
	}
	t.Run("an issue edited during its create", func(t *testing.T) {
		e := i491Setup(t, "i452cri", "", fakeIssue{Title: "Crane", Body: "forge body"})
		id := seedLocalIssue(t, e.pool, e.proj, 1, "Fresh", "draft body")
		if r := push(t, e, alwaysAllow, func() { edit(t, e, id, "edited meanwhile") }); r.Pushed != 1 {
			t.Fatalf("push: %+v", r)
		}
		n, _, _ := mapByBlock(t, e.pool, id)
		if got := withoutMark(e.gh.issue(t, n).Body); got != "draft body" {
			t.Fatalf("precondition: the create sent %q", got)
		}
		e.pushOn(t, e.pool)
		if got := e.gh.issue(t, n).Body; got != "edited meanwhile" {
			t.Errorf("after the next run the forge holds %q, want the edit", got)
		}
		if r := e.pushOn(t, e.pool); r.Pushed != 0 {
			t.Errorf("a third run: %+v, want nothing left to push", r)
		}
	})
	t.Run("a comment edited during its create", func(t *testing.T) {
		e := i491Setup(t, "i452crc", "", fakeIssue{Title: "Crane", Body: "forge body"})
		cid := seedLocalComment(t, e.pool, e.proj, e.id(t), "#5.cL1", "local comment")
		if r := push(t, e, alwaysAllow, func() { edit(t, e, cid, "edited meanwhile") }); r.Pushed != 1 {
			t.Fatalf("push: %+v", r)
		}
		n, _, _ := mapByBlock(t, e.pool, cid)
		e.pushOn(t, e.pool)
		if got := e.gh.comment(t, n).Body; got != "edited meanwhile" {
			t.Errorf("after the next run the forge holds %q, want the edit", got)
		}
		if r := e.pushOn(t, e.pool); r.Pushed != 0 {
			t.Errorf("a third run: %+v, want nothing left to push", r)
		}
	})
	t.Run("a closed issue whose close found no token", func(t *testing.T) {
		e := i491Setup(t, "i452crx", "", fakeIssue{Title: "Crane", Body: "forge body"})
		id := seedLocalIssue(t, e.pool, e.proj, 1, "Fresh", "draft body")
		e.move(t, id, "done")
		tokens := 1
		allow := func() bool { tokens--; return tokens >= 0 }
		if r := push(t, e, allow, func() {}); r.Pushed != 1 || !r.Throttled {
			t.Fatalf("push: %+v, want the create sent and the close held back", r)
		}
		n, _, _ := mapByBlock(t, e.pool, id)
		if got := e.gh.issue(t, n).State; got != "open" {
			t.Fatalf("precondition: the issue is %s", got)
		}
		e.pushOn(t, e.pool)
		if got := e.gh.issue(t, n).State; got != "closed" {
			t.Errorf("after the next run the issue is %s, want it closed", got)
		}
	})
}

// TestPushListsNoGatedMapping: the gate of a remote resolution (synced_at
// 'infinity') is no version, and the filter that asks for another version than
// the recorded one does not list a block behind it.
func TestPushListsNoGatedMapping(t *testing.T) {
	ctx := context.Background()
	e := i491Setup(t, "i452gate", "", fakeIssue{Title: "Crane", Body: "forge body"})
	e.edit(t, store.IssueUpdate{Title: str("Crane, edited")})
	listed := func() int {
		t.Helper()
		c, err := store.ListIssuePushCandidates(ctx, e.pool, e.proj.ID, 10)
		if err != nil {
			t.Fatal(err)
		}
		return len(c)
	}
	if n := listed(); n != 1 {
		t.Fatalf("precondition: %d candidates, want the edited issue", n)
	}
	for at, want := range map[string]int{"infinity": 0, "-infinity": 1} {
		if _, err := e.pool.Exec(ctx, `UPDATE context_project_sync_map SET synced_at = $2::timestamptz WHERE block_id = $1::uuid`, e.id(t), at); err != nil {
			t.Fatal(err)
		}
		if n := listed(); n != want {
			t.Errorf("synced_at %s: %d candidates, want %d", at, n, want)
		}
	}
}

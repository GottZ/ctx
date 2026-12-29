//go:build integration

// A push creates an entity at the forge once (issue #509): its number is
// recorded with the create, whatever becomes of what follows it.
//
//	go test -tags=integration ./internal/forge/ -run 'CreatedOnce' -count=1 -v
package forge

import (
	"context"
	"net/http"
	"testing"
	"time"
)

// The close of a closed draft is refused: every run whose close failed created
// the issue once more.
func TestAClosedDraftIsCreatedOnceWhateverBecomesOfItsClose(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		goesOn bool // the pass goes on behind the refused close
	}{
		{"the token may not close", http.StatusForbidden, false},
		{"404", http.StatusNotFound, false},
		{"refused as sent", http.StatusUnprocessableEntity, true},
		{"rate limit", http.StatusTooManyRequests, false},
		{"the forge fails", http.StatusBadGateway, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, m := notTakenEnv(t, "pcd")
			id := seedLocalIssue(t, e.pool, e.proj, 1, "Kettle", "draft body")
			e.move(t, id, "done")
			e.gh.refuse("issues/7", tc.status)
			for run := range 3 {
				st, err := e.i509RunOn(m)
				if tc.goesOn && st.PushRefused != 1 {
					t.Errorf("run %d: %d refused, want the close noted for the version the create left", run+1, st.PushRefused)
				}
				if n := e.gh.titled("Kettle"); n != 1 || err == nil {
					t.Fatalf("run %d: %d COPIES of the draft at the forge (%+v %v)", run+1, n, st, err)
				}
				// From the second run on the close is the last of the edits.
				if on := e.gh.issue(t, 5).Body == "edited here"; on != (tc.goesOn || run > 0) {
					t.Errorf("run %d: the edit behind it was sent: %v", run+1, on)
				}
			}
			if n, _, _ := mapByBlock(t, e.pool, id); n != 7 || blockTitle(t, e.pool, id) != "#7 Kettle" {
				t.Errorf("the draft is mapped to #%d as %q", n, blockTitle(t, e.pool, id))
			}
			e.gh.refuse("issues/7", 0)
			if st, err := e.i509RunOn(m); err != nil || e.gh.issue(t, 7).State != "closed" || e.gh.titled("Kettle") != 1 {
				t.Errorf("the run once the forge takes the close: %+v %v, #7 is %s", st, err, e.gh.issue(t, 7).State)
			}
		})
	}
}

// Two instances list one draft at once: the second leaves it alone, while the
// first one's POST is on the wire and once it is recorded.
func TestTwoInstancesCreateADraftOnce(t *testing.T) {
	for _, kind := range []string{entityKindIssue, entityKindComment} {
		t.Run(kind, func(t *testing.T) {
			e := i491Setup(t, "pti", "", fakeIssue{Title: "Crane", Body: "five"})
			var id string
			if kind == entityKindIssue {
				id = seedLocalIssue(t, e.pool, e.proj, 1, "Kettle", "draft body")
			} else {
				id = seedLocalComment(t, e.pool, e.proj, e.id(t), "#5.cL1", "draft body")
			}
			other := e.otherInstance(t)
			var second PushResult
			first, err := NewPusher(e.pool, e.reg.SnapshotForTenant).PushProject(context.Background(), e.proj, afterCreate{e.gh.client(), func() {
				second = e.pushOn(t, other)
			}}, e.gh.repo(), alwaysAllow)
			if n := e.gh.titled("Kettle") + len(e.gh.posted("draft body")); n != 1 {
				t.Errorf("CREATED TWICE: %d of the draft at the forge", n)
			}
			if err != nil || first.Pushed != 1 || second.Pushed != 0 || second.Skipped != 1 {
				t.Errorf("the push: %+v %v, the other instance's: %+v", first, err, second)
			}
			if n, _, _ := mapByBlock(t, e.pool, id); n == 0 {
				t.Error("the block is still a draft")
			}
		})
	}
}

// The session that holds the push lock ends while the POST is on the wire, and the
// finalize on it with it: the number is recorded on another connection.
func TestADraftWhosePushSessionEndsIsCreatedOnce(t *testing.T) {
	ctx := context.Background()
	for _, kind := range []string{entityKindIssue, entityKindComment} {
		t.Run(kind, func(t *testing.T) {
			e := i491Setup(t, "pts", "", fakeIssue{Title: "Crane", Body: "five"})
			var id string
			if kind == entityKindIssue {
				id = seedLocalIssue(t, e.pool, e.proj, 1, "Kettle", "draft body")
			} else {
				id = seedLocalComment(t, e.pool, e.proj, e.id(t), "#5.cL1", "draft body")
			}
			const held = ` FROM pg_locks WHERE locktype = 'advisory' AND classid = hashtext('ctx:forge-push')::oid
				AND database = (SELECT oid FROM pg_database WHERE datname = current_database())`
			_, err := NewPusher(e.pool, e.reg.SnapshotForTenant).PushProject(ctx, e.proj, afterCreate{e.gh.client(), func() {
				var ended int
				if err := e.pool.QueryRow(ctx, `SELECT count(pg_terminate_backend(pid))`+held).Scan(&ended); err != nil || ended != 1 {
					t.Errorf("%d push sessions ended: %v", ended, err)
				}
				for left := 1; left > 0; time.Sleep(time.Millisecond) {
					if err := e.pool.QueryRow(ctx, `SELECT count(*)`+held).Scan(&left); err != nil {
						t.Error(err)
						return
					}
				}
			}}, e.gh.repo(), alwaysAllow)
			if err == nil {
				t.Error("the push whose session ended reports no error")
			}
			if n, _, _ := mapByBlock(t, e.pool, id); n == 0 {
				t.Error("the number is not recorded")
			}
			e.pushOn(t, e.pool)
			if n := e.gh.titled("Kettle") + len(e.gh.posted("draft body")); n != 1 {
				t.Errorf("%d COPIES of the draft at the forge", n)
			}
		})
	}
}

// The database does not take the finalize: the block's new title is another
// block's already. The number is recorded all the same.
func TestADraftWhoseRenameFailsIsCreatedOnce(t *testing.T) {
	e, m := notTakenEnv(t, "pcf")
	id := seedLocalIssue(t, e.pool, e.proj, 1, "Kettle", "draft body")
	e.other(t, "#7 Kettle")
	if st, err := e.i509RunOn(m); err == nil {
		t.Fatalf("the run whose rename fails: %+v", st)
	}
	for range 2 {
		if st, err := e.i509RunOn(m); err != nil {
			t.Errorf("a run after it: %+v %v", st, err)
		}
	}
	if n := e.gh.titled("Kettle"); n != 1 {
		t.Errorf("%d COPIES of the draft at the forge", n)
	}
	if n, _, _ := mapByBlock(t, e.pool, id); n != 7 {
		t.Errorf("the draft is mapped to #%d", n)
	}
}

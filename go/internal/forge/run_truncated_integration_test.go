//go:build integration

// Issue #474, the deadline's bookkeeping: a run that its deadline or a leg's
// page bound cut is not a failure at the forge. Before, both went through
// handleWireError: each bumped backoff_n and pushed backoff_until out (1, 2,
// 4, 8, 16 min …) although every such run moved the cursor on — a first sync
// that never fits one run stood at backoff_n 6 when it was done. A deadline
// during the token read wrote nothing to the project row, and a run whose
// work was all done when the deadline passed is a success.
//
// The rule (SyncManager.truncated): a run a bound cut leaves the bound in
// last_error (sync_status error); where it moved on — a fetch cursor past
// where it started, an entity applied or pushed — backoff_n goes to 0 and
// backoff_until is cleared, as for a success; where it did not, the backoff
// grows as for a wire error, so a forge that answers nothing is not run
// against back to back.
//
//	go test -tags=integration ./internal/forge/ -run 'TestATruncatedRun|TestADeadlineThatGetsNothing|TestADeadlineThatEndsTheTokenReadIsRecorded|TestARunWhoseWorkWasDone' -count=1 -v
package forge

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/store"
)

// i474Moved is how far the first sync has come: the saved fetch cursor and
// the issues mapped.
type i474Moved struct {
	since  time.Time
	mapped int
}

func (e i491Env) i474Moved(t *testing.T) (m i474Moved) {
	t.Helper()
	proj, err := store.GetProjectByID(context.Background(), e.pool, e.proj.ID)
	if err != nil || proj == nil {
		t.Fatalf("project row: %v", err)
	}
	_, m.since, _ = readCursor(proj.SyncCursor)
	if err := e.pool.QueryRow(context.Background(), `SELECT count(*) FROM context_project_sync_map WHERE project_id = $1::uuid`, e.proj.ID).Scan(&m.mapped); err != nil {
		t.Fatal(err)
	}
	return m
}

// i474Backoff reads the project's backoff state as a status read serves it.
func (e i491Env) i474Backoff(t *testing.T) (n int, until *time.Time, lastErr string) {
	t.Helper()
	proj, err := store.GetProjectByID(context.Background(), e.pool, e.proj.ID)
	if err != nil || proj == nil {
		t.Fatalf("project row: %v", err)
	}
	_, _, n = readCursor(proj.SyncCursor)
	if proj.LastError != nil {
		lastErr = *proj.LastError
	}
	return n, proj.BackoffUntil, lastErr
}

func i474Catalog(n int) []fakeIssue {
	t0 := time.Date(2026, 1, 1, 0, 0, 1, 0, time.UTC)
	var issues []fakeIssue
	for i := 1; i <= n; i++ {
		issues = append(issues, fakeIssue{Number: int64(i), Updated: t0.Add(time.Duration(i) * time.Second), Title: fmt.Sprintf("T%d", i), Body: "b"})
	}
	return issues
}

// TestATruncatedRunThatMovesOnGrowsNoBackoff runs a first sync that never
// fits one run until it is done, and reads after every run that a bound cut
// whether that run moved on: then the project has no backoff.
//
// How many pages a run gets through before its deadline is up to the host.
// The deadline case therefore holds the run at the apply of its fourth page
// until the deadline has passed, so a run is cut after three pages; a run
// too slow for even one of them is judged by the other half of the rule (its
// backoff grows), and the next run gets twice the time. With one deadline for
// every host, a loaded one got no page through, and the test took the grown
// backoff for a fault.
func TestATruncatedRunThatMovesOnGrowsNoBackoff(t *testing.T) {
	timeout := 250 * time.Millisecond
	var held atomic.Bool // the run was held at its fourth page
	cases := []struct {
		name  string
		setup func(m *SyncManager)
		bound string
	}{
		{"deadline", func(m *SyncManager) {
			orig, pages := m.applyIssues, 0
			held.Store(false)
			m.applyIssues = func(ctx context.Context, p store.ProjectRow, is []IssueRemote) (ApplyResult, error) {
				if pages++; pages > 3 {
					held.Store(true)
					<-ctx.Done()
				}
				return orig(ctx, p, is)
			}
			m.SetRunTimeout(timeout)
		}, "project.sync.run_timeout"},
		// A leg that reads 3 pages per run (the bound of 1000, scaled down).
		{"page bound", func(m *SyncManager) { m.pageBound = 3 }, "pages in one run"},
		// The same over issues the corpus holds already (a stamp reset's
		// full listing): nothing is applied, only the cursor moves on.
		{"page bound, nothing to apply", func(m *SyncManager) { m.pageBound = 3 }, "pages in one run"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := i491Env{i486Env: i486Setup(t, "rtr"+string(rune('a'+len(c.name)%26))+c.name[:2], "")}
			e.gh = newFakeGitHub(t, 1, quotedNext, i474Catalog(14)...)
			if strings.HasSuffix(c.name, "nothing to apply") {
				if _, err := e.i509Run(e.pool); err != nil {
					t.Fatalf("the first sync: %v", err)
				}
				if _, err := e.resolverOn(e.pool).ResetStamps(context.Background(), e.proj, "", store.AuditStamp{}); err != nil {
					t.Fatalf("stamp reset: %v", err)
				}
			}
			cutAndMoved, stood := 0, 0
			for run := 1; ; run++ {
				before := e.i474Moved(t)
				m := e.i509Mgr(e.pool)
				c.setup(m)
				st, err := e.i509RunOn(m)
				n, until, lastErr := e.i474Backoff(t)
				after := e.i474Moved(t)
				moved := after.since.After(before.since) || after.mapped > before.mapped
				t.Logf("run %d: applied %d, moved on %v, err %v | backoff_n %d backoff_until %v", run, st.Applied, moved, err, n, until)
				if err == nil {
					break
				}
				if !strings.Contains(lastErr, c.bound) {
					t.Fatalf("run %d: last_error %q, want the bound named", run, lastErr)
				}
				if !moved {
					stood++
					if n != stood || until == nil || !st.BackoffSet {
						t.Errorf("run %d got nothing before its bound: backoff_n %d, backoff_until %v, backoff set %v — want the backoff grown to %d", run, n, until, st.BackoffSet, stood)
					}
					if c.name != "deadline" {
						t.Fatalf("run %d met the page bound and did not move on", run)
					}
					if held.Load() {
						t.Fatalf("run %d applied three pages before its deadline and did not move on", run)
					}
					if timeout *= 2; timeout > time.Minute {
						t.Fatalf("no page got through in %s", timeout/2)
					}
					continue
				}
				cutAndMoved, stood = cutAndMoved+1, 0
				if n != 0 || until != nil || st.BackoffSet {
					t.Errorf("run %d moved the cursor on and left backoff_n %d, backoff_until %v, backoff set %v — want 0 and none", run, n, until, st.BackoffSet)
				}
			}
			if got := e.i474Moved(t).mapped; got != 14 {
				t.Errorf("a run without an error left %d of 14 issues mapped", got)
			}
			if cutAndMoved < 2 {
				t.Errorf("%d runs were cut and moved on, want at least 2 — the sync fits one run, the test shows nothing", cutAndMoved)
			}
		})
	}
}

func TestADeadlineThatGetsNothingGrowsTheBackoff(t *testing.T) {
	e := i491Env{i486Env: i486Setup(t, "rtn", "")}
	e.gh = newFakeGitHub(t, 1, quotedNext, i474Catalog(3)...)
	release := make(chan struct{})
	defer close(release)
	e.gh.holdPage(1, release) // the forge answers no page
	for run := 1; run <= 2; run++ {
		m := e.i509Mgr(e.pool)
		m.SetRunTimeout(300 * time.Millisecond)
		st, err := e.i509RunOn(m)
		n, until, lastErr := e.i474Backoff(t)
		if err == nil || !strings.Contains(lastErr, "project.sync.run_timeout") || !st.BackoffSet || n != run || until == nil {
			t.Errorf("run %d that got no page: err %v, last_error %q, backoff set %v, backoff_n %d, until %v — want the deadline named and the backoff grown to %d",
				run, err, lastErr, st.BackoffSet, n, until, run)
		}
	}
}

// TestADeadlineThatEndsTheTokenReadIsRecorded: before, a deadline during
// the token read only finished the run — the project row kept no error and
// no backoff, while every other deadline wrote both.
func TestADeadlineThatEndsTheTokenReadIsRecorded(t *testing.T) {
	e := i491Setup(t, "rtk", "", fakeIssue{Title: "Crane", Body: "forge body"})
	m := e.i509Mgr(e.pool)
	e.i474Token(t, m)
	m.SetRunTimeout(time.Nanosecond)
	if _, err := e.i509RunOn(m); err == nil {
		t.Fatal("the run did not end at its deadline")
	}
	n, until, lastErr := e.i474Backoff(t)
	if !strings.Contains(lastErr, "project.sync.run_timeout") || n != 1 || until == nil {
		t.Errorf("the project row after a deadline in the token read: last_error %q, backoff_n %d, until %v — want the deadline named and the backoff grown (nothing moved)", lastErr, n, until)
	}
}

// TestARunWhoseWorkWasDoneIsASuccess: the last write of the push — a
// comment PATCH — answers only after the deadline passed. The write is let
// finish by design (Pusher.section) and the pass had nothing left: the
// deadline cut nothing, so the run is a success (no error, no backoff).
// Green before the rule too: it pins that the rule leaves such a run alone.
func TestARunWhoseWorkWasDoneIsASuccess(t *testing.T) {
	meetsDeadline(t, 1500*time.Millisecond, runWhoseWorkWasDone)
}

// What the forge refused earlier waits for its turn then and is named, which is no
// deadline that cut something (issue #839).
func TestARunWhoseWorkWasDoneLeavesTheRefusedToTheNext(t *testing.T) {
	meetsDeadline(t, 1500*time.Millisecond, func(t *testing.T, deadline time.Duration) bool {
		e, m := notTakenEnv(t, "rtw6")
		e.gh.refuse("issues/5", http.StatusUnprocessableEntity)
		if st, err := e.i509RunOn(m); err == nil || st.Pushed != 3 || st.PushRefused != 1 {
			t.Fatalf("the first run: %+v %v", st, err)
		}
		_, _, id, _ := readMapping(t, e.pool, e.proj.ID, entityKindComment, 78)
		local := "edited again"
		if _, _, err := store.UpdateBlock(context.Background(), e.pool, id, store.UpdateBlockData{Content: &local}, []string{e.proj.Scope}); err != nil {
			t.Fatal(err)
		}
		m.SetRunTimeout(deadline)
		start := time.Now()
		e.gh.commentSeam(func() { time.Sleep(time.Until(start.Add(deadline + 300*time.Millisecond))) })
		st, _ := e.i509RunOn(m)
		if e.gh.comment(t, 78).Body != local {
			return false
		}
		if st.Aborted || st.Pushed != 1 || st.PushFailed != 0 || st.PushRefused != 1 || strings.Contains(st.LastError, "deadline") {
			t.Errorf("the run: %+v, want the edit sent and the refused one named", st)
		}
		return true
	})
}

func runWhoseWorkWasDone(t *testing.T, deadline time.Duration) (reached bool) {
	e := i491Setup(t, "rtw5", "", fakeIssue{Title: "Crane", Body: "forge body"})
	e.gh.addComment(900, 5, "c900")
	m := e.i509Mgr(e.pool)
	e.i474Token(t, m)
	m.SetPush(NewPusher(e.pool, e.reg.SnapshotForTenant).PushProject)
	if _, err := e.i509RunOn(m); err != nil {
		t.Fatalf("the run that pulls #5 and its comment: %v", err)
	}
	_, _, bid, _ := readMapping(t, e.pool, e.proj.ID, "comment", 900)
	if _, err := e.pool.Exec(context.Background(), `UPDATE context_blocks SET content = 'c900, edited here', updated_at = now() WHERE id = $1::uuid`, bid); err != nil {
		t.Fatal(err)
	}
	m = e.i509Mgr(e.pool)
	e.i474Token(t, m)
	m.SetPush(NewPusher(e.pool, e.reg.SnapshotForTenant).PushProject)
	m.SetRunTimeout(deadline)
	start := time.Now()
	e.gh.commentSeam(func() { time.Sleep(time.Until(start.Add(deadline + 300*time.Millisecond))) })
	st, err := e.i509RunOn(m)
	if err != nil && strings.Contains(err.Error(), "deadline") && e.gh.comment(t, 900).Body == "c900" {
		return false
	}
	if st.Pushed != 1 || e.gh.comment(t, 900).Body != "c900, edited here" {
		t.Fatalf("the run: %+v %v — want the comment PATCH landed", st, err)
	}
	n, until, lastErr := e.i474Backoff(t)
	if err != nil || lastErr != "" || n != 0 || until != nil {
		t.Errorf("a run whose last write answered after the deadline: err %v, last_error %q, backoff_n %d, until %v — want a success", err, lastErr, n, until)
	}
	return true
}

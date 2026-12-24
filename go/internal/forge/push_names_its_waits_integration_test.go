//go:build integration

// What a push leaves unsent is named and counted, and what the forge refuses
// does not take the rate of what stands behind it (issue #839).
//
//	go test -tags=integration ./internal/forge/ -run 'TestRefused|TestAPushOutOfItsRate|TestAWaitingComment' -count=1 -v
package forge

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/store"
)

// asked counts the creates and edits of issues and comments a run sends.
type asked struct {
	Forge
	sent *[]string
}

func (f asked) CreateIssue(ctx context.Context, r RepoRef, in IssueCreate) (int64, *time.Time, error) {
	*f.sent = append(*f.sent, "new "+in.Title)
	return f.Forge.CreateIssue(ctx, r, in)
}

func (f asked) UpdateIssue(ctx context.Context, r RepoRef, n int64, p IssuePatch) (*time.Time, error) {
	*f.sent = append(*f.sent, fmt.Sprintf("issue %d", n))
	return f.Forge.UpdateIssue(ctx, r, n, p)
}

func (f asked) CreateComment(ctx context.Context, r RepoRef, n int64, body string) (int64, *time.Time, error) {
	*f.sent = append(*f.sent, "new comment "+withoutMark(body))
	return f.Forge.CreateComment(ctx, r, n, body)
}

func (f asked) UpdateComment(ctx context.Context, r RepoRef, id int64, body string) (*time.Time, error) {
	*f.sent = append(*f.sent, fmt.Sprintf("comment %d", id))
	return f.Forge.UpdateComment(ctx, r, id, body)
}

// rated runs one sync of e on m whose token has tokens writes left, and answers
// what it sent.
func rated(e i491Env, m *SyncManager, tokens float64) (st SyncStatus, sent []string, err error) {
	at := time.Now()
	m.throttle = &Throttle{buckets: map[string]*tokenBucket{}, burst: tokens, clock: func() time.Time { return at }}
	inner := m.newForge
	m.newForge = func(token string) Forge { return asked{inner(token), &sent} }
	defer func() { m.newForge = inner }()
	st, err = e.i509RunOn(m)
	return st, sent, err
}

// counted is a counter of a run as its readers get it: from the run-state
// forge-sync-status serves, which the run's row has to repeat.
func counted(t *testing.T, e i491Env, st SyncStatus, name string) int {
	t.Helper()
	b, err := json.Marshal(st)
	if err != nil {
		t.Fatal(err)
	}
	var state map[string]any
	if err := json.Unmarshal(b, &state); err != nil {
		t.Fatal(err)
	}
	var row *int
	if err := e.pool.QueryRow(context.Background(), `SELECT (stats->>$2)::int FROM context_project_sync_runs WHERE id = $1::uuid`, st.RunID, name).Scan(&row); err != nil {
		t.Fatal(err)
	}
	n, ok := state[name].(float64)
	if !ok || row == nil || *row != int(n) {
		t.Errorf("%s: the run-state says %v, its row %v", name, state[name], row)
	}
	return int(n)
}

// projectState is the project's sync_status and last_error.
func projectState(t *testing.T, e i491Env) (status, last string) {
	t.Helper()
	if err := e.pool.QueryRow(context.Background(), `SELECT sync_status, COALESCE(last_error, '') FROM context_projects WHERE id = $1::uuid`, e.proj.ID).Scan(&status, &last); err != nil {
		t.Fatal(err)
	}
	return status, last
}

func TestRefusedDraftsDoNotTakeTheRateOfWhatIsBehindThem(t *testing.T) {
	e, m := notTakenEnv(t, "rfd") // four edits
	for i := range 3 {
		seedLocalIssue(t, e.pool, e.proj, i+1, fmt.Sprintf("Kettle %d", i+1), "a new one")
	}
	e.gh.refuse("issues", http.StatusUnprocessableEntity)

	st, sent, err := rated(e, m, 3)
	if err == nil || st.Aborted || st.BackoffSet || st.PushFailed != 3 || len(sent) != 3 {
		t.Fatalf("the first run: %+v %v, sent %q", st, err, sent)
	}
	if n := counted(t, e, st, "push_left"); n != 4 || !strings.Contains(st.LastError, "with 4 written issues and comments left") {
		t.Errorf("the first run leaves the four edits: push_left %d, last_error %q", n, st.LastError)
	}
	if n := counted(t, e, st, "push_refused"); n != 3 {
		t.Errorf("the first run: push_refused %d, want 3", n)
	}

	// The edits come first now, whatever the forge refuses.
	st, sent, _ = rated(e, m, 3)
	if st.Pushed != 3 || st.PushFailed != 0 || slices.ContainsFunc(sent, func(s string) bool { return strings.HasPrefix(s, "new ") }) {
		t.Errorf("STARVED: the second run sent %q: %+v", sent, st)
	}
	if n := counted(t, e, st, "push_left"); n != 1 {
		t.Errorf("the second run: push_left %d, want 1", n)
	}
	if n := counted(t, e, st, "push_refused"); n != 3 || !strings.Contains(st.LastError, "refuses 3 issues and comments") {
		t.Errorf("the second run: push_refused %d, last_error %q", n, st.LastError)
	}
	st, sent, _ = rated(e, m, 3)
	if st.Pushed != 1 || st.PushFailed != 1 || len(sent) != 2 || counted(t, e, st, "push_left") != 0 || strings.Contains(st.LastError, "left") {
		t.Errorf("the third run sent %q: %+v, want the last edit and one refused draft asked again", sent, st)
	}
	turns := []string{sent[len(sent)-1]}

	// One refusal a run, each of the three in its turn.
	for range 2 {
		st, sent, _ = rated(e, m, 30)
		if len(sent) != 1 || st.PushFailed != 1 || counted(t, e, st, "push_refused") != 3 {
			t.Errorf("a later run sent %q: %+v, want one refused draft asked again", sent, st)
		}
		turns = append(turns, sent...)
	}
	if slices.Sort(turns); !slices.Equal(turns, []string{"new Kettle 1", "new Kettle 2", "new Kettle 3"}) {
		t.Errorf("NEVER AGAIN: asked again in three runs: %q", turns)
	}

	// Once the forge takes them all go, in one run.
	e.gh.refuse("issues", 0)
	if st, sent, err := rated(e, m, 30); err != nil || st.Pushed != 3 || len(sent) != 3 || counted(t, e, st, "push_refused") != 0 {
		t.Errorf("the run once the forge takes them sent %q: %+v %v", sent, st, err)
	}
	if status, last := projectState(t, e); status != "idle" || last != "" {
		t.Errorf("the project after it: %s, %q", status, last)
	}
}

// A refusal is about the version that was sent: an edit of the block, another
// base and another repository are sent at once, ahead of what stands refused.
func TestRefusedAsItWasIsSentAtOnceOnceItChanged(t *testing.T) {
	ctx := context.Background()
	for name, change := range map[string]func(t *testing.T, e i491Env, id string){
		"the block": func(t *testing.T, e i491Env, id string) {
			text := "written anew"
			if _, _, err := store.UpdateBlock(ctx, e.pool, id, store.UpdateBlockData{Content: &text}, []string{e.proj.Scope}); err != nil {
				t.Fatal(err)
			}
		},
		"its base": func(t *testing.T, e i491Env, id string) {
			if _, err := e.pool.Exec(ctx, `UPDATE context_project_sync_map SET base_hash = 'other' WHERE block_id = $1::uuid`, id); err != nil {
				t.Fatal(err)
			}
		},
		"the repository": func(t *testing.T, e i491Env, id string) {
			// As the refusal of another repository stands on a draft that stays the
			// project's: the other two refusals are of this one.
			if _, err := e.pool.Exec(ctx, `UPDATE context_project_sync_map SET metadata = jsonb_set(metadata, '{push_refused,repository}', '"another"') WHERE block_id = $1::uuid`, id); err != nil {
				t.Fatal(err)
			}
		},
		"nothing": func(*testing.T, i491Env, string) {},
	} {
		t.Run(name, func(t *testing.T) {
			e, m := notTakenEnv(t, "rfc")
			var last string
			for i := range 3 {
				last = seedLocalIssue(t, e.pool, e.proj, i+1, fmt.Sprintf("Kettle %d", i+1), "a new one")
			}
			e.gh.refuse("issues", http.StatusUnprocessableEntity)
			if st, _, _ := rated(e, m, 30); st.Pushed != 4 || st.PushFailed != 3 {
				t.Fatalf("the first run: %+v", st)
			}
			change(t, e, last)
			_, sent, _ := rated(e, m, 30)
			want := []string{"new Kettle 3", "new Kettle 1"} // in front, then the oldest refusal
			if name == "nothing" {
				want = want[1:]
			}
			if !slices.Equal(sent, want) {
				t.Errorf("the next run sent %q, want %q", sent, want)
			}
		})
	}
}

// New comments on an issue that is gone wait behind its gate. A flagged one does not
// go there, so each of its new comments is asked for again, as one the forge
// refuses, and takes no rate of what is behind it either.
func TestRefusedCommentsOnAFlaggedIssueThatIsGoneDoNotTakeTheRate(t *testing.T) {
	ctx := context.Background()
	e, m := notTakenEnv(t, "rfg")
	_, _, five, _ := readMapping(t, e.pool, e.proj.ID, entityKindIssue, 5)
	if err := store.FlagPushConflict(ctx, e.pool, five, time.Now()); err != nil {
		t.Fatal(err)
	}
	for i := range 3 {
		seedLocalComment(t, e.pool, e.proj, five, fmt.Sprintf("#5.cL%d", i+1), fmt.Sprintf("on what is gone %d", i+1))
	}
	e.gh.remove(t, 5, "")
	e.gh.removeComment(77)
	if st, sent, _ := rated(e, m, 4); st.Pushed != 1 || st.PushFailed != 3 || len(sent) != 4 {
		t.Fatalf("the first run sent %q: %+v", sent, st)
	}
	st, sent, _ := rated(e, m, 3)
	if !slices.Contains(sent, "comment 78") || st.Pushed != 1 {
		t.Errorf("STARVED: the second run sent %q: %+v", sent, st)
	}
}

// More refused drafts than one push lists keep nothing out of the listing.
func TestRefusedDraftsDoNotFillTheListing(t *testing.T) {
	ctx := context.Background()
	e, _ := notTakenEnv(t, "rfl")
	if _, err := e.pool.Exec(ctx, `WITH b AS (
			INSERT INTO context_blocks (category, title, content, scope, type_name, type_source, workflow_status)
			SELECT 'issue', '#L' || i || ' Kettle', 'a new one', $2, 'issue', 'manual', 'backlog' FROM generate_series(1, $3::int) i RETURNING id)
		INSERT INTO context_project_sync_map (project_id, entity_kind, forge_id, block_id, base_hash) SELECT $1::uuid, 'issue', 0, id, 'draftbase' FROM b`,
		e.proj.ID, e.proj.Scope, pushBatchLimit); err != nil {
		t.Fatal(err)
	}
	e.gh.refuse("issues", http.StatusUnprocessableEntity)
	proj, err := store.GetProjectByID(ctx, e.pool, e.proj.ID) // with the repository the first run recorded
	if err != nil {
		t.Fatal(err)
	}
	e.proj = *proj
	// The two edits of the comments go, those of the issues stand behind the drafts.
	if r, err := e.pushOnErr(e.pool); err != nil || r.Failed != pushBatchLimit || r.Left != 2 || !strings.Contains(strings.Join(r.said, " "), "one sync looks at") {
		t.Fatalf("the first push: %+v %v, want the issues' two edits left", r, err)
	}
	if r, err := e.pushOnErr(e.pool); err != nil || e.gh.issue(t, 5).Body != "edited here" || e.gh.issue(t, 6).Body != "edited here" {
		t.Errorf("KEPT OUT: the forge holds %q and %q after the second push: %+v %v", e.gh.issue(t, 5).Body, e.gh.issue(t, 6).Body, r, err)
	}
}

// A run that ends with its token's rate used up says so, and the next one that
// gets to the end does not.
func TestAPushOutOfItsRateSaysWhatItLeaves(t *testing.T) {
	e, m := notTakenEnv(t, "oor") // four edits
	st, _, err := rated(e, m, 3)
	if err == nil || st.Aborted || st.BackoffSet || st.Pushed != 3 || counted(t, e, st, "push_left") != 1 {
		t.Errorf("the run with a rate of three: %+v %v, want one edit left", st, err)
	}
	status, last := projectState(t, e)
	if status != "error" || last != st.LastError || !strings.Contains(last, "with 1 written issues and comments left") {
		t.Errorf("the project: %s, %q", status, last)
	}
	if st, _, err := rated(e, m, 3); err != nil || st.Pushed != 1 || counted(t, e, st, "push_left") != 0 {
		t.Errorf("the next run: %+v %v", st, err)
	}
	if status, last := projectState(t, e); status != "idle" || last != "" {
		t.Errorf("the project after it: %s, %q", status, last)
	}
}

// What another instance's push holds is skipped and not left, and a skip is
// counted once.
func TestAPushOutOfItsRateDoesNotCountWhatItSkipped(t *testing.T) {
	ctx := context.Background()
	e, m := notTakenEnv(t, "oos")
	other, err := e.pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Release()
	if ok, err := store.TryPushLock(ctx, other, e.id(t)); err != nil || !ok {
		t.Fatalf("the push lock of issue 5: %v %v", ok, err)
	}
	st, sent, _ := rated(e, m, 1)
	if !slices.Equal(sent, []string{"issue 6"}) || st.PushSkipped != 1 || counted(t, e, st, "push_left") != 2 {
		t.Errorf("the run sent %q: %+v, want issue 5 skipped and the two comments left", sent, st)
	}
	if _, err := other.Exec(ctx, `SELECT pg_advisory_unlock_all()`); err != nil {
		t.Fatal(err)
	}
}

// A push that ends on an error counts what is still to be sent, also where the end
// was that of its context.
func TestAPushThatEndsOnAnErrorCountsWhatItLeaves(t *testing.T) {
	e, m := notTakenEnv(t, "oer")
	e.gh.refuse("issues/6", http.StatusForbidden)
	if st, sent, err := rated(e, m, 30); err == nil || !st.Aborted || !slices.Equal(sent, []string{"issue 5", "issue 6"}) || counted(t, e, st, "push_left") != 3 {
		t.Errorf("the run whose second edit answers 403 sent %q: %+v %v, want three left", sent, st, err)
	}
	e.gh.refuse("issues/6", 0)
	ctx, end := context.WithCancel(context.Background())
	defer end()
	e.gh.seam(nil, end)
	r, err := NewPusher(e.pool, e.reg.SnapshotForTenant).PushProject(ctx, e.proj, e.gh.client(), e.gh.repo(), alwaysAllow)
	if err == nil || r.Pushed != 1 || r.Left != 2 {
		t.Errorf("the push whose context ended with its first edit: %+v %v, want two left", r, err)
	}
}

// endsWithACreate ends the context of a push with the answer to its next create.
type endsWithACreate struct {
	Forge
	end context.CancelFunc
}

func (f endsWithACreate) CreateIssue(ctx context.Context, r RepoRef, in IssueCreate) (int64, *time.Time, error) {
	defer f.end()
	return f.Forge.CreateIssue(ctx, r, in)
}

// The time of a run ends with the create of an issue the forge had refused: nothing
// was cut, and the comment on it that is left is named.
func TestAPushWhoseTimeEndsWithACreateNamesTheCommentsItLeaves(t *testing.T) {
	for _, comments := range []int{0, 1} {
		e, m := notTakenEnv(t, "oct")
		e.gh.refuse("issues", http.StatusUnprocessableEntity)
		issue := seedLocalIssue(t, e.pool, e.proj, 1, "Kettle", "a new one")
		for i := range comments {
			seedLocalComment(t, e.pool, e.proj, issue, fmt.Sprintf("#L1.cL%d", i+1), "a new comment")
		}
		if st, _, _ := rated(e, m, 30); st.Pushed != 4 || st.PushRefused != 1 {
			t.Fatalf("the first run: %+v", st)
		}
		e.gh.refuse("issues", 0)
		ctx, end := context.WithCancel(context.Background())
		r, err := NewPusher(e.pool, e.reg.SnapshotForTenant).PushProject(ctx, e.proj, endsWithACreate{e.gh.client(), end}, e.gh.repo(), alwaysAllow)
		end()
		if err != nil || r.Pushed != 1 || r.Left != comments || (len(r.said) == 1) != (comments == 1) {
			t.Errorf("with %d comments on it: %+v %v", comments, r, err)
		}
	}
}

// A refused entity whose write ends the run does not keep the others from their
// turn.
func TestRefusedEntityThatEndsTheRunGoesToTheEndOfTheOrder(t *testing.T) {
	e, m := notTakenEnv(t, "rfe")
	e.gh.refuse("issues/comments/77", http.StatusUnprocessableEntity)
	e.gh.refuse("issues/comments/78", http.StatusUnprocessableEntity)
	if st, _, _ := rated(e, m, 30); st.Pushed != 2 || st.PushFailed != 2 {
		t.Fatalf("the first run: %+v", st)
	}
	e.gh.refuse("issues/comments/77", http.StatusForbidden)
	e.gh.refuse("issues/comments/78", 0)
	if st, sent, _ := rated(e, m, 30); !slices.Equal(sent, []string{"comment 77"}) || !st.Aborted {
		t.Fatalf("the second run sent %q: %+v, want it to end at the 403", sent, st)
	}
	if st, sent, _ := rated(e, m, 30); st.Pushed != 1 || !slices.Contains(sent, "comment 78") {
		t.Errorf("NEVER ITS TURN: the third run sent %q: %+v", sent, st)
	}
}

// A new comment whose issue is no issue at the forge, or stands behind the push
// gate, is counted and named by every run that leaves it.
func TestAWaitingCommentIsNamed(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name string
		// issue is what the comment is on; there lets the forge have it.
		issue func(t *testing.T, e i491Env) (id string, there func())
		says  string
	}{
		{"its issue is refused", func(t *testing.T, e i491Env) (string, func()) {
			e.gh.refuse("issues", http.StatusUnprocessableEntity)
			return seedLocalIssue(t, e.pool, e.proj, 1, "Kettle", "a new one"), func() { e.gh.refuse("issues", 0) }
		}, "is not at the forge: 1"},
		{"a pull could not take in the version of its issue", func(t *testing.T, e i491Env) (string, func()) {
			accept := e.refuse(t, "refuse-me")
			e.gh.edit(t, 5, func(it *fakeIssue) { it.Body = "refuse-me, a new version" })
			_, _, five, _ := readMapping(t, e.pool, e.proj.ID, entityKindIssue, 5)
			return five, accept
		}, "behind the push gate: 1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, m := notTakenEnv(t, "wtc")
			if st, _, err := rated(e, m, 30); err != nil || st.Pushed != 4 {
				t.Fatalf("the edits: %+v %v", st, err)
			}
			issue, there := tc.issue(t, e)
			id := seedLocalComment(t, e.pool, e.proj, issue, "#5.cL1", "a new comment")
			for range 2 {
				st, sent, err := rated(e, m, 30)
				if n := counted(t, e, st, "push_waiting"); err == nil || n != 1 || !strings.Contains(st.LastError, tc.says) || !strings.Contains(st.LastError, id) {
					t.Errorf("SILENT: push_waiting %d, last_error %q (%v), want %q and block %s", n, st.LastError, err, tc.says, id)
				}
				if slices.Contains(sent, "new comment a new comment") {
					t.Errorf("the run sent %q", sent)
				}
			}
			there()
			st, sent, err := rated(e, m, 30)
			if err != nil || counted(t, e, st, "push_waiting") != 0 || !slices.Contains(sent, "new comment a new comment") {
				t.Errorf("the run with its issue there sent %q: %+v %v", sent, st, err)
			}
		})
	}
	t.Run("archived", func(t *testing.T) {
		e, m := notTakenEnv(t, "wta")
		e.gh.refuse("issues", http.StatusUnprocessableEntity)
		issue := seedLocalIssue(t, e.pool, e.proj, 1, "Kettle", "a new one")
		id := seedLocalComment(t, e.pool, e.proj, issue, "#L1.cL1", "a new comment")
		if _, err := store.DeleteBlock(ctx, e.pool, issue, []string{e.proj.Scope}); err != nil {
			t.Fatal(err)
		}
		if st, _, err := rated(e, m, 30); err == nil || counted(t, e, st, "push_waiting") != 1 {
			t.Errorf("a comment whose issue is archived and was never sent: %+v %v", st, err)
		}
		if _, err := store.DeleteBlock(ctx, e.pool, id, []string{e.proj.Scope}); err != nil {
			t.Fatal(err)
		}
		if st, _, err := rated(e, m, 30); err != nil || counted(t, e, st, "push_waiting") != 0 {
			t.Errorf("once it is archived: %+v %v", st, err)
		}
	})
}

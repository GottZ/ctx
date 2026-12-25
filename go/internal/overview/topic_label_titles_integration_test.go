//go:build integration

// Issue #452, topic label 4b: a name is read off the titles of the core's
// blocks, so it is out of date when one of them changes, though the core is the
// same set of blocks.
//
//	go test -tags=integration ./internal/overview/ -run TestTopicLabelTitles -count=1 -v
package overview

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/llm"
	"github.com/GottZ/ctx/internal/promptguard"
	"github.com/GottZ/ctx/internal/testdb"
	"github.com/GottZ/ctx/internal/topiclabel"
)

func TestTopicLabelTitles(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	const scope = "i452titles"
	topic, _ := i452Generations(t, pool, scope, "internal")
	var ids []string
	if err := pool.QueryRow(ctx, `SELECT core_blocks::text[] FROM graph_cluster_node WHERE topic_id = $1::uuid`, topic).Scan(&ids); err != nil || len(ids) < 2 {
		t.Fatalf("core %v: %v", ids, err)
	}
	var members []string
	if err := pool.QueryRow(ctx, `SELECT array_agg(block_id::text ORDER BY block_id) FROM graph_cluster_member WHERE scope = $1`, scope).Scan(&members); err != nil {
		t.Fatal(err)
	}
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	calls := 0
	var during func()
	chat := func(context.Context, topiclabel.Deps, backends.Sensitivity, string, string, []string, *llm.Archive, promptguard.Report) (string, string, error) {
		calls++
		if during != nil {
			during()
		}
		return `{"label":"Harbour logistics"}`, "fake-model", nil
	}
	// step rebuilds the same core, reads the label state and lets the arm tick.
	step := func(what string, wantStale bool) {
		t.Helper()
		w3Run(t, pool, scope, 45*24*time.Hour, w3Group{members: members})
		a := i452AnchorOf(t, pool, topic)
		if a.stale != wantStale || a.anchor != "" && a.anchor != a.nodeHash {
			t.Errorf("%s: %+v, want the same core and stale %v", what, a, wantStale)
		}
		before := calls
		topiclabel.Run(ctx, i452LabelDeps(pool, chat, false), []string{scope})
		if called := calls > before; called != wantStale {
			t.Errorf("%s: the model was asked: %v, want %v", what, called, wantStale)
		}
	}
	step("a topic nobody named", true)
	step("nothing changed", false)
	exec(`UPDATE context_blocks SET title = title || ' renamed' WHERE id = $1`, ids[0])
	step("a core block renamed", true)
	step("nothing changed since the second name", false)
	exec(`UPDATE context_blocks SET content = 'another content', tags = '{moved}' WHERE id = $1`, ids[0])
	step("a core block's content and tags changed", false)

	// A title that changes while the model answers is not in the name.
	during = func() { exec(`UPDATE context_blocks SET title = title || ' meanwhile' WHERE id = $1`, ids[1]) }
	exec(`UPDATE context_blocks SET title = title || ' again' WHERE id = $1`, ids[0])
	step("renamed again, and another one during the call", true)
	during = nil
	step("the rename of the last call", true)

	// The attempts start again for changed titles as for another core.
	exec(`UPDATE graph_cluster_topic SET label_attempts = 3 WHERE topic_id = $1::uuid`, topic)
	exec(`UPDATE context_blocks SET title = 'last title' WHERE id = $1`, ids[1])
	step("renamed after three failed attempts", true)

	// A name from before migration 210 says nothing of its titles.
	exec(`UPDATE graph_cluster_topic SET label_title_blocks = NULL, label_title_hash = NULL WHERE topic_id = $1::uuid`, topic)
	exec(`UPDATE context_blocks SET title = 'after an old name' WHERE id = $1`, ids[1])
	step("a name without its titles", false)

	// The quiesce of a credentials core is final for the core.
	exec(`UPDATE context_blocks SET sensitivity = 'credentials' WHERE id = ANY($1::uuid[])`, members)
	exec(`UPDATE graph_cluster_topic SET label_stale = true, label_title_blocks = $2::uuid[], label_title_hash = 'x' WHERE topic_id = $1::uuid`, topic, ids)
	topiclabel.Run(ctx, i452LabelDeps(pool, chat, true), []string{scope})
	w3Run(t, pool, scope, 45*24*time.Hour, w3Group{members: members})
	if a := i452AnchorOf(t, pool, topic); a.stale {
		t.Errorf("a quiesced topic is stale after the next rebuild: %+v", a)
	}
}

// TestTopicLabelRefusedNameWaitsForAnotherInput (issue #536): a name the
// screening refused three times is not asked for again by the next rebuild of
// the same core with the same titles, and is by one with another title. A call
// that failed says nothing of the input: the next rebuild gives its attempt back,
// also beside a refusal of the same input.
func TestTopicLabelRefusedNameWaitsForAnotherInput(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	const scope = "i536refused"
	topic, _ := i452Generations(t, pool, scope, "internal")
	var ids, members []string
	if err := pool.QueryRow(ctx, `SELECT core_blocks::text[] FROM graph_cluster_node WHERE topic_id = $1::uuid`, topic).Scan(&ids); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `SELECT array_agg(block_id::text ORDER BY block_id) FROM graph_cluster_member WHERE scope = $1`, scope).Scan(&members); err != nil {
		t.Fatal(err)
	}
	calls := 0
	var answer string
	var failure error
	chat := func(context.Context, topiclabel.Deps, backends.Sensitivity, string, string, []string, *llm.Archive, promptguard.Report) (string, string, error) {
		calls++
		return answer, "fake-model", failure
	}
	// step rebuilds the same core, lets the arm tick n times and counts its calls.
	step := func(what string, n, want int) {
		t.Helper()
		w3Run(t, pool, scope, 45*24*time.Hour, w3Group{members: members})
		calls = 0
		for range n {
			topiclabel.Run(ctx, i452LabelDeps(pool, chat, false), []string{scope})
		}
		if calls != want {
			t.Errorf("%s: %d calls, want %d (%+v)", what, calls, want, i452AnchorOf(t, pool, topic))
		}
	}
	rename := func(title string) {
		t.Helper()
		if _, err := pool.Exec(ctx, `UPDATE context_blocks SET title = $2 WHERE id = $1`, ids[0], title); err != nil {
			t.Fatal(err)
		}
	}
	for _, named := range []bool{false, true} {
		what := map[bool]string{false: "nobody named it", true: "named before"}[named]
		if named {
			answer = `{"label":"Harbour logistics"}`
			rename("the title of the name")
			step(what, 2, 1)
			rename("a title after the name")
		}
		answer = "no label at all"
		step(what+", refused twice", 2, 2)
		step(what+", the same input", 4, 1) // the third attempt
		step(what+", the same input again", 4, 0)
		if a := i452AnchorOf(t, pool, topic); !a.stale {
			t.Errorf("%s: a topic whose name was refused is not stale: %+v", what, a)
		}
		rename("a title before an outage, " + what)
		step(what+", refused once", 1, 1)
		failure = errors.New("the backend is down")
		step(what+", then failed calls", 4, 2) // with the refusal the three attempts
		failure = nil
		step(what+", the backend is back", 4, 2) // the refusal counts, the failures do not
		step(what+", refused three times by now", 4, 0)
		rename("another title, " + what)
		step(what+", another title", 1, 1)

		failure = errors.New("the backend is down")
		rename("a third title, " + what)
		step(what+", failed calls", 4, 3)
		step(what+", the same input after failed calls", 4, 3)
		failure = nil
	}
	answer = `{"label":"Harbour logistics"}`
	step("a name at last", 2, 1)
	step("nothing changed", 2, 0)
}

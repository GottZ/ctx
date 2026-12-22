//go:build integration

package handler

import (
	"context"
	"slices"
	"testing"

	"github.com/GottZ/ctx/internal/blocktype"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// TestIssueWritesKeepTheDatesOfTheirBody (#451): an issue and a comment
// hold the dates of their body from the write on, and those of the new body
// after an edit, through the core the REST, manage and MCP doors share. RED
// before: they had none until ctxd started again, and an edit kept the dates of
// the body before for good.
func TestIssueWritesKeepTheDatesOfTheirBody(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	set := blocktype.NewRegistry().Snapshot()
	env := issueWriteEnv{Scope: "private", WritableScopes: []string{"private"}}

	issue, err := issueCreateCore(ctx, pool, set, env, store.IssueFields{Title: "deadline", Content: "due on 2031-02-03"}, "")
	if err != nil {
		t.Fatal(err)
	}
	testdb.WantBlockDates(t, pool, issue.ID, "a new issue", []string{"2031-02-03"})

	body := "moved to 04.05.2032, was 2031-02-03"
	if _, err := issueUpdateCore(ctx, pool, set, env, issue.ID, store.IssueUpdate{Content: &body}); err != nil {
		t.Fatal(err)
	}
	testdb.WantBlockDates(t, pool, issue.ID, "its edited body", []string{"2031-02-03", "2032-05-04"})

	title := "deadline of 2040-01-01" // no date of the body
	if _, err := issueUpdateCore(ctx, pool, set, env, issue.ID, store.IssueUpdate{Title: &title}); err != nil {
		t.Fatal(err)
	}
	testdb.WantBlockDates(t, pool, issue.ID, "its new title", []string{"2031-02-03", "2032-05-04"})

	comment, err := issueCommentCore(ctx, pool, env, issue.ID, store.CommentFields{Content: "talked about it on 2030-06-07"})
	if err != nil {
		t.Fatal(err)
	}
	testdb.WantBlockDates(t, pool, comment.ID, "a comment", []string{"2030-06-07"})
	body = "no date any more"
	if _, err := issueUpdateCore(ctx, pool, set, env, comment.ID, store.IssueUpdate{Content: &body}); err != nil {
		t.Fatal(err)
	}
	testdb.WantBlockDates(t, pool, comment.ID, "the comment's edited body", nil)
}

// TestIssueDatesOutliveTheClient (#451, #453): the afterwork of an issue write
// runs on when the client leaves after the commit.
func TestIssueDatesOutliveTheClient(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	bg := context.Background()
	set := blocktype.NewRegistry().Snapshot()
	env := issueWriteEnv{Scope: "private", WritableScopes: []string{"private"}}
	issue, err := issueCreateCore(bg, pool, set, env, store.IssueFields{Title: "deadline", Content: "due on 2031-02-03"}, "")
	if err != nil {
		t.Fatal(err)
	}
	// The turn of the block's temporal writers, which the afterwork takes first.
	release := lockedTx(t, pool, `SELECT pg_advisory_xact_lock(hashtext('ctx:temporal'), hashtext($1::text))`, issue.ID)
	ctx, leave := context.WithCancel(bg)
	defer leave()
	done := make(chan error, 1)
	go func() {
		body := "moved to 2032-05-04"
		_, err := issueUpdateCore(ctx, pool, set, env, issue.ID, store.IssueUpdate{Content: &body})
		done <- err
	}()
	waitLockWaiters(t, pool, 1)
	leave()
	release()
	if err := <-done; err != nil {
		t.Fatalf("the committed update answers %v", err)
	}
	testdb.WantBlockDates(t, pool, issue.ID, "its client gone after the commit", []string{"2032-05-04"})
}

// TestGeneratedMapsHoldTheirCreationTimeAlone (#451): the date rows of
// the topic map and of the root map are those of their creation time, however
// often they are written and whatever dates the titles they list name. Rows a
// start of ctxd gave a map from an earlier text go with its next write.
func TestGeneratedMapsHoldTheirCreationTimeAlone(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	write := func(title string) {
		t.Helper()
		if _, err := store.UpsertBlock(ctx, pool, "learnings", title, "body", nil, nil, "private", true, store.SensitivityWrite{}, ""); err != nil {
			t.Fatal(err)
		}
		if code, body := wdPostDigest(t, pool, wdDigestConfig()); code != 200 {
			t.Fatalf("POST /api/digest: %d %v", code, body)
		}
	}
	// block returns the id of the live block titled title and the days its text names.
	block := func(title string) (id string, days []string) {
		t.Helper()
		var content string
		if err := pool.QueryRow(ctx, `SELECT id::text, content FROM context_blocks WHERE title = $1 AND NOT is_archived`, title).Scan(&id, &content); err != nil {
			t.Fatalf("%s: %v", title, err)
		}
		for _, at := range store.ExtractDates(content) {
			days = append(days, at.UTC().Format("2006-01-02"))
		}
		return id, days
	}
	// A cluster for the root map to name, with a date in its title.
	if _, err := pool.Exec(ctx, `INSERT INTO graph_cluster_node (cluster_id, scope, size, category_counts, repr_block_id, repr_title, repr_quality)
		VALUES (gen_random_uuid(), 'private', 5, '{"learnings": 5}', gen_random_uuid(), 'the move of 2033-06-07', 1)`); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO graph_overview_meta (scope, cluster_n, node_n, edge_n, modularity, computed_at) VALUES ('private', 1, 5, 0, 0.5, now())`); err != nil {
		t.Fatal(err)
	}
	write("minutes of 2031-02-03")
	topic, days := block("topic-map-private")
	if !slices.Contains(days, "2031-02-03") {
		t.Fatalf("fixture: the topic map names %q, not the date of the title it lists", days)
	}
	testdb.WantBlockDates(t, pool, topic, "the first topic map", days, nil)
	root, days := block("root-map-private")
	if !slices.Contains(days, "2033-06-07") {
		t.Fatalf("fixture: the root map names %q, not the date of its cluster", days)
	}
	testdb.WantBlockDates(t, pool, root, "the first root map", days, nil)

	// What a start of ctxd before this change left.
	if _, err := pool.Exec(ctx, `DELETE FROM context_temporal WHERE block_id = ANY($1::uuid[])`, []string{topic, root}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.BackfillTemporal(ctx, pool); err != nil {
		t.Fatal(err)
	}
	_, days = block("topic-map-private")
	testdb.WantBlockDates(t, pool, topic, "fixture: the backfilled topic map", days)
	write("minutes of 2032-05-04")
	_, days = block("topic-map-private")
	testdb.WantBlockDates(t, pool, topic, "the topic map written again", days, nil)
	_, days = block("root-map-private")
	testdb.WantBlockDates(t, pool, root, "the root map written again", days, nil)
}

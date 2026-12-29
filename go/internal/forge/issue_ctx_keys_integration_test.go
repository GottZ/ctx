//go:build integration

package forge

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/store"
)

// The pull's note that a body is cut (metadata.truncated) survives a local
// write that replaces the metadata: the push never sends a cut body over the
// whole one the forge holds.
func TestTheNoteOfACutBodyOutlivesALocalWrite(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	whole := strings.Repeat("b", store.MaxForgeBodyBytes+100)
	e := i491Setup(t, "ncb", "", fakeIssue{Title: "Crane", Body: whole})
	content := "a local text"
	if _, _, err := store.UpdateBlock(context.Background(), e.pool, e.id(t), store.UpdateBlockData{Content: &content,
		Metadata: map[string]any{"topic": "t", "milestone": "", "truncated": false}}, []string{e.proj.Scope}); err != nil {
		t.Fatal(err)
	}
	b := getBlock(t, e.pool, e.proj.Scope, e.id(t))
	if b.Metadata["truncated"] != true || b.Metadata["forge_state"] != "open" || b.Metadata["topic"] != "t" {
		t.Errorf("after the write the block holds %v, want the pull's notes and the caller's topic", b.Metadata)
	}
	if r := e.pushOn(t, e.pool); r.Pushed != 0 || r.Conflicts != 1 {
		t.Errorf("push: %+v, want the conflict of a cut body", r)
	}
	if got := e.fetch(t)[0].Body; got != whole {
		t.Errorf("the forge's body holds %d bytes after the push, want its own %d", len(got), len(whole))
	}
}

// A comment the pull brings takes the next number whose title is free.
func TestPulledCommentPassesOverATakenTitle(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	e := i491Setup(t, "pct", "", fakeIssue{Title: "Crane", Body: "b"})
	ctx := context.Background()
	if _, err := store.UpsertBlock(ctx, e.pool, "comment", "#5.cL1 anon", "x", nil, nil, e.proj.Scope, true, store.SensitivityWrite{}, ""); err != nil {
		t.Fatal(err)
	}
	r, err := e.applier(e.pool).ApplyComments(ctx, e.proj, []CommentRemote{{ID: 77, IssueNumber: 5, Body: "from the forge", UpdatedAt: time.Now()}})
	if err != nil || r.Applied != 1 {
		t.Fatalf("pull of the comment: %+v, %v", r, err)
	}
	_, _, id, _ := readMapping(t, e.pool, e.proj.ID, "comment", 77)
	b := getBlock(t, e.pool, e.proj.Scope, id)
	if b.Title != "#5.cL2 anon" || b.Metadata["local_seq"] != 2.0 || b.Metadata["forge_comment_id"] != 77.0 {
		t.Errorf("the comment is %q with %v, want number 2 and the forge's id", b.Title, b.Metadata)
	}
}

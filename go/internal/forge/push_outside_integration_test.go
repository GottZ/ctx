//go:build integration

// What a push does not send, and what it records when its tenant goes while
// the forge answers (issue #619).
//
//	go test -tags=integration ./internal/forge/ -run 'TestAPushLeaves|TestADraftCreated' -count=1 -v
package forge

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/store"
)

// recordingForge keeps what a push sends; during runs while a create is on the
// wire.
type recordingForge struct {
	*fakeForge
	sent   []string
	during func()
}

func (f *recordingForge) CreateIssue(_ context.Context, _ RepoRef, c IssueCreate) (int64, *time.Time, error) {
	f.sent = append(f.sent, "create "+c.Title)
	if f.during != nil {
		f.during()
	}
	now := time.Now()
	return int64(40 + len(f.sent)), &now, nil
}

func (f *recordingForge) CreateComment(_ context.Context, _ RepoRef, _ int64, body string) (int64, *time.Time, error) {
	f.sent = append(f.sent, "comment "+withoutMark(body))
	if f.during != nil {
		f.during()
	}
	now := time.Now()
	return int64(900 + len(f.sent)), &now, nil
}

func (f *recordingForge) UpdateIssue(_ context.Context, _ RepoRef, _ int64, p IssuePatch) (*time.Time, error) {
	if p.Body != nil {
		f.sent = append(f.sent, "body "+*p.Body)
	}
	now := time.Now()
	return &now, nil
}

// An issue or a comment moved out of the project's scope keeps its mapping, and
// what the other scope holds is not the project's to send: the pull leaves it
// too.
func TestAPushLeavesWhatWasMovedOutOfTheProjectsScope(t *testing.T) {
	e := i486Setup(t, "movedout", "")
	ctx := context.Background()
	other, err := store.CreateTenant(ctx, e.pool, "movedoutx", "movedoutx")
	if err != nil {
		t.Fatal(err)
	}
	const scope = "movedoutx:main"
	if _, err := store.AssignTenantScope(ctx, e.pool, other.ID, scope, nil); err != nil {
		t.Fatal(err)
	}
	stays := seedLocalIssue(t, e.pool, e.proj, 1, "stays", "here")
	moved := seedLocalIssue(t, e.pool, e.proj, 2, "moved", "there")
	comment := seedLocalComment(t, e.pool, e.proj, stays, "#L1.cL1", "a comment")
	for _, id := range []string{moved, comment} {
		dest := scope
		if b, _, err := store.UpdateBlock(ctx, e.pool, id, store.UpdateBlockData{Scope: &dest}, []string{e.proj.Scope, scope}); err != nil || b == nil {
			t.Fatalf("move: %v %v", b, err)
		}
	}
	f := &recordingForge{fakeForge: &fakeForge{}}
	res, err := e.pusher().PushProject(ctx, enablePush(e.proj), f, RepoRef{Owner: "o", Repo: "r"}, alwaysAllow)
	if err != nil || res.Pushed != 1 || !slices.Equal(f.sent, []string{"create stays"}) {
		t.Errorf("push: %+v %v, sent %q — want the issue in the project's scope alone", res, err, f.sent)
	}
}

// The tenant's delete begins while the forge creates a drafted issue, then
// while it creates a drafted comment: the push writes nothing more but the
// forge's number, so a tenant whose status is set back does not create it a
// second time.
func TestADraftCreatedWhileItsTenantGoesIsNotCreatedTwice(t *testing.T) {
	e := i486Setup(t, "twice", "")
	ctx := context.Background()
	issue := seedLocalIssue(t, e.pool, e.proj, 1, "drafted", "text")
	seedLocalComment(t, e.pool, e.proj, issue, "#L1.cL1", "a comment")
	status := func(s string) {
		t.Helper()
		if _, err := store.UpdateTenant(ctx, e.pool, e.proj.TenantID, s, ""); err != nil {
			t.Fatal(err)
		}
	}
	f := &recordingForge{fakeForge: &fakeForge{}, during: func() { status("offboarding") }}
	push := func() (PushResult, error) {
		return e.pusher().PushProject(ctx, enablePush(e.proj), f, RepoRef{Owner: "o", Repo: "r"}, alwaysAllow)
	}
	for range 2 { // the issue, then its comment
		if res, err := push(); !errors.Is(err, store.ErrTenantOffboarding) || res.Pushed != 1 {
			t.Errorf("the push whose tenant went: %+v %v, want ErrTenantOffboarding and the create counted", res, err)
		}
		status("active")
	}
	f.during = nil
	if _, err := push(); err != nil {
		t.Errorf("the push after the status was set back: %v", err)
	}
	if !slices.Equal(f.sent, []string{"create drafted", "comment a comment"}) {
		t.Errorf("sent %q, want the issue and the comment created once", f.sent)
	}
}

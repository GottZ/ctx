//go:build integration

// The sync run checks a stored row's forge config as the project API checks a
// write (store.CheckForgeConfig, review of PR #610): its api_base is https on
// a public name or nothing. The fake forge listens on loopback over plain
// http, so a test that runs a whole sync against it stores fakeRowAPIBase in
// the row and hands the run syncClient, which sends what the run addresses
// there to the fake — what DNS and TLS would do for a real GHE host.
package forge

import (
	"context"
	"fmt"
	"sync/atomic"
	"time"
)

// fakeRowAPIBase is the forge.api_base a sync test against the fake stores
// in the project row.
const fakeRowAPIBase = "https://ghe.example.com/api/v3"

// syncClient is the production client pointed at the fake (client), for a
// run that read fakeRowAPIBase from its row. A call for any other api_base
// fails without a request. Every call is counted in syncCalls.
func (f *fakeGitHub) syncClient() Forge {
	return rebasedForge{inner: f.client(), to: f.srv.URL, calls: &f.syncCalls}
}

type rebasedForge struct {
	inner Forge
	to    string
	calls *atomic.Int64
}

func (r rebasedForge) at(repo RepoRef) (RepoRef, error) {
	r.calls.Add(1)
	if repo.APIBase != fakeRowAPIBase {
		return repo, fmt.Errorf("rebased fake forge: the run addressed api_base %q, not the row's %q", repo.APIBase, fakeRowAPIBase)
	}
	repo.APIBase = r.to
	return repo, nil
}

func (r rebasedForge) ListIssuesSince(ctx context.Context, repo RepoRef, since time.Time, etag string) (IssuePage, error) {
	repo, err := r.at(repo)
	if err != nil {
		return IssuePage{}, err
	}
	return r.inner.ListIssuesSince(ctx, repo, since, etag)
}

func (r rebasedForge) ListIssuesPage(ctx context.Context, pageURL string) (IssuePage, error) {
	return r.inner.ListIssuesPage(ctx, pageURL)
}

func (r rebasedForge) ListCommentsSince(ctx context.Context, repo RepoRef, since time.Time, etag string) (CommentPage, error) {
	repo, err := r.at(repo)
	if err != nil {
		return CommentPage{}, err
	}
	return r.inner.ListCommentsSince(ctx, repo, since, etag)
}

func (r rebasedForge) ListCommentsPage(ctx context.Context, pageURL string) (CommentPage, error) {
	return r.inner.ListCommentsPage(ctx, pageURL)
}

func (r rebasedForge) ListIssuesNewest(ctx context.Context, repo RepoRef) (IssuePage, error) {
	repo, err := r.at(repo)
	if err != nil {
		return IssuePage{}, err
	}
	return r.inner.ListIssuesNewest(ctx, repo)
}

func (r rebasedForge) ListIssueComments(ctx context.Context, repo RepoRef, issue int64) (CommentPage, error) {
	repo, err := r.at(repo)
	if err != nil {
		return CommentPage{}, err
	}
	return r.inner.ListIssueComments(ctx, repo, issue)
}

func (r rebasedForge) RepositoryID(ctx context.Context, repo RepoRef) (string, error) {
	repo, err := r.at(repo)
	if err != nil {
		return "", err
	}
	return r.inner.RepositoryID(ctx, repo)
}

func (r rebasedForge) Author(ctx context.Context, repo RepoRef) (int64, error) {
	repo, err := r.at(repo)
	if err != nil {
		return 0, err
	}
	return r.inner.Author(ctx, repo)
}

func (r rebasedForge) CreateIssue(ctx context.Context, repo RepoRef, c IssueCreate) (int64, *time.Time, error) {
	repo, err := r.at(repo)
	if err != nil {
		return 0, nil, err
	}
	return r.inner.CreateIssue(ctx, repo, c)
}

func (r rebasedForge) UpdateIssue(ctx context.Context, repo RepoRef, number int64, p IssuePatch) (*time.Time, error) {
	repo, err := r.at(repo)
	if err != nil {
		return nil, err
	}
	return r.inner.UpdateIssue(ctx, repo, number, p)
}

func (r rebasedForge) CreateComment(ctx context.Context, repo RepoRef, issueNumber int64, body string) (int64, *time.Time, error) {
	repo, err := r.at(repo)
	if err != nil {
		return 0, nil, err
	}
	return r.inner.CreateComment(ctx, repo, issueNumber, body)
}

func (r rebasedForge) UpdateComment(ctx context.Context, repo RepoRef, commentID int64, body string) (*time.Time, error) {
	repo, err := r.at(repo)
	if err != nil {
		return nil, err
	}
	return r.inner.UpdateComment(ctx, repo, commentID, body)
}

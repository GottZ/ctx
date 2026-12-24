// Package forge is the pull-only forge abstraction for the ctx workflow engine
// (Achse 02, Welle I-F; design/02-issue-workflow.md §4.5). It fetches issues and
// comments from a git forge (GitHub first) with conditional requests, cursor
// pagination and rate-limit respect, and drives a per-project sync SHELL
// (run-state, fail-closed gates, offline-first backoff).
//
// WAVE BOUNDARY (I-F vs I-G): this package fetches and gates. It does NOT create
// blocks, write context_project_sync_map rows, or run the 3-way direction logic
// — that Pull-APPLY is Welle I-G (design/02 §7), wired through the IssueApplyFunc
// seam (nil ⇒ the I-F fetch-only no-op). The mapping row's block_id is NOT NULL,
// so a mapping-persist without block creation is structurally impossible; the
// im-Zweifel "I-F = Mapping-Persist" fallback therefore does not apply here.
//
// Part of ctx by GottZ and Damien Moon — The memory your LLM pretends to have.
// Source: https://github.com/GottZ/ctx
package forge

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// ErrNotModified is returned by the List* methods on a 304 (a conditional
// request that hit the stored ETag): nothing changed since the last sync, so the
// run does 0 writes and leaves the cursor untouched (§4.5.1, GitHub best
// practice — a 304 does not count against the primary rate limit).
var ErrNotModified = errors.New("forge: not modified (304)")

// RateLimitError signals a GitHub primary OR secondary rate-limit hit (403 with
// Retry-After, or x-ratelimit-remaining:0). It is NEVER a conflict (§4.5.3): the
// sync engine stamps backoff_until (exponential, cap 1h) and aborts the run
// cleanly, then local work continues and the next tick retries.
type RateLimitError struct {
	RetryAfter time.Duration // from Retry-After; 0 = unknown (fall back to exponential)
	Reset      time.Time     // x-ratelimit-reset, if present (telemetry)
	Message    string
}

func (e *RateLimitError) Error() string {
	if e.RetryAfter > 0 {
		return fmt.Sprintf("forge: rate limited (retry after %s)", e.RetryAfter)
	}
	return "forge: rate limited"
}

// RepoRef identifies a repo on a forge. APIBase is validated PATCH-time
// (handler.validateForge, §5.7) AND enforced dial-time against the SSRF deny-list
// (ssrf.go) — the two-layer guard closes DNS rebinding. "" → https://api.github.com.
type RepoRef struct {
	Owner   string
	Repo    string
	APIBase string
}

// IssueRemote is the forge projection of one issue as fetched (raw, pre-apply).
// The canonical hash projection (§3.6) is built by I-G from these fields; I-F
// only carries them.
type IssueRemote struct {
	Number    int64
	Title     string
	Body      string
	State     string // "open" | "closed"
	Labels    []string
	Assignees []string
	Milestone string
	CreatedAt time.Time // zero where the forge sends none that can be read
	Author    int64     // the forge's id of the account that opened it, 0 for none
	// Cut names the fields ctx shortened before it took the issue in
	// (capIssue, store.CapForgeMeta); the forge does not send it.
	Cut       []string
	UpdatedAt time.Time
}

// IssuePage is one fetched page of issues. Pull requests are filtered out by the
// client BEFORE return (§4.5.1) — a caller never sees a PR; PRsSkipped counts the
// drops for the §6.1 budget telemetry. ETag is the listing response's ETag (store
// it for the next 304 probe). NextURL is the Link rel="next" target; "" = last.
type IssuePage struct {
	Issues     []IssueRemote
	ETag       string
	NextURL    string
	PRsSkipped int
	// Listed is the newest updated_at of every entry the page listed, the
	// pull requests dropped from Issues included: the since cursor follows
	// the listing, not only what is applied (#474).
	Listed time.Time
	// Oldest is the earliest created_at of every entry the page listed, the
	// pull requests included; zero where one of them has none that can be read.
	Oldest time.Time
	// Unread are the entries the client could not read; the others are here.
	Unread []refusedEntity
}

// CommentRemote is the forge projection of one issue comment (pre-apply).
type CommentRemote struct {
	ID          int64
	IssueNumber int64
	Body        string
	UpdatedAt   time.Time
	CreatedAt   time.Time // as IssueRemote.CreatedAt
	Author      int64     // as IssueRemote.Author
}

// CommentPage is one fetched page of comments.
type CommentPage struct {
	Comments []CommentRemote
	ETag     string
	NextURL  string
	Unread   []refusedEntity // as IssuePage.Unread
}

// IssueCreate is the payload of a push-create (§4.5.2 creation case). Title is
// the PREFIX-FREE human title (the "#L<seq>"/"#<nr>" prefix is a ctx derivat,
// never sent to the forge). Labels/Assignees are the ctx-side sets; Milestone is
// deliberately NOT pushed (it needs a forge milestone NUMBER, and there is no
// local milestone-edit surface — §4.5.7 keeps it pull-display-only).
type IssueCreate struct {
	Title     string   `json:"title"`
	Body      string   `json:"body"`
	Labels    []string `json:"labels,omitempty"`
	Assignees []string `json:"assignees,omitempty"`
}

// IssuePatch is a push-UPDATE field-diff (§4.5.2, data-loss guard): only fields
// whose projected value diverges from the last-synced base are present, so a
// local status flip carries `state` and NOT the body. A nil field is omitted
// from the wire PATCH (a truncated body is HARD-excluded upstream — the diff
// never sets Body for a truncated entity). Labels/Assignees are pointers so a
// set cleared to empty ([]) is distinguishable from "unchanged" (nil).
type IssuePatch struct {
	Title     *string   `json:"title,omitempty"`
	Body      *string   `json:"body,omitempty"`
	State     *string   `json:"state,omitempty"` // "open" | "closed"
	Labels    *[]string `json:"labels,omitempty"`
	Assignees *[]string `json:"assignees,omitempty"`
}

// empty reports whether the patch carries no wire field (⇒ 0 content-POSTs; the
// base advance still happens, e.g. when only the never-pushed milestone diverged).
func (p IssuePatch) empty() bool {
	return p.Title == nil && p.Body == nil && p.State == nil && p.Labels == nil && p.Assignees == nil
}

// Forge is the forge abstraction. The pull half (I-F) reads issues/comments with
// conditional requests + strict Link-header pagination. The push half (I-H)
// writes ctx-ahead entities back: CreateIssue/UpdateIssue as a FIELD-DIFF,
// CreateComment/UpdateComment for the comment leg. Every push method is a
// content-POST governed by the token-scoped throttle (§6.1) at the call site.
//
// Every push method returns the forge's updated_at of the entity its write
// left, read from the forge's answer, which the push records as the mapping's
// forge stamp (issue #509); nil when the answer carries no updated_at it can
// read — the write landed all the same, and that is no error.
type Forge interface {
	ListIssuesSince(ctx context.Context, repo RepoRef, since time.Time, etag string) (IssuePage, error)
	ListIssuesPage(ctx context.Context, pageURL string) (IssuePage, error)
	ListCommentsSince(ctx context.Context, repo RepoRef, since time.Time, etag string) (CommentPage, error)
	ListCommentsPage(ctx context.Context, pageURL string) (CommentPage, error)
	// ListIssuesNewest lists every issue, the one created last first, and
	// ListIssueComments every comment of one issue, the first one first:
	// where a create without an answer is looked for (settleCreates, issue
	// #839). ListIssuesPage and ListCommentsPage read their further pages. An
	// edit somebody makes meanwhile moves nothing in either.
	ListIssuesNewest(ctx context.Context, repo RepoRef) (IssuePage, error)
	ListIssueComments(ctx context.Context, repo RepoRef, issueNumber int64) (CommentPage, error)
	// RepositoryID is the repository's identity at the forge, the same after a
	// rename or a transfer (issue #619); one the forge does not give is an error.
	RepositoryID(ctx context.Context, repo RepoRef) (string, error)
	// Author is the forge's id of the account its writes are of, 0 where the
	// forge does not say (GitHub: the token of an app).
	Author(ctx context.Context, repo RepoRef) int64

	// CreateIssue POSTs a new issue and returns its forge number (§4.5.2 create).
	CreateIssue(ctx context.Context, repo RepoRef, c IssueCreate) (number int64, updatedAt *time.Time, err error)
	// UpdateIssue PATCHes an existing issue with the field-diff (empty patch is a
	// programming error the caller avoids via IssuePatch.empty()).
	UpdateIssue(ctx context.Context, repo RepoRef, number int64, p IssuePatch) (updatedAt *time.Time, err error)
	// CreateComment POSTs a comment on an issue and returns its forge comment id.
	CreateComment(ctx context.Context, repo RepoRef, issueNumber int64, body string) (id int64, updatedAt *time.Time, err error)
	// UpdateComment PATCHes an existing comment's body.
	UpdateComment(ctx context.Context, repo RepoRef, commentID int64, body string) (updatedAt *time.Time, err error)
}

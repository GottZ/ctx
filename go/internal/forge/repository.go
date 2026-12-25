// The repository a run syncs with against the one the project's cursor and
// mappings were built against (issue #619; store.ForgeRepository has the why).
package forge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/GottZ/ctx/internal/store"
)

// errOtherRepository ends a run whose forge target names another repository
// than the one the project's synced issues came from — it was changed, or
// another repository has its name now —, before its first listing, as a wire
// error ends one. What the forge says does not decide it: an import brings the
// same issues under a new identity.
var errOtherRepository = &configError{"forge: forge names another repository than the one this project's issues were synced with; nothing is pulled or pushed: " +
	"set forge again with PATCH /api/project/{id} and forge_history \"new\" (another repository, one created again under the old name, or one this project synced with before: start at its first issue, the blocks synced so far stay as they are) " +
	"or \"keep\" (the same issues under the same numbers, after an import); where forge was changed by mistake, set the one before again without forge_history"}

// errRepositoryUnknown ends a run whose forge answers without a repository;
// errRepositoryUnanswered one whose forge failed to answer.
var (
	errRepositoryUnknown = &configError{"forge: the forge does not say which repository forge names (GET /repos/{owner}/{repo}); nothing is pulled or pushed, and the next sync asks again: " +
		"check owner and repo of forge, and that the token may read that repository"}
	errRepositoryUnanswered = &configError{"forge: the forge failed to say which repository forge names (GET /repos/{owner}/{repo}); nothing is pulled or pushed, and the next sync asks again"}
)

// RepositoryID is the identity GitHub gives a repository: its number and the
// time it was created, which a rename, a transfer and a move of the whole
// server to another host leave as they are. The number alone is not enough
// between two servers, whose first repositories are both number 1: an answer
// without one of the two is no repository's (errNoRepository). A restored copy
// of a server gives its repositories the identities of the original.
func (c *githubClient) RepositoryID(ctx context.Context, repo RepoRef) (string, error) {
	r, err := c.repository(ctx, repo)
	return r.identity, err
}

// ghRepository is what the client reads of a repository: its identity
// (RepositoryID), its URL as the forge writes it, and whether its issues are
// switched on (nil: not said).
type ghRepository struct {
	ID        int64     `json:"id"`
	CreatedAt time.Time `json:"created_at"`
	URL       string    `json:"url"`
	HasIssues *bool     `json:"has_issues"`
	identity  string
}

func (c *githubClient) repository(ctx context.Context, repo RepoRef) (r ghRepository, err error) {
	if err := c.getJSON(ctx, repoURL(repo), &r); err != nil {
		return ghRepository{}, err
	}
	if r.ID <= 0 || r.CreatedAt.IsZero() {
		return ghRepository{}, errNoRepository
	}
	r.identity = fmt.Sprintf("%d %s", r.ID, r.CreatedAt.UTC().Format(time.RFC3339))
	c.ids.Store(repoURL(repo), r.ID)
	return r, nil
}

// repositoryHolds asks whether the repository, of identity id, still holds the
// issue or comment at path below it: not once it was deleted, and not once it
// was transferred, for which the forge answers with the one it became, below
// another repository's URL. Where the answers name no URLs it counts as held, and
// so does every one of a repository whose issues are switched off: they are back
// as they were once it is switched on again.
func (c *githubClient) repositoryHolds(ctx context.Context, repo RepoRef, path string) (id string, holds bool, err error) {
	r, err := c.repository(ctx, repo)
	if err != nil {
		return "", false, err
	}
	if r.HasIssues != nil && !*r.HasIssues {
		return r.identity, true, nil
	}
	var entity struct {
		URL string `json:"url"`
	}
	var status statusError
	switch err := c.getJSON(ctx, repoURL(repo)+"/"+path, &entity); {
	case errors.As(err, &status) && (status == http.StatusNotFound || status == http.StatusGone):
		return r.identity, false, nil
	case err != nil:
		return "", false, err
	}
	return r.identity, r.URL == "" || entity.URL == "" || strings.HasPrefix(entity.URL, r.URL+"/"), nil
}

// repoURL is the API path of repo.
func repoURL(repo RepoRef) string {
	return fmt.Sprintf("%s/repos/%s/%s", apiBase(repo), url.PathEscape(repo.Owner), url.PathEscape(repo.Repo))
}

// getJSON reads the one object at url into out; an answer that is none is
// errNoRepository.
func (c *githubClient) getJSON(ctx context.Context, url string, out any) error {
	resp, err := c.do(ctx, url, "")
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	// The body first, then what it says: one that breaks off or does not end is
	// no answer.
	body, err := io.ReadAll(io.LimitReader(resp.Body, bodyCap+1))
	switch {
	case err != nil:
		return withoutURL("forge: read repository", err)
	case len(body) > bodyCap:
		return fmt.Errorf("forge: read repository: more than %d bytes", bodyCap)
	}
	if err := json.Unmarshal(body, out); err != nil {
		return errNoRepository
	}
	return nil
}

// repositoryID asks the forge for the identity of repo. Without one the run
// ends, whatever kept it back and whether or not the project has a record to
// compare it with: nothing says then where the run would pull from and push to,
// and an identity left out would let a repository that takes the name pass as
// this one later (issues #619, #509). GitHub, on its own hosts and on others,
// answers it to whoever may read the repository's issues. last_error says
// whether the forge answered without a repository or failed; a rate limit and a
// failure with a text of its own keep theirs.
func repositoryID(ctx context.Context, client Forge, repo RepoRef, projectID string) (string, error) {
	id, err := client.RepositoryID(ctx, repo)
	if err == nil || ctx.Err() != nil {
		return id, err
	}
	slog.Warn("forge: the repository's identity cannot be read; the sync ends before it pulls or pushes", "project", projectID, "error", err)
	var limited *RateLimitError
	var said *configError
	switch {
	case errors.As(err, &limited), errors.As(err, &said):
		return "", err
	case servesNoIdentity(err):
		return "", errRepositoryUnknown
	}
	return "", errRepositoryUnanswered
}

// errNoRepository: the forge answered GET /repos/{owner}/{repo} with something
// that is no repository.
var errNoRepository = errors.New("forge: the answer is no repository")

// servesNoIdentity: err is the answer of a forge that does not serve the
// repository: a 4xx that is not about the moment, or a body that is none.
func servesNoIdentity(err error) bool {
	var status statusError
	if errors.As(err, &status) {
		return status < 500 && status != http.StatusRequestTimeout && status != http.StatusTooEarly
	}
	return errors.Is(err, errNoRepository)
}

// repositoryVerdict is what a run does about the repository its target names.
type repositoryVerdict int

const (
	repositoryStands   repositoryVerdict = iota // the recorded one: go on
	repositoryRecorded                          // go on, and record it
	repositoryStarts                            // another one and nothing at stake: record it, start at its first issue
	repositoryStops                             // another one
)

// judgeRepository compares now, the run's target with the identity the forge
// gave it, with built, the record of what the project's cursor
// and mappings were built against (nil for none). synced says that an issue is
// mapped, drafts that a push would create one: where a PATCH changed the
// target the drafts go with it, they are the project's; where another
// repository took the name nobody said so, and they wait for the word too.
func judgeRepository(built *store.ForgeRepository, now store.ForgeRepository, synced, drafts bool) repositoryVerdict {
	switch {
	case built == nil:
		return repositoryRecorded // the first sync, or the first since there is a record
	case now.ID == built.Identity():
		if *built == now {
			return repositoryStands
		}
		return repositoryRecorded // renamed, transferred, on a server that moved
	case built.Target == now.Target && built.ID == "":
		// No sync has its identity: a PATCH said "keep", or the last one ran on a
		// release that went on without.
		return repositoryRecorded
	case synced, drafts && built.Target == now.Target:
		return repositoryStops
	}
	return repositoryStarts
}

// checkRepository asks the forge, once a run and before its first listing,
// which repository the target of project's forge config is now, compares it
// with the one the sync state was built against (judgeRepository), and answers
// the cursor the run goes on from. errOtherRepository ends the run: nothing is
// written to a block and nothing is sent. The name alone does not say it: a
// repository created again under the name of a deleted or renamed one answers
// to the same target.
//
// The record comes before the listing, so a first run that is cut has it too:
// its cursor and its mappings are about that repository already.
//
// The cursor is read anew: the row the run was started with may be older than a
// PATCH that decided over it (store.ForgeHistory), and the run would save the
// old one's since. A run that applies nothing builds no state and compares
// none; a dry run compares and records nothing.
func (m *SyncManager) checkRepository(ctx context.Context, project store.ProjectRow, client Forge, repo RepoRef, dryRun bool) (json.RawMessage, error) {
	cursor, err := store.ProjectSyncCursor(ctx, m.pool, project.ID)
	if err != nil {
		return nil, err
	}
	target, ok := store.ForgeTargetText(project.Forge)
	if !ok || m.applyIssues == nil {
		return cursor, nil
	}
	synced, drafts, err := store.HasSyncedIssues(ctx, m.pool, project.ID)
	if err != nil {
		return nil, err
	}
	built := decodeCursor(cursor).Repository
	now := store.ForgeRepository{Target: target}
	if now.ID, err = repositoryID(ctx, client, repo, project.ID); err != nil {
		return nil, err
	}
	verdict := judgeRepository(built, now, synced, drafts)
	switch {
	case verdict == repositoryStops:
		slog.Warn("forge: the forge target is another repository than the one the project's issues came from; the sync ends before it pulls or pushes",
			"project", project.ID, "recorded", built.Identity(), "found", now.ID, "same_target", built.Target == target)
		return nil, errOtherRepository
	case verdict == repositoryStands, dryRun && verdict == repositoryRecorded:
		return cursor, nil
	case dryRun:
		return nil, nil
	}
	if built != nil && built.Target != target {
		slog.Info("forge: the project's forge target changed", "project", project.ID, "same_repository", verdict == repositoryRecorded)
	}
	if err := store.RecordForgeRepository(ctx, m.pool, project.ID, now, verdict == repositoryStarts); err != nil {
		return nil, err
	}
	return store.ProjectSyncCursor(ctx, m.pool, project.ID)
}

// askedForge is the client of a push that asks the forge once more which
// repository it is, ahead of the first write of the pass. The run asked at its
// start, and its pull can take hours: another repository that took the name
// meanwhile got what the push sent (issue #509). A pass that sends nothing asks
// nothing.
type askedForge struct {
	Forge
	same func() error
}

func askedBeforeAWrite(ctx context.Context, client Forge, repo RepoRef, project store.ProjectRow) Forge {
	run := decodeCursor(project.SyncCursor).Repository
	if run == nil || run.ID == "" {
		return client // called without a run
	}
	return askedForge{client, sync.OnceValue(func() error {
		id, err := repositoryID(ctx, client, repo, project.ID)
		if err == nil && id != run.ID {
			slog.Warn("forge: another repository took the name while the sync ran; it ends before it pushes", "project", project.ID, "recorded", run.ID, "found", id)
			err = errOtherRepository
		}
		return err
	})}
}

func (f askedForge) CreateIssue(ctx context.Context, repo RepoRef, c IssueCreate) (int64, *time.Time, error) {
	if err := f.same(); err != nil {
		return 0, nil, err
	}
	return f.Forge.CreateIssue(ctx, repo, c)
}

func (f askedForge) UpdateIssue(ctx context.Context, repo RepoRef, number int64, p IssuePatch) (*time.Time, error) {
	if err := f.same(); err != nil {
		return nil, err
	}
	return f.Forge.UpdateIssue(ctx, repo, number, p)
}

func (f askedForge) CreateComment(ctx context.Context, repo RepoRef, issueNumber int64, body string) (int64, *time.Time, error) {
	if err := f.same(); err != nil {
		return 0, nil, err
	}
	return f.Forge.CreateComment(ctx, repo, issueNumber, body)
}

func (f askedForge) UpdateComment(ctx context.Context, repo RepoRef, commentID int64, body string) (*time.Time, error) {
	if err := f.same(); err != nil {
		return nil, err
	}
	return f.Forge.UpdateComment(ctx, repo, commentID, body)
}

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

// errRepositoryUnknown ends a run whose forge answers without a repository,
// where there is one to compare it with; errRepositoryUnanswered one whose
// forge failed to answer.
var (
	errRepositoryUnknown = &configError{"forge: the forge does not say which repository forge names now (GET /repos/{owner}/{repo}); nothing is pulled or pushed, and the next sync asks again: " +
		"where the forge never says it, set forge again with PATCH /api/project/{id} and forge_history \"keep\" (the issues synced so far are its issues) or \"new\" (another repository)"}
	errRepositoryUnanswered = &configError{"forge: the forge failed to say which repository forge names (GET /repos/{owner}/{repo}); nothing is pulled or pushed, and the next sync asks again"}
)

// RepositoryID is the identity GitHub gives a repository: its number and the
// time it was created, which a rename, a transfer and a move of the whole
// server to another host leave as they are. The number alone is not enough
// between two servers, whose first repositories are both number 1. An answer
// without one of the two gives none, and one that is no repository is
// errNoRepository. A restored copy of a server gives its repositories the
// identities of the original.
func (c *githubClient) RepositoryID(ctx context.Context, repo RepoRef) (string, error) {
	resp, err := c.do(ctx, fmt.Sprintf("%s/repos/%s/%s", apiBase(repo), url.PathEscape(repo.Owner), url.PathEscape(repo.Repo)), "")
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	var r struct {
		ID        int64     `json:"id"`
		CreatedAt time.Time `json:"created_at"`
	}
	// The body first, then what it says: a connection that breaks is no answer.
	var body json.RawMessage
	var syntax *json.SyntaxError
	if err := json.NewDecoder(resp.Body).Decode(&body); errors.Is(err, io.EOF) || errors.As(err, &syntax) {
		return "", errNoRepository
	} else if err != nil {
		return "", withoutURL("forge: read repository", err)
	}
	if err := json.Unmarshal(body, &r); err != nil {
		return "", errNoRepository
	}
	if r.ID <= 0 || r.CreatedAt.IsZero() {
		return "", nil
	}
	return fmt.Sprintf("%d %s", r.ID, r.CreatedAt.UTC().Format(time.RFC3339)), nil
}

// repositoryID asks the forge for the identity of repo. With nothing to
// compare it with, it is for a later run, and a forge that answers without one
// (servesNoIdentity) leaves it "": one that serves the issues only syncs. With
// something to compare, that ends the run: nothing says that the repository is
// still that one. Every other failure ends it either way — the forge is down,
// limits the rate or redirects, and an identity left out for that would let a
// repository that takes the name pass as this one later. last_error says which
// of the two it was; a rate limit and a failure with a text of its own keep
// theirs.
func repositoryID(ctx context.Context, client Forge, repo RepoRef, projectID string, compare bool) (string, error) {
	id, err := client.RepositoryID(ctx, repo)
	if err == nil || ctx.Err() != nil {
		return id, err
	}
	none := servesNoIdentity(err)
	if none && !compare {
		slog.Warn("forge: the repository's identity is unknown; the next sync asks again", "project", projectID, "error", err)
		return "", nil
	}
	slog.Warn("forge: the repository's identity cannot be read; the sync ends before it pulls or pushes", "project", projectID, "error", err)
	var limited *RateLimitError
	var said *configError
	switch {
	case errors.As(err, &limited), errors.As(err, &said):
		return "", err
	case none:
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
	repositoryStops                             // another one, or one the forge cannot tell from it
)

// judgeRepository compares now, the run's target with the identity the forge
// gave it ("" for none), with built, the record of what the project's cursor
// and mappings were built against (nil for none). synced says that an issue is
// mapped, drafts that a push would create one: where a PATCH changed the
// target the drafts go with it, they are the project's; where another
// repository took the name nobody said so, and they wait for the word too.
func judgeRepository(built *store.ForgeRepository, now store.ForgeRepository, synced, drafts bool) repositoryVerdict {
	switch {
	case built == nil:
		return repositoryRecorded // the first sync, or the first since there is a record
	case now.ID != "" && now.ID == built.Identity():
		if *built == now {
			return repositoryStands
		}
		return repositoryRecorded // renamed, transferred, on a server that moved
	case built.Target == now.Target && built.ID == "":
		// No sync has its identity: the forge gave none, or a PATCH said "keep".
		if now.ID == "" && synced {
			return repositoryStands // still unknown, and no mapping to take up
		}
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
	compare := built != nil && (built.Target == target && built.ID != "" || built.Target != target && synced)
	if now.ID, err = repositoryID(ctx, client, repo, project.ID, compare); err != nil {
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

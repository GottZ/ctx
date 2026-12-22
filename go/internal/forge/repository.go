// The repository a run syncs with against the one the project's cursor and
// mappings were built against (issue #619; store.ForgeRepository has the why).
package forge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"time"

	"github.com/GottZ/ctx/internal/store"
)

// errOtherRepository ends a run whose forge target names another repository
// than the one the project's synced issues came from, before its first
// listing, as a wire error ends one. What the forge says does not decide it:
// an import brings the same issues under a new identity.
var errOtherRepository = &configError{"forge: forge names another repository than the one this project's issues were synced with; the sync does not run: " +
	"set forge again with PATCH /api/project/{id} and forge_history \"new\" (another repository: start at its first issue, the blocks synced so far stay as they are) " +
	"or \"keep\" (the same issues under the same numbers, after an import)"}

// errDecidedOver ends a run whose project a PATCH decided over since it began
// (SyncManager.decidedOver).
var errDecidedOver = &configError{errRunTargetChanged}

// RepositoryID is the identity GitHub gives a repository: its number and the
// time it was created, which a rename, a transfer and a move of the whole
// server to another host leave as they are. The number alone is not enough
// between two servers, whose first repositories are both number 1. An answer
// without one of the two gives none.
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
	if err := json.NewDecoder(resp.Body).Decode(&r); err != nil {
		return "", withoutURL("forge: decode repository", err)
	}
	if r.ID <= 0 || r.CreatedAt.IsZero() {
		return "", nil
	}
	return fmt.Sprintf("%d %s", r.ID, r.CreatedAt.UTC().Format(time.RFC3339)), nil
}

// checkRepository compares the target of project's forge config with the one
// its sync state was built against, before the run's first listing, and
// answers the cursor the run goes on from. While the record names this target
// with its identity it asks the forge nothing. Else it asks for the identity
// once and records it, and
//
//   - without a record (the project's first sync, or the first since the record
//     exists), or with one that names this target: the run goes on;
//   - with one of another target that is the same repository, renamed,
//     transferred or on a server that moved: the run goes on under the new
//     target;
//   - with one of another repository, or of one the forge cannot tell from it:
//     errOtherRepository — unless no issue of the project is mapped, then the
//     run starts at the repository's first issue.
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
	built := decodeCursor(cursor).Repository
	target, ok := store.ForgeTargetText(project.Forge)
	changed := built != nil && built.Target != target
	if !ok || m.applyIssues == nil || !changed && (dryRun || built != nil && built.ID != "") {
		return cursor, nil
	}
	now := store.ForgeRepository{Target: target}
	now.ID, err = client.RepositoryID(ctx, repo)
	// A 404 says nothing about the target the state is of: the listing of a
	// repository that is gone fails by itself, and a forge that serves the
	// issues only goes on without an identity.
	if err != nil && (changed || !errors.Is(err, readStatusError(http.StatusNotFound))) {
		return nil, err
	}
	other := changed && (now.ID == "" || built.ID != now.ID)
	if other {
		synced, err := store.HasSyncedIssues(ctx, m.pool, project.ID)
		if err != nil {
			return nil, err
		}
		if synced {
			return nil, errOtherRepository
		}
	}
	switch {
	case dryRun && other:
		return nil, nil
	case dryRun:
		return cursor, nil
	}
	if changed {
		slog.Info("forge: the project's forge target changed", "project", project.ID, "same_repository", !other)
	}
	if err := store.RecordForgeRepository(ctx, m.pool, project.ID, now, other); err != nil {
		return nil, err
	}
	return store.ProjectSyncCursor(ctx, m.pool, project.ID)
}

// decidedOver ends a run whose project a PATCH with forge_history decided over
// since it began: the cursor and the mappings are another repository's now.
// The PATCH is refused while the run's row says that it runs, but another ctxd
// process that boots beside this one closes that row
// (store.NormalizeInterruptedSyncs). Asked after a page is applied and before
// its cursor is saved: such a run writes no more than the page it was at, and
// never its since over the new start.
func (m *SyncManager) decidedOver(ctx context.Context, project store.ProjectRow) error {
	cursor, err := store.ProjectSyncCursor(context.WithoutCancel(ctx), m.pool, project.ID)
	if err != nil {
		return err
	}
	began, now := decodeCursor(project.SyncCursor).Repository, decodeCursor(cursor).Repository
	if began == nil || now == nil || *began == *now {
		return nil
	}
	return errDecidedOver
}

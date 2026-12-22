// The repository a run syncs with against the one the project's cursor and
// mappings were built against (issue #619; store.ForgeRepository has the why).
package forge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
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

// RepositoryID is the identity GitHub gives a repository: its number and the
// time it was created, which a rename, a transfer and a move of the whole
// server to another host leave as they are. The number alone is not enough
// between two servers, whose first repositories are both number 1.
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
		return "", errors.New("forge: the repository's answer carries no id or no created_at")
	}
	return fmt.Sprintf("%d %s", r.ID, r.CreatedAt.UTC().Format(time.RFC3339)), nil
}

// checkRepository compares the target of project's forge config with the one
// its sync state was built against and answers the cursor the run goes on
// from:
//
//   - the same target, or none recorded (a project synced before this record
//     existed): the project's cursor as it is;
//   - another target that is the same repository, renamed, transferred or on a
//     server that moved: the same cursor, the record moved to the new target;
//   - another repository, or one the forge cannot tell from it because no sync
//     had asked for the identity: errOtherRepository — unless no issue of the
//     project is mapped yet, then a cursor that starts at its first issue.
//
// The cursor is read anew: the row the run was started with may be older than a
// PATCH that decided over it (store.ForgeHistory), and a run started since
// would save the old one's since.
func (m *SyncManager) checkRepository(ctx context.Context, project store.ProjectRow, client Forge, repo RepoRef, dryRun bool) (json.RawMessage, error) {
	cursor, err := store.ProjectSyncCursor(ctx, m.pool, project.ID)
	if err != nil {
		return nil, err
	}
	built := decodeCursor(cursor).Repository
	target, ok := store.ForgeTargetText(project.Forge)
	if !ok || built == nil || built.Target == target {
		return cursor, nil
	}
	id, err := client.RepositoryID(ctx, repo)
	if err != nil {
		return nil, err
	}
	now := store.ForgeRepository{Target: target, ID: id}
	same := built.ID != "" && built.ID == id
	if !same {
		synced, err := store.HasSyncedIssues(ctx, m.pool, project.ID)
		if err != nil {
			return nil, err
		}
		if synced {
			return nil, errOtherRepository
		}
	}
	if dryRun {
		if same {
			return cursor, nil
		}
		return nil, nil
	}
	if err := store.SetForgeRepository(ctx, m.pool, project.ID, now, !same); err != nil {
		return nil, err
	}
	slog.Info("forge: the project's forge target changed", "project", project.ID, "same_repository", same)
	return store.ProjectSyncCursor(ctx, m.pool, project.ID)
}

// noteRepository records the identity of the repository a run's issue leg has
// read, once per target: the run after a PATCH to another target compares with
// it (checkRepository). A forge that does not answer it is asked again by the
// next run; nothing else of this one depends on it. A run that applies
// nothing builds no state and records none.
func (m *SyncManager) noteRepository(ctx context.Context, project store.ProjectRow, client Forge, repo RepoRef, dryRun bool) {
	built := decodeCursor(project.SyncCursor).Repository
	target, ok := store.ForgeTargetText(project.Forge)
	if dryRun || m.applyIssues == nil || !ok || built != nil && built.Target == target && built.ID != "" {
		return
	}
	id, err := client.RepositoryID(ctx, repo)
	if err == nil {
		err = store.SetForgeRepository(context.WithoutCancel(ctx), m.pool, project.ID, store.ForgeRepository{Target: target, ID: id}, false)
	}
	if err != nil {
		slog.Warn("forge: the repository's identity is not recorded; the next sync asks again", "project", project.ID, "error", err)
	}
}

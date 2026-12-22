// The repository a project's sync state was built against (issue #619).
//
// sync_cursor and context_project_sync_map say how far the pull has read and
// which block is which issue. Both are about one repository: the numbers of
// another one name other issues. A PATCH that names another forge target left
// them as they were, so the first sync of another repository listed it from
// the old one's cursor (its older issues never came), wrote its issues onto
// the old one's blocks of the same number, and the push sent edits of the old
// one's issues to them. Clearing both with the PATCH is as wrong: a repository
// that was renamed or transferred keeps its issues and their numbers, and a
// cleared project creates a second block for every one of them.
//
// So sync_cursor.repository records what the state was built against: the
// target in its normal form (forgeTarget) and the repository's identity at the
// forge, which a rename and a transfer keep. The next sync of another target
// asks the forge for that one's identity and goes on, or stops and leaves the
// decision to the PATCH (forge_history; forge.SyncManager.checkRepository).
package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/pgxdb"
)

// ForgeRepository is sync_cursor.repository: the forge target (ForgeTargetText)
// the cursor and the mappings were built against and the repository's identity
// there ("" until a sync has asked for it).
type ForgeRepository struct {
	Target string `json:"target"`
	ID     string `json:"id"`
}

// ForgeHistory is what a PATCH that sets forge says about the issues the
// project has synced so far (forge_history).
type ForgeHistory string

const (
	// ForgeHistoryUnsaid leaves the decision to the next sync.
	ForgeHistoryUnsaid ForgeHistory = ""
	// ForgeHistoryKeep: the target holds the same issues under the same
	// numbers. The cursor and the mappings go on.
	ForgeHistoryKeep ForgeHistory = "keep"
	// ForgeHistoryNew: the target is another repository. The sync starts at
	// its first issue, and the blocks synced so far belong to it no more.
	ForgeHistoryNew ForgeHistory = "new"
)

// ErrProjectSyncRunning: a PATCH was to decide over the project's sync state
// (ForgeHistory) while a sync of the project runs, which would go on writing
// the state it started from. Nothing was written.
var ErrProjectSyncRunning = errors.New("store: a sync of the project is running")

// ForgeTargetText is the target of a forge config (forgeTarget) as readable
// text; ok=false for one that names no target.
func ForgeTargetText(forge json.RawMessage) (target string, ok bool) {
	c, err := ReadForgeConfig(forge)
	if err != nil {
		return "", false
	}
	target, ok = forgeTarget(c)
	return strings.ReplaceAll(target, "\x00", " "), ok
}

// ProjectSyncCursor reads the project's sync_cursor; nil for a project that is
// gone.
func ProjectSyncCursor(ctx context.Context, pool *pgxpool.Pool, projectID string) (json.RawMessage, error) {
	var cursor json.RawMessage
	err := pool.QueryRow(ctx, `SELECT sync_cursor FROM context_projects WHERE id = $1::uuid`, projectID).Scan(&cursor)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("store: project sync cursor: %w", err)
	}
	return cursor, nil
}

// HasSyncedIssues reports whether a block of the project is mapped to an issue
// or a comment of its forge.
func HasSyncedIssues(ctx context.Context, pool *pgxpool.Pool, projectID string) (bool, error) {
	var has bool
	if err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM context_project_sync_map
		  WHERE project_id = $1::uuid AND entity_kind IN ('issue', 'comment') AND forge_id > 0)`, projectID).Scan(&has); err != nil {
		return false, fmt.Errorf("store: synced issues: %w", err)
	}
	return has, nil
}

// SetForgeRepository records r in sync_cursor. fresh drops everything else the
// cursor holds but the backoff counter: the next listing starts at the
// repository's first issue.
func SetForgeRepository(ctx context.Context, db pgxdb.Execer, projectID string, r ForgeRepository, fresh bool) error {
	b, err := json.Marshal(map[string]ForgeRepository{"repository": r})
	if err != nil {
		return fmt.Errorf("store: forge repository: %w", err)
	}
	if _, err := db.Exec(ctx, `UPDATE context_projects
		    SET sync_cursor = CASE WHEN $3 THEN jsonb_strip_nulls(jsonb_build_object('backoff_n', sync_cursor->'backoff_n'))
		                           ELSE COALESCE(sync_cursor, '{}'::jsonb) END || $2::jsonb
		  WHERE id = $1::uuid`, projectID, string(b), fresh); err != nil {
		return fmt.Errorf("store: forge repository: %w", err)
	}
	return nil
}

// decideForgeHistory applies h to the project's sync state, for a write of
// forge that holds the project row (dropsForgeToken) and has not written it
// yet.
func decideForgeHistory(ctx context.Context, tx pgx.Tx, projectID string, forge json.RawMessage, h ForgeHistory) error {
	target, ok := ForgeTargetText(forge)
	if !ok {
		return fmt.Errorf("store: forge history: the forge config names no target")
	}
	// A run's row takes a key share of the project row, so none starts while
	// this transaction holds it, and one that started before is seen here.
	var running bool
	var stored json.RawMessage
	var cursor struct{ Repository *ForgeRepository }
	err := tx.QueryRow(ctx, `SELECT forge, COALESCE(sync_cursor, '{}'::jsonb),
		    EXISTS (SELECT 1 FROM context_project_sync_runs r WHERE r.project_id = p.id AND r.status = 'running')
		  FROM context_projects p WHERE id = $1::uuid`, projectID).Scan(&stored, &cursor, &running)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return nil // vanished: the UPDATE finds no row (404)
	case err != nil:
		return fmt.Errorf("store: forge history: %w", err)
	case running:
		return ErrProjectSyncRunning
	}
	if h == ForgeHistoryNew {
		built, _ := ForgeTargetText(stored)
		if cursor.Repository != nil {
			built = cursor.Repository.Target
		}
		if err := setSyncMapsAside(ctx, tx, projectID, built, target); err != nil {
			return err
		}
	}
	return SetForgeRepository(ctx, tx, projectID, ForgeRepository{Target: target}, h == ForgeHistoryNew)
}

// asideKind is what a mapping's entity_kind carries behind "issue" or
// "comment" while the project syncs with another repository than target.
func asideKind(target string) string {
	sum := sha256.Sum256([]byte(target))
	return "@" + hex.EncodeToString(sum[:8])
}

// setSyncMapsAside takes the mappings the project built against the forge
// target built out of its sync, and takes back the ones it had set aside for
// target. A mapping set aside keeps its block, its number and its base, under
// an entity_kind no pull and no push reads: the pull creates the new
// repository's issue of that number, the push sends an edit of the block
// nowhere. Its conflict and its push gate go, they were questions about the
// other forge; the pull asks them again when the mapping comes back. A
// deleted mapping instead would have the pull create each issue a second time
// when the project returns to that repository.
//
// Drafts (forge_id 0) stay: they are the project's and are created at the
// forge it syncs with — but a drafted comment goes aside with its issue.
func setSyncMapsAside(ctx context.Context, tx pgx.Tx, projectID, built, target string) error {
	if _, err := tx.Exec(ctx, `UPDATE context_project_sync_map m
		    SET entity_kind = m.entity_kind || $2, conflict = false, conflict_at = NULL,
		        metadata = m.metadata - 'forge_seen' - 'hold_pending',
		        synced_at = CASE WHEN m.synced_at = 'infinity'::timestamptz THEN '-infinity'::timestamptz ELSE m.synced_at END
		  WHERE m.project_id = $1::uuid AND m.entity_kind IN ('issue', 'comment')
		    AND (m.forge_id > 0 OR m.entity_kind = 'comment' AND EXISTS (
		           SELECT 1 FROM context_blocks b JOIN context_project_sync_map i ON i.block_id = b.parent_id
		            WHERE b.id = m.block_id AND i.project_id = m.project_id AND i.forge_id > 0))`,
		projectID, asideKind(built)); err != nil {
		return fmt.Errorf("store: set sync maps aside: %w", err)
	}
	if _, err := tx.Exec(ctx, `UPDATE context_project_sync_map SET entity_kind = split_part(entity_kind, '@', 1)
		  WHERE project_id = $1::uuid AND entity_kind IN ('issue' || $2, 'comment' || $2)`,
		projectID, asideKind(target)); err != nil {
		return fmt.Errorf("store: take sync maps back: %w", err)
	}
	return nil
}

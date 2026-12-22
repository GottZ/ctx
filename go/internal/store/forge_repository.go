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
// forge, which a rename and a transfer keep. Every sync asks the forge for the
// identity of its target and goes on, or stops and leaves the decision to the
// PATCH (forge_history; forge.SyncManager.checkRepository): another repository
// can have the same target, created again under the name.
//
// The mappings of a repository the project no longer syncs with are set aside,
// not deleted (setSyncMapsAside), and taken up again when a sync finds itself
// at that repository with none mapped (RecordForgeRepository).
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
// there, "" while no sync has it from the forge. Was is the identity a PATCH
// said the same issues had before ("keep"), until a sync has the new one. An
// empty Target is one nothing tells any more (unrecordedRepository).
type ForgeRepository struct {
	Target string `json:"target"`
	ID     string `json:"id"`
	Was    string `json:"was,omitempty"`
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

// The mark of a project's running sync: a SHARED SESSION advisory lock, as a
// tenant's running delete holds one (tenantDeleteHoldSQL), from before the
// run's row to after its end. The row alone does not say it: a ctxd that boots
// closes every row that says "running", those of a run in another process on
// the same database among them (NormalizeInterruptedSyncs), and that run goes
// on. Nothing waits for the lock; a run whose process dies leaves none.
const (
	projectSyncHoldSQL    = `SELECT pg_advisory_lock_shared(hashtext('ctx:project-sync'), hashtext($1::uuid::text))`
	projectSyncReleaseSQL = `SELECT pg_advisory_unlock_shared(hashtext('ctx:project-sync'), hashtext($1::uuid::text))`

	// projectSyncRunningSQL: a sync of the project $1 runs, by its mark or, for
	// one of a release before the mark, by its row.
	projectSyncRunningSQL = `(EXISTS (SELECT 1 FROM pg_locks l WHERE ` + advisoryHeldSQL + `
     AND l.classid = hashtext('ctx:project-sync')::oid AND l.objid = hashtext($1::uuid::text)::oid)
  OR EXISTS (SELECT 1 FROM context_project_sync_runs WHERE project_id = $1::uuid AND status = 'running'))`
)

// HoldProjectSync takes the mark of a running sync of the project, before the
// run's row (StartSyncRun), and returns what gives it back.
func HoldProjectSync(ctx context.Context, pool *pgxpool.Pool, projectID string) (release func(), err error) {
	return holdSession(ctx, pool, "store: project sync: hold", projectSyncHoldSQL, projectSyncReleaseSQL, projectID)
}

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

// syncedIssuesSQL: the project $1 maps a block to an issue or a comment of the
// repository it syncs with.
const syncedIssuesSQL = `EXISTS (SELECT 1 FROM context_project_sync_map
  WHERE project_id = $1::uuid AND entity_kind IN ('issue', 'comment') AND forge_id > 0)`

// HasSyncedIssues reports whether a block of the project is mapped to an issue
// or a comment of the repository it syncs with, and whether it has drafts, the
// ones the next push creates there.
func HasSyncedIssues(ctx context.Context, q pgxdb.Rower, projectID string) (synced, drafts bool, err error) {
	if err := q.QueryRow(ctx, `SELECT `+syncedIssuesSQL+`, EXISTS (SELECT 1 FROM context_project_sync_map
		  WHERE project_id = $1::uuid AND entity_kind IN ('issue', 'comment') AND forge_id = 0)`, projectID).Scan(&synced, &drafts); err != nil {
		return false, false, fmt.Errorf("store: synced issues: %w", err)
	}
	return synced, drafts, nil
}

// RecordForgeRepository records r in sync_cursor, before a sync lists it.
// fresh drops everything else the cursor holds but the backoff counter: the
// listing starts at the repository's first issue. The mappings set aside for r
// are taken up again when no issue is mapped now — after a decision for
// "new", or on the way back from a repository that gave none; without them
// the listing would create a second block for each of their issues.
func RecordForgeRepository(ctx context.Context, pool *pgxpool.Pool, projectID string, r ForgeRepository, fresh bool) error {
	return pgxdb.Write(ctx, pool, pgxdb.At("store: forge repository"), func(tx pgx.Tx) error {
		if err := HoldProjectTenant(ctx, tx, projectID); err != nil {
			return err
		}
		if err := setForgeRepository(ctx, tx, projectID, r, fresh); err != nil {
			return err
		}
		// By the identity, or by the target where the forge gives none. What was
		// set aside by its target, before a sync had an identity, is not taken
		// up by one that has: the name does not say that it is that repository.
		of := r.ID
		if of == "" {
			of = r.Target
		}
		if _, err := tx.Exec(ctx, `UPDATE context_project_sync_map SET entity_kind = split_part(entity_kind, '@', 1)
			  WHERE project_id = $1::uuid AND entity_kind IN ('issue' || $2, 'comment' || $2)
			    AND NOT `+syncedIssuesSQL, projectID, asideKey(of)); err != nil {
			return fmt.Errorf("store: take sync maps up: %w", err)
		}
		return nil
	})
}

func setForgeRepository(ctx context.Context, db pgxdb.Execer, projectID string, r ForgeRepository, fresh bool) error {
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
// yet. Where no issue is mapped there is nothing to keep: both values start at
// the target's first issue. "keep" drops the recorded identity, for the same
// target too: the next sync takes the one it finds. Without a word, a write of
// another target records the stored one for a project no sync has recorded yet,
// so the next sync knows that it changed.
func decideForgeHistory(ctx context.Context, tx pgx.Tx, projectID string, forge json.RawMessage, h ForgeHistory) error {
	target, ok := ForgeTargetText(forge)
	if !ok && h != ForgeHistoryUnsaid {
		return fmt.Errorf("store: forge history: the forge config names no target")
	}
	// A run takes its mark and then its row, which takes a key share of the
	// project row: one that took the mark before this read is seen here, and
	// one after it waits for this transaction with its row, reads its cursor
	// after that and ends when its forge is another one now (ProjectToken).
	var running, synced bool
	var stored json.RawMessage
	var cursor struct {
		Repository       *ForgeRepository
		Issues, Comments json.RawMessage // set once a sync has listed a page
	}
	err := tx.QueryRow(ctx, `SELECT forge, COALESCE(sync_cursor, '{}'::jsonb), `+syncedIssuesSQL+`,
		    `+projectSyncRunningSQL+`
		  FROM context_projects WHERE id = $1::uuid`, projectID).Scan(&stored, &cursor, &synced, &running)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return nil // vanished: the UPDATE finds no row (404)
	case err != nil:
		return fmt.Errorf("store: forge history: %w", err)
	}
	built := cursor.Repository
	if built == nil {
		built = unrecordedRepository(stored)
	}
	if h == ForgeHistoryUnsaid {
		listed := synced || cursor.Issues != nil || cursor.Comments != nil
		if cursor.Repository != nil || built.Target == target || !listed {
			return nil
		}
		return setForgeRepository(ctx, tx, projectID, *built, false)
	}
	if running {
		return ErrProjectSyncRunning
	}
	was, _ := ForgeTargetText(stored)
	if h == ForgeHistoryNew && built.Target == target && built.Identity() == "" && was != target {
		// Back at the repository the mappings are of, before any sync elsewhere
		// and before one had its identity: they stand.
		return setForgeRepository(ctx, tx, projectID, *built, !synced)
	}
	now := ForgeRepository{Target: target}
	if h == ForgeHistoryNew {
		if err := setSyncMapsAside(ctx, tx, projectID, asideFor(built, target, was)); err != nil {
			return err
		}
	} else if synced {
		now.Was = built.Identity()
	}
	return setForgeRepository(ctx, tx, projectID, now, h == ForgeHistoryNew || !synced)
}

// unrecordedRepository is what the sync state of a project no sync has
// recorded was built against, as far as its stored forge config tells. One no
// sync runs with (CheckForgeConfig, no owner or repo) tells nothing: what such
// a project synced, it synced before that value was written or before a rule
// refused it. The record then names no target, and the next sync asks about
// whatever the PATCH named, instead of going on with it.
func unrecordedRepository(stored json.RawMessage) *ForgeRepository {
	c, err := ReadForgeConfig(stored)
	if err != nil || c.Owner == "" || c.Repo == "" || CheckForgeConfig(c) != nil {
		return &ForgeRepository{}
	}
	target, _ := ForgeTargetText(stored)
	return &ForgeRepository{Target: target}
}

// Identity is the identity r's mappings are known by: the forge's, or the one
// a PATCH carried over.
func (r *ForgeRepository) Identity() string {
	if r.ID != "" {
		return r.ID
	}
	return r.Was
}

// asideKey is what a mapping's entity_kind carries behind "issue" or
// "comment" while the project syncs with another repository than of, its
// identity or, without one, its target.
func asideKey(of string) string {
	sum := sha256.Sum256([]byte(of))
	return "@" + hex.EncodeToString(sum[:8])
}

// asideFor is the key of the mappings built against built when a PATCH says
// "new" about target, where forge named stored before: a later sync of built
// takes them up again, the next one when the PATCH only leads back to it.
// Where nothing but the PATCH tells two repositories apart — it sets the forge
// that stands, the mappings are of it, and no sync has its identity —, no sync
// could tell that it is back, and none takes them up; nor where nothing tells
// what they are of.
func asideFor(built *ForgeRepository, target, stored string) string {
	switch {
	case built.Identity() != "":
		return asideKey(built.Identity())
	case built.Target == "", built.Target == target && stored == target:
		return asideUnknown
	}
	return asideKey(built.Target)
}

// asideUnknown is the key no sync takes a mapping up by.
const asideUnknown = "@unknown"

// setSyncMapsAside takes the project's mappings out of its sync. A mapping set
// aside keeps its block, its number and its base, under an entity_kind no pull
// and no push reads: the pull creates the new repository's issue of that
// number, the push sends an edit of the block nowhere. Its conflict and its
// push gate go, they were questions about the other forge; the pull asks them
// again when the mapping is taken up. A deleted mapping instead would have the
// pull create each issue a second time when the project returns to that
// repository. A number that is set aside under key already keeps that mapping,
// and the second one goes under asideUnknown: a wrong "keep" had another
// repository's blocks go on as key's issues.
//
// Drafts (forge_id 0) stay: they are the project's and are created at the
// forge it syncs with — but a drafted comment goes aside with its issue.
func setSyncMapsAside(ctx context.Context, tx pgx.Tx, projectID, key string) error {
	if _, err := tx.Exec(ctx, `UPDATE context_project_sync_map
		    SET synced_at = '-infinity'::timestamptz
		  WHERE project_id = $1::uuid AND entity_kind IN ('issue', 'comment') AND synced_at = 'infinity'::timestamptz`, projectID); err != nil {
		return fmt.Errorf("store: set sync maps aside: %w", err)
	}
	if _, err := tx.Exec(ctx, `UPDATE context_project_sync_map m
		    SET entity_kind = m.entity_kind || CASE WHEN m.forge_id > 0 AND EXISTS (
		            SELECT 1 FROM context_project_sync_map o WHERE o.project_id = m.project_id
		               AND o.entity_kind = m.entity_kind || $2 AND o.forge_id = m.forge_id) THEN $3 ELSE $2 END,
		        conflict = false, conflict_at = NULL,
		        metadata = m.metadata - 'forge_seen' - 'hold_pending'
		  WHERE m.project_id = $1::uuid AND m.entity_kind IN ('issue', 'comment')
		    AND (m.forge_id > 0 OR m.entity_kind = 'comment' AND EXISTS (
		           SELECT 1 FROM context_blocks b JOIN context_project_sync_map i ON i.block_id = b.parent_id
		            WHERE b.id = m.block_id AND i.project_id = m.project_id AND i.entity_kind = 'issue' AND i.forge_id > 0))`,
		projectID, key, asideUnknown); err != nil {
		return fmt.Errorf("store: set sync maps aside: %w", err)
	}
	return nil
}

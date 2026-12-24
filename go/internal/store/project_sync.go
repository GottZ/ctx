// Forge sync-state store layer (workflow I-F, design/02-issue-workflow.md §4.5;
// migration 080). DB-CRUD for the project register's sync-state columns
// (sync_status/sync_enabled/last_error/backoff_until/last_sync_at/token_secret/
// sync_cursor), the per-run history (context_project_sync_runs, 079) and a
// read-only count over the issue↔block mapping (context_project_sync_map, 080).
//
// I-F WRITES the sync STATE (cursor, backoff, run rows) and the token REF; it
// does NOT write context_project_sync_map rows — those need a block_id, which
// only the Pull-APPLY step (Welle I-G) mints (§3.5, migration 080 header).
package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/GottZ/ctx/internal/pgxdb"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// SyncRunRow is one context_project_sync_runs row (079) — the counting
// substrate for run-state and the diagnosis history behind forge-sync-status.
type SyncRunRow struct {
	ID         string          `json:"id"`
	ProjectID  string          `json:"project_id"`
	StartedAt  time.Time       `json:"started_at"`
	FinishedAt *time.Time      `json:"finished_at"`
	Status     string          `json:"status"` // running | done | error | interrupted
	Error      *string         `json:"error,omitempty"`
	Stats      json.RawMessage `json:"stats"`
}

const syncRunSelect = `id, project_id::text, started_at, finished_at, status, error, stats`

func scanSyncRun(row pgx.Row) (*SyncRunRow, error) {
	r := &SyncRunRow{}
	err := row.Scan(&r.ID, &r.ProjectID, &r.StartedAt, &r.FinishedAt, &r.Status, &r.Error, &r.Stats)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("store: scan sync run: %w", err)
	}
	return r, nil
}

// StartSyncRun inserts a fresh running row and returns it. The row is the
// durable trace of a run; the in-memory run-state (forge.SyncManager) is the
// single-flight gate (§4.4/§4.5.5). status defaults to 'running' (079).
func StartSyncRun(ctx context.Context, pool *pgxpool.Pool, projectID string) (*SyncRunRow, error) {
	return scanSyncRun(pool.QueryRow(ctx,
		`INSERT INTO context_project_sync_runs (project_id) VALUES ($1::uuid)
		 RETURNING `+syncRunSelect, projectID))
}

// FinishSyncRun closes a run: finished_at=now, status (done|error|interrupted),
// error text (empty = NULL) and the Achse-02 stats blob (fetched/prs_skipped/…).
func FinishSyncRun(ctx context.Context, pool *pgxpool.Pool, runID, status, errMsg string, stats json.RawMessage) error {
	var errArg any
	if errMsg != "" {
		errArg = errMsg
	}
	if len(stats) == 0 {
		stats = json.RawMessage(`{}`)
	}
	_, err := pool.Exec(ctx,
		`UPDATE context_project_sync_runs
		    SET finished_at = now(), status = $2, error = $3, stats = $4::jsonb
		  WHERE id = $1::uuid`, runID, status, errArg, stats)
	if err != nil {
		return fmt.Errorf("store: finish sync run: %w", err)
	}
	return nil
}

// LatestSyncRun returns the newest run for a project, or (nil, nil) if none.
func LatestSyncRun(ctx context.Context, pool *pgxpool.Pool, projectID string) (*SyncRunRow, error) {
	return scanSyncRun(pool.QueryRow(ctx,
		`SELECT `+syncRunSelect+` FROM context_project_sync_runs
		  WHERE project_id = $1::uuid ORDER BY started_at DESC LIMIT 1`, projectID))
}

// SyncStatePatch carries the mutable sync-state columns; a nil field is left
// unchanged (COALESCE). ClearBackoff/ClearError/ClearLastError are explicit
// resets (a nil pointer can not express "set NULL", so a successful run needs a
// way to clear a prior backoff/error).
type SyncStatePatch struct {
	SyncStatus   *string
	SyncEnabled  *bool
	LastError    *string
	ClearError   bool
	ClearBackoff bool // a backoff is set by FailProjectSync
	SetLastSync  bool // stamp last_sync_at = now()
}

// SetProjectSyncState updates the sync-state columns fail-safe (a NULL id is a
// no-op error). The found=false tenant gate (§4.5.5/S13) uses this to set
// sync_enabled=false + last_error atomically.
func SetProjectSyncState(ctx context.Context, pool *pgxpool.Pool, id string, p SyncStatePatch) error {
	if id == "" {
		return fmt.Errorf("store: sync state: id required")
	}
	var errArg any
	if p.ClearError {
		errArg = nil
	} else if p.LastError != nil {
		errArg = *p.LastError
	}
	// COALESCE keeps unset scalar fields; error/backoff are set explicitly when
	// their Clear/value flags fire, else left as-is via the $flag guards.
	_, err := pool.Exec(ctx,
		`UPDATE context_projects SET
		    sync_status   = COALESCE($2, sync_status),
		    sync_enabled  = COALESCE($3, sync_enabled),
		    last_error    = CASE WHEN $4 THEN $5 ELSE last_error END,
		    backoff_until = CASE WHEN $6 THEN NULL ELSE backoff_until END,
		    last_sync_at  = CASE WHEN $7 THEN now() ELSE last_sync_at END
		  WHERE id = $1::uuid`,
		id, p.SyncStatus, p.SyncEnabled,
		p.ClearError || p.LastError != nil, errArg,
		p.ClearBackoff,
		p.SetLastSync)
	if err != nil {
		return fmt.Errorf("store: set sync state: %w", err)
	}
	return nil
}

// SyncRunWith is what a sync run went to its forge with: the config it was started
// with and, once it has read it (TokenRead), the seal of its token
// (SealedSecret.Nonce), nil for a project without one.
type SyncRunWith struct {
	Forge     json.RawMessage
	TokenRead bool
	Token     []byte
}

// FailProjectSync records a sync run that failed at the forge with ran:
// sync_status error and lastError, and with the backoff until its
// count, backoffN. The backoff is about that forge and that token, so it is
// written only while the project still names both (of a run that ended before it
// read a token, that forge). A PATCH that set forge, or a
// token set while the run was under way, ended the backoff, and the run put the
// wait of the old one on the new one (issues #509 and #839). backedOff says that it
// was written.
//
// The project row is locked in a statement of its own: the token's writer has it
// from before the secret's write to its commit (LockForgeTarget), so the
// statement after it sees the token that stays. In one statement the row that was
// waited for is read anew, the secret beside it is not.
func FailProjectSync(ctx context.Context, pool *pgxpool.Pool, id string, ran SyncRunWith, lastError string, until time.Time, backoffN int) (backedOff bool, err error) {
	err = pgxdb.Write(ctx, pool, pgxdb.At("store: fail project sync"), func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT 1 FROM context_projects WHERE id = $1::uuid FOR NO KEY UPDATE`, id); err != nil {
			return fmt.Errorf("store: fail project sync: %w", err)
		}
		err := tx.QueryRow(ctx, `
			WITH now AS (
			  SELECT p.id, p.forge = $3::jsonb AND (NOT $7 OR s.nonce IS NOT DISTINCT FROM $6::bytea) AS same
			    FROM context_projects p LEFT JOIN context_secrets s ON s.scope = p.scope AND s.name = p.token_secret
			   WHERE p.id = $1::uuid)
			UPDATE context_projects p
			   SET sync_status = 'error', last_error = $2,
			       backoff_until = CASE WHEN now.same THEN $4::timestamptz ELSE p.backoff_until END,
			       sync_cursor = CASE WHEN now.same THEN p.sync_cursor || jsonb_build_object('backoff_n', $5::int) ELSE p.sync_cursor END
			  FROM now WHERE p.id = now.id
			RETURNING now.same`, id, lastError, string(ran.Forge), until, backoffN, ran.Token, ran.TokenRead).Scan(&backedOff)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("store: fail project sync: %w", err)
		}
		return nil
	})
	return backedOff && err == nil, err
}

// SetProjectSyncCursor persists the forge-side progress cursor (ETag/since;
// Achse-02 contract, 079 sync_cursor JSONB). Per-page persistence for 10k+
// resumability rides this call. cursor must be a JSON object.
func SetProjectSyncCursor(ctx context.Context, pool *pgxpool.Pool, id string, cursor json.RawMessage) error {
	if len(cursor) == 0 {
		cursor = json.RawMessage(`{}`)
	}
	_, err := pool.Exec(ctx,
		`UPDATE context_projects SET sync_cursor = $2::jsonb WHERE id = $1::uuid`, id, string(cursor))
	if err != nil {
		return fmt.Errorf("store: set sync cursor: %w", err)
	}
	return nil
}

// MergeProjectSyncCursor merges patch into sync_cursor (jsonb `||`), preserving
// the fetch keys (etag/since) other callers manage. The backoff-attempt counter
// (backoff_n) rides this call so the offline-first resilience state (§4.5.3) does
// not clobber the fetch cursor.
func MergeProjectSyncCursor(ctx context.Context, pool *pgxpool.Pool, id string, patch json.RawMessage) error {
	if len(patch) == 0 {
		return nil
	}
	_, err := pool.Exec(ctx,
		`UPDATE context_projects SET sync_cursor = sync_cursor || $2::jsonb WHERE id = $1::uuid`,
		id, string(patch))
	if err != nil {
		return fmt.Errorf("store: merge sync cursor: %w", err)
	}
	return nil
}

// SetProjectToken records the NAME of the sealed PAT secret on the register
// (never the PAT — the plaintext lives ONLY in context_secrets, §5.4). Runs
// TX-bound so the seal (PutSecret) and the ref update commit atomically.
func SetProjectToken(ctx context.Context, tx pgx.Tx, id, secretName string) error {
	_, err := tx.Exec(ctx,
		`UPDATE context_projects SET token_secret = $2, backoff_until = NULL WHERE id = $1::uuid`, id, secretName)
	if err != nil {
		return fmt.Errorf("store: set project token ref: %w", err)
	}
	return nil
}

// ConflictCount returns the number of mapping rows currently flagged conflict
// for a project (forge-sync-status surface, §4.5.2). Read-only; the mapping
// rows themselves are written by I-G apply.
func ConflictCount(ctx context.Context, pool *pgxpool.Pool, projectID string) (int, error) {
	var n int
	err := pool.QueryRow(ctx,
		`SELECT count(*) FROM context_project_sync_map WHERE project_id = $1::uuid AND conflict`,
		projectID).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("store: conflict count: %w", err)
	}
	return n, nil
}

// ── I-G Pull-APPLY mapping writes (design/02 §3.5/§3.6/§4.5.2) ────────────────
// I-F ships the mapping TABLE and reads it (ConflictCount); I-G MINTS the rows:
// every write below carries a block_id (NOT NULL, 080), so a mapping row is
// structurally inseparable from a real block — the ownership boundary in the 080
// header. base_hash is the sha256 canonical projection at last successful sync
// (§3.6, W16 — never a timestamp); forge_updated_at is never a direction input
// either: it is the forge's updated_at of the version a pull last applied, of
// the write a push last recorded (its answer's, issue #509), or of a newer
// version a pull saw and did not apply — the one it flagged the mapping over,
// or one with the base's content (RecordForgeObservation, issue #509) — and the pull
// uses it only to order its fetch against that observation (an older fetch
// writes nothing, the same stamp after a moved base is flagged —
// forge.olderOrUnordered, issue #491). Every write is Tx-bound (the apply
// couples block + mapping in one Tx so a half-written mapping can never exist).

// SyncMap is one context_project_sync_map row as the 3-way apply needs it: the
// stored base_hash + the conflict flag drive the direction decision (§4.5.2).
// BaseFields is the canonical projection JSON at the last base write — the push
// field-diff (Welle I-H, §4.5.2) reads it to send only CHANGED fields; nil on a
// legacy row (the push then falls back to a full-projection push). It is stored
// under metadata.base_fields, never a direction input (like base_hash it is a
// SNAPSHOT, not a timestamp — W16).
type SyncMap struct {
	ProjectID      string
	EntityKind     string
	ForgeID        int64
	BlockID        string
	BaseHash       string
	BaseFields     json.RawMessage
	Conflict       bool
	ForgeUpdatedAt *time.Time
	// PullGate: a remote resolution keeps the mapping out of the push until
	// a pull decided over the entity (synced_at 'infinity', issue #509;
	// ResolveSyncMapConflict, OpenPullGate).
	PullGate bool
}

// GetSyncMapsByForge batch-loads the mapping rows for a page of forge ids of one
// kind, keyed forge_id→row — ONE query per page, no N+1 on the direction lookup
// (§6, 10k+ issues/repo). forge_id 0 (local-only, I-H push) is never a fetch id,
// so ctx-only mappings are naturally untouched by a pull. A forge id with no
// mapping is simply absent from the result (⇒ the pull-create case, §4.5.2).
func GetSyncMapsByForge(ctx context.Context, q pgxdb.Querier, projectID, kind string, forgeIDs []int64) (map[int64]SyncMap, error) {
	out := make(map[int64]SyncMap, len(forgeIDs))
	if len(forgeIDs) == 0 {
		return out, nil
	}
	rows, err := q.Query(ctx,
		`SELECT entity_kind, forge_id, block_id::text, base_hash, conflict, forge_updated_at,
		        metadata->'base_fields', synced_at = 'infinity'::timestamptz
		   FROM context_project_sync_map
		  WHERE project_id = $1::uuid AND entity_kind = $2 AND forge_id = ANY($3::bigint[])`,
		projectID, kind, forgeIDs)
	if err != nil {
		return nil, fmt.Errorf("store: get sync maps: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		m := SyncMap{ProjectID: projectID}
		if err := rows.Scan(&m.EntityKind, &m.ForgeID, &m.BlockID, &m.BaseHash, &m.Conflict, &m.ForgeUpdatedAt, &m.BaseFields, &m.PullGate); err != nil {
			return nil, fmt.Errorf("store: scan sync map: %w", err)
		}
		out[m.ForgeID] = m
	}
	return out, rows.Err()
}

// LockForgeEntity keeps every other pull from creating the block of one forge
// entity until the caller's transaction ends, and answers the entity's mapping
// if it has one by now: two ctxd instances list a new one at once, and each
// made a block of a comment. A transaction creates one entity, so it holds one of
// these locks, taken first.
func LockForgeEntity(ctx context.Context, tx pgx.Tx, projectID, kind string, forgeID int64) (m SyncMap, mapped bool, err error) {
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('ctx:forge-entity'), hashtext($1))`,
		fmt.Sprintf("%s:%s:%d", projectID, kind, forgeID)); err != nil {
		return SyncMap{}, false, fmt.Errorf("store: lock forge entity: %w", err)
	}
	maps, err := GetSyncMapsByForge(ctx, tx, projectID, kind, []int64{forgeID})
	m, mapped = maps[forgeID]
	return m, mapped, err
}

// GateSyncMap puts the mapping of blockID behind the push gate
// (SyncMapResolution.PullGate) over a forge version of hash forgeH ("" for one
// nobody could read) and stamp at that a pull saw and could not take in: the push
// leaves it alone until a pull decided over its entity, which opens the gate
// whatever it decides. The stamp is recorded, so a fetch from before that version
// is an older one and decides nothing. A flagged mapping takes the stamp alone:
// the push leaves it be already, and the version its flag recorded is not the
// forge's any more. One whose base is that version is left as it is.
func GateSyncMap(ctx context.Context, db pgxdb.Execer, blockID, forgeH string, at *time.Time) error {
	for _, set := range []string{
		`synced_at = 'infinity'::timestamptz, forge_updated_at = GREATEST(forge_updated_at, $3::timestamptz) WHERE NOT conflict`,
		`forge_updated_at = GREATEST(forge_updated_at, $3::timestamptz) WHERE conflict`,
	} {
		if _, err := db.Exec(ctx, `UPDATE context_project_sync_map SET `+set+` AND block_id = $1::uuid AND base_hash <> $2`, blockID, forgeH, at); err != nil {
			return fmt.Errorf("store: gate sync map: %w", err)
		}
	}
	return nil
}

// GateMissingEntity puts the mapping of blockID behind the push gate over an
// entity the push found missing on the forge. A row another writer moved since
// the push listed it, off base or off stamp, is left alone: a pull that took the
// entity in once more decides over it, and gated after that nothing would open
// it. gated says whether it is behind the gate now; a flagged one is not either.
func GateMissingEntity(ctx context.Context, db pgxdb.Execer, blockID, base string, stamp *time.Time) (gated bool, err error) {
	tag, err := db.Exec(ctx, `
		UPDATE context_project_sync_map SET synced_at = 'infinity'::timestamptz
		 WHERE block_id = $1::uuid AND NOT conflict AND base_hash = $2 AND forge_updated_at IS NOT DISTINCT FROM $3::timestamptz`,
		blockID, base, stamp)
	if err != nil {
		return false, fmt.Errorf("store: gate missing entity: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

// NoteSyncMapBody writes the snapshot of the base of blockID's mapping anew
// where it differs in the note of a cut body alone: base_hash, synced_at, the
// flag and the forge stamp stay.
func NoteSyncMapBody(ctx context.Context, tx pgx.Tx, blockID string, baseFields json.RawMessage) error {
	if _, err := tx.Exec(ctx, `UPDATE context_project_sync_map SET metadata = metadata || $2::jsonb WHERE block_id = $1::uuid`,
		blockID, baseFieldsMeta(baseFields)); err != nil {
		return fmt.Errorf("store: note sync map body: %w", err)
	}
	return nil
}

// InsertSyncMap writes the mapping row of a pull-create (§4.5.2 creation case):
// (project, kind, forge_id) → block_id with base_hash = the projection just
// pulled. Tx-bound (couples to the block insert). ON CONFLICT DO NOTHING keeps a
// re-applied create idempotent (a concurrent create of the same forge id is a
// no-op, not a 23505 abort of the run).
func InsertSyncMap(ctx context.Context, tx pgx.Tx, m SyncMap) error {
	meta := baseFieldsMeta(m.BaseFields)
	_, err := tx.Exec(ctx,
		`INSERT INTO context_project_sync_map
		   (project_id, entity_kind, forge_id, block_id, base_hash, forge_updated_at, metadata)
		 VALUES ($1::uuid, $2, $3, $4::uuid, $5, $6, $7::jsonb)
		 ON CONFLICT (project_id, entity_kind, forge_id, block_id) DO NOTHING`,
		m.ProjectID, m.EntityKind, m.ForgeID, m.BlockID, m.BaseHash, m.ForgeUpdatedAt, meta)
	if err != nil {
		return fmt.Errorf("store: insert sync map: %w", err)
	}
	return nil
}

// baseFieldsMeta wraps a canonical projection snapshot in the mapping-metadata
// shape {"base_fields": <json>}; a nil snapshot yields '{}' (legacy row, no
// snapshot — the push falls back to a full-projection push).
func baseFieldsMeta(fields json.RawMessage) string {
	if len(fields) == 0 {
		return `{}`
	}
	obj, err := json.Marshal(map[string]json.RawMessage{"base_fields": fields})
	if err != nil {
		return `{}`
	}
	return string(obj)
}

// LockSyncMap reads the mapping row of blockID inside the pull's transaction
// and locks it FOR NO KEY UPDATE, the lock the row's own UPDATE takes (no key
// column of it changes on the pull side). The pull decided its direction on a
// page-wide read without a lock, and another ctxd instance can write the row
// since — its push advances the base, its pull converges or flags it; the pull
// decides again on the row this returns (issue #491). Lock order: the block
// row first (LockPulledBlock, after the targets of its references below its
// id, issue #503), then this one — the order of every writer of
// both (AdvancePushBase, FinalizePushCreateIssue's rename aside, which runs
// on a forge_id 0 row no pull reads). Between the two the lock of the project's
// mappings (shareSyncMaps): the pull may write the block after this. ok=false: the
// block has no mapping row.
func LockSyncMap(ctx context.Context, tx pgx.Tx, blockID string) (SyncMap, bool, error) {
	if err := shareSyncMaps(ctx, tx, blockID); err != nil {
		return SyncMap{}, false, err
	}
	var m SyncMap
	err := tx.QueryRow(ctx,
		`SELECT project_id::text, entity_kind, forge_id, block_id::text, base_hash, conflict, forge_updated_at,
		        metadata->'base_fields', synced_at = 'infinity'::timestamptz
		   FROM context_project_sync_map
		  WHERE block_id = $1::uuid
		    FOR NO KEY UPDATE`, blockID).Scan(&m.ProjectID, &m.EntityKind, &m.ForgeID, &m.BlockID, &m.BaseHash,
		&m.Conflict, &m.ForgeUpdatedAt, &m.BaseFields, &m.PullGate)
	if errors.Is(err, pgx.ErrNoRows) {
		return SyncMap{}, false, nil
	}
	if err != nil {
		return SyncMap{}, false, fmt.Errorf("store: lock sync map: %w", err)
	}
	return m, true, nil
}

// UpdateSyncMapBase rewrites base_hash after a pull-apply (base := forgeH) or a
// convergence (base := the version block and forge agreed on). It CLEARS any
// conflict flag — a resolved direction ends the conflict — and the forge
// snapshot the flag kept (metadata.forge_seen, issue #509). Keyed on block_id
// (the per-block unique index). Tx-bound so it commits with the block update
// (or, for convergence, alone: no block write, only the base advance, §4.5.2).
//
// syncedAt is the time of the block version the base records, while the
// caller holds the block locked and it still is that version: the pull's own
// write (its updated_at), or the version a convergence found. The candidate
// filter (aheadOfBaseSQL) then lists every later local write, whenever its
// transaction began: the row it leaves has another updated_at than syncedAt
// (issues #491, #452).
//
// nil means the block moved past the version since (a convergence the pull
// read, and a local write committed before the lock): synced_at :=
// -infinity, so the row stays a push candidate whatever
// updated_at that write stored, and the push diffs it against the base this
// writes — the version the forge holds. synced_at is compared in SQL only
// (AdvancePushBase).
func UpdateSyncMapBase(ctx context.Context, tx pgx.Tx, blockID, baseHash string, baseFields json.RawMessage, forgeUpdatedAt, syncedAt *time.Time) error {
	_, err := tx.Exec(ctx,
		`UPDATE context_project_sync_map
		    SET base_hash = $2, forge_updated_at = $3,
		        synced_at = COALESCE($5::timestamptz, '-infinity'::timestamptz),
		        conflict = false, conflict_at = NULL,
		        metadata = ((metadata || $4::jsonb) - 'forge_seen') - 'hold_pending'
		  WHERE block_id = $1::uuid`,
		blockID, baseHash, forgeUpdatedAt, baseFieldsMeta(baseFields), syncedAt)
	if err != nil {
		return fmt.Errorf("store: update sync map base: %w", err)
	}
	return nil
}

// FlagSyncMapConflict marks a both-ahead mapping (§4.5.2 last row): conflict=true
// + conflict_at, and ZERO writes to the block in either direction. conflict_at is
// preserved on a re-flag (COALESCE) so the divergence timestamp is the FIRST
// detection, not the latest run. Keyed on block_id.
//
// seen is the forge version the flagging pull fetched (nil from the push,
// which flags without a fetch): it is kept as metadata.forge_seen — what the
// resolve surface lists as the forge side and what a resolution that keeps
// the local version diffs against — and its stamp becomes the row's
// forge_updated_at when it is the later one (issue #509), so a fetch older
// than the version the flag was set over is skipped rather than decided on.
func FlagSyncMapConflict(ctx context.Context, tx pgx.Tx, blockID string, at time.Time, seen *ForgeSeen) error {
	var stamp *time.Time
	if seen != nil {
		stamp = seen.At
	}
	seenJSON, err := forgeSeenJSON(seen)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx,
		`UPDATE context_project_sync_map
		    SET conflict = true, conflict_at = COALESCE(conflict_at, $2), synced_at = now(),
		        forge_updated_at = GREATEST(forge_updated_at, $3::timestamptz),
		        metadata = CASE WHEN $4::jsonb IS NULL THEN metadata
		                        ELSE metadata || jsonb_build_object('forge_seen', $4::jsonb) END
		  WHERE block_id = $1::uuid`,
		blockID, at, stamp, seenJSON)
	if err != nil {
		return fmt.Errorf("store: flag sync map conflict: %w", err)
	}
	return nil
}

// ── W11 sync-trigger substrate (design/03 §4.4/§3.1) ────────────────────────.

// CountSyncRunsSince counts the runs a project STARTED inside the trailing
// window — the per-PROJECT rate substrate for project.sync.rate_limit (§4.4).
// It counts by project_id, NOT api_key_id (the I6 CheckRateLimit dimension), so
// N agent keys of one repo share ONE budget and cannot each fire 6 syncs/h at the
// same GitHub token. It also returns retryAfter: how long until the OLDEST run in
// the window ages out (so the 429 caller gets an honest wait, not a fixed guess);
// 0 when no run is in the window. Index: idx_sync_runs_project (project_id,
// started_at DESC), 079.
func CountSyncRunsSince(ctx context.Context, pool *pgxpool.Pool, projectID string, window time.Duration) (count int, retryAfter time.Duration, err error) {
	var secs float64
	err = pool.QueryRow(ctx,
		`SELECT count(*),
		        COALESCE(EXTRACT(EPOCH FROM (min(started_at) + make_interval(secs => $2::double precision) - now())), 0)
		   FROM context_project_sync_runs
		  WHERE project_id = $1::uuid
		    AND started_at > now() - make_interval(secs => $2::double precision)`,
		projectID, window.Seconds()).Scan(&count, &secs)
	if err != nil {
		return 0, 0, fmt.Errorf("store: count sync runs: %w", err)
	}
	if secs < 0 {
		secs = 0
	}
	return count, time.Duration(secs * float64(time.Second)), nil
}

// ListSyncRuns returns the newest N runs for a project (the diagnosis history
// behind `ctx project issues sync --status` / GET .../sync). limit is clamped to
// [1,50]. Empty slice (never nil-panic) when the project has no runs.
func ListSyncRuns(ctx context.Context, pool *pgxpool.Pool, projectID string, limit int) ([]SyncRunRow, error) {
	if limit <= 0 {
		limit = 10
	}
	if limit > 50 {
		limit = 50
	}
	rows, err := pool.Query(ctx,
		`SELECT `+syncRunSelect+` FROM context_project_sync_runs
		  WHERE project_id = $1::uuid ORDER BY started_at DESC LIMIT $2`, projectID, limit)
	if err != nil {
		return nil, fmt.Errorf("store: list sync runs: %w", err)
	}
	defer rows.Close()
	out := make([]SyncRunRow, 0, limit)
	for rows.Next() {
		r := SyncRunRow{}
		if err := rows.Scan(&r.ID, &r.ProjectID, &r.StartedAt, &r.FinishedAt, &r.Status, &r.Error, &r.Stats); err != nil {
			return nil, fmt.Errorf("store: scan sync run row: %w", err)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// NormalizeInterruptedSyncs is the boot-time crash recovery (design/03 §3.1): the
// in-memory run-state (forge.SyncManager) does NOT survive a process restart, so a
// project left at sync_status='running' by a crash is a lie — normalise it to
// 'error' + last_error='interrupted', and close every open run row (status=
// 'running') as 'interrupted'. Idempotent (a clean boot matches 0 rows). Called
// once after migrations, before the router serves. Returns (projects, runs)
// normalised for the boot log. Each row in a statement of its own: another
// ctxd on the database may be deleting a tenant, whose projects take their run
// rows along in another order (issue #619).
func NormalizeInterruptedSyncs(ctx context.Context, pool *pgxpool.Pool) (projects int, runs int, err error) {
	projects, err = eachRow(ctx, pool,
		`SELECT id::text FROM context_projects WHERE sync_status = 'running'`,
		`UPDATE context_projects
		    SET sync_status = 'error', last_error = 'interrupted'
		  WHERE id = $1::uuid AND sync_status = 'running'`)
	if err != nil {
		return projects, 0, fmt.Errorf("store: normalize interrupted projects: %w", err)
	}
	runs, err = eachRow(ctx, pool,
		`SELECT id::text FROM context_project_sync_runs WHERE status = 'running'`,
		`UPDATE context_project_sync_runs
		    SET status = 'interrupted', finished_at = now(), error = COALESCE(error, 'interrupted')
		  WHERE id = $1::uuid AND status = 'running'`)
	if err != nil {
		return projects, runs, fmt.Errorf("store: normalize interrupted runs: %w", err)
	}
	return projects, runs, nil
}

// eachRow runs write for each id read answers, one statement a row, and counts
// the rows written.
func eachRow(ctx context.Context, pool *pgxpool.Pool, read, write string) (n int, err error) {
	rows, err := pool.Query(ctx, read)
	if err != nil {
		return 0, err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return 0, err
	}
	for _, id := range ids {
		tag, err := pool.Exec(ctx, write, id)
		if err != nil {
			return n, err
		}
		n += int(tag.RowsAffected())
	}
	return n, nil
}

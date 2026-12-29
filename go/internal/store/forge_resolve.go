// forge_resolve.go — the operator's way out of a conflict flag and of a forge
// stamp that went back (issue #509). A flag the pull or the push set on a
// mapping (context_project_sync_map.conflict) kept the mapping out of the
// push for good where block and forge did not come level again, and no
// surface listed or resolved it; the documented recovery of a forge stamp
// that went back was two hand-written UPDATEs. These are the database
// primitives; package forge decides with the block's projection and runs
// them under the sync's locks.
package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// ForgeSeen is the forge's version a pull saw when it flagged a mapping, or
// saw later on the flagged mapping (a newer remote edit, issue #509): its
// canonical projection, the projection's hash, and the forge's updated_at of
// it. It is kept in the mapping's metadata.forge_seen while the flag stands
// and dropped by every base write, so it tells the resolve surface what the
// forge held as far as the database knows — not what it holds since. It is
// valid for a resolution only while At equals the row's forge_updated_at
// (forgeSeenValid): a push advance or a stamp reset since leaves it stale.
type ForgeSeen struct {
	Fields json.RawMessage `json:"fields"`
	Hash   string          `json:"hash"`
	At     *time.Time      `json:"at"`
}

// FlaggedSyncMap is one flagged mapping row with the block it maps: what the
// resolve surface lists and decides on.
type FlaggedSyncMap struct {
	ProjectID      string
	EntityKind     string
	ForgeID        int64
	BlockID        string
	BaseHash       string
	BaseFields     json.RawMessage
	Conflict       bool
	ConflictAt     *time.Time
	ForgeUpdatedAt *time.Time
	Seen           *ForgeSeen
	// PullGate: the row is behind the push gate of a remote resolution
	// (synced_at 'infinity', SyncMapResolution.PullGate).
	PullGate bool
	Block    Block // Title, Content, Metadata, WorkflowStatus, UpdatedAt, Scope
}

// SeenValid answers whether the row's forge snapshot describes the newest
// forge observation the row records (Seen.At == ForgeUpdatedAt).
func (m FlaggedSyncMap) SeenValid() bool {
	if m.Seen == nil || m.Seen.At == nil || m.ForgeUpdatedAt == nil || m.Seen.Hash == "" || len(m.Seen.Fields) == 0 || string(m.Seen.Fields) == "null" {
		return false
	}
	return m.Seen.At.Truncate(time.Microsecond).Equal(m.ForgeUpdatedAt.Truncate(time.Microsecond))
}

const flaggedCols = `m.project_id::text, m.entity_kind, m.forge_id, m.block_id::text, m.base_hash,
	m.metadata->'base_fields', m.conflict, m.conflict_at, m.forge_updated_at, m.metadata->'forge_seen',
	m.synced_at = 'infinity'::timestamptz,
	b.title, b.content, b.metadata, COALESCE(b.workflow_status, ''), b.updated_at, b.scope`

func scanFlagged(row pgx.Row) (FlaggedSyncMap, error) {
	var m FlaggedSyncMap
	var seen []byte
	if err := row.Scan(&m.ProjectID, &m.EntityKind, &m.ForgeID, &m.BlockID, &m.BaseHash,
		&m.BaseFields, &m.Conflict, &m.ConflictAt, &m.ForgeUpdatedAt, &seen, &m.PullGate,
		&m.Block.Title, &m.Block.Content, &m.Block.Metadata, &m.Block.WorkflowStatus, &m.Block.UpdatedAt, &m.Block.Scope); err != nil {
		return m, err
	}
	m.Block.ID = m.BlockID
	if len(seen) > 0 && string(seen) != "null" {
		var s ForgeSeen
		if err := json.Unmarshal(seen, &s); err == nil {
			m.Seen = &s
		}
	}
	return m, nil
}

// ListFlaggedSyncMaps returns up to limit flagged mappings of a project whose
// block is live in scope, in block id order after afterBlockID ("" for the
// first page). A page reads its own rows of idx_sync_map_conflict (project_id,
// block_id) WHERE conflict; until the daemon has that index in the place of the
// one on project_id alone (migration 213) it reads and sorts the flagged ones of
// the project.
func ListFlaggedSyncMaps(ctx context.Context, pool *pgxpool.Pool, projectID, scope, afterBlockID string, limit int) ([]FlaggedSyncMap, error) {
	return listSyncMaps(ctx, pool, `m.conflict`, projectID, scope, afterBlockID, limit)
}

// ListGatedSyncMaps returns up to limit mappings of a project behind the push
// gate of a remote resolution (synced_at 'infinity', issue #509) whose block
// is live in scope, in block id order after afterBlockID — the rows the push
// leaves alone until a pull decided over their entity, which an entity the
// forge no longer lists never gets. A page reads its own rows of
// idx_sync_map_gated (migration 213).
func ListGatedSyncMaps(ctx context.Context, pool *pgxpool.Pool, projectID, scope, afterBlockID string, limit int) ([]FlaggedSyncMap, error) {
	return listSyncMaps(ctx, pool, `m.synced_at = 'infinity'::timestamptz`, projectID, scope, afterBlockID, limit)
}

// listSyncMaps is a keyset page of a project's mappings that match which (a
// fixed SQL predicate on m).
func listSyncMaps(ctx context.Context, pool *pgxpool.Pool, which, projectID, scope, afterBlockID string, limit int) ([]FlaggedSyncMap, error) {
	var after any
	if afterBlockID != "" {
		after = afterBlockID
	}
	rows, err := pool.Query(ctx, `
		SELECT `+flaggedCols+`
		  FROM context_project_sync_map m
		  JOIN context_blocks b ON b.id = m.block_id
		 WHERE m.project_id = $1::uuid AND `+which+`
		   AND ($2::uuid IS NULL OR m.block_id > $2::uuid)
		   AND b.scope = $3 AND NOT b.is_archived
		 ORDER BY m.block_id
		 LIMIT $4`, projectID, after, scope, limit)
	if err != nil {
		return nil, fmt.Errorf("store: list sync maps: %w", err)
	}
	defer rows.Close()
	out := make([]FlaggedSyncMap, 0, limit)
	for rows.Next() {
		m, err := scanFlagged(rows)
		if err != nil {
			return nil, fmt.Errorf("store: scan sync map: %w", err)
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// LockSyncMapOfProject reads the mapping row of blockID inside the caller's
// transaction, FOR NO KEY UPDATE, when it belongs to projectID; the block
// row is locked already (forge.LockPulledBlock — block before mapping, the
// order of every writer of both). ok=false: no mapping of this project.
func LockSyncMapOfProject(ctx context.Context, tx pgx.Tx, projectID, blockID string) (FlaggedSyncMap, bool, error) {
	m, err := scanFlagged(tx.QueryRow(ctx, `
		SELECT `+flaggedCols+`
		  FROM context_project_sync_map m
		  JOIN context_blocks b ON b.id = m.block_id
		 WHERE m.block_id = $1::uuid AND m.project_id = $2::uuid
		   FOR NO KEY UPDATE OF m`, blockID, projectID))
	if errors.Is(err, pgx.ErrNoRows) {
		return FlaggedSyncMap{}, false, nil
	}
	if err != nil {
		return FlaggedSyncMap{}, false, fmt.Errorf("store: lock sync map of project: %w", err)
	}
	return m, true, nil
}

// SyncMapResolution is what a resolution writes on a flagged mapping: the
// base (hash and snapshot; a nil snapshot drops base_fields) and synced_at
// (nil: -infinity, the row is a push candidate whatever its block's
// updated_at). PullGate sets synced_at to 'infinity' instead: the candidate
// filter (aheadOfBaseSQL) is false for every local write, so the
// push — of this version and of one before it alike — leaves the mapping
// alone until a pull decided over the entity and wrote synced_at (a pull, a
// convergence, a flag, or OpenPullGate where the forge holds the base).
type SyncMapResolution struct {
	BaseHash   string
	BaseFields json.RawMessage
	SyncedAt   *time.Time
	PullGate   bool
}

// ResolveSyncMapConflict writes a resolution on the flagged mapping of
// blockID and clears the flag: conflict, conflict_at and the forge
// snapshot go, forge_updated_at stays (the newest forge observation, which
// orders the next pull's fetch). The caller holds block and mapping locked.
// ok=false: the row is not flagged (nothing written).
func ResolveSyncMapConflict(ctx context.Context, tx pgx.Tx, blockID string, r SyncMapResolution) (bool, error) {
	var fields any
	if len(r.BaseFields) > 0 {
		fields = string(r.BaseFields)
	}
	tag, err := tx.Exec(ctx, `
		UPDATE context_project_sync_map
		   SET base_hash = $2,
		       metadata = (CASE WHEN $3::jsonb IS NULL THEN metadata - 'base_fields'
		                        ELSE metadata || jsonb_build_object('base_fields', $3::jsonb) END) - 'forge_seen' - 'hold_pending',
		       synced_at = CASE WHEN $5 THEN 'infinity'::timestamptz ELSE COALESCE($4::timestamptz, '-infinity'::timestamptz) END,
		       conflict = false, conflict_at = NULL
		 WHERE block_id = $1::uuid AND conflict`, blockID, r.BaseHash, fields, r.SyncedAt, r.PullGate)
	if err != nil {
		return false, fmt.Errorf("store: resolve sync map conflict: %w", err)
	}
	return tag.RowsAffected() == 1, nil
}

// RecordForgeObservation records on the locked mapping row of blockID a
// forge version a pull saw and did not apply (issue #509): forge_updated_at
// becomes the later of the row's and at, and, with seen, the snapshot of a
// flagged row is replaced. A later fetch older than this observation is
// then skipped (forge.olderOrUnordered) — a convergence another instance
// read before the version was seen no longer clears the flag over it.
func RecordForgeObservation(ctx context.Context, tx pgx.Tx, blockID string, at *time.Time, seen *ForgeSeen) error {
	seenJSON, err := forgeSeenJSON(seen)
	if err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `
		UPDATE context_project_sync_map
		   SET forge_updated_at = GREATEST(forge_updated_at, $2::timestamptz),
		       metadata = CASE WHEN $3::jsonb IS NULL THEN metadata
		                       ELSE metadata || jsonb_build_object('forge_seen', $3::jsonb) END
		 WHERE block_id = $1::uuid`, blockID, at, seenJSON); err != nil {
		return fmt.Errorf("store: record forge observation: %w", err)
	}
	return nil
}

// OpenPullGate ends the push gate of a remote resolution (SyncMapResolution
// .PullGate) on the locked mapping row of blockID: a pull found the forge at
// the base, so the forge holds no version the push could send over unseen,
// and synced_at becomes -infinity — the block's edit since the resolution is
// a push candidate. The local resolution of a gated row opens it the same
// way (issue #509). A row without the gate is left as it is; opened reports
// whether the row had it.
func OpenPullGate(ctx context.Context, tx pgx.Tx, blockID string) (opened bool, err error) {
	tag, err := tx.Exec(ctx, `
		UPDATE context_project_sync_map
		   SET synced_at = '-infinity'::timestamptz
		 WHERE block_id = $1::uuid AND synced_at = 'infinity'::timestamptz`, blockID)
	if err != nil {
		return false, fmt.Errorf("store: open pull gate: %w", err)
	}
	return tag.RowsAffected() == 1, nil
}

// GatedCount returns the number of mappings of a project behind the push gate
// of a remote resolution (synced_at 'infinity', issue #509) whose block is
// live in scope — the rows ListGatedSyncMaps pages through — for the
// forge-sync-status surfaces beside ConflictCount. An archived block's
// mapping is not counted: the push lists no archived block, so archiving is
// the other way out of a gate whose entity left the forge. It reads the gated
// ones on idx_sync_map_gated (migration 213), and their blocks.
func GatedCount(ctx context.Context, pool *pgxpool.Pool, projectID, scope string) (int, error) {
	var n int
	if err := pool.QueryRow(ctx, `
		SELECT count(*) FROM context_project_sync_map m
		  JOIN context_blocks b ON b.id = m.block_id
		 WHERE m.project_id = $1::uuid AND m.synced_at = 'infinity'::timestamptz
		   AND b.scope = $2 AND NOT b.is_archived`,
		projectID, scope).Scan(&n); err != nil {
		return 0, fmt.Errorf("store: gated count: %w", err)
	}
	return n, nil
}

// forgeSeenJSON is the metadata.forge_seen value of seen, nil for none.
func forgeSeenJSON(seen *ForgeSeen) (any, error) {
	if seen == nil {
		return nil, nil
	}
	b, err := json.Marshal(seen)
	if err != nil {
		return nil, fmt.Errorf("store: forge snapshot: %w", err)
	}
	return string(b), nil
}

// A stamp reset sets forge_updated_at to NULL on a mapping and drops its forge
// snapshot: the way out of a forge stamp that went back behind the recorded one
// (docs/architecture.md, forge sync), whose fetches every pull skipped as older.
// Only mappings with a stamp or a snapshot to drop are written and counted.
const (
	resetStampsSQL = `UPDATE context_project_sync_map
		   SET forge_updated_at = NULL, metadata = metadata - 'forge_seen'
		 WHERE project_id = $1::uuid AND ` + stampedSQL
	// IS TRUE keeps the kinds out of the conditions the index is entered by: with
	// them NextStamped starts at the first mapping of the kind and not behind the
	// last page, 5 s of its reads instead of 0.4 s at 200 000 mappings.
	stampedSQL = `(entity_kind IN ('issue', 'comment')) IS TRUE AND (forge_updated_at IS NOT NULL OR metadata ? 'forge_seen')`
)

// ResetForgeStamp resets the mapping of blockID when it belongs to projectID and
// its block is live in scope. found=false: blockID names no such mapping (an
// archived block, a block out of the project's scope, one of a repository the
// project synced with before (setSyncMapsAside) — the 404 a resolution gives
// there; nothing written). kind is the entity kind of the mapping, reset or not:
// the leg whose fetch cursor the caller holds — an entity whose forge stamp went
// back behind the leg's since is listed again by the leg, not by the NULL stamp,
// so a mapping without a stamp needs the hold as much. Tx-bound; the caller holds
// the project row, the mapping row comes after it.
func ResetForgeStamp(ctx context.Context, tx pgx.Tx, projectID, scope, blockID string) (found, reset bool, kind string, err error) {
	err = tx.QueryRow(ctx, `
		SELECT m.entity_kind FROM context_project_sync_map m
		  JOIN context_blocks b ON b.id = m.block_id
		 WHERE m.project_id = $1::uuid AND m.block_id = $2::uuid AND b.scope = $3 AND NOT b.is_archived
		   AND m.entity_kind IN ('issue', 'comment')
		   FOR NO KEY UPDATE OF m`, projectID, blockID, scope).Scan(&kind)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, false, "", nil
	}
	if err != nil {
		return false, false, "", fmt.Errorf("store: reset forge stamp: %w", err)
	}
	tag, err := tx.Exec(ctx, resetStampsSQL+` AND block_id = $2::uuid`, projectID, blockID)
	if err != nil {
		return false, false, "", fmt.Errorf("store: reset forge stamp: %w", err)
	}
	return true, tag.RowsAffected() > 0, kind, nil
}

// StampedMapping names a mapping by the order of its primary key within its
// project; the zero value stands before the first.
type StampedMapping struct {
	EntityKind string
	ForgeID    int64
	BlockID    uuid.UUID
}

// NextStamped returns the next page of the mappings of the project a stamp reset
// has something to do on, in the order of the primary key behind after; last says
// that none stands behind them. It takes no lock and waits for nobody.
func NextStamped(ctx context.Context, pool *pgxpool.Pool, projectID string, after StampedMapping) (page []StampedMapping, last bool, err error) {
	rows, err := pool.Query(ctx, `
		SELECT entity_kind, forge_id, block_id FROM context_project_sync_map
		 WHERE project_id = $1::uuid AND (entity_kind, forge_id, block_id) > ($2::text, $3::bigint, $4::uuid) AND `+stampedSQL+`
		 ORDER BY entity_kind, forge_id, block_id LIMIT $5`, projectID, after.EntityKind, after.ForgeID, after.BlockID, syncMapAheadPage)
	if err == nil {
		page, err = pgx.CollectRows(rows, pgx.RowToStructByPos[StampedMapping])
	}
	if err != nil {
		return nil, false, fmt.Errorf("store: the mappings with a forge stamp: %w", err)
	}
	return page, len(page) < syncMapAheadPage, nil
}

// ResetForgeStamps resets one page of the project's mappings (NextStamped) and
// returns how many it changed. It holds the lock of the project's mappings, which
// every write of a mapped block takes (lockSyncMaps), to the end of tx, so tx is
// one page: a reset of the whole project in one transaction held every write of
// its blocks for as long as it took, 1.5 s with 100 000 mappings (issue #839). The
// caller holds the project row, the mapping rows come after it.
func ResetForgeStamps(ctx context.Context, tx pgx.Tx, projectID string, page []StampedMapping) (int, error) {
	if len(page) == 0 {
		return 0, nil
	}
	if err := lockSyncMaps(ctx, tx, projectID); err != nil {
		return 0, err
	}
	ids := make([]uuid.UUID, len(page))
	for i, m := range page {
		ids[i] = m.BlockID
	}
	tag, err := tx.Exec(ctx, resetStampsSQL+` AND block_id = ANY($2::uuid[])`, projectID, ids)
	if err != nil {
		return 0, fmt.Errorf("store: reset forge stamps: %w", err)
	}
	return int(tag.RowsAffected()), nil
}

// MappedKinds are the entity kinds the project has mappings of: the legs a stamp
// reset of all of them holds, whether it changed one or not (ResetForgeStamp).
// One index probe per kind on the mapping's primary key.
func MappedKinds(ctx context.Context, tx pgx.Tx, projectID string) ([]string, error) {
	rows, err := tx.Query(ctx, `
		SELECT k FROM unnest(ARRAY['issue', 'comment']) k
		 WHERE EXISTS (SELECT 1 FROM context_project_sync_map WHERE project_id = $1::uuid AND entity_kind = k)`, projectID)
	if err != nil {
		return nil, fmt.Errorf("store: mapped kinds: %w", err)
	}
	kinds, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("store: mapped kinds: %w", err)
	}
	return kinds, nil
}

// LockProjectForCursor locks the project row FOR NO KEY UPDATE inside the
// caller's transaction, before the block and mapping rows it takes next (a
// project delete takes the project row and then its mappings, so the project
// row comes first here too), and answers whether it exists. The gate of the
// project's tenant comes before it (HoldProjectTenant): the tenant's delete
// takes the blocks and their mappings before the project row.
func LockProjectForCursor(ctx context.Context, tx pgx.Tx, projectID string) (bool, error) {
	if err := HoldProjectTenant(ctx, tx, projectID); err != nil {
		return false, err
	}
	var one int
	err := tx.QueryRow(ctx, `SELECT 1 FROM context_projects WHERE id = $1::uuid FOR NO KEY UPDATE`, projectID).Scan(&one)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("store: lock project: %w", err)
	}
	return true, nil
}

// HoldFetchCursor makes the next run of a project's fetch leg (leg =
// "issues" | "comments") list every entity updated at or after at: a hold
// {at, n} goes into sync_cursor.holds.<leg> and stays until a run that read
// it finishes the leg (CommitFetchCursor); since becomes no later than at
// and the ETag goes, for a run that does not know holds. A run lists from
// hold.at without an ETag whatever since and ETag its leg carries
// (forge.legCursorJSON.start), so the hold also outlives a cursor commit that replaces
// the leg object — the release before holds existed merges {leg: {etag,
// since}} into sync_cursor (issue #509, rolling deploy). A run that started
// before the hold commits its cursor no further than hold.at and without
// an ETag. A second hold keeps the earlier at and takes a new nonce. A zero
// at lists the whole leg. The caller holds the project row
// (LockProjectForCursor).
func HoldFetchCursor(ctx context.Context, tx pgx.Tx, projectID, leg string, at time.Time) error {
	if _, err := tx.Exec(ctx, `
		UPDATE context_projects p
		   SET sync_cursor = COALESCE(p.sync_cursor, '{}'::jsonb)
		         || jsonb_build_object($2::text,
		              COALESCE(p.sync_cursor->$2, '{}'::jsonb) || jsonb_build_object(
		                'etag', '',
		                'since', `+utcJSON(`LEAST(COALESCE((p.sync_cursor->$2->>'since')::timestamptz, '0001-01-01T00:00:00Z'::timestamptz), $3::timestamptz)`)+`))
		         || jsonb_build_object('holds',
		              COALESCE(p.sync_cursor->'holds', '{}'::jsonb) || jsonb_build_object($2::text, jsonb_build_object(
		                'at', `+utcJSON(`LEAST(COALESCE((p.sync_cursor->'holds'->$2->>'at')::timestamptz, $3::timestamptz), $3::timestamptz)`)+`,
		                'n', gen_random_uuid()::text)))
		 WHERE p.id = $1::uuid`, projectID, leg, at.UTC()); err != nil {
		return fmt.Errorf("store: hold fetch cursor: %w", err)
	}
	return nil
}

// utcJSON renders a timestamptz SQL expression as a JSON string in UTC with
// microseconds and a Z — the form encoding/json reads into a time.Time
// whatever the session's TimeZone (to_jsonb renders the session's offset,
// and for year 1 a local mean time offset with seconds that RFC 3339 does
// not carry).
func utcJSON(expr string) string {
	return `to_jsonb(to_char((` + expr + `) AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.US"Z"'))`
}

// CommitFetchCursor saves a fetch leg's cursor after a page it applied (leg
// = "issues" | "comments"): etag and since as the leg computed them, unless
// sync_cursor.holds.<leg> carries a hold this run did not read (readHold,
// the hold's nonce in the cursor the run started from; "" for none) — then
// since goes no further than hold.at and no ETag is saved. A run that read
// the hold saves its own cursor (it listed from hold.at or before) and, with
// last (its leg read the last page), drops the hold; before its last page it
// moves hold.at up to the since it saves — it has read everything up to
// there, and a run lists from hold.at, so a leg that stops at its page bound
// goes on from where it stopped instead of reading the same pages again.
// Every other hold stays (HoldFetchCursor). top (a JSON object, nil for none) is merged into
// sync_cursor beside the legs — the comment leg's orphan record. The other
// keys of the cursor survive.
func CommitFetchCursor(ctx context.Context, pool *pgxpool.Pool, projectID, leg, etag string, since time.Time, readHold string, last bool, top json.RawMessage) error {
	if len(top) == 0 {
		top = json.RawMessage(`{}`)
	}
	if _, err := pool.Exec(ctx, `
		UPDATE context_projects p
		   SET sync_cursor = COALESCE(p.sync_cursor, '{}'::jsonb)
		         || jsonb_build_object($2::text, CASE
		              WHEN p.sync_cursor->'holds'->$2 IS NULL OR p.sync_cursor->'holds'->$2->>'n' = $5::text
		                THEN jsonb_build_object('etag', $3::text, 'since', `+utcJSON(`$4::timestamptz`)+`)
		              ELSE jsonb_build_object('etag', '',
		                     'since', `+utcJSON(`LEAST($4::timestamptz, (p.sync_cursor->'holds'->$2->>'at')::timestamptz)`)+`)
		            END)
		         || CASE WHEN p.sync_cursor->'holds'->$2->>'n' = $5::text AND $6
		              THEN jsonb_build_object('holds', (p.sync_cursor->'holds') - $2::text)
		            WHEN p.sync_cursor->'holds'->$2->>'n' = $5::text
		              THEN jsonb_build_object('holds', (p.sync_cursor->'holds') || jsonb_build_object($2::text, jsonb_build_object(
		                     'at', `+utcJSON(`GREATEST((p.sync_cursor->'holds'->$2->>'at')::timestamptz, $4::timestamptz)`)+`,
		                     'n', p.sync_cursor->'holds'->$2->>'n')))
		              ELSE '{}'::jsonb END
		         || $7::jsonb
		 WHERE p.id = $1::uuid`, projectID, leg, etag, since.UTC(), readHold, last, string(top)); err != nil {
		return fmt.Errorf("store: commit fetch cursor: %w", err)
	}
	return nil
}

// MaxMappedForgeID is the highest forge id of a kind the project maps (0 for
// none) — a backward scan of the mapping's primary key (project_id,
// entity_kind, forge_id, …).
func MaxMappedForgeID(ctx context.Context, pool *pgxpool.Pool, projectID, kind string) (int64, error) {
	var mx int64
	if err := pool.QueryRow(ctx,
		`SELECT COALESCE(max(forge_id), 0) FROM context_project_sync_map WHERE project_id = $1::uuid AND entity_kind = $2`,
		projectID, kind).Scan(&mx); err != nil {
		return 0, fmt.Errorf("store: max mapped forge id: %w", err)
	}
	return mx, nil
}

// ForgeSyncAuditEntity is the context_settings_audit entity_type of a
// resolution or a stamp reset (issue #509).
const ForgeSyncAuditEntity = "forge_sync"

// WriteForgeSyncAudit records a resolution or a stamp reset in the caller's
// transaction: entity_key the block (or the project, for a reset of all its
// mappings), the project's scope, action, the mapping before and after, the
// acting key and request (stamp), and the owning tenant in
// metadata.tenant_id, so GET /api/audit serves it to that tenant's admins.
func WriteForgeSyncAudit(ctx context.Context, tx pgx.Tx, stamp AuditStamp, tenantID, scope, key, action string, before, after any) error {
	if err := stampAudit(ctx, tx, stamp); err != nil {
		return err
	}
	ov, err := json.Marshal(before)
	if err != nil {
		return fmt.Errorf("store: forge sync audit: %w", err)
	}
	nv, err := json.Marshal(after)
	if err != nil {
		return fmt.Errorf("store: forge sync audit: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO context_settings_audit
		       (entity_type, entity_key, scope, action, old_value, new_value, api_key_id, actor_label, metadata)
		SELECT $1::text, $2::text, $3::varchar, $4::text, $5::jsonb, $6::jsonb, a.actor, a.actor_label,
		       a.meta || jsonb_strip_nulls(jsonb_build_object('tenant_id', NULLIF($7::text, '')))
		  FROM audit_actor_meta() a`,
		ForgeSyncAuditEntity, key, scope, action, string(ov), string(nv), tenantID); err != nil {
		return fmt.Errorf("store: forge sync audit: %w", err)
	}
	return nil
}

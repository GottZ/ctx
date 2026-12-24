// forge_push_left.go — what a push leaves behind (issue #839): what the forge
// refuses as it is, what waits for its issue, and what a run did not come to.
package store

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/pgxdb"
)

// pushAheadSQL are all push candidates of the project $1, both kinds, with the
// new comments the listings leave out.
const pushAheadSQL = `
	  FROM context_project_sync_map m
	  JOIN context_projects p ON p.id = m.project_id
	  JOIN context_blocks b ON b.id = m.block_id AND b.scope = p.scope
	  LEFT JOIN context_project_sync_map pm
	         ON pm.block_id = b.parent_id AND pm.project_id = m.project_id AND pm.entity_kind = 'issue' AND m.entity_kind = 'comment'
	 WHERE m.project_id = $1::uuid AND m.entity_kind IN ('issue', 'comment') AND m.ahead AND NOT m.conflict
	   AND NOT b.is_archived
	   AND (m.forge_id = 0 OR ` + aheadOfBaseSQL + `)`

// MarkPushRefused notes on the mapping of blockID that the forge refused what a
// push sent of it: the version of the block (its updated_at) against base, to
// repository, the identity of the one the run syncs with. From then on the
// mapping stands behind everything else a push sends, until one of the three is
// another (pushRefusedSQL); the time orders the refused among themselves. A
// write of the block that came in since the push listed it is another version.
func MarkPushRefused(ctx context.Context, db pgxdb.Execer, blockID string, version time.Time, base, repository string) error {
	if _, err := db.Exec(ctx, `
		UPDATE context_project_sync_map
		   SET metadata = metadata || jsonb_build_object('push_refused', jsonb_build_object(
		           'version', `+utcJSON(`$2::timestamptz`)+`, 'base', $3::text, 'repository', $4::text, 'at', `+utcJSON(`clock_timestamp()`)+`))
		 WHERE block_id = $1::uuid`, blockID, version, base, repository); err != nil {
		return fmt.Errorf("store: mark push refused: %w", err)
	}
	return nil
}

// PushRefusedLast puts the mapping of blockID at the end of those the forge refused
// (ListRefusedPushes) without a new refusal: the push asked for it, and the answer
// was none about it.
func PushRefusedLast(ctx context.Context, db pgxdb.Execer, blockID string) error {
	if _, err := db.Exec(ctx, `
		UPDATE context_project_sync_map SET metadata = jsonb_set(metadata, '{push_refused,at}', `+utcJSON(`clock_timestamp()`)+`)
		 WHERE block_id = $1::uuid AND metadata ? 'push_refused'`, blockID); err != nil {
		return fmt.Errorf("store: put a refused push last: %w", err)
	}
	return nil
}

// RefusedPush is a push candidate the forge refuses as it is.
type RefusedPush struct {
	EntityKind, BlockID string
}

// ListRefusedPushes returns up to limit push candidates of the project the forge
// refuses as they are, the one asked for longest ago first and without the blocks
// of except. A new comment that waits for its issue is none of them.
func ListRefusedPushes(ctx context.Context, pool *pgxpool.Pool, projectID string, except []string, limit int) ([]RefusedPush, error) {
	rows, err := pool.Query(ctx, `SELECT m.entity_kind, b.id::text`+pushAheadSQL+`
		   AND `+pushRefusedSQL+` AND NOT `+commentWaitsSQL+` AND NOT m.block_id = ANY($2::uuid[])
		 ORDER BY m.metadata->'push_refused'->>'at', m.block_id LIMIT $3`, projectID, append([]string{}, except...), limit)
	if err != nil {
		return nil, fmt.Errorf("store: list refused pushes: %w", err)
	}
	out, err := pgx.CollectRows(rows, pgx.RowToStructByPos[RefusedPush])
	if err != nil {
		return nil, fmt.Errorf("store: list refused pushes: %w", err)
	}
	return out, nil
}

// PushLeft counts the push candidates of a project as a push leaves them. No
// candidate is in two of the counts.
type PushLeft struct {
	Rest    int // none of the others: what a push has still to come to
	Refused int // the forge refuses them as they are
	NoIssue int // new comments whose issue is not at the forge
	Gated   int // new comments whose issue stands behind the push gate

	RefusedBlock string // one of Refused, "" for none
	WaitingBlock string // one of NoIssue and Gated
}

// CountPushLeft counts what a push of the project left. seen are blocks the push
// came to and left for a reason of its own, which are neither in Rest nor in
// Refused: a draft the forge refused once and whose next create has no known outcome
// is one of them. It reads every mapping of the project that is ahead.
func CountPushLeft(ctx context.Context, pool *pgxpool.Pool, projectID string, seen []string) (PushLeft, error) {
	var l PushLeft
	if err := pool.QueryRow(ctx, `
		SELECT count(*) FILTER (WHERE NOT waits AND NOT refused AND NOT block = ANY($2::uuid[])),
		       count(*) FILTER (WHERE NOT waits AND refused AND NOT block = ANY($2::uuid[])),
		       count(*) FILTER (WHERE waits AND NOT numbered), count(*) FILTER (WHERE waits AND numbered),
		       COALESCE(min(block::text) FILTER (WHERE NOT waits AND refused AND NOT block = ANY($2::uuid[])), ''), COALESCE(min(block::text) FILTER (WHERE waits), '')
		  FROM (SELECT m.block_id AS block, `+pushRefusedSQL+` AS refused, `+commentWaitsSQL+` AS waits, COALESCE(pm.forge_id > 0, false) AS numbered
		       `+pushAheadSQL+`) c`, projectID, append([]string{}, seen...)).
		Scan(&l.Rest, &l.Refused, &l.NoIssue, &l.Gated, &l.RefusedBlock, &l.WaitingBlock); err != nil {
		return PushLeft{}, fmt.Errorf("store: count what a push left: %w", err)
	}
	return l, nil
}

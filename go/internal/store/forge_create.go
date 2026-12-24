// forge_create.go — what a draft's mapping holds of a create whose outcome is
// not recorded (issue #839).
//
// GitHub takes no idempotency key. A create whose answer was lost was sent again
// by the next run, and a pull that listed the new entity before its number was
// recorded made a second block of it. So a push writes metadata.creating on the
// draft's mapping before it sends the create, committed: a mark of its own for
// every POST, which the entity's body carries to the forge (forge.markedBody), the
// version that is sent, and where the fetch leg stands. Whoever lists an entity
// with that mark knows the draft it was created for (PendingCreates). The mark goes
// with the write of the number (pushCreated.record) and with an answer that says
// that nothing was created (DropCreateMark).
//
// It needs no column: it is looked for among the drafts of one project alone, the
// rows of forge_id 0, which the primary key (project_id, entity_kind, forge_id,
// block_id) leads to.
package store

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/GottZ/ctx/internal/pgxdb"
)

// PendingCreate is a draft one of whose creates was sent, or was about to be, and
// has no recorded outcome.
type PendingCreate struct {
	BlockID string
	Mark    string
	// Since is the fetch leg's cursor as the create was marked: the forge's own
	// time, from before it created the entity. Zero for none.
	Since time.Time
	// Issue is the number of the issue a drafted comment is on; 0 for an issue.
	Issue int64
	// Hash and Fields are the version the create carried.
	Hash   string
	Fields json.RawMessage
	// Over: the create was marked longer ago than one takes, so nothing is on
	// its way to the forge any more.
	Over bool
}

// MarkCreate marks the draft blockID as being created with mark, for a push that
// holds its push lock. had is the mark its listing read ("" for none): false says
// that the mapping has another one by now, or a number, and that nothing is to be
// sent. leg is the draft's fetch leg, hash and fields the version that is sent.
func MarkCreate(ctx context.Context, db pgxdb.Execer, blockID, leg, had, mark, hash string, fields json.RawMessage) (bool, error) {
	tag, err := db.Exec(ctx, `
		UPDATE context_project_sync_map m
		   SET metadata = m.metadata || jsonb_build_object('creating', jsonb_build_object(
		         'mark', $4::text, 'at', `+utcJSON(`clock_timestamp()`)+`, 'since', p.sync_cursor->$2::text->'since',
		         'hash', $5::text, 'fields', $6::jsonb))
		  FROM context_projects p
		 WHERE m.block_id = $1::uuid AND p.id = m.project_id AND m.forge_id = 0
		   AND COALESCE(m.metadata->'creating'->>'mark', '') = $3`, blockID, leg, had, mark, hash, string(fields))
	if err != nil {
		return false, fmt.Errorf("store: mark create: %w", err)
	}
	return tag.RowsAffected() == 1, nil
}

// DropCreateMark takes mark off the draft blockID: its create made nothing.
func DropCreateMark(ctx context.Context, db pgxdb.Execer, blockID, mark string) error {
	if _, err := db.Exec(ctx, `
		UPDATE context_project_sync_map SET metadata = metadata - 'creating'
		 WHERE block_id = $1::uuid AND metadata->'creating'->>'mark' = $2`, blockID, mark); err != nil {
		return fmt.Errorf("store: drop create mark: %w", err)
	}
	return nil
}

// PendingCreates are the project's drafts of kind that wait for the outcome of a
// create with one of marks; takes is how long a create takes at most
// (PendingCreate.Over). A mark of another project is not found.
func PendingCreates(ctx context.Context, q pgxdb.Querier, projectID, kind string, marks []string, takes time.Duration) ([]PendingCreate, error) {
	if len(marks) == 0 {
		return nil, nil
	}
	rows, err := q.Query(ctx, `
		SELECT m.block_id::text, c.mark, c.since, COALESCE(i.forge_id, 0), c.hash, c.fields,
		       clock_timestamp() - c.at > make_interval(secs => $4)
		  FROM context_project_sync_map m
		 CROSS JOIN LATERAL jsonb_to_record(m.metadata->'creating')
		       AS c(mark TEXT, at TIMESTAMPTZ, since TIMESTAMPTZ, hash TEXT, fields JSONB)
		  JOIN context_blocks b ON b.id = m.block_id
		  LEFT JOIN context_project_sync_map i
		         ON i.block_id = b.parent_id AND i.project_id = m.project_id AND i.entity_kind = 'issue' AND m.entity_kind = 'comment'
		 WHERE m.project_id = $1::uuid AND m.entity_kind = $2 AND m.forge_id = 0 AND m.metadata ? 'creating'
		   AND m.metadata->'creating'->>'mark' = ANY($3)
		 ORDER BY m.block_id`, projectID, kind, marks, takes.Seconds())
	if err != nil {
		return nil, fmt.Errorf("store: pending creates: %w", err)
	}
	defer rows.Close()
	var out []PendingCreate
	for rows.Next() {
		var c PendingCreate
		var since *time.Time
		if err := rows.Scan(&c.BlockID, &c.Mark, &since, &c.Issue, &c.Hash, &c.Fields, &c.Over); err != nil {
			return nil, fmt.Errorf("store: pending creates: %w", err)
		}
		if since != nil {
			c.Since = *since
		}
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: pending creates: %w", err)
	}
	return out, nil
}

package cold

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/callarchive/arcfile"
	"github.com/GottZ/ctx/internal/callarchive/record"
	"github.com/GottZ/ctx/internal/pgxdb"
)

// enterIndex writes the index into the attempt's catalog row, where nothing
// reads it before the state changes (store, publishedFile). Entering the block
// ids is what costs, and here it costs no deletion its time: the publishing
// transaction then changes no indexed column.
func enterIndex(ctx context.Context, pool *pgxpool.Pool, a attempt, idx *arcfile.Index) error {
	return setIndex(ctx, pool, a, idx, ` WHERE id = $1::uuid AND attempt = $2::uuid AND state = 'packing'`)
}

// setIndex writes the index of the file that a wrote. tail is what else the
// statement sets, and its condition: exactly the row of a.
func setIndex(ctx context.Context, db pgxdb.Execer, a attempt, idx *arcfile.Index, tail string) error {
	scopes := map[string]map[string]int64{}
	for _, s := range idx.Scopes {
		if scopes[s.Scope] == nil {
			scopes[s.Scope] = map[string]int64{}
		}
		owner := ""
		if s.TenantID != nil {
			owner = *s.TenantID
		}
		scopes[s.Scope][owner] += s.Rows
	}
	sum, err := hex.DecodeString(idx.File.SHA256)
	if err != nil {
		return fmt.Errorf("call archive: checksum: %w", err)
	}
	tag, err := db.Exec(ctx, `UPDATE context_call_archive_cold SET
	   format_version = $3, ctx_version = NULLIF($4, ''), migration = $5, file_sha256 = $6, file_bytes = $7, plain_bytes = $8,
	   rows = $9, first_row = $10, last_row = $11,
	   scopes = $12, tenants = $13, pipelines = $14, sensitivities = $15, api_keys = $16, consumers = $17, block_ids = $18,
	   rows_without_scope = $19, rows_without_tenant = $20, rows_without_pipeline = $21, rows_without_sensitivity = $22,
	   rows_without_block_ids = $23, rows_without_log = $24, rows_without_caller = $25`+tail,
		a.archive, a.id, idx.File.Version, idx.CtxVersion, idx.Migration, sum, idx.File.Bytes, idx.File.PlainBytes,
		idx.Rows, idx.FirstRow, idx.LastRow,
		scopes, idx.Tenants, idx.Pipelines, idx.Sensitivities, idx.APIKeys, idx.Consumers, idx.BlockIDs,
		idx.RowsWithoutScope, idx.RowsWithoutTenant, idx.RowsWithoutPipeline, idx.RowsWithoutSensitivity,
		idx.RowsWithoutBlockIDs, idx.RowsWithoutLog, idx.RowsWithoutCaller)
	if err != nil {
		return fmt.Errorf("call archive: enter the index: %w", err)
	}
	return stillMine(tag)
}

// errSuperseded: the catalog does not know the attempt any more. Its run has
// lost the lock, and another one has cleared what it left.
var errSuperseded = errors.New("call archive: another run has taken this one's place")

func stillMine(tag pgconn.CommandTag) error {
	if tag.RowsAffected() != 1 {
		return errSuperseded
	}
	return nil
}

// publish is step 6. While it waits for the erase lock, deletions queue behind
// it. So behind one that runs for longer than record.LockWait, or a report that
// reads the whole table under the same lock, it steps aside and asks again. What
// it would throw away is the work of this attempt, so it goes on asking for as
// long as that took.
func (r *run) publish(ctx context.Context, a attempt, idx *arcfile.Index, sums map[uuid.UUID]rowSum, worked time.Duration) (held time.Duration, err error) {
	for until := time.Now().Add(worked); ; {
		held, err = r.publishOnce(ctx, a, idx, sums)
		var pg *pgconn.PgError
		if !errors.As(err, &pg) || pg.Code != "55P03" {
			return held, err
		}
		if time.Now().After(until) {
			return 0, refuse("a deletion of archive rows has been running for longer than the day took to pack; ask again when it is done")
		}
	}
}

func (r *run) publishOnce(ctx context.Context, a attempt, idx *arcfile.Index, sums map[uuid.UUID]rowSum) (held time.Duration, err error) {
	var since time.Time
	err = pgxdb.Write(ctx, r.Pool, pgxdb.At("call archive: publish"), func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, fmt.Sprintf(`SET LOCAL lock_timeout = %d`, record.LockWait.Milliseconds())); err != nil {
			return err
		}
		// The attempt's own row before the erase lock. Nothing waits for the two in the
		// other order while the row is one of an attempt: the statement that gives a day
		// up has the erase lock when it comes to the row, and leaves one that is locked
		// (SKIP LOCKED, store.GiveUpSQL). Of a published file every
		// deletion does (the key its orders refer to), so whoever writes one of those
		// anew has to take the erase lock first. The row, because whoever clears an attempt locks its row before it
		// removes a file, so the file that is there now stays until this
		// transaction ends. One that removed it and did not get to the end of its
		// own transaction has left the row. Looking for the file is the directory's
		// time, and no deletion waits for it.
		tag, err := tx.Exec(ctx, `SELECT 1 FROM context_call_archive_cold WHERE id = $1::uuid AND attempt = $2::uuid AND state = 'packing' FOR UPDATE`, a.archive, a.id)
		if err != nil {
			return fmt.Errorf("call archive: the attempt: %w", err)
		}
		if err := stillMine(tag); err != nil {
			return err
		}
		if st, err := r.place.Stat(a.file()); err != nil {
			return fmt.Errorf("%w: %w", errSuperseded, err)
		} else if n := st.Size(); n != idx.File.Bytes {
			return fmt.Errorf("%w: its file has %d bytes, not %d", errSuperseded, n, idx.File.Bytes)
		}
		if _, err := tx.Exec(ctx, record.EraseLockSQL); err != nil {
			return fmt.Errorf("call archive: erase lock: %w", err)
		}
		since = time.Now()
		late, err := r.holdAgainstTable(ctx, tx, idx, sums)
		if err != nil {
			return err
		}
		if r.test.publishing != nil {
			r.test.publishing()
		}
		if _, err := tx.Exec(ctx, `UPDATE context_call_archive_cold SET state = 'packed', generation = $2, attempt = NULL, packed_at = statement_timestamp() WHERE id = $1::uuid`, a.archive, a.generation); err != nil {
			return fmt.Errorf("call archive: publish: %w", err)
		}
		if _, err := tx.Exec(ctx, `INSERT INTO context_call_archive_copies (archive_id, generation, store_id, file_name, file_bytes, file_sha256, state, checked_at)
		  SELECT id, generation, $2::uuid, $3, file_bytes, file_sha256, 'present', statement_timestamp() FROM context_call_archive_cold WHERE id = $1::uuid`, a.archive, r.place.id, a.file()); err != nil {
			return fmt.Errorf("call archive: publish the copy: %w", err)
		}
		if late.n == 0 {
			return nil
		}
		// Rows that came after the file was read are the range's next part, which
		// no run writes yet: packing, without an attempt.
		if _, err := tx.Exec(ctx, `INSERT INTO context_call_archive_cold (id, range_start, range_end, part, state, rows, first_row, last_row)
		  VALUES ($1::uuid, $2, $3, $4, 'packing', $5, $6, $7)`, newID(), r.start, r.end, a.part+1, late.n, late.first, late.last); err != nil {
			return fmt.Errorf("call archive: enter the late rows: %w", err)
		}
		return nil
	})
	return time.Since(since), err
}

// lateRows are rows of the range that the file does not hold.
type lateRows struct {
	n           int64
	first, last time.Time
}

func (l *lateRows) add(at time.Time) {
	if l.n++; l.n == 1 || at.Before(l.first) {
		l.first = at
	}
	if at.After(l.last) {
		l.last = at
	}
}

// holdAgainstTable reads the ids and versions of the range's rows and holds the
// file's against them. A row of the file that the table does not have, or has in
// another version, is errChanged. A row the file does not have came late.
//
// So is a scope whose owner is not the one the file gives: a deletion of the
// tenant that owns it now goes by the owner in the file (store, nameFilesSQL),
// and would not name it. A scope that changes hands later has changed hands
// after its file was written, which is what the orders provide for.
func (r *run) holdAgainstTable(ctx context.Context, tx pgx.Tx, idx *arcfile.Index, sums map[uuid.UUID]rowSum) (late lateRows, err error) {
	var scopes, owners []string
	for _, s := range idx.Scopes {
		owner := ""
		if s.TenantID != nil {
			owner = *s.TenantID
		}
		scopes, owners = append(scopes, s.Scope), append(owners, owner)
	}
	var moved bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM unnest($1::text[], $2::text[]) AS f(scope, owner)
	  LEFT JOIN context_tenant_scopes ts ON ts.scope = f.scope WHERE coalesce(ts.tenant_id::text, '') <> f.owner)`, scopes, owners).Scan(&moved); err != nil {
		return late, fmt.Errorf("call archive: the owners of the scopes: %w", err)
	}
	if moved {
		return late, fmt.Errorf("%w: a scope has another owner", errChanged)
	}
	found, err := tx.Query(ctx, `SELECT t.id, t.xmin, t.created_at FROM context_call_archive t WHERE `+inRange, r.start, r.end)
	if err != nil {
		return late, fmt.Errorf("call archive: the rows of the day: %w", err)
	}
	var id uuid.UUID
	var version uint32
	var at time.Time
	same, inFile := 0, read(sums)
	if _, err := pgx.ForEachRow(found, []any{&id, &version, &at}, func() error {
		sum, known := sums[id]
		switch {
		case !known:
			late.add(at)
		case sum.unread:
			// Not gone, as it was taken to be, and not late either.
			return fmt.Errorf("%w: row %s was listed and not read", errChanged, id)
		case sum.version == version:
			same++
		}
		return nil
	}); err != nil {
		return late, fmt.Errorf("call archive: the rows of the day: %w", err)
	}
	if same != inFile {
		return late, fmt.Errorf("%w: %d of %d rows are gone, or are not as they were read", errChanged, inFile-same, inFile)
	}
	return late, nil
}

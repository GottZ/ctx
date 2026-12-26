package cold

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"runtime/debug"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/callarchive/arcfile"
	"github.com/GottZ/ctx/internal/callarchive/record"
	"github.com/GottZ/ctx/internal/callarchive/rows"
	"github.com/GottZ/ctx/internal/pgxdb"
	"github.com/GottZ/ctx/internal/provenance"
)

// pageRows is the page of step 2, the export's.
const pageRows = 100

// cleanupGrace is what a run that was told to stop may take to remove its files
// and its catalog row: as long as pgxdb gives a transaction to end.
const cleanupGrace = 5 * time.Second

// inRange selects the rows of a chunk's range.
const inRange = `t.created_at >= $1 AND t.created_at < $2`

// errChanged: the table has rows of the file no more, or not as they were read,
// or a scope of them has another owner. The file is thrown away and written
// anew.
var errChanged = errors.New("call archive: the day changed while it was packed")

// rowSum is what a run keeps of a row it has read.
type rowSum struct {
	content [sha256.Size]byte
	version uint32 // xmin: an UPDATE gives the row another one
}

// run is one Pack.
type run struct {
	Options
	place *place
	start time.Time
	end   time.Time
	read  int // rows the last attempt read
}

// Pack packs the UTC day that begins at day (package comment) and returns the
// file's catalog entry. A day whose file is published already is answered from
// the catalog. A Refusal says why nothing was packed; after any error the table
// is as it was and the catalog names no new file, unless the database could not
// be reached to find out: the next run then settles it.
func Pack(ctx context.Context, o Options, day time.Time) (*Result, error) {
	if o.Memory < 0 {
		return nil, refuse("the container leaves less memory beside the server (its limit less GOMEMLIMIT) than packing takes, %d MiB: give it more", packBase>>20)
	}
	ctx, unlock, err := lockRun(ctx, o.Pool)
	if err != nil {
		return nil, err
	}
	defer unlock()
	p, closePlace, err := openPlace(ctx, o)
	if err != nil {
		return nil, err
	}
	defer closePlace()
	if err := clearStopped(ctx, o.Pool, p); err != nil {
		return nil, err
	}
	r := &run{Options: o, place: p}
	if err := r.chunk(ctx, day); err != nil {
		return nil, err
	}
	if have, err := r.published(ctx); err != nil || have != nil {
		return have, err
	}
	// A deletion that runs beside this takes rows, so every round reads fewer
	// than the one before. One that does not has another cause, and that could go
	// on for ever.
	for n, before := 1, 0; ; n, before = n+1, r.read {
		stats, err := r.attempt(ctx)
		if errors.Is(err, errChanged) && ctx.Err() == nil {
			if n > 1 && r.read >= before {
				return nil, refuse("the rows of %s keep changing while they are packed", r.start.Format(time.DateOnly))
			}
			continue
		}
		if err != nil {
			return nil, withCause(ctx, err)
		}
		res, err := r.published(ctx)
		if err != nil {
			return nil, err
		}
		if res == nil {
			return nil, errors.New("call archive: the packed file is not in the catalog")
		}
		stats.Attempts = n
		res.AlreadyPacked, res.Run = false, stats
		return res, nil
	}
}

// withCause adds why ctx ended to an error that came of it.
func withCause(ctx context.Context, err error) error {
	if cause := context.Cause(ctx); cause != nil && !errors.Is(err, cause) {
		return fmt.Errorf("%w (%w)", err, cause)
	}
	return err
}

// lockRun takes the run lock on a connection of its own. The context it returns
// ends when that connection does: the lock is gone then, and another instance
// may be packing.
func lockRun(ctx context.Context, pool *pgxpool.Pool) (context.Context, func(), error) {
	conn, err := pool.Acquire(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("call archive: run lock: %w", err)
	}
	var got bool
	if err := conn.QueryRow(ctx, tryRunLockSQL).Scan(&got); err != nil {
		conn.Release()
		return nil, nil, fmt.Errorf("call archive: run lock: %w", err)
	}
	if !got {
		conn.Release()
		return nil, nil, refuse("a day is being packed already, here or by another instance; ask again when it is done")
	}
	locked, cancel := context.WithCancelCause(ctx)
	watch, stop := context.WithCancel(context.WithoutCancel(ctx))
	done := make(chan struct{})
	go func() {
		defer close(done)
		// Nobody notifies: this returns when the connection ends, or stop does.
		if _, err := conn.Conn().WaitForNotification(watch); err != nil && watch.Err() == nil {
			cancel(fmt.Errorf("call archive: the run lock is lost: %w", err))
		}
	}()
	return locked, func() {
		stop()
		<-done
		cancel(nil)
		uctx, end := context.WithTimeout(context.WithoutCancel(ctx), cleanupGrace)
		defer end()
		if _, err := conn.Exec(uctx, releaseRunLockSQL); err != nil {
			_ = conn.Conn().Close(uctx) // the lock ends with its session
		}
		conn.Release()
	}, nil
}

// chunk finds the chunk of the day. A file holds a chunk whole: the day leaves
// the table later as a chunk.
func (r *run) chunk(ctx context.Context, day time.Time) error {
	r.start = day.UTC()
	r.end = r.start.AddDate(0, 0, 1)
	var over, some bool
	if err := r.Pool.QueryRow(ctx, `SELECT now() >= $2::timestamptz, EXISTS (SELECT 1 FROM context_call_archive t WHERE `+inRange+`)`, r.start, r.end).Scan(&over, &some); err != nil {
		return fmt.Errorf("call archive: the day: %w", err)
	}
	switch name := r.start.Format(time.DateOnly); {
	case !over:
		return refuse("%s is not over (UTC): its rows are still coming in", name)
	case !some:
		return refuse("the table has no rows of %s", name)
	}
	var schema, table string
	var from, to time.Time
	if err := r.Pool.QueryRow(ctx, `SELECT chunk_schema, chunk_name, range_start, range_end FROM timescaledb_information.chunks
	  WHERE hypertable_schema = current_schema() AND hypertable_name = 'context_call_archive' AND range_start <= $1 AND range_end > $1`, r.start).
		Scan(&schema, &table, &from, &to); err != nil {
		return fmt.Errorf("call archive: the chunk of the day: %w", err)
	}
	if !from.Equal(r.start) || !to.Equal(r.end) {
		return refuse("the chunk with %s reaches from %s to %s, which is not one UTC day", r.start.Format(time.DateOnly), from.UTC().Format(time.RFC3339), to.UTC().Format(time.RFC3339))
	}
	// Packed, the rows take less than in the table, whatever they are.
	free, known, err := r.place.Free()
	if err != nil {
		return refuse("%s: free space: %v", r.place.dir, err)
	}
	if known {
		var need int64
		if err := r.Pool.QueryRow(ctx, `SELECT pg_total_relation_size(format('%I.%I', $1::text, $2::text)::regclass)`, schema, table).Scan(&need); err != nil {
			return fmt.Errorf("call archive: the size of the day: %w", err)
		}
		if free < uint64(max(need, 0)) {
			return refuse("%s has %d bytes free; the day takes %d in the table, and that much has to be free before it is packed", r.place.dir, free, need)
		}
	}
	return nil
}

// publishedSQL reads the file of a range as the catalog has it, with the rows
// that came too late for it (publish).
const publishedSQL = `SELECT c.id::text, c.state, c.generation, c.part, c.packed_at, c.rows, c.first_row, c.last_row, c.file_bytes, c.plain_bytes, encode(c.file_sha256, 'hex'),
       coalesce(p.file_name, ''), coalesce(s.place, ''),
       coalesce((SELECT l.rows FROM context_call_archive_cold l WHERE l.range_start = c.range_start AND l.range_end = c.range_end AND l.part = c.part + 1 AND l.state = 'packing' AND l.attempt IS NULL), 0)
  FROM context_call_archive_cold c
  LEFT JOIN context_call_archive_copies p ON p.archive_id = c.id AND p.generation = c.generation
  LEFT JOIN context_call_archive_stores s ON s.id = p.store_id
 WHERE c.range_start = $1 AND c.range_end = $2 AND c.state <> 'packing' ORDER BY c.part DESC, s.created_at LIMIT 1`

// published is the day's file if the catalog has one.
func (r *run) published(ctx context.Context) (*Result, error) {
	res := Result{AlreadyPacked: true, RangeStart: r.start, RangeEnd: r.end}
	err := r.Pool.QueryRow(ctx, publishedSQL, r.start, r.end).Scan(&res.ID, &res.State, &res.Generation, &res.Part, &res.PackedAt, &res.Rows,
		&res.FirstRow, &res.LastRow, &res.FileBytes, &res.PlainBytes, &res.SHA256, &res.File, &res.Place, &res.LateRows)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("call archive: the day in the catalog: %w", err)
	}
	if res.State != "packed" {
		return nil, refuse("the catalog has a file of %s in the state %s; this release packs a day only once", r.start.Format(time.DateOnly), res.State)
	}
	if n := len(res.File) - len(arcfile.Suffix); n > 0 {
		res.Index = res.File[:n] + arcfile.IndexSuffix
	}
	return &res, nil
}

// attempt takes the day through the six steps once. Whatever ends it before
// the publication, its files and its catalog row go again.
func (r *run) attempt(ctx context.Context) (stats *RunStats, err error) {
	a := attempt{archive: newID(), id: newID(), start: r.start, part: 1, generation: 1}
	stats = &RunStats{}
	defer func() {
		if err == nil {
			return
		}
		dctx, stop := context.WithTimeout(context.WithoutCancel(ctx), cleanupGrace)
		defer stop()
		published, derr := discard(dctx, r.Pool, r.place, a)
		switch {
		case derr != nil:
			err = fmt.Errorf("%v; what the run left is still there, the next run removes it: %w", err, derr) //nolint:errorlint // the run is over, whatever err was
		case published:
			err = nil // the answer to the COMMIT was lost, the COMMIT was not
		}
	}()

	if _, err := r.Pool.Exec(ctx, `INSERT INTO context_call_archive_cold (id, range_start, range_end, part, state, attempt)
	  VALUES ($1::uuid, $2, $3, $4, 'packing', $5::uuid)`, a.archive, r.start, r.end, a.part, a.id); err != nil {
		return nil, fmt.Errorf("call archive: enter the attempt: %w", err)
	}
	if err := r.test.step(1, a); err != nil {
		return nil, err
	}

	began := time.Now()
	sums, err := r.write(ctx, a)
	if err != nil {
		return nil, r.actionable(err)
	}
	if err := r.test.step(2, a); err != nil {
		return nil, err
	}
	if err := errors.Join(r.place.Publish(a.tmp(), a.file()), r.place.Sync()); err != nil {
		return nil, r.actionable(err)
	}
	r.read, stats.PackMS = len(sums), time.Since(began).Milliseconds()
	if err := r.test.step(3, a); err != nil {
		return nil, err
	}

	began = time.Now()
	debug.FreeOSMemory() // the encoder's window, before the decoder takes its own
	idx, err := r.verify(ctx, a, sums)
	if err != nil && ctx.Err() != nil {
		return nil, err
	}
	if err != nil {
		return nil, refuse("the file just written to %s does not hold what was read from the table: %v", r.place.dir, err)
	}
	stats.VerifyMS = time.Since(began).Milliseconds()
	if err := r.test.step(4, a); err != nil {
		return nil, err
	}

	if err := errors.Join(write(r.place, a.tmpIndex(), idx.WriteFile), r.place.Publish(a.tmpIndex(), a.index()), r.place.Sync()); err != nil {
		return nil, r.actionable(err)
	}
	if err := enterIndex(ctx, r.Pool, a, idx); err != nil {
		return nil, err
	}
	if err := r.test.step(5, a); err != nil {
		return nil, err
	}

	held, err := r.publish(ctx, a, idx, sums, time.Since(began)+time.Duration(stats.PackMS)*time.Millisecond)
	if err != nil {
		return nil, err
	}
	stats.LockMS = held.Milliseconds()
	return stats, r.test.step(6, a)
}

func newID() string { return uuid.Must(uuid.NewV7()).String() }

// actionable turns what an operator can act on into a refusal: a failure of the
// directory, a full disk for one, and a day that takes more memory than there
// is. Any other error stays what it is.
func (r *run) actionable(err error) error {
	var path *fs.PathError
	var link *os.LinkError
	switch {
	case errors.As(err, &path), errors.As(err, &link):
		return refuse("%s: %v", r.place.dir, err)
	case errors.Is(err, arcfile.ErrMemory):
		return refuse("%v; the limit follows from what the container leaves beside the server: give it more memory", err)
	}
	return err
}

// write is step 2 up to its fsync: the day in a.tmp(). It returns what the
// file was given, row by row.
func (r *run) write(ctx context.Context, a attempt) (map[uuid.UUID]rowSum, error) {
	sums := map[uuid.UUID]rowSum{}
	// The file comes first: a directory that cannot be written is found before
	// the day is read.
	return sums, write(r.place, a.tmp(), func(w io.Writer) error {
		plan, err := rows.List(ctx, r.Pool, inRange, []any{r.start, r.end}, 0)
		if err != nil {
			return err
		}
		callers, err := r.callers(ctx)
		if err != nil {
			return err
		}
		var migration int
		if err := r.Pool.QueryRow(ctx, `SELECT max(version)::int FROM _migrations`).Scan(&migration); err != nil {
			return fmt.Errorf("call archive: migration: %w", err)
		}
		dec, err := rows.NewDecoder()
		if err != nil {
			return err
		}
		defer dec.Close()
		now := time.Now()
		aw, err := arcfile.NewWriter(w, arcfile.Header{CreatedAt: &now, CtxVersion: provenance.BuildVersion(), Migration: migration, Archive: r.header(a)},
			arcfile.WriterOptions{Memory: r.Memory})
		if err != nil {
			return err
		}
		if err := plan.Read(ctx, r.Pool, inRange, []any{r.start, r.end}, pageRows, func(raw *rows.Raw) error {
			row, err := dec.Row(raw)
			if err != nil {
				return err
			}
			line, err := plan.Line(row)
			if err != nil {
				return err
			}
			var call struct {
				ID *uuid.UUID `json:"call_id"`
			}
			if err := rows.Exact(row.Meta, &call); err != nil {
				return fmt.Errorf("call archive: row %s: call_id: %w", row.ID, err)
			}
			if call.ID != nil {
				line.Log = callers[*call.ID]
			}
			content, err := contentOf(line)
			if err != nil {
				return fmt.Errorf("call archive: row %s: %w", row.ID, err)
			}
			if err := aw.Write(line); err != nil {
				return err
			}
			id, err := uuid.Parse(line.ID())
			if err != nil {
				return err
			}
			sums[id] = rowSum{content: content, version: raw.Version}
			if len(sums)%pageRows == 1 {
				return r.test.step(0, a)
			}
			return nil
		}); err != nil {
			return err
		}
		if len(sums) == 0 {
			return refuse("the rows of %s were deleted while they were read", r.start.Format(time.DateOnly))
		}
		_, err = aw.Close(struct {
			Rows int `json:"rows"`
			// Gone were listed and deleted before their page was read.
			Gone int `json:"rows_gone"`
		}{len(sums), plan.Rows - len(sums)})
		return err
	})
}

// header is what the file of a says that it holds.
func (r *run) header(a attempt) *arcfile.Archive {
	return &arcfile.Archive{ID: a.archive, RangeStart: &r.start, RangeEnd: &r.end, Part: a.part, Generation: a.generation}
}

// contentOf is the digest of everything a file says of a row. The columns are
// taken in one spelling: the database and the file write the same JSON with
// other spaces and escapes.
func contentOf(r *arcfile.Row) (sum [sha256.Size]byte, err error) {
	columns := jsontext.Value(bytes.Clone(r.Columns))
	if err := columns.Format(jsontext.AllowDuplicateNames(true)); err != nil {
		return sum, fmt.Errorf("columns: %w", err)
	}
	of, err := json.Marshal(struct {
		Tenants []string
		Log     *arcfile.Log
	}{r.ScopeTenants, r.Log})
	if err != nil {
		return sum, err
	}
	h := sha256.New()
	for _, part := range [][]byte{columns, of, r.Request, r.Response, r.Inputs} {
		// The length, and NULL apart from empty: no two rows run together.
		n := int64(len(part))
		if part == nil {
			n = -1
		}
		h.Write(binary.LittleEndian.AppendUint64(nil, uint64(n))) //nolint:gosec // G115: a tag, not a number
		h.Write(part)
	}
	return [sha256.Size]byte(h.Sum(nil)), nil
}

// callersSQL finds who made the calls of the range: the archive's rows carry a
// call id, and the call's row in the LLM log has the same in its metadata, with
// the API key or the consumer. metadata has no index, so the log is read by its
// time, [$3, $4) here.
const callersSQL = `WITH calls AS (SELECT DISTINCT t.call_id AS id FROM context_call_archive t WHERE ` + inRange + ` AND t.call_id IS NOT NULL)
SELECT c.id, coalesce(l.api_key_id::text, ''), coalesce(l.consumer_id::text, '')
  FROM context_llm_log l JOIN calls c ON c.id = CASE WHEN pg_input_is_valid(l.metadata->>'call_id', 'uuid') THEN (l.metadata->>'call_id')::uuid END
 WHERE l.created_at >= $3 AND l.created_at < $4`

// callers are the callers of the range by call id. A log row is written after
// its call began, so none is older than the range; how much younger one is
// depends on how long the call took. So the log is read forward from the start
// of the day, first for a day beyond its end and then in steps of double the
// length, until every call has its row or the log ends.
func (r *run) callers(ctx context.Context) (map[uuid.UUID]*arcfile.Log, error) {
	out := map[uuid.UUID]*arcfile.Log{}
	err := pgxdb.Read(ctx, r.Pool, pgxdb.At("callers"), func(tx pgx.Tx) error {
		var calls int
		var now time.Time
		if err := tx.QueryRow(ctx, `SELECT count(DISTINCT t.call_id), now() FROM context_call_archive t WHERE `+inRange, r.start, r.end).Scan(&calls, &now); err != nil {
			return err
		}
		step := r.end.Sub(r.start)
		for from, to := r.start, r.end.Add(step); len(out) < calls && !from.After(now); from, to = to, to.Add(step) {
			step *= 2
			found, err := tx.Query(ctx, callersSQL, r.start, r.end, from, to)
			if err != nil {
				return err
			}
			var id uuid.UUID
			var log arcfile.Log
			if _, err := pgx.ForEachRow(found, []any{&id, &log.APIKeyID, &log.ConsumerID}, func() error {
				// A call can have more than one row; one that names nobody does
				// not take away the name another gives.
				if have := out[id]; have == nil || *have == (arcfile.Log{}) {
					l := log
					out[id] = &l
				}
				return nil
			}); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("call archive: %w", err)
	}
	return out, nil
}

// verify is step 4: it reads the file of a back from the disk and holds it
// against what write gave it. Reading alone shows that the file is whole in
// itself; that it holds the day, every row of it with its content, follows from
// sums.
func (r *run) verify(ctx context.Context, a attempt, sums map[uuid.UUID]rowSum) (*arcfile.Index, error) {
	f, err := r.place.Open(a.file())
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	idx, err := arcfile.Read(f, arcfile.ReaderOptions{Memory: r.Memory}, func(row *arcfile.Row) error {
		if err := ctx.Err(); err != nil {
			return err // told to stop: there is a file to remove yet
		}
		id, err := uuid.Parse(row.ID())
		if err != nil {
			return err
		}
		want, known := sums[id]
		if !known {
			return fmt.Errorf("row %s was not read from the table", id)
		}
		got, err := contentOf(row)
		if err != nil {
			return fmt.Errorf("row %s: %w", id, err)
		}
		if got != want.content {
			return fmt.Errorf("row %s has another content than in the table", id)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	// The reader refuses an id that comes twice.
	if idx.Rows != int64(len(sums)) {
		return nil, fmt.Errorf("%d rows, %d were read from the table", idx.Rows, len(sums))
	}
	return idx, checkDay(idx, r.header(a))
}

// checkDay holds what a file says about itself against the archive it is to be.
// A file with filters is an export of a selection: it can be whole and still
// lack rows of its range.
func checkDay(idx *arcfile.Index, want *arcfile.Archive) error {
	got := idx.Archive
	switch {
	case idx.Filters != nil:
		return fmt.Errorf("it is an export with filters (%.200s), not the archive of a day", idx.Filters)
	case got == nil || got.RangeStart == nil || got.RangeEnd == nil:
		return errors.New("it does not say which range it holds")
	case got.ID != want.ID || got.Part != want.Part || got.Generation != want.Generation || !got.RangeStart.Equal(*want.RangeStart) || !got.RangeEnd.Equal(*want.RangeEnd):
		return fmt.Errorf("it is generation %d of part %d of the archive %s (%s to %s), not generation %d of part %d of %s", got.Generation, got.Part, got.ID,
			got.RangeStart.Format(time.RFC3339), got.RangeEnd.Format(time.RFC3339), want.Generation, want.Part, want.ID)
	}
	return nil
}

// enterIndex writes the index into the attempt's catalog row, where nothing
// reads it before the state changes (store, publishedFile). Entering the block
// ids is what costs, and here it costs no deletion its time: the publishing
// transaction then changes no indexed column.
func enterIndex(ctx context.Context, pool *pgxpool.Pool, a attempt, idx *arcfile.Index) error {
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
	tag, err := pool.Exec(ctx, `UPDATE context_call_archive_cold SET
	   format_version = $3, ctx_version = NULLIF($4, ''), migration = $5, file_sha256 = $6, file_bytes = $7, plain_bytes = $8,
	   rows = $9, first_row = $10, last_row = $11,
	   scopes = $12, tenants = $13, pipelines = $14, sensitivities = $15, api_keys = $16, consumers = $17, block_ids = $18,
	   rows_without_scope = $19, rows_without_tenant = $20, rows_without_pipeline = $21, rows_without_sensitivity = $22,
	   rows_without_block_ids = $23, rows_without_log = $24, rows_without_caller = $25
	 WHERE id = $1::uuid AND attempt = $2::uuid AND state = 'packing'`,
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
		if _, err := tx.Exec(ctx, eraseLockSQL); err != nil {
			return fmt.Errorf("call archive: erase lock: %w", err)
		}
		since = time.Now()
		late, err := r.holdAgainstTable(ctx, tx, idx, sums)
		if err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `UPDATE context_call_archive_cold SET state = 'packed', generation = $3, attempt = NULL, packed_at = statement_timestamp()
		  WHERE id = $1::uuid AND attempt = $2::uuid AND state = 'packing'`, a.archive, a.id, a.generation)
		if err != nil {
			return fmt.Errorf("call archive: publish: %w", err)
		}
		if err := stillMine(tag); err != nil {
			return err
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
		return late, errChanged
	}
	found, err := tx.Query(ctx, `SELECT t.id, t.xmin, t.created_at FROM context_call_archive t WHERE `+inRange, r.start, r.end)
	if err != nil {
		return late, fmt.Errorf("call archive: the rows of the day: %w", err)
	}
	var id uuid.UUID
	var version uint32
	var at time.Time
	same := 0
	if _, err := pgx.ForEachRow(found, []any{&id, &version, &at}, func() error {
		sum, known := sums[id]
		switch {
		case !known:
			if late.n++; late.n == 1 || at.Before(late.first) {
				late.first = at
			}
			if at.After(late.last) {
				late.last = at
			}
		case sum.version == version:
			same++
		}
		return nil
	}); err != nil {
		return late, fmt.Errorf("call archive: the rows of the day: %w", err)
	}
	if same != len(sums) {
		return late, errChanged
	}
	return late, nil
}

package cold

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/GottZ/ctx/internal/callarchive/arcfile"
	"github.com/GottZ/ctx/internal/callarchive/record"
	"github.com/GottZ/ctx/internal/callarchive/rows"
	"github.com/GottZ/ctx/internal/pgxdb"
	"github.com/GottZ/ctx/internal/store"
)

// dropWithin is what the dropping transaction may take up to its COMMIT, the
// wait for its locks included. An insert into the day waits behind it that long
// at most, and has half of LockWait left of its own time.
const dropWithin = record.LockWait + record.LockWait/2

// fileRow is what Drop keeps of a row of the file.
type fileRow struct {
	content [sha256.Size]byte // sumOf
	inTable bool
	version uint32 // xmin, of a row in the table
}

// goneRow is a row of the file that the table does not have: what an erasure
// order goes by.
type goneRow struct {
	at, callStart  time.Time
	scopes, owners []string // owners: when the file was written, "" for nobody
	blocks         []uuid.UUID
	noBlocks       bool
}

// Drop takes the packed UTC day that begins at day out of the table (package
// comment) and returns its catalog entry. A day that is cold already is
// answered from the catalog. A Refusal says why the day stays; after any error
// the table is as it was, unless the database could not be reached to find out:
// the catalog has the state, and the next Drop reads it.
func Drop(ctx context.Context, o Options, day time.Time) (*Result, error) {
	ctx, unlock, err := lockRun(ctx, o.Pool)
	if err != nil {
		return nil, err
	}
	defer unlock()
	r := &run{Options: o, start: day.UTC(), end: day.UTC().AddDate(0, 0, 1)}
	defer r.close()
	name := r.start.Format(time.DateOnly)
	have, err := r.catalogued(ctx)
	switch {
	case err != nil:
		return nil, err
	case have == nil:
		return nil, refuse("%s is not packed: pack it first (drop: false), check the file, then drop the day", name)
	case have.State == "cold":
		return have, nil
	case have.State != "packed":
		return nil, refuse("the catalog has a file of %s in the state %s, not packed", name, have.State)
	case have.copy != copyPresent:
		return nil, refuse("the catalog has the file of %s, %s, as %s: the day stays in the table", name, have.File, have.copy)
	case o.Memory < 0:
		return nil, refuse("the container leaves less memory beside the server (its limit less GOMEMLIMIT) than reading a file takes: give it more")
	}
	if err := r.open(ctx); err != nil {
		return nil, err
	}
	if have.store != r.place.id {
		return nil, refuse("the file of %s, %s, is in another place (%s) than this instance's (%s): it cannot be checked from here", name, have.File, have.Place, r.place.dir)
	}
	// A round that finds the day changed starts anew. Deletions take rows, so
	// each of these ends with more of them gone than the one before; one that does
	// not has another cause, and that could go on for ever.
	for n, before := 1, int64(0); ; n++ {
		stats, err := r.dropRound(ctx, have)
		if errors.Is(err, errChanged) && ctx.Err() == nil {
			if n > 1 && stats.ErasedRows <= before {
				return nil, refuse("the rows or the file of %s keep changing while the day is dropped (%v)", name, err)
			}
			before = stats.ErasedRows
			continue
		}
		if err != nil {
			return nil, withCause(ctx, err)
		}
		res, err := r.catalogued(ctx)
		if err != nil {
			return nil, err
		}
		if res == nil || res.State != "cold" {
			return nil, errors.New("call archive: the dropped day is not cold in the catalog")
		}
		res.Drop = stats
		return res, nil
	}
}

// dropRound takes the day through the four steps once. Whatever it comes to,
// stats.ErasedRows are the rows of the file that it found gone from the table.
func (r *run) dropRound(ctx context.Context, have *Result) (stats *DropStats, err error) {
	stats = &DropStats{}
	c, err := r.findChunk(ctx)
	if errors.Is(err, pgx.ErrNoRows) {
		return stats, refuse("the table has no chunk of %s any more, and no drop of the packed day took it", r.start.Format(time.DateOnly))
	}
	if err != nil {
		return stats, err
	}
	if err := noDump(ctx, r.Pool); err != nil {
		return stats, err
	}
	began := time.Now()
	which, _ := r.place.Stat(have.File) // that it is not there, readFile finds
	inFile, lost, err := r.readFile(ctx, have)
	if err != nil {
		return stats, err
	}
	stats.VerifyMS = time.Since(began).Milliseconds()
	if err := r.test.dropStep(1, nil); err != nil {
		return stats, err
	}

	began = time.Now()
	same, err := r.compare(ctx, inFile)
	if err != nil {
		return stats, err
	}
	stats.CompareMS, stats.ErasedRows = time.Since(began).Milliseconds(), int64(len(inFile)-same)
	if err := r.test.dropStep(2, nil); err != nil {
		return stats, err
	}

	if stats.ErasedRows != int64(len(lost)) {
		return stats, fmt.Errorf("%w: rows were deleted or put back while the file was read", errChanged)
	}
	if err := r.named(ctx, have, lost); err != nil {
		return stats, err
	}
	if err := r.test.dropStep(3, nil); err != nil {
		return stats, err
	}
	// The comparison took as long as the reading. The name has to be that of the
	// file that was read, untouched; if not, the next round reads what is there now.
	// What happens to it from here on is like what happens after the COMMIT. This is
	// not asked under the locks: a disk that hangs would hold every deletion.
	if now, err := r.place.Stat(have.File); err != nil || which == nil || !os.SameFile(which, now) || which.Size() != now.Size() || !which.ModTime().Equal(now.ModTime()) {
		return stats, fmt.Errorf("%w: the file is not the one that was read (%v)", errChanged, err) //nolint:errorlint // the next round finds it
	}
	err = r.dropOnce(ctx, have, c, inFile, same, stats)
	if err == nil {
		err = r.test.dropStep(7, nil)
	}
	return stats, err
}

// noDump refuses while a pg_dump of this database runs: it has read the list of
// the chunks and fails when one of them is gone before it gets there.
func noDump(ctx context.Context, q pgxdb.Rower) error {
	var dumps bool
	if err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE datname = current_database() AND application_name = 'pg_dump')`).Scan(&dumps); err != nil {
		return fmt.Errorf("call archive: is a dump running: %w", err)
	}
	if dumps {
		return busy("a pg_dump of this database is running and would fail over a day that leaves the table; ask again when it is done")
	}
	return nil
}

// readFile is step 1: it reads the day's file whole and returns its rows, and
// of those that the table does not have what an order would go by. What is
// wrong with the file goes into the catalog.
func (r *run) readFile(ctx context.Context, have *Result) (map[uuid.UUID]fileRow, map[uuid.UUID]goneRow, error) {
	inTable := map[uuid.UUID]bool{}
	ids, err := r.Pool.Query(ctx, `SELECT t.id FROM context_call_archive t WHERE `+inRange, r.start, r.end)
	if err != nil {
		return nil, nil, fmt.Errorf("call archive: the rows of the day: %w", err)
	}
	var id uuid.UUID
	if _, err := pgx.ForEachRow(ids, []any{&id}, func() error { inTable[id] = true; return nil }); err != nil {
		return nil, nil, fmt.Errorf("call archive: the rows of the day: %w", err)
	}

	f, err := r.place.Open(have.File)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil, r.unfit(ctx, have, "missing", err)
	}
	if err != nil {
		return nil, nil, refuse("%s: %v", r.place.dir, err)
	}
	defer func() { _ = f.Close() }()
	inFile, lost := map[uuid.UUID]fileRow{}, map[uuid.UUID]goneRow{}
	r.columns = map[string]bool{}
	idx, err := arcfile.Read(f, arcfile.ReaderOptions{Memory: r.Memory}, func(row *arcfile.Row) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		id, err := uuid.Parse(row.ID())
		if err != nil {
			return err
		}
		sum, err := sumOf(r.columns, row.Columns, row.Request, row.Response, row.Inputs)
		if err != nil {
			return fmt.Errorf("row %s: %w", id, err)
		}
		inFile[id] = fileRow{content: sum}
		if !inTable[id] {
			lost[id] = goneOf(row)
		}
		return nil
	})
	var path *fs.PathError
	switch {
	case ctx.Err() != nil:
		return nil, nil, ctx.Err()
	case errors.Is(err, arcfile.ErrMemory), errors.As(err, &path): // the memory or the disk, and not what is on it
		return nil, nil, r.actionable(err)
	case err != nil && !errors.Is(err, arcfile.ErrDamaged) && !errors.Is(err, arcfile.ErrFormat):
		return nil, nil, fmt.Errorf("call archive: %s: %w", have.File, err)
	case err == nil && (idx.File.SHA256 != have.SHA256 || idx.File.Bytes != have.FileBytes || idx.Rows != have.Rows):
		err = fmt.Errorf("it is whole, and not the file that was packed (%d rows, sha256 %s; the catalog has %d, %s)", idx.Rows, idx.File.SHA256, have.Rows, have.SHA256)
	case err == nil:
		err = checkDay(idx, &arcfile.Archive{ID: have.ID, RangeStart: &r.start, RangeEnd: &r.end, Part: have.Part, Generation: have.Generation})
	}
	if err != nil {
		return nil, nil, r.unfit(ctx, have, "damaged", err)
	}
	return inFile, lost, nil
}

// unfit enters in the catalog that the file of the day is state, and refuses.
func (r *run) unfit(ctx context.Context, have *Result, state string, why error) error {
	slog.Warn("call archive: the file of a packed day does not pass its check, the day stays in the table", "file", have.File, "state", state, "error", why)
	if _, err := r.Pool.Exec(ctx, `UPDATE context_call_archive_copies SET state = $4, note = $5, checked_at = statement_timestamp()
	  WHERE archive_id = $1::uuid AND generation = $2 AND store_id = $3::uuid AND state = 'present'`, have.ID, have.Generation, have.store, state, why.Error()); err != nil {
		return fmt.Errorf("call archive: the file %s is %s (%v), and the catalog could not be told: %w", have.File, state, why, err) //nolint:errorlint // the database's error is the one to act on
	}
	return refuse("the file of %s, %s, is %s: %v. The day stays in the table", r.start.Format(time.DateOnly), have.File, state, why)
}

// goneOf reads what an erasure order goes by.
func goneOf(row *arcfile.Row) goneRow {
	scopes, blocks, unknown := row.Names()
	g := goneRow{at: row.CreatedAt(), callStart: row.CreatedAt(), scopes: slices.Clone(scopes), owners: slices.Clone(row.ScopeTenants),
		blocks: slices.Clone(blocks), noBlocks: len(blocks) == 0 && !unknown}
	var c struct {
		Decode json.RawMessage `json:"decode"`
	}
	var decode map[string]json.RawMessage
	if rows.Exact(row.Columns, &c) == nil && json.Unmarshal(c.Decode, &decode) == nil {
		if v, ok := decode[store.ArchiveCallStartKey]; ok && string(v) != "null" && json.Unmarshal(v, &g.callStart) != nil {
			g.noBlocks = false // no start to go by: no order by the start takes it
		}
	}
	return g
}

// sumOf is the digest of what the table has of a row: its columns and its
// bodies. contentOf takes in who owned the scopes and who made the call, which
// changes after the file was written and is no part of the row. A column that is
// NULL counts as one that is not there: a migration may have added it since.
// The names go into named, with whether the column has a value.
func sumOf(named map[string]bool, columns json.RawMessage, bodies ...[]byte) (sum [sha256.Size]byte, err error) {
	var cols map[string]jsontext.Value
	if err := jsonv2.Unmarshal(columns, &cols, jsontext.AllowDuplicateNames(true)); err != nil {
		return sum, fmt.Errorf("columns: %w", err)
	}
	h := sha256.New()
	add := func(b []byte) {
		n := int64(len(b)) // the length, and NULL apart from empty: no two run together
		if b == nil {
			n = -1
		}
		h.Write(binary.LittleEndian.AppendUint64(nil, uint64(n))) //nolint:gosec // G115: a tag, not a number
		h.Write(b)
	}
	for _, name := range slices.Sorted(maps.Keys(cols)) {
		v := cols[name]
		if named[name] = v.Kind() != 'n'; !named[name] {
			continue
		}
		if err := v.Format(jsontext.AllowDuplicateNames(true)); err != nil {
			return sum, fmt.Errorf("column %s: %w", name, err)
		}
		add([]byte(name))
		add(v)
	}
	add(nil)
	for _, b := range bodies {
		add(b)
	}
	return [sha256.Size]byte(h.Sum(nil)), nil
}

// compare is step 2: it reads the rows of the day from the table and holds each
// that the file has against it. It notes their versions in inFile and returns
// how many there are.
func (r *run) compare(ctx context.Context, inFile map[uuid.UUID]fileRow) (same int, err error) {
	args := []any{r.start, r.end}
	plan, err := rows.List(ctx, r.Pool, inRange, args, 0)
	if err != nil {
		return 0, err
	}
	dec, err := rows.NewDecoder()
	if err != nil {
		return 0, err
	}
	defer dec.Close()
	err = plan.Read(ctx, r.Pool, inRange, args, pageRows, func(raw *rows.Raw) error {
		id, err := uuid.Parse(raw.ID)
		if err != nil {
			return err
		}
		f, known := inFile[id]
		if !known {
			return nil // it came late
		}
		row, err := dec.Row(raw)
		if err != nil {
			return err
		}
		named := map[string]bool{}
		sum, err := sumOf(named, row.Meta, row.Request, row.Response, row.Inputs)
		if err != nil {
			return fmt.Errorf("call archive: row %s: %w", id, err)
		}
		if sum != f.content {
			for name, value := range named {
				if _, known := r.columns[name]; value && !known {
					return refuse("the table has a column %q that no row of the file has: a release added it after %s was packed, and it would be lost with the day, which stays in the table", name, r.start.Format(time.DateOnly))
				}
			}
			return refuse("row %s has another content in the table than in the file: it was changed after %s was packed, and the day stays in the table", id, r.start.Format(time.DateOnly))
		}
		f.inTable, f.version = true, raw.Version
		inFile[id] = f
		same++
		return nil
	})
	return same, err
}

// order is an erasure order that does not go by blocks.
type order struct {
	Covers string
	Scopes []string
	Tenant string // "": whoever owned the scopes
	AsOf   time.Time
}

// takes says whether the deletion that wrote o took g.
func (o order) takes(g goneRow) bool {
	if o.Covers == "scopes" && g.at.After(o.AsOf) || o.Covers != "scopes" && (!g.noBlocks || g.callStart.After(o.AsOf)) {
		return false
	}
	for i, s := range g.scopes {
		if slices.Contains(o.Scopes, s) && (o.Tenant == "" || i < len(g.owners) && cmp.Or(g.owners[i], o.Tenant) == o.Tenant) {
			return true
		}
	}
	return false
}

// named is step 3: every row of lost has to be one that an open order for the
// file takes, by the words of the deletion that wrote it (migration 216, "THE
// ORDERS"). Orders and their targets are never taken back, so what is named now
// is named for good.
func (r *run) named(ctx context.Context, have *Result, lost map[uuid.UUID]goneRow) error {
	if len(lost) == 0 {
		return nil
	}
	shown := map[uuid.UUID]bool{}
	for _, g := range lost {
		for _, b := range g.blocks {
			shown[b] = true
		}
	}
	const open = ` FROM context_call_archive_erasure_targets g JOIN context_call_archive_erasures e ON e.id = g.erasure_id`
	blocks := map[uuid.UUID]bool{} // of the shown ones, those that an order names
	found, err := r.Pool.Query(ctx, `SELECT DISTINCT u.id`+open+` CROSS JOIN LATERAL unnest(e.block_ids) AS u(id)
	  WHERE g.archive_id = $1::uuid AND g.applied_at IS NULL AND e.covers = 'blocks' AND u.id = ANY($2::uuid[])`, have.ID, slices.Collect(maps.Keys(shown)))
	if err != nil {
		return fmt.Errorf("call archive: the orders of the file: %w", err)
	}
	var id uuid.UUID
	if _, err := pgx.ForEachRow(found, []any{&id}, func() error { blocks[id] = true; return nil }); err != nil {
		return fmt.Errorf("call archive: the orders of the file: %w", err)
	}
	if found, err = r.Pool.Query(ctx, `SELECT e.covers, e.scopes, coalesce(e.tenant_id::text, ''), e.as_of`+open+`
	  WHERE g.archive_id = $1::uuid AND g.applied_at IS NULL AND e.covers <> 'blocks'`, have.ID); err != nil {
		return fmt.Errorf("call archive: the orders of the file: %w", err)
	}
	orders, err := pgx.CollectRows(found, pgx.RowToStructByPos[order])
	if err != nil {
		return fmt.Errorf("call archive: the orders of the file: %w", err)
	}
	unnamed, example := 0, uuid.UUID{}
	for id, g := range lost {
		if !slices.ContainsFunc(g.blocks, func(b uuid.UUID) bool { return blocks[b] }) && !slices.ContainsFunc(orders, func(o order) bool { return o.takes(g) }) {
			unnamed, example = unnamed+1, id
		}
	}
	if unnamed > 0 {
		return refuse("the table lacks %d of the %d rows of %s, and no erasure order says why (row %s for one): in the table they are deleted, and the file would bring them back. The day stays in the table",
			unnamed, have.Rows, have.File, example)
	}
	return nil
}

// dropOnce is step 4.
func (r *run) dropOnce(ctx context.Context, have *Result, c chunk, inFile map[uuid.UUID]fileRow, same int, stats *DropStats) error {
	var held time.Time // since when the erase lock is
	within := ctx
	stop := func() {}
	err := pgxdb.Write(ctx, r.Pool, pgxdb.At("call archive: drop"), func(tx pgx.Tx) error {
		// The COMMIT is not cut short: it runs on ctx.
		within, stop = context.WithTimeout(ctx, dropWithin)
		locks := record.NewLocks(tx)
		began := time.Now()
		if _, err := locks.Take(within, record.EraseLockSQL); err != nil {
			return fmt.Errorf("the erase lock: %w", err)
		}
		held = time.Now()
		if err := lockDay(within, locks, have, c); err != nil {
			return err
		}
		stats.WaitMS = time.Since(began).Milliseconds()
		return r.takeOut(within, tx, locks, have, c, inFile, same, stats)
	})
	defer stop()
	stats.LockMS = time.Since(held).Milliseconds()
	if err == nil {
		return nil
	}
	name := r.start.Format(time.DateOnly)
	var no *Refusal
	switch {
	case errors.As(err, &no), errors.Is(err, errChanged):
		return err
	case record.Waited(err):
		return busy("something holds the archive or %s (a deletion, a report, a long reader, a dump); the day stays in the table, ask again when it is done (%v)", name, err)
	case ctx.Err() == nil && within.Err() != nil && !pgxdb.FailedAtCommit(err):
		return refuse("dropping %s took longer than an insert that waits for it may (%s, its locks included), so it was taken back; the day stays in the table", name, dropWithin)
	}
	// The answer to the COMMIT can be lost and the COMMIT not.
	sctx, end := context.WithTimeout(context.WithoutCancel(ctx), cleanupGrace)
	defer end()
	if now, serr := r.catalogued(sctx); serr == nil && now != nil && now.State == "cold" {
		return nil
	}
	return fmt.Errorf("call archive: drop %s: %w", name, err)
}

// lockDay takes, behind the erase lock, the file's rows in the catalog, which
// have to be as they were when the file was read, and then the chunk.
func lockDay(ctx context.Context, locks *record.Locks, have *Result, c chunk) error {
	tag, err := locks.Take(ctx, `SELECT 1 FROM context_call_archive_cold c JOIN context_call_archive_copies p ON p.archive_id = c.id AND p.generation = c.generation
	  WHERE c.id = $1::uuid AND c.state = 'packed' AND c.attempt IS NULL AND c.generation = $2 AND c.file_sha256 = decode($3, 'hex')
	    AND p.store_id = $4::uuid AND p.state = 'present' AND p.file_name = $5 FOR UPDATE`, have.ID, have.Generation, have.SHA256, have.store, have.File)
	if err != nil {
		return fmt.Errorf("the catalog: %w", err)
	}
	if tag.RowsAffected() != 1 {
		return refuse("the catalog has %s not as it was a moment ago: ask again", have.File)
	}
	if _, err := locks.Take(ctx, `LOCK TABLE `+pgx.Identifier{c.schema, c.table}.Sanitize()+` IN ACCESS EXCLUSIVE MODE`); err != nil {
		return fmt.Errorf("the day: %w", err)
	}
	return nil
}

// takeOut drops the chunk, with every lock held, puts back what no file has and
// enters the state.
func (r *run) takeOut(ctx context.Context, tx pgx.Tx, locks *record.Locks, have *Result, c chunk, inFile map[uuid.UUID]fileRow, same int, stats *DropStats) error {
	if err := noDump(ctx, tx); err != nil {
		return err
	}
	late, ids, missing, err := r.lateIn(ctx, tx, inFile, same)
	stats.ErasedRows += int64(missing)
	if err != nil {
		return err
	}
	if err := r.test.dropStep(4, tx); err != nil {
		return err
	}
	if late.n > 0 {
		if _, err := tx.Exec(ctx, `CREATE TEMP TABLE ctx_archive_late ON COMMIT DROP AS SELECT t.* FROM context_call_archive t WHERE `+inRange+` AND t.id = ANY($3::uuid[])`, r.start, r.end, ids); err != nil {
			return fmt.Errorf("set the late rows aside: %w", err)
		}
	}
	if err := locks.Limit(ctx); err != nil {
		return err
	}
	dropped, err := collect[string](tx.Query(ctx, `SELECT drop_chunks('context_call_archive', newer_than => $1::timestamptz, older_than => $2::timestamptz)`, r.start, r.end))
	if err != nil {
		return fmt.Errorf("drop the chunk: %w", err)
	}
	if !slices.Equal(dropped, []string{c.name}) {
		return fmt.Errorf("the drop took %q, not the chunk of the day, %s", dropped, c.name)
	}
	if err := r.test.dropStep(5, tx); err != nil {
		return err
	}
	if err := r.putBack(ctx, tx, have, late); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE context_call_archive_cold SET state = 'cold', cold_at = statement_timestamp() WHERE id = $1::uuid`, have.ID); err != nil {
		return fmt.Errorf("the state: %w", err)
	}
	if _, err := tx.Exec(ctx, `UPDATE context_call_archive_copies SET checked_at = statement_timestamp() WHERE archive_id = $1::uuid AND generation = $2 AND store_id = $3::uuid`,
		have.ID, have.Generation, have.store); err != nil {
		return fmt.Errorf("the state of the file: %w", err)
	}
	return r.test.dropStep(6, tx)
}

// lateIn holds the rows of the table against the file once more, now that
// nobody can change them: those of the file, same of them, are there in the
// version that was compared, and every other row came late. missing are those
// of them that are gone.
func (r *run) lateIn(ctx context.Context, tx pgx.Tx, inFile map[uuid.UUID]fileRow, same int) (late lateRows, ids []uuid.UUID, missing int, err error) {
	found, err := tx.Query(ctx, `SELECT t.id, t.xmin, t.created_at FROM context_call_archive t WHERE `+inRange, r.start, r.end)
	if err != nil {
		return late, nil, 0, fmt.Errorf("the rows of the day: %w", err)
	}
	var id uuid.UUID
	var version uint32
	var at time.Time
	if _, err := pgx.ForEachRow(found, []any{&id, &version, &at}, func() error {
		f, known := inFile[id]
		switch {
		case !known:
			late.add(at)
			ids = append(ids, id)
		case !f.inTable || f.version != version:
			return fmt.Errorf("%w: row %s is not as it was compared", errChanged, id)
		default:
			same--
		}
		return nil
	}); err != nil {
		return late, nil, 0, fmt.Errorf("the rows of the day: %w", err)
	}
	if same != 0 {
		return late, nil, same, fmt.Errorf("%w: %d rows are gone", errChanged, same)
	}
	return late, ids, 0, nil
}

// putBack puts the late rows into the table again, where they make a new chunk,
// and enters them as the day's next part, which no file holds yet. That entry can
// be there since the day was packed (publish), and then has to be brought up to
// date or, when none of them is left, goes.
func (r *run) putBack(ctx context.Context, tx pgx.Tx, have *Result, late lateRows) error {
	if late.n == 0 {
		_, err := tx.Exec(ctx, `DELETE FROM context_call_archive_cold WHERE range_start = $1 AND range_end = $2 AND part = $3 AND state = 'packing' AND attempt IS NULL`, r.start, r.end, have.Part+1)
		return err
	}
	tag, err := tx.Exec(ctx, `INSERT INTO context_call_archive SELECT * FROM ctx_archive_late`)
	if err != nil {
		return fmt.Errorf("put the late rows back: %w", err)
	}
	if tag.RowsAffected() != late.n {
		return fmt.Errorf("%d of %d late rows were put back", tag.RowsAffected(), late.n)
	}
	if tag, err = tx.Exec(ctx, `INSERT INTO context_call_archive_cold AS c (id, range_start, range_end, part, state, rows, first_row, last_row) VALUES ($1::uuid, $2, $3, $4, 'packing', $5, $6, $7)
	  ON CONFLICT (range_start, range_end, part) DO UPDATE SET rows = excluded.rows, first_row = excluded.first_row, last_row = excluded.last_row WHERE c.state = 'packing' AND c.attempt IS NULL`,
		newID(), r.start, r.end, have.Part+1, late.n, late.first, late.last); err != nil {
		return fmt.Errorf("enter the late rows: %w", err)
	}
	if tag.RowsAffected() != 1 {
		return errors.New("the catalog has another part of the day already")
	}
	return nil
}

func collect[T any](found pgx.Rows, err error) ([]T, error) {
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(found, pgx.RowTo[T])
}

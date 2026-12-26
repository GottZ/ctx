package cold

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"runtime/debug"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/callarchive/arcfile"
	"github.com/GottZ/ctx/internal/callarchive/coldfile"
	"github.com/GottZ/ctx/internal/callarchive/record"
	"github.com/GottZ/ctx/internal/pgxdb"
	"github.com/GottZ/ctx/internal/provenance"
	"github.com/GottZ/ctx/internal/store"
)

// What rewriting a file takes, measured as packBase and perLine (TestApplyCost):
// packing's, and the window of the file that is read beside the encoder's; and
// for a large row up to 5.4 times its line. Whatever row the shipped container
// packs, it writes anew.
const (
	rewriteBase    = packBase + arcfile.MaxWindow
	rewritePerLine = 6
)

// target is a file as the catalog has it when Apply comes to it.
type target struct {
	ID, State        string
	Start, End       time.Time
	Part, Generation int
	Rows, FileBytes  int64
	SHA256           string
	Blocks           []uuid.UUID
	Store, Place     string // of the current generation's copy, this place's first
	File, Copy, Note string
	Waiting          int64 // orders, for it
}

const targetSQL = `SELECT c.id::text, c.state, c.range_start, c.range_end, c.part, c.generation, c.rows, c.file_bytes, encode(c.file_sha256, 'hex'), c.block_ids,
       coalesce(p.store_id::text, ''), coalesce(s.place, ''), coalesce(p.file_name, ''), coalesce(p.state, ''), coalesce(p.note, ''),
       (SELECT count(*) FROM context_call_archive_erasure_targets g WHERE g.archive_id = c.id AND g.applied_at IS NULL)
  FROM context_call_archive_cold c
  LEFT JOIN LATERAL (SELECT * FROM context_call_archive_copies x WHERE x.archive_id = c.id AND x.generation = c.generation ORDER BY x.store_id <> $2::uuid, x.created_at LIMIT 1) p ON true
  LEFT JOIN context_call_archive_stores s ON s.id = p.store_id
 WHERE c.id = $1::uuid`

// readRow is what a rewrite keeps of a row of the file, in the file's order.
type readRow struct {
	id   uuid.UUID
	line [sha256.Size]byte
	goes bool // an order takes it
}

// rewrite applies the orders that wait for one file to it.
type rewrite struct {
	*run
	lock   *runLock
	t      target
	orders *store.ArchiveOrders
	rows   []readRow
	hits   []int64 // per order, the rows it takes
	idx    *arcfile.Index
	atEnd  bool // the transaction has come to its COMMIT
}

// apply takes the file through its steps (package comment). A Refusal says why
// the file stays as it is, with its orders open.
func (w *rewrite) apply(ctx context.Context, res *AppliedFile) error {
	began := time.Now()
	if err := w.fit(); err != nil {
		return err
	}
	var err error
	if w.orders, err = store.OpenArchiveOrders(ctx, w.Pool, w.t.ID, w.t.Generation); err != nil {
		return err
	}
	if err := w.judge(ctx); err != nil {
		return err
	}
	if err := w.test.applyStep(1, nil); err != nil {
		return err
	}
	goes := 0
	for _, r := range w.rows {
		if r.goes {
			goes++
		}
	}
	res.VerifyMS = time.Since(began).Milliseconds()
	a := attempt{archive: w.t.ID, start: w.t.Start, part: w.t.Part, generation: w.t.Generation + 1}
	switch goes {
	case 0:
		err = w.settle(ctx, a, nil, res)
	case len(w.rows):
		err = w.settle(ctx, a, &arcfile.Index{}, res)
	default:
		a.id = newID()
		err = w.next(ctx, a, res)
	}
	if err != nil {
		return err
	}
	res.RowsRemoved = int64(goes)
	return w.test.applyStep(8, nil)
}

// fit refuses a file that cannot be read from here.
func (w *rewrite) fit() error {
	t := &w.t
	switch {
	case t.State != "packed" && t.State != "cold":
		return refuse("the catalog has it in the state %s: there is no file", t.State)
	case t.Store == "":
		return refuse("the catalog has no place for its generation %d", t.Generation)
	case t.Store != w.place.id:
		return refuse("%s is in another place (%s) than this instance's (%s)", t.File, t.Place, w.place.dir)
	case t.Copy == "replaced" || t.Copy == "removed":
		return refuse("the catalog has %s as %s", t.File, t.Copy)
	}
	return nil
}

// judge reads the file whole, holds it against the catalog and asks the orders
// about every row. A file that passes is present, whatever the catalog had
// noted of it: it can have come back.
func (w *rewrite) judge(ctx context.Context) error {
	w.hits = make([]int64, len(w.orders.List))
	idx, err := w.whole(ctx, w.t.File, func(row *arcfile.Row) error {
		id, err := uuid.Parse(row.ID())
		if err != nil {
			return err
		}
		taking := w.orders.Taking(coldfile.ArchiveRow(row))
		for _, i := range taking {
			w.hits[i]++
		}
		w.rows = append(w.rows, readRow{id: id, line: sha256.Sum256(row.Line()), goes: len(taking) > 0})
		return nil
	})
	var no *Refusal
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return w.unfit(ctx, "missing", err)
	case ctx.Err() != nil:
		return ctx.Err()
	case errors.As(err, &no):
		return err
	case err != nil && !errors.Is(err, arcfile.ErrDamaged) && !errors.Is(err, arcfile.ErrFormat):
		return fmt.Errorf("call archive: %s: %w", w.t.File, err)
	case err == nil && (idx.File.SHA256 != w.t.SHA256 || idx.File.Bytes != w.t.FileBytes || idx.Rows != w.t.Rows):
		err = fmt.Errorf("it is whole, and not the file that the catalog knows (%d rows, sha256 %s; the catalog has %d, %s)", idx.Rows, idx.File.SHA256, w.t.Rows, w.t.SHA256)
	case err == nil:
		err = checkDay(idx, w.header(w.t.Generation))
	}
	if err != nil {
		return w.unfit(ctx, "damaged", err)
	}
	// The orders were read for the blocks that the catalog has.
	if !slices.Equal(idx.BlockIDs, w.t.Blocks) {
		return refuse("the catalog has another list of blocks than %s: the orders for it cannot be told from that", w.t.File)
	}
	w.idx = idx
	return nil
}

// whole reads a file of the place. An error of the disk or of the memory, and
// not of what is on the disk, is a Refusal.
func (w *rewrite) whole(ctx context.Context, name string, visit func(*arcfile.Row) error) (*arcfile.Index, error) {
	f, err := w.place.Open(name)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
		return nil, refuse("%s: %v", w.place.dir, err)
	}
	defer func() { _ = f.Close() }()
	idx, err := arcfile.Read(f, arcfile.ReaderOptions{Memory: w.Memory}, func(row *arcfile.Row) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		return visit(row)
	})
	return idx, w.actionable(err)
}

func (w *rewrite) header(generation int) *arcfile.Archive {
	return &arcfile.Archive{ID: w.t.ID, RangeStart: &w.t.Start, RangeEnd: &w.t.End, Part: w.t.Part, Generation: generation}
}

// unfit enters in the catalog that the file is state, and refuses. One that
// an operator has taken away (offline) is not missing.
func (w *rewrite) unfit(ctx context.Context, state string, why error) error {
	if w.t.Copy == copyOffline && state == "missing" {
		return refuse("%s is offline (%s): bring it back to %s, and ask again", w.t.File, w.t.Note, w.place.dir)
	}
	slog.Warn("call archive: a file does not pass its check, its erasure orders stay open", "file", w.t.File, "state", state, "error", why)
	if _, err := w.Pool.Exec(ctx, `UPDATE context_call_archive_copies SET state = $4, note = $5, checked_at = statement_timestamp()
	  WHERE archive_id = $1::uuid AND generation = $2 AND store_id = $3::uuid AND state IN ('present', 'offline', 'damaged', 'missing')`, w.t.ID, w.t.Generation, w.t.Store, state, why.Error()); err != nil {
		return fmt.Errorf("call archive: the file %s is %s (%v), and the catalog could not be told: %w", w.t.File, state, why, err) //nolint:errorlint // the database's error is the one to act on
	}
	return refuse("%s is %s: %v", w.t.File, state, why)
}

// next writes the next generation without the rows that go, checks it and puts
// it into the catalog. Whatever ends it before that, its files go again.
func (w *rewrite) next(ctx context.Context, a attempt, res *AppliedFile) (err error) {
	if err := w.room(); err != nil {
		return err
	}
	if err := w.enter(ctx, a); err != nil {
		return err
	}
	settled := false
	defer func() {
		if settled {
			return
		}
		dctx, stop := context.WithTimeout(context.WithoutCancel(ctx), cleanupGrace)
		defer stop()
		derr := discardRewrite(dctx, w.Pool, w.place, a, w.t.Copy)
		if errors.Is(derr, errKept) { // err stands: a refusal is one of this file alone
			slog.Warn("call archive: a rewrite has not ended, and the old file is not there any more", "error", derr)
		} else if derr != nil {
			err = fmt.Errorf("%v; what the run left is still there, the next run removes it: %w", err, derr) //nolint:errorlint // the run is over, whatever err was
		}
	}()
	if err := w.test.applyStep(2, nil); err != nil {
		return err
	}
	began := time.Now()
	debug.FreeOSMemory() // what the first reading took
	written, err := w.write(ctx, a)
	if errors.Is(err, errOther) || errors.Is(err, arcfile.ErrFrames) || errors.Is(err, arcfile.ErrDamaged) || errors.Is(err, arcfile.ErrFormat) {
		return refuse("%s changed while it was written anew (%v): ask again", w.t.File, err)
	}
	if err != nil {
		return w.actionable(err)
	}
	if err := w.test.applyStep(3, nil); err != nil {
		return err
	}
	if err := errors.Join(w.place.Publish(a.tmp(), a.file()), w.place.Sync()); err != nil {
		return w.actionable(err)
	}
	res.WriteMS = time.Since(began).Milliseconds()
	if err := w.test.applyStep(4, nil); err != nil {
		return err
	}
	began = time.Now()
	debug.FreeOSMemory()
	idx, err := w.check(ctx, a, written)
	if err != nil && ctx.Err() != nil {
		return err
	}
	if err != nil {
		return refuse("the file just written to %s is not %s without the rows of its orders: %v", w.place.dir, w.t.File, err)
	}
	res.VerifyMS += time.Since(began).Milliseconds()
	if err := w.test.applyStep(5, nil); err != nil {
		return err
	}
	if err := errors.Join(write(w.place, a.tmpIndex(), idx.WriteFile), w.place.Publish(a.tmpIndex(), a.index()), w.place.Sync()); err != nil {
		return w.actionable(err)
	}
	if err := w.test.applyStep(6, nil); err != nil {
		return err
	}
	err = w.settle(ctx, a, idx, res)
	settled = err == nil
	return err
}

// room refuses when the directory cannot take the file a second time, which is
// the most the next generation takes, or when its longest line would take more
// memory than there is.
func (w *rewrite) room() error {
	free, known, err := w.place.Free()
	if err != nil {
		return refuse("%s: free space: %v", w.place.dir, err)
	}
	if known && free < uint64(max(w.t.FileBytes, 0)) {
		return refuse("%s has %d bytes free; the file takes %d, and that much has to be free beside it while it is written anew", w.place.dir, free, w.t.FileBytes)
	}
	need, have := rewriteBase+rewritePerLine*w.idx.File.LongestLine, packBase+perLine*w.Memory
	if w.Memory > 0 && have < need {
		return refuse("the container leaves %d MiB beside the server (its limit less GOMEMLIMIT); writing this file anew takes %d, by its longest line of %d bytes: give it more", have>>20, need>>20, w.idx.File.LongestLine)
	}
	return nil
}

// enter puts the attempt into the file's catalog row, where the next run finds
// it. The state stays, so a deletion goes on naming the file.
func (w *rewrite) enter(ctx context.Context, a attempt) error {
	tag, err := w.Pool.Exec(ctx, `UPDATE context_call_archive_cold SET attempt = $2::uuid WHERE id = $1::uuid AND generation = $3 AND attempt IS NULL AND state IN ('packed', 'cold')`, a.archive, a.id, w.t.Generation)
	if err != nil {
		return fmt.Errorf("call archive: enter the attempt: %w", err)
	}
	return stillMine(tag)
}

// errOther: the name does not have the file that was judged any more.
var errOther = errors.New("the file is not the one that was read a moment ago")

// write reads the file a second time and writes a.tmp() from it.
func (w *rewrite) write(ctx context.Context, a attempt) (to *arcfile.Index, err error) {
	f, err := w.place.Open(w.t.File)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	hit, at := make([]bool, len(w.idx.Frames)), 0
	for i, fr := range w.idx.Frames {
		for range fr.Rows {
			hit[i] = hit[i] || w.rows[at].goes
			at++
		}
	}
	now, n, left := time.Now(), 0, 0
	err = write(w.place, a.tmp(), func(out io.Writer) error {
		from, written, err := arcfile.Rewrite(out, f, arcfile.Header{CreatedAt: &now, CtxVersion: provenance.BuildVersion(), Migration: w.idx.Migration, Archive: w.header(a.generation)},
			arcfile.WriterOptions{Memory: w.Memory}, func(frame int) bool { return frame < len(hit) && !hit[frame] }, func(row *arcfile.Row) (bool, error) {
				if err := ctx.Err(); err != nil {
					return false, err
				}
				if n == len(w.rows) { // whatever else is another row in there, its checksum tells
					return false, errOther
				}
				goes := w.rows[n].goes
				if n++; !goes {
					left++
				}
				return !goes, nil
			}, func() any {
				return struct {
					Rows int `json:"rows"`
					// Erased went by an order since the generation before.
					Erased int `json:"rows_erased"`
				}{left, n - left}
			})
		if err != nil {
			return err
		}
		if from.File.SHA256 != w.t.SHA256 {
			return errOther
		}
		to = written
		return nil
	})
	return to, err
}

// check reads the new file back from the disk: it holds the rows that stay, in
// their order and byte for byte, none that an order takes, and no other.
func (w *rewrite) check(ctx context.Context, a attempt, written *arcfile.Index) (*arcfile.Index, error) {
	at := 0
	idx, err := w.whole(ctx, a.file(), func(row *arcfile.Row) error {
		for at < len(w.rows) && w.rows[at].goes {
			at++
		}
		switch {
		case at == len(w.rows):
			return fmt.Errorf("row %s is one too many", row.ID())
		case w.rows[at].line != sha256.Sum256(row.Line()):
			return fmt.Errorf("row %s stands where %s was, or has another line", row.ID(), w.rows[at].id)
		case coldfile.Deleted(w.orders, row):
			return fmt.Errorf("an order takes row %s", row.ID())
		}
		at++
		return nil
	})
	if err != nil {
		return nil, err
	}
	for ; at < len(w.rows); at++ {
		if !w.rows[at].goes {
			return nil, fmt.Errorf("row %s is missing", w.rows[at].id)
		}
	}
	if idx.File.SHA256 != written.File.SHA256 {
		return nil, fmt.Errorf("its sha256 is %s, not %s", idx.File.SHA256, written.File.SHA256)
	}
	return idx, checkDay(idx, w.header(a.generation))
}

// settle is the transaction that ends the work on a file: its orders are
// applied, and with idx the catalog has the next generation, a file or, with an
// index of no rows, none any more. It runs on the session of the run lock, and
// takes the erase lock before the catalog's row.
//
// While it waits for the erase lock, deletions queue behind it. So it steps aside
// and asks again as publish does, for as long as the work on the file took.
func (w *rewrite) settle(ctx context.Context, a attempt, idx *arcfile.Index, res *AppliedFile) error {
	for until := time.Now().Add(time.Duration(res.VerifyMS+res.WriteMS) * time.Millisecond); ; {
		var held time.Time
		w.atEnd = false
		err := w.lock.session(func(conn *pgxpool.Conn) error {
			return pgxdb.Write(ctx, conn, pgxdb.At("call archive: apply"), func(tx pgx.Tx) error {
				locks := record.NewLocks(tx)
				if _, err := locks.Take(ctx, record.EraseLockSQL); err != nil {
					return fmt.Errorf("the erase lock: %w", err)
				}
				held = time.Now()
				return w.enterResult(ctx, tx, locks, a, idx, res)
			})
		})
		if !held.IsZero() {
			res.LockMS = time.Since(held).Milliseconds()
		}
		var no *Refusal
		switch {
		case err == nil:
			return nil
		case errors.As(err, &no), errors.Is(err, errSuperseded):
			return err
		case !record.Waited(err):
			return w.unlessSettled(ctx, a, err)
		case time.Now().After(until):
			return busy("a deletion or a report has been holding the archive for longer than the work on the file took (%v); ask again when it is done", err)
		}
	}
}

// unlessSettled is err, unless the transaction went through and only the answer
// to its COMMIT was lost. A COMMIT under way holds the row until it has ended.
// The lock is one that no deletion waits for. That the orders are applied can be
// the work of another run, once this one has lost its lock; a new file is this
// one's by its name.
func (w *rewrite) unlessSettled(ctx context.Context, a attempt, err error) error {
	err = fmt.Errorf("call archive: apply the orders of %s: %w", w.t.File, withCause(ctx, err))
	if !w.atEnd {
		return err
	}
	sctx, end := context.WithTimeout(context.WithoutCancel(ctx), cleanupGrace)
	defer end()
	var settled bool
	if serr := pgxdb.Write(sctx, w.Pool, pgxdb.At("call archive: is it applied"), func(tx pgx.Tx) error {
		if _, err := tx.Exec(sctx, `SELECT 1 FROM context_call_archive_cold WHERE id = $1::uuid FOR NO KEY UPDATE`, w.t.ID); err != nil {
			return err
		}
		return tx.QueryRow(sctx, `SELECT CASE WHEN $3 <> '' THEN EXISTS (SELECT 1 FROM context_call_archive_copies WHERE archive_id = $1::uuid AND file_name = $4)
		  ELSE cardinality($2::uuid[]) > 0 AND NOT EXISTS (SELECT 1 FROM context_call_archive_erasure_targets WHERE archive_id = $1::uuid AND erasure_id = ANY($2::uuid[]) AND applied_at IS NULL) END`,
			w.t.ID, w.orderIDs(), a.id, a.file()).Scan(&settled)
	}); serr != nil || !settled {
		return err
	}
	return nil
}

func (w *rewrite) orderIDs() []string {
	ids := []string{}
	for _, o := range w.orders.List {
		ids = append(ids, o.ID)
	}
	return ids
}

// enterResult writes what settle settles, under the erase lock.
func (w *rewrite) enterResult(ctx context.Context, tx pgx.Tx, locks *record.Locks, a attempt, idx *arcfile.Index, res *AppliedFile) error {
	tag, err := locks.Take(ctx, `SELECT 1 FROM context_call_archive_cold c JOIN context_call_archive_copies p ON p.archive_id = c.id AND p.generation = c.generation
	  WHERE c.id = $1::uuid AND c.state = $2 AND c.attempt IS NOT DISTINCT FROM NULLIF($3, '')::uuid AND c.generation = $4 AND c.file_sha256 = decode($5, 'hex')
	    AND p.store_id = $6::uuid AND p.state = $7 AND p.file_name = $8 FOR UPDATE`, w.t.ID, w.t.State, a.id, w.t.Generation, w.t.SHA256, w.t.Store, w.t.Copy, w.t.File)
	if err != nil {
		return fmt.Errorf("the catalog: %w", err)
	}
	if tag.RowsAffected() != 1 {
		return refuse("the catalog has %s not as it was a moment ago: ask again", w.t.File)
	}
	if err := w.test.applyStep(inSettle, tx); err != nil {
		return err
	}
	generation, everything := w.t.Generation, idx != nil && idx.Rows == 0
	res.State = w.t.State
	switch {
	case everything:
		// The form without a file is a generation too: from it on the orders are applied.
		generation, res.State = a.generation, "empty"
		if _, err := tx.Exec(ctx, `UPDATE context_call_archive_cold SET state = 'empty', generation = $2, ended_at = statement_timestamp(),
		   file_sha256 = sha256(''), file_bytes = 0, plain_bytes = 0, rows = 0, first_row = NULL, last_row = NULL,
		   scopes = '{}', tenants = '{}', pipelines = '{}', sensitivities = '{}', api_keys = '{}', consumers = '{}', block_ids = '{}',
		   rows_without_scope = 0, rows_without_tenant = 0, rows_without_pipeline = 0, rows_without_sensitivity = 0,
		   rows_without_block_ids = 0, rows_without_log = 0, rows_without_caller = 0 WHERE id = $1::uuid`, w.t.ID, generation); err != nil {
			return fmt.Errorf("the empty file: %w", err)
		}
		res.File, res.SHA256, res.FileBytes = "", "", 0
	case idx != nil:
		generation = a.generation
		if err := setIndex(ctx, tx, a, idx, `, generation = generation + 1, attempt = NULL WHERE id = $1::uuid AND attempt = $2::uuid`); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO context_call_archive_copies (archive_id, generation, store_id, file_name, file_bytes, file_sha256, state, checked_at)
		  SELECT id, generation, $2::uuid, $3, file_bytes, file_sha256, 'present', statement_timestamp() FROM context_call_archive_cold WHERE id = $1::uuid`, w.t.ID, w.place.id, a.file()); err != nil {
			return fmt.Errorf("the copy: %w", err)
		}
		res.File, res.SHA256, res.FileBytes = a.file(), idx.File.SHA256, idx.File.Bytes
	}
	res.Generation = generation
	if idx != nil {
		// Every copy of the generations before is still to go, wherever it is. The
		// one that was read is there, even if the catalog had missed it.
		if _, err := tx.Exec(ctx, `UPDATE context_call_archive_copies SET state = 'replaced' WHERE archive_id = $1::uuid AND generation < $2
		    AND (state IN ('present', 'offline', 'damaged') OR generation = $3 AND store_id = $4::uuid)`, w.t.ID, generation, w.t.Generation, w.t.Store); err != nil {
			return fmt.Errorf("the generation before: %w", err)
		}
	} else if _, err := tx.Exec(ctx, `UPDATE context_call_archive_copies SET state = 'present', note = CASE WHEN state = 'present' THEN note END, checked_at = statement_timestamp()
	  WHERE archive_id = $1::uuid AND generation = $2 AND store_id = $3::uuid`, w.t.ID, generation, w.t.Store); err != nil {
		return fmt.Errorf("the state of the file: %w", err)
	}
	// Exactly the orders that every row was held against. One that came since stays
	// open, except for a file that has no row left for it.
	tag, err = tx.Exec(ctx, `UPDATE context_call_archive_erasure_targets g SET applied_at = statement_timestamp(), applied_generation = $2, rows_removed = u.removed
	  FROM unnest($3::uuid[], $4::bigint[]) AS u(id, removed) WHERE g.archive_id = $1::uuid AND g.erasure_id = u.id AND g.applied_at IS NULL`, w.t.ID, generation, w.orderIDs(), w.hits)
	if err != nil {
		return fmt.Errorf("the orders: %w", err)
	}
	if tag.RowsAffected() != int64(len(w.orders.List)) {
		return fmt.Errorf("%d of %d orders are still open for the file", tag.RowsAffected(), len(w.orders.List))
	}
	res.OrdersApplied = tag.RowsAffected()
	if everything {
		if tag, err = tx.Exec(ctx, `UPDATE context_call_archive_erasure_targets SET applied_at = statement_timestamp(), applied_generation = $2, rows_removed = 0 WHERE archive_id = $1::uuid AND applied_at IS NULL`, w.t.ID, generation); err != nil {
			return fmt.Errorf("the orders: %w", err)
		}
		res.OrdersApplied += tag.RowsAffected()
	}
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM context_call_archive_erasure_targets WHERE archive_id = $1::uuid AND applied_at IS NULL`, w.t.ID).Scan(&res.OrdersOpen); err != nil {
		return fmt.Errorf("the orders: %w", err)
	}
	w.atEnd = true
	return w.test.applyStep(7, tx)
}

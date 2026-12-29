package cold

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/callarchive/arcfile"
	"github.com/GottZ/ctx/internal/pgxdb"
)

// ApplyRequest says to which files the erasure orders are applied: one by the id
// of its archive, those of a UTC day, or, with neither, every one that an order
// waits for.
type ApplyRequest struct {
	Archive string     `json:"archive,omitempty"`
	Day     *time.Time `json:"day,omitempty"`
}

// Applied is what a run did, file by file, the oldest day first.
type Applied struct {
	Files []AppliedFile `json:"files"`
}

// AppliedFile is one of them, as the catalog has it after the run.
type AppliedFile struct {
	ID         string    `json:"id"`
	RangeStart time.Time `json:"range_start"`
	RangeEnd   time.Time `json:"range_end"`
	Part       int       `json:"part"`
	State      string    `json:"state"`
	Generation int       `json:"generation"`
	// File is "" when no row is left (state empty).
	File      string `json:"file"`
	SHA256    string `json:"sha256"`
	FileBytes int64  `json:"file_bytes"`
	// RowsBefore were in the file; RowsRemoved of them went.
	RowsBefore  int64 `json:"rows_before"`
	RowsRemoved int64 `json:"rows_removed"`
	// OrdersOpen wait for the file still: all of them when it was refused, else
	// those that came while it was written. When no row is left, those are applied
	// with the others.
	OrdersApplied int64 `json:"orders_applied"`
	OrdersOpen    int64 `json:"orders_open"`
	// Replaced is the file of the generation before, when there is a new one, or a
	// file of an earlier run that is still to go. A copy of it in a backup still has
	// the rows.
	Replaced *ReplacedFile `json:"replaced,omitempty"`
	// Refused says why the file is as it was, with its orders open.
	Refused string `json:"refused,omitempty"`
	// The time to read and check files, to write the new one, and how long the
	// transaction held the erase lock.
	VerifyMS int64 `json:"verify_ms"`
	WriteMS  int64 `json:"write_ms"`
	LockMS   int64 `json:"lock_ms"`
	TookMS   int64 `json:"took_ms"`
}

// ReplacedFile is a file that no row of the catalog's current ones is read from.
type ReplacedFile struct {
	Generation int    `json:"generation"`
	File       string `json:"file"`
	SHA256     string `json:"sha256"`
	// Removed: it is gone. If not, the next run or ctxd removes it.
	Removed bool `json:"removed"`
}

// applyListSQL finds the files that are asked for. One that no order waits for is
// named only when it was asked for by itself.
const applyListSQL = `SELECT c.id::text FROM context_call_archive_cold c
 WHERE c.state <> 'packing' AND CASE WHEN $1 <> '' THEN c.id = NULLIF($1, '')::uuid WHEN $2::timestamptz IS NOT NULL THEN c.range_start = $2
       ELSE c.state IN ('packed', 'cold') AND EXISTS (SELECT 1 FROM context_call_archive_erasure_targets g WHERE g.archive_id = c.id AND g.applied_at IS NULL) END
 ORDER BY c.range_start, c.range_end, c.part`

// Apply takes the rows that open erasure orders name out of the files that q
// asks for (package comment). A file that has to stay as it is, because it is
// missing or damaged for one, is Refused in the answer, and the others go on. A
// Refusal is one of the whole run. After any other error the files before it are
// done, and each of the rest is as it was or done: the catalog says which.
func Apply(ctx context.Context, o Options, q ApplyRequest) (*Applied, error) {
	ctx, lock, err := takeRunLock(ctx, o.Pool)
	if err != nil {
		return nil, err
	}
	defer lock.release()
	ids, err := collect[string](o.Pool.Query(ctx, applyListSQL, q.Archive, q.Day))
	if err != nil {
		return nil, fmt.Errorf("call archive: the files with open orders: %w", err)
	}
	left, err := stoppedAttempts(ctx, o.Pool)
	if err != nil {
		return nil, err
	}
	switch {
	case len(ids) == 0 && (q.Archive != "" || q.Day != nil):
		return nil, refuse("the catalog has no such file")
	case len(ids) == 0 && !left:
		return &Applied{Files: []AppliedFile{}}, nil
	case o.Memory < 0:
		return nil, refuse("the container leaves less memory beside the server (its limit less GOMEMLIMIT) than reading a file takes: give it more")
	}
	r := &run{Options: o}
	defer r.close()
	if err := r.open(ctx); err != nil {
		return nil, err
	}
	if len(ids) == 0 && r.leftover != nil {
		return nil, refuse("%v", r.leftover)
	}
	done := &Applied{Files: make([]AppliedFile, 0, len(ids))}
	for _, id := range ids {
		f, err := r.applyTo(ctx, lock, id)
		if err != nil {
			return nil, withCause(ctx, err)
		}
		done.Files = append(done.Files, *f)
	}
	return done, nil
}

// target reads the file id as the catalog has it.
func (r *run) target(ctx context.Context, id string) (t target, err error) {
	found, err := r.Pool.Query(ctx, targetSQL, id, r.place.id)
	if err == nil {
		t, err = pgx.CollectExactlyOneRow(found, pgx.RowToStructByPos[target])
	}
	if err != nil {
		return t, fmt.Errorf("call archive: the file %s: %w", id, err)
	}
	t.Start, t.End = t.Start.UTC(), t.End.UTC()
	return t, nil
}

// applyTo applies the open orders of the file id.
func (r *run) applyTo(ctx context.Context, lock *runLock, id string) (*AppliedFile, error) {
	began := time.Now()
	t, err := r.target(ctx, id)
	if err != nil {
		return nil, err
	}
	res := &AppliedFile{ID: t.ID, RangeStart: t.Start, RangeEnd: t.End, Part: t.Part, State: t.State, Generation: t.Generation, File: t.File, SHA256: t.SHA256, FileBytes: t.FileBytes,
		RowsBefore: t.Rows, OrdersOpen: t.Waiting}
	// Without an order there is one thing to do: a file that was offline, missing or
	// damaged, and was asked for by name, can be back.
	if t.Waiting == 0 && (t.Copy == copyPresent || t.State != "packed" && t.State != "cold") {
		res.Replaced, err = r.stillThere(ctx, id)
		return res, err
	}
	before := *res
	err = (&rewrite{run: r, lock: lock, t: t}).apply(ctx, res)
	var no *Refusal
	if errors.As(err, &no) {
		slog.Warn("call archive: erasure orders were not applied", "file", t.File, "orders", t.Waiting, "reason", no.Reason)
		*res = before
		res.Refused, res.TookMS = no.Reason, time.Since(began).Milliseconds()
		return res, nil
	}
	if err != nil {
		return nil, err
	}
	if res.Generation != t.Generation {
		res.Replaced = &ReplacedFile{Generation: t.Generation, File: t.File, SHA256: t.SHA256, Removed: true}
		if err := removeReplaced(ctx, r.Pool, r.place); err != nil {
			slog.Warn("call archive: a file that was replaced is still there, the next run removes it", "error", err)
		}
		// The error can be another file's, and an older one of this can have stayed.
		// The work is done, so a lost connection does not make it an error.
		if old, err := r.stillThere(ctx, id); err != nil {
			res.Replaced.Removed = false
		} else if old != nil {
			res.Replaced = old
		}
	}
	res.TookMS = time.Since(began).Milliseconds()
	slog.Info("call archive: erasure orders applied", "day", t.Start.Format(time.DateOnly), "file", res.File, "rows_removed", res.RowsRemoved, "orders", res.OrdersApplied, "orders_open", res.OrdersOpen, "ms", res.TookMS)
	return res, nil
}

// stillThere is the latest file of the archive id that was replaced and is still to
// go from this place; nil: none is.
func (r *run) stillThere(ctx context.Context, id string) (*ReplacedFile, error) {
	var f ReplacedFile
	err := r.Pool.QueryRow(ctx, `SELECT generation, file_name, encode(file_sha256, 'hex') FROM context_call_archive_copies
	  WHERE archive_id = $1::uuid AND store_id = $2::uuid AND state = 'replaced' ORDER BY generation DESC LIMIT 1`, id, r.place.id).Scan(&f.Generation, &f.File, &f.SHA256)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("call archive: the replaced files: %w", err)
	}
	return &f, nil
}

// clearRewrites takes back what rewrites that were stopped left in p, and ends
// those that were stopped behind their COMMIT. The run lock is held. The session
// of a dead run had it until its last transaction was over, so none is under way.
func clearRewrites(ctx context.Context, pool *pgxpool.Pool, p *place) error {
	found, err := pool.Query(ctx, `SELECT c.id::text, c.attempt::text, c.range_start, c.part, c.generation + 1, EXISTS (SELECT 1 FROM context_call_archive_copies x WHERE x.archive_id = c.id AND x.generation = c.generation AND x.store_id = $1::uuid)
	   FROM context_call_archive_cold c WHERE c.state <> 'packing' AND c.attempt IS NOT NULL ORDER BY c.range_start, c.part`, p.id)
	if err != nil {
		return fmt.Errorf("call archive: stopped rewrites: %w", err)
	}
	type left struct {
		attempt
		here bool
	}
	stopped, err := pgx.CollectRows(found, func(row pgx.CollectableRow) (l left, err error) {
		err = row.Scan(&l.archive, &l.id, &l.start, &l.part, &l.generation, &l.here)
		return l, err
	})
	if err != nil {
		return fmt.Errorf("call archive: stopped rewrites: %w", err)
	}
	for _, a := range stopped {
		if !a.here {
			slog.Warn("call archive: a rewrite stopped in a place that is retired; remove these files there, if they exist, and then attempt from its row in context_call_archive_cold", "files", a.names(), "id", a.archive)
			continue
		}
		e := discardRewrite(ctx, pool, p, a.attempt, "")
		if err = errors.Join(err, e); e == nil {
			slog.Info("call archive: a stopped rewrite was cleared", "day", a.start.UTC().Format(time.DateOnly), "attempt", a.id)
		}
	}
	return errors.Join(err, removeReplaced(ctx, pool, p))
}

// discardRewrite takes back what a, which writes the next generation of a
// published file, left: its files, then its id in the catalog. If the catalog has
// a's file, a has published it, and nothing is touched. A COMMIT of a that is
// under way holds the row, so the look at it comes behind that; no deletion waits
// for the row's lock, nor for the directory.
//
// The id alone does not say it: another run can have cleared a while a went on, and
// what a wrote since is then still to go. Nor does the catalog say it for certain.
// One that was restored from a dump, taken while a was at work, has a as open and
// the generation before as current; but a's file was published, and that one is
// gone. So of an attempt that was found in the catalog, and is not the caller's
// own, the files go only beside the file that the catalog has as current; was is ""
// then. The caller of its own has read that one a moment ago, when the catalog had it
// as was: only a finished new file has to look for it (errKept), and an operator who
// entered it as offline since has it. One that was offline before had come back, and
// nobody has put it away again.
func discardRewrite(ctx context.Context, pool *pgxpool.Pool, d disk, a attempt, was string) error {
	var published bool
	var current string // "": it is none of a file any more
	var offline bool
	var valid fileSum
	err := pgxdb.Write(ctx, pool, pgxdb.At("call archive: a stopped rewrite"), func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT 1 FROM context_call_archive_cold WHERE id = $1::uuid FOR NO KEY UPDATE`, a.archive); err != nil {
			return err
		}
		return tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM context_call_archive_copies x WHERE x.archive_id = c.id AND x.file_name = $2), coalesce(p.file_name, ''), coalesce(p.state = 'offline', false), c.file_bytes, c.file_sha256
		  FROM context_call_archive_cold c LEFT JOIN LATERAL (SELECT x.file_name, x.state FROM context_call_archive_copies x WHERE x.archive_id = c.id AND x.generation = c.generation ORDER BY x.state <> 'present', x.created_at LIMIT 1) p ON true
		 WHERE c.id = $1::uuid`, a.archive, a.file()).Scan(&published, &current, &offline, &valid.bytes, &valid.sha256)
	})
	switch {
	case err != nil || published:
	case was == "":
		err = beside(ctx, d, a.file(), current, valid)
	case !offline || was == copyOffline:
		if _, its := d.Stat(a.file()); !errors.Is(its, fs.ErrNotExist) {
			// This run has read it whole; its content is not asked for again.
			if gone := beside(ctx, d, a.file(), current, fileSum{bytes: valid.bytes}); gone != nil {
				err = fmt.Errorf("%w: %w", errKept, gone)
			}
		}
	}
	if err == nil && !published {
		for _, name := range a.names() {
			err = errors.Join(err, d.Remove(name))
		}
		if err = errors.Join(err, d.Sync()); err == nil {
			_, err = pool.Exec(ctx, `UPDATE context_call_archive_cold SET attempt = NULL WHERE id = $1::uuid AND attempt = $2::uuid`, a.archive, a.id)
		}
	}
	if err != nil {
		return fmt.Errorf("call archive: discard rewrite %s: %w", a.id, err)
	}
	return nil
}

// errKept: a run leaves its own new file, because the old one is not there any more
// as it was read.
var errKept = errors.New("the new file of the rewrite stays")

// fileSum is what the catalog knows of the content of a file; without sha256 its
// size is all that is asked.
type fileSum struct {
	bytes  int64
	sha256 []byte
}

// beside refuses to let name go when the file current, which the catalog has as
// the valid one, is not there, byte for byte: name can be all that is left of the
// rows. current is "" when the catalog has none.
func beside(ctx context.Context, d disk, name, current string, want fileSum) error {
	if current == "" {
		return nil
	}
	if err := want.of(ctx, d, current); err != nil {
		return fmt.Errorf("%s, which the catalog has as the valid file, is not there as it should be, so %s stays: was the database restored from a dump? (%w)", current, name, err)
	}
	return nil
}

// errNotIt: the file was read, and it is not the one of the catalog.
var errNotIt = errors.New("its content is another")

// of holds the file name against want: fs.ErrNotExist when it is not there, errNotIt when
// it is another one, and any other error when the disk did not give it.
func (want fileSum) of(ctx context.Context, d disk, name string) error {
	st, err := d.Stat(name)
	if err != nil {
		return err
	}
	if st.Size() != want.bytes {
		return fmt.Errorf("%w: it has %d bytes, not %d", errNotIt, st.Size(), want.bytes)
	}
	if want.sha256 == nil {
		return nil
	}
	f, err := d.Open(name)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	for { // piece by piece: a run that is told to stop does not read it to its end
		if _, err := io.CopyN(h, f, 1<<20); errors.Is(err, io.EOF) {
			break
		} else if err = errors.Join(err, ctx.Err()); err != nil {
			return err
		}
	}
	if !bytes.Equal(h.Sum(nil), want.sha256) {
		return fmt.Errorf("%w: its SHA-256 is %x, not %x", errNotIt, h.Sum(nil), want.sha256)
	}
	return nil
}

// removeReplaced removes the files of p that a later generation has replaced,
// with their indexes. Only a name that the catalog has as replaced, below the
// generation that is current, is touched, and only beside that one; an operator
// can have put that away since (offline).
func removeReplaced(ctx context.Context, pool *pgxpool.Pool, p *place) error {
	type old struct {
		Name, Current string
		Bytes         int64
		SHA256        []byte
	}
	found, err := pool.Query(ctx, `SELECT p.file_name, CASE WHEN v.state = 'offline' THEN '' ELSE coalesce(v.file_name, '') END, c.file_bytes, c.file_sha256
	  FROM context_call_archive_copies p JOIN context_call_archive_cold c ON c.id = p.archive_id
	  LEFT JOIN LATERAL (SELECT x.state, x.file_name FROM context_call_archive_copies x WHERE x.archive_id = c.id AND x.generation = c.generation ORDER BY x.state <> 'present', x.created_at LIMIT 1) v ON true
	 WHERE p.state = 'replaced' AND p.store_id = $1::uuid AND p.generation < c.generation ORDER BY 1`, p.id)
	if err != nil {
		return fmt.Errorf("call archive: the replaced files: %w", err)
	}
	files, err := pgx.CollectRows(found, pgx.RowToStructByPos[old])
	if err != nil {
		return fmt.Errorf("call archive: the replaced files: %w", err)
	}
	for _, f := range files {
		e := beside(ctx, p, f.Name, f.Current, fileSum{f.Bytes, f.SHA256})
		if e == nil {
			e = errors.Join(p.Remove(f.Name), p.Remove(indexName(f.Name)), p.Sync())
		}
		if e == nil {
			_, e = pool.Exec(ctx, `UPDATE context_call_archive_copies SET state = 'removed', removed_at = statement_timestamp() WHERE store_id = $1::uuid AND file_name = $2 AND state = 'replaced'`, p.id, f.Name)
		}
		if e != nil {
			err = errors.Join(err, fmt.Errorf("call archive: remove %s: %w", f.Name, e))
		}
	}
	return err
}

// indexName is the name of the index beside the file name.
func indexName(name string) string {
	return name[:max(len(name)-len(arcfile.Suffix), 0)] + arcfile.IndexSuffix
}

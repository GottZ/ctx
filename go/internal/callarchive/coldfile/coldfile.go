// Package coldfile reads the cold days of the call archive (issue #698): days
// that are in no table any more and in a .ctxarc file alone
// (internal/callarchive/cold takes them there). It says which there are (List),
// reads one whole and checks it (Dir.Read), and says which of its rows are
// deleted (Deleted, by the orders of internal/store). It writes nothing.
//
// # Which copy counts
//
// A row of a day is in the table until the day's file is cold in the catalog,
// and from then on in the file. The transaction that takes the day out of the
// table changes both at once and holds the erase lock for it, so a transaction
// that begins with Share sees the day either in the table or cold, and
// everything it reads belongs to the same of the two. A packed day is in both;
// the table counts, and List does not name its file. Rows that came after the
// file of their day was read stay in the table when the day turns cold.
//
// A packed day of which the table has no row is neither: either every row was
// deleted, or the table lost the day in a way the catalog was not told of (a
// database restored from a dump has the catalog and not the rows, backup.sh).
// List names its file as Lost, and a reader says so if it holds a row that no
// order names. It does not show the row: rows can be deleted without an order
// (by hand, by a purge that finds them by a block that is gone), and a day that
// is left to the table is not brought back from its file.
//
// Nobody reads a file under the lock: a directory that hangs would keep every
// drop from its turn, and the deletions that queue behind one.
//
// Source: https://github.com/GottZ/ctx
package coldfile

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/GottZ/ctx/internal/callarchive/arcfile"
)

// Share takes the call archive's erase lock, shared, for the length of tx, as
// every deletion does (internal/store, call_archive_erasure.go);
// record.EraseLockSQL is the exclusive side. It has to be the first statement: it
// names the isolation level, because under another one than READ COMMITTED (a
// default a role or a database can have) tx would see the archive as it was
// before it waited for the lock.
func Share(ctx context.Context, tx pgx.Tx) error {
	if _, err := tx.Exec(ctx, `SET TRANSACTION ISOLATION LEVEL READ COMMITTED`); err != nil {
		return fmt.Errorf("the erase lock: %w", err)
	}
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock_shared(hashtext('ctx:archive-erase'), 0)`); err != nil {
		return fmt.Errorf("the erase lock: %w", err)
	}
	return nil
}

// File is a cold file as the catalog has it.
type File struct {
	ID         string
	Start, End time.Time // the range, which is one UTC day; End is not in it
	Part       int
	Generation int
	Rows       int64
	Bytes      int64
	SHA256     string
	// Name is the name in its directory, "" when the catalog has no copy of it;
	// State and Note are what the catalog says about that copy.
	Name, State, Note string
	// Lost: the day is packed, and the table has no row of it (package comment).
	Lost bool
}

// ErrLost is what is wrong with a day whose file is Lost and has rows.
var ErrLost = errors.New("the catalog has the day as packed, so its rows should be in the table, and the table has none of them (after a restore from a dump, for one); show -file reads the file")

// Day is the name of the file's day.
func (f *File) Day() string { return f.Start.UTC().Format(time.DateOnly) }

// Filter narrows List to files that can hold rows of a reader's window.
type Filter struct {
	Since, Until time.Time // zero: no edge
	Pipelines    []string  // empty: all
	// Scopes and TenantID are filters that every scope of a row has to pass.
	Scopes   []string
	TenantID string
}

// ErrNoRight reports a role that may read the table and not the catalog.
var ErrNoRight = errors.New("the role may not read the catalog of the archive's files, so it cannot say which days are in a file alone: GRANT SELECT ON context_call_archive_cold, context_call_archive_copies, context_call_archive_erasures, context_call_archive_erasure_targets")

// catalogSQL: "" where no file was ever entered, which can be told without a
// right to the catalog; a database before migration 216 has none.
const catalogSQL = `SELECT CASE WHEN c.t IS NULL OR pg_relation_size(c.t) = 0 THEN ''
  WHEN has_table_privilege(c.t, 'SELECT') AND has_table_privilege('context_call_archive_copies', 'SELECT')
   AND has_table_privilege('context_call_archive_erasures', 'SELECT') AND has_table_privilege('context_call_archive_erasure_targets', 'SELECT') THEN 'read'
  ELSE 'no right' END FROM (SELECT to_regclass('context_call_archive_cold') AS t) c`

// The copy that is present comes first; the name is the same in every place. A
// packed day without rows whose file was removed on purpose is no loss.
const listSQL = `SELECT c.id::text, c.range_start, c.range_end, c.part, c.generation, c.rows, c.file_bytes, encode(c.file_sha256, 'hex'),
       coalesce(p.file_name, ''), coalesce(p.state, ''), coalesce(p.note, ''), c.state = 'packed'
  FROM context_call_archive_cold c LEFT JOIN LATERAL (
       SELECT p.file_name, p.state, p.note FROM context_call_archive_copies p WHERE p.archive_id = c.id AND p.generation = c.generation
        ORDER BY p.state = 'present' DESC, p.store_id LIMIT 1) p ON true
 WHERE (c.state = 'cold' OR c.state = 'packed' AND c.rows > 0 AND p.state IS DISTINCT FROM 'removed'
        AND NOT EXISTS (SELECT 1 FROM context_call_archive t WHERE t.created_at >= c.range_start AND t.created_at < c.range_end))`

// List names the cold files that can hold rows f selects, and those that are
// Lost, oldest day first. tx has to hold the erase lock (Share).
func List(ctx context.Context, tx pgx.Tx, f Filter) ([]File, error) {
	var catalog string
	if err := tx.QueryRow(ctx, catalogSQL).Scan(&catalog); err != nil {
		return nil, fmt.Errorf("call archive: the catalog of the files: %w", err)
	}
	switch catalog {
	case "":
		return nil, nil
	case "no right":
		return nil, fmt.Errorf("call archive: %w", ErrNoRight)
	}
	q, args := listSQL, []any(nil)
	and := func(clause string, arg any) {
		args = append(args, arg)
		q += fmt.Sprintf(" AND "+clause, len(args))
	}
	if !f.Since.IsZero() {
		and("c.range_end > $%d", f.Since)
	}
	if !f.Until.IsZero() {
		and("c.range_start < $%d", f.Until)
	}
	// The index of a file says which rows it cannot have.
	if len(f.Pipelines) > 0 {
		and("(c.pipelines ?| $%d::text[] OR c.rows_without_pipeline > 0)", f.Pipelines)
	}
	if len(f.Scopes) > 0 {
		and("(c.scopes ?| $%d::text[] OR c.rows_without_scope > 0)", f.Scopes)
	}
	if f.TenantID != "" {
		and("(c.scopes ?| ARRAY(SELECT ts.scope::text FROM context_tenant_scopes ts WHERE ts.tenant_id = $%d::uuid) OR c.rows_without_scope > 0)", f.TenantID)
	}
	rows, err := tx.Query(ctx, q+" ORDER BY c.range_start, c.part, c.id", args...)
	if err != nil {
		return nil, fmt.Errorf("call archive: the cold files: %w", err)
	}
	files, err := pgx.CollectRows(rows, pgx.RowToStructByPos[File])
	if err != nil {
		return nil, fmt.Errorf("call archive: the cold files: %w", err)
	}
	return files, nil
}

// Owners is the tenant that owns each scope the rows of files name, now, for
// those that have one.
func Owners(ctx context.Context, tx pgx.Tx, files []File) (map[string]string, error) {
	owner := map[string]string{}
	if len(files) == 0 {
		return owner, nil
	}
	ids := make([]string, len(files))
	for i := range files {
		ids[i] = files[i].ID
	}
	rows, err := tx.Query(ctx, `SELECT ts.scope, ts.tenant_id::text FROM context_tenant_scopes ts WHERE ts.scope IN (
	  SELECT jsonb_object_keys(c.scopes) FROM context_call_archive_cold c WHERE c.id = ANY($1::uuid[]))`, ids)
	if err != nil {
		return nil, fmt.Errorf("call archive: the owners of the scopes in the cold files: %w", err)
	}
	var scope, tenant string
	if _, err := pgx.ForEachRow(rows, []any{&scope, &tenant}, func() error { owner[scope] = tenant; return nil }); err != nil {
		return nil, fmt.Errorf("call archive: the owners of the scopes in the cold files: %w", err)
	}
	return owner, nil
}

// Unreadable is a cold file that cannot be read: its rows are in the archive,
// and whoever reads the archive lacks them.
type Unreadable struct {
	File File
	Err  error
}

func (u *Unreadable) Error() string {
	return fmt.Sprintf("%s (%d rows in %s): %v", u.File.Day(), u.File.Rows, u.File.Name, u.Err)
}

func (u *Unreadable) Unwrap() error { return u.Err }

// Dir is a directory with files of the archive: archive.cold_dir, or a copy
// somebody made of it. The catalog's checksum says whether a file is the right
// one, so the directory does not have to be a place the catalog knows.
type Dir string

// Whole is a file that was read whole and is the catalog's. Index has its
// frames, for arcfile.ReadFrames, and nothing of its rows.
type Whole struct {
	File
	Index *arcfile.Index

	dir  Dir
	stat fs.FileInfo
}

func (d Dir) open(f *File) (*os.File, fs.FileInfo, error) {
	switch {
	case d == "":
		return nil, nil, errors.New("no directory of the archive's files is given (CTX_ARCHIVE_COLD_DIR, or -cold-dir)")
	case f.Name == "":
		return nil, nil, errors.New("the catalog names no copy of it")
	}
	root, err := os.OpenRoot(string(d))
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = root.Close() }()
	src, err := root.Open(f.Name)
	if errors.Is(err, fs.ErrNotExist) {
		err = fmt.Errorf("it is not in %s, and the catalog has it as %s %s", d, f.State, f.Note)
	}
	if err != nil {
		return nil, nil, err
	}
	st, err := src.Stat()
	if err != nil {
		_ = src.Close()
		return nil, nil, err
	}
	return src, st, nil
}

// Look says whether f is there to be read, without reading it; an error is an
// *Unreadable.
func (d Dir) Look(f File) error {
	src, _, err := d.open(&f)
	if err != nil {
		return &Unreadable{f, err}
	}
	return src.Close()
}

// Read reads f whole and hands every row to visit (arcfile.Read). Nothing visit
// saw counts unless the error is nil: only then the file is the one of the
// catalog, to its last byte. An error of visit comes back as it is, one of the
// file as an *Unreadable.
func (d Dir) Read(ctx context.Context, f File, o arcfile.ReaderOptions, visit func(*arcfile.Row) error) (*Whole, error) {
	src, st, err := d.open(&f)
	if err != nil {
		return nil, &Unreadable{f, err}
	}
	defer func() { _ = src.Close() }()
	var stop error // of visit, or the end of ctx
	x, err := arcfile.Read(src, o, func(r *arcfile.Row) error {
		if stop = ctx.Err(); stop == nil {
			stop = visit(r)
		}
		return stop
	})
	switch {
	case stop != nil:
		return nil, stop
	case err == nil && (x.File.SHA256 != f.SHA256 || x.Rows != f.Rows):
		err = fmt.Errorf("it is whole, and not the file of the catalog (%d rows, sha256 %s; the catalog has %d, %s)", x.Rows, x.File.SHA256, f.Rows, f.SHA256)
	}
	if err != nil {
		return nil, &Unreadable{f, err}
	}
	return &Whole{File: f, Index: &arcfile.Index{File: x.File, Frames: x.Frames}, dir: d, stat: st}, nil
}

// Open opens the file once more for its frames (arcfile.ReadFrames). It has to
// be the one that was read, untouched.
func (w *Whole) Open() (io.ReaderAt, func(), error) {
	src, st, err := w.dir.open(&w.File)
	if err != nil {
		return nil, nil, &Unreadable{w.File, err}
	}
	if !os.SameFile(w.stat, st) || w.stat.Size() != st.Size() || !w.stat.ModTime().Equal(st.ModTime()) {
		_ = src.Close()
		return nil, nil, &Unreadable{w.File, errors.New("it was changed while it was read")}
	}
	return src, func() { _ = src.Close() }, nil
}

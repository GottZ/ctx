package export

import (
	"bytes"
	"cmp"
	"container/heap"
	"context"
	"errors"
	"fmt"
	"iter"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/callarchive/arcfile"
	"github.com/GottZ/ctx/internal/callarchive/coldfile"
	"github.com/GottZ/ctx/internal/callarchive/rows"
	"github.com/GottZ/ctx/internal/pgxdb"
	"github.com/GottZ/ctx/internal/store"
)

// The cold days of a walk: days that are in a file alone (package comment).

// MissingDay is a day whose file cannot be read: its rows are not among those
// shown or exported.
type MissingDay struct {
	Day    string `json:"day"`
	File   string `json:"file"`
	Rows   int64  `json:"rows"`
	Reason string `json:"reason"`
}

// ErrMissing reports days that are in the archive and cannot be read.
var ErrMissing = errors.New("call archive: rows are in files that cannot be read (-partial goes on without them and says which are missing)")

// miss takes note of a file that cannot be read, or refuses to go on.
func (w *walker) miss(u *coldfile.Unreadable) error {
	if !w.opts.Partial {
		return fmt.Errorf("%w:\n%w", ErrMissing, u)
	}
	w.missing = append(w.missing, MissingDay{Day: u.File.Day(), File: u.File.Name, Rows: u.File.Rows, Reason: u.Err.Error()})
	return nil
}

// locked runs fn in a READ ONLY transaction that holds the erase lock, shared:
// what fn sees of a day is in the table or in a cold file, and not half of each.
func locked(ctx context.Context, pool *pgxpool.Pool, what string, fn func(tx pgx.Tx) error) error {
	return pgxdb.Read(ctx, pool, pgxdb.At("call archive export: "+what), func(tx pgx.Tx) error {
		if err := coldfile.Share(ctx, tx); err != nil {
			return err
		}
		return fn(tx)
	})
}

// filter is the window as the catalog can judge it, between two times.
func (w *walker) filter(since, until time.Time) coldfile.Filter {
	return coldfile.Filter{Since: since, Until: until, Pipelines: w.opts.Pipelines, Scopes: w.opts.Scopes, TenantID: w.opts.TenantID}
}

// coldRow is a row of a cold file that a walk hands on.
type coldRow struct {
	*arcfile.Row
	n      int64 // its place in the file
	scopes []*string
	held   bool // its headers carry a credential
	level  *string
}

// readCold reads the cold file f and hands visit the rows of the window that
// no erasure order names and that the credentials rule lets through. Of those it
// holds back it keeps count, if count says so. What visit was given counts only
// when the error is nil. Rows of a file that is Lost are not handed on; if there
// is one, that is the error.
func (w *walker) readCold(ctx context.Context, f coldfile.File, count bool, visit func(coldRow) error) (*coldfile.Whole, error) {
	orders, err := w.orders(ctx, &f)
	if err != nil {
		return nil, err
	}
	var held Counts
	var lost int64
	n := int64(-1)
	whole, err := w.dir().Read(ctx, f, arcfile.ReaderOptions{Memory: w.opts.Memory}, func(r *arcfile.Row) error {
		n++
		if coldfile.Deleted(orders, r) {
			return nil
		}
		var m fileMeta
		if err := rows.Exact(r.Columns, &m); err != nil {
			return fmt.Errorf("call archive export: row %s: columns: %w", r.ID(), err)
		}
		scopes, err := rows.Scopes(r.Columns)
		if err != nil {
			return fmt.Errorf("call archive export: row %s: scopes: %w", r.ID(), err)
		}
		if !w.opts.window(r.CreatedAt(), &m) || !w.owns(scopes) {
			return nil
		}
		withHeaders, err := credentialHeaders(r.Columns)
		if err != nil {
			return fmt.Errorf("call archive export: row %s: header columns: %w", r.ID(), err)
		}
		if f.Lost {
			lost++
			return nil
		}
		if !w.opts.IncludeCredentials && held.hold(m.Sensitivity, withHeaders) {
			return nil
		}
		return visit(coldRow{r, n, scopes, withHeaders, m.Sensitivity})
	})
	if lost > 0 && err == nil {
		f.Rows = lost
		return nil, &coldfile.Unreadable{File: f, Err: coldfile.ErrLost}
	}
	if err == nil && count {
		w.counts.SkippedCredentials += held.SkippedCredentials
		w.counts.SkippedUnclassified += held.SkippedUnclassified
		w.counts.SkippedCredentialHeaders += held.SkippedCredentialHeaders
	}
	return whole, err
}

func (w *walker) dir() coldfile.Dir { return coldfile.Dir(w.opts.ColdDir) }

// owns is the tenant filter: every scope belongs to the tenant now, as the
// filter on the table has it. Who owned them when the file was written does not
// count: a row in a file is found under the tenant it would be found under in
// the table.
func (w *walker) owns(scopes []*string) bool {
	return w.opts.TenantID == "" || !slices.ContainsFunc(scopes, func(s *string) bool { return s == nil || w.owner[*s] != w.opts.TenantID })
}

// orders are the orders for f, which can have been applied since f was listed: then
// it is not the current generation any more, and its rows are deleted all the same.
func (w *walker) orders(ctx context.Context, f *coldfile.File) (o *store.ArchiveOrders, err error) {
	err = pgxdb.Read(ctx, w.pool, pgxdb.At("call archive export: orders"), func(tx pgx.Tx) error {
		o, err = store.OpenArchiveOrders(ctx, tx, f.ID, f.Generation)
		return err
	})
	return o, err
}

// putCold reads the cold files of the window and puts their rows into plan. It
// reads each to its end, so a file that is damaged is found before the export
// writes a row.
func (w *walker) putCold(ctx context.Context, plan *rows.Plan) error {
	limit := w.opts.Limit
	if limit <= 0 && !w.opts.Partial {
		// To say at once what is not there at all, and all of it.
		var gone []error
		for _, f := range w.cold {
			if err := w.dir().Look(f); err != nil {
				gone = append(gone, err)
			}
		}
		if len(gone) > 0 {
			return fmt.Errorf("%w:\n%w", ErrMissing, errors.Join(gone...))
		}
	}
	for _, f := range w.cold {
		if limit > 0 && plan.Before(f.Start) >= limit {
			w.countUnread()
			break
		}
		var found []rows.FileRow
		whole, err := w.readCold(ctx, f, true, func(r coldRow) error {
			id, err := uuid.Parse(r.ID())
			found = append(found, rows.FileRow{At: r.CreatedAt(), ID: id, N: r.n, Group: plan.Group(r.scopes)})
			return err
		})
		var u *coldfile.Unreadable
		switch {
		case errors.As(err, &u):
			if err := w.miss(u); err != nil {
				return err
			}
		case err != nil:
			return err
		default:
			plan.Put(&source{w, whole}, whole.Index.Frames, found)
		}
		w.read[f.ID] = true
	}
	if len(w.cold) > 0 {
		plan.Settle(limit)
	}
	return nil
}

// countUnread counts the files the limit came before.
func (w *walker) countUnread() {
	for _, f := range w.cold {
		if !w.read[f.ID] && !w.opts.IncludeCredentials {
			w.counts.FilesNotRead++
		}
	}
}

// moved looks for rows that plan has from the table, and that a page did not
// find there any more, in the files that turned cold since the plan was made.
func (w *walker) moved(ctx context.Context, plan *rows.Plan, from, to time.Time) error {
	var files []coldfile.File
	if err := locked(ctx, w.pool, "cold days", func(tx pgx.Tx) (err error) {
		files, err = coldfile.List(ctx, tx, w.filter(from, to.Add(time.Microsecond)))
		return err
	}); err != nil {
		return err
	}
	for _, f := range files {
		if w.read[f.ID] || f.Lost { // of a day that is Lost now the rows were deleted
			continue
		}
		w.read[f.ID] = true
		var found []rows.FileRow
		n := int64(-1)
		whole, err := w.dir().Read(ctx, f, arcfile.ReaderOptions{Memory: w.opts.Memory}, func(r *arcfile.Row) error {
			n++
			id, err := uuid.Parse(r.ID())
			found = append(found, rows.FileRow{At: r.CreatedAt(), ID: id, N: n})
			return err
		})
		var u *coldfile.Unreadable
		if errors.As(err, &u) {
			err = w.miss(u)
		} else if err == nil {
			plan.Move(&source{w, whole}, whole.Index.Frames, found)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// source gives a plan the rows of a cold file.
type source struct {
	w     *walker
	whole *coldfile.Whole
}

var errEnough = errors.New("no more rows are asked for")

// Rows implements rows.File. It asks for the orders once more: a deletion since
// the plan was made has its rows named by now.
func (s *source) Rows(ctx context.Context, frames []int) iter.Seq2[*rows.Raw, error] {
	return func(yield func(*rows.Raw, error) bool) {
		err := func() error {
			orders, err := s.w.orders(ctx, &s.whole.File)
			if err != nil {
				return err
			}
			src, done, err := s.whole.Open()
			if err != nil {
				return err
			}
			defer done()
			err = arcfile.ReadFrames(src, s.whole.Index, frames, arcfile.ReaderOptions{Memory: s.w.opts.Memory}, func(r *arcfile.Row) error {
				if err := ctx.Err(); err != nil {
					return err
				}
				var m fileMeta
				if err := rows.Exact(r.Columns, &m); err != nil {
					return err
				}
				if !yield(rows.Plain(plain(r, m.Sensitivity), coldfile.Deleted(orders, r)), nil) {
					return errEnough
				}
				return nil
			})
			if err != nil && !errors.Is(err, errEnough) && ctx.Err() == nil {
				return &coldfile.Unreadable{File: s.whole.File, Err: err}
			}
			return err
		}()
		if err != nil && !errors.Is(err, errEnough) {
			yield(nil, err)
		}
	}
}

// plain is r as the table would give it. It holds what r holds.
func plain(r *arcfile.Row, sensitivity *string) *rows.Row {
	return &rows.Row{CreatedAt: r.CreatedAt(), ID: r.ID(), Sensitivity: sensitivity, Meta: r.Columns, Request: r.Request, Response: r.Response, Inputs: r.Inputs}
}

// newest keeps the newest rows of those it is given, as many as rows and bytes
// let it (always one). Those it does not keep are older than every row it does.
type newest struct {
	rows  int // 0: any number
	bytes int
	kept  shownHeap // the oldest first
	held  int
	edge  place // the newest row it did not keep
}

// takes says whether a row at p is to be given to add.
func (n *newest) takes(p place) bool {
	if n.rows > 0 && len(n.kept) >= n.rows && p.before(n.kept[0].place()) && n.edge.before(p) {
		n.edge = p
	}
	return n.edge.before(p)
}

// add keeps s, and of what s was made of nothing more than it prints.
func (n *newest) add(s *shown) {
	s.own()
	heap.Push(&n.kept, s)
	n.held += s.size()
	for len(n.kept) > 1 && (n.rows > 0 && len(n.kept) > n.rows || n.held > n.bytes) {
		out := heap.Pop(&n.kept).(*shown)
		n.held -= out.size()
		n.edge = out.place()
	}
}

// more says that it did not keep every row.
func (n *newest) more() bool { return n.edge != place{} }

type shownHeap []*shown

func (h shownHeap) Len() int           { return len(h) }
func (h shownHeap) Less(i, j int) bool { return h[i].place().before(h[j].place()) }
func (h shownHeap) Swap(i, j int)      { h[i], h[j] = h[j], h[i] }
func (h *shownHeap) Push(x any)        { *h = append(*h, x.(*shown)) }
func (h *shownHeap) Pop() any {
	last := len(*h) - 1
	x := (*h)[last]
	(*h)[last] = nil
	*h = (*h)[:last]
	return x
}

// place is where a walk that goes from new to old stands: behind the row with
// this time and id. Without an id every row before the time is still to come.
type place struct {
	at time.Time
	id string
}

func (p place) before(o place) bool {
	return cmp.Or(p.at.Compare(o.at), cmp.Compare(p.id, o.id)) < 0
}

func (s *shown) place() place { return place{s.CreatedAt, s.ID} }

// passBytes is what a pass over a cold day keeps of it to print: as much as the
// window of its file takes anyway. A variable for the tests.
var passBytes = arcfile.MaxWindow

// coldDay shows the rows of a cold day before at, newest first: those of its
// files and those that came after them, which are in the table (s.page is the
// first page). A file has its rows in another order, so each pass over it keeps
// the newest ones that passBytes has room for.
// It returns where the walk goes on: at the end of the day, or within it for
// another pass.
func (w *walker) coldDay(ctx context.Context, s *section, at place, left int, emit func(*shown) error) (place, error) {
	keep := &newest{rows: left, bytes: passBytes}
	for next, p := at, s; ; {
		older := false
		for i := range p.page {
			next = place{p.page[i].CreatedAt, p.page[i].ID}
			if older = !keep.takes(next); older {
				break
			}
			row, err := w.decode(&p.page[i])
			if err != nil {
				return at, err
			}
			keep.add(w.shown(row))
		}
		if older || !p.full {
			break
		}
		var err error
		if p, err = w.section(ctx, next, left); err != nil {
			return at, err
		}
		if !slices.Equal(p.day, s.day) {
			return at, nil // another file of the day turned cold: from the start
		}
	}
	for _, f := range s.day {
		if w.missed[f.ID] {
			continue
		}
		again := w.read[f.ID]
		_, err := w.readCold(ctx, f, w.known[f.ID] && !again, func(r coldRow) error {
			if p := (place{r.CreatedAt(), r.ID()}); !p.before(at) || !keep.takes(p) {
				return nil
			}
			keep.add(w.shown(&Row{Row: *plain(r.Row, r.level), CredentialHeaders: r.held}))
			return nil
		})
		w.read[f.ID] = true
		var u *coldfile.Unreadable
		if errors.As(err, &u) && !again { // if so, some of its rows are out already
			// keep can have rows of it, which nobody vouches for: from the start,
			// without the file.
			w.missed[f.ID] = true
			return at, w.miss(u)
		}
		if err != nil {
			return at, err
		}
	}
	slices.SortFunc(keep.kept, func(a, b *shown) int { return cmp.Or(b.CreatedAt.Compare(a.CreatedAt), cmp.Compare(b.ID, a.ID)) })
	for i, row := range keep.kept {
		if err := w.show(row, emit); err != nil {
			return at, err
		}
		at = row.place()
		keep.kept[i] = nil
	}
	if keep.more() {
		return at, nil
	}
	return place{at: s.day[0].Start}, nil
}

// section is the next piece of a walk: the rows of the table before a place
// down to floor (zero: to the end of the window), the first page of them, and
// the cold files of the day it lies in, if it is a cold one.
type section struct {
	floor time.Time
	page  []rows.Raw
	full  bool // the page has as many rows as were asked for
	day   []coldfile.File
}

// section finds the piece before at. A cold day is a piece of its own, and so
// is what lies between two of them.
func (w *walker) section(ctx context.Context, at place, left int) (*section, error) {
	want := w.opts.BatchSize
	if left > 0 {
		want = min(want, left)
	}
	s := &section{}
	return s, locked(ctx, w.pool, "page", func(tx pgx.Tx) error {
		before := at.at
		if at.id != "" {
			before = before.Add(time.Microsecond) // rows of the same time are still to come
		}
		files, err := coldfile.List(ctx, tx, w.filter(w.opts.Since, before))
		if err != nil {
			return err
		}
		if n := len(files); n > 0 {
			first := slices.IndexFunc(files, func(f coldfile.File) bool { return f.Start.Equal(files[n-1].Start) })
			if day := files[first:]; (place{at: day[0].End}).before(at) {
				s.floor = day[0].End
			} else {
				s.floor, s.day = day[0].Start, day
				// The filter on the page takes today's owners as well.
				if w.opts.TenantID != "" {
					if w.owner, err = coldfile.Owners(ctx, tx, day); err != nil {
						return err
					}
				}
			}
		}
		q, args := w.pageSQL(at, s.floor, want)
		s.page, err = rows.Page(ctx, tx, q, args)
		s.full = len(s.page) == want
		return err
	})
}

// own copies what s has: from buffers that are used again, or a piece of a
// content that would be kept whole for it.
func (s *shown) own() {
	s.Meta = bytes.Clone(s.Meta)
	for i := range s.contents {
		s.contents[i].head = bytes.Clone(s.contents[i].head)
	}
}

package rows

import (
	"bytes"
	"cmp"
	"context"
	"fmt"
	"iter"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/callarchive/arcfile"
	"github.com/GottZ/ctx/internal/pgxdb"
)

// pageBytes is the compressed size after which Plan.Read ends a page; a row
// that is larger is a page of its own. A page is held in memory whole. A
// hundred rows of a real day are about 1 MiB (23,000 rows of 233 MB, measured
// for #698), so it cuts only pages of large rows, and beside the 128 MiB
// window of the file being written it adds little.
const pageBytes = 16 << 20

// Plan is the reading order of a file: the rows of one tenant group after the
// other (the rows whose scopes the same tenants own), each group oldest
// first, the group with the oldest row first. The file then has frames that
// each belong to one group (internal/callarchive/arcfile). It is a list of
// the rows' keys, 48 bytes a row, read in one statement: a walk per group
// would read the window once for every group.
//
// The rows come from the table, and from files that are put into the plan
// (Put): the order is the one they would have if all of them stood in the table.
type Plan struct {
	Rows int

	// Lock begins the transaction of every page. Moved is
	// asked when a page lacks rows of the table, which are created from from to
	// to: they are deleted, or they are in a file by now, which it then hands to
	// Move. Both are for a plan that is read while days leave the table.
	Lock  func(ctx context.Context, tx pgx.Tx) error
	Moved func(ctx context.Context, from, to time.Time) error

	groups  [][]key
	groupOf map[string]int32
	// owner is the tenant of each scope the rows name that has one. The
	// statement that lists the rows reads it, so it is what the tenant filter
	// saw.
	owner map[string]string
	runs  []run
}

type key struct {
	at     time.Time
	id     uuid.UUID
	stored int32
	from   int32 // 0: the table; n: runs[n-1]
}

func (k *key) compare(o *key) int {
	return cmp.Or(k.at.Compare(o.at), bytes.Compare(k.id[:], o.id[:]))
}

// run is a sequence of rows of one group in the order of the plan that a file
// has in the same order, and the frames they stand in.
type run struct {
	file   File
	frames []int
	last   key
}

// File is a file that has rows of a plan.
type File interface {
	// Rows hands out the rows of frames, given by their numbers, in the order of
	// the file. A row is valid until the next one.
	Rows(ctx context.Context, frames []int) iter.Seq2[*Raw, error]
}

// FileRow is a row of a file as a plan takes it: N is its place among all rows
// of the file, from 0, Group what Plan.Group says of its scopes.
type FileRow struct {
	At    time.Time
	ID    uuid.UUID
	N     int64
	Group int32
}

// List plans the rows of the table t that where selects, at most limit of
// them (0: all), the oldest.
func List(ctx context.Context, pool *pgxpool.Pool, where string, args []any, limit int) (p *Plan, err error) {
	err = pgxdb.Read(ctx, pool, pgxdb.Stages{Begin: "call archive rows: plan: begin"}, func(tx pgx.Tx) error {
		p, err = ListIn(ctx, tx, where, args, limit)
		return err
	})
	return p, err
}

// ListIn is List in a transaction of the caller's.
func ListIn(ctx context.Context, tx pgx.Tx, where string, args []any, limit int) (*Plan, error) {
	q := `SELECT t.created_at, t.id, t.stored_bytes, t.scopes, ARRAY(
	         SELECT ts.tenant_id::text FROM unnest(t.scopes) WITH ORDINALITY s(scope, n)
	         LEFT JOIN context_tenant_scopes ts ON ts.scope = s.scope ORDER BY s.n)
	      FROM context_call_archive t WHERE ` + where + ` ORDER BY t.created_at, t.id`
	if limit > 0 {
		args = append(slices.Clone(args), limit)
		q += fmt.Sprintf(" LIMIT $%d", len(args))
	}
	p := &Plan{owner: map[string]string{}, groupOf: map[string]int32{}}
	rows, err := tx.Query(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("call archive rows: plan: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var k key
		var scopes, tenants []*string // a scope can be NULL, a tenant is where nobody owns it
		if err := rows.Scan(&k.at, &k.id, &k.stored, &scopes, &tenants); err != nil {
			return nil, fmt.Errorf("call archive rows: plan: %w", err)
		}
		for i, t := range tenants {
			if t != nil {
				p.owner[*scopes[i]] = *t
			}
		}
		g := p.Group(scopes)
		p.groups[g] = append(p.groups[g], k)
		p.Rows++
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("call archive rows: plan: %w", err)
	}
	return p, nil
}

// Own adds owners of scopes that no row of the table names.
func (p *Plan) Own(owner map[string]string) {
	for scope, tenant := range owner {
		if _, known := p.owner[scope]; !known {
			p.owner[scope] = tenant
		}
	}
}

// Group is the number of the tenant group of a row with these scopes.
func (p *Plan) Group(scopes []*string) int32 {
	name := arcfile.TenantGroup(p.owners(scopes))
	g, known := p.groupOf[name]
	if !known {
		g = int32(len(p.groups)) //nolint:gosec // G115: a group for every set of tenants
		p.groupOf[name] = g
		p.groups = append(p.groups, nil)
	}
	return g
}

// Put adds rows of f to the plan, given in the order of the file, whose frames
// are frames. Settle has to follow, once every file is in.
func (p *Plan) Put(f File, frames []arcfile.Frame, rows []FileRow) {
	place := p.placer(f, frames)
	for _, r := range rows {
		k := key{at: r.At, id: r.ID}
		k.from = place(&k, r.Group, r.N)
		p.groups[r.Group] = append(p.groups[r.Group], k)
	}
}

// Move says that rows the plan has from the table are in f now. Rows of f the
// plan does not have are passed over.
func (p *Plan) Move(f File, frames []arcfile.Frame, rows []FileRow) {
	if len(rows) == 0 {
		return
	}
	type at struct{ group, i int }
	first, last := rows[0].At, rows[0].At
	for _, r := range rows {
		if r.At.Before(first) {
			first = r.At
		} else if r.At.After(last) {
			last = r.At
		}
	}
	have := map[uuid.UUID]at{}
	for g, group := range p.groups {
		for i := range group {
			if k := &group[i]; k.from == 0 && !k.at.Before(first) && !k.at.After(last) {
				have[k.id] = at{g, i}
			}
		}
	}
	place := p.placer(f, frames)
	for _, r := range rows {
		if h, ok := have[r.ID]; ok {
			k := &p.groups[h.group][h.i]
			k.from = place(k, int32(h.group), r.N) //nolint:gosec // G115: Group made it
		}
	}
}

// placer gives the rows of f their runs. A file has the rows of a group oldest
// first, as the plan has them, unless scopes changed hands since it was written:
// then a group of today can be several runs, which Read merges.
func (p *Plan) placer(f File, frames []arcfile.Frame) func(k *key, group int32, n int64) int32 {
	runOf := map[int32]int32{}
	frame, end := 0, int64(0)
	if len(frames) > 0 {
		end = frames[0].Rows
	}
	return func(k *key, group int32, n int64) int32 {
		for n >= end {
			frame++
			end += frames[frame].Rows
		}
		at := runOf[group]
		if at == 0 || p.runs[at-1].last.compare(k) >= 0 {
			p.runs = append(p.runs, run{file: f})
			at = int32(len(p.runs)) //nolint:gosec // G115: at most one for every row
			runOf[group] = at
		}
		r := &p.runs[at-1]
		r.last = *k
		if m := len(r.frames); m == 0 || r.frames[m-1] != frame {
			r.frames = append(r.frames, frame)
		}
		return at
	}
}

// Before is how many rows of the plan are older than t.
func (p *Plan) Before(t time.Time) (n int) {
	for _, group := range p.groups {
		for i := range group {
			if group[i].at.Before(t) {
				n++
			}
		}
	}
	return n
}

// Settle puts the rows of the plan in order after Put, and keeps the oldest
// limit of them (0: all).
func (p *Plan) Settle(limit int) {
	p.Rows = 0
	for _, group := range p.groups {
		slices.SortFunc(group, func(a, b key) int { return a.compare(&b) })
		p.Rows += len(group)
	}
	if limit > 0 && p.Rows > limit {
		all := slices.SortedFunc(func(yield func(key) bool) {
			for _, group := range p.groups {
				for _, k := range group {
					if !yield(k) {
						return
					}
				}
			}
		}, func(a, b key) int { return a.compare(&b) })
		edge := all[limit]
		for g, group := range p.groups {
			n, _ := slices.BinarySearchFunc(group, edge, func(k, edge key) int { return k.compare(&edge) })
			p.groups[g] = group[:n]
		}
		p.Rows = limit
	}
	p.groups = slices.DeleteFunc(p.groups, func(group []key) bool { return len(group) == 0 })
	slices.SortFunc(p.groups, func(a, b []key) int { return a[0].compare(&b[0]) })
	p.groupOf = nil // the numbers are others now
}

// IDs are the ids of the rows of p, in its order.
func (p *Plan) IDs() iter.Seq[uuid.UUID] {
	return func(yield func(uuid.UUID) bool) {
		for _, group := range p.groups {
			for _, k := range group {
				if !yield(k.id) {
					return
				}
			}
		}
	}
}

// Owner is the tenant that owned scope when the rows were listed, "" for
// nobody.
func (p *Plan) Owner(scope string) string { return p.owner[scope] }

// owners is the owner of each of scopes, in their order, "" for none.
func (p *Plan) owners(scopes []*string) []string {
	out := make([]string, len(scopes))
	for i, s := range scopes {
		if s != nil {
			out[i] = p.owner[*s]
		}
	}
	return out
}

// Line is row as the file takes it, with the owners of its scopes.
func (p *Plan) Line(r *Row) (*arcfile.Row, error) {
	scopes, err := Scopes(r.Meta)
	if err != nil {
		return nil, fmt.Errorf("call archive rows: row %s: scopes: %w", r.ID, err)
	}
	return &arcfile.Row{Columns: r.Meta, Request: r.Request, Response: r.Response, Inputs: r.Inputs, ScopeTenants: p.owners(scopes)}, nil
}

// Read reads the rows of p, those of the table where where still selects them,
// in pages of at most pageRows rows, and hands each to emit, in p's order. A row
// is valid until emit returns.
func (p *Plan) Read(ctx context.Context, pool *pgxpool.Pool, where string, args []any, pageRows int, emit func(*Raw) error) error {
	for _, group := range p.groups {
		if err := p.readGroup(ctx, pool, where, args, pageRows, group, emit); err != nil {
			return err
		}
	}
	return nil
}

func (p *Plan) readGroup(ctx context.Context, pool *pgxpool.Pool, where string, args []any, pageRows int, group []key, emit func(*Raw) error) (err error) {
	files := map[int32]*cursor{}
	defer func() {
		for _, c := range files {
			c.stop()
		}
	}()
	var page map[uuid.UUID]*Raw
	asked := 0 // of group[:asked] the table was asked for its rows
	for i := range group {
		k := &group[i]
		if k.from == 0 && i >= asked {
			if page, asked, err = p.page(ctx, pool, where, args, pageRows, group, i); err != nil {
				return err
			}
		}
		r := page[k.id]
		delete(page, k.id)
		if k.from != 0 {
			if r, err = p.fromFile(ctx, files, group[i:]); err != nil {
				return err
			}
		}
		if r == nil || r.deleted {
			continue
		}
		if err := emit(r); err != nil {
			return err
		}
		*r = Raw{} // the page ends before its last row's file does
	}
	return nil
}

// cursor is a run that is being read.
type cursor struct {
	next func() (*Raw, error, bool)
	stop func()
	left int // rows of the plan still to come
}

// fromFile reads the row group[0] from its file.
func (p *Plan) fromFile(ctx context.Context, files map[int32]*cursor, group []key) (*Raw, error) {
	n, want := group[0].from, group[0].id.String()
	c := files[n]
	if c == nil {
		c = &cursor{}
		for i := range group {
			if group[i].from == n {
				c.left++
			}
		}
		c.next, c.stop = iter.Pull2(p.runs[n-1].file.Rows(ctx, p.runs[n-1].frames))
		files[n] = c
	}
	for {
		r, err, ok := c.next()
		switch {
		case !ok:
			return nil, fmt.Errorf("call archive rows: row %s is not where its file had it", want)
		case err != nil:
			return nil, err
		case r.ID != want:
			continue // of another group, or left out
		}
		if c.left--; c.left == 0 { // the row stays what it is: nothing is read into it any more
			c.stop()
			delete(files, n)
		}
		return r, nil
	}
}

// page reads the rows of the table in group from group[i] on, and says up to
// where.
func (p *Plan) page(ctx context.Context, pool *pgxpool.Pool, where string, args []any, pageRows int, group []key, i int) (page map[uuid.UUID]*Raw, asked int, err error) {
	var ids []uuid.UUID
	last, stored := i, 0
	for asked = i; asked < len(group) && len(ids) < pageRows; asked++ {
		k := &group[asked]
		if k.from != 0 {
			continue
		}
		if stored += int(k.stored); stored > pageBytes && len(ids) > 0 {
			break
		}
		ids, last = append(ids, k.id), asked
	}
	// The time bounds are for the planner: they leave it the chunks of
	// these rows, whose primary key the ids then find.
	n := len(args)
	var got []Raw
	if err := pgxdb.Read(ctx, pool, pgxdb.Stages{Begin: "call archive rows: page: begin"}, func(tx pgx.Tx) error {
		if p.Lock != nil {
			if err := p.Lock(ctx, tx); err != nil {
				return fmt.Errorf("call archive rows: page: %w", err)
			}
		}
		got, err = Page(ctx, tx, where+fmt.Sprintf(
			" AND t.created_at >= $%d AND t.created_at <= $%d AND t.id = ANY($%d::uuid[]) ORDER BY t.created_at, t.id", n+1, n+2, n+3),
			append(slices.Clone(args), group[i].at, group[last].at, ids))
		return err
	}); err != nil {
		return nil, 0, err
	}
	page = make(map[uuid.UUID]*Raw, len(got))
	for j := range got {
		id, err := uuid.Parse(got[j].ID)
		if err != nil {
			return nil, 0, err
		}
		page[id] = &got[j]
	}
	if p.Moved == nil || len(page) == len(ids) {
		return page, asked, nil
	}
	var from, to *time.Time
	for j := i; j < asked; j++ {
		if k := &group[j]; k.from == 0 && page[k.id] == nil {
			if from == nil {
				from = &k.at
			}
			to = &k.at
		}
	}
	return page, asked, p.Moved(ctx, *from, *to)
}

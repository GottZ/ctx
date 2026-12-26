// Package rows reads rows of the call archive (context_call_archive) the way
// a .ctxarc file is written from them: the rows of one tenant group after the
// other, page by page, each with its three bodies decompressed. Two write
// such files and share it, so that both write the same lines: the operator's
// export (internal/callarchive/export) and the packer of a whole day
// (internal/callarchive/cold).
//
// It writes nothing. Every statement runs in a transaction of its own that is
// READ ONLY, so a long read holds no snapshot over its length, which would
// hold back the janitor's drop of a day and the vacuum of every table. The
// price: a row that is deleted between List and its page is not handed out.
//
// Source: https://github.com/GottZ/ctx
package rows

import (
	"context"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"iter"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/klauspost/compress/zstd"

	"github.com/GottZ/ctx/internal/callarchive/arcfile"
	"github.com/GottZ/ctx/internal/pgxdb"
)

// maxDecoded caps what one compressed column may decompress to. A frame that
// claims more is an error, not an allocation.
const maxDecoded = 256 << 20

// pageBytes is the compressed size after which Plan.Read ends a page; a row
// that is larger is a page of its own. A page is held in memory whole. A
// hundred rows of a real day are about 1 MiB (23,000 rows of 233 MB, measured
// for #698), so it cuts only pages of large rows, and beside the 128 MiB
// window of the file being written it adds little.
const pageBytes = 16 << 20

// ErrCodec reports a row whose codec this package cannot read.
var ErrCodec = errors.New("call archive rows: unknown codec")

// Row is one row with its bodies decompressed.
type Row struct {
	CreatedAt   time.Time
	ID          string
	Sensitivity *string
	// Meta is the row as to_jsonb renders it, without the three compressed
	// columns.
	Meta json.RawMessage
	// Request, Response and Inputs are the decompressed columns; nil where
	// the column is NULL.
	Request, Response, Inputs []byte
}

// Raw is a row as a page read it: the page's transaction ends before any row
// is decoded.
type Raw struct {
	CreatedAt   time.Time
	ID          string
	Sensitivity *string
	Meta        json.RawMessage
	// Version is the row version (xmin): an UPDATE gives the row another one.
	Version uint32

	codec            string
	reqZ, respZ, inZ []byte
}

const pageSelect = `SELECT t.created_at, t.id::text, t.xmin, t.codec, t.sensitivity,
       to_jsonb(t) - 'request_z' - 'response_z' - 'inputs_z',
       t.request_z, t.response_z, t.inputs_z
FROM context_call_archive t
WHERE `

// Page reads the rows that tail selects: the statement behind WHERE, over the
// table as t.
func Page(ctx context.Context, pool *pgxpool.Pool, tail string, args []any) ([]Raw, error) {
	var page []Raw
	err := pgxdb.Read(ctx, pool, pgxdb.Stages{Begin: "call archive rows: page: begin"}, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, pageSelect+tail, args...)
		if err != nil {
			return fmt.Errorf("call archive rows: page: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			var r Raw
			if err := rows.Scan(&r.CreatedAt, &r.ID, &r.Version, &r.codec, &r.Sensitivity, &r.Meta, &r.reqZ, &r.respZ, &r.inZ); err != nil {
				return fmt.Errorf("call archive rows: scan: %w", err)
			}
			page = append(page, r)
		}
		if err := rows.Err(); err != nil {
			return fmt.Errorf("call archive rows: %w", err)
		}
		return nil
	})
	return page, err
}

// Decoder decompresses the bodies of rows.
type Decoder struct{ zstd *zstd.Decoder }

// NewDecoder returns a decoder; Close frees it.
func NewDecoder() (*Decoder, error) {
	dec, err := zstd.NewReader(nil, zstd.WithDecoderConcurrency(1), zstd.WithDecoderMaxMemory(maxDecoded))
	if err != nil {
		return nil, fmt.Errorf("call archive rows: zstd decoder: %w", err)
	}
	return &Decoder{dec}, nil
}

// Close frees the decoder.
func (d *Decoder) Close() { d.zstd.Close() }

// Row decompresses the three columns of r and gives up their compressed form: a
// large row would otherwise be held twice while it is written.
func (d *Decoder) Row(r *Raw) (*Row, error) {
	if r.codec != "zstd" {
		return nil, fmt.Errorf("%w %q: row %s", ErrCodec, r.codec, r.ID)
	}
	out := &Row{CreatedAt: r.CreatedAt, ID: r.ID, Sensitivity: r.Sensitivity, Meta: r.Meta}
	for _, c := range []struct {
		name string
		from *[]byte
		to   *[]byte
	}{{"request", &r.reqZ, &out.Request}, {"response", &r.respZ, &out.Response}, {"inputs", &r.inZ, &out.Inputs}} {
		if *c.from == nil {
			continue // the column is NULL
		}
		// Without a buffer the decoder makes one of the size the frame states.
		b, err := d.zstd.DecodeAll(*c.from, nil)
		if err != nil {
			return nil, fmt.Errorf("call archive rows: row %s: %s: %w", r.ID, c.name, err)
		}
		if b == nil {
			b = []byte{} // empty, not NULL
		}
		*c.to, *c.from = b, nil
	}
	return out, nil
}

// Plan is the reading order of a file: the rows of one tenant group after the
// other (the rows whose scopes the same tenants own), each group oldest
// first, the group with the oldest row first. The file then has frames that
// each belong to one group (internal/callarchive/arcfile). It is a list of
// the rows' keys, 48 bytes a row, read in one statement: a walk per group
// would read the window once for every group.
type Plan struct {
	Rows int

	groups [][]key
	// owner is the tenant of each scope the rows name that has one. The
	// statement that lists the rows reads it, so it is what the tenant filter
	// saw.
	owner map[string]string
}

type key struct {
	at     time.Time
	id     uuid.UUID
	stored int32
}

// List plans the rows of the table t that where selects, at most limit of
// them (0: all), the oldest.
func List(ctx context.Context, pool *pgxpool.Pool, where string, args []any, limit int) (*Plan, error) {
	q := `SELECT t.created_at, t.id, t.stored_bytes, t.scopes, ARRAY(
	         SELECT ts.tenant_id::text FROM unnest(t.scopes) WITH ORDINALITY s(scope, n)
	         LEFT JOIN context_tenant_scopes ts ON ts.scope = s.scope ORDER BY s.n)
	      FROM context_call_archive t WHERE ` + where + ` ORDER BY t.created_at, t.id`
	if limit > 0 {
		args = append(slices.Clone(args), limit)
		q += fmt.Sprintf(" LIMIT $%d", len(args))
	}
	p := &Plan{owner: map[string]string{}}
	groupOf := map[string]int{}
	if err := pgxdb.Read(ctx, pool, pgxdb.Stages{Begin: "call archive rows: plan: begin"}, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, q, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var k key
			var scopes, tenants []*string // a scope can be NULL, a tenant is where nobody owns it
			if err := rows.Scan(&k.at, &k.id, &k.stored, &scopes, &tenants); err != nil {
				return err
			}
			for i, t := range tenants {
				if t != nil {
					p.owner[*scopes[i]] = *t
				}
			}
			group := arcfile.TenantGroup(p.owners(scopes))
			i, known := groupOf[group]
			if !known {
				i = len(p.groups)
				groupOf[group] = i
				p.groups = append(p.groups, nil)
			}
			p.groups[i] = append(p.groups[i], k)
			p.Rows++
		}
		return rows.Err()
	}); err != nil {
		return nil, fmt.Errorf("call archive rows: plan: %w", err)
	}
	return p, nil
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

// Read reads the rows of p, those of them where still selects, in pages of at
// most pageRows rows, and hands each to emit, in p's order.
func (p *Plan) Read(ctx context.Context, pool *pgxpool.Pool, where string, args []any, pageRows int, emit func(*Raw) error) error {
	for _, group := range p.groups {
		for len(group) > 0 {
			var ids []uuid.UUID
			for stored := 0; len(ids) < min(pageRows, len(group)); {
				k := group[len(ids)]
				if stored += int(k.stored); stored > pageBytes && len(ids) > 0 {
					break
				}
				ids = append(ids, k.id)
			}
			// The time bounds are for the planner: they leave it the chunks of
			// these rows, whose primary key the ids then find.
			n := len(args)
			page, err := Page(ctx, pool, where+fmt.Sprintf(
				" AND t.created_at >= $%d AND t.created_at <= $%d AND t.id = ANY($%d::uuid[]) ORDER BY t.created_at, t.id", n+1, n+2, n+3),
				append(slices.Clone(args), group[0].at, group[len(ids)-1].at, ids))
			if err != nil {
				return err
			}
			for i := range page {
				if err := emit(&page[i]); err != nil {
					return err
				}
				page[i] = Raw{} // the page ends before its last row's file does
			}
			group = group[len(ids):]
		}
	}
	return nil
}

// Scopes are the scopes of a row (Row.Meta); nil for an entry that is NULL.
func Scopes(meta json.RawMessage) ([]*string, error) {
	var m struct {
		Scopes []*string `json:"scopes"`
	}
	err := Exact(meta, &m)
	return m.Scopes, err
}

// Exact reads a row's columns by their names as they are spelled.
// encoding/json would take "Scopes" for "scopes" as well, and a row of a file
// somebody else wrote could then show one value here and another in the
// file's index.
func Exact(meta []byte, into any) error {
	return jsonv2.Unmarshal(meta, into, json.DefaultOptionsV1(), jsonv2.MatchCaseInsensitiveNames(false))
}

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
// price: a row that is deleted between List and its page is not handed out. A
// day that leaves the table for a file meanwhile is another matter: Plan.Moved.
//
// Source: https://github.com/GottZ/ctx
package rows

import (
	"context"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/klauspost/compress/zstd"
)

// maxDecoded caps what one compressed column may decompress to. A frame that
// claims more is an error, not an allocation.
const maxDecoded = 256 << 20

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
	plain            *Row // set for a row of a file, which has no compressed columns
	deleted          bool
}

// Plain is a row of a file as a page would have read it. deleted: an erasure
// order names it, so nobody is to have it.
func Plain(r *Row, deleted bool) *Raw {
	return &Raw{CreatedAt: r.CreatedAt, ID: r.ID, Sensitivity: r.Sensitivity, Meta: r.Meta, plain: r, deleted: deleted}
}

const pageSelect = `SELECT t.created_at, t.id::text, t.xmin, t.codec, t.sensitivity,
       to_jsonb(t) - 'request_z' - 'response_z' - 'inputs_z',
       t.request_z, t.response_z, t.inputs_z
FROM context_call_archive t
WHERE `

// Page reads the rows that tail selects: the statement behind WHERE, over the
// table as t.
func Page(ctx context.Context, tx pgx.Tx, tail string, args []any) ([]Raw, error) {
	rows, err := tx.Query(ctx, pageSelect+tail, args...)
	if err != nil {
		return nil, fmt.Errorf("call archive rows: page: %w", err)
	}
	defer rows.Close()
	var page []Raw
	for rows.Next() {
		var r Raw
		if err := rows.Scan(&r.CreatedAt, &r.ID, &r.Version, &r.codec, &r.Sensitivity, &r.Meta, &r.reqZ, &r.respZ, &r.inZ); err != nil {
			return nil, fmt.Errorf("call archive rows: scan: %w", err)
		}
		page = append(page, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("call archive rows: %w", err)
	}
	return page, nil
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
	if r.plain != nil {
		return r.plain, nil
	}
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

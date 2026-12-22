// Package export is the operator's reader of the call archive
// (context_call_archive, migration 204, issue #677): the two commands of
// cmd/ctx-callarchive, show and export, over one keyset walk. It reads and
// never writes. Every statement runs in a pgxdb.Read transaction (READ ONLY),
// and the fence of the DB-direct tools (cmd/dbaccess_test.go) judges this
// package like every other tool package: no server binary reaches it.
//
// # Credentials stay in the database
//
// A row whose sensitivity is 'credentials', NULL or a value this package
// does not know is neither shown nor exported unless the caller sets
// Options.IncludeCredentials. The filter is part of the SELECT, so such a row
// never leaves the database; a count over the same window reports how many
// were left out (Counts.SkippedCredentials, Counts.SkippedUnclassified). NULL
// and unknown read as credentials, the fail-closed reading of
// internal/backends (sensRank). The same switch holds back a row whose
// headers carry a credential (migration 205, issue #697): one that holds the
// value of a credential-carrying header (credential_headers, written at
// archive.headers = all — the backend key in Authorization or x-api-key),
// and one written before 205 that holds headers nobody classified
// (header_level NULL); Counts.SkippedCredentialHeaders and
// IncludedCredentialHeaders count them, and a row can count there and under
// its sensitivity. Every row the walk hands on is checked once more in Go;
// a row the SQL filter should have held back is an error, not a line of
// output.
//
// # The .ctxarc file
//
// export writes one zstd stream (github.com/klauspost/compress/zstd) of JSON
// lines:
//
//	line 1      the header: {"format":"ctxarc","version":1,"private":"…","filters":{…}}
//	line 2..n   one archive row each, oldest first: every column of the row
//	            as to_jsonb renders it, except request_z, response_z and
//	            inputs_z. In their place stand request, response and inputs
//	            (the DECOMPRESSED bytes, base64, null where the column is
//	            NULL) and request_sha256, response_sha256, inputs_sha256
//	            (lower-case hex over the decompressed bytes, null likewise).
//	last line   the trailer: {"trailer":true,"counts":{…}}
//
// From migration 205 on a row line carries the request headers too
// (request_headers, header_level, credential_headers, headers_withheld): at
// archive.headers = all the values of every header as they went on the
// wire, the backend key in Authorization or x-api-key included.
//
// The header carries the filters because they are known at the start, with
// until as the walk pinned it. The counts are known only at the end, so they
// stand in the trailer. They are no snapshot: every page is a READ ONLY
// transaction of its own, and the rows left out are counted before the first
// one. An export holds no snapshot over its whole length, which would hold
// back the janitor's drop of a day and the vacuum of every table. So rows
// that a purge, a clear, a tenant delete or the retention takes while it
// runs are missing from the file, rows says what the file holds, and
// skipped_* what the window held at the start (#698 point 12). A row of the
// window can come in late as well: created_at is the start of the attempt,
// and its row is written after its answer, so an attempt that began before
// until and had not ended is in neither the file nor the counts. A file
// without a trailer is not whole: the export
// failed or was cut, and cmd/ctx-callarchive removes such a file. The file
// is written 0600, never over an existing one, never into a group- or
// other-readable directory, never under a shared temp root and, unless the
// caller says so, never inside a git working tree (CreateFile).
//
// Source: https://github.com/GottZ/ctx
package export

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/klauspost/compress/zstd"

	"github.com/GottZ/ctx/internal/pgxdb"
)

// Format and Version name the file format in the header line.
const (
	Format  = "ctxarc"
	Version = 1
)

// PrivateNote is the header's word to whoever finds the file.
const PrivateNote = "contains prompts and answers of real calls; do not share, do not commit"

// maxDecoded caps what one compressed column may decompress to. A frame that
// claims more is an error, not an allocation.
const maxDecoded = 256 << 20

// admittedSensitivities are the levels a row may carry to be shown or
// exported without IncludeCredentials (internal/backends, ranks 0 to 2). A
// level added later stays out until it is listed here: fail-closed.
var admittedSensitivities = []string{"public", "internal", "personal"}

const admittedSQL = `t.sensitivity IN ('public', 'internal', 'personal')`

// credentialHeadersSQL: the row holds the value of a credential-carrying
// header, or headers written before migration 205 that were never
// classified. Never NULL.
//
//nolint:gosec // G101: a SQL predicate over column names, no credential.
const credentialHeadersSQL = `(coalesce(cardinality(t.credential_headers), 0) > 0
  OR (t.header_level IS NULL AND (t.headers IS NOT NULL OR t.request_headers IS NOT NULL)))`

// Options select the rows of a walk.
type Options struct {
	Pipelines []string  // pipeline = ANY; empty: all
	Since     time.Time // created_at >= Since; zero: no lower edge
	Until     time.Time // created_at < Until; zero (or later than the DB's now()): the DB's now() at the start
	CallID    string    // call_id; "": all
	// TenantID keeps the rows whose every scope the tenant owns: a row that
	// also shows a block of another tenant is left out. "": all tenants.
	TenantID string
	// Scopes keeps the rows whose every scope is one of them. Empty: all.
	Scopes []string
	Limit  int // rows to show or export; <= 0: all
	// IncludeCredentials lets rows at 'credentials', NULL or an unknown
	// sensitivity through, and rows whose headers carry a credential
	// (credentialHeadersSQL). Without it they stay in the database and are
	// counted.
	IncludeCredentials bool
	BatchSize          int // keyset page; <= 0: 100
}

// ErrCallID reports a call id that is not a uuid.
var ErrCallID = errors.New("call archive export: -call is not a uuid")

// ErrTenantID reports a tenant id that is not a uuid.
var ErrTenantID = errors.New("call archive export: -tenant is not a tenant id (uuid)")

// ErrFilterBreach reports a row the SQL filter should have held back.
var ErrFilterBreach = errors.New("call archive export: a credentials row passed the filter")

// ErrCodec reports a row whose codec this package cannot read.
var ErrCodec = errors.New("call archive export: unknown codec")

// Filters is the window a walk read, as the header and the summary state it.
type Filters struct {
	Pipelines          []string   `json:"pipelines,omitempty"`
	Since              *time.Time `json:"since,omitempty"`
	Until              time.Time  `json:"until"`
	CallID             string     `json:"call_id,omitempty"`
	TenantID           string     `json:"tenant_id,omitempty"`
	Scopes             []string   `json:"scopes,omitempty"`
	Limit              int        `json:"limit,omitempty"`
	IncludeCredentials bool       `json:"include_credentials"`
	Order              string     `json:"order"`
}

// Counts is what a walk saw.
type Counts struct {
	// Rows is the number of rows shown or exported.
	Rows int64 `json:"rows"`
	// IncludedCredentials counts the rows among Rows at 'credentials', NULL
	// or an unknown sensitivity (only with IncludeCredentials).
	IncludedCredentials int64 `json:"included_credentials"`
	// SkippedCredentials and SkippedUnclassified count the rows of the
	// window left in the database without IncludeCredentials: sensitivity
	// 'credentials', and NULL or unknown. The whole window at the start of
	// the walk, not cut by Limit.
	SkippedCredentials  int64 `json:"skipped_credentials"`
	SkippedUnclassified int64 `json:"skipped_unclassified"`
	// IncludedCredentialHeaders counts the rows among Rows whose headers
	// carry a credential (only with IncludeCredentials): the file holds the
	// backend key of each. SkippedCredentialHeaders counts those of the
	// window left in the database without it (the whole window at the start,
	// not cut by Limit). A row counts here and under its sensitivity alike.
	IncludedCredentialHeaders int64 `json:"included_credential_headers"`
	SkippedCredentialHeaders  int64 `json:"skipped_credential_headers"`
	// LimitReached: the walk stopped at Limit; the window may hold more.
	LimitReached bool `json:"limit_reached"`
	// Tenants is how many tenants own the scopes of the rows shown or
	// exported — more than 1 means the file mixes tenants' contents.
	// ScopesWithoutTenant counts their scopes no tenant owns (any more).
	Tenants             int64 `json:"tenants"`
	ScopesWithoutTenant int64 `json:"scopes_without_tenant"`
}

// Summary is the account of one command (the CLI's stderr line).
type Summary struct {
	Filters Filters `json:"filters"`
	Counts  Counts  `json:"counts"`
	// Bytes is what export wrote to its writer (compressed), on every path.
	Bytes int64 `json:"bytes,omitempty"`
}

// MarshalSummary renders s as one JSON line.
func MarshalSummary(s Summary) []byte {
	b, _ := json.Marshal(s)
	return b
}

// Row is one archive row as the walk hands it on.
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
	// CredentialHeaders: the row's headers carry a credential (Options.
	// IncludeCredentials let it through).
	CredentialHeaders bool
}

// rawRow is a row as one page read it, before decompression: the page's
// transaction ends before any row is decoded or written.
type rawRow struct {
	createdAt        time.Time
	id               string
	codec            string
	sensitivity      *string
	meta             []byte
	reqZ, respZ, inZ []byte
}

// walker is one keyset walk over the window.
type walker struct {
	pool    *pgxpool.Pool
	opts    Options
	desc    bool
	where   string
	args    []any
	filters Filters
	counts  Counts
	dec     *zstd.Decoder
	// scopes are the scopes of the rows handed on, for Counts.Tenants.
	scopes map[string]bool
}

// open validates the options, pins the window's right edge to the
// database's now(), and counts what the filter leaves in the database.
func open(ctx context.Context, pool *pgxpool.Pool, opts Options, desc bool) (*walker, error) {
	if opts.CallID != "" {
		if _, err := uuid.Parse(opts.CallID); err != nil {
			return nil, fmt.Errorf("%w: %w", ErrCallID, err)
		}
	}
	if opts.TenantID != "" {
		if _, err := uuid.Parse(opts.TenantID); err != nil {
			return nil, fmt.Errorf("%w: %w", ErrTenantID, err)
		}
	}
	if opts.BatchSize <= 0 {
		opts.BatchSize = 100
	}
	var pin time.Time
	if err := pgxdb.Read(ctx, pool, pgxdb.Stages{Begin: "call archive export: pin: begin"}, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT now()`).Scan(&pin)
	}); err != nil {
		return nil, fmt.Errorf("call archive export: pin until: %w", err)
	}
	until := opts.Until
	if until.IsZero() || until.After(pin) {
		until = pin
	}
	w := &walker{pool: pool, opts: opts, desc: desc}
	w.filters = Filters{
		Pipelines: opts.Pipelines, Until: until, CallID: opts.CallID, TenantID: opts.TenantID, Scopes: opts.Scopes,
		Limit: max(opts.Limit, 0), IncludeCredentials: opts.IncludeCredentials, Order: "oldest first",
	}
	if desc {
		w.filters.Order = "newest first"
	}
	if !opts.Since.IsZero() {
		s := opts.Since
		w.filters.Since = &s
	}
	window, args := windowClauses(opts, until)
	if !opts.IncludeCredentials {
		q := `SELECT count(*) FILTER (WHERE t.sensitivity = 'credentials'),
		             count(*) FILTER (WHERE t.sensitivity IS NULL
		                 OR t.sensitivity NOT IN ('public', 'internal', 'personal', 'credentials')),
		             count(*) FILTER (WHERE ` + credentialHeadersSQL + `)
		      FROM context_call_archive t WHERE ` + window
		if err := pgxdb.Read(ctx, pool, pgxdb.Stages{Begin: "call archive export: count: begin"}, func(tx pgx.Tx) error {
			return tx.QueryRow(ctx, q, args...).Scan(&w.counts.SkippedCredentials, &w.counts.SkippedUnclassified, &w.counts.SkippedCredentialHeaders)
		}); err != nil {
			return nil, fmt.Errorf("call archive export: count skipped: %w", err)
		}
		window += " AND " + admittedSQL + " AND NOT " + credentialHeadersSQL
	}
	w.where, w.args = window, args
	dec, err := zstd.NewReader(nil, zstd.WithDecoderConcurrency(1), zstd.WithDecoderMaxMemory(maxDecoded))
	if err != nil {
		return nil, fmt.Errorf("call archive export: zstd decoder: %w", err)
	}
	w.dec = dec
	return w, nil
}

func (w *walker) close() { w.dec.Close() }

// noteScopes remembers the scopes of a row handed on.
func (w *walker) noteScopes(meta json.RawMessage) {
	var m struct {
		Scopes []string `json:"scopes"`
	}
	if json.Unmarshal(meta, &m) != nil {
		return
	}
	if w.scopes == nil {
		w.scopes = map[string]bool{}
	}
	for _, s := range m.Scopes {
		w.scopes[s] = true
	}
}

// tallyTenants sets Counts.Tenants and ScopesWithoutTenant from the scopes
// of the rows handed on.
func (w *walker) tallyTenants(ctx context.Context) error {
	if len(w.scopes) == 0 {
		return nil
	}
	scopes := make([]string, 0, len(w.scopes))
	for s := range w.scopes {
		scopes = append(scopes, s)
	}
	return pgxdb.Read(ctx, w.pool, pgxdb.Stages{Begin: "call archive export: tenants: begin"}, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT count(DISTINCT ts.tenant_id), count(*) FILTER (WHERE ts.tenant_id IS NULL)
		  FROM unnest($1::text[]) AS s(scope) LEFT JOIN context_tenant_scopes ts ON ts.scope = s.scope`, scopes).
			Scan(&w.counts.Tenants, &w.counts.ScopesWithoutTenant)
	})
}

// windowClauses is the window predicate as one clause list with its
// arguments, without the sensitivity filter: the count of the skipped rows
// and the pages read the same window.
func windowClauses(opts Options, until time.Time) (string, []any) {
	clauses := []string{"t.created_at < $1"}
	args := []any{until}
	if !opts.Since.IsZero() {
		args = append(args, opts.Since)
		clauses = append(clauses, fmt.Sprintf("t.created_at >= $%d", len(args)))
	}
	if len(opts.Pipelines) > 0 {
		args = append(args, opts.Pipelines)
		clauses = append(clauses, fmt.Sprintf("t.pipeline = ANY($%d::text[])", len(args)))
	}
	if opts.CallID != "" {
		args = append(args, opts.CallID)
		clauses = append(clauses, fmt.Sprintf("t.call_id = $%d::uuid", len(args)))
	}
	if opts.TenantID != "" {
		args = append(args, opts.TenantID)
		clauses = append(clauses, fmt.Sprintf(
			"t.scopes <@ ARRAY(SELECT ts.scope::text FROM context_tenant_scopes ts WHERE ts.tenant_id = $%d::uuid)", len(args)))
	}
	if len(opts.Scopes) > 0 {
		args = append(args, opts.Scopes)
		clauses = append(clauses, fmt.Sprintf("t.scopes <@ $%d::text[]", len(args)))
	}
	return strings.Join(clauses, " AND "), args
}

const pageSelect = `SELECT t.created_at, t.id::text, t.codec, t.sensitivity,
       to_jsonb(t) - 'request_z' - 'response_z' - 'inputs_z',
       t.request_z, t.response_z, t.inputs_z
FROM context_call_archive t
WHERE `

// pageSQL is the page query. The cursor repeats the plain created_at bound
// next to the row comparison: the plain bound is the form the planner uses
// for the time index and the chunk exclusion of the hypertable (the same
// reasoning as internal/llmlogexport).
func (w *walker) pageSQL(cursor bool, lastTS time.Time, lastID string, limit int) (string, []any) {
	args := append([]any(nil), w.args...)
	where := w.where
	cmp, bound, dir := ">", ">=", "ASC"
	if w.desc {
		cmp, bound, dir = "<", "<=", "DESC"
	}
	if cursor {
		args = append(args, lastTS, lastID)
		where += fmt.Sprintf(" AND t.created_at %s $%d AND (t.created_at, t.id) %s ($%d::timestamptz, $%d::uuid)",
			bound, len(args)-1, cmp, len(args)-1, len(args))
	}
	args = append(args, limit)
	return pageSelect + where + fmt.Sprintf(" ORDER BY t.created_at %s, t.id %s LIMIT $%d", dir, dir, len(args)), args
}

// run walks the window page by page and hands every row to emit, in order,
// until the window or the limit ends. Each page is its own short READ ONLY
// transaction; rows are decoded and emitted after it ended.
func (w *walker) run(ctx context.Context, emit func(*Row) error) error {
	var lastTS time.Time
	var lastID string
	cursor := false
	for {
		want := w.opts.BatchSize
		if w.opts.Limit > 0 {
			left := int64(w.opts.Limit) - w.counts.Rows
			if left <= 0 {
				w.counts.LimitReached = true
				return nil
			}
			want = int(min(int64(want), left))
		}
		q, args := w.pageSQL(cursor, lastTS, lastID, want)
		page, err := w.readPage(ctx, q, args)
		if err != nil {
			return err
		}
		for i := range page {
			row, err := w.decode(&page[i])
			if err != nil {
				return err
			}
			if err := emit(row); err != nil {
				return err
			}
			w.counts.Rows++
			if !admitted(row.Sensitivity) {
				w.counts.IncludedCredentials++
			}
			if row.CredentialHeaders {
				w.counts.IncludedCredentialHeaders++
			}
			w.noteScopes(row.Meta)
			lastTS, lastID = page[i].createdAt, page[i].id
		}
		cursor = true
		if len(page) < want {
			return nil
		}
	}
}

func (w *walker) readPage(ctx context.Context, q string, args []any) ([]rawRow, error) {
	var page []rawRow
	err := pgxdb.Read(ctx, w.pool, pgxdb.Stages{Begin: "call archive export: page: begin"}, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, q, args...)
		if err != nil {
			return fmt.Errorf("call archive export: page: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			var r rawRow
			if err := rows.Scan(&r.createdAt, &r.id, &r.codec, &r.sensitivity, &r.meta, &r.reqZ, &r.respZ, &r.inZ); err != nil {
				return fmt.Errorf("call archive export: scan: %w", err)
			}
			page = append(page, r)
		}
		if err := rows.Err(); err != nil {
			return fmt.Errorf("call archive export: rows: %w", err)
		}
		return nil
	})
	return page, err
}

// decode checks the row against the sensitivity rule once more and
// decompresses its three columns.
func (w *walker) decode(r *rawRow) (*Row, error) {
	if !admitted(r.sensitivity) && !w.opts.IncludeCredentials {
		return nil, fmt.Errorf("%w: row %s", ErrFilterBreach, r.id)
	}
	held, err := credentialHeaders(r.meta)
	if err != nil {
		return nil, fmt.Errorf("call archive export: row %s: header columns: %w", r.id, err)
	}
	if held && !w.opts.IncludeCredentials {
		return nil, fmt.Errorf("%w: row %s (credential-carrying headers)", ErrFilterBreach, r.id)
	}
	if r.codec != "zstd" {
		return nil, fmt.Errorf("%w %q: row %s", ErrCodec, r.codec, r.id)
	}
	out := &Row{CreatedAt: r.createdAt, ID: r.id, Sensitivity: r.sensitivity, Meta: r.meta, CredentialHeaders: held}
	if out.Request, err = w.unz(r.reqZ); err != nil {
		return nil, fmt.Errorf("call archive export: row %s: request: %w", r.id, err)
	}
	if out.Response, err = w.unz(r.respZ); err != nil {
		return nil, fmt.Errorf("call archive export: row %s: response: %w", r.id, err)
	}
	if out.Inputs, err = w.unz(r.inZ); err != nil {
		return nil, fmt.Errorf("call archive export: row %s: inputs: %w", r.id, err)
	}
	return out, nil
}

// unz decompresses one column; nil stays nil (the column is NULL).
func (w *walker) unz(z []byte) ([]byte, error) {
	if z == nil {
		return nil, nil
	}
	return w.dec.DecodeAll(z, make([]byte, 0, min(len(z)*4, maxDecoded)))
}

// credentialHeaders is the Go reading of credentialHeadersSQL over the row's
// columns: credential_headers names a header, or the row was written before
// migration 205 (no header_level) and holds headers.
func credentialHeaders(meta []byte) (bool, error) {
	var m struct {
		CredentialHeaders []string        `json:"credential_headers"`
		HeaderLevel       *string         `json:"header_level"`
		Headers           json.RawMessage `json:"headers"`
		RequestHeaders    json.RawMessage `json:"request_headers"`
	}
	if err := json.Unmarshal(meta, &m); err != nil {
		return false, err
	}
	present := func(raw json.RawMessage) bool { return len(raw) > 0 && string(raw) != "null" }
	return len(m.CredentialHeaders) > 0 || (m.HeaderLevel == nil && (present(m.Headers) || present(m.RequestHeaders))), nil
}

func admitted(sensitivity *string) bool {
	if sensitivity == nil {
		return false
	}
	for _, s := range admittedSensitivities {
		if *sensitivity == s {
			return true
		}
	}
	return false
}

// Export writes the window as a .ctxarc stream to w (see the package
// comment) and returns its account. Bytes is set on every path; on an error
// the stream has no trailer.
func Export(ctx context.Context, pool *pgxpool.Pool, w io.Writer, opts Options) (sum Summary, err error) {
	wk, err := open(ctx, pool, opts, false)
	if err != nil {
		return sum, err
	}
	defer wk.close()
	sum.Filters = wk.filters

	cw := &countingWriter{w: w}
	bw := bufio.NewWriterSize(cw, 1<<20)
	zw, err := zstd.NewWriter(bw, zstd.WithEncoderConcurrency(1))
	if err != nil {
		return sum, fmt.Errorf("call archive export: zstd encoder: %w", err)
	}
	defer func() {
		if cerr := zw.Close(); cerr != nil {
			err = errors.Join(err, fmt.Errorf("call archive export: zstd close: %w", cerr))
		}
		if ferr := bw.Flush(); ferr != nil {
			err = errors.Join(err, fmt.Errorf("call archive export: flush: %w", ferr))
		}
		sum.Counts = wk.counts
		sum.Bytes = cw.n
	}()
	enc := json.NewEncoder(zw)
	enc.SetEscapeHTML(false)

	if err := enc.Encode(header{Format: Format, Version: Version, Private: PrivateNote, Filters: wk.filters}); err != nil {
		return sum, fmt.Errorf("call archive export: header: %w", err)
	}
	if err := wk.run(ctx, func(r *Row) error {
		line, err := exportLine(r)
		if err != nil {
			return err
		}
		if err := enc.Encode(line); err != nil {
			return fmt.Errorf("call archive export: write row %s: %w", r.ID, err)
		}
		return nil
	}); err != nil {
		return sum, err
	}
	if err := wk.tallyTenants(ctx); err != nil {
		return sum, fmt.Errorf("call archive export: tenants: %w", err)
	}
	if err := enc.Encode(trailer{Trailer: true, Counts: wk.counts}); err != nil {
		return sum, fmt.Errorf("call archive export: trailer: %w", err)
	}
	return sum, nil
}

type header struct {
	Format  string  `json:"format"`
	Version int     `json:"version"`
	Private string  `json:"private"`
	Filters Filters `json:"filters"`
}

type trailer struct {
	Trailer bool   `json:"trailer"`
	Counts  Counts `json:"counts"`
}

// exportLine is the row's line: the to_jsonb columns plus the three
// decompressed contents and their hashes. A map marshals with sorted keys.
func exportLine(r *Row) (map[string]any, error) {
	var cols map[string]json.RawMessage
	if err := json.Unmarshal(r.Meta, &cols); err != nil {
		return nil, fmt.Errorf("call archive export: row %s: columns: %w", r.ID, err)
	}
	line := make(map[string]any, len(cols)+6)
	for k, v := range cols {
		line[k] = v
	}
	for _, c := range []struct {
		name string
		data []byte
	}{{"request", r.Request}, {"response", r.Response}, {"inputs", r.Inputs}} {
		line[c.name] = c.data // []byte marshals as base64, nil as null
		line[c.name+"_sha256"] = sha256Hex(c.data)
	}
	return line, nil
}

// sha256Hex is the hex digest of b, nil for nil (a NULL column).
func sha256Hex(b []byte) *string {
	if b == nil {
		return nil
	}
	sum := sha256.Sum256(b)
	s := hex.EncodeToString(sum[:])
	return &s
}

type countingWriter struct {
	w io.Writer
	n int64
}

func (c *countingWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n += int64(n)
	return n, err
}

// Package arcfile reads and writes .ctxarc files: rows of the call archive
// (context_call_archive) in a file that needs neither ctx nor a database to
// be read, that can be checked whole, and from which alone its index is made
// (issue #698). docs/ctxarc-format.md describes the format for a reader that
// is written without this code; what follows is the short form.
//
// A file is a chain of independent zstd frames over JSON lines:
//
//	frame 1      one line: the header (format, version, limits, what the
//	             fields mean, which rows the file is to hold)
//	frame 2..n   whole lines, one row each. A new frame begins with every
//	             group of rows whose scopes belong to other tenants, and
//	             after WriterOptions.FrameBytes of text
//	last frame   one line: the trailer (how many rows, a digest of their ids)
//	the seal     a skippable frame with the SHA-256 of all bytes before it
//
// `zstd -dc FILE | jq` reads it: the window of a frame is at most MaxWindow,
// the most the zstd program opens without a switch, and the seal is a frame
// every zstd reader skips. A body stands as text where it is valid UTF-8 and
// as base64 under <name>_b64 where it is not, beside a SHA-256 over its
// bytes. Nothing is blanked and nothing is left out.
//
// Version 1, what `ctx-callarchive export` wrote before, is one frame with
// every body in base64, the counts in the trailer and no seal. Read takes
// both.
//
// The zstd checksum of a frame does not cover every bit of it (a frame
// header has bits no decoder looks at), so version 2 has the seal. It guards
// against damage, not against an author: whoever can write the file can
// write its seal.
//
// Read treats a file as foreign input. What it holds in memory is bounded by
// ReaderOptions.Memory and the window, whatever the file claims; the time it
// takes grows with the text the file decompresses to.
//
// Source: https://github.com/GottZ/ctx
package arcfile

import (
	"encoding/json"
	"errors"
	"time"
)

// Format names the file format in the header line, Version the version the
// writer writes. A later version is one an older reader must refuse; a field
// more is no new version, readers pass over what they do not know.
const (
	Format  = "ctxarc"
	Version = 2
)

// Suffix is the file name ending of an archive file, IndexSuffix that of the
// index of one; the repository's .gitignore names both.
const (
	Suffix      = ".ctxarc"
	IndexSuffix = ".ctxidx"
)

// PrivateNote is the header's word to whoever finds the file.
const PrivateNote = "contains prompts and answers of real calls; do not share, do not commit"

// MaxWindow is the largest zstd window of a frame, 128 MiB, and part of the
// format. It is the limit of the zstd program, not a choice of ctx: without
// --long or --memory it refuses a frame with a larger window
// (ZSTD_WINDOWLOG_LIMIT_DEFAULT = 27). The window is where the compression
// comes from, since the same blocks stand in hundreds of prompts of a day:
// one day of 603 MB of text took 46.3 MB with a window of 8 MiB, 24.5 MB
// with 128 MiB and about 5 % less with 512 MiB (measured for #698).
const MaxWindow = 128 << 20

// DefaultFrameBytes is the text after which the writer begins a new frame,
// 512 MiB. A damaged bit costs the rest of its frame, and a frame can be read
// and copied on its own; each new one starts without the window of the one
// before. Measured for #698 on that same day (603 MB): one frame 24.5 MB, a
// new one after 512 MiB 25.7 MB (+4.8 %), after 256 MiB 27.2 MB (+11 %). A
// file does not depend on it: a reader takes frames of any length.
const DefaultFrameBytes = 512 << 20

// DefaultMemory bounds the longest line and what a reader keeps about the
// rows, 1 GiB each. It is the next power of two above the longest line the
// recorder can leave behind: it holds a row's request, inputs and headers
// within its memory account (64 MiB) and the copy of the answer within the
// same again, 128 MiB in all, and JSON writes a byte as at most six
// characters (\u0001), 768 MiB. A writer refuses a line past its limit, so a
// file it wrote is one the default reader reads.
const DefaultMemory = 1 << 30

// ErrFormat reports a file that is no .ctxarc file or of a version this
// package does not know; ErrDamaged one that does not hold what it says it
// holds; ErrMemory one whose reading would take more than
// ReaderOptions.Memory.
var (
	ErrFormat  = errors.New("not a .ctxarc file this program can read")
	ErrDamaged = errors.New("the file is damaged or not whole")
	ErrMemory  = errors.New("over the memory limit")
)

// Header is the first line of a file.
type Header struct {
	Format  string `json:"format"`
	Version int    `json:"version"`
	Private string `json:"private"`
	// CreatedAt is when the file was begun.
	CreatedAt *time.Time `json:"created_at,omitempty"`
	Archive   *Archive   `json:"archive,omitempty"`
	// CtxVersion is the ctx that wrote the file, Migration the highest
	// schema migration of the database the rows came from.
	CtxVersion string  `json:"ctx_version,omitempty"`
	Migration  int     `json:"migration,omitempty"`
	Limits     *Limits `json:"limits,omitempty"`
	// Fields says what the names of a row line mean.
	Fields map[string]string `json:"fields,omitempty"`
	// Filters is the selection an export was made with; a file without it
	// holds every row of its range.
	Filters json.RawMessage `json:"filters,omitempty"`
}

// Archive names the file among others.
type Archive struct {
	ID string `json:"id"`
	// RangeStart (inclusive, nil: no lower edge) and RangeEnd (exclusive)
	// bound created_at of the rows.
	RangeStart *time.Time `json:"range_start"`
	RangeEnd   *time.Time `json:"range_end"`
	// Part counts the files of one range, from 1: rows that came after the
	// first. Generation counts the rewrites of one part, from 1.
	Part       int `json:"part"`
	Generation int `json:"generation"`
}

// Limits is what a reader has to be ready for.
type Limits struct {
	// WindowBytes: no frame has a larger window.
	WindowBytes int64 `json:"window_bytes"`
	// LineBytes: no line is longer.
	LineBytes int64 `json:"line_bytes"`
}

// fields is Header.Fields as the writer writes it.
var fields = map[string]string{
	"*":                      "every name not listed here is a column of the table context_call_archive at the header's migration, as PostgreSQL's to_jsonb renders it (bytea as \\x hex); request_z, response_z and inputs_z are left out, their contents stand in request, response and inputs",
	"request":                "the request body as it went to the backend, as text; null: the column was NULL",
	"response":               "the answer as ctx read it, as text; null: the column was NULL",
	"inputs":                 "what the prompt was built from, as text; null: the column was NULL",
	"request_b64":            "in place of request where its bytes are not valid UTF-8: base64 (RFC 4648, padded); response_b64 and inputs_b64 likewise",
	"request_sha256":         "SHA-256 over the bytes of the request, lower-case hex; null where the request is null; response_sha256 and inputs_sha256 likewise",
	"scope_tenants":          "the tenant that owned each entry of scopes when the file was written, in the same order; null: none did",
	"log":                    "what the call's row in the LLM log says: api_key_id and consumer_id (null: called by neither); log is null when no such row is known",
	"trailer.rows":           "the number of row lines",
	"trailer.row_ids_sha256": "SHA-256 over the id of every row line in the order of the lines, each followed by a newline",
}

// trailer is the last line of a file. Version 1 has only Counts.
type trailer struct {
	Trailer bool `json:"trailer"`
	// Rows is the number of row lines, RowIDs the digest over their ids.
	Rows   *int64          `json:"rows,omitempty"`
	RowIDs string          `json:"row_ids_sha256,omitempty"`
	Counts json.RawMessage `json:"counts,omitempty"`
}

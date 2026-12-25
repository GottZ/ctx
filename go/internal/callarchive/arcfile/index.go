package arcfile

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"fmt"
	"hash"
	"io"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/klauspost/compress/zstd"
)

// IndexFormat and IndexVersion name the index in its own first fields.
const (
	IndexFormat  = "ctxidx"
	IndexVersion = 1
)

// Index says which tenants, scopes, callers and blocks the rows of a file
// name, so that a report can tell which files a request for access or
// erasure needs without opening them. It holds no content. Whatever a row
// does not say is counted under rows_without_…: a question about it cannot
// rule the file out.
type Index struct {
	Format  string `json:"format"`
	Version int    `json:"version"`

	File File `json:"file"`
	// Archive, CtxVersion, Migration and Filters are the header's.
	Archive    *Archive        `json:"archive,omitempty"`
	CtxVersion string          `json:"ctx_version,omitempty"`
	Migration  int             `json:"migration,omitempty"`
	Filters    json.RawMessage `json:"filters,omitempty"`

	Rows int64 `json:"rows"`
	// FirstRow and LastRow are the lowest and the highest created_at.
	FirstRow *time.Time `json:"first_row"`
	LastRow  *time.Time `json:"last_row"`

	// Each with the number of rows that name it. Scopes keeps an entry per
	// scope and owner.
	Scopes        []ScopeRows      `json:"scopes"`
	Tenants       map[string]int64 `json:"tenants"`
	Pipelines     map[string]int64 `json:"pipelines"`
	Sensitivities map[string]int64 `json:"sensitivities"`
	APIKeys       map[string]int64 `json:"api_keys"`
	Consumers     map[string]int64 `json:"consumers"`
	// BlockIDs are the ids of all blocks the rows name, sorted, each once.
	BlockIDs []uuid.UUID `json:"block_ids"`

	// RowsWithoutScope, RowsWithoutBlockIDs: the row names none, or has an
	// entry that names none.
	RowsWithoutScope int64 `json:"rows_without_scope"`
	// RowsWithoutTenant: a scope of the row has no owner in the file.
	RowsWithoutTenant      int64 `json:"rows_without_tenant"`
	RowsWithoutPipeline    int64 `json:"rows_without_pipeline"`
	RowsWithoutSensitivity int64 `json:"rows_without_sensitivity"`
	RowsWithoutBlockIDs    int64 `json:"rows_without_block_ids"`
	// RowsWithoutLog: who made the call is not known. RowsWithoutCaller: it
	// is known that neither an API key nor a consumer did.
	RowsWithoutLog    int64 `json:"rows_without_log"`
	RowsWithoutCaller int64 `json:"rows_without_caller"`

	// Frames are the frames that hold the rows, in the order of the file.
	Frames []Frame `json:"frames"`
}

// File is the archive file an index belongs to.
type File struct {
	Version int    `json:"version"`
	Bytes   int64  `json:"bytes"`
	SHA256  string `json:"sha256"`
	// PlainBytes is the size of the text, LongestLine of its longest line.
	PlainBytes  int64 `json:"plain_bytes"`
	LongestLine int64 `json:"longest_line"`
}

// ScopeRows counts the rows that name a scope while TenantID (nil: nobody the
// file names) owned it.
type ScopeRows struct {
	Scope    string  `json:"scope"`
	TenantID *string `json:"tenant_id"`
	Rows     int64   `json:"rows"`
}

// Frame is one frame of rows: bytes [Offset, Offset+Bytes) of the file are a
// zstd file of their own.
type Frame struct {
	Offset     int64 `json:"offset"`
	Bytes      int64 `json:"bytes"`
	PlainBytes int64 `json:"plain_bytes"`
	Rows       int64 `json:"rows"`
	// Tenants own the scopes of its rows, sorted; RowsWithoutTenant counts
	// the rows with a scope nobody owns.
	Tenants           []string `json:"tenants"`
	RowsWithoutTenant int64    `json:"rows_without_tenant"`
}

// indexer makes an Index out of rows: the writer's while it writes, the
// reader's while it reads.
type indexer struct {
	x      Index
	mem    meter
	ids    map[uuid.UUID]struct{}
	blocks map[uuid.UUID]struct{}
	scopes map[[2]string]int64
	rowIDs hash.Hash
	// known are the tenants of the open frame.
	known map[string]struct{}
}

func newIndexer(limit int64) *indexer {
	return &indexer{
		x: Index{Format: IndexFormat, Version: IndexVersion, Tenants: map[string]int64{}, Pipelines: map[string]int64{},
			Sensitivities: map[string]int64{}, APIKeys: map[string]int64{}, Consumers: map[string]int64{}, Frames: []Frame{}},
		mem: meter{limit: limit}, ids: map[uuid.UUID]struct{}{}, blocks: map[uuid.UUID]struct{}{},
		scopes: map[[2]string]int64{}, rowIDs: sha256.New(), known: map[string]struct{}{},
	}
}

func (ix *indexer) header(h *Header) {
	ix.x.File.Version = h.Version
	ix.x.Archive, ix.x.CtxVersion, ix.x.Migration, ix.x.Filters = h.Archive, h.CtxVersion, h.Migration, h.Filters
}

// line books the text of one line of any kind.
func (ix *indexer) line(n int) {
	ix.x.File.PlainBytes += int64(n)
	ix.x.File.LongestLine = max(ix.x.File.LongestLine, int64(n))
}

// row books r, a line of n bytes, in the index and in its frame f.
func (ix *indexer) row(r *Row, n int, f *Frame) error {
	if _, twice := ix.ids[r.id]; twice {
		return fmt.Errorf("the id %s stands in the file twice", r.id)
	}
	ix.ids[r.id] = struct{}{}
	if a := ix.x.Archive; a != nil && (a.RangeStart != nil && r.createdAt.Before(*a.RangeStart) || a.RangeEnd != nil && !r.createdAt.Before(*a.RangeEnd)) {
		return fmt.Errorf("created_at %s lies outside the range of the file", r.createdAt.Format(time.RFC3339Nano))
	}
	if err := ix.mem.take(entryBytes); err != nil {
		return err
	}
	ix.rowIDs.Write([]byte(r.id.String() + "\n"))
	x := &ix.x
	x.Rows++
	ix.line(n)
	f.Rows++
	f.PlainBytes += int64(n)
	if at := r.createdAt.UTC(); x.FirstRow == nil {
		x.FirstRow, x.LastRow = &at, &at
	} else if at.Before(*x.FirstRow) {
		x.FirstRow = &at
	} else if at.After(*x.LastRow) {
		x.LastRow = &at
	}

	if len(r.blockIDs) == 0 || r.blockUnknown {
		x.RowsWithoutBlockIDs++
	}
	for _, id := range r.blockIDs {
		if err := add(ix, ix.blocks, id, 0); err != nil {
			return err
		}
	}
	for _, c := range []struct {
		value   *string
		in      map[string]int64
		without *int64
	}{{r.pipeline, x.Pipelines, &x.RowsWithoutPipeline}, {r.sensitivity, x.Sensitivities, &x.RowsWithoutSensitivity}} {
		if c.value == nil {
			*c.without++
		} else if err := count(ix, c.in, *c.value, len(*c.value)); err != nil {
			return err
		}
	}
	if err := ix.owners(r, f); err != nil {
		return err
	}
	if r.Log == nil {
		x.RowsWithoutLog++
		return nil
	}
	if r.Log.APIKeyID == "" && r.Log.ConsumerID == "" {
		x.RowsWithoutCaller++
	}
	if id := r.Log.APIKeyID; id != "" {
		if err := count(ix, x.APIKeys, id, len(id)); err != nil {
			return err
		}
	}
	if id := r.Log.ConsumerID; id != "" {
		return count(ix, x.Consumers, id, len(id))
	}
	return nil
}

// owners books the row's scopes and who owns them.
func (ix *indexer) owners(r *Row, f *Frame) error {
	x := &ix.x
	if len(r.scopes) == 0 || slices.Contains(r.scopes, "") {
		x.RowsWithoutScope++
	}
	pairs := map[[2]string]bool{}
	tenants, unowned := tenantsOf(r.ScopeTenants)
	for i, s := range r.scopes {
		p := [2]string{s, ""}
		if r.ScopeTenants != nil {
			p[1] = r.ScopeTenants[i]
		}
		if pairs[p] {
			continue // the row names the scope twice
		}
		pairs[p] = true
		if err := count(ix, ix.scopes, p, len(s)+len(p[1])); err != nil {
			return err
		}
	}
	if unowned {
		x.RowsWithoutTenant++
		f.RowsWithoutTenant++
	}
	if f.Rows == 1 {
		clear(ix.known)
	}
	for _, t := range tenants {
		if err := count(ix, x.Tenants, t, len(t)); err != nil {
			return err
		}
		if err := add(ix, ix.known, t, len(t)); err != nil {
			return err
		}
	}
	return nil
}

// tenantsOf are the owners of a row's scopes, sorted, each once; unowned: at
// least one scope has none the row names.
func tenantsOf(scopeTenants []string) (tenants []string, unowned bool) {
	unowned = len(scopeTenants) == 0
	for _, t := range scopeTenants {
		if t == "" {
			unowned = true
		} else {
			tenants = append(tenants, t)
		}
	}
	slices.Sort(tenants)
	return slices.Compact(tenants), unowned
}

// TenantGroup names the group of the rows whose scopes have these owners
// (Row.ScopeTenants). A caller hands the writer the rows of one group after
// the other.
func TenantGroup(scopeTenants []string) string {
	tenants, unowned := tenantsOf(scopeTenants)
	return fmt.Sprint(unowned, strings.Join(tenants, ","))
}

// count adds one row to key and books a new key with n bytes of text.
func count[K comparable](ix *indexer, in map[K]int64, key K, n int) error {
	in[key]++
	if in[key] > 1 {
		return nil
	}
	return ix.mem.take(entryBytes + n)
}

func add[K comparable](ix *indexer, in map[K]struct{}, key K, n int) error {
	if _, ok := in[key]; ok {
		return nil
	}
	in[key] = struct{}{}
	return ix.mem.take(entryBytes + n)
}

// frame books a finished frame; its tenants are booked as its rows name them.
func (ix *indexer) frame(f Frame) error {
	f.Tenants = slices.AppendSeq([]string{}, maps.Keys(ix.known))
	slices.Sort(f.Tenants)
	ix.x.Frames = append(ix.x.Frames, f)
	return ix.mem.take(entryBytes)
}

// finish is the index of a file of n bytes with the digest sum.
func (ix *indexer) finish(n int64, sum []byte) *Index {
	x := &ix.x
	x.File.Bytes, x.File.SHA256 = n, hex.EncodeToString(sum)
	x.BlockIDs = slices.SortedFunc(maps.Keys(ix.blocks), func(a, b uuid.UUID) int { return bytes.Compare(a[:], b[:]) })
	if x.BlockIDs == nil {
		x.BlockIDs = []uuid.UUID{}
	}
	x.Scopes = make([]ScopeRows, 0, len(ix.scopes))
	for _, p := range slices.SortedFunc(maps.Keys(ix.scopes), func(a, b [2]string) int { return slices.Compare(a[:], b[:]) }) {
		s := ScopeRows{Scope: p[0], Rows: ix.scopes[p]}
		if p[1] != "" {
			s.TenantID = &p[1]
		}
		x.Scopes = append(x.Scopes, s)
	}
	return x
}

// WriteFile writes the index as one line of JSON in one zstd frame, the form
// of a .ctxidx file: `zstd -dc FILE | jq` reads it.
func (x *Index) WriteFile(w io.Writer) error {
	enc, err := zstd.NewWriter(w, zstd.WithEncoderLevel(zstd.SpeedBestCompression), zstd.WithEncoderConcurrency(1))
	if err != nil {
		return err
	}
	if err := x.WriteJSON(enc); err != nil {
		_ = enc.Close()
		return err
	}
	return enc.Close()
}

// WriteJSON writes the index as one line of JSON, piece by piece.
func (x *Index) WriteJSON(w io.Writer) error {
	return jsonv2.MarshalEncode(jsontext.NewEncoder(w), x, jsonv2.Deterministic(true))
}

package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/GottZ/ctx/internal/pgxdb"
)

// PackMark is context_blocks.pack (migration 219): the mark of a block an
// import took from a pack, written whole by the import and by nothing else
// (trg_block_a_pack sets the column back for every other statement). A block
// that is no such block has none.
type PackMark struct {
	// ID, Name, Version and Source are the pack's, as the manifest of the
	// version the block was last written from gives them, and ManifestSHA256
	// is the hash of that manifest.
	ID             string `json:"id"`
	Name           string `json:"name,omitempty"`
	Version        int64  `json:"version,omitempty"`
	Source         string `json:"source,omitempty"`
	ManifestSHA256 string `json:"manifest_sha256,omitempty"`
	// Trust is the level the operator gave the pack at import: PackUntrusted
	// or PackTrusted. Read it with Held, never by comparing it.
	Trust string `json:"trust"`
	// BlockSHA256 is the hash of the block's file in the pack, as the manifest
	// lists it: it says whether a later version of the pack changed the block.
	// RowSHA256 is the hash of the row as the import stored it: it says
	// whether the copy here was edited since. They cover different things,
	// because the stored row need not be the file.
	BlockSHA256 string `json:"block_sha256,omitempty"`
	RowSHA256   string `json:"row_sha256,omitempty"`
}

// The two levels of PackMark.Trust.
const (
	// PackUntrusted: the block is foreign text. It is of the type `pack` and
	// no client writes it.
	PackUntrusted = "untrusted"
	// PackTrusted: the block keeps the type the pack gave it and is an
	// ordinary block of that type, editable here, with the mark kept on it.
	PackTrusted = "trusted"
)

// Held reports whether the block is held as untrusted: it carries a mark, and
// the mark's level is anything but PackTrusted. That is the reading of
// packHeldSQL and of the trigger, so the three cannot disagree about a mark
// written past the trigger: what is not exactly trusted is held. A nil mark
// holds nothing.
func (m *PackMark) Held() bool {
	return m != nil && m.Trust != PackTrusted
}

// packMarkCol is the select expression of Block.Pack: the column as it is,
// NULL for a block without a mark.
const packMarkCol = `pack`

// scanPackMark decodes the column into a mark, nil for NULL. A document that
// is no object of the mark's shape decodes to a mark without a level, which
// Held reads as held: a mark this package cannot read is not read as trusted.
func scanPackMark(raw []byte) *PackMark {
	if raw == nil {
		return nil
	}
	m := &PackMark{}
	if err := json.Unmarshal(raw, m); err != nil {
		return &PackMark{}
	}
	return m
}

// ErrPackProtected is the refusal of a client write to a block an import holds
// as untrusted (migration 219): the write would replace, edit, archive or
// supersede it, or hang a block under it. A sentinel for the reason
// ErrProvenanceProtected is one: the write surfaces answer it as 403
// pack_protected and not as the 500 of an unexpected store error.
var ErrPackProtected = errors.New("store: block is held from a pack as untrusted — not client-writable")

// packHeldSQL is PackMark.Held over a row of context_blocks: the row carries a
// mark whose level is not exactly trusted. Never NULL, whatever the column
// holds, so it can stand negated in a WHERE (a NULL there would turn every
// block without a mark into a miss). The column is unqualified for the by-id
// statements; conflictRowPackHeldSQL is the same test on the row an upsert
// meets.
const (
	packHeldSQL            = `(pack IS NOT NULL AND pack->>'trust' IS DISTINCT FROM '` + PackTrusted + `')`
	conflictRowPackHeldSQL = `(context_blocks.pack IS NOT NULL AND context_blocks.pack->>'trust' IS DISTINCT FROM '` + PackTrusted + `')`
)

// packHeldOf is packHeldSQL on the row a statement names by alias, for a
// statement that joins the blocks table under one.
func packHeldOf(alias string) string {
	return `(` + alias + `.pack IS NOT NULL AND ` + alias + `.pack->>'trust' IS DISTINCT FROM '` + PackTrusted + `')`
}

// notServerHeldSQL is what a by-id client write excludes in its WHERE: a block
// carrying the derived layer's provenance, and a block an import holds as
// untrusted. Both are the server's, and both are decided inside the statement
// and not in a read ahead of it. A block of a pack imported as trusted is not
// excluded: it is edited like any block, and its mark stays, because no
// statement of a client names the column.
const notServerHeldSQL = `(` + notDerivedSQL + ` AND NOT ` + packHeldSQL + `)`

// serverHeldReason names which of the two exclusions of notServerHeldSQL a
// row falls under, for the statements that read both after a write found no
// row: ErrPackProtected, ErrProvenanceProtected, or nil for a row neither
// holds.
func serverHeldReason(derivative, packHeld bool) error {
	switch {
	case packHeld:
		return ErrPackProtected
	case derivative:
		return ErrProvenanceProtected
	}
	return nil
}

// PackHeldIDs reports which of the given blocks an import holds as untrusted:
// the second anchor of the untrusted framing of a query's sources, beside the
// block's type (handler.sourceUntrusted). The type alone would lose the
// framing where the registry row of `pack` is not the shipped one. One
// primary-key read over the final source ids, for the reason UntrustedOrigins
// gives. The ids come out of the caller's scope-filtered retrieval; the
// statement returns nothing else about them.
func PackHeldIDs(ctx context.Context, q pgxdb.Querier, ids []string) (map[string]bool, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	rows, err := q.Query(ctx,
		`SELECT id::text FROM context_blocks WHERE id = ANY($1::uuid[]) AND `+packHeldSQL, ids)
	if err != nil {
		return nil, fmt.Errorf("store: pack held ids: %w", err)
	}
	defer rows.Close()
	out := make(map[string]bool)
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("store: pack held ids: %w", err)
		}
		out[id] = true
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: pack held ids: %w", err)
	}
	return out, nil
}

package store

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
)

// CanonicalWrite is the canonical form of a staged LLM-path write (F6-C6
// D-W2). Its canonical JSON serialization is BOTH the server-held payload
// stored in context_pending_writes (089) AND the sole input of PayloadHash —
// the confirm call selects by hash and can alter nothing.
//
// Canonicalization contract (flat canonics per rejected finding D1-m3):
//   - Field order is fixed by this struct's declaration order (encoding/json
//     emits struct fields in declaration order — deterministic).
//   - Tags are SORTED (a copy; plan §payload_hash "tags(sorted)"). Tag order
//     is not semantic for a block, so the staged execute writes the sorted set.
//   - Metadata map keys are sorted by encoding/json itself (maps marshal in
//     sorted key order, recursively) — no hand-rolled walker needed.
//   - The hash BINDS the resolved post-gate sensitivity (value + manual +
//     detector, and the floor of a web-chat write): a confirm can never
//     execute under a lower classification than the card promised, and only a
//     web-chat write whose conversation rose since under a higher one
//     (SensitivityFloor).
//
// JSONB lesson (D-W1, pending_write_integration_test.go): the hash is formed
// over THIS client-side canonical serialization, NEVER over bytes read back
// from the JSONB column — JSONB normalizes key order and whitespace, so a
// rehash of the stored column would not reproduce the staged hash.
type CanonicalWrite struct {
	Op string `json:"op"` // 'store' | 'update' | 'blob_store' | 'blob_link' | 'archive'
	// ID names the row this op writes: for 'update' and 'archive' a block, for
	// 'blob_link' (W02-10) a blob. One field for both, deliberately — a second id field
	// would have to be omitempty as well and would leave two ways to spell the
	// same thing, which the canonicalization contract cannot afford.
	ID       string `json:"id,omitempty"`
	Scope    string `json:"scope"` // resolved write scope (post scope-gate)
	Category string `json:"category"`
	Title    string `json:"title"`
	Content  string `json:"content"`
	// Tags are normalized to sorted order by Canonical(); keep the field
	// private to normalization — construct via struct literal, hash via
	// Canonical()/PayloadHash.
	Tags     []string       `json:"tags,omitempty"`
	Metadata map[string]any `json:"metadata,omitempty"`
	// Resolved post-gate sensitivity intent (mirrors store.SensitivityWrite —
	// all three components feed UpsertBlock and are therefore hash-bound).
	Sensitivity       string `json:"sensitivity"`
	SensitivityManual bool   `json:"sensitivity_manual"`
	SensitivityDetect bool   `json:"sensitivity_detector"`
	Type              string `json:"type,omitempty"` // explicit block type ('' = auto-classify)

	// Update form only (op 'update', D-W6a) — both omitempty, so every
	// existing op 'store' hash stays byte-identical.
	//
	// UpdateFields is the authoritative SET of fields this update writes
	// (sorted by Canonical(), like Tags). It disambiguates "clear
	// tags/metadata" (field listed, value empty — omitempty drops the empty
	// value from the JSON) from "leave unchanged" (field not listed). The
	// confirm execute rebuilds UpdateBlockData from THIS list, never from
	// value presence.
	UpdateFields []string `json:"update_fields,omitempty"`
	// BaseUpdatedAt pins the block state the staged card was rendered against
	// (TOCTOU guard, D1-M3; op 'archive' binds it too): context_blocks.updated_at
	// at stage time, UTC/RFC3339Nano. The confirm rejects — without consuming the token —
	// when the block's updated_at no longer matches (lost-update protection).
	BaseUpdatedAt string `json:"base_updated_at,omitempty"`

	// Blob form only (op OpBlobStore, W02-8) — all three omitempty and
	// appended last, so every existing 'store'/'update' canonicalization keeps
	// its exact bytes and every payload_hash a client already holds stays
	// confirmable.
	//
	// Data is the DECODED payload; encoding/json renders a []byte as base64,
	// which makes the canonical form deterministic without a second encoding
	// decision here. The hash therefore binds the payload itself — a confirm
	// can no more alter the bytes than it can alter a block's content.
	Filename string `json:"filename,omitempty"`
	MimeType string `json:"mime_type,omitempty"`
	Data     []byte `json:"data,omitempty"`

	// The blob-to-block edge (W02-10), carried by op OpBlobStore (phase 1 with
	// an already-known block) AND op OpBlobLink (phase 2, where it is the whole
	// payload). LAST field and omitempty, so every 'store'/'update'/'blob_store'
	// canonicalization written before this wave keeps its exact bytes and every
	// payload_hash a client already holds stays confirmable.
	ContextBlockID string `json:"context_block_id,omitempty"`

	// Supersedes (op 'store', issue #197): the block the staged write
	// declares to supersede, as the staging call named it. LAST field and
	// omitempty, so every canonicalization written before it keeps its exact
	// bytes and every payload_hash a client already holds stays confirmable.
	Supersedes string `json:"supersedes,omitempty"`

	// Items (op OpStoreBatch, issue #211) are the writes of a staged batch,
	// each in the form a staged op 'store' has. The hash over the batch binds
	// every item, its order and its resolved scope and sensitivity: a confirm
	// can no more drop, add or alter an item than alter a single write. LAST
	// field and omitempty, so every canonicalization written before it keeps
	// its exact bytes and every payload_hash a client already holds stays
	// confirmable.
	Items []CanonicalWrite `json:"items,omitempty"`

	// MetadataMerge (op 'update', issue #406) is the staged update's merge
	// object, listed in UpdateFields as "metadata_merge": a key with a value is
	// set, a key with null removed. It stays a merge — the confirm merges it into
	// the metadata as it is then — because a server-side writer may set a key
	// without moving updated_at (a guard pass does), which the BaseUpdatedAt pin
	// cannot see and a stage-time replacement object would write back away. An
	// update's edits, by contrast, are staged as the Content they resolve to.
	// LAST field and omitempty, so every canonicalization written before it
	// keeps its exact bytes and every payload_hash a client already holds stays
	// confirmable.
	MetadataMerge map[string]any `json:"metadata_merge,omitempty"`

	// SensitivityFloor (ops 'store' and 'update' of the web chat, issue #750)
	// is the level the write leaves its block at at least: that of the
	// conversation it was written from, or a higher one the model named.
	// ChatSession is that conversation, whose level the confirm reads again:
	// the higher of the two holds. LAST fields and omitempty, so every
	// canonicalization of another surface keeps its exact bytes.
	SensitivityFloor string `json:"sensitivity_floor,omitempty"`
	ChatSession      string `json:"chat_session,omitempty"`
}

// OpStoreBatch is the sixth staged op (issue #211): an all-or-none batch of
// store writes (MCP store_batch). The confirm executes it through
// UpsertBlocks, one transaction for every item. Its Scope is the first scope
// in sorted order among the items' scopes (the row column is one scope); the
// confirm re-validates every item's own scope.
const OpStoreBatch = "store_batch"

// OpBlobStore is the third staged op (W02-8), beside 'store' and 'update'.
// context_pending_writes.op is a free TEXT column, so the value needs no
// migration; what it does need is to be spelled in ONE place, because the
// stage site, the tamper check and the execute arm all compare against it.
const OpBlobStore = "blob_store"

// OpBlobLink is the fourth staged op (W02-10): phase 2 of the two-phase blob
// write. Its canonical form is ID (the blob), Scope (the blob's own scope,
// resolved at stage time) and ContextBlockID — no payload, because the payload
// crossed the wire in phase 1 and a link must never move it again.
const OpBlobLink = "blob_link"

// OpArchive is the fifth staged op (issue #201): the MCP archive tool of a
// confirm_writes key. It carries no new field — ID (the block), Scope (the
// block's scope at stage time) and BaseUpdatedAt (the drift pin op 'update'
// already binds) are the whole payload — so every hash of the other ops keeps
// its bytes. The execute is store.DeleteBlock, the same statement the direct
// tool and REST manage delete run.
const OpArchive = "archive"

// Canonical returns the canonical JSON bytes of the write: fixed field order,
// sorted tags and update_fields (input slices untouched), metadata keys
// sorted by encoding/json. These bytes are what gets staged as the
// server-held payload.
func (c CanonicalWrite) Canonical() ([]byte, error) {
	b, err := json.Marshal(c.normalized())
	if err != nil {
		return nil, fmt.Errorf("canonical write: marshal: %w", err)
	}
	return b, nil
}

// normalized is the write with tags and update_fields sorted, the items of a
// batch normalized the same way (copies; the input slices stay untouched).
func (c CanonicalWrite) normalized() CanonicalWrite {
	if len(c.Tags) > 0 {
		sorted := make([]string, len(c.Tags))
		copy(sorted, c.Tags)
		sort.Strings(sorted)
		c.Tags = sorted
	}
	if len(c.UpdateFields) > 0 {
		sorted := make([]string, len(c.UpdateFields))
		copy(sorted, c.UpdateFields)
		sort.Strings(sorted)
		c.UpdateFields = sorted
	}
	if len(c.Items) > 0 {
		items := make([]CanonicalWrite, len(c.Items))
		for i, it := range c.Items {
			items[i] = it.normalized()
		}
		c.Items = items
	}
	return c
}

// PayloadHash returns sha256(canonical) as lowercase hex plus the canonical
// bytes themselves, so stage sites hash and store the SAME serialization in
// one call (never hash one thing and store another).
func (c CanonicalWrite) PayloadHash() (hash string, canonical []byte, err error) {
	canonical, err = c.Canonical()
	if err != nil {
		return "", nil, err
	}
	sum := sha256.Sum256(canonical)
	return hex.EncodeToString(sum[:]), canonical, nil
}

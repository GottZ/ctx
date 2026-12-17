// The import write path of ctx-pack/1 (the lifecycle update/removal mechanics
// live in pack_import_state.go).
//
// This file is the ONE place in the tree that writes the pack mark
// (metadata.pack_name/pack_uuid/pack_version/pack_id/pack_sha256/
// pack_manifest_sha256, migration 204) and type_name='pack'. Every client
// write path drops those keys (stripPackKeys) and packGateSQL refuses a client
// upsert onto a row that carries them — so the mark is server-owned by
// construction, and this statement is the seam the pack write-gate comment on
// packGateSQL names ("the seam is a badge there").
//
// It is deliberately NOT the batch upsert (store.UpsertBlocks): that path
// exists for callers and carries the client gates (provenance, retype, the
// pack gate itself). An import writes blocks an operator filed from a foreign
// pack: its identity rule is "the row of THIS pack, or nothing", its metadata
// is the mark, its type is forced, its sensitivity is the operator's, and its
// budget is booked per written block in the same transaction.
//
// identity: a block is recognised by (pack_uuid, pack_id) inside the scope,
// live OR archived — never by (category, title) alone. The mark's display name
// (pack_name) is not identity; a title or category change in N+1 is an update
// of the same row, not a new row beside an orphan. (category, title) is
// consulted only to find a collision when a pack_id is new or moved: a client
// block or a foreign pack holding that slot refuses the block, it is never
// Archived rows of an adopted predecessor (same name, another
// uuid) and archived rows of THIS pack_uuid are not conflicts. A live row of
// this pack_uuid under another pack_id on the target slot depends on the
// manifest of the open import: if that pack_id is NOT in the manifest at all
// (the slot was abandoned between identities, N{a} → N+1{b}) the holder is
// archived in the same window transaction (evict, bound to the expected
// pack_id); if its pack_id IS in the manifest it is a peer of the same update:
// inside this window peers park on a temporary title first (swap/chain,
// two-phase); outside this window the peer is archived bound to its pack_id
// unless it already carries this manifest's state (its own window
// is done — then it stays live and the hold is refused cleanly). A peer in this
// window that does not move (unchanged/refused) refuses the hold.
//
// Every imported block passes the server's G40
// detector over content, title, tags and category. A hit only ever RAISES the
// block to credentials with sensitivity_source='pattern' and the secret-free
// detector verdict in metadata — it can never lower the operator's level.
package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/packfmt"
	"github.com/GottZ/ctx/internal/pgxdb"
	"github.com/GottZ/ctx/internal/sensitivity"
)

// ErrPackImportSlotLost — a row this window had locked changed under it before
// the write (its slot holder was archived, its identity was parked or rewritten
// by another writer). The window transaction rolls back and the handler answers
// 409 write_conflict, never 500.
//
// Defensive path: the lock pass holds every target row — identity
// row, conflict row, evict target, in-window peer and outside-window peer — in
// FOR NO KEY UPDATE in this same transaction, and evict targets (pack_id not in
// the manifest) are disjoint from peers (pack_id in the manifest). The bound
// UPDATEs (evict/archive/park, RowsAffected != 1) and the ErrNoRows update
// branch therefore have no reachable trigger under PostgreSQL isolation today;
// they exist so a vanished row is a retryable 409 write_conflict, never a 500.
// The handler pin for the class lives in pack_import_errcode_test.go, and the
// bound updates are covered indirectly by every swap/chain test.
var ErrPackImportSlotLost = errors.New("store: pack import: a slot changed while the window wrote")

// importManifestFileRe reads the pack_id out of a manifest file name
// (blocks/NNNN-<id>.md, the packfmt rule).
var importManifestFileRe = regexp.MustCompile(`^blocks/[0-9]{4}-(.+)\.md$`)

// The outcomes of one imported block ("je Block
// created · updated · unchanged (Hash gleich) · refused mit Grund";
// adds "archived" — a block of N missing in N+1 — and "reactivated" — an
// archived mark of the same pack_uuid coming back to live WITHOUT an INSERT).
const (
	ImportCreated     = "created"
	ImportUpdated     = "updated"
	ImportUnchanged   = "unchanged"
	ImportArchived    = "archived"
	ImportReactivated = "reactivated"
	ImportRefused     = "refused"
)

// The reasons a block of an import window is refused. Each one is a row the
// import may not touch, decided on the locked row inside the transaction.
const (
	// ImportReasonForeignPack — the slot is held by a block marked with
	// ANOTHER pack name or uuid. begin refuses a scope whose marked blocks
	// disagree, so this is the window-time half of the same rule (a block
	// marked by a concurrent import, or a row a client could never have made).
	ImportReasonForeignPack = "identity_owned_by_another_pack"
	// ImportReasonClientBlock — the slot is held by a live block WITHOUT the
	// mark: a block a person or a client wrote. The import never replaces
	// client content, on any path.
	ImportReasonClientBlock = "identity_claimed_by_client"
	// ImportReasonArchived — a slot is held by an archived block without a
	// matching mark (or without any mark). The lifecycle path revives an archived row only
	// when (pack_uuid, pack_id) matches; anything else stays refused.
	ImportReasonArchived = "identity_claimed_by_archived"
	// ImportReasonIdentityConflict — another LIVE row carries this pack_uuid
	// and the SAME pack_id on the target slot. An identity is (pack_uuid,
	// pack_id); two live rows of one pack_id make the lookup ambiguous (the
	// partial unique index covers only live rows, the mark lookup covers
	// archived ones too). Archived rows of this pack_uuid, and a live row
	// under ANOTHER pack_id that is NOT in the manifest (a slot move
	// N{a}→N+1{b}), are not conflicts: the archived row is ignored, the live
	// abandoned holder is archived in this window before the new identity
	// takes the slot. A live holder whose pack_id IS in the manifest and not
	// moving in this write is refused with this reason (a peer of another
	// window), never evicted.
	ImportReasonIdentityConflict = "identity_claimed_by_another_block"
	// ImportReasonTagCap — a tag over store.MaxTagBytes. packfmt applies the
	// same cap, so a window that passed verification cannot hit this; it stays
	// as the fail-closed answer of the write path itself.
	ImportReasonTagCap = "tag_over_cap"
)

// PackMark is the server-owned mark every imported block carries (migration
// 204). Name and UUID are the pack identity, Version the manifest version,
// ManifestSHA256 the root hash of the blocks array (rule 4) — the
// value a later update compares to prove it sees the same block list.
type PackMark struct {
	Name           string
	UUID           string
	Version        int
	ManifestSHA256 string
}

// ImportBlock is one block of a window, already verified against the manifest
// by packfmt (the handler verifies before it calls here): File is the manifest
// entry's file name, SHA256 the hash the manifest lists for it, PackID the
// pack-local id from the frontmatter, and the rest the fields the block's
// frontmatter and content carry.
type ImportBlock struct {
	File     string
	SHA256   string
	PackID   string
	Category string
	Title    string
	Content  string
	Tags     []string
	Scope    string
}

// ImportResult is one block's outcome. Block is the written row for created,
// updated and reactivated; nil for unchanged (ExistingID names the row it
// matches) and for refused (Reason says why).
type ImportResult struct {
	File       string
	Action     string
	Reason     string
	Block      *Block
	ExistingID string
}

// importHold is what the lock pass learned about one block: the row it found
// by (pack_uuid, pack_id) (rowID "" and hadRow false for a fresh identity),
// whether that row is archived (reactivated, not created), whether it already
// holds exactly what the window writes (unchanged), the refusal of a slot the
// import may not touch, and the metadata an update merges the mark into.
type importHold struct {
	rowID             string
	hadRow            bool
	archivedIdentity  bool
	refusal           string
	unchanged         bool
	metadata          map[string]any
	sensitivity       string
	sensitivitySource string
	scope             string
	// evictID is a live row of THIS pack_uuid under ANOTHER pack_id sitting on
	// the target slot that is NOT part of this manifest: writeImportBlock
	// archives it in the same transaction before the new identity takes the
	// slot. evictPackID binds the eviction to the expected holder. "" when none.
	evictID     string
	evictPackID string
	// peerID is a live row of this pack_uuid holding the target slot whose
	// pack_id IS in the manifest — a mover of the same update. Inside this
	// window its hold gets parked to a temporary title before the final writes
	// (two-phase slot swap/chain). Outside this window the peer is archived
	// bound to archivePeerPackID unless it already carries this
	// manifest's state (peerDone — its own window is done, then refuse).
	peerID          string
	peerPackID      string
	peerDone        bool
	archivePeerID   string
	archivePeerPack string
}

// resolveImportPeers turns the slot-holder decisions of the lock pass into one
// plan: a hold whose target slot is held by a live mover of the SAME manifest
// inside this window is parked two-phase; a peer outside this window is
// archived bound to its pack_id (its own window will reactivate it), unless it
// already carries this manifest's state (peerDone) or is itself not movable in
// this window — then the hold is refused cleanly instead of colliding in the
// write loop or silently archiving a completed block. A fixed point because
// refusing one peer can remove it from the movable set another hold depended on.
func resolveImportPeers(holds []importHold) {
	inWindow := make(map[string]bool, len(holds))
	movable := make(map[string]bool, len(holds))
	for i := range holds {
		h := &holds[i]
		if h.rowID != "" {
			inWindow[h.rowID] = true
		}
		if h.action() == ImportUpdated {
			movable[h.rowID] = true
		}
	}
	for {
		changed := false
		for i := range holds {
			h := &holds[i]
			if h.refusal != "" || h.peerID == "" {
				continue
			}
			if !inWindow[h.peerID] {
				if h.peerDone {
					h.refusal = ImportReasonIdentityConflict
					h.peerID = ""
					delete(movable, h.rowID)
					changed = true
					continue
				}
				h.archivePeerID, h.archivePeerPack = h.peerID, h.peerPackID
				h.peerID = ""
				continue
			}
			if movable[h.peerID] {
				continue
			}
			h.refusal = ImportReasonIdentityConflict
			h.peerID = ""
			delete(movable, h.rowID)
			changed = true
		}
		if !changed {
			return
		}
	}
}

// parkImportPeers parks every live row another hold of this window waits for
// (the peerID of a surviving hold) on a unique temporary title, freeing its
// (category, title) slot for the write that takes it over. The final UPDATE of
// its own block then writes the real category and title. The temporary title
// carries a fresh random uuid: the old deterministic
// "pack-import-park-<row uuid>" was readable and a client block could occupy
// it, rolling the whole window back on uq_context_category_title_scope.
// Parked rows were locked FOR NO KEY UPDATE in the lock pass; the UPDATE is
// bound to the held row (NOT is_archived) and reports ErrPackImportSlotLost if
// it vanished.
func parkImportPeers(ctx context.Context, tx pgx.Tx, holds []importHold) error {
	seen := make(map[string]bool, len(holds))
	for i := range holds {
		h := &holds[i]
		if h.refusal != "" || h.peerID == "" || seen[h.peerID] {
			continue
		}
		seen[h.peerID] = true
		tag, err := tx.Exec(ctx,
			`UPDATE context_blocks
			    SET title = 'pack-import-park-' || gen_random_uuid()::text, updated_at = now()
			  WHERE id = $1::uuid AND NOT is_archived`,
			h.peerID)
		if err != nil {
			if _, slot := blockIdentityViolation(err); slot {
				return fmt.Errorf("%w: park slot %s: %w", ErrPackImportSlotLost, h.peerID, err)
			}
			return fmt.Errorf("store: pack import: park slot %s: %w", h.peerID, err)
		}
		if tag.RowsAffected() != 1 {
			return fmt.Errorf("%w: park %s", ErrPackImportSlotLost, h.peerID)
		}
	}
	return nil
}

// archiveImportPeers archives every live peer outside this window that another
// surviving hold of the window takes the slot from. The UPDATE
// is bound to id, scope, pack_uuid and pack_id and to NOT is_archived: the row
// was locked FOR NO KEY UPDATE in the lock pass, so RowsAffected != 1 is the
// defensive ErrPackImportSlotLost (409 write_conflict), never a silent miss.
// The peer's own window finds the archived row by (pack_uuid, pack_id) and
// reactivates it with its new title/content.
func archiveImportPeers(ctx context.Context, tx pgx.Tx, mark PackMark, holds []importHold) error {
	seen := make(map[string]bool, len(holds))
	for i := range holds {
		h := &holds[i]
		if h.refusal != "" || h.archivePeerID == "" || seen[h.archivePeerID] {
			continue
		}
		seen[h.archivePeerID] = true
		tag, err := tx.Exec(ctx,
			`UPDATE context_blocks
			    SET is_archived = true, updated_at = now()
			  WHERE id = $1::uuid AND scope = $2 AND NOT is_archived
			    AND metadata->>'`+packUUIDKey+`' = $3
			    AND metadata->>'`+packIDKey+`' = $4`,
			h.archivePeerID, h.scope, mark.UUID, h.archivePeerPack)
		if err != nil {
			return fmt.Errorf("store: pack import: archive peer %s: %w", h.archivePeerID, err)
		}
		if tag.RowsAffected() != 1 {
			return fmt.Errorf("%w: archive peer %s", ErrPackImportSlotLost, h.archivePeerID)
		}
	}
	return nil
}

// importManifestHashes maps the pack_id of each manifest entry to its block
// file sha256. The handler already holds the decoded manifest (imp.Manifest)
// and passes it in; the import transaction only checks that the open import
// row still carries that manifest root (loadImportManifestBinding), so the
// whole manifest is not JSON-decoded once per window any more;
// before, windows=blocks meant an O(n²) parse bounded by MaxBlocks=1000.
func importManifestHashes(manifest []packfmt.ManifestEntry) map[string]string {
	hashes := make(map[string]string, len(manifest))
	for _, e := range manifest {
		if m := importManifestFileRe.FindStringSubmatch(e.File); m != nil {
			hashes[m[1]] = e.SHA256
		}
	}
	return hashes
}

// loadImportManifestBinding verifies inside the transaction that the open
// import row is still the one whose manifest root this window verified. A
// concurrent begin that changed the manifest (or another scope/uuid) answers
// ErrPackImportState instead of classifying slots against a different manifest
// than the caller passed.
func loadImportManifestBinding(ctx context.Context, tx pgx.Tx, mark PackMark, scope string) error {
	var one int
	err := tx.QueryRow(ctx,
		`SELECT 1 FROM pack_imports
		  WHERE pack_uuid = $1::uuid AND scope = $2 AND manifest_sha256 = $3`,
		mark.UUID, scope, mark.ManifestSHA256).Scan(&one)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrPackImportState
	}
	if err != nil {
		return fmt.Errorf("store: pack import: load manifest binding: %w", err)
	}
	return nil
}

// action is what this window does with the held block.
func (h importHold) action() string {
	switch {
	case h.refusal != "":
		return ImportRefused
	case !h.hadRow:
		return ImportCreated
	case h.archivedIdentity:
		return ImportReactivated
	case h.unchanged:
		return ImportUnchanged
	default:
		return ImportUpdated
	}
}

// writes reports whether the block is written by this window. A reactivated
// block is a write (it flips is_archived and takes the mark and the budget);
// unchanged and refused are not.
func (h importHold) writes() bool {
	a := h.action()
	return a == ImportCreated || a == ImportUpdated || a == ImportReactivated
}

// ImportBlocks writes one window of an import: every block, all or none, in
// ONE transaction, with the key's write budget booked per written block in
// that same transaction (points 5 and 6).
//
// A block whose row already holds exactly what the import would write is not
// written (unchanged) — decided on the locked row, so a re-import of the same
// pack costs no write and no embedding. A block the import may not touch is
// refused with its reason and the window's other blocks are still written: the
// answer is per block, and a refusal is not a fault.
//
// Lock order: the request key (holdRequestKey), then the scope's supersedes
// lock (the FIRST lock of every write that holds several block rows, see
// UpsertBlocks), then the identity rows in (category, title) order — so two
// imports of one scope, and an import beside a batch, never wait for each
// other in opposite orders. The budget is the LAST lock (WriteBudget.spend),
// held to the commit.
func ImportBlocks(ctx context.Context, pool *pgxpool.Pool, mark PackMark, sens SensitivityWrite,
	blocks []ImportBlock, manifest []packfmt.ManifestEntry, budget *WriteBudget,
) ([]ImportResult, error) {
	// The content_times before the transaction: temporalExtraction on a 50 KB
	// content takes milliseconds and inside the transaction it would extend
	// the hold of every row the window locked (prepareUpsert's reason).
	times := make([][]time.Time, len(blocks))
	effSens := make([]SensitivityWrite, len(blocks))
	dets := make([]*sensitivity.Match, len(blocks))
	for i, b := range blocks {
		if TagOverCap(b.Tags) {
			return nil, fmt.Errorf("store: pack import: %s: %w", b.File, ErrTagOverCap)
		}
		times[i] = temporalExtraction(b.Content)
		effSens[i], dets[i] = packBlockSensitivity(b, sens)
	}
	order := importLockOrder(blocks)
	results := make([]ImportResult, len(blocks))
	err := pgxdb.Write(ctx, pool, pgxdb.At("store: import pack window"), func(tx pgx.Tx) error {
		if err := holdRequestKey(ctx, tx); err != nil {
			return err
		}
		if len(blocks) > 0 {
			if err := LockSupersedesScope(ctx, tx, blocks[0].Scope); err != nil {
				return err
			}
		}
		var manifestSHAs map[string]string
		if len(blocks) > 0 {
			if err := loadImportManifestBinding(ctx, tx, mark, blocks[0].Scope); err != nil {
				return err
			}
			manifestSHAs = importManifestHashes(manifest)
		}
		holds := make([]importHold, len(blocks))
		for _, i := range order {
			h, err := lockImportIdentity(ctx, tx, blocks[i], mark, effSens[i], manifestSHAs)
			if err != nil {
				return err
			}
			holds[i] = h
		}
		// Slot holders that are themselves movers of this manifest get a
		// two-phase swap/chain when they are in this window; a manifest peer
		// outside this window is archived bound to its pack_id (its own window
		// reactivates it), unless its own window is already done (refused
		// cleanly). A holder that is not a manifest peer at all is evicted by
		// writeImportBlock.
		resolveImportPeers(holds)
		// The budget's early refusal, after the lock pass decided which blocks
		// change nothing and before the first write (refuseSpentBudget).
		writes := 0
		for i := range holds {
			if holds[i].writes() {
				writes++
			}
		}
		if budget != nil {
			if err := budget.check(ctx, tx, writes); err != nil {
				return err
			}
		}
		if err := parkImportPeers(ctx, tx, holds); err != nil {
			return err
		}
		if err := archiveImportPeers(ctx, tx, mark, holds); err != nil {
			return err
		}
		ids := make([]string, 0, writes)
		for _, i := range order {
			b, h := blocks[i], holds[i]
			switch h.action() {
			case ImportRefused:
				results[i] = ImportResult{File: b.File, Action: ImportRefused, Reason: h.refusal}
			case ImportUnchanged:
				results[i] = ImportResult{File: b.File, Action: ImportUnchanged, ExistingID: h.rowID}
			default:
				written, err := writeImportBlock(ctx, tx, b, mark, effSens[i], dets[i], h, times[i])
				if err != nil {
					return err
				}
				results[i] = ImportResult{File: b.File, Action: h.action(), Block: written}
				ids = append(ids, written.ID)
			}
		}
		if budget != nil && len(ids) > 0 {
			return budget.spend(ctx, tx, ids)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return results, nil
}

// importLockOrder is the order the window locks and writes its blocks in: by
// (category, title), the slot the row lock is taken on, the position in the
// manifest breaking a tie. Same reason as batchLockOrder: two writers that
// hold several block rows must take them in one order.
func importLockOrder(blocks []ImportBlock) []int {
	order := make([]int, len(blocks))
	for i := range order {
		order[i] = i
	}
	sort.SliceStable(order, func(a, b int) bool {
		x, y := blocks[order[a]], blocks[order[b]]
		if x.Category != y.Category {
			return x.Category < y.Category
		}
		return x.Title < y.Title
	})
	return order
}

// importConflictRow is the other row sitting on a (category, title, scope)
// slot the window wants to write.
type importConflictRow struct {
	id              string
	archived        bool
	packName        string
	packUUID        string
	packID          string
	packVersion     string
	packManifestSHA string
	packSHA         string
}

// lockImportConflict locks the row (other than excludeID) that occupies the
// block's (category, title, scope) slot, live first, and reports whether one
// exists. It is how a new or moved pack_id learns whether its slot belongs to
// a client block, a foreign pack, or an archived predecessor.
func lockImportConflict(ctx context.Context, tx pgx.Tx, b ImportBlock, excludeID string) (importConflictRow, bool, error) {
	var c importConflictRow
	var exclude any
	if excludeID != "" {
		exclude = excludeID
	}
	err := tx.QueryRow(ctx,
		`SELECT id::text, is_archived,
		        COALESCE(metadata->>'`+packNameKey+`', ''),
		        COALESCE(metadata->>'`+packUUIDKey+`', ''),
		        COALESCE(metadata->>'`+packIDKey+`', ''),
		        COALESCE(metadata->>'`+packVersionKey+`', ''),
		        COALESCE(metadata->>'`+packManifestSHA256Key+`', ''),
		        COALESCE(metadata->>'`+packSHA256Key+`', '')
		   FROM context_blocks
		  WHERE category = $1 AND title = $2 AND scope = $3
		    AND ($4::uuid IS NULL OR id <> $4::uuid)
		  ORDER BY is_archived ASC, updated_at DESC
		  LIMIT 1
		  FOR NO KEY UPDATE`,
		b.Category, b.Title, b.Scope, exclude,
	).Scan(&c.id, &c.archived, &c.packName, &c.packUUID, &c.packID,
		&c.packVersion, &c.packManifestSHA, &c.packSHA)
	if errors.Is(err, pgx.ErrNoRows) {
		return c, false, nil
	}
	if err != nil {
		return c, false, fmt.Errorf("store: pack import: lock slot %s: %w", b.File, err)
	}
	return c, true, nil
}

// importSlotDecision is what the lock pass decided about the row holding the
// block's target (category, title, scope) slot.
type importSlotDecision struct {
	refusal         string
	evictID         string
	evictPackID     string
	peerID          string
	peerPackID      string
	peerDone        bool // peer already carries this manifest state (its window is done)
	archivePeerID   string
	archivePeerPack string
}

// conflictRefusal classifies the row holding a target slot against the pack
// this window imports. refusal "" means the slot may be taken. An evict id
// names a live row of THIS pack_uuid under another pack_id that is NOT in the
// manifest at all (a slot move that abandoned the old identity): it is archived
// in the same transaction before the new identity takes the slot. A holder
// whose pack_id IS in the manifest is a peer (peerID): inside this window it
// parks first (resolveImportPeers/parkImportPeers), outside this window it is
// archived bound to its pack_id and its own window reactivates it — unless it
// already carries this manifest's state (peerDone: its own window is done, so
// archiving it would retire a block the import already completed; the hold is
// refused cleanly). Archived rows of this pack_uuid and archived adopted
// predecessors (same name, another uuid) are not conflicts. A live client
// block, a live foreign pack, an archived row without a mark, and a duplicate
// live row of the very same (pack_uuid, pack_id) stay refused.
func conflictRefusal(c importConflictRow, b ImportBlock, mark PackMark, manifestSHAs map[string]string) importSlotDecision {
	switch {
	case c.packName == "":
		if c.archived {
			return importSlotDecision{refusal: ImportReasonArchived}
		}
		return importSlotDecision{refusal: ImportReasonClientBlock}
	case c.packName != mark.Name:
		return importSlotDecision{refusal: ImportReasonForeignPack}
	case c.packUUID == mark.UUID:
		if c.archived {
			return importSlotDecision{}
		}
		if c.packID == b.PackID {
			return importSlotDecision{refusal: ImportReasonIdentityConflict}
		}
		if manifestSHA, inManifest := manifestSHAs[c.packID]; inManifest {
			done := (c.packVersion == strconv.Itoa(mark.Version) && c.packManifestSHA == mark.ManifestSHA256) ||
				(c.packSHA != "" && c.packSHA == manifestSHA)
			return importSlotDecision{peerID: c.id, peerPackID: c.packID, peerDone: done}
		}
		return importSlotDecision{evictID: c.id, evictPackID: c.packID}
	case !c.archived:
		return importSlotDecision{refusal: ImportReasonForeignPack}
	default:
		// archived, same pack name, different uuid: adopted predecessor.
		return importSlotDecision{}
	}
}

// checkImportSlot locks the other row on this block's (category, title, scope)
// slot and folds its verdict into h: a refusal reason, the live abandoned
// holder to evict, the in-window manifest peer to park, or the outside-window
// manifest peer to archive before the final writes.
func checkImportSlot(ctx context.Context, tx pgx.Tx, b ImportBlock, mark PackMark, excludeID string,
	manifestSHAs map[string]string, h *importHold,
) error {
	c, found, err := lockImportConflict(ctx, tx, b, excludeID)
	if err != nil {
		return err
	}
	if !found {
		return nil
	}
	dec := conflictRefusal(c, b, mark, manifestSHAs)
	if dec.refusal != "" {
		h.refusal = dec.refusal
		return nil
	}
	h.evictID, h.evictPackID = dec.evictID, dec.evictPackID
	h.peerID, h.peerPackID, h.peerDone = dec.peerID, dec.peerPackID, dec.peerDone
	h.archivePeerID, h.archivePeerPack = dec.archivePeerID, dec.archivePeerPack
	return nil
}

// importIdentityRow is the locked row an identity lookup found by
// (pack_uuid, pack_id), live or archived.
type importIdentityRow struct {
	id                string
	archived          bool
	category          string
	title             string
	sameHash          bool
	tags              []string
	metadata          map[string]any
	sensitivity       string
	sensitivitySource string
	typeName          string
}

// lockImportIdentity locks the row the block's identity owns and decides what
// the write will be: reactivated (an archived row of THIS pack_uuid, same
// pack_id — the row comes back, no insert), unchanged (the live row already
// holds it), updated (the live row carries THIS pack's identity; content,
// mark, title/category), created (no row of this pack_id), or refused.
//
// Identity lookup is FIRST (pack_uuid, pack_id), live or archived: a title
// change in N+1 is the same row (updated), not an orphan plus a new row. Only
// a new pack_id consults the (category, title, scope) slot — and there a live
// client block, a foreign pack, or another row of this pack_uuid under the
// same pack_id refuses the write instead of being overwritten; a live row
// under another pack_id is evicted (archived) in the same window.
func lockImportIdentity(ctx context.Context, tx pgx.Tx, b ImportBlock, mark PackMark, sens SensitivityWrite,
	manifestSHAs map[string]string,
) (importHold, error) {
	var row importIdentityRow
	err := tx.QueryRow(ctx,
		`SELECT id::text, is_archived, category, title,
		        content_hash = encode(digest($1, 'sha256'), 'hex'),
		        tags, metadata, sensitivity, sensitivity_source, type_name
		   FROM context_blocks
		  WHERE scope = $4
		    AND metadata->>'`+packUUIDKey+`' = $2
		    AND metadata->>'`+packIDKey+`' = $3
		  ORDER BY is_archived ASC, updated_at DESC
		  LIMIT 1
		  FOR NO KEY UPDATE`,
		b.Content, mark.UUID, b.PackID, b.Scope,
	).Scan(&row.id, &row.archived, &row.category, &row.title, &row.sameHash,
		&row.tags, &row.metadata, &row.sensitivity, &row.sensitivitySource, &row.typeName)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return importHold{}, fmt.Errorf("store: pack import: lock identity %s: %w", b.File, err)
	}
	if err == nil {
		return lockExistingIdentity(ctx, tx, b, mark, sens, row, manifestSHAs)
	}
	// No row of this (pack_uuid, pack_id): a new pack_id takes a new slot.
	h := importHold{scope: b.Scope}
	if err := checkImportSlot(ctx, tx, b, mark, "", manifestSHAs, &h); err != nil {
		return h, err
	}
	return h, nil
}

// lockExistingIdentity decides the write for the row already found by
// (pack_uuid, pack_id): reactivated, updated/unchanged, or refused.
func lockExistingIdentity(ctx context.Context, tx pgx.Tx, b ImportBlock, mark PackMark,
	sens SensitivityWrite, row importIdentityRow, manifestSHAs map[string]string,
) (importHold, error) {
	h := importHold{
		rowID: row.id, hadRow: true, metadata: row.metadata, scope: b.Scope,
		sensitivity: row.sensitivity, sensitivitySource: row.sensitivitySource,
	}
	if row.archived {
		// This row carries our pack_uuid and pack_id but has no complete pack
		// mark: provenance is incomplete, refuse rather than revive a
		// foreign-looking archived row. (An archived peer still carries the
		// complete mark of its pack_id, so it revives.)
		if !hasPackName(row.metadata) || str(row.metadata[packNameKey]) != mark.Name ||
			str(row.metadata[packUUIDKey]) != mark.UUID || str(row.metadata[packIDKey]) != b.PackID {
			h.refusal = ImportReasonArchived
			return h, nil
		}
		// Reviving makes this row live on its (category, title). If the slot
		// moved, or another row holds the target slot, classify that row.
		if err := checkImportSlot(ctx, tx, b, mark, h.rowID, manifestSHAs, &h); err != nil {
			return h, err
		}
		if h.refusal == "" {
			h.archivedIdentity = true
		}
		return h, nil
	}
	if !hasPackName(row.metadata) {
		h.refusal = ImportReasonClientBlock
		return h, nil
	}
	if str(row.metadata[packNameKey]) != mark.Name || str(row.metadata[packUUIDKey]) != mark.UUID {
		h.refusal = ImportReasonForeignPack
		return h, nil
	}
	if b.Category != row.category || b.Title != row.title {
		// A retitled or recategorised block moves to a new slot: that slot
		// must be free (or only a row this window may evict/ignore).
		if err := checkImportSlot(ctx, tx, b, mark, h.rowID, manifestSHAs, &h); err != nil {
			return h, err
		}
		if h.refusal != "" {
			return h, nil
		}
	}
	h.unchanged = importUnchanged(row, b, mark, sens)
	return h, nil
}

// importEffectiveSensitivity is the ONE sensitivity rule of an import update,
// mirroring sensConflict: on an existing row the candidate (level, source)
// only replaces the stored pair when it RAISES it — Detector/Derived strictly,
// Manual >= (an equal manual write re-stamps source manual). A write therefore
// never lowers a level the detector raised (pattern stays credentials when N+1
// no longer hits) and never talks a manual classification down; a fresh row
// takes the candidate as it is. importUnchanged compares against this outcome
// so the comparison and the write cannot drift.
func importEffectiveSensitivity(hadRow bool, currentLevel, currentSource string, sens SensitivityWrite) (string, string) {
	level := string(sens.Value)
	source := importSensitivitySource(sens)
	if !hadRow || currentLevel == "" || sens.Value == "" {
		return level, source
	}
	cur := backends.Sensitivity(currentLevel).Rank()
	next := sens.Value.Rank()
	switch {
	case sens.Detector || sens.Derived:
		if next > cur {
			return level, source
		}
	case sens.Manual:
		if next >= cur {
			return level, source
		}
	}
	return currentLevel, currentSource
}

// importUnchanged reports whether the locked live row already holds exactly
// what this window would write, including the effective sensitivity outcome
// (manual vs detector pattern, upgrade-only) and the detector marker, so a
// re-import of a secret block compares against the RAISED credentials/pattern
// level, while a stale detector marker on a row the detector no longer hits is
// a change (it gets rewritten away).
func importUnchanged(row importIdentityRow, b ImportBlock, mark PackMark, sens SensitivityWrite) bool {
	wantLevel, wantSource := importEffectiveSensitivity(true, row.sensitivity, row.sensitivitySource, sens)
	if row.category != b.Category || row.title != b.Title || !row.sameHash ||
		!slices.Equal(row.tags, b.Tags) || row.typeName != "pack" ||
		row.sensitivity != wantLevel ||
		row.sensitivitySource != wantSource ||
		!importHoldsBlockMark(row.metadata, b) ||
		str(row.metadata[packNameKey]) != mark.Name {
		return false
	}
	_, detPresent := row.metadata["sensitivity_detector"]
	return detPresent == sens.Detector
}

// hasPackName reports whether the metadata carries any pack mark at all.
func hasPackName(metadata map[string]any) bool {
	return metadata != nil && metadata[packNameKey] != nil
}

// str reads a metadata value as the string it was written as.
func str(v any) string {
	s, _ := v.(string)
	return s
}

// importHoldsBlockMark reports whether the stored per-block part of the mark
// (pack_id and block hash) already equals this window's. The pack_version and
// pack_manifest_sha256 are NOT part of "unchanged": the lifecycle rules say unchanged
// costs no write and no budget, and a block whose content, title, tags,
// sensitivity and id are identical in N+1 would otherwise be rewritten only to
// stamp a new version onto it (the import row itself carries the new accepted
// manifest and version, which is the provenance of N+1). Content changes,
// title changes, tag changes, sensitivity changes and pack_id/hash changes all
// still write.
func importHoldsBlockMark(metadata map[string]any, b ImportBlock) bool {
	if metadata == nil {
		return false
	}
	return str(metadata["pack_id"]) == b.PackID &&
		str(metadata["pack_sha256"]) == b.SHA256
}

// importSensitivitySource is the sensitivity_source the import writes for the
// block's effective intent: 'pattern' when the G40 detector raised it,
// 'manual' otherwise (the operator's level from begin).
func importSensitivitySource(sens SensitivityWrite) string {
	if sens.Detector {
		return "pattern"
	}
	if sens.Derived {
		return "derived"
	}
	return "manual"
}

// packBlockSensitivity runs the server's G40 detector over every text field a
// block carries (content, title, tags, category — sensitivity.ScanBlock) and
// folds a hit into the write intent: credentials with Detector=true (source
// 'pattern'). It only ever RAISES — a hit overrides a too-low operator level
// and leaves an already-credentials level intact; no hit returns sens unchanged.
// This closes the gap: an imported secret could never stay public/manual
// because writeImportBlock used to bypass ApplyWriteDetector entirely.
func packBlockSensitivity(b ImportBlock, sens SensitivityWrite) (SensitivityWrite, *sensitivity.Match) {
	m, hit := sensitivity.ScanBlock(b.Content, b.Title, b.Category, b.Tags)
	if !hit {
		return sens, nil
	}
	if sens.Value == "" || sens.Value.Rank() < backends.SensCredentials.Rank() {
		sens.Value = backends.SensCredentials
	}
	sens.Manual = false
	sens.Detector = true
	return sens, &m
}

// writeImportBlock writes one block of the window: an INSERT for a fresh
// identity, an UPDATE of the row this pack already owns, or — for a
// reactivated identity — an UPDATE that clears is_archived on the SAME row (no
// insert: a second row would share pack_id and make the identity lookup
// ambiguous, since the partial unique index only covers live rows). All carry
// the mark, type 'pack' (type_source 'manual', so the auto-classifier never
// re-touches it), the effective sensitivity (source 'manual' for the operator's
// level, 'pattern' + metadata.sensitivity_detector when the G40 detector raised
// it) and the content_times the statement stores, as every block write does
// (issue #421).
//
// A slot move inside the pack_uuid whose old holder's pack_id is not in the
// manifest (h.evictID) archives the abandoned live row of this pack_uuid under
// that pack_id in this same transaction BEFORE the write, freeing the partial
// unique slot; everything rolls back together. A holder whose pack_id IS in
// the manifest was parked to a temporary title by parkImportPeers before this
// write (swap/chain of one window); this UPDATE then finds the row live and
// writes the final category/title. A vanished row returns ErrPackImportSlotLost
// (409 write_conflict), never a bare 500.
// Updated and reactivated invalidate the stale vector in the same transaction,
// exactly as the batch and the update paths do (the
// existing backfill fills it later; no new scheduler).
func writeImportBlock(ctx context.Context, tx pgx.Tx, b ImportBlock, mark PackMark, sens SensitivityWrite,
	det *sensitivity.Match, h importHold, contentTimes []time.Time,
) (*Block, error) {
	if h.evictID != "" {
		tag, err := tx.Exec(ctx,
			`UPDATE context_blocks
			    SET is_archived = true, updated_at = now()
			  WHERE id = $1::uuid AND scope = $2 AND NOT is_archived
			    AND metadata->>'`+packUUIDKey+`' = $3
			    AND metadata->>'`+packIDKey+`' = $4`,
			h.evictID, b.Scope, mark.UUID, h.evictPackID)
		if err != nil {
			return nil, fmt.Errorf("store: pack import: evict slot %s: %w", b.File, err)
		}
		if tag.RowsAffected() != 1 {
			return nil, fmt.Errorf("%w: evict slot %s", ErrPackImportSlotLost, b.File)
		}
	}
	metadata := stripPackKeys(h.metadata) // keep what other writers put there (guard verdict, sensitivity audit)
	if metadata == nil {
		metadata = map[string]any{}
	}
	metadata[packNameKey] = mark.Name
	metadata[packUUIDKey] = mark.UUID
	metadata[packVersionKey] = mark.Version
	metadata[packIDKey] = b.PackID
	metadata[packSHA256Key] = b.SHA256
	metadata[packManifestSHA256Key] = mark.ManifestSHA256
	if det != nil {
		metadata["sensitivity_detector"] = map[string]any{"kind": det.Kind, "reason": det.Reason}
	} else {
		// The marker describes a hit of THIS content: a window whose detector
		// finds nothing drops the stale marker (normal upsert replaces the
		// metadata on a content change the same way).
		delete(metadata, "sensitivity_detector")
	}
	tags := b.Tags
	if tags == nil {
		tags = []string{}
	}
	level, src := importEffectiveSensitivity(h.hadRow, h.sensitivity, h.sensitivitySource, sens)
	const retCols = `id, category, tags, title, content, metadata, scope, sensitivity, sensitivity_source,
	                 type_name, lifecycle_state, type_source, created_at, updated_at`

	out := &Block{}
	if !h.hadRow {
		err := tx.QueryRow(ctx,
			`INSERT INTO context_blocks
			   (category, tags, title, content, metadata, scope, sensitivity, sensitivity_source,
			    type_name, type_source, content_times)
			 VALUES ($1, $2, $3, $4, $5::jsonb, $6, $7, $8, 'pack', 'manual', $9::timestamptz[])
			 RETURNING `+retCols,
			b.Category, tags, b.Title, b.Content, metadata, b.Scope, level, src, contentTimes,
		).Scan(&out.ID, &out.Category, &out.Tags, &out.Title, &out.Content, &out.Metadata, &out.Scope,
			&out.Sensitivity, &out.SensitivitySource, &out.TypeName, &out.LifecycleState, &out.TypeSource,
			&out.CreatedAt, &out.UpdatedAt)
		if err != nil {
			if _, slot := blockIdentityViolation(err); slot {
				return nil, fmt.Errorf("%w: insert %s: %w", ErrPackImportSlotLost, b.File, err)
			}
			return nil, fmt.Errorf("store: pack import: insert %s: %w", b.File, requestKeyGoneOr(err))
		}
		return out, nil
	}
	// The row carries THIS pack's identity (lockImportIdentity), so the update
	// cannot reach a client block or another pack's block: the decision was
	// made on the locked row, in this transaction. category and title are
	// updated too — a retitled block stays the same row (identity is
	// pack_uuid+pack_id, not the title).
	var err error
	if h.archivedIdentity {
		err = tx.QueryRow(ctx,
			`UPDATE context_blocks
			    SET is_archived = false, category = $1, title = $2, content = $3, tags = $4,
			        metadata = $5::jsonb, sensitivity = $6, sensitivity_source = $7,
			        type_name = 'pack', type_source = 'manual', content_times = $8::timestamptz[],
			        updated_at = now()
			  WHERE id = $9 AND is_archived
			  RETURNING `+retCols,
			b.Category, b.Title, b.Content, tags, metadata, level, src, contentTimes, h.rowID,
		).Scan(&out.ID, &out.Category, &out.Tags, &out.Title, &out.Content, &out.Metadata, &out.Scope,
			&out.Sensitivity, &out.SensitivitySource, &out.TypeName, &out.LifecycleState, &out.TypeSource,
			&out.CreatedAt, &out.UpdatedAt)
	} else {
		err = tx.QueryRow(ctx,
			`UPDATE context_blocks
			    SET category = $1, title = $2, content = $3, tags = $4, metadata = $5::jsonb,
			        sensitivity = $6, sensitivity_source = $7,
			        type_name = 'pack', type_source = 'manual', content_times = $8::timestamptz[],
			        updated_at = now()
			  WHERE id = $9 AND NOT is_archived
			  RETURNING `+retCols,
			b.Category, b.Title, b.Content, tags, metadata, level, src, contentTimes, h.rowID,
		).Scan(&out.ID, &out.Category, &out.Tags, &out.Title, &out.Content, &out.Metadata, &out.Scope,
			&out.Sensitivity, &out.SensitivitySource, &out.TypeName, &out.LifecycleState, &out.TypeSource,
			&out.CreatedAt, &out.UpdatedAt)
	}
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, fmt.Errorf("%w: update %s: %w", ErrPackImportSlotLost, b.File, requestKeyGoneOr(err))
		}
		if _, slot := blockIdentityViolation(err); slot {
			return nil, fmt.Errorf("%w: %w", ErrPackImportSlotLost, err)
		}
		return nil, fmt.Errorf("store: pack import: update %s: %w", b.File, requestKeyGoneOr(err))
	}
	if err := InvalidateEmbeddingTx(ctx, tx, out.ID); err != nil {
		return nil, fmt.Errorf("store: pack import: invalidate embedding %s: %w", b.File, err)
	}
	return out, nil
}

// packBlocksPresentForManifest counts the LIVE blocks of the import's uuid in
// scope whose recorded block hash is one the manifest lists. finish compares
// it to len(imp.Manifest) inside its transaction: every manifest block must be
// present and live (a manifest root cannot be recomputed from row hashes —
// pack_sha256 is the hash of the frontmatter+content file, the root hashes
// content only, and packfmt.ManifestEntry carries the file hash; the format rule
// 4). The count is over pack_uuid, never over category/title, so a block of
// another pack or a client block can never stand in for a missing manifest
// block.
func packBlocksPresentForManifest(ctx context.Context, q pgxdb.Rower, scope, uuid string, hashes []string) (int, error) {
	var n int
	if err := q.QueryRow(ctx,
		`SELECT count(*)
		   FROM context_blocks
		  WHERE scope = $1 AND NOT is_archived
		    AND metadata->>'`+packUUIDKey+`' = $2
		    AND COALESCE(metadata->>'`+packSHA256Key+`', '') = ANY($3::text[])`,
		scope, uuid, hashes,
	).Scan(&n); err != nil {
		return 0, fmt.Errorf("store: pack import: present count: %w", err)
	}
	return n, nil
}

// ArchivedBlock is one block an import's finish archived because version N+1
// no longer lists its hash.
type ArchivedBlock struct {
	ID       string
	Category string
	Title    string
	PackID   string
}

// PackRemoveResult is the answer of RemovePack: how many marked blocks were
// archived (or, with purge, how many archived rows were really deleted).
type PackRemoveResult struct {
	Archived int
	Purged   int
}

// ErrPackPurgeChildOutside is the refusal of a pack purge whose archived block
// has a child (through parent_id) outside (scope, pack_uuid): the FK
// ON DELETE CASCADE would delete that child too — a client block in another
// scope, or any block the pack does not own. Nothing is deleted.
var ErrPackPurgeChildOutside = errors.New("store: pack remove: purge refused — an archived block of this pack has a child outside (scope, pack_uuid)")

// packPurgeChild is one row of the parent_id closure below a pack purge batch.
type packPurgeChild struct {
	ID       string
	Scope    string
	PackUUID string
}

// lockPackPurgeClosure returns the matched archived rows plus every block below
// them through parent_id, all locked FOR UPDATE, and refuses a closure that
// reaches outside (scope, pack_uuid). It reads one level per statement (like
// lockPurgeClosure): a new child needs the FK's KEY SHARE on its parent, which
// the held FOR UPDATE refuses until this transaction ends, so the next level
// sees it. Every child outside the pack — a client block (even in another
// scope), a block of another pack, a row whose mark is missing — refuses the
// whole purge; inside the pack_uuid the cascade is the pack's own rows and is
// counted.
func lockPackPurgeClosure(ctx context.Context, tx pgx.Tx, scope, uuid string, batch []string) (map[string]struct{}, error) {
	gone := make(map[string]struct{}, len(batch))
	for _, id := range batch {
		gone[id] = struct{}{}
	}
	for level := batch; len(level) > 0; {
		rows, err := tx.Query(ctx,
			`SELECT c.id::text, c.scope, COALESCE(c.metadata->>'`+packUUIDKey+`', '')
			   FROM context_blocks c
			  WHERE c.parent_id = ANY($1::uuid[])
			  FOR UPDATE`, level)
		if err != nil {
			return nil, fmt.Errorf("store: pack remove: purge children: %w", err)
		}
		var kids []packPurgeChild
		for rows.Next() {
			var k packPurgeChild
			if err := rows.Scan(&k.ID, &k.Scope, &k.PackUUID); err != nil {
				rows.Close()
				return nil, fmt.Errorf("store: pack remove: purge children scan: %w", err)
			}
			kids = append(kids, k)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, fmt.Errorf("store: pack remove: purge children: %w", err)
		}
		rows.Close()
		level = nil
		for _, k := range kids {
			if _, seen := gone[k.ID]; seen {
				continue
			}
			if k.Scope != scope || k.PackUUID != uuid {
				return nil, ErrPackPurgeChildOutside
			}
			gone[k.ID] = struct{}{}
			level = append(level, k.ID)
		}
	}
	return gone, nil
}

// writePackPurgeAudit records a pack purge in the same transaction as the
// delete, with the shape writePurgeAudit gives a scope purge: entity
// scope_purge, action purge, the counted closure (blocks incl. cascaded pack
// children, dream links) and the as-of time, stamped with the request actor.
func writePackPurgeAudit(ctx context.Context, tx pgx.Tx, scope, uuid string,
	blocks, cascaded, links int, asOf time.Time, stamp AuditStamp,
) error {
	var tenantID string
	err := tx.QueryRow(ctx, `SELECT tenant_id::text FROM context_tenant_scopes WHERE scope = $1`, scope).Scan(&tenantID)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("store: pack remove: purge scope owner: %w", err)
	}
	nv, err := json.Marshal(map[string]any{
		"pack_uuid": uuid,
		"filter":    map[string]any{"scope": scope, "pack_uuid": uuid, "archived_only": true},
		"counted": map[string]any{
			"blocks": blocks, "cascaded_children": cascaded, "dream_links": links,
		},
		"as_of": asOf,
	})
	if err != nil {
		return fmt.Errorf("store: pack remove: purge audit value: %w", err)
	}
	if err := stampAudit(ctx, tx, stamp); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx,
		`INSERT INTO context_settings_audit
		        (entity_type, entity_key, scope, action, new_value, api_key_id, actor_label, metadata)
		 SELECT $1::text, $2::text, $2::varchar, 'purge', $3::jsonb, a.actor, a.actor_label,
		        a.meta || jsonb_strip_nulls(jsonb_build_object('tenant_id', NULLIF($4::text, '')))
		   FROM audit_actor_meta() a`,
		purgeAuditEntity, scope, nv, tenantID); err != nil {
		return fmt.Errorf("store: pack remove: purge audit: %w", err)
	}
	return nil
}

// RemovePack implements POST /api/pack/remove. In ONE
// transaction, scoped to scope and pack_uuid:
//
//   - purge=false: archive every LIVE block of that pack_uuid in that scope
//     (is_archived=true — no delete, docs/api.md: delete archives). Blocks
//     without a mark, blocks of another pack_uuid in the same scope and every
//     block of every other scope are not in the WHERE and are never touched.
//     The scope and the pack_imports row survive, so a later import of the
//     same version finds the same identity and REACTIVATES those rows instead
//     of creating new ones.
//   - purge=true: first DELETE only rows of that pack_uuid in that scope that
//     are ALREADY archived (is_archived=true), then archive the live ones
//     (archived count). So a purge call made without remove-first deletes
//     nothing live and answers archived=N/purged=0 — the live blocks become
//     archived, not purged; a second purge call deletes them. Purge never
//     removes a live block of the pack itself, so the blast radius of one call
//     stays reversible until the operator explicitly purges again. The import
//     row and the scope stay as well; purge is retention cleanup, not an
//     identity reset.
//
// Purge goes through the parent_id closure lock of the scope purge: the FK
// `parent_id ON DELETE CASCADE` would delete every child of a
// deleted pack block, including a client block in another scope. A child
// outside (scope, pack_uuid) refuses the whole purge with
// ErrPackPurgeChildOutside and deletes nothing; a child inside the pack_uuid
// goes with it and is counted. Dream links touching any deleted row are deleted
// and supersedes targets reconciled; an audit row (entity scope_purge, action
// purge, new_value naming pack_uuid + counted closure) is written in the same
// transaction before the delete.
//
// Returns the number of live blocks archived in this call (Archived) and the
// number of archived rows really deleted incl. cascaded pack children (Purged).
func RemovePack(ctx context.Context, pool *pgxpool.Pool, scope, uuid string, purge bool, stamp AuditStamp) (PackRemoveResult, error) {
	var res PackRemoveResult
	err := pgxdb.Write(ctx, pool, pgxdb.At("store: remove pack"), func(tx pgx.Tx) error {
		if err := LockSupersedesScope(ctx, tx, scope); err != nil {
			return err
		}
		if purge {
			// Delete the rows that were already archived BEFORE this call,
			// then archive the live ones. Doing the DELETE before the UPDATE is
			// what makes purge-on-live answer purged=0 (the rows it just
			// archived are not deleted in the same call).
			matched, err := collectStrings(ctx, tx,
				`SELECT id::text FROM context_blocks
				  WHERE scope = $1 AND is_archived
				    AND metadata->>'`+packUUIDKey+`' = $2
				  ORDER BY id
				  FOR UPDATE`,
				scope, uuid)
			if err != nil {
				return fmt.Errorf("store: pack remove: purge pick: %w", err)
			}
			if len(matched) > 0 {
				gone, err := lockPackPurgeClosure(ctx, tx, scope, uuid, matched)
				if err != nil {
					return err
				}
				all := make([]string, 0, len(gone))
				for id := range gone {
					all = append(all, id)
				}
				sort.Strings(all)
				lrows, err := tx.Query(ctx,
					`DELETE FROM context_dream_links
					  WHERE source_block_id = ANY($1::uuid[]) OR target_block_id = ANY($1::uuid[])
					 RETURNING target_block_id::text, relationship`, all)
				if err != nil {
					return fmt.Errorf("store: pack remove: purge dream links: %w", err)
				}
				var links int
				var targets []string
				for lrows.Next() {
					var target, rel string
					if err := lrows.Scan(&target, &rel); err != nil {
						lrows.Close()
						return fmt.Errorf("store: pack remove: purge dream links scan: %w", err)
					}
					links++
					if _, goes := gone[target]; rel == "supersedes" && !goes {
						targets = append(targets, target)
					}
				}
				if err := lrows.Err(); err != nil {
					lrows.Close()
					return fmt.Errorf("store: pack remove: purge dream links: %w", err)
				}
				lrows.Close()
				if err := writePackPurgeAudit(ctx, tx, scope, uuid,
					len(gone), len(gone)-len(matched), links, time.Now().UTC(), stamp); err != nil {
					return err
				}
				if _, err := tx.Exec(ctx,
					`DELETE FROM context_blocks WHERE id = ANY($1::uuid[])`, matched); err != nil {
					return fmt.Errorf("store: pack remove: purge: %w", err)
				}
				if _, err := ReconcileSupersedesTargets(ctx, tx, targets, ""); err != nil {
					return fmt.Errorf("store: pack remove: purge supersedes reconcile: %w", err)
				}
				res.Purged = len(gone)
			}
		}
		tag, err := tx.Exec(ctx,
			`UPDATE context_blocks
			    SET is_archived = true, updated_at = now()
			  WHERE scope = $1 AND NOT is_archived
			    AND metadata->>'`+packUUIDKey+`' = $2`,
			scope, uuid)
		if err != nil {
			return fmt.Errorf("store: pack remove: archive: %w", err)
		}
		res.Archived = int(tag.RowsAffected())
		return nil
	})
	if err != nil {
		return res, err
	}
	return res, nil
}

// CountPackLive returns how many live blocks of pack_uuid exist in scope — the
// answer the remove --dry-run reports as would_archive without writing.
func CountPackLive(ctx context.Context, q pgxdb.Rower, scope, uuid string) (int, error) {
	var n int
	if err := q.QueryRow(ctx,
		`SELECT count(*) FROM context_blocks
		  WHERE scope = $1 AND NOT is_archived
		    AND metadata->>'`+packUUIDKey+`' = $2`,
		scope, uuid).Scan(&n); err != nil {
		return 0, fmt.Errorf("store: pack remove: count live: %w", err)
	}
	return n, nil
}

// CountPackArchived returns how many archived rows of pack_uuid exist in scope
// — what a purge would delete (dry_run reports it as would_purge).
func CountPackArchived(ctx context.Context, q pgxdb.Rower, scope, uuid string) (int, error) {
	var n int
	if err := q.QueryRow(ctx,
		`SELECT count(*) FROM context_blocks
		  WHERE scope = $1 AND is_archived
		    AND metadata->>'`+packUUIDKey+`' = $2`,
		scope, uuid).Scan(&n); err != nil {
		return 0, fmt.Errorf("store: pack remove: count archived: %w", err)
	}
	return n, nil
}

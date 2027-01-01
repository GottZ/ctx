// F6-C6 D-W6c: the ONE confirm sequence, shared by every confirm surface.
// D-W5 built it for MCP (mcp_confirm.go), D-W6b copied it for HTTP
// (confirm.go) with an explicit consolidation note — this file redeems that
// note: lookup → payload validation → D1-M1 scope re-check → D1-M3 TOCTOU
// pin re-check (updates, archives) → execute, whose transaction consumes the
// stage (store.SpendPendingWrite), in exactly one place.
// The surfaces keep their own MESSAGE formatting (a server fault stays opaque
// on both since issue #275) — the core returns a typed outcome
// and never a user-facing string for the cases whose wording differs.
package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/auth"
	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/blocktype"
	"github.com/GottZ/ctx/internal/store"
)

// confirmKind classifies the outcome of one confirm attempt.
type confirmKind int

const (
	// confirmOK — the staged write executed; Outcome.Block/Op are set.
	confirmOK confirmKind = iota
	// confirmMiss — the indistinguishable miss cases (unknown hash, consumed,
	// evicted, foreign key).
	confirmMiss
	// confirmLapsed — a stage of this key that expired or was refused: its
	// write was not executed and never will be. Outcome.Lapsed says which. No
	// oracle over other keys: the row is found by the confirming key.
	confirmLapsed
	// confirmScopeRejected — D1-M1: the staged scope is no longer writable.
	// Rejects on the UN-consumed row; Outcome.Scope carries the scope.
	confirmScopeRejected
	// confirmTOCTOUGone — D1-M3: the update or archive target vanished from
	// the writable scopes. Rejects on the un-consumed row.
	confirmTOCTOUGone
	// confirmTOCTOUDrift — D1-M3: the block changed since staging
	// (lost-update protection). Rejects on the un-consumed row;
	// Outcome.BlockID carries the target id.
	confirmTOCTOUDrift
	// confirmBlockRefGone — W02-10 A1: the referenced context_block_id is no
	// longer visible in the key's read scopes (archived, deleted, or a read
	// right shrunk since staging). Rejects on the UN-consumed row, like its
	// D1-M1/D1-M3 neighbours; Outcome.BlockID carries the referenced block.
	confirmBlockRefGone
	// confirmClaimRejected — W01-2a Nachbesserung: the staged payload claims a
	// derived type, a reserved category or the provenance key. Rejects on the
	// UN-consumed row like its D1-M1/D1-M3 neighbours; Outcome.Reject carries
	// the class, so the surfaces answer the same status and the same code they
	// would have answered at stage time. Also the refusal of the execute for a
	// key a tenant-delete took while the confirm ran (issues #555, #593).
	confirmClaimRejected
	// confirmUnreadable — the server-held payload failed to unmarshal, or names
	// an op this binary does not know or a scope its row does not (a tampered
	// row, or one of another version). Nothing is written and the stage stays;
	// a miss would say that it was executed.
	confirmUnreadable
	// confirmInfraErr — lookup/TOCTOU-read infrastructure error before the
	// execute; Outcome.Err is set.
	confirmInfraErr
	// confirmExecErr — the execute failed for a fault or for a client that
	// left; Outcome.Err set. The stage's consume is part of the write's
	// transaction, so the token is spent exactly if the write is committed:
	// the client confirms again, and that confirm executes the write or, where
	// the outcome of the COMMIT was unknown, answers that it was executed.
	confirmExecErr
	// The outcomes below refuse the card for good: the write rolled back, and
	// the token is ended with it (store.RefusePendingWrite, refuseCard), so
	// the client re-stages (rejected finding D1-m2).

	// confirmExecGone — the update or archive target vanished between the
	// TOCTOU read and the execute.
	confirmExecGone
	// confirmExecRejected — the execute was refused
	// for a cause in the payload, not for a server fault: a staged update that
	// would give the block the identity of another active block (issue #227);
	// since #275 also a staged store onto a derivative's identity and a staged
	// blob_store that violates an integrity constraint.
	// Outcome.Reject carries the class — the 409 the direct update answers —
	// with a prefix that says the token is spent. The unique index decides the
	// collision atomically, and only the statement consults it; a probe before
	// it would keep the token for most collisions but not for one that lands
	// between probe and statement, and the remedy (another category or title)
	// is a new payload either way.
	confirmExecRejected
	// confirmExecDrift — the execute found the
	// block at another updated_at than the card bound (issue #406): a writer
	// whose transaction was still open when the drift check read the block
	// committed before the statement could write. The statement carries the
	// card's base as a pin (store.UpdateBlockData.ExpectUpdatedAt) and wrote
	// nothing; Outcome.BlockID carries the target id.
	confirmExecDrift
)

// confirmOutcome is the typed result of executeConfirm.
type confirmOutcome struct {
	Kind    confirmKind
	Op      string          // 'store' | 'update' | 'blob_store' | 'blob_link' | 'archive' (from the staged payload once known)
	Block   *store.Block    // on confirmOK for a block op
	Blob    *store.BlobMeta // on confirmOK for op 'blob_store' (W02-8)
	Scope   string          // on confirmScopeRejected
	BlockID string          // on confirmTOCTOUDrift (the update/archive target) / confirmBlockRefGone (the referenced block)
	Err     error           // on confirmInfraErr / confirmExecErr
	Reject  *writeReject    // on confirmClaimRejected / confirmExecRejected
	// Supersedes is the block a confirmed op 'store' declared to supersede
	// (issue #197), "" otherwise.
	Supersedes string
	// Batch is the outcome of a confirmed op 'store_batch' (issue #211), one
	// entry per card item in the card's order: the written block, or the
	// block an item that changed nothing matches.
	Batch []storeBatchItem
	// Item names the card item of a staged batch whose scope a
	// confirmScopeRejected refuses, or whose block a drift or gone outcome
	// names (batchItemPrefix), "" for every other card.
	Item string
	// Lapsed says why a confirmLapsed stage was not executed.
	Lapsed *store.PendingWriteLapsedError
}

// confirmIdentityTakenPrefix opens the confirmExecRejected wording of a staged
// update the write refused, on both confirm surfaces: the reason follows
// verbatim from updateFailureReject — an identity collision (#227), a
// derivative (I7/S3) or a re-type of a comment or an issue (#280), each decided
// by the statement on the row as it is then, or a tag over the cap the card
// predates (#569), refused by the store before it. Each ends the token
// (refuseCard).
const confirmIdentityTakenPrefix = "confirmed update not executed, the stage token is consumed: "

// confirmSupersedesPrefix opens the confirmExecRejected wording of a staged
// store whose supersedes declaration the execute refused (issue #197): the
// target changed between stage and confirm. The reason follows verbatim from
// supersedesReject (or retypeBoundReject: an explicit type on the conflict row
// of a comment or an issue, #280; or the S3 provenance refusal: the identity
// belongs to a derivative, which the stage gates do not probe; or the size cap
// of a card staged before the tag cap, #569). Like #227, the gate
// runs on the statement — a probe before it would keep the
// token for most changes but not for one that lands in between.
const confirmSupersedesPrefix = "confirmed store not executed, the stage token is consumed: "

// confirmArchivePrefix leads the refusal of a confirmed archive that lost to
// concurrent writes (issue #547): the token is spent, the archive is re-staged.
const confirmArchivePrefix = "confirmed archive not executed, the stage token is consumed: "

// confirmBlobStorePrefix opens the confirmExecRejected wording of a staged
// blob_store whose execute hit an integrity constraint (blobConstraintError),
// or the tag cap the card predates (issue #569).
const confirmBlobStorePrefix = "confirmed blob_store not executed, the stage token is consumed: "

// confirmScopeReject is the D1-M1 re-check: the staged scope against the
// key's CURRENT writable scopes, nil while the key may still write it. A
// staged batch (#211) is checked item by item first, in the card's order, and
// the first item whose scope is no longer writable is named
// (batchItemPrefix), as every other refusal of a batch names its item; the
// row's scope is one of the items' (the smallest in sort order,
// mcpStageStoreBatch). Every item's scope is checked before any item's claims
// (confirmBatchReject), as a single card's scope is before its claims.
//
// Split out of executeConfirm to keep that function under the cyclop budget;
// the placement (before the execute) lives at the call site.
func confirmScopeReject(ar *auth.AuthResult, cw store.CanonicalWrite, rowScope string) *confirmOutcome {
	writable := writableBlockScopes(ar)
	if cw.Op == store.OpStoreBatch {
		for i, it := range cw.Items {
			if !contains(writable, it.Scope) {
				return &confirmOutcome{Kind: confirmScopeRejected, Op: cw.Op, Scope: it.Scope, Item: batchItemPrefix(i)}
			}
		}
	}
	if !contains(writable, rowScope) {
		return &confirmOutcome{Kind: confirmScopeRejected, Op: cw.Op, Scope: rowScope}
	}
	return nil
}

// confirmClaimReject re-runs the I7 claim gates over a staged payload. nil =
// admissible, and nil for the blob ops, which carry no block claim.
//
// Split out of executeConfirm only to keep that function under the cyclop
// budget; the placement (before the execute) and the reasoning live at the
// call site.
//
// The empty parent argument is not an omission: a staged card is built from the
// MCP/chat write shapes, and neither carries a parent — the one surface that
// does (REST /api/store, NZ-3) is a direct write path and never stages. A
// required-parent type therefore stays unconfirmable, which is the same verdict
// the stage itself would have given.
func confirmClaimReject(ctx context.Context, blocktypes *blocktype.Registry, cw store.CanonicalWrite) *writeReject {
	if cw.Op != "store" && cw.Op != "update" {
		return nil
	}
	var set *blocktype.Set
	if blocktypes != nil {
		set = blocktypes.SnapshotForRequest(ctx)
	}
	return claimReject(set, cw.Category, cw.Type, "", updateMetadataClaim(cw.Metadata, cw.MetadataMerge))
}

// confirmDriftReject is the D1-M3 re-check of the by-id block ops ('update',
// and 'archive' since #201): nil = the target is still in a writable scope, at
// the updated_at the card bound. Any other op has no target block and passes.
//
// Split out of executeConfirm only to keep that function under the cyclop
// budget, like confirmClaimReject; the placement (before the execute) and the
// reasoning live at the call site.
func confirmDriftReject(ctx context.Context, pool *pgxpool.Pool, ar *auth.AuthResult, cw store.CanonicalWrite) *confirmOutcome {
	if cw.Op != "update" && cw.Op != store.OpArchive {
		return nil
	}
	// nil type set (V-11): this read is a TOCTOU fingerprint, not a read
	// ANSWER — the block never reaches a consumer, so it carries no framing.
	base, err := store.GetBlock(ctx, pool, nil, cw.ID, writableBlockScopes(ar), nil)
	if err != nil {
		return &confirmOutcome{Kind: confirmInfraErr, Op: cw.Op, Err: err}
	}
	if base == nil {
		return &confirmOutcome{Kind: confirmTOCTOUGone, Op: cw.Op, BlockID: cw.ID}
	}
	if base.UpdatedAt.UTC().Format(time.RFC3339Nano) != cw.BaseUpdatedAt {
		return &confirmOutcome{Kind: confirmTOCTOUDrift, Op: cw.Op, BlockID: cw.ID}
	}
	return nil
}

// stagedCard is the open stage a confirm executes.
type stagedCard struct {
	*store.PendingWrite
	scopes []string // every scope the card writes into
}

// spend is the context for the store write that executes the card: its
// transaction consumes the card, so the card is spent exactly when the write
// is committed. For that one call: what follows the commit runs on ctx.
func (c stagedCard) spend(ctx context.Context) context.Context {
	return store.SpendPendingWrite(ctx, c.PendingWrite, c.scopes...)
}

// confirmNotOpen is the outcome of a write that did not get its card (spend):
// another confirm executed it first, it lapsed, or the request's key is gone
// (issues #555, #593). Nothing was written, and nil for every other end of a
// write.
func confirmNotOpen(err error, op string) *confirmOutcome {
	if rej := requestKeyGoneReject(err); rej != nil {
		return &confirmOutcome{Kind: confirmClaimRejected, Op: op, Reject: rej}
	}
	if errors.Is(err, store.ErrPendingWriteNotFound) {
		return confirmMissed(err, op)
	}
	return nil
}

// confirmMissed is the outcome of a hash without an open stage.
func confirmMissed(err error, op string) *confirmOutcome {
	var lapsed *store.PendingWriteLapsedError
	if errors.As(err, &lapsed) {
		return &confirmOutcome{Kind: confirmLapsed, Op: op, Lapsed: lapsed}
	}
	return &confirmOutcome{Kind: confirmMiss, Op: op}
}

// confirmDrifted is out, the refusal of a card whose block changed or is gone,
// unless the change is the card's own write: another confirm of the hash
// executed it since this one looked it up. The block's change and the card's
// consume are one commit, so a look at the card after the one at the block
// tells them apart.
func confirmDrifted(ctx context.Context, pool *pgxpool.Pool, pw *store.PendingWrite, out confirmOutcome) confirmOutcome {
	if out.Kind != confirmTOCTOUDrift && out.Kind != confirmTOCTOUGone {
		return out
	}
	err := store.PendingWriteMissed(ctx, pool, pw)
	switch {
	case err == nil:
		return out
	case errors.Is(err, store.ErrPendingWriteNotFound):
		return *confirmMissed(err, out.Op)
	}
	return confirmOutcome{Kind: confirmInfraErr, Op: out.Op, Err: err}
}

// refuseCard ends a card whose execute was refused, also for a client that has
// left: the refusal rolled the write back and with it the card's consume. A
// card it cannot end stays open and is logged; a confirm of it is refused
// again, or executes the write should its cause be gone.
func refuseCard(ctx context.Context, pool *pgxpool.Pool, card stagedCard) {
	ctx, cancel := followUpContext(ctx)
	defer cancel()
	if err := store.RefusePendingWrite(ctx, pool, card.PendingWrite, card.scopes...); err != nil && !errors.Is(err, store.ErrRequestKeyGone) {
		logRequestError(ctx, "confirm: a refused stage stays open", "error", err, "pending_id", card.ID)
	}
}

// executeConfirm runs the complete confirm sequence for one payload hash,
// strictly per-key (D1-M4: lookup and consume are bound to ar.ApiKeyID).
// Every reject before the execute leaves the stage token intact (D1-M1/D1-M3
// pattern); the execute mirrors the direct paths byte-for-byte (store: upsert +
// classify + temporal; update: UpdateBlock + finishBlockUpdate; archive:
// DeleteBlock), and its transaction consumes the token: the atomic replay
// guard, and the reason a client that leaves never spends a card for nothing.
func executeConfirm(ctx context.Context, pool *pgxpool.Pool, blocktypes *blocktype.Registry, ar *auth.AuthResult, payloadHash string) confirmOutcome {
	pw, err := store.LookupPendingWrite(ctx, pool, ar.ApiKeyID, payloadHash)
	if errors.Is(err, store.ErrPendingWriteNotFound) {
		return *confirmMissed(err, "")
	}
	if err != nil {
		return confirmOutcome{Kind: confirmInfraErr, Err: err}
	}

	var cw store.CanonicalWrite
	if err := json.Unmarshal(pw.Payload, &cw); err != nil {
		slog.Error("confirm: staged payload unmarshal failed", "error", err, "pending_id", pw.ID)
		return confirmOutcome{Kind: confirmUnreadable}
	}
	if !confirmOpKnown(cw.Op) || cw.Scope != pw.Scope {
		slog.Error("confirm: staged payload names an unknown op or another scope", "op", cw.Op, "pending_id", pw.ID)
		return confirmOutcome{Kind: confirmUnreadable}
	}

	// D1-M1: re-validate against the CURRENT key rights, on the un-consumed
	// row — a shrunk right rejects without burning the stage token.
	if out := confirmScopeReject(ar, cw, pw.Scope); out != nil {
		return *out
	}

	// W02-10 A1, re-validated exactly like D1-M1 above and on the same
	// un-consumed row: a staged write may carry a reference to a context block,
	// and the right to SEE that block can shrink between staging and confirm.
	// The card promised an edge to a block this key could read; if it no longer
	// can, the edge must not be written, and the stage survives to expire.
	if cw.ContextBlockID != "" {
		visible, err := store.BlockVisible(ctx, pool, cw.ContextBlockID, ar.ReadScopes)
		if err != nil {
			return confirmOutcome{Kind: confirmInfraErr, Op: cw.Op, Err: err}
		}
		if !visible {
			return confirmOutcome{Kind: confirmBlockRefGone, Op: cw.Op, BlockID: cw.ContextBlockID}
		}
	}

	// I7 claim gates, re-validated on the un-consumed row (W01-2a
	// Nachbesserung, review finding #4 — major). The gates ran at STAGE time
	// only, and a card outlives its staging: `writes.confirm_ttl` defaults to
	// 600 s and is documented as "0 = never expires", so every card issued
	// before this wave deployed would have executed after it — a block in a
	// reserved category, a block with type_source='manual' on a derived type,
	// the full B14 outcome the wave exists to prevent. The same holds whenever
	// the reservation list itself moves (D-02's distill.category
	// reconciliation): old cards must not execute under the old list.
	//
	// Placed with D1-M1/D1-M3, i.e. BEFORE the execute: a claim rejection is
	// the server refusing, not the client spending — the token survives, and a
	// client that fixes the payload re-stages instead of losing the write.
	//
	// For op 'update' the empty-value convention does the field selection: a
	// field the card does not carry is "" / nil and claimReject reads that as
	// "not part of this write". The blob ops carry no block claim at all.
	if rej := confirmClaimReject(ctx, blocktypes, cw); rej != nil {
		return confirmOutcome{Kind: confirmClaimRejected, Op: cw.Op, Reject: rej}
	}

	// D1-M3 TOCTOU guard for staged updates and archives (#201): the confirm
	// executes only against the exact block state the card was rendered for.
	// Also on the un-consumed row — drift rejects, the client re-reads and
	// re-stages.
	if out := confirmDriftReject(ctx, pool, ar, cw); out != nil {
		return confirmDrifted(ctx, pool, pw, *out)
	}
	// A staged batch (#211): the claim re-check above, for each of its items
	// (their scopes: confirmScopeReject) — on the un-consumed row, like theirs.
	if out := confirmBatchReject(ctx, pool, blocktypes, ar, cw); out != nil {
		return confirmDrifted(ctx, pool, pw, *out)
	}

	// The level of a web-chat write, read here for both of its ops (issue #750).
	floor, err := stagedFloor(ctx, pool, pw, cw)
	if err != nil {
		return confirmOutcome{Kind: confirmInfraErr, Op: cw.Op, Err: err}
	}
	cw.SensitivityFloor = string(floor)

	card := stagedCard{PendingWrite: pw, scopes: []string{pw.Scope}}
	for _, it := range cw.Items {
		card.scopes = append(card.scopes, it.Scope)
	}
	out := executeStaged(ctx, pool, blocktypes, ar, cw, card)
	switch out.Kind {
	case confirmExecGone, confirmExecRejected, confirmExecDrift:
		refuseCard(ctx, pool, card)
	case confirmOK:
		noteCardLevel(ctx, pool, cw, payloadHash, out.Block)
	}
	return out
}

// noteCardLevel keeps on the card in its conversation the level its confirm
// stored the block at (store.NoteStagedStored, issue #750), for a client that
// loads the conversation again. The write is committed: this runs detached from
// the client, and without it the card shows what the conversation gives it, as
// before.
func noteCardLevel(ctx context.Context, pool *pgxpool.Pool, cw store.CanonicalWrite, payloadHash string, block *store.Block) {
	if cw.ChatSession == "" || block == nil {
		return
	}
	ctx, cancel := followUpContext(ctx)
	defer cancel()
	if err := store.NoteStagedStored(ctx, pool, cw.ChatSession, payloadHash, backends.Sensitivity(block.Sensitivity)); err != nil {
		slog.Warn("confirm: the stored level could not be kept on the card", "error", err, "block_id", block.ID)
	}
}

// executeStaged runs the card's op. Each arm hands card.spend(ctx) to the one
// store write it makes and answers a write that did not get the card with
// confirmNotOpen, before it reads any other cause.
func executeStaged(ctx context.Context, pool *pgxpool.Pool, blocktypes *blocktype.Registry, ar *auth.AuthResult, cw store.CanonicalWrite, card stagedCard) confirmOutcome {
	switch cw.Op {
	case store.OpBlobStore, store.OpBlobLink:
		return executeConfirmedBlobOp(ctx, pool, ar, cw, card)
	case store.OpArchive:
		return executeConfirmedArchive(ctx, pool, ar, cw, card)
	case store.OpStoreBatch:
		return executeConfirmedStoreBatch(ctx, pool, blocktypes, ar, cw, card)
	case "update":
		return executeConfirmedUpdate(ctx, pool, blocktypes, ar, cw, card)
	}
	return executeConfirmedStore(ctx, pool, blocktypes, ar, cw, card)
}

// executeConfirmedUpdate runs op 'update'.
func executeConfirmedUpdate(ctx context.Context, pool *pgxpool.Pool, blocktypes *blocktype.Registry, ar *auth.AuthResult, cw store.CanonicalWrite, card stagedCard) confirmOutcome {
	data := updateDataFromCanonical(cw)
	// The drift check read without a lock; the pin makes the
	// statement itself refuse a row that moved since (issue #406), so a
	// staged content — an edit list resolved at stage time included — never
	// overwrites a change it did not see.
	noteToolBlock(ctx, cw.ID)
	base, err := time.Parse(time.RFC3339Nano, cw.BaseUpdatedAt)
	if err != nil {
		noteToolWrite(ctx, err)
		slog.Error("confirm: staged update base unreadable", "error", err, "pending_id", card.ID)
		return confirmOutcome{Kind: confirmUnreadable, Op: cw.Op}
	}
	data.ExpectUpdatedAt = &base
	data.SensitivityFloor = backends.Sensitivity(cw.SensitivityFloor)
	block, _, err := store.UpdateBlock(card.spend(ctx), pool, cw.ID, data, writableBlockScopes(ar))
	if out := confirmNotOpen(err, cw.Op); out != nil {
		return *out
	}
	if errors.Is(err, store.ErrBlockChanged) {
		return confirmOutcome{Kind: confirmExecDrift, Op: cw.Op, BlockID: cw.ID}
	}
	if rej := updateFailureReject(err); rej != nil {
		// The caller's input, not a fault: no ERROR line (#227, #280).
		return confirmOutcome{Kind: confirmExecRejected, Op: cw.Op, Reject: rej.prefixed(confirmIdentityTakenPrefix)}
	}
	if err != nil {
		noteToolWrite(ctx, err)
		logRequestError(ctx, "confirm: confirmed update execute failed", "error", err, "write_outcome", writeOutcome(err), "pending_id", card.ID)
		return confirmOutcome{Kind: confirmExecErr, Op: cw.Op, Err: err}
	}
	if block == nil {
		// Vanished between the TOCTOU read and the execute.
		return confirmOutcome{Kind: confirmExecGone, Op: cw.Op, BlockID: cw.ID}
	}
	// Committed: noted before the afterwork, so a fault there leaves the
	// MCP line saying what was written (issue #483).
	noteToolWrite(ctx, nil)
	finishBlockUpdate(ctx, pool, blocktypes, data, block, RequestIDFromContext(ctx))
	return confirmOutcome{Kind: confirmOK, Op: cw.Op, Block: block}
}

// executeConfirmedStore runs op 'store'.
func executeConfirmedStore(ctx context.Context, pool *pgxpool.Pool, blocktypes *blocktype.Registry, ar *auth.AuthResult, cw store.CanonicalWrite, card stagedCard) confirmOutcome {
	// op 'store': execute over the SAME path as the direct store tools
	// (upsert + classify + temporal). cw.Scope is the scope the stage gates
	// RESOLVED — the key's home scope, or, since E-M4, the explicit scope the
	// staging call named and passed the gate with — re-validated above against
	// the key's current rights.
	//
	// scopeExplicit stays false, and E-M4 does not change that: the flag only
	// adds `scope = EXCLUDED.scope` to the ON CONFLICT UPDATE, whose conflict
	// target is (category, title, scope) — the conflicting row therefore
	// already carries this scope, and the assignment can move nothing. A
	// staged write lands in cw.Scope either way.
	sens := store.SensitivityWrite{
		Value:    backends.Sensitivity(cw.Sensitivity),
		Manual:   cw.SensitivityManual,
		Detector: cw.SensitivityDetect,
		Floor:    backends.Sensitivity(cw.SensitivityFloor),
	}
	var classifySet *blocktype.Set
	if blocktypes != nil {
		classifySet = blocktypes.SnapshotForRequest(ctx)
	}
	block, err := upsertStoreBlock(card.spend(ctx), pool, classifySet, ar.ApiKeyID, cw.Category, cw.Title, cw.Content, cw.Tags, cw.Metadata,
		cw.Scope, false, sens, cw.Type, cw.Supersedes)
	if out := confirmNotOpen(err, cw.Op); out != nil {
		return *out
	}
	if rej := supersedesReject(err); rej != nil {
		return confirmOutcome{Kind: confirmExecRejected, Op: cw.Op, Reject: rej.prefixed(confirmSupersedesPrefix)}
	}
	if rej := retypeBoundReject(err); rej != nil {
		return confirmOutcome{Kind: confirmExecRejected, Op: cw.Op, Reject: rej.prefixed(confirmSupersedesPrefix)}
	}
	if rej := provenanceRejectOr(err, nil); rej != nil {
		// The answer the direct store gives (provenance_protected): the caller's
		// payload, not a server fault (issue #275).
		return confirmOutcome{Kind: confirmExecRejected, Op: cw.Op, Reject: rej.prefixed(confirmSupersedesPrefix)}
	}
	if rej := sizeCapReject(err); rej != nil {
		// A card staged before the tag cap (issue #569): the size cap the
		// stage gates answer since, not the index's 500. Or metadata the
		// store merges into the stored document of identical content, over
		// the block's bound only together.
		return confirmOutcome{Kind: confirmExecRejected, Op: cw.Op, Reject: rej.prefixed(confirmSupersedesPrefix)}
	}
	if err != nil {
		noteToolWrite(ctx, err)
		logRequestError(ctx, "confirm: confirmed write execute failed", "error", err, "write_outcome", writeOutcome(err), "pending_id", card.ID)
		return confirmOutcome{Kind: confirmExecErr, Op: cw.Op, Err: err}
	}
	noteToolWrite(ctx, nil)
	noteToolBlock(ctx, block.ID)

	// The confirmed write is committed: its afterwork runs detached from the
	// client (issue #453).
	ctx, cancel := followUpContext(ctx)
	defer cancel()
	if _, err := store.ClassifyBlockAfterUpsert(ctx, pool, classifySet, block.ID, block.Title, block.Metadata); err != nil {
		slog.Warn("confirm: auto-classify failed", "error", err, "block_id", block.ID)
	}
	_, _ = store.RefreshBlockTemporal(ctx, pool, block)

	return confirmOutcome{Kind: confirmOK, Op: cw.Op, Block: block, Supersedes: cw.Supersedes}
}

// confirmOpKnown is the op whitelist of the staged-write surface. An op the
// execute cannot run must never reach it: a row carrying one is either
// tampered with or written by a version this binary is not, and both collapse
// into confirmUnreadable.
func confirmOpKnown(op string) bool {
	switch op {
	case "store", "update", store.OpBlobStore, store.OpBlobLink, store.OpArchive, store.OpStoreBatch:
		return true
	default:
		return false
	}
}

// executeConfirmedBlobOp runs the two blob ops.
//
// No booking on either arm — the budget was charged at stage time
// (mcpStageBlobStore / mcpStageBlobLink), exactly as it is for a staged block
// write. No classify and no temporal enrichment either: a blob is not a
// retrieval source. The scope was re-validated by the caller through the same
// writableBlockScopes formula a direct write runs, so a right shrunk after
// staging rejects there as it does for a block.
//
// op 'blob_link' (W02-10) re-runs the DIRECT path's statement, scope filter
// included: cw.ID is the blob, cw.ContextBlockID the block whose visibility was
// re-checked before the execute. A blob that left the writable scopes in the
// meantime answers nil and lands in confirmExecGone — the token is spent, the
// client re-stages (rejected finding D1-m2).
func executeConfirmedBlobOp(ctx context.Context, pool *pgxpool.Pool, ar *auth.AuthResult, cw store.CanonicalWrite, card stagedCard) confirmOutcome {
	if cw.Op == store.OpBlobLink {
		noteToolBlob(ctx, cw.ID)
		blob, err := store.UpdateBlobBlockRef(card.spend(ctx), pool, cw.ID, cw.ContextBlockID, writableBlockScopes(ar))
		if out := confirmNotOpen(err, cw.Op); out != nil {
			return *out
		}
		if err != nil {
			noteToolStatement(ctx, err)
			logRequestError(ctx, "confirm: confirmed blob link execute failed", "error", err, "write_outcome", statementOutcome(err), "pending_id", card.ID)
			return confirmOutcome{Kind: confirmExecErr, Op: cw.Op, Err: err}
		}
		if blob == nil {
			return confirmOutcome{Kind: confirmExecGone, Op: cw.Op}
		}
		noteToolWrite(ctx, nil)
		noteToolBlob(ctx, blob.ID)
		return confirmOutcome{Kind: confirmOK, Op: cw.Op, Blob: blob}
	}

	blob, err := store.UpsertBlob(card.spend(ctx), pool, cw.Category, cw.Title, cw.Filename, cw.MimeType, cw.Scope, cw.Data, cw.Tags, cw.Metadata, cw.ContextBlockID)
	if out := confirmNotOpen(err, cw.Op); out != nil {
		return *out
	}
	if rej := sizeCapReject(err); rej != nil {
		// A card staged before the tag cap (issue #569): nothing written.
		return confirmOutcome{Kind: confirmExecRejected, Op: cw.Op, Reject: rej.prefixed(confirmBlobStorePrefix)}
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && strings.HasPrefix(pgErr.Code, "23") {
		// An integrity-constraint violation is the request's, answered as the
		// direct blob_store answers it (blobConstraintError), not as a server
		// fault (issue #275).
		status, reason := blobConstraintError(pgErr)
		return confirmOutcome{Kind: confirmExecRejected, Op: cw.Op,
			Reject: classConstraint.rejectStatus(status, reason).prefixed(confirmBlobStorePrefix)}
	}
	if err != nil {
		noteToolStatement(ctx, err)
		logRequestError(ctx, "confirm: confirmed blob write execute failed", "error", err, "write_outcome", statementOutcome(err), "pending_id", card.ID)
		return confirmOutcome{Kind: confirmExecErr, Op: cw.Op, Err: err}
	}
	noteToolWrite(ctx, nil)
	noteToolBlob(ctx, blob.ID)
	return confirmOutcome{Kind: confirmOK, Op: cw.Op, Blob: blob}
}

// executeConfirmedArchive runs op 'archive' (#201), over the
// statement the direct archive tool and REST manage delete run: DeleteBlock
// within the key's CURRENT write scopes, the provenance exclusion in its WHERE.
// The drift pin was re-checked before the execute; a block that left the
// writable scopes in between answers nil and lands in confirmExecGone — the
// token is spent, the client re-stages (rejected finding D1-m2). No booking:
// the budget was charged at stage time, as for every staged op.
func executeConfirmedArchive(ctx context.Context, pool *pgxpool.Pool, ar *auth.AuthResult, cw store.CanonicalWrite, card stagedCard) confirmOutcome {
	noteToolBlock(ctx, cw.ID)
	block, err := store.DeleteBlock(card.spend(ctx), pool, cw.ID, writableBlockScopes(ar))
	if out := confirmNotOpen(err, cw.Op); out != nil {
		return *out
	}
	if rej := provenanceRejectOr(err, nil); rej != nil {
		// Concurrent writes, nothing archived (issue #547): the caller's
		// remedy is a new stage, as the prefix says. Or the block became one
		// no client archives after the stage looked at it: a derivative, or
		// held from a pack as untrusted (migration 219).
		return confirmOutcome{Kind: confirmExecRejected, Op: cw.Op, Reject: rej.prefixed(confirmArchivePrefix)}
	}
	if err != nil {
		noteToolWrite(ctx, err)
		logRequestError(ctx, "confirm: confirmed archive execute failed", "error", err, "write_outcome", writeOutcome(err), "pending_id", card.ID)
		return confirmOutcome{Kind: confirmExecErr, Op: cw.Op, Err: err}
	}
	if block == nil {
		return confirmOutcome{Kind: confirmExecGone, Op: cw.Op, BlockID: cw.ID}
	}
	noteToolWrite(ctx, nil)
	return confirmOutcome{Kind: confirmOK, Op: cw.Op, Block: block}
}

// confirmBlockRefGoneMsg is the W02-10 A1 reject wording, shared by both
// confirm surfaces. It names neither the block nor whether it ever existed —
// the same reason blobBlockRefNotFoundMsg does not.
const confirmBlockRefGoneMsg = "confirm rejected: the referenced context_block_id is no longer visible for this key — the staged write stays pending until it expires"

// confirmScopeRejectMsg is the D1-M1 reject wording — identical on every
// surface (MCP text and HTTP body agree since D-W5/D-W6b).
func confirmScopeRejectMsg(scope string) string {
	return fmt.Sprintf("confirm rejected: scope %q is no longer writable for this key — the staged write stays pending until it expires", scope)
}

// scopeRejectMsg is a confirmScopeRejected outcome in the D1-M1 wording, the
// refused item of a staged batch named in front of it: the text both confirm
// surfaces answer.
func (o confirmOutcome) scopeRejectMsg() string {
	return o.Item + confirmScopeRejectMsg(o.Scope)
}

// confirmBlockOpNoun names the staged by-id block op in the wordings both
// confirm surfaces share: an archive (#201) names itself, every other op keeps
// the verbatim D-W6a "update" texts.
func confirmBlockOpNoun(op string) string {
	if op == store.OpArchive {
		return "archive"
	}
	return "update"
}

// confirmTOCTOUGoneMsg / confirmTOCTOUDriftMsg are the D1-M3 reject wordings
// (for op 'update' verbatim the D-W6a texts — both surfaces share them).
func confirmTOCTOUGoneMsg(op string) string {
	return fmt.Sprintf(
		"confirm rejected: the target block no longer exists in a writable scope — the staged %s stays pending until it expires",
		confirmBlockOpNoun(op))
}

// driftMsg is the wording of a drift refusal: before the execute
// (confirmTOCTOUDrift) the stage stays, in it (confirmExecDrift, issue
// #406) the message says the token is spent. Both surfaces answer it with the
// status the drift has always had (409 on REST).
func (o confirmOutcome) driftMsg() string {
	if o.Kind == confirmExecDrift {
		return o.Item + confirmIdentityTakenPrefix + fmt.Sprintf(
			"block %s changed while this update was confirmed (lost-update protection) — re-read the block and stage the update again", o.BlockID)
	}
	return o.Item + confirmTOCTOUDriftMsg(o.Op, o.BlockID)
}

func confirmTOCTOUDriftMsg(op, blockID string) string {
	noun := confirmBlockOpNoun(op)
	return fmt.Sprintf(
		"confirm rejected: block %s changed since this %s was staged (lost-update protection) — re-read the block and stage the %s again; the stale stage expires on its own",
		blockID, noun, noun)
}

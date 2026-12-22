package dream

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"slices"
	"time"

	"github.com/GottZ/ctx/internal/blocktype"
	"github.com/GottZ/ctx/internal/pgxdb"
	"github.com/GottZ/ctx/internal/store"
	"github.com/jackc/pgx/v5"
)

// deletedLink captures what a stale-link DELETE returned, so the caller can
// revert side-effects (e.g. lifecycle_state='snapshot' set by ApplySupersedes
// when the supersedes-link was first written).
type deletedLink struct {
	TargetID     string
	Relationship string
}

// deleteStaleLinks removes UNPINNED context_dream_links rows for sourceID
// whose target_block_id is not in keptTargets. If keptTargets is empty, ALL
// unpinned rows for sourceID are deleted (caller must guard against this when
// the empty state is a transient LLM failure rather than a deliberate
// clear-out). Pinned rows (M119, human-confirmed via manage
// dream-link-resolve) are never swept — an operator verdict outlives any
// later LLM cycle that no longer re-emits the link; the only removal path for
// a pinned link is the explicit delete-resolve (store.DreamLinkResolve).
// Because pinned rows are never deleted here, their supersedes side-effect is
// never reverted here either — exactly the intended asymmetry.
// Returns the rows that were deleted so the caller can run targeted reverse
// effects (snapshot revert).
func deleteStaleLinks(ctx context.Context, tx pgx.Tx, sourceID string, keptTargets []string) ([]deletedLink, error) {
	var rows pgx.Rows
	var err error
	if len(keptTargets) == 0 {
		rows, err = tx.Query(ctx,
			`DELETE FROM context_dream_links
			WHERE source_block_id = $1::uuid
			  AND NOT pinned
			RETURNING target_block_id::text, relationship`,
			sourceID)
	} else {
		rows, err = tx.Query(ctx,
			`DELETE FROM context_dream_links
			WHERE source_block_id = $1::uuid
			  AND target_block_id != ALL($2::uuid[])
			  AND NOT pinned
			RETURNING target_block_id::text, relationship`,
			sourceID, keptTargets)
	}
	if err != nil {
		return nil, fmt.Errorf("delete stale: %w", err)
	}
	defer rows.Close()

	var deleted []deletedLink
	for rows.Next() {
		var d deletedLink
		if err := rows.Scan(&d.TargetID, &d.Relationship); err != nil {
			return nil, fmt.Errorf("scan deleted: %w", err)
		}
		deleted = append(deleted, d)
	}
	return deleted, rows.Err()
}

// replaceStaleLinks deletes unpinned context_dream_links for sourceID that
// are not in keptTargets and returns the targets of the deleted supersedes
// links (pinned links survive the sweep, see deleteStaleLinks). The caller
// reconciles those targets together with the rest of the transaction's
// supersedes targets (store.ReconcileSupersedesTargets) — not here, one by one, so
// the target locks are taken once, in id order, at the end of the transaction.
//
// Welle 46 Convention-Switch (2026-05-22): under the English convention
// "A supersedes B" → A=source=newer, B=target=outdated. ApplySupersedes
// therefore marks the TARGET as snapshot with superseded_by=source. The
// reconcile mirrors that: the deleted target's snapshot status (set when
// the supersedes-link was first written) is undone when no valid superseder
// remains.
func replaceStaleLinks(ctx context.Context, tx pgx.Tx, sourceID string, keptTargets []string) ([]string, error) {
	deleted, err := deleteStaleLinks(ctx, tx, sourceID, keptTargets)
	if err != nil {
		return nil, fmt.Errorf("dream: delete stale links: %w", err)
	}
	var supersedesTargets []string
	for _, d := range deleted {
		if d.Relationship == "supersedes" {
			supersedesTargets = append(supersedesTargets, d.TargetID)
		}
	}
	return supersedesTargets, nil
}

// carriesSupersedes reports whether a batch may write a supersedes link: a
// link of that class in its input. The input is the superset — coercion inside
// WriteLinks (coerceCategoryFactual) only ever turns factual into topical.
func carriesSupersedes(links []Link) bool {
	for _, l := range links {
		if l.Relationship == "supersedes" {
			return true
		}
	}
	return false
}

// errUnregisteredSourceType leaves the link transaction WITHOUT committing
// for the one exit that is not an error to the caller: an unregistered
// source type rejects the whole batch fail-closed and returns (0, nil).
// pgxdb.Write commits on a nil return, so the exit needs an error to travel
// on; it is translated back to (0, nil) directly behind the closure.
// writelinks_test.go:476 is the probe: that test sets NO commit expectation.
var errUnregisteredSourceType = errors.New("dream: source type not registered")

// ErrSourceLeftScope: the batch's source is no longer a live block of the
// scope the cycle picked it in (moved or archived since the pick). The batch
// writes nothing; RunDreamCycle books it as a transient miss, so a moved
// block is picked again soon in its new scope.
var ErrSourceLeftScope = errors.New("dream: write links: the source left the scope it was picked in")

// ErrTargetsRewritten: the target of every link the batch could have written
// holds another title or content than the cycle read (issue #452). The batch
// writes nothing. The model did find relations of the source's text, so the
// cycle is booked as a completed one that is not inert.
var ErrTargetsRewritten = errors.New("dream: write links: the targets were rewritten since the cycle read them")

// readAnotherText reports whether a link of the batch is a verdict on another
// text than holds, the one the source holds (issue #452).
func readAnotherText(links []Link, holds store.TextVersion) bool {
	return slices.ContainsFunc(links, func(l Link) bool {
		return l.Read != (LinkRead{}) && l.Read.Source != holds
	})
}

// WriteLinks persists dream links to the database within a transaction.
// Enforces same-scope rule: only creates links between blocks of the same scope.
// Checks is_archived on target blocks (Race condition mitigation V6).
//
// set is the cycle's resolved block-type policy snapshot (WF T8, design/01
// §4.4 #20/#21). It gates two ways, both fail-closed (§5.1):
//   - target types: dream.linkable acts on BOTH sides (§3.3 R1) — a target
//     whose type is not linkable, or not registered, never receives a link,
//     regardless of how it entered the candidate set;
//   - link classes: the SOURCE type's dream.link_classes restrict which
//     semantic classes this batch may write (nil/empty = all). An
//     unregistered source type rejects the whole batch (loud WARN — the
//     pick should never have chosen it).
//
// nil set is a wiring bug and fails loudly (RunGuardBatch pattern).
//
// Replace-Semantik (S25 Welle 7): when the cycle produces at least one
// successfully-written link, stale links for the same source are removed
// inside the same transaction. ApplySupersedes-side-effects on previously
// snapshot-marked blocks are reverted when the supersedes-link is deleted.
// 0-written cycles do NOT trigger replace — that path is reserved for
// transient LLM failures (Pessimist M1: stochastic empty responses must
// not be destructive).
//
// unevaluated names the candidates the cycle's eval left out of its prompt
// (#733, its budget pass). Their existing links are no stale links: the
// cycle has no verdict on them, so the replace sweep keeps them as they are:
// not deleted, not re-written, and a supersedes target among them keeps its
// snapshot. A link to such a target in links is still written: the batch
// carries only what the cycle confirmed (the eval's answer is filtered to the
// candidates its prompt shows, a recurrent link is the recurrence confirm's
// own verdict). A caller that evaluated every target passes none.
//
// A link that names the texts its verdict was given on (Link.Read, issue #452)
// lands only while both blocks hold them. A source with another title or
// content writes nothing and answers store.ErrTextChanged. A target with
// another one loses its link of this batch and is kept from the sweep like an
// unevaluated one: the cycle has no verdict on the text it holds, so its
// existing link and its lifecycle stay as they are. When such drops leave
// nothing to write, the answer is ErrTargetsRewritten, not (0, nil). Both texts are
// read without a row lock: a write of either that commits after the read
// leaves what it leaves when it comes after the batch. Only the reconcile
// writes a target row, so it compares the text again under its lock
// (store.ReconcileSupersedesVerdicts); a target rewritten in between rolls the
// batch back with store.ErrTextChanged. A target the model found no link to is
// not in links; the caller names it in unevaluated when its text changed
// (rewrittenCandidates).
//
// The supersedes side-effect (snapshot marking, restore, pointer moves) runs
// once at the END of the transaction over every target whose supersedes state
// the batch may have changed — written supersedes links, links re-classified
// away from supersedes, and deleted stale supersedes links — locked in id
// order (store.ReconcileSupersedesTargets). Nothing in the per-link loop locks a
// target row beyond the foreign-key FOR KEY SHARE of the INSERT.
//
// Cyclomatic complexity vs lint cap: the V5/V6/V8/V9/V10 structural checks
// plus the T8 type-policy gates (target-linkable, link-class) form a linear
// filter chain in one loop body — extracting them would obscure the per-link
// decision flow without reducing real complexity.
//
// pool is the minimum *pgxpool.Pool surface this function needs, composed from
// the two pgxdb handles it actually uses. Naming the SHAPE rather than the
// pool type is what lets tests pass a pgxmock-backed pool without exercising a
// real database; *pgxpool.Pool implicitly satisfies it.
//
//nolint:cyclop,gocognit // pipeline function with linear V5/V6/V8/V9/V10 + T8 policy filter chain
func WriteLinks(ctx context.Context, pool interface {
	pgxdb.Beginner
	pgxdb.Execer
}, set *blocktype.Set, sourceID, sourceScope string, sourceQuality float64, links []Link, unevaluated ...string) (int, error) {
	if len(links) == 0 {
		return 0, nil
	}
	if set == nil {
		return 0, fmt.Errorf("dream: write links: nil block-type policy set (registry not wired?)")
	}

	written := 0
	err := pgxdb.Write(ctx, pool, pgxdb.Stages{
		Begin:  "dream: begin tx",
		Commit: "dream: commit links",
	}, func(tx pgx.Tx) error {
		// A batch that may write a supersedes guess takes the scope's guess
		// lock first, exclusively: two such batches each walk committed links
		// only, so side by side they could each miss the other's guess and
		// close a cycle together. The input decides, before any row lock: the
		// per-link coerce below never turns another class into supersedes, so
		// a batch without a supersedes candidate cannot write one (it can still
		// delete or re-classify one, which closes no cycle). First, before the
		// scope lock (issue #284): the guard run's archive verdict holds the
		// guess lock shared until its batch commits, and a batch that waited
		// for it while holding the scope lock shared would hold the scope's
		// exclusive writers (block batches, declarations, archives) behind the
		// guard batch too. Waiting here it holds nothing; only the dream
		// batches with a guess and the guard's verdicts take this lock.
		if carriesSupersedes(links) {
			if err := store.LockSupersedesGuesses(ctx, tx, sourceScope); err != nil {
				return err
			}
		}
		// Issue #197: the scope's supersedes lock comes next, before any row
		// lock of the batch, in SHARED mode (store.ShareSupersedesScope): a
		// store declaring a supersedes holds it exclusively and so never
		// interleaves with a batch, nor does an archive or a scope move of a
		// block of the scope (issue #284: the move locks the block and its
		// supersedes targets and then sweeps the block's link rows, the batch
		// locks link rows and then the targets of its reconcile — side by
		// side, PostgreSQL ended one of them with 40P01). The cycle walk below then reads every
		// declaration committed before this batch, and a declaration after it
		// waits and sees this batch's links in its own walk. Taken for every
		// batch, not only for one carrying a supersedes link: a batch that
		// meets a declared row through ON CONFLICT locks that link row, and a
		// declaration of the same pair waiting for it while holding the source
		// would close a lock cycle with the batch's next insert (FOR KEY SHARE
		// on the source).
		if err := store.ShareSupersedesScope(ctx, tx, sourceScope); err != nil {
			return err
		}

		// Fetch source block metadata for structural checks. updated_at is no
		// longer consulted (Welle 46: supersedes uses created_at, causal uses
		// created_at) — kept in the SELECT for column-stability but discarded.
		var srcCategory string
		var srcUpdatedAt, srcCreatedAt time.Time
		var srcTitle, srcTypeName, srcScope, srcContentHash string
		var srcArchived bool
		srcErr := tx.QueryRow(ctx,
			`SELECT category, updated_at, created_at, title, type_name, scope, is_archived, content_hash FROM context_blocks WHERE id = $1`,
			sourceID,
		).Scan(&srcCategory, &srcUpdatedAt, &srcCreatedAt, &srcTitle, &srcTypeName, &srcScope, &srcArchived, &srcContentHash)
		_ = srcUpdatedAt

		// Issue #284: sourceScope is the scope the cycle picked the block in,
		// minutes ago, and the locks above are that scope's. A source moved to
		// another scope or archived since then gets no links: they would carry
		// the old scope against a source in the new one, under locks that do
		// not order this batch against an archive, a move or a declaration
		// there. The read comes after the scope lock, in a statement of its
		// own: an archive or a move of the source through
		// store.lockSupersedesSource holds that lock exclusively, so one that
		// committed before is seen here and none commits until this batch
		// does. So do the guard's archives (its resolves through the same lock
		// pass; its archive verdict takes the lock without waiting, and leaves
		// the block pending while a batch holds it), and an archive or move
		// whose lock pass missed the block runs again until it holds the lock
		// (issue #284). A vanished row (srcErr) keeps its old exit below: no
		// type, rejected fail-closed.
		if srcErr == nil && (srcScope != sourceScope || srcArchived) {
			slog.Info("dream: write links skipped — the source left the scope it was picked in",
				"source", sourceID, "picked_scope", sourceScope, "scope", srcScope, "archived", srcArchived)
			return ErrSourceLeftScope
		}
		if srcErr == nil && readAnotherText(links, store.TextVersion{Title: srcTitle, ContentHash: srcContentHash}) {
			return fmt.Errorf("dream: write links: source: %w", store.ErrTextChanged)
		}

		// WF T8 (§4.4 #20): resolve the SOURCE type's link-class policy. An
		// unregistered source type (incl. a vanished source row — the ignored
		// scan above leaves "") is fail-closed: no class allowed, whole batch
		// rejected loudly. nil/empty link_classes = all classes allowed.
		srcPolicy, srcKnown := set.Resolve(srcTypeName)
		if !srcKnown {
			slog.Warn("dream: write links rejected — source type not registered (fail-closed)",
				"source", sourceID, "type_name", srcTypeName)
			return errUnregisteredSourceType
		}
		var allowedClasses map[string]bool
		if len(srcPolicy.Dream.LinkClasses) > 0 {
			allowedClasses = make(map[string]bool, len(srcPolicy.Dream.LinkClasses))
			for _, c := range srcPolicy.Dream.LinkClasses {
				allowedClasses[c] = true
			}
		}

		keptTargets := make([]string, 0, len(links))
		var supersedesTargets []string
		// Targets whose text is not the one the verdict was given on, and the
		// texts of the others, which the reconcile compares again.
		var rewritten []string
		readText := map[string]store.TextVersion{}
		for _, link := range links {
			// Fetch target block scope + archived status + metadata for structural checks.
			// updated_at is no longer consulted (Welle 46: supersedes/causal use
			// created_at) — kept in the SELECT for column-stability but discarded.
			var targetScope string
			var targetArchived bool
			var targetQuality float64
			var targetCategory, targetTypeName, targetContentHash string
			var targetUpdatedAt, targetCreatedAt time.Time
			var targetTitle string
			var previousRelationship *string
			err := tx.QueryRow(ctx,
				`SELECT scope, is_archived, quality_score, category, updated_at, created_at, title, type_name, content_hash,
				        (SELECT relationship FROM context_dream_links
				          WHERE source_block_id = $2::uuid AND target_block_id = $1::uuid)
				 FROM context_blocks WHERE id = $1`,
				link.TargetID, sourceID,
			).Scan(&targetScope, &targetArchived, &targetQuality, &targetCategory, &targetUpdatedAt, &targetCreatedAt, &targetTitle, &targetTypeName, &targetContentHash, &previousRelationship)
			if err != nil {
				slog.Warn("dream: target block not found", "target_id", link.TargetID)
				continue
			}
			_ = targetUpdatedAt

			// V5/V6: scope + archived gate.
			if ok, reason := acceptScopeAndArchived(targetScope, sourceScope, targetArchived); !ok {
				slog.Debug("dream: link rejected", "src", sourceID, "tgt", link.TargetID, "reason", reason)
				continue
			}

			// WF T8 target gate: dream.linkable acts on the target side too
			// (§3.3 R1). Unknown type = fail-closed (§5.1).
			if tp, known := set.Resolve(targetTypeName); !known || !tp.Dream.Linkable {
				slog.Debug("dream: link rejected", "src", sourceID, "tgt", link.TargetID,
					"reason", "target type not dream-linkable", "type_name", targetTypeName)
				continue
			}

			// Issue #452: the verdict was given on the text the cycle read.
			if link.Read != (LinkRead{}) {
				if holds := (store.TextVersion{Title: targetTitle, ContentHash: targetContentHash}); holds != link.Read.Target {
					slog.Info("dream: link not written — the target's title or content changed since the cycle read it",
						"src", sourceID, "tgt", link.TargetID, "class", link.Relationship)
					rewritten = append(rewritten, link.TargetID)
					continue
				}
				readText[link.TargetID] = link.Read.Target
			}

			// V10: factual same-category coerce → topical.
			if newRel := coerceCategoryFactual(link.Relationship, srcCategory, targetCategory); newRel != link.Relationship {
				slog.Debug("dream: factual coerced to topical (same-category sibling)",
					"category", srcCategory, "src", sourceID, "tgt", link.TargetID)
				link.Relationship = newRel
			}

			// The write gate of the type as written (issue #625). The evaluation
			// gated the link on the categories the cycle read; where one changed
			// since, the coerce above gives another type than it gated.
			if link.gate != nil && !meetsGate(link.Confidence, link.gate(link.Relationship)) {
				slog.Debug("dream: link rejected", "src", sourceID, "tgt", link.TargetID,
					"reason", "below the write gate of the type as written", "class", link.Relationship, "confidence", link.Confidence)
				continue
			}

			// WF T8 link-class gate (post-coerce: the class as persisted): the
			// source type's dream.link_classes must carry the relationship.
			if allowedClasses != nil && !allowedClasses[link.Relationship] {
				slog.Debug("dream: link rejected", "src", sourceID, "tgt", link.TargetID,
					"reason", "link class not allowed for source type", "class", link.Relationship)
				continue
			}

			// V8 / Welle 46 (2026-05-22): supersedes structural pre-filter (same cat +
			// src NEWER than tgt by created_at + title sim). Direction inverted from
			// pre-Welle-46 ("src older") based on Sub-Agent 2 Semantic-Stichprobe:
			// natural-language "A supersedes B" requires A to be the authoritative
			// replacement (newer). Migration 043 swapped the persisted 15 inverted
			// records; this filter prevents new ones.
			//
			// Issue #197: a guess that closes a cycle with links already there
			// is dropped — the target superseding this source directly or
			// through a chain, typically one a writer declared against
			// created_at (declarations have no direction rule). The walk is
			// store.SupersedesWouldCycle, the declaration's own, under the
			// scope lock and the guess lock taken at the top of the
			// transaction, so it sees every declaration and every guess of the
			// scope committed before it; it runs only for supersedes
			// candidates and climbs only the blocks above the source.
			if link.Relationship == "supersedes" {
				var sim float64
				_ = tx.QueryRow(ctx, `SELECT similarity($1, $2)`, srcTitle, targetTitle).Scan(&sim)
				cycle, err := store.SupersedesWouldCycle(ctx, tx, sourceID, link.TargetID)
				if err != nil {
					slog.Warn("dream: supersedes cycle walk failed", "src", sourceID, "tgt", link.TargetID, "error", err)
					break // TX is in failed state after PG error — cannot continue.
				}
				if cycle {
					slog.Debug("dream: supersedes rejected", "src", sourceID, "tgt", link.TargetID, "reason", "closes a supersedes cycle")
					continue
				}
				if ok, reason := acceptSupersedes(srcCategory, targetCategory, srcCreatedAt, targetCreatedAt, sim); !ok {
					slog.Debug("dream: supersedes rejected", "src", sourceID, "tgt", link.TargetID, "reason", reason, "similarity", sim)
					continue
				}
			}

			// V9: causal predates check (created_at).
			if link.Relationship == "causal" {
				if ok, reason := acceptCausal(srcCreatedAt, targetCreatedAt); !ok {
					slog.Debug("dream: causal rejected", "src", sourceID, "tgt", link.TargetID, "reason", reason)
					continue
				}
			}

			// Weighted confidence: relationship_strength × source_quality × target_quality.
			// Persisted as `confidence` for downstream ranking signals.
			// Gates operate on `raw_confidence` (LLM self-assessment).
			weightedConfidence := link.Confidence * sourceQuality * targetQuality
			if math.IsNaN(weightedConfidence) || math.IsInf(weightedConfidence, 0) {
				weightedConfidence = 0.5
			}

			// A PINNED row is not re-classified or re-scored (issue #197): it is
			// a writer's declaration or an operator's verdict, and the sweep
			// already spares it (deleteStaleLinks). Re-writing it would let the
			// next guess turn a declared supersedes into a topical link — the
			// reconcile then restored its target — or drop its raw_confidence
			// under the query-side 0.7 gate. Such a link is left as it is, and
			// still counts as written: the cycle found it, so the back-off, the
			// quality update and the replace sweep behave as before.
			//
			// One pinned row gives way: the topical link the guard's LLM
			// verdict writes for an update or a conflict (guard.ApplyVerdict,
			// metadata.origin guard-verdict) to a supersedes guess of the same
			// pair. It is pinned so the replace sweep keeps it, not as anyone's
			// verdict on supersedes; holding it would keep dream from ever
			// retiring the older block of an update the verdict itself found
			// (review B7 of #635, round 2). The guess takes the row over as a
			// dream link like any other — unpinned, its own metadata — and the
			// reconcile at the end of the transaction decides the target.
			// Only a guess that retires a block anywhere else does
			// (store.SupersedesSnapshotConfidence on the weighted confidence,
			// the reconcile's gate): a weaker one would only unpin the
			// verdict's link, which the next cycle without the pair sweeps
			// away. And only while the link is the verdict's own: a person's
			// confirm drops the origin (store.DreamLinkResolve), and the link
			// is theirs (review C2 of #635, round 3).
			tag, err := tx.Exec(ctx,
				`INSERT INTO context_dream_links (source_block_id, target_block_id, relationship, confidence, raw_confidence, dream_version, scope, metadata)
				VALUES ($1::uuid, $2::uuid, $3, $4, $5, $6, $7, $8::jsonb)
				ON CONFLICT (source_block_id, target_block_id) DO UPDATE SET
					relationship = EXCLUDED.relationship,
					confidence = EXCLUDED.confidence,
					raw_confidence = EXCLUDED.raw_confidence,
					dream_version = EXCLUDED.dream_version,
					metadata = EXCLUDED.metadata,
					pinned = false,
					created_at = now()
				WHERE NOT context_dream_links.pinned
				   OR (EXCLUDED.relationship = 'supersedes' AND EXCLUDED.confidence >= $9::real
				       AND context_dream_links.metadata->>'origin' = 'guard-verdict')`,
				sourceID, link.TargetID, link.Relationship, weightedConfidence, link.Confidence, Version, sourceScope,
				`{}`, store.SupersedesSnapshotConfidence,
			)
			if err != nil {
				slog.Warn("dream: write link failed", "source", sourceID, "target", link.TargetID, "error", err)
				break // TX is in failed state after PG error — cannot continue.
			}
			if tag.RowsAffected() == 0 {
				slog.Debug("dream: pinned link kept", "src", sourceID, "tgt", link.TargetID)
			}
			written++
			keptTargets = append(keptTargets, link.TargetID)

			// ApplySupersedes: "A supersedes B" (Welle 46 Convention-Switch,
			// 2026-05-22) → A=source=newer authoritative, B=target=outdated: the
			// TARGET is retired as snapshot with superseded_by pointing to the
			// source, at high weighted confidence only — a chunk target keeps
			// its lifecycle (store.reconcileSupersedesState). A pair re-classified
			// away from supersedes must have that side-effect reconciled too.
			// Both are deferred to the end of the transaction (see above).
			if link.Relationship == "supersedes" ||
				(previousRelationship != nil && *previousRelationship == "supersedes") {
				supersedesTargets = append(supersedesTargets, link.TargetID)
			}
		}

		// Replace-Semantik: only when at least one link was successfully written.
		// 0-written cycles preserve old links (LLM stochastic empty/all-filtered must
		// not be destructive — see Pessimist M1). The targets the cycle did not
		// evaluate, or evaluated on a text they no longer hold, are kept beside
		// the written ones (unevaluated, rewritten).
		if written > 0 {
			staleTargets, err := replaceStaleLinks(ctx, tx, sourceID, slices.Concat(keptTargets, unevaluated, rewritten))
			if err != nil {
				return err
			}
			supersedesTargets = append(supersedesTargets, staleTargets...)
		} else if len(rewritten) > 0 {
			return ErrTargetsRewritten
		}

		_, err := store.ReconcileSupersedesVerdicts(ctx, tx, supersedesTargets, sourceID, readText)
		return err
	})
	if errors.Is(err, errUnregisteredSourceType) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}

	// Audit log outside TX — failure here doesn't roll back links.
	if written > 0 {
		type auditLink struct {
			TargetID     string  `json:"target_id"`
			Relationship string  `json:"relationship"`
			Confidence   float64 `json:"confidence"`
			// Floored: confidence is the operator floor (dream.link_floor_
			// confidence), not a model-emitted value — see Link.Floored.
			Floored bool `json:"floored,omitempty"`
		}
		auditLinks := make([]auditLink, 0, written)
		for _, l := range links {
			auditLinks = append(auditLinks, auditLink{TargetID: l.TargetID, Relationship: l.Relationship, Confidence: l.Confidence, Floored: l.Floored})
		}
		meta, _ := json.Marshal(map[string]any{
			"source":        "dream_v1",
			"links_created": written,
			"links":         auditLinks,
		})
		_, _ = pool.Exec(ctx,
			`INSERT INTO context_write_log
				(block_id, decision, similarity, scope, block_title, block_category, metadata)
			SELECT $1::uuid, 'dream_link', 0, scope, title, category, $2::jsonb
			FROM context_blocks WHERE id = $1`,
			sourceID, meta,
		)
	}

	return written, nil
}

package store

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strconv"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/pgxdb"
)

// guardVerdictKeys are the keys of a guard verdict that name or describe the
// block the duplicate guard matched (guard.applyDecision): which block, how
// similar, whether it lies in another scope. The guard matches across the
// scopes of one tenant, so the matched block can lie in a scope the caller
// does not read; every answer that returns a block's metadata drops the three
// keys together then (guardRedactedMetadataSQL on the read paths,
// RedactGuardVerdicts on the write answers). The block's own guard_status
// stays: it is the state of the caller's block, not of the match. No reader
// of block metadata needs the two describing keys for a match it cannot read
// — the review UI reads the guard list, which carries similarity in a field
// of its own (GuardList). guard_verdict (the LLM verdict, guard.ApplyVerdict)
// names the same block (its candidate is guard_matched_id, the verdict writes
// both) and says how it relates — same, update, conflict — so it goes with
// them (review H4 of #635). guard_verdict_deferred, why the pair still waits
// for its verdict, goes with them as well (review B2 of #635, round 2): it is
// a fixed code (GuardVerdictDeferCodes), but its first form held the
// backend's error text, which can quote the candidate.
var guardVerdictKeys = []string{"guard_matched_id", "guard_similarity", "guard_is_cross_scope", "guard_verdict", "guard_verdict_deferred"}

// guardVerdictKeysSQL is guardVerdictKeys as a text[] literal for `metadata - …`.
const guardVerdictKeysSQL = `'{guard_matched_id,guard_similarity,guard_is_cross_scope,guard_verdict,guard_verdict_deferred}'::text[]`

// GuardStatusArchivedVerdict is the guard_status of a block the guard's LLM
// verdict archived (guard.ApplyVerdict). A status of its own, not the
// cosine's archived_dup (review A1/B10 of #635, round 2): the block counters
// (migration 170) key on guard_status, so guard-stats counts these archives
// without reading a block; idx_guard_status reads exactly them for the guard
// list; and an archive by a person (guard-resolve archive, archived_dup) is
// neither listed nor counted nor brought back by a keep over the list.
const GuardStatusArchivedVerdict = "archived_verdict"

// GuardVerdictTextKeysSQL are the keys of the guard's LLM verdict that
// describe the text they were written on — the verdict itself and the wait
// for it (attempts, pause, reason) — as a text[] literal: they go when the
// text changes (InvalidateEmbeddingTx) and when the guard batch checks the
// block again (guard.applyDecision), so a new text starts without the old
// count and pause (review B9 of #635, round 2) and no verdict outlives the
// check it was given on (review B3: after a re-check against another block
// the old verdict still named its candidate, which the redaction, keyed on
// the new guard_matched_id, did not judge).
const GuardVerdictTextKeysSQL = `'{guard_verdict,guard_verdict_attempts,guard_verdict_waits,guard_verdict_window_waits,guard_verdict_retry_at,guard_verdict_deferred}'::text[]`

// GuardVerdictWaitKeysSQL are the keys of the wait for the LLM verdict — the
// counted attempts, the uncounted waits, the pause and its reason — as a
// text[] literal: a written verdict and guard-resolve retry drop them.
const GuardVerdictWaitKeysSQL = `'{guard_verdict_attempts,guard_verdict_waits,guard_verdict_window_waits,guard_verdict_retry_at,guard_verdict_deferred}'::text[]`

// guardVerdictTextKeys is GuardVerdictTextKeysSQL as a list.
var guardVerdictTextKeys = []string{"guard_verdict", "guard_verdict_attempts", "guard_verdict_waits", "guard_verdict_window_waits", "guard_verdict_retry_at", "guard_verdict_deferred"}

// GuardVerdictDeferCodes are the values metadata.guard_verdict_deferred may
// hold (guard.VerdictDeferReason): why a block still waits for the guard's
// LLM verdict — never a text of the backend's, whose error answer can quote
// the prompt (a 400 that echoes the input) or name an internal address
// (review B2 of #635, round 2).
var GuardVerdictDeferCodes = []string{"backend", "cut", "no_backend", "no_letter", "no_room", "preempted", "rejected", "stale", "store"}

// guardVerdictDeferCodesSQL is GuardVerdictDeferCodes as a text[] literal.
const guardVerdictDeferCodesSQL = `'{backend,cut,no_backend,no_letter,no_room,preempted,rejected,stale,store}'::text[]`

// GuardVerdictDeferNoRoom is the code a block carries when no pair of its
// verdict could be asked: no pair's prompt fits its budget (#733, review of
// #743). While the pairs stay as they are, the next pass would not fit them
// either, so the block is exhausted at once (GuardVerdictExhaustedSQL): the
// pass leaves it alone, needs_review and on the review list for a person,
// the state the guard gives a review case when no model judges
// (guard.verdict = off). A change of a candidate (its tags shortened, the
// candidate gone) does not bring the block back by itself: a person's retry
// does, so no pass returns it to the model on its own.
const GuardVerdictDeferNoRoom = "no_room"

// GuardVerdictAttemptsMax is how many counted attempts a block waiting for
// the guard's LLM verdict gets — an attempt counts only when a model was
// asked (review C3 of #635, round 3). The verdict pass leaves a block with
// this many alone: it is exhausted (GuardVerdictExhaustedSQL), stays flagged
// and visible, is counted in guard-stats (verdict_exhausted), listed by
// guard-list status=verdict_exhausted, and guard-resolve retry puts it back.
const GuardVerdictAttemptsMax = 16

// GuardListVerdictExhausted is the guard-list status filter for the blocks
// that wait for the verdict with their attempts used up, or with no pair that
// could be asked (GuardVerdictExhaustedSQL). It names no guard_status of its
// own: such a block is needs_review.
const GuardListVerdictExhausted = "verdict_exhausted"

// GuardVerdictAttemptsSQL is the counted attempts of the metadata expression
// m (0 for a missing or unreadable value).
func GuardVerdictAttemptsSQL(m string) string {
	return `(CASE WHEN pg_input_is_valid(` + m + `->>'guard_verdict_attempts', 'integer')
	              THEN (` + m + `->>'guard_verdict_attempts')::int ELSE 0 END)`
}

// GuardVerdictWaitsSQL is the uncounted waits of the metadata expression m
// (0 for a missing or unreadable value): deferrals of a block no model was
// asked about (guard.DeferVerdict). They double the pause and order the pick
// like attempts, but never exhaust a block (review F3 of the C1–C6 wave).
func GuardVerdictWaitsSQL(m string) string {
	return `(CASE WHEN pg_input_is_valid(` + m + `->>'guard_verdict_waits', 'integer')
	              THEN (` + m + `->>'guard_verdict_waits')::int ELSE 0 END)`
}

// GuardVerdictWindowWaitsSQL is how many of the waits of the metadata
// expression m were for a row whose window holds a pair
// (guard.AwaitVerdictWindow); 0 for a missing or unreadable value.
func GuardVerdictWindowWaitsSQL(m string) string {
	return `(CASE WHEN pg_input_is_valid(` + m + `->>'guard_verdict_window_waits', 'integer')
	              THEN (` + m + `->>'guard_verdict_window_waits')::int ELSE 0 END)`
}

// GuardVerdictExhaustedSQL is true when the metadata expression m has used
// up its attempts (GuardVerdictAttemptsMax), or carries the code that no pair
// of the block could be asked (GuardVerdictDeferNoRoom): the verdict pass
// leaves such a block alone either way, and the same readers list and count
// it (guard-list status=verdict_exhausted, guard-stats verdict_exhausted);
// guard-resolve retry, a new text and the next check of the guard batch drop
// both keys.
func GuardVerdictExhaustedSQL(m string) string {
	return `(` + GuardVerdictAttemptsSQL(m) + ` >= ` + strconv.Itoa(GuardVerdictAttemptsMax) +
		` OR ` + m + `->>'guard_verdict_deferred' IS NOT DISTINCT FROM '` + GuardVerdictDeferNoRoom + `')`
}

// GuardVerdictPersonSQL is true when the metadata expression m of a flagged
// block (guard_status needs_review) leaves it to a person: the LLM verdict
// does not judge it. That is a block with a guard-resolve trace
// (guard_resolution), but for one a person kept and the guard flagged again:
// keep makes the block active, so needs_review beside it means that its text
// was written since and the guard checked it again (issue #481). Such a block
// is judged once — a text change and every check of the guard batch drop
// guard_verdict (GuardVerdictTextKeysSQL) — and never archived for it
// (guard.ApplyVerdict). The pick and the write of the verdict pass,
// guard-resolve retry and guard-stats verdict_waiting read this one rule.
func GuardVerdictPersonSQL(m string) string {
	return `(COALESCE(` + m + `, '{}'::jsonb) ? 'guard_resolution'
		AND (` + m + `->>'guard_resolution' IS DISTINCT FROM 'keep' OR ` + m + ` ? 'guard_verdict'))`
}

// guardDeferLegacySQL is true when the metadata expression m carries a
// guard_verdict_deferred that is none of the codes: a value the first form of
// the verdict pass (#635) wrote, the backend's error text. The read paths
// drop such a value (guardRedactedMetadataSQL, RedactGuardVerdicts) — no
// statement rewrites the stored rows, which would read every block; the next
// deferral or verdict of the block replaces or removes the key.
func guardDeferLegacySQL(m string) string {
	return m + ` ? 'guard_verdict_deferred' AND NOT (COALESCE(` + m + `->>'guard_verdict_deferred', '') = ANY(` + guardVerdictDeferCodesSQL + `))`
}

// isGuardVerdictDeferCode reports whether v is one of GuardVerdictDeferCodes.
func isGuardVerdictDeferCode(v any) bool {
	s, ok := v.(string)
	return ok && slices.Contains(GuardVerdictDeferCodes, s)
}

// guardMatchReadableSQL is the one predicate of the redaction: the block the
// guard_matched_id key of the metadata expression names lies in one of the
// scopes scopesParam (a code-owned text[] expression). A malformed or absent
// value names no block and is not readable (guardMatchedIDSQL). The matched
// block's own state does not matter, as on the guard list: an archived match
// in a readable scope stays named.
func guardMatchReadableSQL(metadata, scopesParam string) string {
	return `EXISTS (SELECT 1 FROM context_blocks mb
			WHERE mb.id = ` + guardMatchedIDSQL(metadata) + `
			  AND mb.scope = ANY(` + scopesParam + `::text[]))`
}

// RedactGuardVerdicts applies the read paths' guard redaction to blocks a
// write path answers with: a block whose metadata carries guard_matched_id
// loses the verdict keys unless the matched block lies in readScopes — the
// request's read scopes, under a narrowing the named ones. An upsert answers
// with the row as its RETURNING read it, and an overwrite keeps the stored
// verdict (keptGuardKeysSQL), so without this the answer named a block in a
// scope the caller cannot read. One statement for all blocks, with the
// predicate of guardRedactedMetadataSQL. Blocks without the key, and nil
// entries, are left alone — but for a legacy guard_verdict_deferred
// (guardDeferLegacySQL), which every block loses, as on the read paths.
//
// Fail-closed: when the statement fails, every block that carries the key
// loses the verdict keys, and the error is returned for the log — the write
// itself has committed, so the caller answers it anyway.
func RedactGuardVerdicts(ctx context.Context, q pgxdb.Querier, readScopes []string, blocks ...*Block) error {
	var idx []int
	var matched []*string
	for i, b := range blocks {
		if b == nil || b.Metadata == nil {
			continue
		}
		if v, has := b.Metadata["guard_verdict_deferred"]; has && !isGuardVerdictDeferCode(v) {
			md := maps.Clone(b.Metadata)
			delete(md, "guard_verdict_deferred")
			b.Metadata = md
		}
		v, ok := b.Metadata["guard_matched_id"]
		if !ok {
			continue
		}
		idx = append(idx, i)
		if v == nil {
			matched = append(matched, nil)
			continue
		}
		s, isString := v.(string)
		if !isString {
			s = fmt.Sprint(v)
		}
		matched = append(matched, &s)
	}
	if len(idx) == 0 {
		return nil
	}
	readable := make([]bool, len(idx))
	rows, err := q.Query(ctx,
		`SELECT t.n::int, `+guardMatchReadableSQL(`jsonb_build_object('guard_matched_id', t.m)`, "$2")+`
		   FROM unnest($1::text[]) WITH ORDINALITY AS t(m, n)`,
		matched, readScopes)
	if err == nil {
		for rows.Next() {
			var n int
			var ok bool
			if err = rows.Scan(&n, &ok); err != nil {
				break
			}
			if n >= 1 && n <= len(readable) {
				readable[n-1] = ok
			}
		}
		rows.Close()
		if err == nil {
			err = rows.Err()
		}
	}
	if err != nil {
		readable = make([]bool, len(idx)) // fail-closed: nothing counts as readable
	}
	for j, i := range idx {
		if readable[j] {
			continue
		}
		md := make(map[string]any, len(blocks[i].Metadata))
		for k, v := range blocks[i].Metadata {
			md[k] = v
		}
		for _, k := range guardVerdictKeys {
			delete(md, k)
		}
		blocks[i].Metadata = md
	}
	if err != nil {
		return fmt.Errorf("store: redact guard verdicts: %w", err)
	}
	return nil
}

// GuardResolutionRetry is the guard-resolve resolution that hands blocks
// back to the LLM verdict (review C3 of #635, round 3): a block that waits
// for its verdict loses the count, pause and reason of its attempts
// (guard_verdict_attempts, guard_verdict_retry_at, guard_verdict_deferred),
// so the next pass takes it — for one the pass left alone after
// GuardVerdictAttemptsMax attempts (verdict_exhausted), or after a long
// outage. It is no person's verdict on the block: no guard_resolution is
// written, the block stays needs_review, and updated_at does not move.
const GuardResolutionRetry = "retry"

// guardRetryVerdicts is guard-resolve retry for ids (single id and batch):
// every id is accounted for, as in GuardResolveBatch — resolved, or skipped
// as invalid_id, not_found (absent or outside writeScopes, no existence
// oracle), already_archived, or not_flagged (not waiting for the verdict: a
// state other than needs_review, or left to a person, GuardVerdictPersonSQL).
func guardRetryVerdicts(ctx context.Context, pool *pgxpool.Pool, ids, writeScopes []string) ([]Block, []GuardSkip, error) {
	if err := RequireScopes(writeScopes); err != nil { // T07 fail-closed
		return nil, nil, err
	}
	if len(ids) == 0 {
		return nil, nil, fmt.Errorf("store: guard resolve retry: empty id list")
	}
	if len(ids) > guardResolveBatchMax {
		return nil, nil, fmt.Errorf("store: guard resolve retry: %d ids exceed the cap of %d", len(ids), guardResolveBatchMax)
	}
	valid, invalid := dedupeGuardBatchIDs(ids)
	resolved := make([]Block, 0, len(valid))
	if len(valid) == 0 {
		return resolved, invalid, nil
	}
	var skipped []GuardSkip
	err := pgxdb.Write(ctx, pool, pgxdb.At("store: guard resolve retry"), func(tx pgx.Tx) error {
		skipped = slices.Clone(invalid)
		resolved = resolved[:0]
		rows, err := tx.Query(ctx, `SELECT id::text, is_archived,
				guard_status IS NOT DISTINCT FROM 'needs_review' AND NOT `+GuardVerdictPersonSQL("metadata")+`,
				`+packHeldSQL+`
			  FROM context_blocks WHERE id = ANY($1::uuid[]) AND scope = ANY($2::text[])
			 ORDER BY id FOR NO KEY UPDATE`, valid, writeScopes)
		if err != nil {
			return err
		}
		type state struct{ archived, waiting, packHeld bool }
		states := make(map[string]state, len(valid))
		for rows.Next() {
			var id string
			var st state
			if err := rows.Scan(&id, &st.archived, &st.waiting, &st.packHeld); err != nil {
				rows.Close()
				return err
			}
			states[id] = st
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		var waiting []string
		for _, id := range valid {
			st, ok := states[id]
			switch {
			case !ok:
				skipped = append(skipped, GuardSkip{ID: id, Reason: "not_found"})
			case st.packHeld:
				// Held from a pack as untrusted: no client's to resolve, as in
				// classifyGuardBatch (migration 219).
				skipped = append(skipped, GuardSkip{ID: id, Reason: "pack_protected"})
			case st.archived:
				skipped = append(skipped, GuardSkip{ID: id, Reason: "already_archived"})
			case !st.waiting:
				skipped = append(skipped, GuardSkip{ID: id, Reason: "not_flagged"})
			default:
				waiting = append(waiting, id)
			}
		}
		if len(waiting) == 0 {
			return nil
		}
		updated, err := tx.Query(ctx, `UPDATE context_blocks
			SET metadata = metadata - `+GuardVerdictWaitKeysSQL+`
			WHERE id = ANY($1::uuid[])
			RETURNING id, title, category, scope, guard_status, created_at, updated_at`, waiting)
		if err != nil {
			return err
		}
		defer updated.Close()
		for updated.Next() {
			var b Block
			if err := updated.Scan(&b.ID, &b.Title, &b.Category, &b.Scope, &b.GuardStatus, &b.CreatedAt, &b.UpdatedAt); err != nil {
				return err
			}
			resolved = append(resolved, b)
		}
		return updated.Err()
	})
	if err != nil {
		return nil, nil, fmt.Errorf("store: guard resolve retry: %w", err)
	}
	return resolved, skipped, nil
}

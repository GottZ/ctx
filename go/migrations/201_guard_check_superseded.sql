-- =============================================================================
-- 201_guard_check_superseded.sql — ctx_guard_check never takes a block that
-- another block supersedes as a candidate
-- Part of ctx by GottZ (https://github.com/GottZ/ctx)
-- =============================================================================
-- The defect. A block another block supersedes stays a live row: it is not
-- archived, keeps its vector and its place in the HNSW index, and its text is
-- history. ctx_guard_check (188) left out archived blocks, chunks, stale and
-- missing vectors, but not superseded ones, and so did the exact check of a
-- small circle (guard.guardCheckSourceExact). A block written after the
-- supersede that states the superseded text again was answered
-- near_duplicate against it and archived: C says port 8080, D replaces C with
-- 9090, N says 8080 again — N went, and the only live statement left was
-- D's. A lower similarity flagged N needs_review (possible_duplicate for a
-- type in flag mode, a wait for the LLM verdict under guard.verdict = llm) for
-- nothing but the superseded block. The threshold made it rarer, not
-- impossible.
--
-- Superseded means either of two things, the union of what the write side
-- and the query side read:
--   * superseded_by is set: the supersedes reconcile
--     (store.ReconcileSupersedesTargets, the only writer of the pointer) made
--     the block a snapshot — a writer's declaration, or a dream guess at the
--     weighted snapshot confidence 0.7 — and keeps the pointer while a live
--     superseder of its scope is left;
--   * a supersedes link points at it at raw confidence 0.7 or more, or
--     pinned, from a block that is not archived and lives in its scope — the
--     link set dream.SupersedesMap reads and the query hides the block for
--     (filterSuperseded). The weighted confidence (raw times both blocks'
--     quality) can stay below 0.7 there, and the pointer with it: a guess at
--     raw 0.9 from a source of quality 0.75, a weak guess an operator
--     confirmed.
--
-- The rule. A block superseded by another block than the checked one is no
-- candidate, on both routes — unless the checked block supersedes it through
-- a pinned link (below). It falls out of the neighbour search as a
-- whole, not only out of the archive decision: the nearest live candidate
-- behind it is found and decides (a superseded top-1 that only blocked the
-- archive would leave a real duplicate behind it unseen, and still flag N
-- for review on its account).
--
-- The checked block's own predecessor. A block the checked block itself
-- supersedes (its pointer names the checked block, or the link comes from
-- it) stays a candidate: the check meets the pair as before, and a pinned
-- link records it clean (issue #197, metadata.supersedes_pair). Left out as
-- well, a correction would be checked past its predecessor against the live
-- blocks, and once archived against a third one it would hand the
-- predecessor back to the query (an archived block supersedes nothing, issue
-- #284) — a stale statement back where both are kept today.
-- Superseded by another block as well, the predecessor stays a candidate
-- only through the checked block's pinned link — a declaration, or a guess
-- an operator confirmed — whatever the pointer names: a declaration
-- outranks an unpinned guess of another block (only a settled superseder
-- refuses it), and a confirm leaves the pointer on the first superseder.
-- The pair rule records that pair clean. The checked block's pointer or
-- unpinned guess alone does not keep it then: the pair rule records no
-- unpinned pair clean, so the check would answer near_duplicate against a
-- block another block supersedes — the defect above — and the archive's
-- claim, which refuses such a neighbour, would leave the block pending in
-- every run.
--
-- The link test is a subquery behind OFFSET 0: it stays a per-row probe for
-- the candidate rows that pass the cheaper predicates, never a join over
-- every supersedes link of the table. The batch calls the function with
-- bitmap scans off (guard.guardIndexPlanOn, issue #381), so the probe reads
-- idx_dream_links_target for its row.
--
-- The HNSW route. The predicate is one more filter of the iterative index
-- scan (hnsw.iterative_scan = relaxed_order, set by the function since 156):
-- a superseded block near the checked one is passed over and the scan goes
-- on, within hnsw.max_scan_tuples (20 000 by default) like every other
-- filter of the query (archived, stale, foreign tenant, other type). Both
-- routes answer alike (TestGuardSupersededRoutesAnswerAlike,
-- TestGuardExactSourceMatchesFunction), also behind a crowd of superseded
-- blocks larger than the search window (TestGuardSupersededCrowd).
--
-- Between the check and the archive. The archive verdict's claim
-- (guard.claimArchivePair, Go code, no part of this migration) re-reads the
-- matched neighbour under locks it takes without waiting and holds to the
-- batch's commit, and leaves the block pending when the neighbour is
-- superseded by then.
--
-- COST. The candidate query and its plan are unchanged; the new work is a
-- column test and one index probe per candidate row that passes the other
-- predicates, and the rows of the superseded blocks a scan passes over. The
-- checked block's pinned predecessors are one set per call, read on the
-- first row the first two tests leave out (one another block supersedes)
-- through the primary key's source prefix: the subquery depends on
-- p_block_id alone, so the plan hashes it once (a hashed SubPlan) and each
-- later row costs a lookup in memory, not a probe — behind a crowd of
-- superseded blocks as large as hnsw.max_scan_tuples as well.
-- Measured before and after on the same store (docs/operations.md,
-- "Migration 201").
--
-- LOCKS. CREATE OR REPLACE FUNCTION updates the function's pg_proc row and
-- takes no lock on a table (as 188, TestMigration201ReplacesTheFunctionInPlace).
-- A call that is running keeps the body it started with. Two instances of
-- this release booting together take turns under the runner's migration lock
-- (issue #398); a session that replaces the function by hand at the same
-- moment makes the runner fail with 55P03 or XX000, and the next boot
-- applies 201 (the pattern of TestMigration188ConcurrentRuns).
--
-- OLDER BINARY (the rollback image of v5.99.0 and earlier). It calls the
-- function with the same five parameters and reads the same six columns,
-- whose types are unchanged, so its statement — a copy prepared before the
-- migration included — keeps working and gets the new answers on its index
-- route. Its exact statement is its own SQL and still takes superseded
-- blocks as candidates. Its schema-contract check finds _migrations:201
-- without an embedded file (breaking) and a body hash drift (param) for
-- ctx_guard_check: in mode warn (the default) it starts and /health reports
-- schema_contract attention; in mode enforce it refuses to start until
-- CTX_CONTRACT_MODE=warn or off is set.
--
-- WAY BACK (forward-only tree; to undo temporarily): first stop every
-- instance of a release that embeds this file, then run the CREATE OR
-- REPLACE FUNCTION ctx_guard_check block of 188_guard_check_nan_long_title.sql,
-- then DELETE FROM _migrations WHERE version = 201, and only then start the
-- rollback image.
--
-- No table, column, index or trigger changes. The schema-contract manifest
-- records the new function definition and migration_max 200 -> 201.
-- Idempotent, forward-only. Registration by the runner (store.RunMigrations).
-- =============================================================================

SET LOCAL lock_timeout = '3s';

-- ctx_guard_check, generation of 188 with superseded blocks left out.
CREATE OR REPLACE FUNCTION ctx_guard_check(
    p_block_id            UUID,
    p_threshold_duplicate REAL,                   -- Pflicht (01 §3.6, kein Default)
    p_threshold_review    REAL,                   -- Pflicht (01 §3.6, kein Default)
    p_candidate_types     TEXT[],                 -- Pflicht; NULL ⇒ 0 Kandidaten (fail-closed)
    p_same_scope_only     BOOLEAN DEFAULT FALSE   -- Achse-02-Anteil (02 §4.7, K1/I-J)
)
RETURNS TABLE (
    decision        VARCHAR,
    top_similarity  NUMERIC,
    matched_id      UUID,
    matched_title   VARCHAR,
    matched_scope   VARCHAR,
    is_cross_scope  BOOLEAN
) LANGUAGE plpgsql AS $$
DECLARE
    v_embedding     vector(1024);
    v_scope         VARCHAR(50);
    v_tenant        UUID;
    v_matched_id    UUID;
    v_matched_title TEXT;           -- the column's type: any length (188)
    v_matched_scope VARCHAR(50);
    v_similarity    NUMERIC;
BEGIN
    -- Load the block's embedding and scope
    SELECT cb.embedding, cb.scope
    INTO v_embedding, v_scope
    FROM context_blocks cb
    WHERE cb.id = p_block_id;

    -- If block not found or has no embedding, return clean with no match
    IF v_embedding IS NULL THEN
        decision       := 'clean';
        top_similarity := 0;
        matched_id     := NULL;
        matched_title  := NULL;
        matched_scope  := NULL;
        is_cross_scope := false;
        RETURN NEXT;
        RETURN;
    END IF;

    -- The tenant that owns the block's scope (Modell C: one scope, one
    -- tenant). NULL for a scope registered to no tenant ⇒ the candidate
    -- predicate below degenerates to same-scope only (fail-closed).
    SELECT ts.tenant_id INTO v_tenant
    FROM context_tenant_scopes ts
    WHERE ts.scope = v_scope;

    -- Filtered ANN (02 §4.7): iterate the HNSW graph until the predicates
    -- yield candidates instead of returning a silent false-clean. Always on
    -- since 156 — the tenant predicate filters every call. LOCAL: resets at
    -- transaction end.
    SET LOCAL hnsw.iterative_scan = 'relaxed_order';

    -- Find Top-1 nearest neighbor (excluding self, excluding archived,
    -- excluding blocks another block supersedes since 201 — a snapshot the
    -- checked block supersedes stays its candidate —, excluding chunks,
    -- excluding stale vectors since 173) — restricted to the POLICY candidate set
    -- (p_candidate_types allowlist; NULL ⇒ `= ANY(NULL)` never true ⇒ 0
    -- candidates, fail-closed), to the OWN TENANT's scopes (156) and, for the
    -- issue axis, to the own scope.
    SELECT
        cb.id,
        cb.title,
        cb.scope,
        round(
            (1 - (cb.embedding::halfvec(1024) <=> v_embedding::halfvec(1024)))::numeric,
            4
        )
    INTO v_matched_id, v_matched_title, v_matched_scope, v_similarity
    FROM context_blocks cb
    WHERE cb.id != p_block_id
      AND NOT cb.is_archived
      AND cb.embedding IS NOT NULL
      AND NOT cb.embedding_stale
      AND cb.lifecycle_state != 'chunk'
      AND cb.type_name = ANY(p_candidate_types)
      AND (NOT p_same_scope_only OR cb.scope = v_scope)
      AND (
            cb.scope = v_scope
         OR (v_tenant IS NOT NULL AND cb.scope IN (
                SELECT ts2.scope FROM context_tenant_scopes ts2 WHERE ts2.tenant_id = v_tenant))
      )
      -- superseded by no block other than the checked one (201): neither the
      -- pointer nor a supersedes link the query side hides the block for —
      -- or the checked block supersedes it through a pinned link, the pair
      -- the pair rule records clean (issue #197), whoever else supersedes it
      AND (
            ((cb.superseded_by IS NULL OR cb.superseded_by = p_block_id)
             AND NOT EXISTS (
                   SELECT 1 FROM context_dream_links dl
                     JOIN context_blocks src ON src.id = dl.source_block_id
                    WHERE dl.target_block_id = cb.id
                      AND dl.relationship = 'supersedes'
                      AND (dl.raw_confidence >= 0.7 OR dl.pinned)
                      AND dl.source_block_id <> p_block_id
                      AND NOT src.is_archived
                      AND src.scope = cb.scope
                   OFFSET 0))
         OR cb.id IN (
                   SELECT dl.target_block_id FROM context_dream_links dl
                    WHERE dl.source_block_id = p_block_id
                      AND dl.relationship = 'supersedes'
                      AND dl.pinned)
      )
    ORDER BY cb.embedding::halfvec(1024) <=> v_embedding::halfvec(1024)
    LIMIT 1;

    -- No neighbors found — or the nearest one at NaN (188): a zero-norm
    -- vector has no cosine distance, and NaN passes every threshold. NaN
    -- sorts after every number, so the nearest candidate is at NaN only when
    -- the checked block has zero norm or every candidate has; either way
    -- there is no candidate to compare with.
    IF v_matched_id IS NULL OR v_similarity = 'NaN'::numeric THEN
        decision       := 'clean';
        top_similarity := 0;
        matched_id     := NULL;
        matched_title  := NULL;
        matched_scope  := NULL;
        is_cross_scope := false;
        RETURN NEXT;
        RETURN;
    END IF;

    -- Apply thresholds (policy parameters — the 011 literals left the body)
    IF v_similarity >= p_threshold_duplicate THEN
        decision := 'near_duplicate';
    ELSIF v_similarity >= p_threshold_review THEN
        decision := 'needs_review';
    ELSE
        decision := 'clean';
    END IF;

    -- Determine cross-scope status
    -- Cross-scope = match is NOT in same scope AND match is NOT shared
    top_similarity := v_similarity;
    matched_id     := v_matched_id;
    matched_title  := v_matched_title;
    matched_scope  := v_matched_scope;
    is_cross_scope := (v_matched_scope != v_scope AND v_matched_scope != 'shared');

    RETURN NEXT;
    RETURN;
END;
$$;

-- =============================================================================
-- 207_guard_check_unrounded.sql — ctx_guard_check compares the full cosine
-- with its thresholds and rounds it only for the value it returns
-- Part of ctx by GottZ (https://github.com/GottZ/ctx)
-- =============================================================================
-- The defect (issue #764, point 7). Both forms of ctx_guard_check (201: five
-- parameters, 203: six) rounded the cosine to four decimals and compared the
-- rounded value with the thresholds, and they compared a numeric with a
-- real: PostgreSQL resolves numeric >= real as float8 >= float4, and a real
-- widened to float8 is not the decimal it was written as.
-- round(0.935::numeric, 4) >= 0.935::real is false, because 0.935::real is
-- 0.9350000023841858 as a float8. A threshold t of at most four decimals
-- whose real lies above its decimal value was therefore passed only from
-- t + 0.00005 on, and a cosine in [t, t + 0.00005) landed on the lower side:
-- the global defaults 0.98 and 0.92, the issue type's duplicate default 0.97,
-- and the calibration of docs/operations.md (0.995/0.935, issue 0.99/0.925).
-- One whose real lies below its decimal value (the issue type's review
-- default 0.90, or 0.95, 0.96) moved the other way: rounding lifted
-- [t - 0.00005, t) to the upper side. A threshold of more decimals was met
-- from wherever the rounding grid put it (0.93452 from 0.93455 on, 0.93458
-- from 0.93455 on). Nothing explains the rounding; it goes back to the n8n
-- era, before baseline 113.
-- The exact statement of a small circle (guard.guardCheckSourceExactWith)
-- repeats the function word for word in its decision and changes with it.
-- The LLM verdict's candidate query compares the full cosine since #782.
--
-- The rule. The cosine is computed as before and kept whole (a float8 cast to
-- numeric, fifteen significant digits). Each threshold is compared as
-- p_threshold::numeric: a real cast to numeric keeps six significant digits,
-- so 0.935 compares as 0.935, and a threshold of up to six significant digits
-- compares as the decimal it was written as. A cosine at or above the
-- threshold passes it. top_similarity, the value the guard stores
-- (metadata.guard_similarity, context_write_log.similarity), stays rounded to
-- four decimals. The NaN rule of 188 (a nearest candidate at NaN counts as no
-- candidate) and every candidate predicate are unchanged. Each body is the
-- body of 201 and 203 word for word but for the similarity, the two
-- comparisons, the assignment of top_similarity and the comments that mark
-- them with (207).
--
-- What changes, for a threshold of at most four decimals whose real lies
-- above its decimal value:
--   * at the review threshold, a cosine in [t, t + 0.00005) is needs_review
--     instead of clean. Under guard.verdict = llm it goes to the verdict
--     pass, whose candidate floor reads the same full cosine (#782);
--   * at the duplicate threshold, the same band is near_duplicate instead of
--     needs_review. A type in archive mode (every built-in type the guard
--     checks but issue) archives such a block without a review, under
--     guard.verdict = off (the default); a type in flag mode (issue) records
--     possible_duplicate. Under guard.verdict = llm the batch checks with no
--     duplicate threshold (2.0) and archives nothing, as before.
-- For such a threshold whose real lies below its decimal value the band
-- [t - 0.00005, t) moves down instead: needs_review becomes clean at the
-- review threshold, near_duplicate becomes needs_review at the duplicate
-- threshold (the issue type's review default 0.90 without a serving model).
-- Stored values are not compared with a threshold again and are not
-- rewritten; blocks decided before keep their decision.
--
-- COST. The round moves from the candidate's similarity to the returned
-- value, and each threshold is cast once per comparison: no plan, no index,
-- no candidate changes.
--
-- LOCKS. CREATE OR REPLACE FUNCTION writes the pg_proc rows of both forms and
-- takes no lock on a table; the oids, the parameters, the default of
-- p_same_scope_only and the privileges stay. A call that is running keeps
-- the body it started with, a statement prepared before gets the new body at
-- its next call (TestMigration207ReplacesBothFormsInPlace). Two instances of
-- this release booting together take turns under the runner's migration lock
-- (issue #398).
--
-- OLDER BINARY. It calls the same two forms with the same parameters and
-- reads the same six columns, so its index route gets the answers of this
-- migration, while its exact statement for a small circle still rounds: in
-- the bands above its two routes decide differently. Its schema-contract
-- check finds _migrations:207 without an embedded file (breaking) and a body
-- hash drift for both forms of ctx_guard_check: in mode warn (the default)
-- it starts and /health reports schema_contract attention; in mode enforce
-- it refuses to start until CTX_CONTRACT_MODE=warn or off is set.
--
-- WAY BACK (forward-only tree; to undo temporarily): first stop every
-- instance of a release that embeds this file, then run the CREATE OR
-- REPLACE FUNCTION ctx_guard_check block of 201_guard_check_superseded.sql
-- and the one of 203_guard_check_embed_model.sql, then
-- DELETE FROM _migrations WHERE version = 207, and only then start the
-- rollback image. Decisions recorded in between stay as they are.
--
-- No table, column, index or trigger changes. The schema-contract manifest
-- records the new definitions of both forms and migration_max 206 -> 207.
-- Idempotent, forward-only. Registration by the runner (store.RunMigrations).
-- =============================================================================

SET LOCAL lock_timeout = '3s';

-- ctx_guard_check, generation of 201 comparing the full cosine (207).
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
    v_similarity    NUMERIC;        -- the full cosine (207)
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
        (1 - (cb.embedding::halfvec(1024) <=> v_embedding::halfvec(1024)))::numeric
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
    -- to the full cosine, each threshold as numeric: the decimal a real
    -- keeps, not the float8 it widens to (207)
    IF v_similarity >= p_threshold_duplicate::numeric THEN
        decision := 'near_duplicate';
    ELSIF v_similarity >= p_threshold_review::numeric THEN
        decision := 'needs_review';
    ELSE
        decision := 'clean';
    END IF;

    -- Determine cross-scope status
    -- Cross-scope = match is NOT in same scope AND match is NOT shared
    top_similarity := round(v_similarity, 4);  -- returned and stored: four decimals (207)
    matched_id     := v_matched_id;
    matched_title  := v_matched_title;
    matched_scope  := v_matched_scope;
    is_cross_scope := (v_matched_scope != v_scope AND v_matched_scope != 'shared');

    RETURN NEXT;
    RETURN;
END;
$$;

-- ctx_guard_check bound to an embedding model, generation of 203 comparing
-- the full cosine (207).
CREATE OR REPLACE FUNCTION ctx_guard_check(
    p_block_id            UUID,
    p_threshold_duplicate REAL,
    p_threshold_review    REAL,
    p_candidate_types     TEXT[],
    p_same_scope_only     BOOLEAN,
    p_embed_models        TEXT[]   -- the serving model's labels; NULL ⇒ 0 candidates (fail-closed)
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
    v_matched_title TEXT;
    v_matched_scope VARCHAR(50);
    v_similarity    NUMERIC;        -- the full cosine (207)
BEGIN
    SELECT cb.embedding, cb.scope
    INTO v_embedding, v_scope
    FROM context_blocks cb
    WHERE cb.id = p_block_id;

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

    SELECT ts.tenant_id INTO v_tenant
    FROM context_tenant_scopes ts
    WHERE ts.scope = v_scope;

    SET LOCAL hnsw.iterative_scan = 'relaxed_order';

    -- Top-1 as in 201, among the blocks whose vector carries one of
    -- p_embed_models.
    SELECT
        cb.id,
        cb.title,
        cb.scope,
        (1 - (cb.embedding::halfvec(1024) <=> v_embedding::halfvec(1024)))::numeric
    INTO v_matched_id, v_matched_title, v_matched_scope, v_similarity
    FROM context_blocks cb
    WHERE cb.id != p_block_id
      AND NOT cb.is_archived
      AND cb.embedding IS NOT NULL
      AND NOT cb.embedding_stale
      AND cb.embed_model = ANY(p_embed_models)
      AND cb.lifecycle_state != 'chunk'
      AND cb.type_name = ANY(p_candidate_types)
      AND (NOT p_same_scope_only OR cb.scope = v_scope)
      AND (
            cb.scope = v_scope
         OR (v_tenant IS NOT NULL AND cb.scope IN (
                SELECT ts2.scope FROM context_tenant_scopes ts2 WHERE ts2.tenant_id = v_tenant))
      )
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

    -- The full cosine against each threshold as numeric (207)
    IF v_similarity >= p_threshold_duplicate::numeric THEN
        decision := 'near_duplicate';
    ELSIF v_similarity >= p_threshold_review::numeric THEN
        decision := 'needs_review';
    ELSE
        decision := 'clean';
    END IF;

    top_similarity := round(v_similarity, 4);  -- returned and stored: four decimals (207)
    matched_id     := v_matched_id;
    matched_title  := v_matched_title;
    matched_scope  := v_matched_scope;
    is_cross_scope := (v_matched_scope != v_scope AND v_matched_scope != 'shared');

    RETURN NEXT;
    RETURN;
END;
$$;

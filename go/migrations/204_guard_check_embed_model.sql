-- =============================================================================
-- 204_guard_check_embed_model.sql — ctx_guard_check with the embedding model
-- of its candidates: a guard bound to a serving model compares only vectors
-- of that model
-- Part of ctx by GottZ (https://github.com/GottZ/ctx)
-- =============================================================================
-- The defect (issue #651, point 1). Since migration 202 the guard decides
-- with the thresholds of the model the serving pointer names
-- (context_embed_models.serving). The column context_blocks.embedding can
-- hold vectors of two models at once: while a tenant keeps an embed row on
-- the model a confirm left (confirm_tenant_embed_rows, #644), briefly from an
-- instance whose backend pool has not reloaded after the swap, and from an
-- older binary. Each vector carries the model that made it (embed_model).
-- ctx_guard_check (201) never read it: two blocks labelled with the model
-- the confirm left, at cosine 0.99, were answered near_duplicate with the
-- serving model's 0.98 and archived; a block of the serving model was
-- archived against a block of the other model at 0.99, past a candidate of
-- its own model at 0.94. A cosine between vectors of two models means
-- nothing, and the thresholds belong to the serving model only.
--
-- The rule. A second form of the function takes the labels of the serving
-- model's space as a sixth parameter, p_embed_models, and takes as
-- candidates only blocks whose embed_model is one of them (a NULL array
-- matches no block: fail-closed). The labels are the serving model and the
-- models an equivalence proof on a _global backend row measured against it
-- (guard.ServingLabels): such a row writes into the serving column under its
-- own model name, and its vectors lie in the serving space. The rest of the
-- body is the body of 201, word for word. The guard batch calls this form
-- while a pointer is set and picks only blocks carrying one of the labels
-- (guard.pickPending); a block of another model waits, counted in manage
-- guard-stats as pending_other_model. Its exact statement for a small circle
-- (guard.guardCheckSourceExactModel) carries the same predicate. Without a
-- pointer the batch calls the five parameter form of 201, which this
-- migration leaves as it is: an installation that never named a serving
-- model checks as before.
--
-- An overload, not a replacement. The new form has no parameter defaults, so
-- no call of five or four arguments can resolve to it: every binary before
-- this one keeps calling the function of 201 and gets its answers, and a
-- call of six arguments reaches only the new form. Neither form calls the
-- other.
--
-- COST. The predicate is one more filter of the candidate query, a column of
-- the candidate row the query reads anyway; no index carries embed_model, so
-- the plan cannot turn to one, and the batch pins the index plan around the
-- call (guard.guardIndexPlanOn) as before. Blocks of another model near the
-- checked one are passed over by the iterative index scan
-- (hnsw.iterative_scan = relaxed_order) within hnsw.max_scan_tuples, like
-- every other filter of the query. Measured before and after on the same
-- store (docs/operations.md, "Migration 204").
--
-- LOCKS. CREATE OR REPLACE FUNCTION writes a pg_proc row and takes no lock on
-- a table. Two instances of this release booting together take turns under
-- the runner's migration lock (issue #398).
--
-- OLDER BINARY. It calls the five parameter form, unchanged, and gets the
-- answers of 201. Its schema-contract check finds _migrations:204 without an
-- embedded file and a function it does not know (both breaking): in mode
-- warn (the default) it starts and /health reports schema_contract
-- attention; in mode enforce it refuses to start until CTX_CONTRACT_MODE=warn
-- or off is set.
--
-- WAY BACK (forward-only tree; to undo temporarily): first stop every
-- instance of a release that embeds this file, then
-- DROP FUNCTION ctx_guard_check(uuid, real, real, text[], boolean, text[]),
-- then DELETE FROM _migrations WHERE version = 204, and only then start the
-- rollback image.
--
-- No table, column, index or trigger changes. The schema-contract manifest
-- records the new function. Idempotent, forward-only. Registration by the
-- runner (store.RunMigrations).
-- =============================================================================

SET LOCAL lock_timeout = '3s';

-- ctx_guard_check bound to an embedding model: the body of 201 with the
-- candidates of the labels in p_embed_models only.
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
    v_similarity    NUMERIC;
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

    IF v_similarity >= p_threshold_duplicate THEN
        decision := 'near_duplicate';
    ELSIF v_similarity >= p_threshold_review THEN
        decision := 'needs_review';
    ELSE
        decision := 'clean';
    END IF;

    top_similarity := v_similarity;
    matched_id     := v_matched_id;
    matched_title  := v_matched_title;
    matched_scope  := v_matched_scope;
    is_cross_scope := (v_matched_scope != v_scope AND v_matched_scope != 'shared');

    RETURN NEXT;
    RETURN;
END;
$$;

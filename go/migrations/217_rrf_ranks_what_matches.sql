-- =============================================================================
-- 217_rrf_ranks_what_matches.sql — the full-text arms of ctx_rrf and
-- ctx_rrf_arms rank the question only where it matches, and every call of the
-- two functions is planned with its own arguments
-- Part of ctx by GottZ (https://github.com/GottZ/ctx)
-- =============================================================================
-- The defect (issue #950, point 3). With a date text (p_temporal) or an OR
-- text (p_query_or) fulltext_de and fulltext_en take every block that holds
-- one of its terms. 147 ranked each of them against all words of the question,
-- and once more against the spaced form. plainto_tsquery joins the words with
-- AND, so the rank of a block without one of them is 0, and ts_rank_cd finds
-- that 0 by walking every position of every word the block does hold: the
-- longer the question, the longer the walk, for each block of the month.
--
-- The rule. A rank of the question, or of its spaced form, is computed for a
-- block that matches it (@@) and is 0 for any other. That is the value 147
-- computed: plainto_tsquery builds no OR of words, no phrase and no negation,
-- and for such a query ts_rank_cd is above 0 only where every word stands in
-- the vector, which is when @@ is true. Two cases need no test and get none:
--   * without a date text and an OR text every block of the arm matches the
--     question or its spaced form (v_all_match);
--   * where the spaced form is the question, a question without a hyphen, its
--     rank was the same number twice in one GREATEST; it is computed once
--     (v_spaced_differs).
-- Under one plan every row and every value stay, and ctx_rrf returns its rows
-- in the order it did. ctx_rrf_arms has no ORDER BY and promises no order: its
-- rows may arrive in another one (TestMigration217AnswersAsBefore).
--
-- NOT CHANGED: the ranks of the date text and of the OR text. They come from
-- websearch_to_tsquery, whose text may negate a word, and under a negation
-- ts_rank_cd is above 0 for a block that does not match: 'eins -zwei' gives
-- 'eins zwei' 0.1. Guarding them would change ranks. Their cost follows the
-- terms of that text, not the length of the question.
--
-- COST, measured on the production image: ctx_rrf over one scope of 3,000
-- blocks of 2,200 characters, 1,306 of them with the month, median of nine
-- calls, a plan for each call:
--   question                        with a date         without
--   199 characters                  308 ->  130 ms       50 ->  49 ms
--   799 characters                1,142 ->  145 ms       79 ->  76 ms
--   1,700 characters              2,836 ->  170 ms      106 -> 109 ms
--   one word, in 2,676 blocks       150 ->  144 ms      100 ->  84 ms
--   one compound with a hyphen      148 ->  149 ms       70 ->  69 ms
-- The test costs about half a rank of one word: both unpack the vector. In a
-- question without a hyphen or dash the rank of the spaced form, no longer
-- computed twice, pays for it. Where the two forms differ and nearly every
-- block of the arm matches both, nothing does: two frequent words with a dash
-- between them and a date, 176 -> 191 ms on this store, 259 -> 340 ms for a
-- comparable case on another one of 3,000 blocks.
--
-- A PLAN FOR EACH CALL: SET plan_cache_mode = force_custom_plan on both
-- functions. PL/pgSQL keeps the statements of a function per connection. From
-- the sixth call on PostgreSQL may run them on one plan for all calls, if it
-- prices that plan below the mean of the plans so far and the planning. That
-- plan knows no argument: the question is parsed anew for each block and each
-- expression, and in the stores measured the titles of the scope were sorted
-- instead of read from their index. On the store above a connection changed to
-- it with its sixth question when its questions were long or held a date, on
-- another one also when they were single words that most blocks hold. On the
-- store above, 1,700 characters, the seventh to twelfth call:
--                                   with a date         without
--   147                               9.3 s              0.81 s
--   the ranks above alone             5.7 s              0.76 s
--   with the clause                   0.22 s             0.13 s
-- The clause costs the planning of each call, measured in stores of 3,000 and
-- of 24,000 blocks: 3 ms for a short question, 4 to 5 ms for one of 1,700
-- characters; setting and resetting the value does not show. It holds for the
-- call alone: the caller's plan_cache_mode is back after it, hnsw.ef_search as
-- the caller set it is in force inside, and hnsw.iterative_scan, which the ann
-- arm sets for the transaction, still outlives the call
-- (TestRRFFunctionsPlanClauseLeavesTheTransactionAlone).
-- Why here: the setting of a role or a database would reach every statement
-- of ctx, and EXECUTE ... USING, planned per call as well, would turn the
-- body into a string. Holding the parsed question in variables lowered the
-- price of the one plan, which makes a change to it more likely.
-- CREATE OR REPLACE FUNCTION without the clause takes it away: a later file
-- that replaces one of the two functions carries it on
-- (TestRRFFunctionsPlanEachCall fails otherwise).
--
-- WHICH NEIGHBOURS THE ANN ARM FINDS. In the stores measured the one plan read
-- the vectors of the scope and sorted them, which finds the exact neighbours.
-- A planned call reads the HNSW index where that is priced lower, at the depth
-- of hnsw.ef_search. Whether a connection changed to the one plan was seen to
-- depend on the number of blocks, the length of their texts and the share of
-- them with a vector, on the arguments of its first calls (the question, its
-- date or OR text, the filters, the scopes), on hnsw.ef_search and on
-- random_page_cost. Other things may decide it as well, and no number of
-- blocks alone is the bound. Measured on synthetic stores only, some
-- connections changed in stores of 3,000 to 12,000 blocks, and none of those
-- tried in stores of 24,000 and 120,000. A connection that would have changed
-- now answers in ann mode as its first five calls did. The exact mode answers
-- the same under every plan. What was measured of the recall:
-- docs/operations.md, "Migration 217".
--
-- LOCKS. CREATE OR REPLACE FUNCTION writes two pg_proc rows and takes no lock
-- on a table; oids, parameters, defaults and privileges stay, the plan clause
-- is new. The file goes through beside a transaction that has run both
-- functions, and that transaction goes on (TestMigration217ReplacesBothInPlace).
--
-- OLDER BINARY. It calls both functions with the same parameters, gets the
-- same answers as this release and the plan for each call with them: the clause
-- is the function's, not the caller's. Its schema-contract check finds
-- _migrations:217 without an embedded file (breaking) and other definitions of
-- the two functions (param; pg_get_functiondef prints the clause): in mode
-- warn (the default) it starts and /health reports schema_contract attention;
-- in mode enforce it refuses to start until the way back below.
--
-- WAY BACK (forward-only tree; to undo temporarily): stop every instance of a
-- release that embeds this file, run 147_fts_tiebreak.sql once more (it holds
-- the two functions and nothing else, and takes the plan clause away), then
-- DELETE FROM _migrations WHERE version = 217, and only then start the older
-- image.
--
-- The two bodies below are the ones of 147 word for word but for the lines
-- marked (217), the plan clause among them, and the ranks of the question. No
-- table, column, index or trigger changes. Idempotent, forward-only.
-- Registration by the runner (store.RunMigrations).
-- =============================================================================

SET LOCAL lock_timeout = '3s';

-- (a) ctx_rrf, the serving path. The body of 147 but for the ranks of the
-- question in fulltext_de and fulltext_en and the two variables they read.
CREATE OR REPLACE FUNCTION ctx_rrf(
    p_embedding             halfvec(1024),
    p_query                 TEXT,
    p_query_spaced          TEXT,
    p_scopes                TEXT[],
    p_category              TEXT DEFAULT NULL,
    p_tags                  TEXT[] DEFAULT NULL,
    p_limit                 INT DEFAULT 5,
    p_temporal              TEXT DEFAULT NULL,
    p_query_or              TEXT DEFAULT NULL,
    p_types_visible         TEXT[] DEFAULT NULL,   -- ALLOWLIST (fail-closed): NULL/leer ⇒ 0 Treffer
    p_damped_types          TEXT[] DEFAULT NULL,   -- parallel zu p_damped_factors
    p_damped_factors        DOUBLE PRECISION[] DEFAULT NULL,
    p_categories_exclude    TEXT[] DEFAULT NULL,
    p_types_exclude         TEXT[] DEFAULT NULL,   -- Request-Level-Exclude
    p_granted_block_ids     UUID[] DEFAULT NULL,
    p_semantic_mode         TEXT DEFAULT 'ann',    -- 'ann' | 'exact' (Gen 15, §3.2)
    p_scan_tuples           INTEGER DEFAULT NULL,  -- Grauzonen-Budget, nur ann-Arm
    p_exact_cap             INTEGER DEFAULT NULL   -- Pflicht-Deckel im exact-Modus
) RETURNS TABLE (
    rrf_score   DOUBLE PRECISION,
    cosine_sim  DOUBLE PRECISION,
    id          UUID,
    title       TEXT,
    category    VARCHAR(100),
    tags        TEXT[],
    content     TEXT,
    scope       VARCHAR(50),
    updated_at  TIMESTAMPTZ,
    type_name   TEXT
) LANGUAGE plpgsql
  SET plan_cache_mode = force_custom_plan   -- (217) a plan for each call, see the header
AS $$
DECLARE
    v_n BIGINT;
    -- (217) Without a date text and an OR text every full-text candidate
    -- matches the question, as written or spaced: its rank needs no test.
    v_all_match BOOLEAN := (p_temporal IS NULL OR p_temporal = '')
                       AND (p_query_or IS NULL OR p_query_or = '');
    -- (217) The spaced form of a question without a hyphen is the question:
    -- its rank is the one already there.
    v_spaced_differs BOOLEAN := p_query_spaced IS DISTINCT FROM p_query;
BEGIN
    -- Validierung als erste Anweisungen, vor jeder GUC-Setzung (§5.2):
    -- unbekannter Mode fällt NIE still auf ann.
    IF p_semantic_mode NOT IN ('ann', 'exact') THEN
        RAISE EXCEPTION 'ctx_rrf: unknown semantic mode %', p_semantic_mode;
    END IF;
    -- Obergrenze 200000 = letzte Verteidigungslinie im SQL-Body; Wert
    -- synchron zum Go-Clamp (§5.4, W02-2) halten.
    IF p_scan_tuples IS NOT NULL AND (p_scan_tuples <= 0 OR p_scan_tuples > 200000) THEN
        RAISE EXCEPTION 'ctx_rrf: invalid scan tuples budget %', p_scan_tuples;
    END IF;

    IF p_semantic_mode = 'exact' THEN
        IF p_exact_cap IS NULL OR p_exact_cap <= 0 THEN
            RAISE EXCEPTION 'ctx_rrf: exact mode requires positive p_exact_cap';
        END IF;
        -- Cap-Wächter (§5.6): in-Tx-Wiederholung der gedeckelten Probe
        -- (Index idx_context_scope_active) + Grant-Addition. Erkennt
        -- Scope-Wachstum zwischen Go-Probe und Ausführung (TOCTOU).
        SELECT count(*) INTO v_n FROM (
            SELECT 1 FROM context_blocks cb
            WHERE cb.scope = ANY(p_scopes) AND NOT cb.is_archived
            LIMIT p_exact_cap + 1
        ) t;
        IF v_n + COALESCE(array_length(p_granted_block_ids, 1), 0) > p_exact_cap THEN
            RAISE EXCEPTION 'ctx_rrf: exact_cap_hit (cap=%)', p_exact_cap
                USING ERRCODE = '54000';  -- program_limit_exceeded; Go-Retry als ann (§5.6)
        END IF;
    END IF;

    IF p_semantic_mode = 'ann' THEN
        SET LOCAL hnsw.iterative_scan = 'relaxed_order';  -- Nachfolger der unkonditionalen 073-Zeile
        IF p_scan_tuples IS NOT NULL THEN
            PERFORM set_config('hnsw.max_scan_tuples', p_scan_tuples::text, true);  -- true = SET LOCAL
        END IF;
    END IF;

    RETURN QUERY
    WITH semantic_ann AS (
        SELECT
            cb.id,
            ROW_NUMBER() OVER (
                ORDER BY cb.embedding::halfvec(1024) <=> p_embedding
            ) AS rank,
            1.0 - (cb.embedding::halfvec(1024) <=> p_embedding)::DOUBLE PRECISION AS cos_sim
        FROM context_blocks cb
        WHERE p_semantic_mode = 'ann'          -- One-Time-Filter-Gate (nur Params → gating qual)
          AND cb.embedding IS NOT NULL         -- Gen 16 (#40 Bug 5): in BEIDEN Semantik-Armen
          AND NOT cb.is_archived
          AND cb.type_name = ANY(p_types_visible)
          AND (p_types_exclude IS NULL OR cb.type_name != ALL(p_types_exclude))
          AND ( cb.scope = ANY(p_scopes)
                OR (p_granted_block_ids IS NOT NULL AND cb.id = ANY(p_granted_block_ids)) )
          AND (p_category IS NULL OR cb.category = p_category)
          AND (p_tags IS NULL OR cb.tags && p_tags)
          AND (p_categories_exclude IS NULL OR cb.category != ALL(p_categories_exclude))
        ORDER BY cb.embedding::halfvec(1024) <=> p_embedding
        LIMIT 75
    ),
    exact_pool AS MATERIALIZED (               -- Materialisierungs-Barriere: HNSW strukturell unerreichbar
        SELECT
            cb.id,
            (cb.embedding::halfvec(1024) <=> p_embedding)::DOUBLE PRECISION AS dist
        FROM context_blocks cb
        WHERE p_semantic_mode = 'exact'        -- One-Time-Filter-Gate
          AND cb.embedding IS NOT NULL         -- Gen 16 (#40 Bug 5): in BEIDEN Semantik-Armen
          AND NOT cb.is_archived
          AND cb.type_name = ANY(p_types_visible)
          AND (p_types_exclude IS NULL OR cb.type_name != ALL(p_types_exclude))
          AND ( cb.scope = ANY(p_scopes)
                OR (p_granted_block_ids IS NOT NULL AND cb.id = ANY(p_granted_block_ids)) )
          AND (p_category IS NULL OR cb.category = p_category)
          AND (p_tags IS NULL OR cb.tags && p_tags)
          AND (p_categories_exclude IS NULL OR cb.category != ALL(p_categories_exclude))
        LIMIT p_exact_cap                      -- konstruktiver Deckel (§4.3a); bindet nach Wächter-Pass nur im Rest-Race (§5.6)
    ),
    semantic_exact AS (
        SELECT
            ep.id,
            ROW_NUMBER() OVER (ORDER BY ep.dist, ep.id) AS rank,   -- deterministischer Tiebreak
            1.0 - ep.dist AS cos_sim
        FROM exact_pool ep
        ORDER BY ep.dist, ep.id
        LIMIT 75
    ),
    semantic AS (
        SELECT sa.id, sa.rank, sa.cos_sim FROM semantic_ann sa
        UNION ALL
        SELECT se.id, se.rank, se.cos_sim FROM semantic_exact se
    ),
    fulltext_de AS (
        SELECT
            cb.id,
            ROW_NUMBER() OVER (
                ORDER BY GREATEST(
                    CASE WHEN v_all_match OR cb.ts_de @@ plainto_tsquery('german', p_query)
                         THEN ts_rank_cd(cb.ts_de, plainto_tsquery('german', p_query))
                         ELSE 0.0 END,
                    CASE WHEN v_spaced_differs
                              AND (v_all_match OR cb.ts_de @@ plainto_tsquery('german', p_query_spaced))
                         THEN ts_rank_cd(cb.ts_de, plainto_tsquery('german', p_query_spaced))
                         ELSE 0.0 END,
                    CASE WHEN p_query_or IS NOT NULL AND p_query_or != ''
                         THEN ts_rank_cd(cb.ts_de, websearch_to_tsquery('simple', p_query_or))
                         ELSE 0.0 END,
                    CASE WHEN p_temporal IS NOT NULL AND p_temporal != ''
                         THEN ts_rank_cd(cb.ts_de, websearch_to_tsquery('simple', p_temporal))
                         ELSE 0.0 END
                ) DESC, cb.id
            ) AS rank
        FROM context_blocks cb
        WHERE NOT cb.is_archived
          AND cb.type_name = ANY(p_types_visible)
          -- OPS-W1: static deny-list conjunct, clause-identical to the partial
          -- index predicate of idx_context_ts_de. Without it the implication
          -- holds only while the plan cache serves a CUSTOM plan; under a
          -- generic plan p_types_visible stays a Param, the proof is impossible
          -- and the FTS index drops out of the plan. See the file header for the
          -- measurement.
          AND cb.type_name NOT IN ('checkpoint','system-meta')
          AND (p_types_exclude IS NULL OR cb.type_name != ALL(p_types_exclude))
          AND ( cb.scope = ANY(p_scopes)
                OR (p_granted_block_ids IS NOT NULL AND cb.id = ANY(p_granted_block_ids)) )
          AND (p_category IS NULL OR cb.category = p_category)
          AND (p_tags IS NULL OR cb.tags && p_tags)
          AND (p_categories_exclude IS NULL OR cb.category != ALL(p_categories_exclude))
          AND (
              cb.ts_de @@ plainto_tsquery('german', p_query)
              OR cb.ts_de @@ plainto_tsquery('german', p_query_spaced)
              OR (p_query_or IS NOT NULL AND p_query_or != ''
                  AND cb.ts_de @@ websearch_to_tsquery('simple', p_query_or))
              OR (p_temporal IS NOT NULL AND p_temporal != ''
                  AND cb.ts_de @@ websearch_to_tsquery('simple', p_temporal))
          )
        ORDER BY GREATEST(
            CASE WHEN v_all_match OR cb.ts_de @@ plainto_tsquery('german', p_query)
                 THEN ts_rank_cd(cb.ts_de, plainto_tsquery('german', p_query))
                 ELSE 0.0 END,
            CASE WHEN v_spaced_differs
                      AND (v_all_match OR cb.ts_de @@ plainto_tsquery('german', p_query_spaced))
                 THEN ts_rank_cd(cb.ts_de, plainto_tsquery('german', p_query_spaced))
                 ELSE 0.0 END,
            CASE WHEN p_query_or IS NOT NULL AND p_query_or != ''
                 THEN ts_rank_cd(cb.ts_de, websearch_to_tsquery('simple', p_query_or))
                 ELSE 0.0 END,
            CASE WHEN p_temporal IS NOT NULL AND p_temporal != ''
                 THEN ts_rank_cd(cb.ts_de, websearch_to_tsquery('simple', p_temporal))
                 ELSE 0.0 END
        ) DESC, cb.id
        LIMIT 100
    ),
    fulltext_en AS (
        SELECT
            cb.id,
            ROW_NUMBER() OVER (
                ORDER BY GREATEST(
                    CASE WHEN v_all_match OR cb.ts_en @@ plainto_tsquery('english', p_query)
                         THEN ts_rank_cd(cb.ts_en, plainto_tsquery('english', p_query))
                         ELSE 0.0 END,
                    CASE WHEN v_spaced_differs
                              AND (v_all_match OR cb.ts_en @@ plainto_tsquery('english', p_query_spaced))
                         THEN ts_rank_cd(cb.ts_en, plainto_tsquery('english', p_query_spaced))
                         ELSE 0.0 END,
                    CASE WHEN p_query_or IS NOT NULL AND p_query_or != ''
                         THEN ts_rank_cd(cb.ts_en, websearch_to_tsquery('simple', p_query_or))
                         ELSE 0.0 END,
                    CASE WHEN p_temporal IS NOT NULL AND p_temporal != ''
                         THEN ts_rank_cd(cb.ts_en, websearch_to_tsquery('simple', p_temporal))
                         ELSE 0.0 END
                ) DESC, cb.id
            ) AS rank
        FROM context_blocks cb
        WHERE NOT cb.is_archived
          AND cb.type_name = ANY(p_types_visible)
          -- OPS-W1: same conjunct, for idx_context_ts_en.
          AND cb.type_name NOT IN ('checkpoint','system-meta')
          AND (p_types_exclude IS NULL OR cb.type_name != ALL(p_types_exclude))
          AND ( cb.scope = ANY(p_scopes)
                OR (p_granted_block_ids IS NOT NULL AND cb.id = ANY(p_granted_block_ids)) )
          AND (p_category IS NULL OR cb.category = p_category)
          AND (p_tags IS NULL OR cb.tags && p_tags)
          AND (p_categories_exclude IS NULL OR cb.category != ALL(p_categories_exclude))
          AND (
              cb.ts_en @@ plainto_tsquery('english', p_query)
              OR cb.ts_en @@ plainto_tsquery('english', p_query_spaced)
              OR (p_query_or IS NOT NULL AND p_query_or != ''
                  AND cb.ts_en @@ websearch_to_tsquery('simple', p_query_or))
              OR (p_temporal IS NOT NULL AND p_temporal != ''
                  AND cb.ts_en @@ websearch_to_tsquery('simple', p_temporal))
          )
        ORDER BY GREATEST(
            CASE WHEN v_all_match OR cb.ts_en @@ plainto_tsquery('english', p_query)
                 THEN ts_rank_cd(cb.ts_en, plainto_tsquery('english', p_query))
                 ELSE 0.0 END,
            CASE WHEN v_spaced_differs
                      AND (v_all_match OR cb.ts_en @@ plainto_tsquery('english', p_query_spaced))
                 THEN ts_rank_cd(cb.ts_en, plainto_tsquery('english', p_query_spaced))
                 ELSE 0.0 END,
            CASE WHEN p_query_or IS NOT NULL AND p_query_or != ''
                 THEN ts_rank_cd(cb.ts_en, websearch_to_tsquery('simple', p_query_or))
                 ELSE 0.0 END,
            CASE WHEN p_temporal IS NOT NULL AND p_temporal != ''
                 THEN ts_rank_cd(cb.ts_en, websearch_to_tsquery('simple', p_temporal))
                 ELSE 0.0 END
        ) DESC, cb.id
        LIMIT 100
    ),
    trigram_title AS (
        -- V-W4: KNN statt Schwellen-Scan. Der innere Block liefert ueber
        -- idx_trgm_title_gist die 30 naechsten Titel (Order By `<->`,
        -- pg_trgm-Distanz = 1 - similarity); der aeussere haelt die bisherige
        -- Schwelle als Nachfilter und vergibt die Raenge. `, cb.id` in beiden
        -- Ordnungen ist die Gen-17-Doktrin des exact-Arms (:210/:213), hier auf
        -- den Trigramm-Arm gezogen: Auswahl UND Rang sind damit total geordnet.
        -- Der Nachfilter rechnet similarity() neu statt `1 - dist`: `<->`
        -- liefert float4, der Rundtrip `1 - dist` verschoebe die Schwelle um bis
        -- zu ~6e-8 gegen die Ist-Semantik.
        SELECT
            knn.id,
            ROW_NUMBER() OVER (ORDER BY knn.dist, knn.id) AS rank
        FROM (
            SELECT
                cb.id,
                cb.title                AS title,
                cb.title <-> p_query    AS dist
            FROM context_blocks cb
            WHERE NOT cb.is_archived
              AND cb.type_name = ANY(p_types_visible)
              AND (p_types_exclude IS NULL OR cb.type_name != ALL(p_types_exclude))
              AND ( cb.scope = ANY(p_scopes)
                    OR (p_granted_block_ids IS NOT NULL AND cb.id = ANY(p_granted_block_ids)) )
              AND (p_category IS NULL OR cb.category = p_category)
              AND (p_tags IS NULL OR cb.tags && p_tags)
              AND (p_categories_exclude IS NULL OR cb.category != ALL(p_categories_exclude))
            ORDER BY cb.title <-> p_query, cb.id
            LIMIT 30
        ) knn
        WHERE similarity(knn.title, p_query) > 0.05
    ),
    block_mass AS (
        SELECT cb.id,
               CASE
                   WHEN array_length(cb.content_times, 1) IS NULL THEN 1.0
                   WHEN array_length(cb.content_times, 1) = 0    THEN 1.0
                   ELSE 1.0 / sqrt(array_length(cb.content_times, 1)::DOUBLE PRECISION)
               END AS mass_factor
        FROM context_blocks cb
        WHERE NOT cb.is_archived
          AND cb.type_name = ANY(p_types_visible)
          AND (p_types_exclude IS NULL OR cb.type_name != ALL(p_types_exclude))
          AND ( cb.scope = ANY(p_scopes)
                OR (p_granted_block_ids IS NOT NULL AND cb.id = ANY(p_granted_block_ids)) )
          AND (p_category IS NULL OR cb.category = p_category)
          AND (p_tags IS NULL OR cb.tags && p_tags)
          AND (p_categories_exclude IS NULL OR cb.category != ALL(p_categories_exclude))
    ),
    type_factor AS (
        SELECT cb.id, COALESCE(f.factor, 1.0) AS factor
        FROM context_blocks cb
        LEFT JOIN unnest(p_damped_types, p_damped_factors) AS f(tname, factor)
               ON cb.type_name = f.tname
        WHERE NOT cb.is_archived
          AND cb.type_name = ANY(p_types_visible)
          AND ( cb.scope = ANY(p_scopes)
                OR (p_granted_block_ids IS NOT NULL AND cb.id = ANY(p_granted_block_ids)) )
    ),
    rrf AS (
        SELECT
            COALESCE(s.id, d.id, e.id, g.id) AS block_id,
            (   0.45 * COALESCE(m.mass_factor, 1.0) * COALESCE(tf.factor, 1.0) * COALESCE(1.0 / (60 + s.rank), 0)
              + 0.20 * COALESCE(m.mass_factor, 1.0) * COALESCE(tf.factor, 1.0) * COALESCE(1.0 / (60 + d.rank), 0)
              + 0.25 * COALESCE(m.mass_factor, 1.0) * COALESCE(tf.factor, 1.0) * COALESCE(1.0 / (60 + e.rank), 0)
              + 0.10 * COALESCE(m.mass_factor, 1.0) * COALESCE(tf.factor, 1.0) * COALESCE(1.0 / (60 + g.rank), 0)
            )::DOUBLE PRECISION AS score,
            s.cos_sim::DOUBLE PRECISION
        FROM semantic s
        FULL OUTER JOIN fulltext_de d USING (id)
        FULL OUTER JOIN fulltext_en e USING (id)
        FULL OUTER JOIN trigram_title g USING (id)
        LEFT JOIN block_mass m ON m.id = COALESCE(s.id, d.id, e.id, g.id)
        LEFT JOIN type_factor tf ON tf.id = COALESCE(s.id, d.id, e.id, g.id)
    )
    SELECT
        r.score                    AS rrf_score,
        r.cos_sim                  AS cosine_sim,
        cb.id,
        cb.title::TEXT             AS title,
        cb.category,
        cb.tags,
        cb.content,
        cb.scope::VARCHAR(50)      AS scope,
        cb.updated_at,
        cb.type_name::TEXT         AS type_name
    FROM rrf r
    JOIN context_blocks cb ON cb.id = r.block_id
    -- Gen 17 (Achse 04 §4.3): deterministischer Tiebreak. cb.id ist PK
    -- (UUIDv7, NOT NULL, eindeutig) — die Ordnung ist damit total, und der
    -- Vergleich fällt nur bei Score-Gleichstand an. Präzedenz: :207/:210.
    ORDER BY r.score DESC, cb.id
    LIMIT p_limit;
END;
$$;

-- (b) ctx_rrf_arms, the measuring sister. The same change; its full-text arms
-- stay clause for clause the ones of ctx_rrf.
CREATE OR REPLACE FUNCTION ctx_rrf_arms(
    -- Position 1-18: byte-identisch zu ctx_rrf (134:96-113). Reihenfolge,
    -- Typen und Defaults sind Vertrag, nicht Geschmack.
    p_embedding             halfvec(1024),
    p_query                 TEXT,
    p_query_spaced          TEXT,
    p_scopes                TEXT[],
    p_category              TEXT DEFAULT NULL,
    p_tags                  TEXT[] DEFAULT NULL,
    p_limit                 INT DEFAULT 5,         -- entgegengenommen, IGNORIERT (siehe Kopf)
    p_temporal              TEXT DEFAULT NULL,
    p_query_or              TEXT DEFAULT NULL,
    p_types_visible         TEXT[] DEFAULT NULL,   -- ALLOWLIST (fail-closed): NULL/leer ⇒ 0 Treffer
    p_damped_types          TEXT[] DEFAULT NULL,   -- parallel zu p_damped_factors
    p_damped_factors        DOUBLE PRECISION[] DEFAULT NULL,
    p_categories_exclude    TEXT[] DEFAULT NULL,
    p_types_exclude         TEXT[] DEFAULT NULL,   -- Request-Level-Exclude
    p_granted_block_ids     UUID[] DEFAULT NULL,
    p_semantic_mode         TEXT DEFAULT 'ann',    -- 'ann' | 'exact' (Gen 15, §3.2)
    p_scan_tuples           INTEGER DEFAULT NULL,  -- Grauzonen-Budget, nur ann-Arm
    p_exact_cap             INTEGER DEFAULT NULL,  -- Pflicht-Deckel im exact-Modus
    -- Position 19-23: NEU. Defaults = die Ist-Literale aus 134.
    p_cap_semantic          INTEGER DEFAULT 75,               -- 134:185 / 134:211
    p_cap_fts_de            INTEGER DEFAULT 100,              -- 134:250
    p_cap_fts_en            INTEGER DEFAULT 100,              -- 134:284
    p_cap_trigram           INTEGER DEFAULT 30,               -- 134:302
    p_trgm_threshold        DOUBLE PRECISION DEFAULT 0.05     -- 134:301
) RETURNS TABLE (
    id              UUID,
    rank_semantic   INT,               -- NULL = Block nicht im Arm
    rank_fts_de     INT,
    rank_fts_en     INT,
    rank_trigram    INT,
    cos_sim         DOUBLE PRECISION,  -- NULL = nur lexikalisch gefunden (E-M6-Rettungsklausel)
    mass_factor     DOUBLE PRECISION,  -- bereits COALESCEd wie in der Fusion
    type_factor     DOUBLE PRECISION,  -- bereits COALESCEd wie in der Fusion
    type_name       TEXT               -- M-W1: Generation 3. Registry-Klassifikation,
                                       -- kein Inhalt; type_factor ist nicht injektiv
) LANGUAGE plpgsql
  SET plan_cache_mode = force_custom_plan   -- (217) a plan for each call, see the header
AS $$
DECLARE
    v_n BIGINT;
    -- (217) Without a date text and an OR text every full-text candidate
    -- matches the question, as written or spaced: its rank needs no test.
    v_all_match BOOLEAN := (p_temporal IS NULL OR p_temporal = '')
                       AND (p_query_or IS NULL OR p_query_or = '');
    -- (217) The spaced form of a question without a hyphen is the question:
    -- its rank is the one already there.
    v_spaced_differs BOOLEAN := p_query_spaced IS DISTINCT FROM p_query;
BEGIN
    -- Validierung als erste Anweisungen, vor jeder GUC-Setzung (§5.2):
    -- unbekannter Mode fällt NIE still auf ann.
    IF p_semantic_mode NOT IN ('ann', 'exact') THEN
        RAISE EXCEPTION 'ctx_rrf_arms: unknown semantic mode %', p_semantic_mode;
    END IF;
    -- Obergrenze 200000 = letzte Verteidigungslinie im SQL-Body; Wert
    -- synchron zum Go-Clamp (§5.4, W02-2) halten.
    IF p_scan_tuples IS NOT NULL AND (p_scan_tuples <= 0 OR p_scan_tuples > 200000) THEN
        RAISE EXCEPTION 'ctx_rrf_arms: invalid scan tuples budget %', p_scan_tuples;
    END IF;

    IF p_semantic_mode = 'exact' THEN
        IF p_exact_cap IS NULL OR p_exact_cap <= 0 THEN
            RAISE EXCEPTION 'ctx_rrf_arms: exact mode requires positive p_exact_cap';
        END IF;
        -- Cap-Wächter (§5.6): in-Tx-Wiederholung der gedeckelten Probe
        -- (Index idx_context_scope_active) + Grant-Addition. Erkennt
        -- Scope-Wachstum zwischen Go-Probe und Ausführung (TOCTOU).
        SELECT count(*) INTO v_n FROM (
            SELECT 1 FROM context_blocks cb
            WHERE cb.scope = ANY(p_scopes) AND NOT cb.is_archived
            LIMIT p_exact_cap + 1
        ) t;
        IF v_n + COALESCE(array_length(p_granted_block_ids, 1), 0) > p_exact_cap THEN
            RAISE EXCEPTION 'ctx_rrf_arms: exact_cap_hit (cap=%)', p_exact_cap
                USING ERRCODE = '54000';  -- program_limit_exceeded; Go-Retry als ann (§5.6)
        END IF;
    END IF;

    IF p_semantic_mode = 'ann' THEN
        SET LOCAL hnsw.iterative_scan = 'relaxed_order';  -- Nachfolger der unkonditionalen 073-Zeile
        IF p_scan_tuples IS NOT NULL THEN
            PERFORM set_config('hnsw.max_scan_tuples', p_scan_tuples::text, true);  -- true = SET LOCAL
        END IF;
    END IF;

    RETURN QUERY
    WITH semantic_ann AS (
        SELECT
            cb.id,
            ROW_NUMBER() OVER (
                ORDER BY cb.embedding::halfvec(1024) <=> p_embedding
            ) AS rank,
            1.0 - (cb.embedding::halfvec(1024) <=> p_embedding)::DOUBLE PRECISION AS cos_sim
        FROM context_blocks cb
        WHERE p_semantic_mode = 'ann'          -- One-Time-Filter-Gate (nur Params → gating qual)
          AND cb.embedding IS NOT NULL         -- Gen 16 (#40 Bug 5): in BEIDEN Semantik-Armen
          AND NOT cb.is_archived
          AND cb.type_name = ANY(p_types_visible)
          AND (p_types_exclude IS NULL OR cb.type_name != ALL(p_types_exclude))
          AND ( cb.scope = ANY(p_scopes)
                OR (p_granted_block_ids IS NOT NULL AND cb.id = ANY(p_granted_block_ids)) )
          AND (p_category IS NULL OR cb.category = p_category)
          AND (p_tags IS NULL OR cb.tags && p_tags)
          AND (p_categories_exclude IS NULL OR cb.category != ALL(p_categories_exclude))
        ORDER BY cb.embedding::halfvec(1024) <=> p_embedding
        LIMIT p_cap_semantic
    ),
    exact_pool AS MATERIALIZED (               -- Materialisierungs-Barriere: HNSW strukturell unerreichbar
        SELECT
            cb.id,
            (cb.embedding::halfvec(1024) <=> p_embedding)::DOUBLE PRECISION AS dist
        FROM context_blocks cb
        WHERE p_semantic_mode = 'exact'        -- One-Time-Filter-Gate
          AND cb.embedding IS NOT NULL         -- Gen 16 (#40 Bug 5): in BEIDEN Semantik-Armen
          AND NOT cb.is_archived
          AND cb.type_name = ANY(p_types_visible)
          AND (p_types_exclude IS NULL OR cb.type_name != ALL(p_types_exclude))
          AND ( cb.scope = ANY(p_scopes)
                OR (p_granted_block_ids IS NOT NULL AND cb.id = ANY(p_granted_block_ids)) )
          AND (p_category IS NULL OR cb.category = p_category)
          AND (p_tags IS NULL OR cb.tags && p_tags)
          AND (p_categories_exclude IS NULL OR cb.category != ALL(p_categories_exclude))
        LIMIT p_exact_cap                      -- konstruktiver Deckel (§4.3a); bindet nach Wächter-Pass nur im Rest-Race (§5.6)
    ),
    semantic_exact AS (
        SELECT
            ep.id,
            ROW_NUMBER() OVER (ORDER BY ep.dist, ep.id) AS rank,   -- deterministischer Tiebreak
            1.0 - ep.dist AS cos_sim
        FROM exact_pool ep
        ORDER BY ep.dist, ep.id
        LIMIT p_cap_semantic
    ),
    semantic AS (
        SELECT sa.id, sa.rank, sa.cos_sim FROM semantic_ann sa
        UNION ALL
        SELECT se.id, se.rank, se.cos_sim FROM semantic_exact se
    ),
    fulltext_de AS (
        SELECT
            cb.id,
            ROW_NUMBER() OVER (
                ORDER BY GREATEST(
                    CASE WHEN v_all_match OR cb.ts_de @@ plainto_tsquery('german', p_query)
                         THEN ts_rank_cd(cb.ts_de, plainto_tsquery('german', p_query))
                         ELSE 0.0 END,
                    CASE WHEN v_spaced_differs
                              AND (v_all_match OR cb.ts_de @@ plainto_tsquery('german', p_query_spaced))
                         THEN ts_rank_cd(cb.ts_de, plainto_tsquery('german', p_query_spaced))
                         ELSE 0.0 END,
                    CASE WHEN p_query_or IS NOT NULL AND p_query_or != ''
                         THEN ts_rank_cd(cb.ts_de, websearch_to_tsquery('simple', p_query_or))
                         ELSE 0.0 END,
                    CASE WHEN p_temporal IS NOT NULL AND p_temporal != ''
                         THEN ts_rank_cd(cb.ts_de, websearch_to_tsquery('simple', p_temporal))
                         ELSE 0.0 END
                ) DESC, cb.id
            ) AS rank
        FROM context_blocks cb
        WHERE NOT cb.is_archived
          AND cb.type_name = ANY(p_types_visible)
          -- OPS-W1: static deny-list conjunct, clause-identical to the partial
          -- index predicate of idx_context_ts_de and to ctx_rrf's. The
          -- measurement seam widens p_types_visible with shadow types
          -- (handler/query_shadow.go:80), and checkpoint/system-meta can never
          -- be among them (shadowDenyTypes, :50-53, checked before the flag) —
          -- so this arm stays parity-identical to ctx_rrf's.
          AND cb.type_name NOT IN ('checkpoint','system-meta')
          AND (p_types_exclude IS NULL OR cb.type_name != ALL(p_types_exclude))
          AND ( cb.scope = ANY(p_scopes)
                OR (p_granted_block_ids IS NOT NULL AND cb.id = ANY(p_granted_block_ids)) )
          AND (p_category IS NULL OR cb.category = p_category)
          AND (p_tags IS NULL OR cb.tags && p_tags)
          AND (p_categories_exclude IS NULL OR cb.category != ALL(p_categories_exclude))
          AND (
              cb.ts_de @@ plainto_tsquery('german', p_query)
              OR cb.ts_de @@ plainto_tsquery('german', p_query_spaced)
              OR (p_query_or IS NOT NULL AND p_query_or != ''
                  AND cb.ts_de @@ websearch_to_tsquery('simple', p_query_or))
              OR (p_temporal IS NOT NULL AND p_temporal != ''
                  AND cb.ts_de @@ websearch_to_tsquery('simple', p_temporal))
          )
        ORDER BY GREATEST(
            CASE WHEN v_all_match OR cb.ts_de @@ plainto_tsquery('german', p_query)
                 THEN ts_rank_cd(cb.ts_de, plainto_tsquery('german', p_query))
                 ELSE 0.0 END,
            CASE WHEN v_spaced_differs
                      AND (v_all_match OR cb.ts_de @@ plainto_tsquery('german', p_query_spaced))
                 THEN ts_rank_cd(cb.ts_de, plainto_tsquery('german', p_query_spaced))
                 ELSE 0.0 END,
            CASE WHEN p_query_or IS NOT NULL AND p_query_or != ''
                 THEN ts_rank_cd(cb.ts_de, websearch_to_tsquery('simple', p_query_or))
                 ELSE 0.0 END,
            CASE WHEN p_temporal IS NOT NULL AND p_temporal != ''
                 THEN ts_rank_cd(cb.ts_de, websearch_to_tsquery('simple', p_temporal))
                 ELSE 0.0 END
        ) DESC, cb.id
        LIMIT p_cap_fts_de
    ),
    fulltext_en AS (
        SELECT
            cb.id,
            ROW_NUMBER() OVER (
                ORDER BY GREATEST(
                    CASE WHEN v_all_match OR cb.ts_en @@ plainto_tsquery('english', p_query)
                         THEN ts_rank_cd(cb.ts_en, plainto_tsquery('english', p_query))
                         ELSE 0.0 END,
                    CASE WHEN v_spaced_differs
                              AND (v_all_match OR cb.ts_en @@ plainto_tsquery('english', p_query_spaced))
                         THEN ts_rank_cd(cb.ts_en, plainto_tsquery('english', p_query_spaced))
                         ELSE 0.0 END,
                    CASE WHEN p_query_or IS NOT NULL AND p_query_or != ''
                         THEN ts_rank_cd(cb.ts_en, websearch_to_tsquery('simple', p_query_or))
                         ELSE 0.0 END,
                    CASE WHEN p_temporal IS NOT NULL AND p_temporal != ''
                         THEN ts_rank_cd(cb.ts_en, websearch_to_tsquery('simple', p_temporal))
                         ELSE 0.0 END
                ) DESC, cb.id
            ) AS rank
        FROM context_blocks cb
        WHERE NOT cb.is_archived
          AND cb.type_name = ANY(p_types_visible)
          -- OPS-W1: same conjunct, for idx_context_ts_en.
          AND cb.type_name NOT IN ('checkpoint','system-meta')
          AND (p_types_exclude IS NULL OR cb.type_name != ALL(p_types_exclude))
          AND ( cb.scope = ANY(p_scopes)
                OR (p_granted_block_ids IS NOT NULL AND cb.id = ANY(p_granted_block_ids)) )
          AND (p_category IS NULL OR cb.category = p_category)
          AND (p_tags IS NULL OR cb.tags && p_tags)
          AND (p_categories_exclude IS NULL OR cb.category != ALL(p_categories_exclude))
          AND (
              cb.ts_en @@ plainto_tsquery('english', p_query)
              OR cb.ts_en @@ plainto_tsquery('english', p_query_spaced)
              OR (p_query_or IS NOT NULL AND p_query_or != ''
                  AND cb.ts_en @@ websearch_to_tsquery('simple', p_query_or))
              OR (p_temporal IS NOT NULL AND p_temporal != ''
                  AND cb.ts_en @@ websearch_to_tsquery('simple', p_temporal))
          )
        ORDER BY GREATEST(
            CASE WHEN v_all_match OR cb.ts_en @@ plainto_tsquery('english', p_query)
                 THEN ts_rank_cd(cb.ts_en, plainto_tsquery('english', p_query))
                 ELSE 0.0 END,
            CASE WHEN v_spaced_differs
                      AND (v_all_match OR cb.ts_en @@ plainto_tsquery('english', p_query_spaced))
                 THEN ts_rank_cd(cb.ts_en, plainto_tsquery('english', p_query_spaced))
                 ELSE 0.0 END,
            CASE WHEN p_query_or IS NOT NULL AND p_query_or != ''
                 THEN ts_rank_cd(cb.ts_en, websearch_to_tsquery('simple', p_query_or))
                 ELSE 0.0 END,
            CASE WHEN p_temporal IS NOT NULL AND p_temporal != ''
                 THEN ts_rank_cd(cb.ts_en, websearch_to_tsquery('simple', p_temporal))
                 ELSE 0.0 END
        ) DESC, cb.id
        LIMIT p_cap_fts_en
    ),
    trigram_title AS (
        -- V-W4: KNN statt Schwellen-Scan. Der innere Block liefert ueber
        -- idx_trgm_title_gist die p_cap_trigram naechsten Titel (Order By `<->`,
        -- pg_trgm-Distanz = 1 - similarity); der aeussere haelt die bisherige
        -- Schwelle als Nachfilter und vergibt die Raenge. `, cb.id` in beiden
        -- Ordnungen ist die Gen-17-Doktrin des exact-Arms (:210/:213), hier auf
        -- den Trigramm-Arm gezogen: Auswahl UND Rang sind damit total geordnet.
        -- Der Nachfilter rechnet similarity() neu statt `1 - dist`: `<->`
        -- liefert float4, der Rundtrip `1 - dist` verschoebe die Schwelle um bis
        -- zu ~6e-8 gegen die Ist-Semantik.
        SELECT
            knn.id,
            ROW_NUMBER() OVER (ORDER BY knn.dist, knn.id) AS rank
        FROM (
            SELECT
                cb.id,
                cb.title                AS title,
                cb.title <-> p_query    AS dist
            FROM context_blocks cb
            WHERE NOT cb.is_archived
              AND cb.type_name = ANY(p_types_visible)
              AND (p_types_exclude IS NULL OR cb.type_name != ALL(p_types_exclude))
              AND ( cb.scope = ANY(p_scopes)
                    OR (p_granted_block_ids IS NOT NULL AND cb.id = ANY(p_granted_block_ids)) )
              AND (p_category IS NULL OR cb.category = p_category)
              AND (p_tags IS NULL OR cb.tags && p_tags)
              AND (p_categories_exclude IS NULL OR cb.category != ALL(p_categories_exclude))
            ORDER BY cb.title <-> p_query, cb.id
            LIMIT p_cap_trigram
        ) knn
        WHERE similarity(knn.title, p_query) > p_trgm_threshold
    ),
    block_mass AS (
        SELECT cb.id,
               CASE
                   WHEN array_length(cb.content_times, 1) IS NULL THEN 1.0
                   WHEN array_length(cb.content_times, 1) = 0    THEN 1.0
                   ELSE 1.0 / sqrt(array_length(cb.content_times, 1)::DOUBLE PRECISION)
               END AS mass_factor
        FROM context_blocks cb
        WHERE NOT cb.is_archived
          AND cb.type_name = ANY(p_types_visible)
          AND (p_types_exclude IS NULL OR cb.type_name != ALL(p_types_exclude))
          AND ( cb.scope = ANY(p_scopes)
                OR (p_granted_block_ids IS NOT NULL AND cb.id = ANY(p_granted_block_ids)) )
          AND (p_category IS NULL OR cb.category = p_category)
          AND (p_tags IS NULL OR cb.tags && p_tags)
          AND (p_categories_exclude IS NULL OR cb.category != ALL(p_categories_exclude))
    ),
    type_factor AS (
        -- M-W1: derselbe CTE wie in 140, um EINE Projektions-Spalte erweitert.
        -- Das WHERE ist unverändert und bleibt damit die Obermenge jedes Arms
        -- (Begründung im Dateikopf von 142) — die Kandidatenmenge ändert sich
        -- nicht. OPS-W1 fasst diesen CTE nicht an: der neue Konjunkt gehört in
        -- die Arme, nicht in die Faktor-Quelle. Der CTE bleibt damit auch für
        -- die FTS-Arme eine echte Obermenge (er verlangt weniger, nicht mehr).
        SELECT cb.id, COALESCE(f.factor, 1.0) AS factor, cb.type_name AS type_name
        FROM context_blocks cb
        LEFT JOIN unnest(p_damped_types, p_damped_factors) AS f(tname, factor)
               ON cb.type_name = f.tname
        WHERE NOT cb.is_archived
          AND cb.type_name = ANY(p_types_visible)
          AND ( cb.scope = ANY(p_scopes)
                OR (p_granted_block_ids IS NOT NULL AND cb.id = ANY(p_granted_block_ids)) )
    )
    -- Dieselbe Join-Naht wie der rrf-CTE in 134:331-345 — FULL OUTER JOIN über
    -- die vier Arme, block_mass und type_factor per LEFT JOIN daran. Was fehlt,
    -- ist genau der Gewichts-Ausdruck (134:334-337), der JOIN auf
    -- context_blocks (134:359) und ORDER BY/LIMIT (134:360-361).
    SELECT
        COALESCE(s.id, d.id, e.id, g.id)        AS id,
        s.rank::INT                             AS rank_semantic,
        d.rank::INT                             AS rank_fts_de,
        e.rank::INT                             AS rank_fts_en,
        g.rank::INT                             AS rank_trigram,
        s.cos_sim::DOUBLE PRECISION             AS cos_sim,
        COALESCE(m.mass_factor, 1.0)::DOUBLE PRECISION AS mass_factor,
        COALESCE(tf.factor, 1.0)::DOUBLE PRECISION     AS type_factor,
        -- M-W1: KEIN COALESCE. Ein tf-Fehlgriff ist strukturell unmöglich
        -- (Obermengen-Argument im Dateikopf von 142); wäre er es doch, soll er
        -- als NULL sichtbar werden statt hinter einem Ersatzwert zu verschwinden.
        tf.type_name::TEXT                             AS type_name
    FROM semantic s
    FULL OUTER JOIN fulltext_de d USING (id)
    FULL OUTER JOIN fulltext_en e USING (id)
    FULL OUTER JOIN trigram_title g USING (id)
    LEFT JOIN block_mass m ON m.id = COALESCE(s.id, d.id, e.id, g.id)
    LEFT JOIN type_factor tf ON tf.id = COALESCE(s.id, d.id, e.id, g.id);
END;
$$;

-- =============================================================================
-- 206_blocks_scope_sensitivity_index.sql — a browse under a sensitivity
-- ceiling reads its page from an index per scope and level, with a category
-- per scope, category and level (PR #744)
-- Part of ctx by GottZ (https://github.com/GottZ/ctx)
-- =============================================================================
-- POST /api/search takes an optional `sensitivity` ceiling (docs/api.md,
-- "Sensitivity ceiling on /api/search"): the levels at or below it, in the
-- read scopes whose floor is at or below it. The browse (empty query) lists
-- newest first, ORDER BY updated_at DESC, id DESC with a keyset cursor. No
-- index delivers `scope = ANY(...) AND sensitivity = ANY(...)` in that order:
-- the statement read every admitted row of the read scopes for page 1 and
-- every row of the read scopes after the cursor for a later page, and sorted
-- them. Measured in the review of #744 (1 000 000 rows, heap 200 000 pages,
-- timescale/timescaledb-ha:pg18.6, limit 10, compact, random_page_cost 1.1
-- and 4): a scope of 400 000 rows under `internal` (20 000 admitted) 4 559-
-- 4 633 buffers for page 1 and 16 871 for a page at 80 % depth; under
-- `public` (400 admitted) 876 and 16 871; five scopes under `public` 4 501
-- and 22 200. The walk of migration 195 with the level as a filter in each
-- arm reads past every row the ceiling leaves out (21 077 buffers for a
-- scope whose 100 public rows are its oldest).
--
-- This migration adds two indexes:
--
--   idx_blocks_scope_sensitivity_updated
--       ON context_blocks (scope, sensitivity, updated_at DESC, id DESC)
--       WHERE NOT is_archived AND sensitivity <> 'credentials'
--   idx_blocks_scope_category_sensitivity_updated
--       ON context_blocks (scope, category, sensitivity, updated_at DESC, id DESC)
--       WHERE NOT is_archived AND sensitivity <> 'credentials'
--
-- and a browse under a ceiling below `credentials` reads one ordered range
-- per admitted scope and admitted level (store/blocks_list.go, ceilingWalk
-- and ceilingBrowseSQL): a LATERAL arm per (scope, level), each from the
-- cursor on with the page's LIMIT, and the sort of the arms' rows for the
-- LIMIT above them. A browse with a category reads the second index, the
-- category in each arm's range. The same rows in the same order as the
-- statement before (TestCeilingWalkSameRowsAsTheFlatStatement). Measured in
-- the second review of #744 on the production image (1 000 000 rows, the
-- layout above, random_page_cost 4, custom and generic plan alike): 6-69
-- buffers per page on the first index for one to five scopes, first page or
-- deep, 14-109 with the rows in random physical order. A page reads one
-- descent and up to LIMIT rows per arm, (admitted scopes x admitted levels)
-- arms, whatever the scopes hold: a key of 500 read scopes of 2 000 rows
-- under `personal` (1 500 arms) 21 000 buffers at limit 10 and 81 429 at
-- limit 50, where the statement before read 200 094; 500 empty scopes 4 500
-- buffers for an empty page, where the statement before read 3. There is no
-- point at which the statement before takes over again: its worst case is
-- the admitted rows, the walk's the arms.
--
-- WHY THE SECOND INDEX. Without the ceiling a browse with a category walks
-- idx_blocks_scope_category_updated (migration 195). Under a ceiling below
-- `credentials` the first index has no category in its key, and the
-- statement before read the category's admitted range for every page: 1 797
-- to 17 352 buffers for page 1 and 3 006 to 7 957 for a later page where the
-- category has 1 200 to 17 000 admitted rows in the read scopes (third
-- review, the indexes of this file absent as they are when that statement
-- goes out), against 14 without the field. An export selects one category
-- and pages through this route, so it would pay that range per page. On the
-- second index the same pages read 14-66 buffers with up to nine arms.
-- The type exclusion (types_exclude) stays in the arms as a filter, as in
-- the walk of 195: the LIMIT bounds the rows an arm returns, and an arm whose
-- range holds mostly excluded types reads past them.
--
-- WHY THE PREDICATE ON THE LEVEL. Under a `credentials` ceiling every level
-- is admitted, so that browse is the walk of migration 195 over the admitted
-- scopes and needs no index of its own. Below `credentials` no arm reads a
-- `credentials` row. `credentials` is the column's default, the level of
-- every block nothing has classified lower: neither index holds an entry
-- for such a block and no write of one touches them. Each arm states
-- `sensitivity <> 'credentials'` as constant text beside its level, so the
-- planner can prove the index holds the arm's rows. (Second review: the
-- partial index reads the same buffers per page as the full key and writes
-- no index WAL for a block at `credentials`.)
--
-- What keeps the statement before: a full-text query, tags, tags_all, a type
-- list and the cluster facet (as without a ceiling), and every browse while
-- the index its arms read does not stand (below). That statement is planned
-- with its parameters on every execution.
--
-- HOT. scope, category, sensitivity, updated_at, id and is_archived are
-- named by other indexes of context_blocks already (idx_blocks_sensitivity
-- names the sensitivity, idx_blocks_scope_category_updated the rest), so no
-- update that was HOT stops being HOT (TestCeilingIndexTakesNoUpdateOffHOT;
-- measured in the second review: 2 000 of 2 000 updates of an unindexed
-- column HOT with and without the index). Neither index names an embedding
-- column: they are not in the attnum class of the re-embed cutover.
-- Write cost, per index: one entry per insert of a block below
-- `credentials`, and one per update of such a block that writes updated_at,
-- sensitivity, scope, is_archived or (the second) category, as for the
-- indexes of 195; nothing for a block at `credentials`. Measured in the
-- reviews per 10 000 writes and index: 1.1 to 1.7 MB of index WAL for
-- inserts below `credentials`, 2.2 to 18.6 MB for updates of updated_at,
-- sensitivity or category with the full-page images after a checkpoint, 0 to
-- 2.8 % of the statement's own WAL. Size at 1 000 000 rows: 20.3 MB and
-- 23.3 MB where a third of the rows is below `credentials`, 53.0 MB and
-- 60.9 MB where 90 % are (the first
-- index's full key without the predicate on the level: 58.9 MB).
--
-- WITHOUT ITS INDEX the arms would read their scope through another index
-- and sort it. So the browse reads the catalog (store.listIndexReadySQL:
-- valid, ready, exactly the definition below; a process keeps its reading
-- for a minute) and sends the statement before while the index its arms
-- read does not stand: the first for a browse without a category, the
-- second for one with a category. Each is read on its own.
--
-- INDEX BUILD AND ITS RUNBOOK (docs/development.md, "A migration with a row
-- threshold"; the rule of migration 195). The runner runs each file in ONE
-- transaction (store/migrations.go), where CONCURRENTLY is impossible.
-- CREATE INDEX takes SHARE on context_blocks until the file commits: readers
-- go on, every INSERT, UPDATE and DELETE waits; the build reads the whole
-- heap.
--   Each index on its own:
--   * A valid index of the name with exactly its definition, as PostgreSQL
--     deparses it:
--       CREATE INDEX idx_blocks_scope_sensitivity_updated ON public.context_blocks USING btree (scope, sensitivity, updated_at DESC, id DESC) WHERE ((NOT is_archived) AND (sensitivity <> 'credentials'::text))
--       CREATE INDEX idx_blocks_scope_category_sensitivity_updated ON public.context_blocks USING btree (scope, category, sensitivity, updated_at DESC, id DESC) WHERE ((NOT is_archived) AND (sensitivity <> 'credentials'::text))
--     is kept.
--   * Below 500 000 rows (ctx_migration_rows, migration 191): what is
--     missing is built inline. The threshold is the one of migration 195,
--     whose two builds of this size were measured there (0.61-0.86 s at
--     250 000 rows, 1.29-1.83 s at 500 000, the writer's longest wait the
--     same); this file builds two indexes as well, each over a part of the
--     rows. (Third review: both inline at 1 000 000 rows 0.69 s and 0.93 s,
--     the writer waited 1 624 ms.)
--   * Above, or the name taken by anything else (another definition, an
--     INVALID index — an aborted CONCURRENTLY build — or a relation that is
--     not an index): WARNING, nothing built or dropped, and no SHARE lock on
--     context_blocks. Build it out of band on the running binary (readers
--     and writers go on). First, what holds the name:
--
--       SELECT c.relname, c.relkind, i.indisvalid, pg_get_indexdef(c.oid)
--         FROM pg_class c
--         JOIN pg_namespace n ON n.oid = c.relnamespace
--         LEFT JOIN pg_index i ON i.indexrelid = c.oid
--        WHERE n.nspname = 'public'
--          AND c.relname IN ('idx_blocks_scope_sensitivity_updated',
--                            'idx_blocks_scope_category_sensitivity_updated');
--
--     No row for a name: build it. An index, valid, of the definition above:
--     keep it. That definition with indisvalid false (an aborted build):
--     DROP INDEX CONCURRENTLY <name>; then build it. Anything else (another
--     definition, a view, a table, a sequence: not ctx's to drop): rename
--     it, then build it. The builds:
--
--       CREATE INDEX CONCURRENTLY idx_blocks_scope_sensitivity_updated
--           ON context_blocks (scope, sensitivity, updated_at DESC, id DESC)
--           WHERE NOT is_archived AND sensitivity <> 'credentials';
--       CREATE INDEX CONCURRENTLY idx_blocks_scope_category_sensitivity_updated
--           ON context_blocks (scope, category, sensitivity, updated_at DESC, id DESC)
--           WHERE NOT is_archived AND sensitivity <> 'credentials';
--
--     (Third review, 1 000 000 rows with a writer every 5 ms: 1.38 s and
--     1.46 s, the writer waited at most 7 and 286 ms.) No IF NOT EXISTS: it
--     would pass over an INVALID index or a foreign object of the name. Until an
--     index stands with its definition the browse under a ceiling below
--     `credentials` that reads it sends the statement before, at its cost,
--     and the schema-contract manifest stays red.
--
-- Rows, not the heap: the threshold is the answer of ctx_migration_rows, the
-- catalog's estimate when that is at or above it and a count below it (a
-- stale estimate after a mass delete takes the out-of-band path with fewer
-- live rows; SELECT ctx_migration_rows('public.context_blocks'::regclass,
-- 500000) says which path the file takes). The build reads every heap page
-- (migration 195 has the note on a heap far larger than its rows).
--
-- `SET LOCAL lock_timeout = '3s'` (house pattern) bounds the acquisition of
-- the SHARE lock, not the build: a transaction that holds a write on
-- context_blocks longer fails the migration with lock_not_available (55P03),
-- the file rolls back with nothing changed and the boot fails loudly; the
-- next boot tries again.
--
-- OLDER BINARY. A binary before this file does not know the `sensitivity`
-- field of /api/search and ignores it (docs/api.md); it reads no statement
-- of these indexes and pays their writes. Its migration runner leaves
-- version 206 alone; its schema-contract check finds _migrations:206 without
-- an embedded file and two indexes it does not know, as described for
-- migration 195.
--
-- WAY BACK, two different things (docs/operations.md, "Migration 206"):
--   * Removing an index while this release keeps running: only when the
--     check above shows an index of its definition (any validity) — DROP
--     INDEX CONCURRENTLY <name>; and keep the row in _migrations. Without
--     the row the next start of a binary that embeds this file runs it again
--     and, below the threshold, builds the index again. The browse that read
--     it sends the statement before from its next reading of the catalog on
--     (within a minute).
--   * Going back to a binary before 206: stop every instance that embeds
--     this file, drop both indexes as above where they are this file's, then
--     DELETE FROM _migrations WHERE version = 206, and start the older
--     binary.
--
-- SCHEMA CONTRACT IN MODE ENFORCE. Above the threshold the file records 206
-- without the indexes, and the manifest of this release requires both: in
-- mode enforce the binary refuses to start until they stand. Build them by
-- the runbook before the upgrade, or start in mode warn until they are
-- built.
--
-- Index change only, no table or column: the test.sh T07 counts stay. The
-- schema-contract manifest gains the two indexes and migration_max 205 ->
-- 206.
-- Idempotent, forward-only. Registration by the runner (store.RunMigrations).
-- =============================================================================

SET LOCAL lock_timeout = '3s';

DO $do$
DECLARE
    -- The threshold of migration 195 (docs/operations.md, "Migration 195").
    inline_rows CONSTANT BIGINT := 500000;
    -- The two indexes, each as PostgreSQL deparses it and as this file builds
    -- it; the same position in both lists.
    c_defs      CONSTANT TEXT[] := ARRAY[
        'CREATE INDEX idx_blocks_scope_sensitivity_updated ON public.context_blocks USING btree (scope, sensitivity, updated_at DESC, id DESC) WHERE ((NOT is_archived) AND (sensitivity <> ''credentials''::text))',
        'CREATE INDEX idx_blocks_scope_category_sensitivity_updated ON public.context_blocks USING btree (scope, category, sensitivity, updated_at DESC, id DESC) WHERE ((NOT is_archived) AND (sensitivity <> ''credentials''::text))'];
    c_builds    CONSTANT TEXT[] := ARRAY[
        'CREATE INDEX idx_blocks_scope_sensitivity_updated ON context_blocks (scope, sensitivity, updated_at DESC, id DESC) WHERE NOT is_archived AND sensitivity <> ''credentials''',
        'CREATE INDEX idx_blocks_scope_category_sensitivity_updated ON context_blocks (scope, category, sensitivity, updated_at DESC, id DESC) WHERE NOT is_archived AND sensitivity <> ''credentials'''];
    c_names     CONSTANT TEXT[] := ARRAY['idx_blocks_scope_sensitivity_updated', 'idx_blocks_scope_category_sensitivity_updated'];
    v_missing   INT[] := '{}';
    v_kind      TEXT;
    v_def       TEXT;
    v_valid     BOOLEAN;
    v_rows      BIGINT;
    i           INT;
BEGIN
    FOR i IN 1 .. array_length(c_names, 1) LOOP
        -- Whatever relation holds the name: CREATE INDEX could not pass a
        -- view, a table or a sequence of this name either.
        SELECT c.relkind::text, pg_get_indexdef(ix.indexrelid), ix.indisvalid INTO v_kind, v_def, v_valid
          FROM pg_class c
          JOIN pg_namespace n ON n.oid = c.relnamespace
          LEFT JOIN pg_index ix ON ix.indexrelid = c.oid
         WHERE n.nspname = 'public' AND c.relname = c_names[i];

        IF NOT FOUND THEN
            v_missing := v_missing || i;
        -- The definition as PostgreSQL deparses it, so a same-named index on
        -- another table, key or predicate is not adopted.
        ELSIF NOT (v_kind = 'i' AND v_valid AND v_def = c_defs[i]) THEN
            RAISE WARNING '% exists but is not the index of migration 206 (valid=%): %. Nothing built or dropped; until it is replaced the browse under a sensitivity ceiling below credentials that reads it sends its statement before 206, at its cost before 206. Runbook in the header of 206_blocks_scope_sensitivity_index.sql; the schema-contract manifest stays red until then.',
                c_names[i], COALESCE(v_valid, false), COALESCE(v_def, format('a relation of relkind %s, not an index', v_kind));
        END IF;
    END LOOP;

    IF cardinality(v_missing) = 0 THEN
        RETURN;
    END IF;

    v_rows := ctx_migration_rows('public.context_blocks', inline_rows);
    IF v_rows >= inline_rows THEN
        FOREACH i IN ARRAY v_missing LOOP
            RAISE WARNING '% is missing at % rows: build it out of band (CREATE INDEX CONCURRENTLY, runbook in the header of 206_blocks_scope_sensitivity_index.sql). Until then the browse under a sensitivity ceiling below credentials that reads it sends its statement before 206, at its cost before 206; the schema-contract manifest stays red.',
                c_names[i], v_rows;
        END LOOP;
        RETURN;
    END IF;

    FOREACH i IN ARRAY v_missing LOOP
        EXECUTE c_builds[i];
    END LOOP;
END
$do$;

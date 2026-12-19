-- =============================================================================
-- 206_blocks_scope_sensitivity_index.sql — a browse under a sensitivity
-- ceiling reads its page from an index per scope and level (PR #744)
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
-- This migration adds:
--
--   idx_blocks_scope_sensitivity_updated
--       ON context_blocks (scope, sensitivity, updated_at DESC, id DESC)
--       WHERE NOT is_archived AND sensitivity <> 'credentials'
--
-- and a browse under a ceiling below `credentials` reads one ordered range
-- per admitted scope and admitted level (store/blocks_list.go, ceilingWalk
-- and ceilingBrowseSQL): a LATERAL arm per (scope, level), each from the
-- cursor on with the page's LIMIT, and the sort of the arms' rows for the
-- LIMIT above them. The same rows in the same order as the statement before
-- (TestCeilingWalkSameRowsAsTheFlatStatement). In the review's measurement of
-- this shape on the full key (without the predicate on the level): 12-68
-- buffers per page in every case above, first page or deep. A page reads one
-- descent and up to LIMIT rows per arm, (admitted scopes x admitted levels)
-- arms: a key of 500 read scopes under `personal` 1 500 descents and up to
-- 1 500 x LIMIT rows, whatever the scopes hold (computed, not measured).
-- The type exclusion (types_exclude) stays in the arms as a filter, as in
-- the walk of 195: the LIMIT bounds the rows an arm returns, and an arm whose
-- range holds mostly excluded types reads past them.
--
-- WHY THE PREDICATE ON THE LEVEL. Under a `credentials` ceiling every level
-- is admitted, so that browse is the walk of migration 195 over the admitted
-- scopes and needs no index of its own. Below `credentials` no arm reads a
-- `credentials` row. `credentials` is the column's default, the level of
-- every block nothing has classified lower: the index holds no entry for
-- such a block and no write of one touches it. Each arm states
-- `sensitivity <> 'credentials'` as constant text beside its level, so the
-- planner can prove the index holds the arm's rows.
--
-- What keeps the statement before: a full-text query, tags, tags_all, a type
-- list and the cluster facet (as without a ceiling), a category below
-- `credentials` (the index has no category column), and every browse while
-- the index does not stand (below). That statement is planned with its
-- parameters on every execution.
--
-- HOT. scope, sensitivity, updated_at, id and is_archived are named by other
-- indexes of context_blocks already (idx_blocks_sensitivity names the
-- sensitivity, idx_blocks_scope_updated the rest), so no update that was HOT
-- stops being HOT (TestCeilingIndexTakesNoUpdateOffHOT). The index names no
-- embedding column: it is not in the attnum class of the re-embed cutover.
-- Write cost: one entry per insert of a block below `credentials`, and one
-- per update of such a block that writes updated_at, sensitivity, scope or
-- is_archived, as for the indexes of 195. Size: the review measured 59 MB at
-- 1 000 000 rows for the key without the predicate on the level; with it the
-- index holds the blocks below `credentials` only.
--
-- WITHOUT THE INDEX the arms would read their scope through another index
-- and sort it. So the browse reads the catalog (store.listIndexReadySQL:
-- valid, ready, exactly the definition below; a process keeps its reading
-- for a minute) and sends the statement before while the index does not
-- stand.
--
-- INDEX BUILD AND ITS RUNBOOK (docs/development.md, "A migration with a row
-- threshold"; the rule of migration 195). The runner runs each file in ONE
-- transaction (store/migrations.go), where CONCURRENTLY is impossible.
-- CREATE INDEX takes SHARE on context_blocks until the file commits: readers
-- go on, every INSERT, UPDATE and DELETE waits; the build reads the whole
-- heap.
--   * A valid index of the name with exactly its definition, as PostgreSQL
--     deparses it:
--       CREATE INDEX idx_blocks_scope_sensitivity_updated ON public.context_blocks USING btree (scope, sensitivity, updated_at DESC, id DESC) WHERE ((NOT is_archived) AND (sensitivity <> 'credentials'::text))
--     is kept.
--   * Below 500 000 rows (ctx_migration_rows, migration 191): built inline.
--     The threshold is the one of migration 195, whose two builds of this
--     size were measured there (0.61-0.86 s at 250 000 rows, 1.29-1.83 s at
--     500 000, the writer's longest wait the same); this file builds one
--     index, over a part of the rows.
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
--          AND c.relname = 'idx_blocks_scope_sensitivity_updated';
--
--     No row: build it. An index, valid, of the definition above: keep it.
--     That definition with indisvalid false (an aborted build): DROP INDEX
--     CONCURRENTLY idx_blocks_scope_sensitivity_updated; then build it.
--     Anything else (another definition, a view, a table, a sequence: not
--     ctx's to drop): rename it, then build it. The build:
--
--       CREATE INDEX CONCURRENTLY idx_blocks_scope_sensitivity_updated
--           ON context_blocks (scope, sensitivity, updated_at DESC, id DESC)
--           WHERE NOT is_archived AND sensitivity <> 'credentials';
--
--     No IF NOT EXISTS: it would pass over an INVALID index or a foreign
--     object of the name. Until the index stands with its definition a
--     browse under a ceiling below `credentials` sends the statement before,
--     at its cost, and the schema-contract manifest stays red.
--
-- Rows, not the heap: the threshold counts live rows, the build reads every
-- heap page (migration 195 has the note on a heap far larger than its rows).
--
-- `SET LOCAL lock_timeout = '3s'` (house pattern) bounds the acquisition of
-- the SHARE lock, not the build: a transaction that holds a write on
-- context_blocks longer fails the migration with lock_not_available (55P03),
-- the file rolls back with nothing changed and the boot fails loudly; the
-- next boot tries again.
--
-- OLDER BINARY. A binary before this file does not know the `sensitivity`
-- field of /api/search and ignores it (docs/api.md); it reads no statement
-- of this index and pays its writes. Its migration runner leaves version 206
-- alone; its schema-contract check finds _migrations:206 without an embedded
-- file and an index it does not know, as described for migration 195.
--
-- WAY BACK, two different things (docs/operations.md, "Migration 206"):
--   * Removing the index while this release keeps running: only when the
--     check above shows an index of this definition (any validity) — DROP
--     INDEX CONCURRENTLY idx_blocks_scope_sensitivity_updated; and keep the
--     row in _migrations. Without the row the next start of a binary that
--     embeds this file runs it again and, below the threshold, builds the
--     index again. A browse under a ceiling sends the statement before from
--     its next reading of the catalog on (within a minute).
--   * Going back to a binary before 206: stop every instance that embeds
--     this file, drop the index as above when it is this file's, then DELETE
--     FROM _migrations WHERE version = 206, and start the older binary.
--
-- SCHEMA CONTRACT IN MODE ENFORCE. Above the threshold the file records 206
-- without the index, and the manifest of this release requires it: in mode
-- enforce the binary refuses to start until the index stands. Build it by
-- the runbook before the upgrade, or start in mode warn until it is built.
--
-- Index change only, no table or column: the test.sh T07 counts stay. The
-- schema-contract manifest gains the index and migration_max 205 -> 206.
-- Idempotent, forward-only. Registration by the runner (store.RunMigrations).
-- =============================================================================

SET LOCAL lock_timeout = '3s';

DO $do$
DECLARE
    -- The threshold of migration 195 (docs/operations.md, "Migration 195").
    inline_rows CONSTANT BIGINT := 500000;
    c_name      CONSTANT TEXT := 'idx_blocks_scope_sensitivity_updated';
    -- The index as PostgreSQL deparses it and as this file builds it.
    c_def       CONSTANT TEXT := 'CREATE INDEX idx_blocks_scope_sensitivity_updated ON public.context_blocks USING btree (scope, sensitivity, updated_at DESC, id DESC) WHERE ((NOT is_archived) AND (sensitivity <> ''credentials''::text))';
    c_build     CONSTANT TEXT := 'CREATE INDEX idx_blocks_scope_sensitivity_updated ON context_blocks (scope, sensitivity, updated_at DESC, id DESC) WHERE NOT is_archived AND sensitivity <> ''credentials''';
    v_kind      TEXT;
    v_def       TEXT;
    v_valid     BOOLEAN;
    v_rows      BIGINT;
BEGIN
    -- Whatever relation holds the name: CREATE INDEX could not pass a view,
    -- a table or a sequence of this name either.
    SELECT c.relkind::text, pg_get_indexdef(ix.indexrelid), ix.indisvalid INTO v_kind, v_def, v_valid
      FROM pg_class c
      JOIN pg_namespace n ON n.oid = c.relnamespace
      LEFT JOIN pg_index ix ON ix.indexrelid = c.oid
     WHERE n.nspname = 'public' AND c.relname = c_name;

    IF FOUND THEN
        -- The definition as PostgreSQL deparses it, so a same-named index on
        -- another table, key or predicate is not adopted.
        IF NOT (v_kind = 'i' AND v_valid AND v_def = c_def) THEN
            RAISE WARNING '% exists but is not the index of migration 206 (valid=%): %. Nothing built or dropped; until it is replaced a browse under a sensitivity ceiling below credentials sends its statement before 206, at its cost before 206. Runbook in the header of 206_blocks_scope_sensitivity_index.sql; the schema-contract manifest stays red until then.',
                c_name, COALESCE(v_valid, false), COALESCE(v_def, format('a relation of relkind %s, not an index', v_kind));
        END IF;
        RETURN;
    END IF;

    v_rows := ctx_migration_rows('public.context_blocks', inline_rows);
    IF v_rows >= inline_rows THEN
        RAISE WARNING '% is missing at % rows: build it out of band (CREATE INDEX CONCURRENTLY, runbook in the header of 206_blocks_scope_sensitivity_index.sql). Until then a browse under a sensitivity ceiling below credentials sends its statement before 206, at its cost before 206; the schema-contract manifest stays red.',
            c_name, v_rows;
        RETURN;
    END IF;

    EXECUTE c_build;
END
$do$;

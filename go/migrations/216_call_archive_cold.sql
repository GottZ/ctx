-- =============================================================================
-- 216_call_archive_cold.sql — the catalog of the call archive's files, and the
-- erasure orders that name the files a deletion has to reach (issue #698)
-- Part of ctx by GottZ (https://github.com/GottZ/ctx)
-- =============================================================================
-- What. Five new tables, all empty. A later release writes a day of
-- context_call_archive to a file and drops the day (docs/ctxarc-format.md).
-- From this one on the database knows such files, and every hard deletion of
-- archive rows leaves an order that names each file that may hold those rows.
-- The tables come first, so that no file ever exists that a deletion does not
-- name.
--
--   context_call_archive_cold             the catalog, one row per file: its
--                                         range, its state and its index
--   context_call_archive_stores           the places files are kept in
--   context_call_archive_copies           each generation of a file in each
--                                         place
--   context_call_archive_erasures         the erasure orders
--   context_call_archive_erasure_targets  order by file: open until the file
--                                         no longer holds the rows
--
-- And one function, ctx_call_archive_files_of: the files with one of a list of
-- blocks.
--
-- None of them holds content of a call: ids, scope names, times, counts and
-- checksums. They are ordinary tables, so a dump carries them (backup.sh leaves
-- out only the rows of context_call_archive).
--
-- THE CATALOG. state says where the rows of the range are:
--   packing  no generation is published yet; attempt names the run that writes
--   packed   the file is checked and the rows are in the table too
--   cold     the rows are in the file alone
--   empty    erasure orders took every row; the file is gone, the row stays
--   expired  the file was deleted for its age; the row stays
-- Packing or rewriting a published file again leaves state alone and sets
-- attempt, so a deletion meanwhile still names the file. generation counts the
-- published forms of a file from 1, as the file's header does. The columns from
-- format_version on are the index of the file (ctx-callarchive index): the maps
-- hold a number of rows per key, scopes one map more, by the owner the scope had
-- when the file was written ("" for none). What rows do not say is counted in
-- rows_without_*, never left out: such a file cannot be ruled out. block_ids is
-- the sorted list of every block a row shows, STORAGE EXTERNAL because random
-- ids do not compress and are read whole, with a GIN index without a pending
-- list, since a list is read by every search and a file is entered once a day.
--
-- THE ORDERS. covers says which rows an order takes, in the words of the
-- deletion that wrote it (internal/store/call_archive_erasure.go):
--   blocks                 every row that shows one of block_ids
--   scopes                 every row that names one of scopes, created_at up
--                          to as_of
--   scopes_without_blocks  every row that names one of scopes and shows no
--                          block, of a call that began up to as_of
-- A scope name can pass from one tenant to the next. An order with a tenant_id
-- over scopes therefore takes only rows whose scope belonged to that tenant, or to
-- nobody, when their file was written (the owners in the maps under scopes, and
-- scope_tenants of a row in the file); one without takes the names, whoever owned
-- them. as_of alone does not keep the next owner out: a row carries the start of
-- its call, and can name a scope its tenant got while the call ran.
-- deletion_id is one purge, one clear or one tenant delete, which writes
-- several orders. completed_at is NULL while the deletion runs, and stays NULL
-- when it stopped part-way. Orders are the record of what was deleted, so
-- nothing removes one, applied or not. No foreign key leads out of these five
-- tables: tenants, keys and blocks go, the record stays.
--
-- LOCKS AND DURATION. CREATE TABLE and CREATE INDEX on new, empty tables, with
-- foreign keys among themselves only: no table that existed before is read or
-- locked, context_call_archive and its chunks included, so the size of the
-- archive does not matter. SET LOCAL lock_timeout is the house pattern, a guard
-- against a wait nobody expects here.
--
-- OLDER BINARY. It does not know the tables and writes no orders. While no file
-- exists nothing is missed. Once files exist, delete nothing with it
-- (docs/operations.md, "Migration 216").
--
-- WAY BACK: docs/operations.md, "Migration 216".
--
-- Idempotent: IF NOT EXISTS. Registration by the runner (store.RunMigrations).
-- =============================================================================

SET LOCAL lock_timeout = '3s';

CREATE TABLE IF NOT EXISTS context_call_archive_cold (
    -- The id in the header of the file.
    id                       UUID        PRIMARY KEY,
    range_start              TIMESTAMPTZ NOT NULL,
    range_end                TIMESTAMPTZ NOT NULL,
    -- 2 and on: rows of the range that came after the file before.
    part                     INTEGER     NOT NULL DEFAULT 1 CHECK (part >= 1),
    state                    TEXT        NOT NULL CHECK (state IN ('packing', 'packed', 'cold', 'empty', 'expired')),
    generation               INTEGER     NOT NULL DEFAULT 0 CHECK (generation >= 0),
    -- The run that writes the next generation, while there is one.
    attempt                  UUID,
    created_at               TIMESTAMPTZ NOT NULL DEFAULT now(),
    packed_at                TIMESTAMPTZ,
    cold_at                  TIMESTAMPTZ,
    ended_at                 TIMESTAMPTZ,

    format_version           INTEGER,
    ctx_version              TEXT,
    migration                INTEGER,
    file_sha256              BYTEA       CHECK (octet_length(file_sha256) = 32),
    file_bytes               BIGINT,
    plain_bytes              BIGINT,
    rows                     BIGINT,
    first_row                TIMESTAMPTZ,
    last_row                 TIMESTAMPTZ,
    scopes                   JSONB,
    tenants                  JSONB,
    pipelines                JSONB,
    sensitivities            JSONB,
    api_keys                 JSONB,
    consumers                JSONB,
    block_ids                UUID[]      STORAGE EXTERNAL,
    rows_without_scope       BIGINT,
    rows_without_tenant      BIGINT,
    rows_without_pipeline    BIGINT,
    rows_without_sensitivity BIGINT,
    rows_without_block_ids   BIGINT,
    -- Who made the call is not known; the next one: known to be nobody with a
    -- key or a consumer.
    rows_without_log         BIGINT,
    rows_without_caller      BIGINT,

    CONSTRAINT call_archive_cold_range CHECK (range_start < range_end),
    CONSTRAINT call_archive_cold_range_part UNIQUE (range_start, range_end, part),
    CONSTRAINT call_archive_cold_packing CHECK ((state = 'packing') = (generation = 0)),
    -- A published file has a whole index: a count nobody took would read as
    -- "rules the file out".
    CONSTRAINT call_archive_cold_index CHECK (state = 'packing' OR num_nulls(
        packed_at, format_version, file_sha256, file_bytes, plain_bytes, rows,
        scopes, tenants, pipelines, sensitivities, api_keys, consumers, block_ids,
        rows_without_scope, rows_without_tenant, rows_without_pipeline, rows_without_sensitivity,
        rows_without_block_ids, rows_without_log, rows_without_caller) = 0)
);

CREATE INDEX IF NOT EXISTS idx_call_archive_cold_block_ids
    ON context_call_archive_cold USING gin (block_ids) WITH (fastupdate = off);

-- The files whose index lists one of p_blocks. The planner takes a file's list
-- for a few bytes of its row and scans the catalog, or walks its primary key,
-- which reads every list whole. Beside a year of files at 100 000 ids each that is
-- 2.4 s for 2 000 blocks, and 0.2 s for each block that no file has; the GIN index
-- takes 26 ms and up to 61 ms for 2 000. So nothing but a bitmap is allowed to this one
-- statement. The index compares every two of the ids it is asked for at once
-- (10 000: 0.39 s, 50 000: 8.3 s), so a list goes in parts of 2 000, a deletion's
-- batch (0.14 s, 0.66 s). TestErasureOrderCost.
CREATE OR REPLACE FUNCTION ctx_call_archive_files_of(p_blocks UUID[])
RETURNS SETOF UUID
LANGUAGE sql STABLE PARALLEL SAFE
SET enable_seqscan = off
SET enable_indexscan = off
SET enable_indexonlyscan = off
AS $fn$
    SELECT DISTINCT c.id
      FROM (SELECT array_agg(n.id) AS ids
              FROM (SELECT u.id, (row_number() OVER () - 1) / 2000 AS part FROM unnest(p_blocks) AS u(id)) n
             GROUP BY n.part) b
      JOIN context_call_archive_cold c ON c.block_ids && b.ids
$fn$;

CREATE TABLE IF NOT EXISTS context_call_archive_stores (
    -- The id in the marker file of the place.
    id         UUID        PRIMARY KEY,
    -- Where an operator finds it: the directory it was registered with.
    place      TEXT        NOT NULL,
    note       TEXT,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    retired_at TIMESTAMPTZ
);

CREATE TABLE IF NOT EXISTS context_call_archive_copies (
    archive_id  UUID        NOT NULL REFERENCES context_call_archive_cold (id),
    generation  INTEGER     NOT NULL CHECK (generation >= 1),
    store_id    UUID        NOT NULL REFERENCES context_call_archive_stores (id),
    file_name   TEXT        NOT NULL,
    file_bytes  BIGINT      NOT NULL,
    file_sha256 BYTEA       NOT NULL CHECK (octet_length(file_sha256) = 32),
    -- present: readable at its place. offline: somewhere ctx cannot read it, an
    -- operator said so (note). damaged, missing: found so by a check. replaced:
    -- a later generation is published, the file is still to go. removed: gone.
    state       TEXT        NOT NULL CHECK (state IN ('present', 'offline', 'damaged', 'missing', 'replaced', 'removed')),
    note        TEXT,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    -- The last time the whole file was read and its checksum compared.
    checked_at  TIMESTAMPTZ,
    removed_at  TIMESTAMPTZ,
    PRIMARY KEY (archive_id, generation, store_id)
);

CREATE TABLE IF NOT EXISTS context_call_archive_erasures (
    id           UUID        PRIMARY KEY DEFAULT uuidv7(),
    deletion_id  UUID        NOT NULL,
    reason       TEXT        NOT NULL CHECK (reason IN ('purge', 'clear', 'tenant_delete')),
    covers       TEXT        NOT NULL CHECK (covers IN ('blocks', 'scopes', 'scopes_without_blocks')),
    block_ids    UUID[]      STORAGE EXTERNAL,
    scopes       TEXT[],
    as_of        TIMESTAMPTZ NOT NULL,
    -- The tenant whose data goes; NULL: a scope nobody owned, or one that a
    -- server admin named, whoever owned it.
    tenant_id    UUID,
    -- Who asked for the deletion, and in which request.
    actor_key_id UUID,
    request_id   TEXT,
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    completed_at TIMESTAMPTZ,
    CONSTRAINT call_archive_erasures_covers CHECK (
        CASE covers WHEN 'blocks' THEN scopes IS NULL AND cardinality(block_ids) > 0
                    ELSE block_ids IS NULL AND cardinality(scopes) > 0 END)
);

CREATE INDEX IF NOT EXISTS idx_call_archive_erasures_deletion
    ON context_call_archive_erasures (deletion_id);
CREATE INDEX IF NOT EXISTS idx_call_archive_erasures_open
    ON context_call_archive_erasures (created_at) WHERE completed_at IS NULL;

CREATE TABLE IF NOT EXISTS context_call_archive_erasure_targets (
    erasure_id         UUID        NOT NULL REFERENCES context_call_archive_erasures (id),
    archive_id         UUID        NOT NULL REFERENCES context_call_archive_cold (id),
    created_at         TIMESTAMPTZ NOT NULL DEFAULT now(),
    -- Set together, once the file no longer holds a row the order takes: from
    -- this generation on, after rows_removed rows went.
    applied_at         TIMESTAMPTZ,
    applied_generation INTEGER,
    rows_removed       BIGINT,
    PRIMARY KEY (erasure_id, archive_id),
    CONSTRAINT call_archive_erasure_targets_applied CHECK (num_nulls(applied_at, applied_generation, rows_removed) IN (0, 3))
);

CREATE INDEX IF NOT EXISTS idx_call_archive_erasure_targets_open
    ON context_call_archive_erasure_targets (archive_id) WHERE applied_at IS NULL;

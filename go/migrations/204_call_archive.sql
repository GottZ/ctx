-- =============================================================================
-- 204_call_archive.sql — context_call_archive: the call archive, one row per
-- physical attempt of a recorded model call (issue #677, part of #676)
-- Part of ctx by GottZ (https://github.com/GottZ/ctx)
-- =============================================================================
-- What. ctxd records the wire of a model call — the request body it sent and
-- the response bytes it read — together with what is needed to use the call
-- again and does not stand on the wire: the prompt builder's inputs, the
-- decode options of the attempt, the nonces of the build, the scopes whose
-- content the prompt shows, and a call_id that the call's context_llm_log
-- row carries in metadata.call_id. The writer is asynchronous and never fails
-- or delays the call (internal/callarchive/record); nothing is recorded until
-- a server-admin turns archive.record on and lists a tenant in
-- archive.tenants (docs/operations.md, "The call archive").
-- Nothing is blanked: the bodies, the path, the response headers and the
-- inputs are stored byte for byte as they were sent and read — a full,
-- unchanged record is what a replay in tests and an audit obligation need.
-- A secret in them (a backend that echoes its key, a block with access data
-- recorded at archive.max_sensitivity = credentials) is in the row and in
-- every export of it; the rows stay out of backup.sh's dumps (below).
--
-- (1) The table. A hypertable with daily chunks: the retention
--     (archive.retention_days) drops whole chunks (drop_chunks), never an
--     UPDATE or a DELETE of old rows. Columns, in groups:
--       identity    id (uuid v7), created_at, kind ('wire' now; 'inbound'
--                   is reserved for a later wave), run_id and call_seq
--                   (reserved for the run id of a later wave), call_id,
--                   group_id, attempt (the chain index), retry (the second
--                   try of httpx.DoRetryOnce after a transport error)
--       call        pipeline, prompt_id, prompt_version, prompt_variant,
--                   wire, path, backend_name, model, scopes, sensitivity,
--                   block_ids (every block whose text or title the prompt
--                   shows: a hard delete of one of them takes the row),
--                   ctx_version, client_request_id (reserved)
--       request     request_key (sha256 over wire, path and the messages
--                   with the call's own nonces replaced by the null nonce),
--                   request_z (the body, zstd), request_bytes (its size)
--       response    status (NULL: no answer — a transport error or a
--                   cancel, see error_class), response_z (the bytes the
--                   caller read, zstd), response_bytes, response_complete
--                   (the caller read the whole body and the copy is whole),
--                   headers (every response header as it came: canonical
--                   name -> all its values in their order), error_class,
--                   duration_ms
--       reuse       decode (the decode options of the attempt), inputs_z
--                   (the builder inputs, JSON, zstd), nonces, trace
--                   (reserved), codec ('zstd')
--       accounting  stored_bytes: the bytes of the three compressed
--                   columns, what the budget (archive.max_bytes) counts.
--     No tenant column (model C: the scope is the discriminator), and no
--     foreign key: a row outlives nothing it names — a tenant's delete
--     drains the rows whose scopes it owned (store.PruneTenant), every hard
--     block delete (a scope purge, a tenant delete) the rows that show a
--     block it deleted, in its own transaction and whatever scope the row
--     names, and the writer writes a row only while every scope of it
--     belongs to an active tenant that has recording on, under that
--     tenant's run gate, and while every block of block_ids still exists
--     (a key-share lock on them, which a block's delete waits for).
-- (2) Indexes: the time index create_hypertable makes (created_at DESC:
--     the janitor's oldest row and the export's window), the scopes (GIN:
--     the prune's "scopes && the tenant's scopes"), the block ids (GIN: a
--     hard block delete takes every row that shows the block, "block_ids &&
--     the deleted ids", whatever scope the row names), the call id, and the
--     pipeline with the time (the export's filter).
--
-- Not in the backups: backup.sh leaves the data of this table's chunks out
-- of the context_store dump (pg_dump --exclude-table-data on the
-- hypertable's chunk pattern); a dump holds the table's definition and no
-- row of it.
--
-- Cost and locks. CREATE TABLE, create_hypertable and the indexes on a new,
-- empty table take catalog locks on nothing that exists; no other table is
-- touched. Measured in docs/operations.md ("Migration 204"). An older binary
-- on the migrated schema does not know the table and never writes or reads
-- it; its schema-contract check reports the unknown migration and table
-- (mode warn starts, enforce refuses).
--
-- Way back (docs/operations.md, "Migration 204"): stop every instance of a
-- release that embeds this file, then DROP TABLE context_call_archive; and
-- DELETE FROM _migrations WHERE version = 204;
-- TestMigration204WayBack runs exactly these and compares the catalog with
-- 203's.
-- =============================================================================

SET LOCAL lock_timeout = '3s';

CREATE TABLE IF NOT EXISTS context_call_archive (
    id                UUID        NOT NULL DEFAULT uuidv7(),
    created_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
    kind              TEXT        NOT NULL DEFAULT 'wire' CHECK (kind IN ('wire', 'inbound')),
    run_id            UUID,
    call_seq          INTEGER,
    call_id           UUID,
    group_id          UUID,
    attempt           SMALLINT,
    retry             BOOLEAN     NOT NULL DEFAULT false,
    pipeline          TEXT        NOT NULL,
    prompt_id         TEXT,
    prompt_version    TEXT,
    prompt_variant    TEXT,
    wire              TEXT,
    path              TEXT,
    backend_name      TEXT,
    model             TEXT,
    scopes            TEXT[]      NOT NULL CHECK (cardinality(scopes) > 0),
    block_ids         UUID[],
    sensitivity       TEXT,
    request_key       BYTEA,
    request_z         BYTEA,
    request_bytes     INTEGER,
    status            SMALLINT,
    response_z        BYTEA,
    response_bytes    INTEGER,
    response_complete BOOLEAN     NOT NULL DEFAULT false,
    headers           JSONB,
    error_class       TEXT,
    duration_ms       INTEGER,
    decode            JSONB,
    inputs_z          BYTEA,
    nonces            TEXT[],
    ctx_version       TEXT,
    codec             TEXT        NOT NULL DEFAULT 'zstd',
    trace             JSONB,
    client_request_id TEXT,
    stored_bytes      INTEGER     NOT NULL DEFAULT 0 CHECK (stored_bytes >= 0),
    PRIMARY KEY (id, created_at)
);

SELECT create_hypertable(
    'context_call_archive',
    'created_at',
    chunk_time_interval => interval '1 day',
    if_not_exists => true
);

CREATE INDEX IF NOT EXISTS idx_call_archive_scopes
    ON context_call_archive USING gin (scopes);
CREATE INDEX IF NOT EXISTS idx_call_archive_block_ids
    ON context_call_archive USING gin (block_ids);
CREATE INDEX IF NOT EXISTS idx_call_archive_call
    ON context_call_archive (call_id);
CREATE INDEX IF NOT EXISTS idx_call_archive_pipeline
    ON context_call_archive (pipeline, created_at DESC);

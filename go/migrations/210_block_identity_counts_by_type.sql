-- =============================================================================
-- 210_block_identity_counts_by_type.sql — the identity of a block is compared
-- by bytes and serves the topic map, the block counts know the type, a write
-- says whether a topic map could change, and what four readers were missing
-- (issues #525, #536, #452, #619, #569)
-- Part of ctx by GottZ (https://github.com/GottZ/ctx)
-- =============================================================================
-- (1) THREE INDEXES
--
--   uq_blocks_identity
--       ON context_blocks (scope, category COLLATE "C", title COLLATE "C")
--       INCLUDE (type_name, id) WHERE NOT is_archived                   UNIQUE
--   idx_embedding_stale_type_scope
--       ON context_blocks (type_name, scope, id)
--       WHERE embedding_stale AND NOT is_archived
--   idx_blobs_scope_updated
--       ON context_blobs (scope, updated_at DESC, id DESC)
--
-- uq_blocks_identity takes the place of uq_context_category_title_scope
-- (category, title, scope), the conflict target of a store. Three things are
-- different about it:
--   * It compares category and title by their bytes. A cluster of a glibc
--     locale (en_US.utf8) compared them through strcoll, which costs
--     milliseconds a pair for emoji and CJK extension characters: 40 titles of
--     70 characters of CJK Extension B took 5.0 s to store and 1.8 s to
--     analyse, 42 ms and 4 ms at 210 (production image). Unique stays what it
--     was: under a deterministic collation equal means equal bytes. The
--     statements that look a block up by its identity say COLLATE "C"
--     (store.LiveIdentitySQL); ON CONFLICT (category, title, scope) names no
--     collation and takes the index as it is.
--   * The lookup before a store is served by it alone. A plain title = $n was
--     served from the trigram index of the title, whose scan grows with the
--     corpus (1 503 buffers at 400 000 blocks; now one descent).
--   * The scope comes first and type and id ride along, so the titles of one
--     category of one scope are one range in the order the topic map lists
--     them, and the index answers alone. The map needs no index of its own
--     (126 bytes a row), and list-meta reads a page per read scope. A block
--     costs about 26 bytes more in it than in the index before.
-- idx_embedding_stale_type_scope is the twin of 193's index for blocks marked
-- stale: the embed_excluded reconcile read every stale block of a scope for those
-- of one type. It holds stale blocks only. idx_blobs_scope_updated is the order
-- of the two blob lists, which read and sorted every blob of their scopes.
--
-- THIS FILE BUILDS THEM, whatever the size: the time is linear in the rows and
-- short (below), so there is no size from which on it goes another way. An index
-- that stands with exactly its definition is kept. The identity is not built
-- CONCURRENTLY, by nobody: PostgreSQL maintains a unique index from the middle of
-- such a build on, but takes it for an ON CONFLICT target only once it is
-- valid, and of two first stores of one identity in between one fails with
-- 23505. The same holds for a DROP INDEX CONCURRENTLY of the old one.
--
-- (2) NO STATISTICS OF THE TITLE. ANALYZE, an autovacuum's too, sorts its sample
-- of the titles in the database's collation. No plan of ctx needs the histogram:
-- a title is looked up by the unique identity, or titles are ordered by their
-- trigram distance; no statement asks for a range or a pattern of them.
--
-- (3) THE BLOCK COUNTS KNOW THE TYPE. type_name joins the key of
-- context_block_counts and context_block_count_deltas (migration 170) and the
-- three triggers that write them. The topic map reads from the counts how many
-- blocks of its types a category holds, and with the index above no longer the
-- whole window; a query reads from them whether its scopes hold a block of an
-- aggregating type. The counters are counted anew: under the lock below no write
-- can fall between the count and the triggers.
--
-- (4) THE NOTIFICATION SAYS "map". notify_block_write() adds a boolean: the
-- write is an insert, or it gave title, category, scope, type or the archived
-- flag another value. The background digest counts no other write: a stamp of
-- the dream or an embedding put its debounce off again and again, and its first
-- pause started a run although no line of a map had changed. A delete notifies
-- as well now, once per statement and from the trigger that counts it: a deleted
-- block is a line less in the maps, and nothing said so before.
--
-- (5) context_embed_failures.releases counts a tenant's releases of a parked
-- block. The hold of a repeat was read off the failures, so a block that had
-- failed before it was parked was held at its first release.
--
-- (6) graph_cluster_topic.label_title_blocks and label_title_hash say what a
-- topic's name was read off. A core block that is renamed makes the name stale,
-- though the core is the same set of blocks. NULL for the names that stand: they
-- stay until their core or a later name changes.
--
-- WHAT IS DROPPED AFTER THE FILE, by the runner or, where a reader is in the way,
-- by the daemon it starts (internal/store/schema_indexes.go):
-- uq_context_category_title_scope, once uq_blocks_identity stands, and
-- idx_blocks_dream_keywords_pending (issue #619), which no statement reads and
-- which took every write of dream_keywords out of HOT. A DROP INDEX takes ACCESS
-- EXCLUSIVE; asked for here, on top of the lock this file holds, it could meet a
-- transaction that has read the table and waits to write it (40P01).
--
-- LOCKS AND DURATION. context_blocks in SHARE ROW EXCLUSIVE from the first
-- statement to the commit: readers go on, writers wait. Then, for the last
-- statements, ACCESS EXCLUSIVE on the two counter tables (their count is taken
-- before, into a temporary table), context_embed_failures and
-- graph_cluster_topic; none is read or rewritten under it. Measured on the
-- production image (TestMigration210LockWindow; 1.5 KB of heap a row, 50
-- scopes): the longest wait of a writer beside the whole start, and of a reader.
--
--     rows         writer      reader
--        12 600     81 ms      11 ms
--       100 000    290 ms      11 ms
--     1 000 000    4.7 s       20 ms
--
-- The time is linear in the rows. `SET LOCAL lock_timeout = '3s'` (house pattern)
-- bounds each wait for a lock: behind a transaction that has written
-- context_blocks, or only read one of the four tables that get a column or
-- another key (a dump reads them all), the file fails with 55P03 after 3 s,
-- rolls back with nothing changed, and the next start tries again.
--
-- An index of one of the three names with another definition is left alone with a
-- WARNING; the old identity then stays, and the schema-contract manifest is red
-- until it is renamed. The next start builds the other two again; the identity
-- is built by hand, beside no writer:
--     CREATE UNIQUE INDEX uq_blocks_identity ON context_blocks
--         (scope, category COLLATE "C", title COLLATE "C") INCLUDE (type_name, id)
--         WHERE NOT is_archived;
--
-- OLDER BINARY. Beside this schema it stores, reads and counts as before, with
-- these exceptions: its fold of the counters names the key of 170 and fails until
-- an instance of this release folds, or the way back is taken (the counts stay
-- right, the deltas grow), and so does its correction of a drift. It knows the
-- identity's index by its old name, so an update onto a taken identity answers a
-- server error instead of a 409. Its lookup of a block by its identity is served
-- by the trigram index of the title or by the scope's range.
--
-- WAY BACK: docs/operations.md, "Migration 210".
--
-- Two indexes more and two fewer on context_blocks, one more on context_blobs;
-- five columns, no table. Idempotent, forward-only. Registration by the runner
-- (store.RunMigrations).
-- =============================================================================

SET LOCAL lock_timeout = '3s';

LOCK TABLE context_blocks IN SHARE ROW EXCLUSIVE MODE;

-- (1) The indexes.
DO $do$
DECLARE
    c_names  CONSTANT TEXT[] := ARRAY['uq_blocks_identity', 'idx_embedding_stale_type_scope', 'idx_blobs_scope_updated'];
    c_defs   CONSTANT TEXT[] := ARRAY[
        'CREATE UNIQUE INDEX uq_blocks_identity ON public.context_blocks USING btree (scope, category COLLATE "C", title COLLATE "C") INCLUDE (type_name, id) WHERE (NOT is_archived)',
        'CREATE INDEX idx_embedding_stale_type_scope ON public.context_blocks USING btree (type_name, scope, id) WHERE (embedding_stale AND (NOT is_archived))',
        'CREATE INDEX idx_blobs_scope_updated ON public.context_blobs USING btree (scope, updated_at DESC, id DESC)'];
    v_kind   TEXT;
    v_def    TEXT;
    v_valid  BOOLEAN;
    i        INT;
BEGIN
    FOR i IN 1 .. array_length(c_names, 1) LOOP
        SELECT c.relkind::text, pg_get_indexdef(ix.indexrelid), ix.indisvalid INTO v_kind, v_def, v_valid
          FROM pg_class c
          JOIN pg_namespace n ON n.oid = c.relnamespace
          LEFT JOIN pg_index ix ON ix.indexrelid = c.oid
         WHERE n.nspname = 'public' AND c.relname = c_names[i];
        IF FOUND THEN
            IF v_def IS DISTINCT FROM c_defs[i] THEN
                RAISE WARNING '% exists but is not the index of migration 210: %. Nothing built or dropped; what reads it runs without it, at its cost. Rename it, then build the index by the statement in the header of 210_block_identity_counts_by_type.sql; the schema-contract manifest stays red until then.',
                    c_names[i], COALESCE(v_def, format('a relation of relkind %s, not an index', v_kind));
                CONTINUE;
            END IF;
            -- Unfinished: what an aborted CONCURRENTLY build leaves. The daemon
            -- builds the others again; the identity has to stand now.
            CONTINUE WHEN v_valid OR c_names[i] <> 'uq_blocks_identity';
            DROP INDEX public.uq_blocks_identity;
        END IF;
        EXECUTE c_defs[i];
    END LOOP;
END
$do$;

-- (2) No histogram of the titles: an ANALYZE sorts its sample of them in the
-- database's collation.
ALTER TABLE context_blocks ALTER COLUMN title SET STATISTICS 0;

-- (3) The block counts get the type as a part of their key. The count itself
-- goes into a table of this transaction first, so the counters are locked for
-- their swap and not for the read of context_blocks.
CREATE TEMPORARY TABLE ctx_m210_counts ON COMMIT DROP AS
SELECT scope::text AS scope, category::text AS category, type_name, is_archived, guard_status::text AS guard_status, count(*) AS n
  FROM context_blocks
 GROUP BY 1, 2, 3, 4, 5;

TRUNCATE context_block_counts, context_block_count_deltas;

ALTER TABLE context_block_count_deltas ADD COLUMN IF NOT EXISTS type_name TEXT NOT NULL;
ALTER TABLE context_block_counts ADD COLUMN IF NOT EXISTS type_name TEXT NOT NULL;
ALTER TABLE context_block_counts DROP CONSTRAINT IF EXISTS context_block_counts_key;
ALTER TABLE context_block_counts ADD CONSTRAINT context_block_counts_key
    UNIQUE NULLS NOT DISTINCT (scope, category, type_name, is_archived, guard_status);

COMMENT ON TABLE context_block_counts IS
    'Folded block counts per (scope, category, type_name, is_archived, guard_status) (migrations 170, 210). A count is this row plus the context_block_count_deltas rows of the key.';

INSERT INTO context_block_counts (scope, category, type_name, is_archived, guard_status, n)
SELECT scope, category, type_name, is_archived, guard_status, n FROM ctx_m210_counts;

CREATE OR REPLACE FUNCTION context_block_counts_ins() RETURNS trigger
LANGUAGE plpgsql
SET search_path = pg_catalog, public, pg_temp
SET jit = off AS $$
BEGIN
    INSERT INTO context_block_count_deltas (scope, category, type_name, is_archived, guard_status, n)
    SELECT r.scope, r.category, r.type_name, r.is_archived, r.guard_status, count(*)
      FROM new_rows r
     GROUP BY 1, 2, 3, 4, 5;
    RETURN NULL;
END;
$$;

CREATE OR REPLACE FUNCTION context_block_counts_del() RETURNS trigger
LANGUAGE plpgsql
SET search_path = pg_catalog, public, pg_temp
SET jit = off AS $$
BEGIN
    INSERT INTO context_block_count_deltas (scope, category, type_name, is_archived, guard_status, n)
    SELECT r.scope, r.category, r.type_name, r.is_archived, r.guard_status, -count(*)
      FROM old_rows r
     GROUP BY 1, 2, 3, 4, 5;
    IF FOUND THEN
        PERFORM pg_notify('ctx_block_write', '{"op": "DELETE", "map": true}');
    END IF;
    RETURN NULL;
END;
$$;

CREATE OR REPLACE FUNCTION context_block_counts_upd() RETURNS trigger
LANGUAGE plpgsql
SET search_path = pg_catalog, public, pg_temp
SET jit = off AS $$
BEGIN
    INSERT INTO context_block_count_deltas (scope, category, type_name, is_archived, guard_status, n)
    SELECT x.scope, x.category, x.type_name, x.is_archived, x.guard_status, sum(x.dn)
      FROM (SELECT o.scope, o.category, o.type_name, o.is_archived, o.guard_status, -1 AS dn FROM old_rows o
            UNION ALL
            SELECT w.scope, w.category, w.type_name, w.is_archived, w.guard_status, 1 FROM new_rows w) x
     GROUP BY 1, 2, 3, 4, 5
    HAVING sum(x.dn) <> 0;
    RETURN NULL;
END;
$$;

-- (4) The notification of a block write says whether a topic map could change.
CREATE OR REPLACE FUNCTION notify_block_write() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    PERFORM pg_notify('ctx_block_write', json_build_object('id', NEW.id, 'op', TG_OP,
        'map', TG_OP = 'INSERT' OR (OLD.title, OLD.category, OLD.scope, OLD.type_name, OLD.is_archived)
               IS DISTINCT FROM (NEW.title, NEW.category, NEW.scope, NEW.type_name, NEW.is_archived))::text);
    RETURN NEW;
END;
$$;

-- (5) A release of a parked embed memo is counted by itself, not by the memo's
-- failures.
ALTER TABLE context_embed_failures ADD COLUMN IF NOT EXISTS releases INTEGER NOT NULL DEFAULT 0;

-- (6) What a topic's name was read off: the blocks whose titles the model saw,
-- and a hash of those titles.
ALTER TABLE graph_cluster_topic
    ADD COLUMN IF NOT EXISTS label_title_blocks UUID[],
    ADD COLUMN IF NOT EXISTS label_title_hash   TEXT;

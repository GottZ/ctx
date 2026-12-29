-- =============================================================================
-- 208_blocks_guard_keys_index.sql — the duplicate guard finds blocks of the
-- same content or a close title without the vector index (issue #783); the
-- register's note on qwen3-embedding-8b becomes English (issue #702)
-- Part of ctx by GottZ (https://github.com/GottZ/ctx)
-- =============================================================================
-- The guard checks a block of a large candidate circle through the HNSW
-- index. A graph search can miss a neighbour whatever its window (#381, #783),
-- and the check then answers clean. Since this release the check has a second
-- candidate source that reads no graph (internal/guard/secondsource.go): the
-- blocks that share a key with the checked one. The exact cosine decides
-- between them and the graph's answer.
--
-- ctx_guard_keys(title, content_hash) gives a block up to ten 64-bit keys:
-- one of its content, and up to nine of its title's trigram set (pg_trgm's
-- show_trgm: lower case, letters and digits only): one of the whole set, and
-- eight of a part of it. For those the trigrams' hashes lie on a circle, and
-- each of eight fixed points takes the five that follow it. Two titles share
-- the key of the whole set when their sets are equal, and one of the other
-- eight with the probability that five random members of the two sets
-- together lie in both: about s^5 each, where s is pg_trgm's similarity (the
-- shared part of the two sets), less for the few trigrams of a title of one
-- or two words. This is MinHash with eight bands of five, from one hash
-- function. At s = 0.8 a pair shares a key in about 96 of 100 cases, at 0.6
-- in 48, at 0.3 in 2 (TestGuardKeys holds the rate). A title of up to five
-- trigrams has no key of a part, one without a letter or digit the key of its
-- content alone.
--
--   idx_blocks_guard_keys ON context_blocks
--       USING gin (ctx_guard_keys(title, content_hash))
--       WITH (fastupdate = off)
--       WHERE NOT is_archived AND lifecycle_state <> 'chunk'
--
-- WHY NOT THE INDEXES THAT EXIST. Measured on the production image at
-- 1 000 000 synthetic rows (60 % varied titles, 10 % of one to three words,
-- 30 % in series of 50 to 50 000 titles that differ in their date):
-- `title % $1` through idx_trgm_title (GIN) 130-270 ms a check at a
-- similarity of 0.8 or 0.7 and up to 1.3 s for a title of a large series;
-- through idx_trgm_title_gist (GiST), which the planner prefers, about 1 s.
-- The check through the HNSW index took 28 ms on the same machine.
-- idx_content_hash holds archived blocks too, and the guard itself archives
-- the copies of a content that comes again and again: behind a few hundred of
-- them a bounded probe no longer meets the live one.
--
-- Counted on a production store (2 978 checkable blocks, read only, numbers
-- alone): of the 163 blocks whose nearest neighbour reaches the review
-- threshold 60 % share a title key with it, of the 50 at cosine 0.97 or more
-- 96 %; none shares its content (the guard archived those).
--
-- PREDICATE: what is never a candidate of the guard whatever its settings.
-- The index names no embedding column, so it is not in the attnum class of
-- the re-embed cutover.
-- FASTUPDATE OFF: with it a probe reads the whole pending list (up to 4 MB)
-- first, once per key.
-- STATISTICS 0 on the key column: an ANALYZE computes the keys of its sample
-- of 30 000 rows otherwise, and no plan needs them.
--
-- Measured on the synthetic store above with the guard's own statements at a
-- work_mem of 4 MB, 100 blocks of each kind of title (median, 95th
-- percentile): the check through the HNSW index 30-38 ms and 39-76 ms; the second source, its candidates'
-- exact cosine included, 2 and 5 ms for a varied title, 6 and 17 for one of
-- a series of 500, 17 and 31 of 5 000, 26 and 35 of 50 000. Size: 393 MB
-- (idx_embedding_hnsw 2 603 MB, idx_trgm_title_gist 239 MB, idx_trgm_title
-- 119 MB). Writes: up to ten entries, about 1.4 kB of WAL and 0.05 ms of
-- function time per insert and per update that is not HOT; an update of
-- metadata alone cost 14-26 ms there, the HNSW insert most of it.
--
-- HOT: title, content_hash, is_archived and lifecycle_state are named by
-- other indexes of context_blocks already, so no update that was HOT stops
-- being HOT.
--
-- INDEX BUILD AND ITS RUNBOOK (docs/development.md, "A migration with a row
-- threshold"). The runner runs each file in ONE transaction, where
-- CONCURRENTLY is impossible. CREATE INDEX takes SHARE on context_blocks
-- until the file commits: readers go on, every INSERT, UPDATE and DELETE
-- waits.
--   * A valid index of the name with exactly this definition, as PostgreSQL
--     deparses it, is kept:
--       CREATE INDEX idx_blocks_guard_keys ON public.context_blocks USING gin (ctx_guard_keys(title, (content_hash)::text)) WITH (fastupdate=off) WHERE ((NOT is_archived) AND ((lifecycle_state)::text <> 'chunk'::text))
--   * Below 150 000 rows (ctx_migration_rows, migration 191) a missing index
--     is built inline. A row costs more here than in the files before, so the
--     threshold is where the build takes as long as idx_trgm_title_gist
--     (migration 140) at its 500 000: that one took 12.6 s, this index at
--     500 000 rows 43.0 s without a parallel worker and 25.7 s with the
--     server's default of two, so about 13 and 8 s at 150 000.
--   * Above, or the name taken by anything else (another definition, an
--     INVALID index of an aborted CONCURRENTLY build, a relation that is not
--     an index): WARNING, nothing built or dropped, and no SHARE lock. The
--     guard then goes on without a second source. Build it out of band on the
--     running binary (readers and writers go on):
--
--       CREATE INDEX CONCURRENTLY idx_blocks_guard_keys
--           ON context_blocks USING gin (ctx_guard_keys(title, content_hash)) WITH (fastupdate = off)
--           WHERE NOT is_archived AND lifecycle_state <> 'chunk';
--       ALTER INDEX idx_blocks_guard_keys ALTER COLUMN 1 SET STATISTICS 0;
--
--     An aborted build leaves an INVALID index of the name:
--     DROP INDEX CONCURRENTLY idx_blocks_guard_keys; and build again. The
--     next check reads the index as soon as it is valid. To build it BEFORE
--     the upgrade (mode enforce, below), create the function first: run the
--     CREATE FUNCTION statement of this file.
--
-- SCHEMA CONTRACT. Above the threshold the file records 208 without the
-- index and the manifest of this release requires it: in mode warn (the
-- default) the binary starts and /health reports degraded until it stands,
-- in mode enforce it refuses to start.
--
-- `SET LOCAL lock_timeout = '3s'` (house pattern) bounds the acquisition of
-- the SHARE lock, not the build: a transaction that holds a write on
-- context_blocks longer fails the migration with 55P03, the file rolls back
-- with nothing changed and the next boot tries again.
--
-- The function is IMMUTABLE as its parts are: show_trgm (declared so by
-- pg_trgm; it folds case by the database's locale), PostgreSQL's extended
-- hash functions and an order of 64-bit numbers, no collation. It pins its
-- search_path as migration 179 does for every function of an index
-- expression: CREATE INDEX, ANALYZE and a restore run it without the
-- session's. Where an operator keeps pg_trgm in a schema of its own, that
-- schema is added to the path. A change of the body, or a PostgreSQL whose
-- hash functions answer otherwise, needs a REINDEX of the index; until then a
-- probe finds fewer blocks and nothing wrong.
--
-- THE REGISTER'S NOTE (issue #702). `ctx admin embed-migration models` shows
-- the note of qwen3-embedding-8b on every installation; migration 114 wrote
-- it in German. The UPDATE below replaces exactly that text; a note an
-- operator wrote stays. It takes no lock a guard batch waits for, and comes
-- after the index (docs/development.md: SHARE on context_blocks first).
--
-- OLDER BINARY. It reads no statement of this index and pays its writes. Its
-- schema-contract check finds _migrations:208 without an embedded file and an
-- index and a function it does not know, as described for migration 195.
--
-- WAY BACK (docs/operations.md, "Migration 208"):
--   * Without the second source while this release runs:
--     DROP INDEX CONCURRENTLY idx_blocks_guard_keys; the row in _migrations
--     stays, or the next start builds the index again. A check that runs
--     meanwhile sees the index gone and goes on without the source.
--     guard.exact_max_candidates = 0 turns it off as well, with the exact
--     check of small circles.
--   * To a binary before 208: stop every instance that embeds this file,
--     DROP INDEX CONCURRENTLY idx_blocks_guard_keys;
--     DROP FUNCTION ctx_guard_keys(text, text);
--     DELETE FROM _migrations WHERE version = 208; then start the older
--     binary. The register's note may stay English.
--
-- One function, one index and one text; no table or column. The
-- schema-contract manifest gains both and migration_max 207 -> 208.
-- Idempotent, forward-only. Registration by the runner (store.RunMigrations).
-- =============================================================================

SET LOCAL lock_timeout = '3s';

-- COST: what an evaluation costs beside an operator, so that no plan computes
-- the keys of a table's rows where the index can answer.
CREATE OR REPLACE FUNCTION ctx_guard_keys(p_title TEXT, p_content_hash TEXT) RETURNS BIGINT[]
LANGUAGE plpgsql IMMUTABLE STRICT PARALLEL SAFE COST 5000
SET search_path = pg_catalog, public, pg_temp AS $$
DECLARE
    -- the title's trigrams as 64-bit numbers, in ascending order
    v_set  BIGINT[] := ARRAY(SELECT hashtextextended(x, 0) FROM unnest(show_trgm(p_title)) AS x ORDER BY 1);
    v_n    INT      := cardinality(v_set);
    v_keys BIGINT[] := ARRAY[hashtextextended(p_content_hash, 1)];
    v_ring BIGINT[];
    v_at   INT;
BEGIN
    IF v_n = 0 THEN
        RETURN v_keys;
    END IF;
    v_keys := v_keys || hash_array_extended(v_set, 0);
    IF v_n <= 5 THEN
        RETURN v_keys;
    END IF;
    v_ring := v_set || v_set[1:4];
    FOR i IN -4 .. 3 LOOP
        -- how many lie at or before the point i * 2^61: the next ones follow it
        v_at   := width_bucket(i * 2305843009213693952, v_set) % v_n;
        v_keys := v_keys || hash_array_extended(v_ring[v_at + 1 : v_at + 5], 0);
    END LOOP;
    RETURN v_keys;
END;
$$;

DO $do$
DECLARE
    -- Measured in the header ("INDEX BUILD AND ITS RUNBOOK").
    inline_rows CONSTANT BIGINT := 150000;
    c_def       CONSTANT TEXT := 'CREATE INDEX idx_blocks_guard_keys ON public.context_blocks USING gin (ctx_guard_keys(title, (content_hash)::text)) WITH (fastupdate=off) WHERE ((NOT is_archived) AND ((lifecycle_state)::text <> ''chunk''::text))';
    v_trgm      TEXT;
    v_kind      TEXT;
    v_def       TEXT;
    v_valid     BOOLEAN;
    v_rows      BIGINT;
BEGIN
    SELECT n.nspname INTO v_trgm
      FROM pg_extension e JOIN pg_namespace n ON n.oid = e.extnamespace
     WHERE e.extname = 'pg_trgm' AND n.nspname NOT IN ('pg_catalog', 'public');
    IF FOUND THEN
        EXECUTE format('ALTER FUNCTION ctx_guard_keys(text, text) SET search_path = pg_catalog, public, %I, pg_temp', v_trgm);
    END IF;

    SELECT c.relkind::text, pg_get_indexdef(ix.indexrelid), ix.indisvalid INTO v_kind, v_def, v_valid
      FROM pg_class c
      JOIN pg_namespace n ON n.oid = c.relnamespace
      LEFT JOIN pg_index ix ON ix.indexrelid = c.oid
     WHERE n.nspname = 'public' AND c.relname = 'idx_blocks_guard_keys';
    IF FOUND THEN
        IF NOT (v_kind = 'i' AND v_valid AND v_def = c_def) THEN
            RAISE WARNING 'idx_blocks_guard_keys exists but is not the index of migration 208 (valid=%): %. Nothing built or dropped; until it is replaced the guard has no second candidate source. Runbook in the header of 208_blocks_guard_keys_index.sql; the schema-contract manifest stays red until then.',
                COALESCE(v_valid, false), COALESCE(v_def, format('a relation of relkind %s, not an index', v_kind));
        END IF;
        RETURN;
    END IF;

    v_rows := ctx_migration_rows('public.context_blocks', inline_rows);
    IF v_rows >= inline_rows THEN
        RAISE WARNING 'idx_blocks_guard_keys is missing at % rows: build it out of band (CREATE INDEX CONCURRENTLY, runbook in the header of 208_blocks_guard_keys_index.sql). Until then the guard has no second candidate source; the schema-contract manifest stays red.',
            v_rows;
        RETURN;
    END IF;

    CREATE INDEX idx_blocks_guard_keys
        ON context_blocks USING gin (ctx_guard_keys(title, content_hash)) WITH (fastupdate = off)
        WHERE NOT is_archived AND lifecycle_state <> 'chunk';
    ALTER INDEX idx_blocks_guard_keys ALTER COLUMN 1 SET STATISTICS 0;
END
$do$;

UPDATE context_embed_models
   SET notes = 'The canonical label of stored vectors since migration 109; by an operating assumption of 2026-06-10 it also covers vectors of the Ollama era, written as qwen3-embedding:8b (no re-embed when the engine changed).'
 WHERE model_key = 'qwen3-embedding-8b'
   AND notes = 'Kanonisches Bestandslabel seit M109; umfasst per Betriebs-Annahme 2026-06-10 auch die Ollama-Ära qwen3-embedding:8b (kein Re-Embed beim Engine-Wechsel).';

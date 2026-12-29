-- =============================================================================
-- 215_fulltext_pending_list.sql — the pending lists of the two full-text
-- indexes end at 1 MB, so a search does not read every vector while they are
-- full (issue #342)
-- Part of ctx by GottZ (https://github.com/GottZ/ctx)
-- =============================================================================
-- What. gin_pending_list_limit = 1024 (kB) on idx_context_ts_de and
-- idx_context_ts_en, which had none and so the server's setting (4 MB unless an
-- operator changed it), and both lists emptied once.
--
-- Why. A GIN index collects new entries in a list and sorts them in when the
-- list is full. A search reads the whole list, and the planner counts each of
-- its pages like a page read at random. At 4 MB each the two lists cost it about
-- 4 100 points. On a store of 12 600 blocks the scan of the whole table cost it
-- 2 300, because it does not count what unpacking the text vectors takes: it then
-- read the vector of every ranked block, also with search.leave_out_never_ranked
-- on, and a search took 128 ms instead of under 10.
--
-- WHERE THE NUMBER COMES FROM. The 585 searches of five weeks on that store,
-- planned again beside two full lists: at 4 MB all of them scan the table, at
-- 2 MB 110, at 1 MB none. A smaller list is sorted in more often, for more WAL
-- per write, so it is the largest limit that leaves the plan alone. The scan
-- grows with the table and the lists do not: by proportion, two full lists
-- decide none of those plans from about 8 000 blocks on, at 4 MB from 31 000 on.
-- A store of a block takes the time it took, and the longest one less, since the
-- write that finds a list full sorts it in. All numbers: docs/operations.md,
-- "Migration 215" (TestFullTextPendingListMeasure).
--
-- AN OPERATOR'S VALUE STANDS. The file sets nothing on an index that has a
-- gin_pending_list_limit of its own or no list (fastupdate = off), nor where the
-- server's setting is at or below 1 MB already. Another value later is one
--   ALTER INDEX idx_context_ts_de SET (gin_pending_list_limit = <kB>);
-- per index. The schema contract does not compare it on these two
-- (internal/schemacontract, operatorParams). A dump carries it. An index built
-- by hand has it only when its statement names it.
--
-- LOCKS AND DURATION. The lists are emptied first, under no lock that a reader
-- or a writer waits for, and none is left behind: 0.3 s at 12 600 blocks, 1 to
-- 4 s at 1 000 000, where one insert that found them full took up to 2.7 s.
-- Then ACCESS EXCLUSIVE on the two indexes, not on their table, to the
-- commit: a change of the catalog alone, milliseconds at any size. Planning any
-- statement on context_blocks takes a lock on each of its indexes, so
--   * a transaction that has read or updated context_blocks and is still open is
--     waited for, `SET LOCAL lock_timeout = '3s'` (house pattern) long; then the
--     file fails with 55P03, nothing changed, and the next start tries again;
--   * pg_dump copies the table without a lock on an index: the file goes
--     through beside it.
-- The two are taken in the order in which planning locks them. A statement that
-- runs from a cached plan may have them the other way round, so the file waits
-- for the second no longer than 10 ms, a hundredth of what PostgreSQL gives a
-- wait before it looks for a deadlock, gives both back and tries again. It ends
-- in none itself. Such a statement ends with 40P01 only when its own second runs
-- out within those 10 ms.
--
-- An index of one of the names that is missing or no GIN index is passed over.
--
-- OLDER BINARY. It writes and searches as this one does. Its contract reports
-- the parameter and _migrations:215 (docs/operations.md).
--
-- WAY BACK: docs/operations.md, "Migration 215".
--
-- No table, column, index or function. Idempotent, forward-only. Registration
-- by the runner (store.RunMigrations).
-- =============================================================================

SET LOCAL lock_timeout = '3s';

DO $do$
DECLARE
    c_kb    CONSTANT INT := 1024;
    v_idx   REGCLASS[];
    v_until TIMESTAMPTZ;
    v_left  INT;
BEGIN
    -- In the order of their OIDs, in which a plan locks the indexes of a table.
    SELECT array_agg(c.oid::regclass ORDER BY c.oid) INTO v_idx
      FROM pg_class c
      JOIN pg_namespace n ON n.oid = c.relnamespace
      JOIN pg_am a ON a.oid = c.relam
     WHERE n.nspname = 'public' AND c.relkind = 'i' AND a.amname = 'gin'
       AND c.relname IN ('idx_context_ts_de', 'idx_context_ts_en')
       AND NOT EXISTS (SELECT 1 FROM pg_options_to_table(c.reloptions) o
                        WHERE CASE o.option_name WHEN 'gin_pending_list_limit' THEN true
                                                 WHEN 'fastupdate' THEN NOT o.option_value::boolean
                                                 ELSE false END)
       AND (SELECT s.setting::int > c_kb FROM pg_settings s WHERE s.name = 'gin_pending_list_limit');
    IF v_idx IS NULL THEN
        RETURN;
    END IF;

    FOR i IN 1 .. cardinality(v_idx) LOOP
        BEGIN
            PERFORM gin_clean_pending_list(v_idx[i]);
        EXCEPTION WHEN lock_not_available THEN
            NULL; -- somebody else empties it
        END;
    END LOOP;

    v_until := clock_timestamp() + interval '3 seconds';
    LOOP
        v_left := greatest(1, extract(epoch FROM v_until - clock_timestamp()) * 1000)::int;
        BEGIN
            FOR i IN 1 .. cardinality(v_idx) LOOP
                PERFORM set_config('lock_timeout', CASE i WHEN 1 THEN v_left ELSE least(v_left, 10) END || 'ms', true);
                EXECUTE format('ALTER INDEX %s SET (gin_pending_list_limit = %s)', v_idx[i], c_kb);
            END LOOP;
            EXIT;
        EXCEPTION WHEN lock_not_available THEN
            IF clock_timestamp() >= v_until THEN
                RAISE;
            END IF;
        END;
        PERFORM pg_sleep(0.05); -- for those that waited behind the two
    END LOOP;
    PERFORM set_config('lock_timeout', '3s', true); -- the file's own again
END
$do$;

-- =============================================================================
-- 213_sync_map_ahead.sql — a forge mapping whose block was written since its
-- base says so in its own row, and what waits behind the push gate has an index
-- (issue #509)
-- Part of ctx by GottZ (https://github.com/GottZ/ctx)
-- =============================================================================
-- A push lists the mappings whose block is not at the version of the last base
-- (updated_at against synced_at). The two stand in two tables, so no index
-- answered it: every run read every mapping of the project and its block. The
-- count and the list of the mappings behind the push gate (synced_at =
-- 'infinity') read them all as well, and a page of the flagged ones sorted all
-- flagged ones of the project. Measured on the production image, 1 000 000
-- mappings (TestSyncMapReadsMeasure): docs/operations.md, "Migration 213".
--
-- (1) context_project_sync_map.ahead is false exactly while there is nothing of
-- the block to push: it is archived, or it is no draft (forge_id 0) and stands at
-- the version of the base or behind the push gate. It is derived whole. The
-- trigger on the mapping computes it, for every INSERT and every UPDATE that
-- names one of the columns it depends on or itself, so no value written by hand
-- stands; the trigger on context_blocks has it computed anew when updated_at or
-- is_archived of a mapped block changes. No statement of ctxd writes it, so none
-- can forget it, and an instance of an older release beside this schema keeps it
-- too. The push still compares the two times itself: a mapping that says ahead
-- and is not costs it one look.
--
-- A mapping that is ahead and does not say so would never be pushed. What rules
-- it out: a writer of the block updates the mapping whatever the mark says, so
-- one that meets a writer of the mapping waits for it and has the mark computed
-- after it; and a writer of the mapping that meets an uncommitted write of the
-- block computes it from the block as it was, before that writer's trigger does
-- from the block as it is. Only a mapping that is new or moves to another block
-- is not there for that writer until it is committed. So its trigger takes the
-- block, without waiting; one it cannot have is taken for ahead, and the setting
-- ctx.sync_map_unseen keeps the block for the rest of the transaction, so a later
-- write of the mapping in it asks the same way again. (A writer of the block in
-- REPEATABLE READ whose snapshot is older than the mapping does not see it either;
-- ctxd has none, pgxdb.Write is READ COMMITTED.) The type of a block does not
-- matter: a mapped block whose type was changed is pushed as before.
--
-- The column starts at true. The daemon has the marks computed once it is up,
-- page by page (store.SettleSyncMapAhead), and not this file: until then a push
-- reads every mapping as before.
--
-- LOCK ORDER OF A WRITER. The trigger of the block takes the mapping after the
-- block, the order of every writer of both. A transaction that writes several
-- mapped blocks takes several mappings, in the order of its plan; whoever takes
-- several mappings of a project without their blocks (the stamp reset, a project
-- delete) would meet it in a deadlock. So the trigger takes a lock of the project
-- first, shared, which those take alone (store.lockSyncMaps).
--
-- (2) Three indexes. The third has its name since migration 80, on project_id
-- alone:
--
--   CREATE INDEX idx_sync_map_ahead ON context_project_sync_map (project_id, entity_kind, forge_id, block_id)
--       WHERE ahead AND NOT conflict;
--   CREATE INDEX idx_sync_map_gated ON context_project_sync_map (project_id, block_id)
--       WHERE synced_at = 'infinity';
--   CREATE INDEX idx_sync_map_conflict ON context_project_sync_map (project_id, block_id)
--       WHERE conflict;
--
-- THIS FILE BUILDS THEM ONLY WHERE NOTHING IS MAPPED. Elsewhere the daemon builds
-- them once it is up, CONCURRENTLY, the third beside the index of its name, whose
-- place it then takes (internal/store/schema_indexes.go).
--
-- LOCKS AND DURATION. context_blocks in EXCLUSIVE mode, then
-- context_project_sync_map in ACCESS EXCLUSIVE, both to the commit: the writers of
-- a block and whoever locks a row of it wait, its readers do not. The mode that
-- waits for a row lock is on purpose: a push advance locks the block, writes the
-- mapping and then the block. No order of the two suits every writer: that advance
-- has the blocks first, and a pull of a new issue reads the mappings and then
-- writes a block. So the file never waits for the second with the first in hand
-- for longer than 100 ms, a tenth of what PostgreSQL gives a wait before it looks
-- for a deadlock, but gives both back and tries again. No row is read or
-- written: durations in docs/operations.md. After 3 s in all, the lock_timeout of
-- the house pattern, the file fails with 55P03, nothing changed, and the next
-- start tries again: beside a transaction that has written context_blocks or read
-- the mappings and lasts longer, as a dump does.
--
-- WAY BACK: docs/operations.md, "Migration 213".
--
-- One column, two functions, two triggers, two indexes more, one redefined.
-- Idempotent, forward-only. Registration by the runner (store.RunMigrations).
-- =============================================================================

SET LOCAL lock_timeout = '3s';

DO $do$
DECLARE
    v_until TIMESTAMPTZ := clock_timestamp() + interval '3 seconds';
    v_left  INT;
BEGIN
    LOOP
        v_left := greatest(1, extract(epoch FROM v_until - clock_timestamp()) * 1000)::int;
        BEGIN
            PERFORM set_config('lock_timeout', v_left || 'ms', true);
            LOCK TABLE context_blocks IN EXCLUSIVE MODE;
            PERFORM set_config('lock_timeout', least(v_left, 100) || 'ms', true);
            LOCK TABLE context_project_sync_map IN ACCESS EXCLUSIVE MODE;
            EXIT;
        EXCEPTION WHEN lock_not_available THEN
            IF clock_timestamp() >= v_until THEN
                RAISE;
            END IF;
        END;
        PERFORM pg_sleep(0.05); -- for those that waited behind the two
    END LOOP;
END
$do$;

-- (1) The column, and the triggers that keep it.
ALTER TABLE context_project_sync_map ADD COLUMN IF NOT EXISTS ahead BOOLEAN NOT NULL DEFAULT true;

COMMENT ON COLUMN context_project_sync_map.ahead IS
    'False exactly while there is nothing of the block to push: it is archived, or the mapping is no draft and its synced_at is the block''s updated_at or infinity. Computed by the triggers of migration 213 for every writer; a value written by hand is computed over.';

CREATE OR REPLACE FUNCTION context_sync_map_ahead() RETURNS trigger
LANGUAGE plpgsql
SET search_path = pg_catalog, public, pg_temp
SET jit = off AS $$
DECLARE
    v_updated  TIMESTAMPTZ;
    v_archived BOOLEAN;
    v_unseen   TEXT := COALESCE(current_setting('ctx.sync_map_unseen', true), '');
BEGIN
    IF TG_OP = 'INSERT' OR NEW.block_id IS DISTINCT FROM OLD.block_id OR position(NEW.block_id::text IN v_unseen) > 0 THEN
        SELECT updated_at, is_archived INTO v_updated, v_archived
          FROM context_blocks WHERE id = NEW.block_id FOR NO KEY UPDATE SKIP LOCKED;
        IF NOT FOUND THEN
            PERFORM set_config('ctx.sync_map_unseen', v_unseen || ' ' || NEW.block_id, true);
            NEW.ahead := true;
            RETURN NEW;
        END IF;
    ELSE
        SELECT updated_at, is_archived INTO v_updated, v_archived
          FROM context_blocks WHERE id = NEW.block_id;
    END IF;
    NEW.ahead := NOT FOUND OR (NOT v_archived
        AND (NEW.forge_id = 0 OR (NEW.synced_at <> v_updated AND NEW.synced_at <> 'infinity')));
    RETURN NEW;
END;
$$;

CREATE OR REPLACE FUNCTION context_blocks_sync_ahead() RETURNS trigger
LANGUAGE plpgsql
SET search_path = pg_catalog, public, pg_temp
SET jit = off AS $$
DECLARE
    v_project UUID;
BEGIN
    SELECT project_id INTO v_project FROM context_project_sync_map WHERE block_id = NEW.id;
    IF FOUND THEN
        PERFORM pg_advisory_xact_lock_shared(hashtext('ctx:sync-map'), hashtext(v_project::text));
        -- Whatever the mark says: a condition on it would pass over a mapping
        -- whose mark another transaction is about to take away.
        UPDATE context_project_sync_map SET ahead = true WHERE block_id = NEW.id;
    END IF;
    RETURN NULL;
END;
$$;

CREATE OR REPLACE TRIGGER trg_block_sync_ahead
    AFTER UPDATE ON context_blocks FOR EACH ROW
    WHEN ((OLD.updated_at, OLD.is_archived) IS DISTINCT FROM (NEW.updated_at, NEW.is_archived))
    EXECUTE FUNCTION context_blocks_sync_ahead();
CREATE OR REPLACE TRIGGER trg_sync_map_ahead
    BEFORE INSERT OR UPDATE OF ahead, synced_at, forge_id, block_id ON context_project_sync_map FOR EACH ROW
    EXECUTE FUNCTION context_sync_map_ahead();

-- (2) The indexes, where nothing is mapped. An index of the third name with
-- another definition than that of migration 80 is left alone, as the daemon
-- leaves it, which then says so.
DO $do$
DECLARE
    v_def TEXT;
BEGIN
    IF EXISTS (SELECT 1 FROM context_project_sync_map) THEN
        RETURN;
    END IF;
    CREATE INDEX IF NOT EXISTS idx_sync_map_ahead ON public.context_project_sync_map (project_id, entity_kind, forge_id, block_id)
        WHERE ahead AND NOT conflict;
    CREATE INDEX IF NOT EXISTS idx_sync_map_gated ON public.context_project_sync_map (project_id, block_id)
        WHERE synced_at = 'infinity'::timestamptz;
    SELECT pg_get_indexdef(to_regclass('public.idx_sync_map_conflict')) INTO v_def;
    IF v_def = 'CREATE INDEX idx_sync_map_conflict ON public.context_project_sync_map USING btree (project_id) WHERE conflict' THEN
        DROP INDEX public.idx_sync_map_conflict;
        v_def := NULL;
    END IF;
    IF v_def IS NULL THEN
        CREATE INDEX idx_sync_map_conflict ON public.context_project_sync_map (project_id, block_id)
            WHERE conflict;
    END IF;
END
$do$;

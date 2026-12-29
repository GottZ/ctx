-- =============================================================================
-- 212_embed_parked.sql — a block whose embedding is parked says so in its own
-- row, and leaves the indexes the backfill picks from (issue #536, point 9)
-- Part of ctx by GottZ (https://github.com/GottZ/ctx)
-- =============================================================================
-- A block the backfill cannot embed is parked: its memo in
-- context_embed_failures (migration_id IS NULL) has next_attempt_at =
-- 'infinity' until its text changes or an operator releases it. It stayed in the
-- partial indexes the pick reads, so every pick of its class read it, and its
-- memo, to leave it out again, and a release round in which many blocks are
-- parked again was quadratic. Measured on the production image, 1 000 000
-- blocks (TestParkedBlocksMeasure): docs/operations.md, "Migration 212".
--
-- (1) context_blocks.embed_parked is true exactly while the block has such a
-- memo. A trigger on context_embed_failures keeps it, not the statements that
-- write a memo: every writer is covered, an instance of an older release beside
-- this schema and a memo written by hand included, and none can forget it. It
-- fires only where a memo becomes or ceases to be a park (its WHEN), so a
-- backoff costs nothing.
--
-- The blocks that are parked before this file are marked by the daemon once it
-- is up, page by page (store.SettleEmbedParked), and not here: ADD COLUMN holds
-- ACCESS EXCLUSIVE to the commit, and 1 000 marks under it held every reader for
-- 0.3 s. A parked block without its mark is only read by the pick as before.
--
-- LOCK ORDER OF A WRITER. The trigger updates the block after the memo. A
-- transaction that parks or releases therefore holds the block's row before it
-- writes the memo, the order of the backfill and of every content change; the
-- release takes both and skips what is held (store.ReleaseBackfillMemos).
--
-- (2) Three indexes. The last condition of the first two is new:
--
--   CREATE INDEX idx_embedding_pending_scope_sens ON context_blocks (scope, sensitivity, created_at, id)
--       WHERE embedding IS NULL AND NOT is_archived AND NOT embed_excluded AND NOT embed_parked;
--   CREATE INDEX idx_embedding_pending_sens ON context_blocks (sensitivity, created_at, id)
--       WHERE embedding IS NULL AND NOT is_archived AND NOT embed_excluded AND NOT embed_parked;
--   CREATE INDEX idx_blocks_embed_parked ON context_blocks (scope, id) WHERE embed_parked;
--
-- The third one is what a tenant's release and the backlog of /status read. The
-- indexes of the stale blocks keep their definition: whoever parks a block
-- drops its stale marker, so a parked block is in them only if it was stale at
-- the moment a re-embed migration was confirmed and does not fit the new model.
--
-- THIS FILE BUILDS THEM ONLY IN AN EMPTY STORE, for the same lock. On a store
-- with blocks the daemon builds them once it is up, CONCURRENTLY, each of
-- the first two beside the index of its name, whose place it then takes
-- (internal/store/schema_indexes.go). Until then every statement runs on the
-- indexes it had, at its cost before this file.
--
-- LOCKS AND DURATION. ACCESS EXCLUSIVE on context_blocks from the first
-- statement to the commit, SHARE ROW EXCLUSIVE on context_embed_failures. No row
-- is read or written: 29 ms at 12 600 blocks and 59 ms at 1 000 000 for the whole
-- file. `SET LOCAL lock_timeout = '3s'` (house pattern) bounds each wait
-- for a lock: behind a transaction that has read or written context_blocks and
-- lasts longer (a dump reads it) the file fails with 55P03, nothing changed,
-- and the next start tries again.
--
-- WAY BACK: docs/operations.md, "Migration 212".
--
-- One column, one function, four triggers, one index more, two redefined.
-- Idempotent, forward-only. Registration by the runner (store.RunMigrations).
-- =============================================================================

SET LOCAL lock_timeout = '3s';

-- (1) The column, and the triggers that keep it.
ALTER TABLE context_blocks ADD COLUMN IF NOT EXISTS embed_parked BOOLEAN NOT NULL DEFAULT false;

COMMENT ON COLUMN context_blocks.embed_parked IS
    'True exactly while the block has a regular embed memo (context_embed_failures, migration_id IS NULL) with next_attempt_at = infinity. Kept by the triggers of migration 212 on that table; never written by hand.';

CREATE OR REPLACE FUNCTION context_embed_failures_parked() RETURNS trigger
LANGUAGE plpgsql
SET search_path = pg_catalog, public, pg_temp
SET jit = off AS $$
DECLARE
    v_was BOOLEAN := false;
    v_is  BOOLEAN := false;
BEGIN
    IF TG_OP = 'TRUNCATE' THEN
        UPDATE context_blocks SET embed_parked = false WHERE embed_parked;
        RETURN NULL;
    END IF;
    IF TG_OP <> 'INSERT' THEN
        v_was := OLD.migration_id IS NULL AND OLD.next_attempt_at = 'infinity';
    END IF;
    IF TG_OP <> 'DELETE' THEN
        v_is := NEW.migration_id IS NULL AND NEW.next_attempt_at = 'infinity';
    END IF;
    -- The updates name the block alone: with the mark in the condition one would
    -- pass over a row whose mark another transaction is about to change, instead
    -- of waiting for it (store.SettleEmbedParked).
    IF v_was AND NOT (v_is AND NEW.block_id = OLD.block_id) THEN
        UPDATE context_blocks SET embed_parked = false WHERE id = OLD.block_id;
    END IF;
    IF v_is THEN
        UPDATE context_blocks SET embed_parked = true WHERE id = NEW.block_id;
    END IF;
    RETURN NULL;
END;
$$;

CREATE OR REPLACE TRIGGER trg_embed_failure_parked_ins
    AFTER INSERT ON context_embed_failures FOR EACH ROW
    WHEN (NEW.migration_id IS NULL AND NEW.next_attempt_at = 'infinity')
    EXECUTE FUNCTION context_embed_failures_parked();
CREATE OR REPLACE TRIGGER trg_embed_failure_parked_upd
    AFTER UPDATE ON context_embed_failures FOR EACH ROW
    WHEN ((OLD.migration_id IS NULL AND OLD.next_attempt_at = 'infinity', OLD.block_id)
          IS DISTINCT FROM (NEW.migration_id IS NULL AND NEW.next_attempt_at = 'infinity', NEW.block_id))
    EXECUTE FUNCTION context_embed_failures_parked();
CREATE OR REPLACE TRIGGER trg_embed_failure_parked_del
    AFTER DELETE ON context_embed_failures FOR EACH ROW
    WHEN (OLD.migration_id IS NULL AND OLD.next_attempt_at = 'infinity')
    EXECUTE FUNCTION context_embed_failures_parked();
CREATE OR REPLACE TRIGGER trg_embed_failure_parked_trunc
    AFTER TRUNCATE ON context_embed_failures FOR EACH STATEMENT
    EXECUTE FUNCTION context_embed_failures_parked();

-- (2) The indexes, in an empty store. An index of one of the two names with
-- another definition than that of migration 175 is left alone, as the daemon
-- leaves it, which then says so.
DO $do$
DECLARE
    v_name TEXT;
    v_cols TEXT;
    v_def  TEXT;
BEGIN
    IF EXISTS (SELECT 1 FROM context_blocks) THEN
        RETURN;
    END IF;
    FOR v_name, v_cols IN VALUES ('idx_embedding_pending_scope_sens', 'scope, sensitivity, created_at, id'),
                                 ('idx_embedding_pending_sens', 'sensitivity, created_at, id') LOOP
        SELECT pg_get_indexdef(to_regclass('public.' || v_name)) INTO v_def;
        IF v_def = format('CREATE INDEX %s ON public.context_blocks USING btree (%s) WHERE ((embedding IS NULL) AND (NOT is_archived) AND (NOT embed_excluded))', v_name, v_cols) THEN
            EXECUTE format('DROP INDEX public.%I', v_name);
        ELSIF v_def IS NOT NULL THEN
            CONTINUE;
        END IF;
        EXECUTE format('CREATE INDEX %I ON public.context_blocks (%s) WHERE embedding IS NULL AND NOT is_archived AND NOT embed_excluded AND NOT embed_parked', v_name, v_cols);
    END LOOP;
    CREATE INDEX IF NOT EXISTS idx_blocks_embed_parked ON public.context_blocks (scope, id)
        WHERE embed_parked;
END
$do$;

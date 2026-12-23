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
-- LOCK ORDER OF A WRITER. The trigger updates the block after the memo. A
-- transaction that parks or releases therefore holds the block's row before it
-- writes the memo, the order of the backfill and of every content change; the
-- release takes both without waiting (store.ReleaseBackfillMemos).
--
-- (2) Three indexes:
--
--   idx_embedding_pending_scope_sens (scope, sensitivity, created_at, id)
--   idx_embedding_pending_sens       (sensitivity, created_at, id)
--       WHERE embedding IS NULL AND NOT is_archived AND NOT embed_excluded
--         AND NOT embed_parked                        the last condition is new
--   idx_blocks_embed_parked          (scope, id)
--       WHERE embed_parked AND NOT is_archived
--
-- The third one is what a tenant's release and the backlog of /status read. The
-- indexes of the stale blocks keep their definition: whoever parks a block
-- drops its stale marker, so a parked block is in them only if it was stale at
-- the moment a re-embed migration was confirmed and does not fit the new model.
--
-- THIS FILE BUILDS THEM ONLY IN AN EMPTY STORE. ADD COLUMN holds ACCESS
-- EXCLUSIVE to the commit, and a build under it would hold every reader. On a
-- store with blocks the daemon builds them once it is up, CONCURRENTLY, each of
-- the first two beside the index of its name, whose place it then takes
-- (internal/store/schema_indexes.go). Until then every statement runs on the
-- indexes it had, at its cost before this file.
--
-- LOCKS AND DURATION. ACCESS EXCLUSIVE on context_blocks from the first
-- statement to the commit, SHARE ROW EXCLUSIVE on context_embed_failures. No row
-- is rewritten for the column; the blocks that are parked now are marked, one
-- update each. `SET LOCAL lock_timeout = '3s'` (house pattern) bounds each wait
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
    IF v_was AND NOT (v_is AND NEW.block_id = OLD.block_id) THEN
        UPDATE context_blocks SET embed_parked = false WHERE id = OLD.block_id AND embed_parked;
    END IF;
    IF v_is THEN
        UPDATE context_blocks SET embed_parked = true WHERE id = NEW.block_id AND NOT embed_parked;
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

-- The blocks parked before this file. The lock of CREATE TRIGGER above lets no
-- memo be written between this read and the triggers.
UPDATE context_blocks b SET embed_parked = true
  FROM context_embed_failures f
 WHERE f.block_id = b.id AND f.migration_id IS NULL AND f.next_attempt_at = 'infinity' AND NOT b.embed_parked;

-- (2) The indexes, in an empty store.
DO $do$
BEGIN
    IF EXISTS (SELECT 1 FROM context_blocks) THEN
        RETURN;
    END IF;
    DROP INDEX IF EXISTS public.idx_embedding_pending_scope_sens;
    CREATE INDEX idx_embedding_pending_scope_sens ON public.context_blocks (scope, sensitivity, created_at, id)
        WHERE embedding IS NULL AND NOT is_archived AND NOT embed_excluded AND NOT embed_parked;
    DROP INDEX IF EXISTS public.idx_embedding_pending_sens;
    CREATE INDEX idx_embedding_pending_sens ON public.context_blocks (sensitivity, created_at, id)
        WHERE embedding IS NULL AND NOT is_archived AND NOT embed_excluded AND NOT embed_parked;
    CREATE INDEX IF NOT EXISTS idx_blocks_embed_parked ON public.context_blocks (scope, id)
        WHERE embed_parked AND NOT is_archived;
END
$do$;

-- =============================================================================
-- 209_api_key_client_ref_label_index.sql — a key carries the reference its
-- creator sent with it (issue #601), and the label check of keyset-provision
-- reads the keys of its labels instead of every key of the tenant (issue #598)
-- Part of ctx by GottZ (https://github.com/GottZ/ctx)
-- =============================================================================
-- (1) context_api_keys.client_ref VARCHAR(64), NULL: none — every existing
--     key, and every key made without one. keyset-provision takes it per key
--     and api-key-list returns it: a caller whose answer was lost finds the
--     key it made, without the audit trail and whatever a proxy does to
--     X-Request-ID. It is not unique and ctx compares it with nothing, it
--     decides no access: ctx_auth, ctx_auth_by_id and the audit projection
--     (audit_state_api_key) stay as they are.
-- (2) idx_api_keys_tenant_label
--         ON context_api_keys (tenant_id, label COLLATE "C") WHERE active
--
-- WHY THE INDEX. keyset-provision looks, under the lock of the tenant row,
-- for active keys that carry a label of the set, and deactivates those it
-- replaces. Without an index on the label each of these statements reads every
-- key of the tenant, the deactivated ones included, while every other scope
-- and key write of the tenant waits. Measured on the production image
-- (TestKeysetLabelCheckAtSize, all keys in one tenant, warm cache): the check
-- for 64 free labels, and a whole set of one key without max_keys; the times
-- are the lowest and the highest median of 7 in three runs on a host under
-- load, the check's as custom / generic plan.
--
--     keys        buffers         check, no index            index   a set of one key
--                 none / index                                       none / index
--        10 000      371 / 128    1.4-3.4 / 13-28 ms         0.2 ms    4-6 / 1-3 ms
--       100 000    3 785 / 192     27-46 / 84-125 ms         0.2 ms  16-27 / 1-2 ms
--     1 000 000   38 404 / 256   113-298 / 715-1 544 ms      0.4 ms 99-315 / 1-4 ms
--
-- A tenant of 100 keys paid 0.1-0.4 ms without the index, whatever the table
-- held (idx_api_keys_tenant finds its keys), and pays 0.1 ms with it.
--
-- COLLATE "C": the comparison is equality only, and in the database's
-- collation the build sorts by strcoll: 9.0-9.9 s at 1 000 000 keys, 0.9-1.1 s
-- under "C" (two parallel workers; without one 15-17 s and 1.8-2.1 s). Nor
-- does such an index depend on the C library's collation version. The
-- statements in internal/store/keyset.go name the collation as the index does.
--
-- WRITES. One entry per insert of an active key and per update of one that is
-- not HOT, as in the other indexes of the table. An authentication, the
-- frequent write (last_used_at), changes no column the index names, so no
-- update that was HOT stops being HOT. Size at 1 000 000 active keys: 82 MB.
--
-- LOCKS AND DURATION. The ADD COLUMN takes ACCESS EXCLUSIVE on
-- context_api_keys until the file commits; it rewrites and reads no row. The
-- index is built under that lock, so every authentication waits for the build
-- (it writes last_used_at; a build under SHARE would hold it back as well).
-- The whole file: 17-38 ms at 10 000 keys, 0.12-0.16 s at 100 000, 1.3 s at
-- 1 000 000 (TestMigration209LockWindow). The time is linear in the keys, so
-- the file has no row threshold: there is no size from which on it goes
-- another way.
--
-- WITHOUT THAT WAIT: build the index before the upgrade, on the running
-- release (readers and writers go on, authentications too; that release does
-- not know the index, so its /health reads degraded from its next contract
-- check to the upgrade):
--
--     CREATE INDEX CONCURRENTLY idx_api_keys_tenant_label
--         ON context_api_keys (tenant_id, label COLLATE "C") WHERE active;
--
-- The file adopts a valid index of the name with exactly this definition, as
-- PostgreSQL deparses it. What is left of the file is the ADD COLUMN (10-56 ms
-- whatever the size; the build before took 1.6 s at 1 000 000 keys). The
-- runner cannot build it this way itself: it runs each file in one
-- transaction, where CONCURRENTLY is refused.
--
-- WHAT ELSE MAY HOLD THE NAME. An INVALID index of this definition is what an
-- aborted CONCURRENTLY build leaves; no build is running once the ADD COLUMN
-- has its lock, so the file drops it and builds. Anything else (another
-- definition, a relation that is not an index) is left alone with a WARNING:
-- the check then reads the tenant's keys as before, and the schema-contract
-- manifest stays red until the index stands (in mode enforce the binary
-- refuses to start).
--
-- `SET LOCAL lock_timeout = '3s'` (house pattern) bounds the wait for the
-- ACCESS EXCLUSIVE lock, not the build: behind a transaction that holds the
-- table longer the file fails with 55P03, rolls back with nothing changed, and
-- the next start tries again. While it waits, authentications queue behind it.
--
-- OLDER BINARY. It names its columns and never reads client_ref; it answers
-- keyset-provision with replace_ids or client_ref with 400 (unknown field).
-- Its schema-contract check finds _migrations:209 without an embedded file and
-- a column and an index it does not know, as described for migration 195.
--
-- WAY BACK (docs/operations.md, "Migration 209"), each a statement of its own,
-- with every instance that embeds this file stopped:
--     DROP INDEX CONCURRENTLY IF EXISTS idx_api_keys_tenant_label;
--     ALTER TABLE context_api_keys DROP COLUMN IF EXISTS client_ref;
--     DELETE FROM _migrations WHERE version = 209;
-- The references are lost with the column; every key keeps working.
--
-- One column and one index; no table, no function. The schema-contract
-- manifest gains both and migration_max 208 -> 209. Idempotent, forward-only.
-- Registration by the runner (store.RunMigrations).
-- =============================================================================

SET LOCAL lock_timeout = '3s';

ALTER TABLE context_api_keys ADD COLUMN IF NOT EXISTS client_ref VARCHAR(64);

DO $do$
DECLARE
    c_def   CONSTANT TEXT := 'CREATE INDEX idx_api_keys_tenant_label ON public.context_api_keys USING btree (tenant_id, label COLLATE "C") WHERE active';
    v_def   TEXT;
    v_kind  TEXT;
    v_valid BOOLEAN;
BEGIN
    SELECT c.relkind::text, pg_get_indexdef(ix.indexrelid), ix.indisvalid INTO v_kind, v_def, v_valid
      FROM pg_class c
      JOIN pg_namespace n ON n.oid = c.relnamespace
      LEFT JOIN pg_index ix ON ix.indexrelid = c.oid
     WHERE n.nspname = 'public' AND c.relname = 'idx_api_keys_tenant_label';
    IF FOUND THEN
        IF v_def IS DISTINCT FROM c_def THEN
            RAISE WARNING 'idx_api_keys_tenant_label exists but is not the index of migration 209: %. Nothing built or dropped; until it is replaced the label check of keyset-provision reads every key of the tenant. Rename it, then build the index by the statement in the header of 209_api_key_client_ref_label_index.sql; the schema-contract manifest stays red until then.',
                COALESCE(v_def, format('a relation of relkind %s, not an index', v_kind));
            RETURN;
        END IF;
        IF v_valid THEN
            RETURN;
        END IF;
        DROP INDEX public.idx_api_keys_tenant_label;
    END IF;
    CREATE INDEX idx_api_keys_tenant_label ON public.context_api_keys (tenant_id, label COLLATE "C") WHERE active;
END
$do$;

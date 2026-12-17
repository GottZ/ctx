-- =============================================================================
-- 204_pack_block_type.sql — block type 'pack': an imported foreign block an
-- operator filed, recalled damped and framed untrusted, unclaimable by a
-- client and pinned to its type by the mark
-- Part of ctx by GottZ (https://github.com/GottZ/ctx)
-- =============================================================================
-- WHAT THIS MIGRATION IS: registry DATA (one row in context_block_types, like
-- 136, 143 and 196) plus ONE trigger and ONE partial index on context_blocks,
-- and a one-time rename of the six reserved pack_* keys in pre-existing rows
-- (LEGACY ROWS below). No column is added. The file CAN write context_blocks
-- rows on an upgrade of an instance before migration 204: every row carrying one of the six
-- keys is a client legacy row and gets its keys renamed to legacy_pack_*.
--
-- WHY A TYPE: a pack is foreign text — runbooks, notes, procedures an operator
-- imported from another instance. It becomes knowledge in THIS instance, so it
-- needs the whole trust model on its own type instead of sharing
-- `knowledge` (trusted, full-pass, guard-checked) with what a person wrote.
-- The type carries:
--   retrieval damped 0.8 + untrusted  -> visible, but framed as observation
--                                        data and ranked below first-party
--                                        text (M196's measured factor)
--   guard/dream/digest/overview off    -> imported text neither archives a
--                                        block a person wrote, nor shapes the
--                                        dream graph or the topic map
--   parent.mode none                   -> a pack block has no structural parent
--   write.internal_only true           -> a client cannot claim the type
--                                        (422 reserved_type, stage_gates.go),
--                                        only the import path writes it
--   no classify rule                   -> a block becomes a pack only when its
--                                        writer names the type
-- The full config is mandatory: DecodePolicy checks "v":1 first and every
-- absent axis decodes to its WIDE default, so an incomplete row would come
-- back as a trusted, full-pass, guard-checked, client-claimable type on the
-- next reload — the exact opposite of what this type is for. Copy 196's row
-- and change the damping_factor alone if the factor is ever re-measured.
--
-- WHY THE TRIGGER, AND WHY HERE. The mark (metadata.pack_name …) is written by
-- the import path only; stripPackKeys (store/blocks.go) drops exactly the six
-- reserved mark keys (PackMarkKeys: pack_name, pack_uuid, pack_version,
-- pack_id, pack_sha256, pack_manifest_sha256) from a client write — other
-- "pack_"-prefixed keys are ordinary client metadata,
-- packGateSQL refuses a client upsert onto a marked row,
-- and the by-id client writes exclude it in their WHERE (notPackSQL) — the
-- 403 pack_protected of the handlers. None of those reaches a re-type that
-- does NOT go through a client surface: manage, MCP, the confirm of a staged
-- card, the issue verbs and psql all re-type a block by naming type_name.
-- Readers frame a block by its TYPE (IsUntrusted, the synthesis prompt's
-- untrusted frame, the guard and dream exclusions), so a type change would end
-- every one of those protections while the mark stayed. The trigger decides on
-- the row inside the statement, for every writer, exactly the shape
-- trg_block_retype (174) has for untrusted_origin:
--
--   trg_block_a_pack_type runs BEFORE INSERT OR UPDATE OF type_name, metadata,
--   FOR EACH ROW: a row whose metadata carries pack_name gets type_name =
--   'pack'. It fires for an INSERT carrying the mark as well, so a raw INSERT
--   cannot plant a block that wears a client-claimable type under the mark.
--   The name leads with "a_" so it sorts BEFORE trg_block_embed_excluded
--   (migration 176) as well as before trg_block_retype (174): 176 computes
--   NEW.embed_excluded from NEW.type_name, so a trigger that fires after it
--   would fix the type only after 176 marked the row with the never-embedded
--   type the statement named — a pack block (damped, embeddable) left with
--   embed_excluded=true and no place in the embed backfill. With this order
--   the forced 'pack' is the type 176 sees, and the marker is false.
--
-- It forces, it does not refuse: a refusal would turn every re-type attempt
-- into a 500 in the paths that do not know the class (the classifier, the
-- issue verbs), and the type is not a value those paths may legitimately
-- change. It runs BEFORE trg_block_retype alphabetically, so a forced type
-- leaves trg_block_retype's early return intact: the type did not leave, so no
-- untrusted_origin is recorded — which is correct, the block never stopped
-- being foreign text.
--
-- LEGACY ROWS. Before migration 204 a client
-- could write ANY metadata key, and the upstream metadata validation did not
-- reserve "pack_" — so an existing block of an upstream instance can carry
-- metadata.pack_name (or pack_uuid, pack_version, pack_id, pack_sha256,
-- pack_manifest_sha256) written by a client. Such a row must NOT become a
-- pack: trg_block_a_pack_type would force it to type 'pack' on its next
-- UPDATE OF metadata, and packGateSQL/notPackSQL would then refuse and hide it
-- as an unclaimable imported block (403 pack_protected) — an ordinary client
-- block silently turned into foreign text by this migration. The file
-- therefore removes the six keys from every pre-existing row BEFORE it creates
-- the trigger and re-adds each present value under the neutral key
-- legacy_<key> (legacy_pack_name, legacy_pack_uuid, …, legacy_pack_manifest_
-- sha256); every other metadata key stays, and the row's type is untouched.
-- On the supported chain this file runs before 205: pack_imports does not
-- exist yet, so no genuine imported pack block can be in the table and every
-- row carrying one of the six keys is a legacy client row. The rename is a
-- no-op on a second run (the reserved keys are already gone) and does not
-- touch rows whose metadata carries none of the keys. The migration is
-- single-shot: the runner records it once, and a manual re-execution on a
-- database that already holds genuine imported packs would treat their marks
-- as legacy — do not re-run this file against a live pack corpus.
--
-- WHY THE PACK IDENTITY INDEX. store.packClaimed asks whether a pack block
-- (live or archived — the unique index behind ON CONFLICT is partial on NOT
-- is_archived) holds (category, title, scope). It runs on every fresh write
-- whose scope has the import convention "<tenant-slug>:pack-<name>" (and is
-- skipped for every other scope), and before migration 204 its title test used
-- the provenance probe's C-collated comparison, which the provenance index
-- (predicate metadata ? 'provenance') cannot serve and the default-collation
-- trigram GiST cannot serve either — so the probe read the category's rows.
--   idx_context_pack_identity ON context_blocks (scope, category, title
--   COLLATE "C") WHERE metadata ? 'pack_name'
-- holds only pack-marked rows and answers the probe with one btree descent
-- whatever the size of the archive. store.packTitleEq reads the catalog once
-- a minute per database (packIdentityIndexReadySQL, the 187 pattern) and
-- sends the default-collation form served by the trigram GiST while the index
-- does not stand.
--
-- INDEX BUILD AND ITS RUNBOOK (the 187/193 pattern; docs/development.md, "A
-- migration with a row threshold"). The runner runs each file in ONE
-- transaction, where CONCURRENTLY is impossible. CREATE INDEX takes SHARE on
-- context_blocks until the file commits: readers go on, every INSERT, UPDATE
-- and DELETE waits, and the build reads the whole heap.
--   * A valid index of this name with exactly this definition, as PostgreSQL
--     deparses it:
--       CREATE INDEX idx_context_pack_identity ON public.context_blocks USING btree (scope, category, title COLLATE "C") WHERE (metadata ? 'pack_name'::text)
--     no-op.
--   * Below 500 000 rows (ctx_migration_rows, migration 191) and nothing of
--     this name: built inline.
--   * Above, or a name taken by anything else (another definition, an INVALID
--     index, or a relation that is not an index): WARNING, nothing built or
--     dropped, and no SHARE lock on context_blocks. Build it out of band on the
--     running binary:
--       SELECT c.relkind, i.indisvalid, pg_get_indexdef(c.oid)
--         FROM pg_class c
--         JOIN pg_namespace n ON n.oid = c.relnamespace
--         LEFT JOIN pg_index i ON i.indexrelid = c.oid
--        WHERE n.nspname = 'public' AND c.relname = 'idx_context_pack_identity';
--     No row: CREATE INDEX CONCURRENTLY idx_context_pack_identity
--         ON context_blocks (scope, category, title COLLATE "C")
--         WHERE metadata ? 'pack_name';
--     An INVALID index of that definition: DROP INDEX CONCURRENTLY first.
--     Anything else of the name: rename it, then build. Until it stands the
--     pack claim probe runs in its trigram fallback form and the
--     schema-contract manifest stays red.
--
-- LOCKS AND COST: the legacy-row rename scans context_blocks (the trigger's
-- metadata predicate is evaluated per row) and takes ROW EXCLUSIVE on the heap
-- and its indexes; it writes only rows that carry one of the six keys. The
-- registry INSERT (12 -> 13 rows) takes ROW EXCLUSIVE on context_block_types
-- and its indexes, ROW EXCLUSIVE on context_settings_audit (one audit row
-- via=sql), the transaction advisory lock of trg_block_types_embed_excluded
-- (176) on the type's name, and one ctx_settings_write notice, which every
-- instance answers with a registry reload. CREATE OR REPLACE FUNCTION/TRIGGER
-- take SHARE ROW EXCLUSIVE on context_blocks — a short catalog write, no row
-- touched, no rewrite. The index build follows the row-threshold runbook
-- above (SHARE on context_blocks inline below 500 000 rows; WARNING above).
-- The trigger adds one metadata key test per INSERT and per UPDATE that names
-- type_name or metadata.
--
-- ON CONFLICT (name, scope) DO NOTHING = idempotent (M107 doctrine): a re-run
-- never overwrites an operator's tuning of the row.
--
-- LOCKSTEP WITH internal/blocktype/builtin.go: the config below MUST decode
-- equal to the compiled-in pack policy; TestRegistryGolden_Integration diffs
-- the rows of the real chain against builtinPolicies().
--
-- REVERT (forward-only tree; to undo temporarily):
--     DROP TRIGGER IF EXISTS trg_block_a_pack_type ON context_blocks;
--     DROP INDEX CONCURRENTLY IF EXISTS idx_context_pack_identity;
-- (a re-type of a marked block then goes through; the row stays, a binary of
-- this change reads the mark). Rolling back to a binary from before this
-- change: drop the trigger as well, or a re-type it sends answers its uncoded
-- path instead of being written.
-- =============================================================================

SET LOCAL lock_timeout = '3s';

-- Drop both draft trigger names BEFORE touching rows: on a development
-- database that already has one of them, the legacy rename below is an
-- UPDATE OF metadata and would fire the trigger — forcing exactly the type
-- this migration must prevent. (On a fresh chain neither exists yet.)
DROP TRIGGER IF EXISTS trg_block_pack_type ON context_blocks;
DROP TRIGGER IF EXISTS trg_block_a_pack_type ON context_blocks;

-- LEGACY ROWS: rename the six
-- reserved pack_* keys to legacy_pack_* on pre-existing rows before the
-- trigger is created. See the header, LEGACY ROWS. On the supported chain
-- pack_imports (205) does not exist yet, so every matching row is a legacy
-- client row; the six keys are gone after the first run, so a re-run updates
-- 0 rows.
DO $legacy$
DECLARE
    v_rows BIGINT;
BEGIN
    UPDATE context_blocks
       SET metadata = (metadata
              - ARRAY['pack_name',
                      'pack_uuid',
                      'pack_version',
                      'pack_id',
                      'pack_sha256',
                      'pack_manifest_sha256'])
           || CASE WHEN metadata ? 'pack_name'            THEN jsonb_build_object('legacy_pack_name',            metadata->'pack_name')            ELSE '{}'::jsonb END
           || CASE WHEN metadata ? 'pack_uuid'            THEN jsonb_build_object('legacy_pack_uuid',            metadata->'pack_uuid')            ELSE '{}'::jsonb END
           || CASE WHEN metadata ? 'pack_version'         THEN jsonb_build_object('legacy_pack_version',         metadata->'pack_version')         ELSE '{}'::jsonb END
           || CASE WHEN metadata ? 'pack_id'              THEN jsonb_build_object('legacy_pack_id',              metadata->'pack_id')              ELSE '{}'::jsonb END
           || CASE WHEN metadata ? 'pack_sha256'          THEN jsonb_build_object('legacy_pack_sha256',          metadata->'pack_sha256')          ELSE '{}'::jsonb END
           || CASE WHEN metadata ? 'pack_manifest_sha256' THEN jsonb_build_object('legacy_pack_manifest_sha256', metadata->'pack_manifest_sha256') ELSE '{}'::jsonb END
     WHERE jsonb_typeof(metadata) = 'object'
       AND metadata ?| ARRAY['pack_name',
                             'pack_uuid',
                             'pack_version',
                             'pack_id',
                             'pack_sha256',
                             'pack_manifest_sha256'];
    GET DIAGNOSTICS v_rows = ROW_COUNT;
    IF v_rows > 0 THEN
        RAISE NOTICE 'migration 204: renamed the six reserved pack_* metadata keys to legacy_pack_* on % pre-existing block(s); no row became a pack block', v_rows;
    END IF;
END
$legacy$;

INSERT INTO context_block_types (name, scope, display_name, builtin, is_default, config) VALUES
('pack', '_global', 'Pack', true, false, '{
  "v": 1,
  "retrieval": {"policy": "damped", "damping_factor": 0.8,
                "untrusted": true},
  "guard":     {"check": false, "candidate": false, "mode": "archive", "candidates": "all"},
  "dream":     {"linkable": false},
  "digest":    {"include": false},
  "overview":  {"include": false},
  "parent":    {"mode": "none"},
  "write":     {"internal_only": true},
  "classify":  {}
}'::jsonb)
ON CONFLICT (name, scope) DO NOTHING;

CREATE OR REPLACE FUNCTION context_blocks_pack_type() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF NEW.metadata->>'pack_name' IS NOT NULL THEN
        NEW.type_name := 'pack';
    END IF;
    RETURN NEW;
END;
$$;

COMMENT ON FUNCTION context_blocks_pack_type() IS
    'trg_block_a_pack_type (migration 204): a block whose metadata carries pack_name is of type pack — a re-type or an INSERT that would give it another type is forced back. The mark is written by the import path only. The a_ prefix orders it before trg_block_embed_excluded (176), so 176 computes embed_excluded on the forced type.';

-- The old name of the unpublished draft may exist on a development database;
-- drop it so the trigger fires under the new, earlier-sorting name only.
CREATE OR REPLACE TRIGGER trg_block_a_pack_type
    BEFORE INSERT OR UPDATE OF type_name, metadata ON context_blocks
    FOR EACH ROW EXECUTE FUNCTION context_blocks_pack_type();

DO $do$
DECLARE
    -- Of the 187/193 pattern: the build at the threshold and what waits for it
    -- follow docs/development.md, "A migration with a row threshold".
    inline_rows CONSTANT BIGINT := 500000;
    c_def       CONSTANT TEXT := 'CREATE INDEX idx_context_pack_identity ON public.context_blocks USING btree (scope, category, title COLLATE "C") WHERE (metadata ? ''pack_name''::text)';
    v_kind      TEXT;
    v_def       TEXT;
    v_valid     BOOLEAN;
    v_rows      BIGINT;
BEGIN
    -- Whatever relation holds the name: CREATE INDEX could not pass a view,
    -- a table or a sequence of this name either.
    SELECT c.relkind::text, pg_get_indexdef(i.indexrelid), i.indisvalid INTO v_kind, v_def, v_valid
      FROM pg_class c
      JOIN pg_namespace n ON n.oid = c.relnamespace
      LEFT JOIN pg_index i ON i.indexrelid = c.oid
     WHERE n.nspname = 'public' AND c.relname = 'idx_context_pack_identity';

    IF FOUND THEN
        -- The definition as PostgreSQL deparses it, so a same-named index on
        -- another table, key or predicate is not adopted.
        IF v_kind = 'i' AND v_valid AND v_def = c_def THEN
            RETURN;                 -- usable, nothing to do
        END IF;
        RAISE WARNING 'idx_context_pack_identity exists but is not the pack identity index of migration 204 (valid=%): %. Nothing built or dropped; until it is replaced the pack claim probe falls back to its default-collation form at the trigram cost. Runbook in the header of 204_pack_block_type.sql; the schema-contract manifest stays red until then.',
            COALESCE(v_valid, false), COALESCE(v_def, format('a relation of relkind %s, not an index', v_kind));
        RETURN;
    END IF;

    v_rows := ctx_migration_rows('public.context_blocks', inline_rows);
    IF v_rows >= inline_rows THEN
        RAISE WARNING 'idx_context_pack_identity is missing at % rows: build it out of band (CREATE INDEX CONCURRENTLY, runbook in the header of 204_pack_block_type.sql). Until then the pack claim probe falls back to its default-collation form at the trigram cost; the schema-contract manifest stays red.',
            v_rows;
        RETURN;
    END IF;

    CREATE INDEX idx_context_pack_identity
        ON context_blocks (scope, category, title COLLATE "C")
        WHERE metadata ? 'pack_name';
END
$do$;

-- =============================================================================
-- 219_pack_mark.sql — the mark of a block that came out of a pack
-- (context_blocks.pack), the block type 'pack' and the trigger that keeps both
-- Part of ctx by GottZ (https://github.com/GottZ/ctx)
-- =============================================================================
-- What. Three things, and no row of context_blocks is written:
--
--   1. context_blocks.pack, one nullable jsonb column: the mark of a block an
--      import took from a pack. NULL for every block that is no such block,
--      which is every block there is when this file runs. Adding a nullable
--      column without a default rewrites no row.
--   2. One row in context_block_types: the type 'pack' (registry data, as
--      136, 143 and 196 added theirs).
--   3. trg_block_a_pack on context_blocks: the column is the server's, and a
--      block held at the level 'untrusted' is of the type 'pack'.
--
-- Nothing in this release writes the column: the import is a later part. This
-- file and the readers of the mark land first so that the import writes into
-- a store that already keeps what it writes.
--
-- The mark. An object, written whole by the import:
--
--   id               the pack's id, as its manifest gives it
--   name             the pack's name
--   version          the version of the pack the block was last written from
--   source           the manifest's source
--   manifest_sha256  the hash of that version's manifest
--   trust            'untrusted' or 'trusted': the level the operator gave the
--                    pack at import
--   block_sha256     the hash of the block's file in the pack, as the manifest
--                    lists it. It says whether a later version of the pack
--                    changed the block.
--   row_sha256       the hash of the row as the import stored it. It says
--                    whether the copy here was edited: the import compares it
--                    with the same hash of the row as it is now. The two
--                    hashes differ in what they cover, because the stored row
--                    need not be the file (a block is stored at the higher of
--                    the file's sensitivity and the operator's).
--
-- The trigger checks of these only what the store reads: that the mark has a
-- text id that is not empty and one of the two levels, which only an object
-- has. The rest is the import's.
--
-- Why a column and not metadata keys. A write that changes a block's content
-- replaces its metadata, and a block of a trusted pack may be edited here: a
-- mark in metadata would be gone after the first edit, or every writer would
-- have to carry it. And a key reserved in metadata would be a key a client
-- may already have written, in a block or in a pack that verifies today. The
-- column is nobody's but the server's from its first day, so no existing row
-- has to be looked at.
--
-- The two levels.
--
--   untrusted   The block is foreign text. It is of the type 'pack' (damped,
--               framed as untrusted in synthesis, out of guard, dream, digest
--               and overview, no parent) and no client writes it: not by
--               upsert, not by id, not as a parent, not as the target of
--               supersedes. The store refuses those with its own error
--               (store.ErrPackProtected, 403 pack_protected).
--   trusted     The block keeps the type the pack gave it and is an ordinary
--               block of that type: ranked, guarded, linked and editable as
--               one. The mark stays on it through every edit, because no
--               writer names the column.
--
-- Every reader of the mark asks for the level, never for the mark alone, and
-- reads anything that is not exactly 'trusted' as 'untrusted' (the SQL of
-- store.packHeldSQL, and the condition in the trigger below). The trigger
-- lets no other value in, so that rule only matters for a row written past
-- the trigger.
--
-- The trigger. trg_block_a_pack runs BEFORE INSERT OR UPDATE OF pack,
-- type_name, FOR EACH ROW:
--
--   - A statement that is not the import's cannot write the column: on an
--     insert the mark is set to NULL, on an update to the stored one. This is
--     what trg_block_retype (174) does for untrusted_origin, and here it also
--     covers the insert.
--   - The import's statements say who they are: the import sets
--     ctx.pack_writer to 'on' for its transaction (set_config with is_local),
--     and the trigger takes the mark of such a statement as written, after
--     checking its shape. The setting ends with the transaction, so a pooled
--     connection does not keep it. Whoever can set it can already run SQL as
--     the owner of the table: it keeps a client's write out, which has no SQL,
--     and it is no defence against the operator.
--   - A row whose mark holds it as untrusted gets type_name 'pack', whatever
--     a statement that is not the import's named. It forces and does not
--     refuse, as the draft of this trigger in PR #670 did and for its reason:
--     a refusal would be a 500 in the writers that re-type without knowing
--     the class (the classifier, the issue verbs), and the type is not theirs
--     to change. Such a statement names type_name, or the trigger would not
--     run for it, so the triggers on that column run too.
--   - The import's own UPDATE is held to naming the type: one that leaves a
--     held row another type than 'pack' is refused (23514,
--     ck_context_blocks_pack_type). PostgreSQL runs a trigger UPDATE OF
--     type_name only for a statement that names the column, not for one whose
--     row another trigger re-typed. Were the type forced for an UPDATE that
--     names only pack, 176 would not run and a block lowered from a type that
--     is never embedded would stay out of the embedding as a 'pack'. An
--     INSERT runs every trigger, so there the type is forced.
--
-- The name sorts before trg_block_embed_excluded (176) and trg_block_retype
-- (174). 176 computes embed_excluded from NEW.type_name and has to see the
-- forced type. 174 finds the type of a held row unchanged where a client
-- tried to re-type it and records no untrusted_origin, which is right: the
-- block never left its untrusted type.
--
-- The type row. The full config, as 196's: DecodePolicy gives every absent
-- axis its wide default, and a wide 'pack' would be the opposite of this
-- type. write.internal_only keeps a client from naming the type (422
-- reserved_type), and a type whose built-in carries that flag keeps it in
-- every scope (docs/api.md, "write.internal_only"). ON CONFLICT DO NOTHING:
-- a row named 'pack' an operator or a tenant created before this release, in
-- '_global' or in a scope of its own, stays as it is and is reported below,
-- because it decides how a held block of its scopes is read. The framing does
-- not depend on it (the query path frames a held block by its mark as well),
-- the damping and the pipelines do.
--
-- No index. Nothing here looks a block up by its pack; the import will, and
-- the index comes with the statement it serves.
--
-- Running it again changes nothing. Locks: context_blocks first (the column
-- and the trigger), then the row of context_block_types.
-- =============================================================================

SET LOCAL lock_timeout = '3s';

ALTER TABLE context_blocks
    ADD COLUMN IF NOT EXISTS pack JSONB;

COMMENT ON COLUMN context_blocks.pack IS
    'The mark of a block an import took from a pack, NULL for every other block (migration 219): id, name, version, source, manifest_sha256, trust (untrusted or trusted), block_sha256, row_sha256. Written only by the import, in a transaction that sets ctx.pack_writer; trg_block_a_pack keeps every other statement from changing it.';

CREATE OR REPLACE FUNCTION context_blocks_pack() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF current_setting('ctx.pack_writer', true) IS DISTINCT FROM 'on' THEN
        -- Not the import: the column keeps what it holds.
        IF TG_OP = 'INSERT' THEN
            NEW.pack := NULL;
        ELSE
            NEW.pack := OLD.pack;
        END IF;
    ELSIF NEW.pack IS NOT NULL
          -- Only an object has a member: anything else has no id.
          AND (jsonb_typeof(NEW.pack->'id') IS DISTINCT FROM 'string'
               OR NEW.pack->>'id' = ''
               OR jsonb_typeof(NEW.pack->'trust') IS DISTINCT FROM 'string'
               OR NEW.pack->>'trust' NOT IN ('untrusted', 'trusted')) THEN
        RAISE EXCEPTION 'the pack mark of block % is not an object with a text id and a trust of untrusted or trusted', NEW.id
            USING ERRCODE = 'check_violation',
                  CONSTRAINT = 'ck_context_blocks_pack_mark';
    END IF;
    -- Held as untrusted: of the type pack. Anything but exactly 'trusted'
    -- holds, so a mark written past this trigger is read closed.
    IF NEW.pack IS NOT NULL AND NEW.pack->>'trust' IS DISTINCT FROM 'trusted' THEN
        -- The import's UPDATE names the type itself. A type this trigger set
        -- in an UPDATE that did not name type_name would be one the triggers
        -- on that column (176, 174) never saw: embed_excluded would stay the
        -- old type's.
        IF TG_OP = 'UPDATE' AND NEW.type_name IS DISTINCT FROM 'pack'
           AND current_setting('ctx.pack_writer', true) IS NOT DISTINCT FROM 'on' THEN
            RAISE EXCEPTION 'block % is held as untrusted by its pack mark and the statement leaves it the type %: the import sets type_name to pack in the same UPDATE', NEW.id, NEW.type_name
                USING ERRCODE = 'check_violation',
                      CONSTRAINT = 'ck_context_blocks_pack_type';
        END IF;
        NEW.type_name := 'pack';
    END IF;
    RETURN NEW;
END;
$$;

COMMENT ON FUNCTION context_blocks_pack() IS
    'trg_block_a_pack (migration 219): keeps context_blocks.pack server-written (only a transaction that sets ctx.pack_writer to on changes it; its mark must be an object with a text id and a trust of untrusted or trusted, 23514 ck_context_blocks_pack_mark) and gives a block held as untrusted the type pack (the import''s own UPDATE has to name that type, 23514 ck_context_blocks_pack_type). Named to run before trg_block_embed_excluded (176) and trg_block_retype (174).';

CREATE OR REPLACE TRIGGER trg_block_a_pack
    BEFORE INSERT OR UPDATE OF pack, type_name ON context_blocks
    FOR EACH ROW EXECUTE FUNCTION context_blocks_pack();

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

DO $report$
DECLARE
    v_scopes TEXT;
BEGIN
    SELECT string_agg(scope, ', ' ORDER BY scope) INTO v_scopes
      FROM context_block_types
     WHERE name = 'pack'
       AND NOT (scope = '_global' AND builtin
                AND config->'retrieval'->'untrusted' = 'true'::jsonb
                AND config->'write'->'internal_only' = 'true'::jsonb);
    IF v_scopes IS NOT NULL THEN
        RAISE WARNING 'migration 219: a block type named pack existed before this release in % and is kept as it is. It is not the type this release ships, and a block an import holds as untrusted takes the type of that name: compare the row with the one in 219_pack_mark.sql (ctx types get pack) before importing a pack there.', v_scopes;
    END IF;
END
$report$;

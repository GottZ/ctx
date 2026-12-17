-- =============================================================================
-- 205_pack_import.sql — the import state of a ctx-pack/1 window import
-- (sensitivity binding included).
-- Part of ctx by GottZ (https://github.com/GottZ/ctx)
-- =============================================================================
-- WHAT THIS MIGRATION IS: one table, pack_imports. No column on any existing
-- table, no trigger, no row of context_blocks is read or written here.
--
-- WHY A TABLE: the import is a three-step protocol (begin / window × N /
-- finish), and the state that makes it trustworthy lives on the SERVER, not in
-- the client. `begin` decides the manifest (format, caps, root hash) and the
-- pack identity, `window` writes one window and books its budget, `finish`
-- says whether the pack is complete. Between those calls the server has to
-- remember, per pack: which manifest was accepted, how many windows it takes,
-- how many arrived, and how many blocks the manifest holds. Without a row a
-- window could name any manifest it liked, and `finish` could only trust the
-- client's own count — the exact inversion the trust rules forbid
-- ("die Antwort ist die Wahrheit, nicht die Erfolgsmeldung").
--
-- WHY pack_uuid IS THE PRIMARY KEY: the pack identity is assigned by the
-- server at the first import and bound to every later write of the pack
-- A later import in the same scope must
-- carry the SAME uuid — otherwise a pack with the same name and a higher
-- version could be slipped in and replace foreign content. `begin` reads the
-- marked blocks of the scope, refuses a scope whose marked blocks disagree
-- (409 pack_identity_mismatch), and reuses the uuid it finds; the row keyed by
-- that uuid is what the windows and the finish address.
--
-- WHY ONE IMPORT ROW PER (scope, pack_name, pack_version): the UNIQUE
-- constraint below carries the promise. (The v1 shape's nullable project_id —
-- and its partial index — were dropped in an earlier iteration: no
-- column ever carried a non-NULL project, so only the NULL rows existed and
-- the UNIQUE above covers them directly.)
--
-- WHY manifest IS JSONB AND NOT A CHILD TABLE: it is the blocks array of
-- pack.json — a list of {file, sha256}, at most MaxBlocks (1000) entries,
-- written once by `begin` and read once per window (the file must be in the
-- list, the bytes must hash to the listed sha256) and once by `finish` (the
-- count). A child table would add 1000 rows per pack for a value that is never
-- queried by anything but its own import. The manifest_sha256 column is the
-- same value pack.json carries (format rule 4) and is written into every
-- block's mark, so an update can prove it compares the same block list.
--
-- WHY windows_done IS A COUNTER, NOT A SET: a resumed import starts a fresh
-- `begin` (which resets the counter). MarkWindowDone increments only while
-- `windows_done < windows_total`; a window arriving after the total is in is
-- refused 409 import_state. The counter does not record which index arrived,
-- so a repeated window still bumps it while it is below the total; the
-- completeness guarantee is therefore NOT the counter alone: finish requires
-- windows_done >= windows_total AND counts the live blocks of this version's
-- manifest in the same transaction (present == blocks_expected), so a skipped
-- or duplicate window cannot pass as complete. windows_total is the plan begin
-- stored: ceil(blocks/window_size) by default, or the client's `windows` when
-- it planned more byte-bounded windows.
--
-- WHY sensitivity IS STORED ON THE IMPORT ROW (fail-closed DEFAULT): `begin`
-- is the trust boundary and takes the operator's sensitivity (stored as
-- `manual`).
-- An earlier version re-read the window's own sensitivity line and fell back to the INSTANCE
-- default when a window omitted it — a client that did not repeat the level
-- per window silently wrote the blocks at whatever the instance default
-- happened to be (a fail-open drift from the level the operator chose in
-- `begin`). The level is stored on the import row and every window reads it
-- back: an omitted sensitivity yields the stored value, a differing one is
-- `409 import_state`. The DEFAULT is 'credentials' as the fail-closed net for
-- a raw INSERT that names no level (the highest level, so such a row can
-- neither leak foreign text to a wider reader nor pass it to a backend that
-- may not see it); `begin` always writes the operator's level explicitly (the
-- Go side falls back to 'credentials' when a caller passes none). NULL is not
-- an option because it would fall back to an empty sensitivity in the window
-- path, the very defect this column closes.
--
-- LOCKS AND COST: CREATE TABLE takes no lock on an existing relation (a new
-- relation), the indexes are built empty. No backfill, no rewrite. The
-- table is small by construction: one row per import, at most one open row per
-- (scope, pack_name) in flight.
--
-- REVERT (forward-only tree; to undo temporarily):
--     DROP TABLE IF EXISTS pack_imports;
-- (a binary of this change then answers begin/window/finish with a 500 on the
-- missing relation; the blocks it already wrote keep their mark and stay
-- readable.)
-- =============================================================================

SET LOCAL lock_timeout = '2s';

CREATE TABLE IF NOT EXISTS pack_imports (
    pack_uuid       UUID PRIMARY KEY,
    scope           VARCHAR(50) NOT NULL,
    pack_name       VARCHAR(19) NOT NULL,
    pack_version    INTEGER NOT NULL CHECK (pack_version >= 1),
    manifest_sha256 TEXT NOT NULL,
    manifest        JSONB NOT NULL,
    windows_total   INTEGER NOT NULL CHECK (windows_total >= 0),
    windows_done    INTEGER NOT NULL DEFAULT 0 CHECK (windows_done >= 0),
    blocks_expected INTEGER NOT NULL CHECK (blocks_expected >= 1),
    state           TEXT NOT NULL DEFAULT 'open' CHECK (state IN ('open', 'complete')),
    sensitivity     TEXT NOT NULL DEFAULT 'credentials',
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT uq_pack_imports_identity UNIQUE (scope, pack_name, pack_version)
);

COMMENT ON TABLE pack_imports IS
    'pack_imports (migration 205): the server-side state of a ctx-pack/1 window import — the accepted manifest, its window count and the delivered windows. Written by /api/pack/import/{begin,window,finish} only.';
COMMENT ON COLUMN pack_imports.pack_uuid IS
    'The pack identity the server assigned at the first import and bound to every later write of the pack. A later import in the same scope must carry it; a differing identity is 409 pack_identity_mismatch.';
COMMENT ON COLUMN pack_imports.manifest IS
    'The blocks array of pack.json: [{file, sha256}]. Every window block is checked against it (file listed, bytes hash to the sha256) before it is written.';
COMMENT ON COLUMN pack_imports.sensitivity IS
    'The operator sensitivity chosen at begin (credentials|personal|internal|public, stored manual). Every window of the import writes blocks at THIS level; a window naming another level is 409 import_state. Default credentials = fail-closed net for a raw INSERT that names no level; BeginPackImport always writes the operator level explicitly.';

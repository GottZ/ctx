-- =============================================================================
-- 218_install_search_default.sql — in a new installation a text search leaves
-- out the types query never ranks, an upgraded one keeps what it had
-- (context_install.leave_out_never_ranked_default, issue #342)
-- Part of ctx by GottZ (https://github.com/GottZ/ctx)
-- =============================================================================
-- What. One more column in the row of migration 192: the value
-- search.leave_out_never_ranked takes when neither the environment nor a
-- settings row sets it. true on a database this release installs, false on
-- every database it upgrades. ctxd reads it at boot, after the migrations
-- (store.LoadSearchInstallDefault), and hands it to the config loader as the
-- installation's default (config.SetSearchInstallDefault): the effective value
-- then reports the source "install". The built-in default of the key stays
-- false, and nothing here writes context_settings: a value an operator chose,
-- its source and its audit rows are what they were.
--
-- Why a row and not a new built-in default. With the key on, a client that
-- finds a checkpoint by text without naming its type finds nothing:
-- ctx_checkpoint before 0.16.0 would start a new chain at every compaction.
-- An installation that has such a client gets no other answer from an upgrade.
--
-- What is new. The run that finds no migration history, and only that one: the
-- runner sets ctx.fresh_install to 'on' for the files of that run and to 'off'
-- for those of every other (store.freshInstallSetting). What the tables hold
-- does not count. An installation without a single block has a history, and so
-- has a restored dump. The cases, and those of a first boot that stops halfway
-- or runs beside a second one, are those of migration 192 (its header), except
-- for a dump restored over a new installation: see below.
--
-- Restored over a database this release installed, a dump of an earlier release
-- counts as an upgrade only if its rows replace those of _migrations
-- (pg_restore --clean, or every table emptied first): the next boot applies
-- this file again and writes false. Otherwise the rows of _migrations and
-- context_install stay, and so does the true.
--
-- DEFAULT false is for a row loaded from a dump without the column.
--
-- Cost and locks. ACCESS EXCLUSIVE on context_install, a table of one row that
-- only a booting ctxd and a dump read. Beside a running pg_dump the file gives
-- up after 3 s; the next start after the dump has ended applies it.
--
-- Idempotent: ADD COLUMN IF NOT EXISTS; the UPDATE leaves the one row.
--
-- Way back: docs/operations.md, "Migration 218". An older binary does not read
-- the column; in contract.mode enforce it does not start beside it.
-- =============================================================================

SET LOCAL lock_timeout = '3s';

ALTER TABLE context_install
    ADD COLUMN IF NOT EXISTS leave_out_never_ranked_default BOOLEAN NOT NULL DEFAULT false;

COMMENT ON COLUMN context_install.leave_out_never_ranked_default IS
    'search.leave_out_never_ranked when neither the environment nor a settings row sets it: true where the first migration run already had migration 218.';

UPDATE context_install
   SET leave_out_never_ranked_default = COALESCE(current_setting('ctx.fresh_install', true) = 'on', false)
 WHERE singleton;

-- =============================================================================
-- 214_arm_runs.sql — a background arm knows across a restart when it last ran
-- (issue #838)
-- Part of ctx by GottZ (https://github.com/GottZ/ctx)
-- =============================================================================
-- What. One row per background arm whose interval is long against the life of a
-- process: when its last run ended, or began when it has not ended, and how many
-- turns it has had. The overview rebuild, the topic labeling, the six-hour
-- janitor, the block-count reconcile and the recall check read it
-- (internal/events/arm_turns.go).
--
-- Why. They counted their interval from the start of ctxd. An installation that
-- is deployed more often than every six hours never reached the overview rebuild
-- and the janitor: the root map of one stood for a day on 2026-12-22. Three of
-- the five leave nothing behind that says when they last ran. The overview has
-- its journal (graph_overview_run) and the recall check its rows
-- (context_recall_runs), which are read as well. The journal cannot hand a turn
-- to one of several instances that find it due in the same moment, and the rows
-- come after a measurement, so they do not show one its process did not survive.
--
-- turns decides who runs: an instance that finds the arm due writes its row only
-- if turns is what it read (store.TakeArmTurn), so of several one gets the turn.
-- It is the position of the round over the tenants too, so the round goes on
-- where it stood and does not begin at the first tenant after every start. No
-- row names a tenant or a scope: a tenant's delete has nothing to do here.
--
-- The table starts empty. An arm without a row has never run, as far as this
-- table knows, and is due unless its journal or its rows say otherwise
-- (docs/operations.md, "Migration 214").
--
-- Cost and locks. CREATE TABLE of a new table: nothing that exists is read or
-- locked. SET LOCAL lock_timeout is the house pattern, a guard against a wait
-- nobody expects here.
--
-- Idempotent: CREATE TABLE IF NOT EXISTS.
--
-- Way back: DROP TABLE context_arm_runs; DELETE FROM _migrations WHERE
-- version = 214. An older binary does not know the table and counts from its
-- start, as before.
-- =============================================================================

SET LOCAL lock_timeout = '3s';

CREATE TABLE IF NOT EXISTS context_arm_runs (
    arm         TEXT        PRIMARY KEY,
    -- The end of the last run; its beginning while it is under way, and for good
    -- when the process ended first.
    last_run_at TIMESTAMPTZ NOT NULL,
    turns       BIGINT      NOT NULL
);

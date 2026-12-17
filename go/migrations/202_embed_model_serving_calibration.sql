-- =============================================================================
-- 202_embed_model_serving_calibration.sql — the register names the model whose
-- vectors the serving column holds (context_embed_models.serving), and a
-- model carries the cosine values measured for it (calibration)
-- Part of ctx by GottZ (https://github.com/GottZ/ctx)
-- =============================================================================
-- What. Every value ctx decides on by an absolute cosine (the duplicate
-- guard's thresholds first) was measured on one embedding model and means
-- nothing on another: the same pair of texts lies at 0.98 under one model and
-- at 0.995 under the next. Until this migration no row said which model's
-- vectors context_blocks.embedding holds — embedmigration.ServingModel derived
-- it from the newest migration row, taking its from_model as true whenever the
-- row was not done, also for a row that was aborted and whose from_model was
-- never checked — and no row held a model's values.
--
-- (1) serving BOOLEAN NOT NULL DEFAULT false, at most one row true
--     (uq_context_embed_models_serving, a unique index on a constant over the
--     true rows). Written only by the two swap transactions of a re-embed
--     migration (events.runConfirmSwapTx: to_model, runRollbackSwapTx:
--     from_model), in the transaction that renames the columns, flips the
--     backends' model_map and moves the migration's status — so the vectors,
--     the backend that embeds new ones and the pointer change together and a
--     reader sees all of them or none. Set here once from the newest
--     migration that swapped the columns: to_model of a done one, from_model
--     of a rolled-back one. A migration that never swapped (pending to
--     verifying, aborted) proves nothing about the column — its from_model
--     was never checked against it — and is not read. Without a swapped
--     migration nothing says which model the column holds, and no row is
--     set: ServingModel answers from the migration rows as before, and every
--     value falls back to what the code ships (the values of
--     qwen3-embedding-8b) — an installation that never migrated keeps
--     exactly its behaviour. The first confirm sets it.
-- (2) calibration JSONB, NULL = not calibrated: the cosine values measured for
--     the model, validated by embedmigration.SetCalibration when written —
--     {"guard": {"threshold_duplicate": d, "threshold_review": r,
--                "types": {"<type>": {"threshold_duplicate": …, "threshold_review": …}}},
--      "source": "<where the numbers come from>"}. The row of
--     qwen3-embedding-8b gets the guard thresholds ctx shipped for it (0.98 /
--     0.92, the 011 line, and the issue type's 0.97 / 0.90 of the 084 line:
--     blocktype.ShippedGuardCalibration): nothing changes for it. The model
--     the pointer names, when this migration sets one and the model has no
--     calibration, gets the same numbers — they were in effect for it, so an
--     installation that migrated before 202 decides as before. Every other
--     model has none until an operator writes them (docs/operations.md,
--     migration 202); a re-embed migration does not confirm onto a model
--     without them.
-- (3) A block type's own guard thresholds (context_block_types.config ->
--     guard.threshold_duplicate / threshold_review) are cosines of the model
--     they were set under. The row carries that model as a stamp in its
--     metadata (metadata.embed_model — not in config, which an older binary
--     decodes strictly and would refuse with a key it does not know), and a
--     guard bound to a serving model counts the row's thresholds only while
--     the stamp names it (blocktype.Set.GuardThresholds). The type writes
--     stamp a row with the serving model when they name a threshold. Here:
--     where this migration sets the pointer, every row that sets a threshold
--     and has no stamp is stamped with the pointed model — they were in
--     effect for it, the issue row's 0.97 / 0.90 included. Without a pointer
--     no row is stamped: an unstamped threshold counts while no model is
--     named, and the first confirm stamps the rows with the model it leaves
--     (events.bindFirstSwitch).
-- (4) The same for the settings of the cosine scale (config.CosineScaleKeys:
--     query.semantic_floor, recall_check.epsilon): a context_settings row of
--     one of them counts only while its stamp (metadata.embed_model) names
--     the serving model (settings.bindCosineRows); a write through the
--     settings API stamps it. Here: where the pointer is set, the rows of the
--     two keys without a stamp are stamped with the pointed model.
--
-- No row of context_blocks is touched. An older binary reads the register by
-- column name and neither of the two new columns: it keeps working, derives
-- the serving model as before and never writes the pointer — a cutover or
-- rollback it confirms leaves the pointer on the model it replaced; the next
-- binary of this line corrects nothing by itself (docs/operations.md,
-- migration 202, has the statement). Its schema-contract check finds 202
-- without a file (breaking drift): it starts in contract mode warn, not in
-- enforce.
-- =============================================================================

SET LOCAL lock_timeout = '3s';

ALTER TABLE context_embed_models
    ADD COLUMN IF NOT EXISTS serving     BOOLEAN NOT NULL DEFAULT false,
    ADD COLUMN IF NOT EXISTS calibration JSONB;

ALTER TABLE context_embed_models DROP CONSTRAINT IF EXISTS chk_context_embed_models_calibration_object;
ALTER TABLE context_embed_models ADD CONSTRAINT chk_context_embed_models_calibration_object
    CHECK (calibration IS NULL OR jsonb_typeof(calibration) = 'object');

CREATE UNIQUE INDEX IF NOT EXISTS uq_context_embed_models_serving
    ON context_embed_models ((true)) WHERE serving;

-- The guard thresholds ctx ships (blocktype.ShippedGuardCalibration): the
-- default of every type, and the issue type's own of the 084 line.
UPDATE context_embed_models
   SET calibration = jsonb_build_object(
         'guard', jsonb_build_object(
             'threshold_duplicate', 0.98, 'threshold_review', 0.92,
             'types', jsonb_build_object('issue',
                 jsonb_build_object('threshold_duplicate', 0.97, 'threshold_review', 0.90))),
         'source', 'the guard thresholds ctx shipped for this model before migration 202 (the 011 line; issue: the 084 line)')
 WHERE model_key = 'qwen3-embedding-8b' AND calibration IS NULL;

UPDATE context_embed_models
   SET serving = true
 WHERE NOT EXISTS (SELECT 1 FROM context_embed_models WHERE serving)
   AND model_key = (SELECT CASE WHEN m.status = 'done' THEN m.to_model ELSE m.from_model END
                      FROM context_embed_migrations m
                     WHERE m.status IN ('done', 'rolled_back')
                     ORDER BY m.created_at DESC
                     LIMIT 1);

-- The model the pointer names now had the shipped thresholds in effect until
-- here, whatever its name: it keeps them as its calibration, and an
-- installation that migrated before 202 decides as before.
UPDATE context_embed_models
   SET calibration = jsonb_build_object(
         'guard', jsonb_build_object(
             'threshold_duplicate', 0.98, 'threshold_review', 0.92,
             'types', jsonb_build_object('issue',
                 jsonb_build_object('threshold_duplicate', 0.97, 'threshold_review', 0.90))),
         'source', 'the guard thresholds in effect for this model when migration 202 named it the serving model: the values ctx ships, measured on qwen3-embedding-8b — measure and write the model''s own (docs/operations.md, migration 202)')
 WHERE serving AND calibration IS NULL;

-- (3) The type rows' own thresholds were in effect for the model the pointer
-- now names: stamped with it.
UPDATE context_block_types
   SET metadata = metadata || jsonb_build_object('embed_model', (SELECT model_key FROM context_embed_models WHERE serving))
 WHERE EXISTS (SELECT 1 FROM context_embed_models WHERE serving)
   AND (config->'guard' ? 'threshold_duplicate' OR config->'guard' ? 'threshold_review')
   AND NOT metadata ? 'embed_model';

-- (4) The cosine-scale settings rows were in effect for it as well.
UPDATE context_settings
   SET metadata = metadata || jsonb_build_object('embed_model', (SELECT model_key FROM context_embed_models WHERE serving))
 WHERE EXISTS (SELECT 1 FROM context_embed_models WHERE serving)
   AND key IN ('query.semantic_floor', 'recall_check.epsilon')
   AND NOT metadata ? 'embed_model';

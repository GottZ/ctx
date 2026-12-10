-- =============================================================================
-- 199_dream_keywords_json_artifacts.sql — dream keywords whose first entry is
-- a piece of the JSON answer instead of a term are dropped, so the block's
-- next dream generates them again (issue #604)
-- Part of ctx by GottZ (https://github.com/GottZ/ctx)
-- =============================================================================
-- What. context_blocks.dream_keywords and dream_keywords_generated_at are set
-- to NULL where dream_keywords[1] is one of 'concepts', 'keywords', 'error',
-- 'true'. Nothing else of the row changes. A block without keywords gets them
-- from the dream model at its next regular pick (dream.go, step 2: generated
-- when dream_keywords is empty, then stored); no cooldown is touched, so the
-- recomputation spreads over the picks as they come due.
--
-- Why. The keyword prompt asked for a bare JSON array while
-- dream.json_mode=strict sends the same call with the JSON-mode marker,
-- which forces an object. The production model resolved the contradiction in
-- shapes the parser read wrongly, and keywords are stored until the block's
-- title or content changes, so every later cycle searched with them:
--   concepts  {"concepts":[...]}: the regex salvage took the key as keyword 1
--   keywords  {"keywords":[...]}: the same, under the other key
--   error     {"error":"..."} / {"error":{"message":...,"type":...}}: an API
--             error the model invented; key, message, type and code stored
--   true      {"<term>":"true", ...}: the pair branch took the values (all
--             "true") and dropped the terms
-- Since issue #604 the prompt asks for {"keywords":[...]}, the parser reads
-- an object that wraps one array as that array, and an object without
-- keywords is a parse error. Counted on the maintainer's instance on
-- 2026-12-10: 698 + 4 + 10 + 5 = 717 of 2 616 blocks with keywords, each word
-- only at position 1 when it occurs there (no other structural word of a JSON
-- answer — message, type, code, key, value, properties, required, items,
-- result, null, false — is keyword 1 of any block). Keyword sets with other
-- defects (a description or a whole title as a keyword, numbers) are not
-- named by a word and are left alone.
--
-- Cost and locks. One sequential read of context_blocks (no index serves
-- dream_keywords[1]; 15 MB of heap and 5 ms for 11 583 rows on that instance,
-- linear in the rows), ROW EXCLUSIVE on the table — readers and writers of
-- other rows go on — and a row lock on each matched row until the commit. A
-- matched row written meanwhile by another ctx process on the same database
-- is waited for; lock_timeout 3s fails the boot instead of queueing behind a
-- long transaction, and the next start retries. Every matched row fires the
-- row triggers of an UPDATE (trg_block_write: one ctx_block_write NOTIFY per
-- row at the commit), as the dream's own keyword write does. The model calls
-- come later, one per block at its pick (p50 1.9 s, p90 4.8 s over the 623
-- keyword calls of the 30 days to 2026-12-10 on that instance: about 23
-- minutes of model time for the 717 blocks at p50).
--
-- Idempotent: a second run finds no row whose keyword 1 is one of the words.
--
-- An older binary on a database with 199 regenerates the keywords at the
-- next pick with its own prompt and parser — the shapes above again, before
-- the release with issue #604. Way back: none needed; the dropped keywords
-- were artifacts, and no code reads dream_keywords_generated_at (the reuse
-- reads dream_keywords).
-- =============================================================================

SET LOCAL lock_timeout = '3s';

UPDATE context_blocks
   SET dream_keywords = NULL,
       dream_keywords_generated_at = NULL
 WHERE dream_keywords[1] IN ('concepts', 'keywords', 'error', 'true');

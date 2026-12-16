-- =============================================================================
-- 200_embed_model_prefixes.sql — the instruction prefixes an embedding model
-- is used with live in its register row (context_embed_models.query_prefix,
-- document_prefix), and a register write reaches every ctxd
-- Part of ctx by GottZ (https://github.com/GottZ/ctx)
-- =============================================================================
-- What. ctx puts an instruction prefix in front of every text it embeds: one
-- for a search query, one for a document. Until this migration that was one
-- pair in the code for every model ("Instruct: Represent the query for
-- retrieving relevant documents\nContent: " and "Instruct: Represent the
-- document for retrieval\nContent: ", embed.Prefix.Builtin). A model trained
-- with other prefixes loses retrieval quality under that pair, so the pair
-- becomes a property of the model, kept where the identity of its vector space
-- already is: its row in context_embed_models (114). An operator registers a
-- model with its prefixes through `ctx admin embed-migration register`
-- (manage embed-migration-register) — no release is needed for a model the
-- code has never heard of.
--
-- (1) query_prefix TEXT, document_prefix TEXT, both nullable, no default:
--     NULL  — ctx's built-in prefix of that side (the pair above, frozen: it
--             is part of the space of every vector made without a register
--             prefix);
--     ''    — no prefix: the text goes to the model as it is;
--     other — that text, byte for byte, in front of the embedded text.
--     No row changes: qwen3-embedding-8b keeps NULL/NULL, the prefixes its
--     stored vectors were made with. A model without a register row embeds
--     with the built-in pair as before (fresh installations, alias names of
--     an equivalent serving such as a fallback row's own model string).
-- (2) trg_embed_models_notify: the shared hot-reload channel
--     (notify_settings_write, ctx_settings_write) with entity
--     context_embed_models. The listener reloads the backend pool: the
--     register is read into the pool snapshot in the same reload as
--     context_backends, so the model a role resolves to and the prefixes it
--     embeds under always come from one read — a cutover's model_map flip and
--     its prefixes change in one snapshot swap, never one after the other.
--     The payload's key is NULL (the table has no key or name column); the
--     listener routes on entity alone.
--
-- Each embed call looks its prefixes up in the snapshot it already holds (a
-- map read), never in the database. The embed cache keys on the prefix text
-- as well (embedcache.HashKey): a key made with the built-in prefix is the
-- key of before this migration, so the cache stays valid for every model
-- without a register prefix; any other prefix text gives other keys, so a
-- changed prefix never answers with a vector of the old one.
--
-- An older binary on a database with 200 reads neither column and embeds
-- every model with the built-in pair: register a model with other prefixes
-- only once every ctxd on the database runs a release with this migration.
-- Way back: the data needs none; the columns stay NULL for every row written
-- before 200. An older binary's schema-contract check reports 200 as breaking
-- drift (its file, the trigger): it boots in contract mode warn, not in
-- enforce — docs/operations.md, migration 200, has the catalog way back.
-- =============================================================================

SET LOCAL lock_timeout = '3s';

ALTER TABLE context_embed_models
    ADD COLUMN IF NOT EXISTS query_prefix    TEXT,
    ADD COLUMN IF NOT EXISTS document_prefix TEXT;

DROP TRIGGER IF EXISTS trg_embed_models_notify ON context_embed_models;
CREATE TRIGGER trg_embed_models_notify
    AFTER INSERT OR UPDATE OR DELETE ON context_embed_models
    FOR EACH ROW EXECUTE FUNCTION notify_settings_write();

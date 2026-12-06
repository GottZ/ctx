-- =============================================================================
-- 198_api_key_scope_narrowing.sql — a key can require per-request scope
-- narrowing: context_api_keys.scope_narrowing, its audit, and ctx_auth /
-- ctx_auth_by_id carrying it (Achse 02, cluster C-2)
-- Part of ctx by GottZ (https://github.com/GottZ/ctx)
-- =============================================================================
-- What. A request may narrow its key to scopes it names (X-Context-Read-
-- Scopes / X-Context-Write-Scope, handler/narrowing.go). A key with
-- scope_narrowing = 'required' answers every request WITHOUT a narrowing with
-- 403 scope_narrowing_required, except GET /api/whoami, so a client that
-- forgets the narrowing, an old client, or another tool holding the same key
-- reaches nothing; with a narrowing it may do exactly what the narrowing
-- allows. 'optional' — every existing key, and the default — keeps today's
-- behaviour. Set through api-key-create and api-key-update (tenant-admin,
-- like write_scopes); the check is the handler's (narrowAuth), the column is
-- the state.
--
-- (1) context_api_keys.scope_narrowing TEXT NOT NULL DEFAULT 'optional'
--     CHECK (optional | required) — the tenant_role pattern of 059. NOT part
--     of the store's shared key reads that migration tests run against older
--     schemas: insertApiKeyTx names the column only for a 'required' key (an
--     'optional' one gets the default), so the mint paths keep working on a
--     database before 198.
-- (2) The audit (160): audit_state_api_key gains the key scope_narrowing and
--     trg_api_keys_audit_upd fires on it — turning the requirement on or off
--     is an audited 'update' row like a change of write_scopes
--     (internal/store/audit_classification_test.go pins the column audited).
--     From this migration on every api_key audit row carries the key; older
--     rows stay as written.
-- (3) ctx_auth_by_id and ctx_auth of 095 gain the column scope_narrowing,
--     LAST (named SELECTs in internal/auth: an older binary on the same
--     database selects its eleven columns and does not see the new one). The
--     result type changes, so both functions are dropped and created in this
--     transaction. ctx_auth_by_id reads the column in the RETURNING of its
--     last_used_at UPDATE, i.e. from the row version it locked: a concurrent
--     api-key-update of the key is waited for and its committed value read.
--     Nothing caches an authentication, so a switch applies from the next
--     request on; a request already running keeps the value it was admitted
--     with. The sentinel rows (unknown or inactive key, inactive tenant or
--     principal) read 'required': they authorise nothing, and a reader of
--     the column of an invalid row reads the stricter value.
--
-- Cost and locks. ADD COLUMN with a constant default rewrites no row; the
-- CHECK is verified with one scan of context_api_keys, under the ACCESS
-- EXCLUSIVE lock the ADD COLUMN takes until the commit. During that window
-- every authentication waits (ctx_auth_by_id writes last_used_at), as does
-- every key write of another ctx process on the same database. The table
-- holds one row per api key (max_keys per tenant, 50 by default); measured
-- (TestMigration198LockWindow, docs/operations.md "Migration 198"): the
-- whole file 46 ms on 100 000 keys and 215 ms on 1 000 000, where an
-- authentication that started 50 ms in waited 167 ms. Done inline, without a
-- row threshold: the scan is linear in keys, not in blocks. CREATE TRIGGER
-- takes SHARE ROW EXCLUSIVE on the same table, inside the same window.
-- DROP/CREATE FUNCTION locks no table; a session that calls ctx_auth
-- meanwhile uses the old definition until the commit. lock_timeout 3s fails
-- the boot instead of queueing behind a long transaction; the next start
-- retries.
--
-- An older binary on a database with 198 selects its named columns and
-- serves every key, a required one included, WITHOUT the requirement: the
-- check lives in the binary. Before rolling the binary back, deactivate the
-- keys that require narrowing, or accept that each of them then reaches
-- everything its own rights allow.
--
-- Idempotent: ADD COLUMN IF NOT EXISTS (with its CHECK only when the column
-- is new), CREATE OR REPLACE FUNCTION, DROP TRIGGER IF EXISTS + CREATE, DROP
-- FUNCTION IF EXISTS + CREATE.
--
-- Way back, in this order, one statement each: DROP FUNCTION ctx_auth(TEXT);
-- DROP FUNCTION ctx_auth_by_id(UUID); the CREATE FUNCTION ctx_auth_by_id and
-- CREATE FUNCTION ctx_auth of 095 (113_baseline.sql, section
-- 095_ctx_auth_principal.sql); the CREATE OR REPLACE FUNCTION
-- audit_state_api_key of 160; DROP TRIGGER trg_api_keys_audit_upd ON
-- context_api_keys and the CREATE TRIGGER of 160; ALTER TABLE
-- context_api_keys DROP COLUMN scope_narrowing; DELETE FROM _migrations
-- WHERE version = 198 (so a later upgrade applies it again). A key that
-- required narrowing answers unnarrowed requests again after that. The audit
-- rows stay (append-only history). TestMigration198WayBack runs exactly
-- these statements.
-- =============================================================================

SET LOCAL lock_timeout = '3s';

-- 1. The requirement.
ALTER TABLE context_api_keys
    ADD COLUMN IF NOT EXISTS scope_narrowing TEXT NOT NULL DEFAULT 'optional'
        CHECK (scope_narrowing IN ('optional', 'required'));

-- 2. The audit: the projection and the update trigger of 160, with
--    scope_narrowing.
CREATE OR REPLACE FUNCTION audit_state_api_key(k context_api_keys)
    RETURNS JSONB AS $$
    SELECT jsonb_build_object(
        'label', k.label, 'home_scope', k.home_scope,
        'allowed_scopes', to_jsonb(k.allowed_scopes), 'write_scopes', to_jsonb(k.write_scopes),
        'active', k.active, 'is_admin', k.is_admin,
        'tenant_id', k.tenant_id, 'tenant_role', k.tenant_role,
        'confirm_writes', k.confirm_writes, 'principal_id', k.principal_id,
        'scope_narrowing', k.scope_narrowing)
$$ LANGUAGE sql IMMUTABLE;

DROP TRIGGER IF EXISTS trg_api_keys_audit_upd ON context_api_keys;
CREATE TRIGGER trg_api_keys_audit_upd
    AFTER UPDATE OF label, home_scope, allowed_scopes, write_scopes, active, is_admin,
                    tenant_id, tenant_role, confirm_writes, principal_id, scope_narrowing
    ON context_api_keys FOR EACH ROW
    WHEN ((OLD.label, OLD.home_scope, OLD.allowed_scopes, OLD.write_scopes, OLD.active,
           OLD.is_admin, OLD.tenant_id, OLD.tenant_role, OLD.confirm_writes, OLD.principal_id,
           OLD.scope_narrowing)
          IS DISTINCT FROM
          (NEW.label, NEW.home_scope, NEW.allowed_scopes, NEW.write_scopes, NEW.active,
           NEW.is_admin, NEW.tenant_id, NEW.tenant_role, NEW.confirm_writes, NEW.principal_id,
           NEW.scope_narrowing))
    EXECUTE FUNCTION audit_api_keys_write();

-- 3. ctx_auth_by_id and ctx_auth of 095 with scope_narrowing as the last
--    column. Unchanged otherwise: the three fail-closed gates, the
--    last_used_at write and the positional read_scopes build.
DROP FUNCTION IF EXISTS ctx_auth(TEXT);
DROP FUNCTION IF EXISTS ctx_auth_by_id(UUID);

CREATE FUNCTION ctx_auth_by_id(p_api_key_id UUID)
RETURNS TABLE (
    api_key_id      UUID,
    home_scope      VARCHAR(50),
    allowed_scopes  TEXT[],
    read_scopes     TEXT[],
    is_valid        BOOLEAN,
    is_admin        BOOLEAN,
    tenant_id       UUID,
    tenant_role     TEXT,
    write_scopes    TEXT[],
    confirm_writes  BOOLEAN,
    principal_id    UUID,
    scope_narrowing TEXT
) LANGUAGE plpgsql AS $$
DECLARE
    v_api_key_id       UUID;
    v_home_scope       VARCHAR(50);
    v_allowed_scopes   TEXT[];
    v_is_admin         BOOLEAN;
    v_tenant_id        UUID;
    v_tenant_role      TEXT;
    v_status           TEXT;
    v_read_scopes      TEXT[];
    v_cand             TEXT[];
    v_s                TEXT;
    v_write_scopes     TEXT[];
    v_confirm_writes   BOOLEAN;
    v_principal_id     UUID;
    v_principal_active BOOLEAN;
    v_scope_narrowing  TEXT;
BEGIN
    -- Gate 1: the key exists AND is active (soft-revoke gate). The UPDATE by
    -- id touches last_used_at only for active=true; its RETURNING reads the
    -- row version it locked.
    UPDATE context_api_keys
    SET last_used_at = now()
    WHERE context_api_keys.id = p_api_key_id
      AND context_api_keys.active = true
    RETURNING
        context_api_keys.id,
        context_api_keys.home_scope,
        context_api_keys.allowed_scopes,
        context_api_keys.is_admin,
        context_api_keys.tenant_id,
        context_api_keys.tenant_role,
        context_api_keys.write_scopes,
        context_api_keys.confirm_writes,
        context_api_keys.principal_id,
        context_api_keys.scope_narrowing
    INTO v_api_key_id, v_home_scope, v_allowed_scopes, v_is_admin, v_tenant_id,
         v_tenant_role, v_write_scopes, v_confirm_writes, v_principal_id, v_scope_narrowing;

    IF v_api_key_id IS NULL THEN
        api_key_id := NULL; home_scope := '__UNAUTHORIZED__'; allowed_scopes := '{}'::TEXT[];
        read_scopes := '{}'::TEXT[]; is_valid := false; is_admin := false;
        tenant_id := NULL; tenant_role := ''; write_scopes := '{}'::TEXT[];
        confirm_writes := false; principal_id := NULL; scope_narrowing := 'required';
        RETURN NEXT; RETURN;
    END IF;

    -- Gate 2: tenant status (design/01 §5.2), before the read_scopes build.
    SELECT status INTO v_status FROM context_tenants WHERE id = v_tenant_id;
    IF v_status IS NULL OR v_status <> 'active' THEN
        api_key_id := NULL; home_scope := '__UNAUTHORIZED__'; allowed_scopes := '{}'::TEXT[];
        read_scopes := '{}'::TEXT[]; is_valid := false; is_admin := false;
        tenant_id := NULL; tenant_role := ''; write_scopes := '{}'::TEXT[];
        confirm_writes := false; principal_id := NULL; scope_narrowing := 'required';
        RETURN NEXT; RETURN;
    END IF;

    -- Gate 3 (F2): the principal is active — the revoke-all mechanism.
    SELECT is_active INTO v_principal_active FROM context_principals WHERE id = v_principal_id;
    IF v_principal_active IS NULL OR v_principal_active = false THEN
        api_key_id := NULL; home_scope := '__UNAUTHORIZED__'; allowed_scopes := '{}'::TEXT[];
        read_scopes := '{}'::TEXT[]; is_valid := false; is_admin := false;
        tenant_id := NULL; tenant_role := ''; write_scopes := '{}'::TEXT[];
        confirm_writes := false; principal_id := NULL; scope_narrowing := 'required';
        RETURN NEXT; RETURN;
    END IF;

    -- read_scopes POSITIONAL (design/02 §4.1 variant A), unchanged since 090.
    v_read_scopes := ARRAY[v_home_scope::TEXT];
    v_cand := COALESCE(v_allowed_scopes, '{}'::TEXT[])
           || COALESCE((SELECT array_agg(g.granted_scope ORDER BY g.granted_scope)
                          FROM context_tenant_grants g
                         WHERE g.grantee_tenant = v_tenant_id), '{}'::TEXT[]);
    FOREACH v_s IN ARRAY v_cand LOOP
        IF v_s NOT LIKE '\_%' AND NOT (v_s = ANY(v_read_scopes)) THEN
            v_read_scopes := v_read_scopes || v_s;
        END IF;
    END LOOP;

    api_key_id      := v_api_key_id;
    home_scope      := v_home_scope;
    allowed_scopes  := v_allowed_scopes;
    read_scopes     := COALESCE(NULLIF(v_read_scopes, '{}'::TEXT[]), ARRAY[v_home_scope]::TEXT[]);
    is_valid        := true;
    is_admin        := v_is_admin;
    tenant_id       := v_tenant_id;
    tenant_role     := v_tenant_role;
    write_scopes    := COALESCE(v_write_scopes, '{}'::TEXT[]);
    confirm_writes  := COALESCE(v_confirm_writes, false);
    principal_id    := v_principal_id;
    scope_narrowing := v_scope_narrowing;
    RETURN NEXT;
    RETURN;
END;
$$;

CREATE FUNCTION ctx_auth(p_api_key TEXT)
RETURNS TABLE (
    api_key_id      UUID,
    home_scope      VARCHAR(50),
    allowed_scopes  TEXT[],
    read_scopes     TEXT[],
    is_valid        BOOLEAN,
    is_admin        BOOLEAN,
    tenant_id       UUID,
    tenant_role     TEXT,
    write_scopes    TEXT[],
    confirm_writes  BOOLEAN,
    principal_id    UUID,
    scope_narrowing TEXT
) LANGUAGE plpgsql AS $$
DECLARE
    v_api_key_id UUID;
BEGIN
    -- Credential to identity only; every gate and the last_used_at write live
    -- in ctx_auth_by_id. A key_hash miss leaves v_api_key_id NULL, and
    -- ctx_auth_by_id answers the sentinel row.
    SELECT context_api_keys.id INTO v_api_key_id
      FROM context_api_keys
     WHERE context_api_keys.key_hash = encode(digest(p_api_key, 'sha256'), 'hex');

    RETURN QUERY SELECT * FROM ctx_auth_by_id(v_api_key_id);
END;
$$;

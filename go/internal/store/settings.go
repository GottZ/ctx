package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/embedmigration"
)

// GlobalScope is the sentinel scope for server-global settings and secrets
// (migration 051). The leading underscore marks the SYSTEM-RESERVED scope
// namespace: api-key-create rejects '_'-prefixed scopes (052), so no tenant
// home_scope can ever collide with the global settings identity.
//
// It is the base of settings resolution, not the whole of it. Boot and the
// NOTIFY reload build the server-wide snapshot from scope='_global' alone
// (settings.loadOverrideRows); a tenant's own rows sit on top of that base
// through settings.TenantOverlay, which reads {GlobalScope, tenant} via
// LoadSettingOverridesMulti and is installed with cfgStore.SetOverlay in
// cmd/ctxd/main.go.
const GlobalScope = "_global"

// SettingOverride is one row of the context_settings DB override layer.
// Runtime precedence: tenant override > _global override > env > code default.
type SettingOverride struct {
	Key       string          `json:"key"`
	Scope     string          `json:"scope"`
	Value     json.RawMessage `json:"value"`
	UpdatedAt time.Time       `json:"updated_at"`
	UpdatedBy *string         `json:"updated_by,omitempty"`
	// EmbedModel is the row's stamp, metadata.embed_model: the embedding
	// model a cosine-scale value was written under (migration 202,
	// UpsertSettingStampedDisplacing); "" = none. The override layer reads it
	// (settings.bindCosineRows); not part of the API shape.
	EmbedModel string `json:"-"`
}

// LoadSettingOverrides returns all overrides for one scope, ordered by key.
// Read path is pool-based (no actor attribution needed for reads).
func LoadSettingOverrides(ctx context.Context, pool *pgxpool.Pool, scope string) ([]SettingOverride, error) {
	if scope == "" {
		return nil, fmt.Errorf("settings: scope is required")
	}

	rows, err := pool.Query(ctx,
		`SELECT key, scope, value, updated_at, updated_by::text, COALESCE(metadata->>'embed_model', '')
		 FROM context_settings
		 WHERE scope = $1
		 ORDER BY key`,
		scope)
	if err != nil {
		return nil, fmt.Errorf("settings: load overrides: %w", err)
	}
	defer rows.Close()

	var overrides []SettingOverride
	for rows.Next() {
		var o SettingOverride
		if err := rows.Scan(&o.Key, &o.Scope, &o.Value, &o.UpdatedAt, &o.UpdatedBy, &o.EmbedModel); err != nil {
			return nil, fmt.Errorf("settings: scan override: %w", err)
		}
		overrides = append(overrides, o)
	}
	return overrides, rows.Err()
}

// LoadSettingOverridesMulti returns overrides for several scopes in one query,
// ordered by key and then by each scope's position in the input slice — the
// LAST scope listed wins per key. For {GlobalScope, tenant} that means tenant
// beats _global; array_position gives a total order over ANY number of scopes,
// so a future caller resolving across >2 scopes stays deterministic regardless
// of row order. The precedence itself is materialized in Go by the consumer —
// settings.loadTenantOverrideRows, which feeds settings.TenantOverlay — so this
// ORDER BY is the defensive safeguard and the index-backed read path.
// LoadSettingOverrides stays the boot-time _global path next to it.
//
// Fail-closed (mirrors rrf.Search empty-scopes, auth-scope §6.2): an empty
// slice or any empty element is rejected — an unscoped scope = ANY('{}') would
// silently match nothing instead of erroring.
func LoadSettingOverridesMulti(ctx context.Context, pool *pgxpool.Pool, scopes []string) ([]SettingOverride, error) {
	if len(scopes) == 0 {
		return nil, fmt.Errorf("settings: at least one scope is required")
	}
	for _, s := range scopes {
		if s == "" {
			return nil, fmt.Errorf("settings: empty scope is not allowed")
		}
	}

	rows, err := pool.Query(ctx,
		`SELECT key, scope, value, updated_at, updated_by::text, COALESCE(metadata->>'embed_model', '')
		 FROM context_settings
		 WHERE scope = ANY($1::text[])
		 ORDER BY key, array_position($1::text[], scope) DESC`,
		scopes)
	if err != nil {
		return nil, fmt.Errorf("settings: load overrides multi: %w", err)
	}
	defer rows.Close()

	var overrides []SettingOverride
	for rows.Next() {
		var o SettingOverride
		if err := rows.Scan(&o.Key, &o.Scope, &o.Value, &o.UpdatedAt, &o.UpdatedBy, &o.EmbedModel); err != nil {
			return nil, fmt.Errorf("settings: scan override: %w", err)
		}
		overrides = append(overrides, o)
	}
	return overrides, rows.Err()
}

// SettingRowRef identifies one context_settings row without its value: the
// (key, scope) primary key alone. The deprecation sweep that consumes it
// reports WHERE a retired-key row lives, never WHAT it says — half of the 29
// retired keys are secret-class, and a boot log line is the last place a
// resolved api_key may surface (§3.3 log invariant).
type SettingRowRef struct {
	Key   string `json:"key"`
	Scope string `json:"scope"`
}

// SettingRowsForKeys returns every context_settings row on the given keys, in
// EVERY scope, ordered by key then scope. Deliberately scope-blind where the
// rest of this file is scope-addressed: its caller is the A06-A1 boot sweep
// over the retired backend tuple keys, and those rows can sit in tenant scopes
// (the 6 *.api_key keys are tenant-overridable) that no _global-addressed read
// would ever see — a sweep that missed them would tell an operator his
// installation is clean while a tenant override still shadows the pool
// (design/06 §3.3 step 2a, §5.3).
//
// Fail-closed on an empty input like LoadSettingOverridesMulti: key = ANY('{}')
// would silently match nothing and report a clean installation for the wrong
// reason.
func SettingRowsForKeys(ctx context.Context, pool *pgxpool.Pool, keys []string) ([]SettingRowRef, error) {
	if len(keys) == 0 {
		return nil, fmt.Errorf("settings: at least one key is required")
	}
	for _, k := range keys {
		if k == "" {
			return nil, fmt.Errorf("settings: empty key is not allowed")
		}
	}

	rows, err := pool.Query(ctx,
		`SELECT key, scope
		 FROM context_settings
		 WHERE key = ANY($1::text[])
		 ORDER BY key, scope`,
		keys)
	if err != nil {
		return nil, fmt.Errorf("settings: load rows for keys: %w", err)
	}
	defer rows.Close()

	var refs []SettingRowRef
	for rows.Next() {
		var r SettingRowRef
		if err := rows.Scan(&r.Key, &r.Scope); err != nil {
			return nil, fmt.Errorf("settings: scan row ref: %w", err)
		}
		refs = append(refs, r)
	}
	return refs, rows.Err()
}

// ScopedSettingRows returns the context_settings rows on keys at every scope but
// _global, with their values, ordered by key then scope: what a check of the
// tenants' rows reads (settings.RefusedTenantRows). The size of the rows
// written on the keys, by the unique index on (key, scope).
func ScopedSettingRows(ctx context.Context, pool *pgxpool.Pool, keys []string) ([]SettingOverride, error) {
	rows, err := pool.Query(ctx,
		`SELECT key, scope, value FROM context_settings
		  WHERE key = ANY($1::text[]) AND scope <> $2
		  ORDER BY key, scope`, keys, GlobalScope)
	if err != nil {
		return nil, fmt.Errorf("settings: scoped rows: %w", err)
	}
	out, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (SettingOverride, error) {
		var o SettingOverride
		err := r.Scan(&o.Key, &o.Scope, &o.Value)
		return o, err
	})
	if err != nil {
		return nil, fmt.Errorf("settings: scoped rows: %w", err)
	}
	return out, nil
}

// ScopedSettingRowsVersion changes with every write to the rows
// ScopedSettingRows returns, also one beside the API: the row versions, without
// their values (a floor map can be as large as a request body).
func ScopedSettingRowsVersion(ctx context.Context, pool *pgxpool.Pool, keys []string) (string, error) {
	var v string
	err := pool.QueryRow(ctx,
		`SELECT COALESCE(md5(string_agg(ctid::text || ' ' || xmin::text, ',' ORDER BY ctid)), '')
		   FROM context_settings WHERE key = ANY($1::text[]) AND scope <> $2`, keys, GlobalScope).Scan(&v)
	if err != nil {
		return "", fmt.Errorf("settings: scoped rows version: %w", err)
	}
	return v, nil
}

// AllowSharedSecretsKey is the global-only opt-in flag a tenant's _global
// secret fallback is gated on (03-W5 / D2). It is read DIRECTLY at the TENANT
// scope, NOT through the config snapshot: the registry classifies it
// tenancy:global-only, so the toOverrides gate drops a tenant-scope row from the
// snapshot (a tenant must not be able to self-grant). The operator seeds the
// per-tenant row out of band; this read is the per-tenant truth. Default false =
// strict isolation.
const AllowSharedSecretsKey = "tenant.allow_shared_secrets"

// TenantAllowsSharedSecrets reports whether the tenant has opted INTO the shared
// _global secret fallback (its own tenant-scope AllowSharedSecretsKey row is the
// JSON bool true). Reserved/empty scopes (_global itself never opts in) and a
// missing row are fail-closed false (strict isolation). A read error is the
// caller's to handle — it must NOT be treated as opt-in.
func TenantAllowsSharedSecrets(ctx context.Context, pool *pgxpool.Pool, tenant string) (bool, error) {
	if tenant == "" || strings.HasPrefix(tenant, "_") {
		return false, nil // _global / reserved scope never opts itself in
	}
	var raw json.RawMessage
	err := pool.QueryRow(ctx,
		`SELECT value FROM context_settings WHERE key = $1 AND scope = $2`,
		AllowSharedSecretsKey, tenant).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("secrets: read shared-secrets opt-in for %q: %w", tenant, err)
	}
	return strings.TrimSpace(string(raw)) == "true", nil
}

// AllowCrossTenantBlockGrantKey is the global-only opt-in flag a tenant's
// CROSS-TENANT block grant is gated on (07-W6 / design/07 §5.2). EXACT analog of
// AllowSharedSecretsKey: the registry classifies it tenancy:global-only, so the
// toOverrides gate drops a tenant-scope row from the snapshot (a tenant must not
// self-grant). The operator seeds the per-tenant row out of band; this read is the
// per-tenant truth. Default false = no cross-tenant block sharing (intra-tenant
// block grants stay default-allowed — the Enterprise department use-case).
const AllowCrossTenantBlockGrantKey = "tenant.allow_cross_tenant_block_grant"

// TenantAllowsCrossTenantBlockGrant reports whether the tenant has opted INTO
// granting single blocks across the tenant boundary (its own tenant-scope
// AllowCrossTenantBlockGrantKey row is the JSON bool true). Reserved/empty scopes
// (_global never opts in) and a missing row are fail-closed false. A read error is
// the caller's to handle — it must NOT be treated as opt-in (the handler treats
// err as DENY, design/07 §5.2). EXACT analog of TenantAllowsSharedSecrets.
func TenantAllowsCrossTenantBlockGrant(ctx context.Context, pool *pgxpool.Pool, tenant string) (bool, error) {
	if tenant == "" || strings.HasPrefix(tenant, "_") {
		return false, nil // _global / reserved scope never opts itself in
	}
	var raw json.RawMessage
	err := pool.QueryRow(ctx,
		`SELECT value FROM context_settings WHERE key = $1 AND scope = $2`,
		AllowCrossTenantBlockGrantKey, tenant).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("block-grant: read cross-tenant opt-in for %q: %w", tenant, err)
	}
	return strings.TrimSpace(string(raw)) == "true", nil
}

// OptInTenantScopes returns the tenant scopes whose AllowSharedSecretsKey row is
// true — the set a _global secret can be referenced from VIA the fallback. The
// operator's _global-secret DELETE reference scan (§5.7) must check these scopes
// cross-scope, or a tenant secret_ref setting would silently fail-open. The set
// is small (only opted-in tenants); ordered by scope for reproducibility.
func OptInTenantScopes(ctx context.Context, pool *pgxpool.Pool) ([]string, error) {
	rows, err := pool.Query(ctx,
		`SELECT scope FROM context_settings
		 WHERE key = $1 AND scope <> $2 AND value::text = 'true'
		 ORDER BY scope`,
		AllowSharedSecretsKey, GlobalScope)
	if err != nil {
		return nil, fmt.Errorf("secrets: list shared-secret opt-in scopes: %w", err)
	}
	defer rows.Close()

	var scopes []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return nil, fmt.Errorf("secrets: scan opt-in scope: %w", err)
		}
		scopes = append(scopes, s)
	}
	return scopes, rows.Err()
}

// SettingAudit is one context_settings_audit row of entity_type='setting',
// shaped for the GET /api/settings/{key} history. Values are never sensitive
// for settings rows: the W5 secret_ref gate keeps plaintext out of the table
// by construction.
type SettingAudit struct {
	Action     string          `json:"action"`
	OldValue   json.RawMessage `json:"old_value,omitempty"`
	NewValue   json.RawMessage `json:"new_value,omitempty"`
	ActorLabel *string         `json:"actor_label,omitempty"`
	Via        string          `json:"via,omitempty"`
	CreatedAt  time.Time       `json:"created_at"`
	// MaskActor: the entry has an actor, and nothing proves that it was no
	// server-admin (settingAuditMaskSQL). Not on the wire: the handler masks
	// the label for a reader below server-admin.
	MaskActor bool `json:"-"`
}

// settingAuditMaskSQL is SettingAudit.MaskActor of the audit row a. The proof
// that the acting key was never a server-admin's is the key's own history in
// the same table (audit_api_keys_write, migration 160: one row for its
// creation, or a snapshot, and one for every change of its admin bit, with
// the state before and after): there is such a row, and every state it holds
// says is_admin false. The history outlives the key, so a hard-deleted
// server-admin's label stays masked, as does one whose bit was taken away
// since, and a tenant's own deleted key keeps its name. A key deleted before
// that migration has no history and is masked. The bit of a live key counts
// as well.
const settingAuditMaskSQL = `(a.api_key_id IS NOT NULL OR a.actor_label IS NOT NULL) AND (
	            EXISTS (SELECT 1 FROM context_api_keys k WHERE k.id = a.api_key_id AND k.is_admin)
	            OR NOT COALESCE((SELECT bool_and(COALESCE(
	                       COALESCE(h.old_value, h.new_value) IS NOT NULL
	                       AND (h.old_value IS NULL OR h.old_value->'is_admin' = 'false'::jsonb)
	                       AND (h.new_value IS NULL OR h.new_value->'is_admin' = 'false'::jsonb), false))
	                     FROM context_settings_audit h
	                    WHERE h.entity_type = 'api_key' AND h.entity_key = a.api_key_id::text), false))`

// ListSettingAudit returns the newest audit rows for one settings key.
func ListSettingAudit(ctx context.Context, pool *pgxpool.Pool, key, scope string, limit int) ([]SettingAudit, error) {
	if limit <= 0 {
		limit = 10
	}
	rows, err := pool.Query(ctx,
		`SELECT a.action, a.old_value, a.new_value, a.actor_label, COALESCE(a.metadata->>'via', ''), a.created_at,
		        `+settingAuditMaskSQL+`
		 FROM context_settings_audit a
		 WHERE a.entity_type = 'setting' AND a.entity_key = $1 AND a.scope = $2
		 ORDER BY a.created_at DESC
		 LIMIT $3`,
		key, scope, limit)
	if err != nil {
		return nil, fmt.Errorf("settings: list audit: %w", err)
	}
	defer rows.Close()

	var out []SettingAudit
	for rows.Next() {
		var a SettingAudit
		if err := rows.Scan(&a.Action, &a.OldValue, &a.NewValue, &a.ActorLabel, &a.Via, &a.CreatedAt, &a.MaskActor); err != nil {
			return nil, fmt.Errorf("settings: scan audit: %w", err)
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// setTxActor stamps the audit actor for the current transaction. The 051
// audit trigger reads ctx.api_key_id via current_setting(); set_config with
// is_local=true is the parameterized equivalent of SET LOCAL (resets at
// COMMIT/ROLLBACK). nil/empty actor leaves the GUC unset — the trigger then
// records api_key_id NULL + metadata.via='sql' (the psql-direct-edit shape).
//
// Centralized inside the write functions (instead of trusting every caller
// to SET LOCAL first) so the audit actor can never desync from the column
// attribution (updated_by/created_by/rotated_by) passed in the same call.
func setTxActor(ctx context.Context, tx pgx.Tx, by *string) error {
	if by == nil || *by == "" {
		return nil
	}
	if _, err := tx.Exec(ctx, `SELECT set_config('ctx.api_key_id', $1, true)`, *by); err != nil {
		return fmt.Errorf("settings: set tx actor: %w", err)
	}
	return nil
}

// SetTxRequestID optionally stamps the request id for audit metadata
// (metadata.request_id in context_settings_audit). Call once per write
// transaction before the mutation; resets at COMMIT/ROLLBACK.
func SetTxRequestID(ctx context.Context, tx pgx.Tx, requestID string) error {
	if requestID == "" {
		return nil
	}
	if _, err := tx.Exec(ctx, `SELECT set_config('ctx.request_id', $1, true)`, requestID); err != nil {
		return fmt.Errorf("settings: set tx request id: %w", err)
	}
	return nil
}

// UpsertSetting creates or replaces one override row. Write paths ALWAYS run
// in an explicit transaction: the 051 AFTER-ROW triggers emit the audit row
// and NOTIFY atomically with the mutation. by is the acting api key id
// (nullable — nil means an unattributed/system write). The row's metadata is
// left as it is ('{}' on a new row).
func UpsertSetting(ctx context.Context, tx pgx.Tx, key, scope string, value json.RawMessage, by *string) error {
	_, err := upsertSetting(ctx, tx, key, scope, value, nil, nil, by)
	return err
}

// UpsertSettingWithMetadata is UpsertSetting that also writes the row's
// metadata object — a fact about the value that is not part of it, such as
// the shipped wording a custom mcp.instructions text was based on (#315).
// The metadata describes the value it was written with: it is replaced when
// the value changes or the row carries none yet, and kept when the same value
// is written again (an idempotent re-apply is not a new decision).
func UpsertSettingWithMetadata(ctx context.Context, tx pgx.Tx, key, scope string, value, metadata json.RawMessage, by *string) error {
	if !json.Valid(metadata) || !strings.HasPrefix(strings.TrimSpace(string(metadata)), "{") {
		return fmt.Errorf("settings: metadata must be a JSON object")
	}
	_, err := upsertSetting(ctx, tx, key, scope, value, metadata, nil, by)
	return err
}

// DisplacedSetting is the value a stamped write replaced that counted for
// another model (issue #651, point 2): Value was a cosine of Model's space.
type DisplacedSetting struct {
	Value json.RawMessage
	// Model is the model the value was written under.
	Model string
}

// UpsertSettingStampedDisplacing is UpsertSetting for a cosine-scale key
// (migration 202, config.IsCosineScale): in the same statement the row is
// stamped with the serving embedding model read in tx (metadata.embed_model)
// — the value counts only for the model it was written under, the one that
// serves at the commit: tx holds the stamp gate from here on
// (embedmigration.ServingModelForStamp, issue #651, point 10). While no model
// serves the stamp is left as it is; a first confirm that waited for this
// write then stamps the row. One statement, so the write leaves
// one audit row. It returns the value it replaced when that was written under
// another model than the one it stamps now: a row holds one value per (key,
// scope), so that model's value is gone from it — after a rollback to the
// model this scope's row no longer counts for it, and the key falls back as
// for any row of another model: to the next scope's row written under it,
// else to the environment value or the default — and the caller names it in
// its answer (issue #651, point 2). nil when there was none, it had no stamp,
// or no model serves. The replaced value is the upsert's own (RETURNING
// old.*): the row the upsert met, also one another write inserted after this
// one read the serving model (issue #660, point 4).
func UpsertSettingStampedDisplacing(ctx context.Context, tx pgx.Tx, key, scope string, value json.RawMessage, by *string) (*DisplacedSetting, error) {
	// The request's key before the stamp gate, as in every write that names a
	// scope (holdRequestKey): a write that waits for a key step then keeps no
	// confirm waiting. upsertSetting's own call finds it held.
	if err := holdRequestKey(ctx, tx, scope); err != nil {
		return nil, err
	}
	model, err := embedmigration.ServingModelForStamp(ctx, tx)
	if err != nil {
		return nil, fmt.Errorf("settings: serving model for the stamp of %s: %w", key, err)
	}
	prior, err := upsertSetting(ctx, tx, key, scope, value, nil, &model, by)
	if err != nil || model == "" || prior == nil || prior.Model == "" || prior.Model == model {
		return nil, err
	}
	return prior, nil
}

// SettingMetadata returns the metadata object of one override row, nil when
// the row does not exist.
func SettingMetadata(ctx context.Context, pool *pgxpool.Pool, key, scope string) (json.RawMessage, error) {
	var raw json.RawMessage
	err := pool.QueryRow(ctx,
		`SELECT metadata FROM context_settings WHERE key = $1 AND scope = $2`,
		key, scope).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("settings: read metadata of %s: %w", key, err)
	}
	return raw, nil
}

// upsertSetting writes one override row. metadata (non-nil) replaces the
// row's metadata as UpsertSettingWithMetadata describes; stamp (non-nil, not
// empty) sets its embed_model stamp and keeps the rest (UpsertSettingStampedDisplacing).
// With a stamp it returns the value and stamp of the row it replaced, read by
// the upsert itself (RETURNING old.*, PostgreSQL 18), nil when it inserted.
func upsertSetting(ctx context.Context, tx pgx.Tx, key, scope string, value, metadata json.RawMessage, stamp *string, by *string) (*DisplacedSetting, error) {
	if key == "" {
		return nil, fmt.Errorf("settings: key is required")
	}
	if scope == "" {
		return nil, fmt.Errorf("settings: scope is required")
	}
	if len(value) == 0 || !json.Valid(value) {
		return nil, fmt.Errorf("settings: value must be valid JSON")
	}
	// The request's key first (issue #555, holdRequestKey): the row names a scope.
	if err := holdRequestKey(ctx, tx, scope); err != nil {
		return nil, err
	}

	if err := setTxActor(ctx, tx, by); err != nil {
		return nil, err
	}

	var err error
	var prior *DisplacedSetting
	switch {
	case stamp != nil:
		var oldValue *string
		var oldModel string
		err = tx.QueryRow(ctx,
			`INSERT INTO context_settings (key, scope, value, metadata, updated_by, updated_by_principal)
			 VALUES ($1, $2, $3::jsonb,
			         CASE WHEN $5::text = '' THEN '{}'::jsonb ELSE jsonb_build_object('embed_model', $5::text) END,
			         $4::uuid, (SELECT k.principal_id FROM context_api_keys k WHERE k.id = $4::uuid))
			 ON CONFLICT (key, scope) DO UPDATE
			 SET value = EXCLUDED.value,
			     metadata = CASE WHEN $5::text = '' THEN context_settings.metadata
			                     ELSE context_settings.metadata || jsonb_build_object('embed_model', $5::text) END,
			     updated_at = now(),
			     updated_by = EXCLUDED.updated_by,
			     updated_by_principal = EXCLUDED.updated_by_principal
			 RETURNING old.value::text, COALESCE(old.metadata->>'embed_model', '')`,
			key, scope, string(value), by, *stamp).Scan(&oldValue, &oldModel)
		if err == nil && oldValue != nil {
			prior = &DisplacedSetting{Value: json.RawMessage(*oldValue), Model: oldModel}
		}
	case metadata == nil:
		_, err = tx.Exec(ctx,
			`INSERT INTO context_settings (key, scope, value, updated_by, updated_by_principal)
			 VALUES ($1, $2, $3::jsonb, $4::uuid,
			         (SELECT k.principal_id FROM context_api_keys k WHERE k.id = $4::uuid))
			 ON CONFLICT (key, scope) DO UPDATE
			 SET value = EXCLUDED.value,
			     updated_at = now(),
			     updated_by = EXCLUDED.updated_by,
			     updated_by_principal = EXCLUDED.updated_by_principal`,
			key, scope, string(value), by)
	default:
		_, err = tx.Exec(ctx,
			`INSERT INTO context_settings (key, scope, value, metadata, updated_by, updated_by_principal)
			 VALUES ($1, $2, $3::jsonb, $5::jsonb, $4::uuid,
			         (SELECT k.principal_id FROM context_api_keys k WHERE k.id = $4::uuid))
			 ON CONFLICT (key, scope) DO UPDATE
			 SET value = EXCLUDED.value,
			     metadata = CASE
			         WHEN context_settings.value IS DISTINCT FROM EXCLUDED.value
			           OR context_settings.metadata = '{}'::jsonb
			         THEN EXCLUDED.metadata ELSE context_settings.metadata END,
			     updated_at = now(),
			     updated_by = EXCLUDED.updated_by,
			     updated_by_principal = EXCLUDED.updated_by_principal`,
			key, scope, string(value), by, string(metadata))
	}
	if err != nil {
		return nil, fmt.Errorf("settings: upsert %s: %w", key, err)
	}
	return prior, nil
}

// ErrSettingChanged: a row a write was decided on is not the one the decision
// saw any more (HoldSettingRows). Nothing was written.
var ErrSettingChanged = errors.New("settings: the setting changed while the request ran; nothing was written")

// settingLockSQL is taken by every write of a setting that is decided on its
// rows (HoldSettingRows): a row that is not there yet has no lock of its own.
const settingLockSQL = `SELECT pg_advisory_xact_lock(hashtext('ctx:setting'), hashtext($1::text))`

// HoldSettingRows is the first step of a write of key that was decided on seen,
// the rows it held at scopes: until tx ends no other write changes them, and
// ErrSettingChanged says that one did since they were read. A write that does
// not take this step (SQL) is waited for by the row; one that inserts a row is
// not.
func HoldSettingRows(ctx context.Context, tx pgx.Tx, key string, scopes []string, seen []SettingOverride) error {
	// The request's key first, as in every write that names a scope
	// (holdRequestKey, issue #555).
	if err := holdRequestKey(ctx, tx, scopes...); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, settingLockSQL, key); err != nil {
		return fmt.Errorf("settings: hold %s: %w", key, err)
	}
	rows, err := tx.Query(ctx, `SELECT scope, value::text FROM context_settings WHERE key = $1 AND scope = ANY($2::text[]) FOR UPDATE`, key, scopes)
	if err != nil {
		return fmt.Errorf("settings: read %s again: %w", key, err)
	}
	now := map[string]string{}
	var scope, value string
	if _, err := pgx.ForEachRow(rows, []any{&scope, &value}, func() error { now[scope] = value; return nil }); err != nil {
		return fmt.Errorf("settings: read %s again: %w", key, err)
	}
	was := map[string]string{}
	for _, row := range seen {
		if row.Key == key {
			was[row.Scope] = string(row.Value)
		}
	}
	if !maps.Equal(was, now) {
		return ErrSettingChanged
	}
	return nil
}

// DeleteSetting removes one override row (revert to env/default). Returns
// found=false when no override existed. The audit row (action='unset') is
// written by the 051 trigger; the actor reaches it via setTxActor since a
// DELETE has no column to carry attribution.
func DeleteSetting(ctx context.Context, tx pgx.Tx, key, scope string, by *string) (bool, error) {
	if key == "" {
		return false, fmt.Errorf("settings: key is required")
	}
	if scope == "" {
		return false, fmt.Errorf("settings: scope is required")
	}

	if err := setTxActor(ctx, tx, by); err != nil {
		return false, err
	}

	tag, err := tx.Exec(ctx,
		`DELETE FROM context_settings WHERE key = $1 AND scope = $2`,
		key, scope)
	if err != nil {
		return false, fmt.Errorf("settings: delete %s: %w", key, err)
	}
	return tag.RowsAffected() > 0, nil
}

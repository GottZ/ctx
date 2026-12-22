package store

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/GottZ/ctx/internal/pgxdb"
)

// ScopeOwnerConfig is what ScopeOwnerConfigs answers for a scope a tenant
// owns.
type ScopeOwnerConfig struct {
	// ConfigScope is the scope the owning tenant's configuration resolves
	// under in the background pipeline: the _global base for the default
	// tenant, and for any other tenant its first owned scope in scope order.
	ConfigScope string
	// RowScopes are the scopes the owning tenant owns that hold a
	// context_settings row of their own on the key, in scope order: the
	// configuration scope among them when it has one, and every other scope
	// a key of the tenant wrote the key at (a tenant admin's write lands at
	// its key's home scope). One slice per tenant, shared by its scopes;
	// read-only.
	RowScopes []string
}

// scopeOwnerConfigsSQL is ScopeOwnerConfigs' statement: $1 the scopes asked
// for, $2 the default tenant, $3 the _global scope, $4 the key.
const scopeOwnerConfigsSQL = `SELECT t.scopes,
		        CASE WHEN t.tenant_id = $2::uuid THEN $3
		             ELSE (SELECT min(o.scope) FROM context_tenant_scopes o WHERE o.tenant_id = t.tenant_id)
		        END,
		        ARRAY(SELECT r.scope
		                FROM context_settings r
		               WHERE r.key = $4
		                 AND r.scope = ANY (ARRAY(SELECT o.scope FROM context_tenant_scopes o WHERE o.tenant_id = t.tenant_id))
		               ORDER BY r.scope)
		   FROM (SELECT ts.tenant_id, array_agg(ts.scope) AS scopes
		           FROM context_tenant_scopes ts
		          WHERE ts.scope = ANY($1::text[])
		          GROUP BY ts.tenant_id) t`

// ScopeOwnerConfigs maps each of scopes that a tenant owns
// (context_tenant_scopes, one scope = one tenant) to the configuration of
// that tenant: the scope its configuration resolves under in the background
// pipeline and the scopes of the tenant that hold a row of their own on key.
// The configuration scope is the rule of events.backgroundTenantFor (the
// scheduler's owned[0] of TenantScopes, ORDER BY scope; min() reads the same
// collation); a change to one has to follow in the other, and
// events.TestBackgroundTenantRuleIsTheScopeOwnerRule holds the two against
// each other for every scope of every tenant. A scope no tenant owns is
// absent from the map: its blocks resolve under _global, as the scheduler's
// unbounded legacy pass does.
//
// The callers are the owner fold of package settings (settings.OwnerFloor,
// settings.OwnerAuditMin): the query path's embed backfill (issue #253) and
// the annotation of its candidates, and the background (issue #750), which
// apply the floor of the tenant that owns a block, and that floor is every
// row the tenant keeps on the key, not only the one at its configuration
// scope. One statement, grouped per owning tenant: the result is the size of
// the scopes asked for plus, per owner, its scopes that hold a row (each
// tenant's scopes capped by its max_scopes). An empty scopes list reads
// nothing.
//
// The rows of an owner are read with one array search on the unique index
// of context_settings (key, scope) over the owner's scope list, not with a
// probe of that index per scope of the owner (issue #750: a third of the
// buffers for a reader of scopes of many tenants, at the same answer;
// TestScopeOwnerConfigsReadsTheRowsByOneArraySearch).
func ScopeOwnerConfigs(ctx context.Context, db pgxdb.Querier, key string, scopes []string) (map[string]ScopeOwnerConfig, error) {
	out := make(map[string]ScopeOwnerConfig, len(scopes))
	if len(scopes) == 0 {
		return out, nil
	}
	rows, err := db.Query(ctx, scopeOwnerConfigsSQL, scopes, DefaultTenantID, GlobalScope, key)
	if err != nil {
		return nil, fmt.Errorf("store: scope owner configs: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var owned []string
		var c ScopeOwnerConfig
		if err := rows.Scan(&owned, &c.ConfigScope, &c.RowScopes); err != nil {
			return nil, fmt.Errorf("store: scope owner configs scan: %w", err)
		}
		for _, s := range owned {
			out[s] = c
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: scope owner configs rows: %w", err)
	}
	return out, nil
}

// ConfigScopeOwnedScopes maps each of configScopes that is the configuration
// scope of a tenant other than the default one (its first owned scope in
// scope order, the rule of ScopeOwnerConfigs) to every scope that tenant
// owns. A scope that is no tenant's configuration scope is absent: the
// default tenant's configuration is _global, and a settings row at any other
// scope of a tenant is not the configuration the background resolves for it.
// The result is the size of the owners' scope lists (each capped by its
// tenant's max_scopes), not of what the configurations name. An empty
// configScopes list reads nothing.
func ConfigScopeOwnedScopes(ctx context.Context, db pgxdb.Querier, configScopes []string) (map[string][]string, error) {
	out := make(map[string][]string, len(configScopes))
	if len(configScopes) == 0 {
		return out, nil
	}
	rows, err := db.Query(ctx,
		`SELECT c.scope, o.scope
		   FROM context_tenant_scopes c
		   JOIN context_tenant_scopes o ON o.tenant_id = c.tenant_id
		  WHERE c.scope = ANY($1::text[])
		    AND c.tenant_id <> $2::uuid
		    AND c.scope = (SELECT min(m.scope) FROM context_tenant_scopes m WHERE m.tenant_id = c.tenant_id)
		  ORDER BY c.scope, o.scope`,
		configScopes, DefaultTenantID)
	if err != nil {
		return nil, fmt.Errorf("store: config scope owned scopes: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var configScope, owned string
		if err := rows.Scan(&configScope, &owned); err != nil {
			return nil, fmt.Errorf("store: config scope owned scopes scan: %w", err)
		}
		out[configScope] = append(out[configScope], owned)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: config scope owned scopes rows: %w", err)
	}
	return out, nil
}

// TenantScopesOf maps each of scopes that a tenant owns to every scope that
// tenant owns, in scope order, the default tenant included. A scope no tenant
// owns is absent. One slice per tenant, shared by its scopes; read-only. One
// statement, grouped per owning tenant: the result is the size of the scopes
// asked for plus the owners' scope lists (each capped by its tenant's
// max_scopes). An empty scopes list reads nothing.
func TenantScopesOf(ctx context.Context, db pgxdb.Querier, scopes []string) (map[string][]string, error) {
	out := make(map[string][]string, len(scopes))
	if len(scopes) == 0 {
		return out, nil
	}
	rows, err := db.Query(ctx,
		`SELECT t.scopes,
		        ARRAY(SELECT o.scope FROM context_tenant_scopes o WHERE o.tenant_id = t.tenant_id ORDER BY o.scope)
		   FROM (SELECT ts.tenant_id, array_agg(ts.scope) AS scopes
		           FROM context_tenant_scopes ts
		          WHERE ts.scope = ANY($1::text[])
		          GROUP BY ts.tenant_id) t`,
		scopes)
	if err != nil {
		return nil, fmt.Errorf("store: tenant scopes of: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var asked, owned []string
		if err := rows.Scan(&asked, &owned); err != nil {
			return nil, fmt.Errorf("store: tenant scopes of scan: %w", err)
		}
		for _, s := range asked {
			out[s] = owned
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: tenant scopes of rows: %w", err)
	}
	return out, nil
}

// tenantSettingRowsSQL is TenantSettingRows' statement: $1 the key, $2 the
// tenant (NULL for none), $3 the scope, $4 the _global scope. The scopes are
// one array search on the unique index of context_settings (key, scope), as in
// scopeOwnerConfigsSQL.
const tenantSettingRowsSQL = `SELECT r.key, r.scope, r.value
	   FROM context_settings r
	  WHERE r.key = $1
	    AND r.scope = ANY (ARRAY(SELECT o.scope FROM context_tenant_scopes o
	                              WHERE o.tenant_id = $2::uuid
	                             UNION ALL VALUES ($3::varchar), ($4::varchar)))
	  ORDER BY r.scope`

// TenantSettingRows returns the context_settings rows on key at the scopes
// tenant tenantID owns, at scope (whoever owns it) and at _global, each once,
// in scope order. A tenantID that is none ("" for a key bound to no tenant)
// adds no scope. Key, scope and value are filled.
func TenantSettingRows(ctx context.Context, db pgxdb.Querier, key, tenantID, scope string) ([]SettingOverride, error) {
	var tenant *string
	if uuid.Validate(tenantID) == nil {
		tenant = &tenantID
	}
	rows, err := db.Query(ctx, tenantSettingRowsSQL, key, tenant, scope, GlobalScope)
	if err != nil {
		return nil, fmt.Errorf("store: tenant setting rows: %w", err)
	}
	out, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (SettingOverride, error) {
		var o SettingOverride
		err := r.Scan(&o.Key, &o.Scope, &o.Value)
		return o, err
	})
	if err != nil {
		return nil, fmt.Errorf("store: tenant setting rows: %w", err)
	}
	return out, nil
}

// HoldScopeTenant is the first step of a request's write into a scope the
// caller may write because tenantID owns it: the request's key
// (holdRequestKey), then the tenant's gate (runTenantLockSQL, shared), in the
// order holdProjectTenant's callers take the two, and then that the tenant
// still owns scope. The key's gate alone does not hold a server-admin's write
// against the tenant's delete, whose key step does not wait for that key: the
// delete's first step and each of its closing rounds take the tenant's gate
// exclusively, so they wait for this write, and one after them writes
// nothing (issue #555). The scope's ownership row is share-locked, so a move of
// the scope to another tenant (an UPDATE in SQL) waits for this write, and a
// write after it writes nothing. ErrTenantOffboarding when the tenant's delete
// has begun or is through, ErrScopeLeftTenant when the tenant stays and does
// not own scope any more.
func HoldScopeTenant(ctx context.Context, tx pgx.Tx, tenantID, scope string) error {
	if err := holdRequestKey(ctx, tx); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, runTenantLockSQL, tenantID); err != nil {
		return fmt.Errorf("store: scope tenant gate: %w", err)
	}
	var open bool
	err := tx.QueryRow(ctx,
		`SELECT true FROM context_tenant_scopes ts JOIN context_tenants t ON t.id = ts.tenant_id
		  WHERE ts.scope = $1 AND ts.tenant_id = $2::uuid AND t.status <> $3
		    FOR SHARE OF ts`,
		scope, tenantID, tenantStatusOffboarding).Scan(&open)
	if errors.Is(err, pgx.ErrNoRows) {
		// Which of the two it was is the tenant's own row, read after the wait.
		err = tx.QueryRow(ctx, `SELECT status <> $2 FROM context_tenants WHERE id = $1::uuid`,
			tenantID, tenantStatusOffboarding).Scan(&open)
		switch {
		case err == nil && open:
			return ErrScopeLeftTenant
		case err == nil || errors.Is(err, pgx.ErrNoRows):
			return ErrTenantOffboarding
		}
	}
	if err != nil {
		return fmt.Errorf("store: scope tenant gate: %w", err)
	}
	return nil
}

// ErrScopeLeftTenant: the scope a write was for stopped belonging to its
// tenant while the write waited (HoldScopeTenant). Nothing was written.
var ErrScopeLeftTenant = errors.New("store: the scope no longer belongs to the tenant; nothing was written")

// SettingScopesWithRow reports which of scopes hold a context_settings row
// of their own on key (unique index on key, scope). An empty scopes list
// reads nothing.
func SettingScopesWithRow(ctx context.Context, db pgxdb.Querier, key string, scopes []string) (map[string]bool, error) {
	out := make(map[string]bool, len(scopes))
	if len(scopes) == 0 {
		return out, nil
	}
	rows, err := db.Query(ctx,
		`SELECT scope FROM context_settings WHERE key = $1 AND scope = ANY($2::text[])`, key, scopes)
	if err != nil {
		return nil, fmt.Errorf("store: setting scopes with row: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return nil, fmt.Errorf("store: setting scopes with row scan: %w", err)
		}
		out[s] = true
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: setting scopes with row rows: %w", err)
	}
	return out, nil
}

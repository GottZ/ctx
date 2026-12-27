package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/GottZ/ctx/internal/pgxdb"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// ErrNoScopes is the fail-closed sentinel: a read path resolved an EMPTY scope
// set. It is an error, never silently "all scopes". Callers gate on it via
// RequireScopes (design/01 §5.4).
var ErrNoScopes = errors.New("store: no scopes resolved (fail-closed)")

// RequireScopes enforces fail-closed: an empty scope slice is an error, NOT
// "all scopes". It mirrors the guard that today lives only in rrf.Search
// (search.go:65-67) so the later fail-closed-hardening wave (T07) can spread it
// to SearchBlocks + the manage reads as a per-path second line of defence behind
// the auth choke point (design/01 §5.0/§5.4). T04 only DEFINES the helper; the
// wiring into the read call-sites is T07.
func RequireScopes(scopes []string) error {
	if len(scopes) == 0 {
		return ErrNoScopes
	}
	return nil
}

// TenantScopes returns every scope OWNED by the given tenant (Modell C: a lookup
// on context_tenant_scopes WHERE tenant_id = $1). This is the per-TENANT scope
// set — distinct from a single KEY's read_scopes (built in ctx_auth, migration
// 060): it is the data foundation ("which scopes belong to whom") the visibility
// axis consumes, plus the cross-tenant isolation guarantee that a tenant id NEVER
// resolves to a foreign scope (the PK on context_tenant_scopes.scope ⇒ one scope
// = one tenant, no multi-mapping). It does NOT change how visibility works today
// (design/01 §4.2): SearchBlocks/ctx_rrf already gate on `scope = ANY(...)`; this
// supplies the per-tenant list those paths consume.
//
// An unknown or empty tenant yields an empty slice (NOT an error) — callers MUST
// pass the result through RequireScopes (or rely on the auth choke point) so that
// empty fails CLOSED rather than collapsing to "all scopes" via the PG
// `scope = ANY('{}')` artefact (design/01 §5.0/§5.2). An empty tenantID short-
// circuits before the query (an empty string is not a valid UUID and would raise
// 22P02; semantically it is "no tenant" → no scopes). The result is ORDER BY
// scope for a deterministic, testable order (TenantScopes is a set; the wire-
// ordered read_scopes[0]=home invariant belongs to ctx_auth, not here).
func TenantScopes(ctx context.Context, pool *pgxpool.Pool, tenantID string) ([]string, error) {
	if tenantID == "" {
		return nil, nil
	}

	rows, err := pool.Query(ctx,
		`SELECT scope FROM context_tenant_scopes WHERE tenant_id = $1::uuid ORDER BY scope`, tenantID)
	if err != nil {
		return nil, fmt.Errorf("store: tenant scopes query: %w", err)
	}
	defer rows.Close()

	var scopes []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return nil, fmt.Errorf("store: tenant scopes scan: %w", err)
		}
		scopes = append(scopes, s)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: tenant scopes rows: %w", err)
	}
	return scopes, nil
}

// IntersectWindow clamps a read window to a tenant's entitlements (T38
// §4.4-(a)): readScopes ∩ owned, where owned is TenantScopes(tenant). owned ==
// nil means "unbounded" — the pre-MT / register-error fallback of the
// background pipeline returns readScopes verbatim (the byte-identical legacy
// single pass). A non-nil owned clamps; a readScopes value the tenant does NOT
// own is dropped. Two sources carry such values: a tenant-overridable
// scheduler.read_scopes (a raw config value, NOT grant-gated — config.go:280
// consumer obligation, T28-Lehre) and a key's ctx_auth read_scopes, which fold in
// scopes ANOTHER tenant granted via context_tenant_grants. A grant entitles the
// key to READ the foreign scope; it does not entitle any surface to copy that
// scope's content into a block under the grantee's own scope, where every reader
// of that scope sees it (GHSA §5: /api/digest). Order follows readScopes
// (deterministic, the same order RunDreamCycle/RunDigest consume).
//
// A caller holding a resolved tenant must pass a NON-nil owned even when the
// tenant owns no scope (TenantScopes returns nil for zero rows) — nil is the
// unbounded legacy arm, not "owns nothing".
func IntersectWindow(readScopes, owned []string) []string {
	if owned == nil {
		return readScopes
	}
	set := make(map[string]struct{}, len(owned))
	for _, sc := range owned {
		set[sc] = struct{}{}
	}
	out := make([]string, 0, len(readScopes))
	for _, sc := range readScopes {
		if _, ok := set[sc]; ok {
			out = append(out, sc)
		}
	}
	return out
}

// TenantStatusForScope resolves the OWNING tenant's lifecycle status for a scope
// via context_tenant_scopes → context_tenants (Modell C: one scope ⇒ one tenant,
// PK on context_tenant_scopes.scope). found=false when the scope maps to no
// tenant — the single-tenant transition, where an unmapped scope has no tenant to
// suspend — so callers proceed rather than fail closed on it (059 seeds the
// existing {private,work,shared} → default tenant, so real sessions DO resolve).
// The sole consumer is the E6 session-suspend-cut (T05c, chat/engine.go): it cuts
// a running turn only when found && status != "active". This is a status lookup,
// NOT a re-auth — it never touches read_scopes or last_used_at (design/01 §5.2).
func TenantStatusForScope(ctx context.Context, pool *pgxpool.Pool, scope string) (status string, found bool, err error) {
	_, status, found, err = TenantOfScope(ctx, pool, scope)
	return status, found, err
}

// TenantOfScope is TenantStatusForScope with the owning tenant's id, read in
// the same statement: the chat harness's per-turn cut reads it once and
// names the tenant as the owner of the turn's archived model calls (#680
// layer 2).
func TenantOfScope(ctx context.Context, pool *pgxpool.Pool, scope string) (tenantID, status string, found bool, err error) {
	if scope == "" {
		return "", "", false, nil
	}
	err = pool.QueryRow(ctx,
		`SELECT t.id::text, t.status
		   FROM context_tenant_scopes ts
		   JOIN context_tenants t ON t.id = ts.tenant_id
		  WHERE ts.scope = $1`, scope).Scan(&tenantID, &status)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "", false, nil
	}
	if err != nil {
		return "", "", false, fmt.Errorf("store: tenant status for scope: %w", err)
	}
	return tenantID, status, true, nil
}

// Tenant is a row in context_tenants — the owner/management register (059).
//
// MaxScopes / MaxKeys are the structural per-tenant caps carried by the typed
// INTEGER columns added in migration 069 (max_scopes/max_keys, CHECK >= 0). A
// nil pointer = SQL NULL = unlimited (the 063 NULL-unlimited contract). 069's
// column DEFAULT is a concrete fail-closed cap (25/50); only the system/default
// tenant is seeded NULL. GetTenant/ListTenants echo these automatically because
// they share tenantCols + scanTenant.
type Tenant struct {
	ID          string    `json:"id"`
	Slug        string    `json:"slug"`
	DisplayName string    `json:"display_name"`
	Status      string    `json:"status"` // active | suspended | offboarding (059 CHECK)
	CreatedAt   time.Time `json:"created_at"`
	UpdatedAt   time.Time `json:"updated_at"`
	MaxScopes   *int      `json:"max_scopes"` // nil = unlimited (069 max_scopes)
	MaxKeys     *int      `json:"max_keys"`   // nil = unlimited (069 max_keys)
	// MaxModelConsumers caps the tenant's ACTIVE model consumers (161
	// max_model_consumers, default 64); nil = unlimited. NOT part of
	// tenantCols: the tenant read path is shared with repair tests that run
	// the store against a schema before 161 (SetupTestDBUpTo(t, 155) +
	// CreateTenant), so the 161 column is read on demand by
	// TenantModelConsumerCap — today only for the echo of tenant-limit-set —
	// and is absent from every other tenant response.
	MaxModelConsumers *int `json:"max_model_consumers,omitempty"`
}

// ErrTenantNotFound is returned by GetTenant/UpdateTenant when no tenant matches
// the id — the 404 path (no existence oracle beyond the admin-gated action).
var ErrTenantNotFound = errors.New("store: tenant not found")

// ErrTenantSlugExists is returned by CreateTenant on a UNIQUE(slug) violation
// (incl. a second 'default') — the 409 path. Rejecting '_'-prefixed slugs (the
// 400 path, reservedSlug) is the caller's job; this enforces only schema gates.
var ErrTenantSlugExists = errors.New("store: tenant slug already exists")

// ErrTenantOffboarding: something was to be added to, or handed out of, a
// tenant whose delete has begun — a scope (AssignTenantScopeTx, ProvisionKeyset),
// a project or the re-init of one (CreateProject, ProvisionProject), a key
// (MintKeyWithQuota, ProvisionKeyset), a model consumer or its reactivation
// (lockTenantRow) — or one of its projects was to be written by a writer of
// the project's secrets (holdProjectWriter: a forge PATCH, a project delete,
// a token set, a rotation or deactivation of the webhook secret). Nothing was
// written.
var ErrTenantOffboarding = errors.New("store: the tenant is being deleted; it takes nothing new")

// tenantStatusOffboarding is the status the tenant-delete's first step sets
// (markTenantOffboarding; the 059 CHECK's third value).
const tenantStatusOffboarding = "offboarding"

// ErrTenantPruneIncomplete wraps a failure of PruneTenant after its first
// step (issue #555): the tenant is offboarding — ctx_auth refuses its keys,
// sessions and OAuth tokens — and the batches that committed before the
// failure are deleted; running the delete again finishes it.
var ErrTenantPruneIncomplete = errors.New("store: the tenant-delete stopped part-way; the tenant stays offboarding")

// ErrTenantStatusSetBack: the tenant's status was no longer offboarding when
// its delete came to delete the tenant row — set back while the delete ran by
// something that does not ask UpdateTenant's question (ErrTenantDeleteRunning):
// an instance of an older version, an UPDATE in SQL (issue #555). The delete
// stopped (it also carries
// ErrTenantPruneIncomplete), but the tenant is NOT offboarding: what is left
// of its keys, sessions and OAuth tokens authenticates again.
var ErrTenantStatusSetBack = errors.New("store: the tenant's status was set back while its delete ran")

// ErrScopeExists is returned by AssignTenantScope on a 23505 PK violation on
// context_tenant_scopes.scope — the scope string is GLOBALLY unique (one scope =
// one tenant), so a duplicate is the 409 path. The store inserts the scope AS-IS;
// the auto-prefix policy (<slug>:<name>) lives in the handler, not here.
var ErrScopeExists = errors.New("store: scope already assigned")

// ErrScopeQuotaExceeded is returned by AssignTenantScope when the tenant already
// owns >= max_scopes scopes — the 429 path. The count and the insert run inside
// one transaction under a context_tenants-row lock, so the cap is race-tight (no
// TOCTOU); a nil or negative maxScopes means unlimited (the cap is skipped).
var ErrScopeQuotaExceeded = errors.New("store: tenant scope quota exceeded")

// tenantCols is the shared SELECT/RETURNING column list. max_scopes/max_keys
// (069) are read AS-IS — typed INTEGER columns, so no defensive cast is needed
// (a NULL scans into a nil *int = unlimited; a value is always a CHECK-validated
// non-negative int). This is the typed-column path the JSONB design (02 §2) was
// superseded by — the §2 poison-the-shared-aggregate cast risk does not exist
// for a typed column.
const tenantCols = `id::text, slug, display_name, status, created_at, updated_at, max_scopes, max_keys`

func scanTenant(row pgx.Row) (*Tenant, error) {
	var t Tenant
	if err := row.Scan(&t.ID, &t.Slug, &t.DisplayName, &t.Status, &t.CreatedAt, &t.UpdatedAt, &t.MaxScopes, &t.MaxKeys); err != nil {
		return nil, err
	}
	return &t, nil
}

// CreateTenantTx is the tx-composable core of CreateTenant: it runs the INSERT
// against a caller-owned transaction (pgx.Tx) instead of beginning its own. This
// is what lets the compound tenant-create bootstrap (tenant row + initial scope +
// owner key) commit ATOMICALLY — either all three rows land or none do, so a
// partial failure never leaves a half-created, inert tenant (K10). The
// 23505 → ErrTenantSlugExists mapping (→ 409) lives HERE, so both the pool wrapper
// and the bootstrap path surface the identical typed error. Slug-namespace
// validation (reservedSlug, → 400) is the caller's job; this enforces only the
// schema gates.
func CreateTenantTx(ctx context.Context, tx pgx.Tx, slug, displayName string) (*Tenant, error) {
	t, err := scanTenant(tx.QueryRow(ctx,
		`INSERT INTO context_tenants (slug, display_name)
		 VALUES ($1, $2)
		 RETURNING `+tenantCols, slug, displayName))
	if err != nil {
		if pgxdb.UniqueViolation(err) {
			return nil, ErrTenantSlugExists
		}
		return nil, fmt.Errorf("store: create tenant: %w", err)
	}
	return t, nil
}

// CreateTenant inserts a new tenant (status defaults to 'active' per 059). A
// duplicate slug — including a second 'default' — raises 23505 and is returned
// as the typed ErrTenantSlugExists (→ 409). It is a thin pool wrapper over
// CreateTenantTx (begin → insert → commit), so the standalone path and the
// bootstrap-composed path share one INSERT body (no logic drift).
func CreateTenant(ctx context.Context, pool *pgxpool.Pool, slug, displayName string) (*Tenant, error) {
	var t *Tenant
	if err := pgxdb.Write(ctx, pool,
		pgxdb.Stages{Begin: "store: create tenant begin", Commit: "store: create tenant commit"},
		func(tx pgx.Tx) error {
			var err error
			t, err = CreateTenantTx(ctx, tx, slug, displayName)
			return err
		}); err != nil {
		return nil, err
	}
	return t, nil
}

// AssignTenantScope registers scope → tenantID in context_tenant_scopes, race-
// gated and quota-capped, in ONE transaction. It is the store mechanic behind the
// BE5 self-service scope-create action. The handler owns the auto-prefix policy
// (<slug>:<name>, built from the DB-resolved slug, never the payload) — this
// function inserts `scope` AS-IS and NEVER prefixes (mechanic ⟂ policy, S1).
//
// Race gate: `SELECT id FROM context_tenants WHERE id=$1 FOR UPDATE` locks the
// OWNING tenant's row, serialising ALL concurrent scope-assigns of THIS tenant.
// The count→insert then runs under that lock, so two parallel assigns can NOT both
// observe count < max_scopes and both commit (no TOCTOU). The lock target is the
// shared context_tenants row deliberately — a per-scope lock would not serialise
// two DIFFERENT scope names. The lock doubles as the existence check: no row (or a
// malformed id → 22P02) collapses to ErrTenantNotFound, mirroring GetTenant's
// no-oracle 404 contract.
//
// Quota: maxScopes == nil OR *maxScopes < 0 means UNLIMITED (cap skipped) — the
// bootstrap owner-scope is registered with -1 so it never wedges on max_scopes=0.
// Otherwise count(*) of the tenant's scopes is read under the lock; cnt >=
// *maxScopes → ErrScopeQuotaExceeded. The count covers ALL of the tenant's scopes
// (context_tenant_scopes has no soft-delete column and there is no scope-reclaim).
//
// INSERT carries NO ON CONFLICT (no silent re-assign): 23505 → ErrScopeExists (the
// global scope PK), 23503 → ErrTenantNotFound (FK backstop — unreachable while the
// row lock is held, kept for defence in depth). created is true on a committed
// insert (always true on the nil-error path, since there is no ON CONFLICT).
func AssignTenantScope(ctx context.Context, pool *pgxpool.Pool, tenantID, scope string, maxScopes *int) (created bool, err error) {
	if err = pgxdb.Write(ctx, pool,
		pgxdb.Stages{Begin: "store: assign scope begin", Commit: "store: assign scope commit"},
		func(tx pgx.Tx) error {
			var terr error
			created, terr = AssignTenantScopeTx(ctx, tx, tenantID, scope, maxScopes)
			return terr
		}); err != nil {
		return false, err
	}
	return created, nil
}

// lockAssignableTenant locks the tenant row (FOR UPDATE) and checks it may take
// a scope: per-tenant serialisation and existence check in one step. No row (or
// a malformed id → 22P02) → ErrTenantNotFound (404, no oracle). A tenant whose
// delete has begun takes no further scope (issue #555): the delete read the
// tenant's scopes right after it marked the tenant offboarding, and prunes
// those. The row lock waits for that mark (markTenantOffboarding updates the
// row), so the status read under it is the one the delete acts on: an assign
// that committed before the mark is in the delete's list, one after it is
// refused here. CreateProject takes it before its idempotency probe as well
// (issue #593, point 8), so the lock comes first — tenant before project;
// ProvisionProject takes it for the tenant of the project a re-run would
// return, and MintKeyWithQuota for the key's tenant: a key minted after the
// delete's key step stopped the delete at the tenant row (RESTRICT, 23001).
func lockAssignableTenant(ctx context.Context, tx pgx.Tx, tenantID string) error {
	var status string
	if err := tx.QueryRow(ctx,
		`SELECT status FROM context_tenants WHERE id = $1::uuid FOR UPDATE`, tenantID).Scan(&status); err != nil {
		if pgxdb.AbsentOrMalformed(err) {
			return ErrTenantNotFound
		}
		return fmt.Errorf("store: lock assignable tenant: %w", err)
	}
	if status == tenantStatusOffboarding {
		return ErrTenantOffboarding
	}
	return nil
}

// AssignTenantScopeTx is the tx-composable core of AssignTenantScope: the same
// lock → quota-count → insert mechanic, but against a caller-owned transaction
// (pgx.Tx) instead of beginning its own. The compound tenant-create bootstrap
// composes it INTO the CreateTenantTx/MintOwnerKey transaction, registering the
// initial scope with maxScopes=-1 (cap-free) so the FIRST scope never wedges on a
// max_scopes=0 seed, and BEFORE the owner key so the key's home_scope is already
// registered (T22). The race + quota + error-mapping contract is identical to the
// pool wrapper (see AssignTenantScope's doc) — only the transaction ownership
// differs.
func AssignTenantScopeTx(ctx context.Context, tx pgx.Tx, tenantID, scope string, maxScopes *int) (created bool, err error) {
	if err = lockAssignableTenant(ctx, tx, tenantID); err != nil {
		return false, err
	}

	// Quota cap (nil / negative = unlimited). Counted under the lock so it observes
	// any competing assign's committed insert — race-tight, no TOCTOU.
	if maxScopes != nil && *maxScopes >= 0 {
		var cnt int
		if err = tx.QueryRow(ctx,
			`SELECT count(*) FROM context_tenant_scopes WHERE tenant_id = $1::uuid`, tenantID).Scan(&cnt); err != nil {
			return false, fmt.Errorf("store: assign scope count: %w", err)
		}
		if cnt >= *maxScopes {
			return false, ErrScopeQuotaExceeded
		}
	}

	// Insert AS-IS, no ON CONFLICT (no silent re-assign).
	if _, err = tx.Exec(ctx,
		`INSERT INTO context_tenant_scopes (scope, tenant_id) VALUES ($1, $2::uuid)`, scope, tenantID); err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) {
			switch pgErr.Code {
			case "23505":
				return false, ErrScopeExists
			case "23503":
				return false, ErrTenantNotFound
			}
		}
		return false, fmt.Errorf("store: assign scope insert: %w", err)
	}

	return true, nil
}

// ListTenants returns all tenants, newest first.
func ListTenants(ctx context.Context, pool *pgxpool.Pool) ([]Tenant, error) {
	rows, err := pool.Query(ctx, `SELECT `+tenantCols+` FROM context_tenants ORDER BY created_at DESC`)
	if err != nil {
		return nil, fmt.Errorf("store: list tenants: %w", err)
	}
	defer rows.Close()

	var tenants []Tenant
	for rows.Next() {
		t, err := scanTenant(rows)
		if err != nil {
			return nil, fmt.Errorf("store: scan tenant: %w", err)
		}
		tenants = append(tenants, *t)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: list tenants rows: %w", err)
	}
	return tenants, nil
}

// GetTenant returns one tenant by id, or ErrTenantNotFound. An empty, absent, OR
// malformed id all collapse to ErrTenantNotFound (404, no oracle). The empty
// short-circuit avoids a needless round-trip + the ”::uuid 22P02; a non-empty
// malformed id is caught by pgxdb.AbsentOrMalformed after the cast.
func GetTenant(ctx context.Context, pool *pgxpool.Pool, id string) (*Tenant, error) {
	if id == "" {
		return nil, ErrTenantNotFound
	}
	t, err := scanTenant(pool.QueryRow(ctx,
		`SELECT `+tenantCols+` FROM context_tenants WHERE id = $1::uuid`, id))
	if err != nil {
		if pgxdb.AbsentOrMalformed(err) {
			return nil, ErrTenantNotFound
		}
		return nil, fmt.Errorf("store: get tenant: %w", err)
	}
	return t, nil
}

// TenantLimits reads the structural per-tenant caps straight off the typed 069
// columns (max_scopes/max_keys). A NULL column scans into a nil *int = unlimited
// (the 063 NULL-unlimited contract); a non-NULL column is always a CHECK-bounded
// non-negative int, so the read needs no defensive cast. An empty, absent, OR
// malformed id all collapse to ErrTenantNotFound (404, no oracle), reusing
// GetTenant's pgxdb.AbsentOrMalformed mapping (well-formed-but-absent
// pgx.ErrNoRows AND the 22P02 from the ::uuid cast on a non-UUID string). This
// is a pure read — it touches no other tenant column. Validation of the returned
// caps is the caller's job; this function is the storage accessor only.
func TenantLimits(ctx context.Context, pool *pgxpool.Pool, tenantID string) (maxScopes, maxKeys *int, err error) {
	if tenantID == "" {
		return nil, nil, ErrTenantNotFound
	}
	if err = pool.QueryRow(ctx,
		`SELECT max_scopes, max_keys FROM context_tenants WHERE id = $1::uuid`, tenantID).
		Scan(&maxScopes, &maxKeys); err != nil {
		if pgxdb.AbsentOrMalformed(err) {
			return nil, nil, ErrTenantNotFound
		}
		return nil, nil, fmt.Errorf("store: tenant limits: %w", err)
	}
	return maxScopes, maxKeys, nil
}

// SetTenantLimits writes the structural per-tenant caps onto the typed 069
// columns. A nil argument sets its column to SQL NULL = unlimited; a non-nil
// value writes the int. NO validation lives here — the >= 0 / both-required
// rules are the handler's job (BEQ-1b); the 069 CHECK (max_* >= 0) is the
// DB-level backstop (a negative value surfaces as 23514, not a silent write).
// 0 rows affected → ErrTenantNotFound (a well-formed-but-absent id), and a
// malformed id raises 22P02 mapped to the same 404 — both via the no-oracle
// contract. This is a pure column write: it never touches scopes, keys, or
// status, only stamps updated_at.
func SetTenantLimits(ctx context.Context, pool *pgxpool.Pool, tenantID string, maxScopes, maxKeys *int) error {
	if tenantID == "" {
		return ErrTenantNotFound
	}
	tag, err := pool.Exec(ctx,
		`UPDATE context_tenants
		    SET max_scopes = $2, max_keys = $3, updated_at = now()
		  WHERE id = $1::uuid`, tenantID, maxScopes, maxKeys)
	if err != nil {
		if pgxdb.AbsentOrMalformed(err) {
			return ErrTenantNotFound
		}
		return fmt.Errorf("store: set tenant limits: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrTenantNotFound
	}
	return nil
}

// SetTenantLimitsWithModelConsumers is SetTenantLimits plus the model
// consumer cap (161 max_model_consumers, N22) in the same UPDATE: the
// optional field of tenant-limit-set, written only when the request carries
// it — an absent field keeps the column as it is, which is why this is a
// second function and not a third pointer on SetTenantLimits (nil already
// means unlimited there). nil = unlimited; the 161 CHECK (>= 0) is the
// backstop, the range check is the handler's.
func SetTenantLimitsWithModelConsumers(ctx context.Context, pool *pgxpool.Pool, tenantID string, maxScopes, maxKeys, maxModelConsumers *int) error {
	if tenantID == "" {
		return ErrTenantNotFound
	}
	tag, err := pool.Exec(ctx,
		`UPDATE context_tenants
		    SET max_scopes = $2, max_keys = $3, max_model_consumers = $4, updated_at = now()
		  WHERE id = $1::uuid`, tenantID, maxScopes, maxKeys, maxModelConsumers)
	if err != nil {
		if pgxdb.AbsentOrMalformed(err) {
			return ErrTenantNotFound
		}
		return fmt.Errorf("store: set tenant limits: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrTenantNotFound
	}
	return nil
}

// TenantModelConsumerCap reads max_model_consumers (161) of one tenant —
// nil = unlimited. The one reader of the column on the tenant row: the echo
// of tenant-limit-set (see Tenant.MaxModelConsumers for why it is not in
// tenantCols). An unknown or malformed id is ErrTenantNotFound.
func TenantModelConsumerCap(ctx context.Context, pool *pgxpool.Pool, tenantID string) (*int, error) {
	var capacity *int
	err := pool.QueryRow(ctx, `SELECT max_model_consumers FROM context_tenants WHERE id = $1::uuid`, tenantID).Scan(&capacity)
	if errors.Is(err, pgx.ErrNoRows) || pgxdb.AbsentOrMalformed(err) {
		return nil, ErrTenantNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("store: tenant model consumer cap: %w", err)
	}
	return capacity, nil
}

// SetTenantLimitsTx is the tx-composable column write behind the compound
// tenant-create limit seeding: the same typed-column UPDATE as SetTenantLimits,
// but against a caller-owned transaction (pgx.Tx) so the caps commit IN THE SAME
// tx as the tenant row (no uncapped window between create and seed). nil = SQL NULL
// = unlimited; the >= 0 / both-required validation stays the handler's job. A
// well-formed-but-absent id (0 rows) or a malformed id (22P02) both collapse to
// ErrTenantNotFound (no-oracle) — unreachable on the bootstrap path, where the row
// was just inserted in the same tx, but kept for the contract.
func SetTenantLimitsTx(ctx context.Context, tx pgx.Tx, tenantID string, maxScopes, maxKeys *int) error {
	if tenantID == "" {
		return ErrTenantNotFound
	}
	tag, err := tx.Exec(ctx,
		`UPDATE context_tenants
		    SET max_scopes = $2, max_keys = $3, updated_at = now()
		  WHERE id = $1::uuid`, tenantID, maxScopes, maxKeys)
	if err != nil {
		if pgxdb.AbsentOrMalformed(err) {
			return ErrTenantNotFound
		}
		return fmt.Errorf("store: set tenant limits: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrTenantNotFound
	}
	return nil
}

// pruneBatchSize bounds each DELETE so a 1M+ offboarding does not take one giant
// lock / WAL burst (design/01 §4.3.1 / §6.3 N11). Each table is drained in a loop
// of DELETE ... LIMIT until a round affects 0 rows. The testcontainer data is tiny
// so the loop runs once.
//
// TENANT-DECISION(prune-batch-size): 2000 rows/batch — a balance of lock duration
// vs round-trips. Umentscheidbar: raise for fewer round-trips on huge tenants,
// lower if lock contention is observed. Not load-bearing for correctness.
const pruneBatchSize = 2000

// drainBatched runs one bounded DELETE (its last argument is the batch limit)
// until a round affects 0 rows and returns the rows deleted in total — the
// batch loop of the scope purge's blob drain (scope_purge.go; the tenant
// prune has its own, pruneDrain). Each round is its own statement, so no lock or WAL burst
// spans the whole drain.
func drainBatched(ctx context.Context, pool *pgxpool.Pool, sql string, args ...any) (int64, error) {
	var total int64
	for {
		tag, err := pool.Exec(ctx, sql, args...)
		if err != nil {
			return total, err
		}
		if tag.RowsAffected() == 0 {
			return total, nil
		}
		total += tag.RowsAffected()
	}
}

// pruneDrain runs one bounded DELETE of the prune ($1 the scopes, $2 the
// batch limit, $3 the tenant) until a round deletes fewer than
// pruneBatchSize rows: such a round drained what was there when it ran
// (issue #555, as pruneScopeBatch). Whatever a writer that holds no gate
// still writes after it is the closing rounds' (pruneTenantClose).
func pruneDrain(ctx context.Context, pool *pgxpool.Pool, sql string, scopes []string, tenantID string) error {
	for {
		n, err := pruneStep(ctx, pool, sql, scopes, pruneBatchSize, tenantID)
		if err != nil {
			return err
		}
		if n < pruneBatchSize {
			return nil
		}
	}
}

// pruneStep runs one statement of the prune in its turn (pruneTurnSQL), a
// transaction of its own, and returns the rows it took.
func pruneStep(ctx context.Context, pool *pgxpool.Pool, sql string, args ...any) (n int64, err error) {
	err = pgxdb.Write(ctx, pool, pgxdb.Stages{}, func(tx pgx.Tx) error {
		if err := takePruneTurn(ctx, tx); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, sql, args...)
		n = tag.RowsAffected()
		return err
	})
	return n, err
}

// pruneProjects deletes the tenant's projects, each in a transaction of its own
// (lockSyncMaps): a block of theirs that was moved to another tenant's scope is
// written there meanwhile. The statement at the end takes one made since they were
// listed.
func pruneProjects(ctx context.Context, pool *pgxpool.Pool, tenantID string) error {
	rows, err := pool.Query(ctx, `SELECT id::text FROM context_projects WHERE tenant_id = $1::uuid ORDER BY id`, tenantID)
	if err != nil {
		return err
	}
	projects, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	for _, id := range projects {
		if err := pgxdb.Write(ctx, pool, pgxdb.Stages{}, func(tx pgx.Tx) error {
			if err := takePruneTurn(ctx, tx); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `SELECT 1 FROM context_projects WHERE id = $1::uuid FOR UPDATE`, id); err != nil {
				return err
			}
			if err := lockSyncMaps(ctx, tx, id); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, `DELETE FROM context_projects WHERE id = $1::uuid AND tenant_id = $2::uuid`, id, tenantID)
			return err
		}); err != nil {
			return err
		}
	}
	_, err = pruneStep(ctx, pool, `DELETE FROM context_projects WHERE tenant_id = $1::uuid`, tenantID)
	return err
}

// pruneScopeDeletes lists the scope-carried data tables drained after the
// dream links and the blocks (pruneScopeBlocks), IN FK ORDER. Each statement
// is fully static (no string interpolation → no gosec G201). $1 = the
// tenant's scopes (text[]), $2 = the batch limit, $3 = the tenant: a scope of
// $1 is drained only while it is still the tenant's (issue #555, see
// "SECOND DELETE" at PruneTenant). The ctid sub-select is the
// table-agnostic "DELETE a bounded slice" idiom (pruneLinksSQL uses it for
// context_dream_links, whose PK is composite). ORDER IS LOAD-BEARING:
//
//	context_dream_links FIRST — {source,target}_block_id → context_blocks is
//	NO ACTION (016:18-19), so the links must go before the blocks they reference
//	(else 23503). Every other inbound FK to these tables is SET NULL (access_log /
//	blobs / write_log .block_id; blocks.source_id) or CASCADE (context_temporal,
//	graph_cluster_member → blocks; context_chat_messages → chat_sessions), so
//	blocks/blobs/sources/sessions have no hard inter-ordering among themselves.
//
// TENANT-DECISION(tenant-prune-order): model keys + model consumers +
// knowledge keys (context_api_keys; HARD, one tx — the key step, first since
// #555), then dream_links→blocks→blobs→sources→chat_sessions→write_log, the
// sweeps (pruneScopeSweeps), then tenant (CASCADE clears tenant_scopes).
// Umentscheidbar only if a future migration sets the dream_links FK to ON DELETE
// CASCADE (then step 1 would be redundant) — while 016:18-19 has no ON DELETE,
// links-first is forced (design/01 §4.3.1).
//
// The dream links' batches (pruneScopeBlocks) read idx_dream_links_scope_created
// for the scope (the baseline's index; the earlier note here that the table had
// no index on scope no longer held). (Secondary N11, closed by migration 172: the FK actions of
// write_log.matched_block_id and embed_failures.block_id scanned their table once
// per deleted block — measured for the scope purge (#202) at 29 ms per block next
// to a 300 000-row write log; since 172 every FK on context_blocks has a serving
// index, pinned by TestBlockForeignKeysHaveAServingIndex.)
var pruneScopeDeletes = []struct{ table, sql string }{
	{"context_blobs", `DELETE FROM context_blobs WHERE ctid IN (SELECT ctid FROM context_blobs WHERE scope = ANY($1) AND scope IN (SELECT ts.scope FROM context_tenant_scopes ts WHERE ts.tenant_id = $3::uuid) LIMIT $2)`},
	{"context_sources", `DELETE FROM context_sources WHERE ctid IN (SELECT ctid FROM context_sources WHERE scope = ANY($1) AND scope IN (SELECT ts.scope FROM context_tenant_scopes ts WHERE ts.tenant_id = $3::uuid) LIMIT $2)`},
	{"context_chat_sessions", `DELETE FROM context_chat_sessions WHERE ctid IN (SELECT ctid FROM context_chat_sessions WHERE scope = ANY($1) AND scope IN (SELECT ts.scope FROM context_tenant_scopes ts WHERE ts.tenant_id = $3::uuid) LIMIT $2)`},
	// The guard's and the dream's write log of the scopes (issue #555): the
	// daily report reads a scope's decisions of the day by scope, and its
	// rows carry the blocks' titles (idx_write_log_scope serves the scope).
	{"context_write_log", `DELETE FROM context_write_log WHERE ctid IN (SELECT ctid FROM context_write_log WHERE scope = ANY($1) AND scope IN (SELECT ts.scope FROM context_tenant_scopes ts WHERE ts.tenant_id = $3::uuid) LIMIT $2)`},
}

// PruneTenant is the full-prune behind tenant-delete (T05b, design/01 §4.3.1): the
// tenant marked offboarding, then its model consumers and keys (step 7b) and its
// knowledge keys (the key step, first since #555), then an FK-ordered, batched
// mass-DELETE of the tenant's scope-carried data and the sweeps of everything
// else that names its scopes, then the tenant row. It is deliberately NOT a metadata-only step and NOT a
// single-Tx CASCADE: the data (blocks/links/blobs/sources/sessions) is tenant-LESS
// (scope-discriminated, Modell C), there is no implicit CASCADE onto
// context_blocks, and at 1M+ blocks a single mass-DELETE would be an over-large
// lock + WAL burst (§6.3 N11). An unknown/malformed tenant id is ErrTenantNotFound
// (404, no oracle) — the prune never pretends to delete a tenant that never was.
//
// AUDIT TABLES (context_access_log / context_llm_log) are NOT purged here, nor
// is the audit of every entity but a setting in context_settings_audit (read
// by tenant id, never by scope). The write log of the tenant's scopes and the
// audit of its settings are (issue #555): the daily report counts a scope's
// write log by scope, and GET /api/settings/{key} lists a setting's audit by
// scope — the next owner of the name would read them. The access and LLM logs
// carry the tenant only via api_key_id, and llm_log is a
// TimescaleDB hypertable with NO api_key_id FK at all (verified against the live
// schema; the design/01 §6.3 prose "ON DELETE SET NULL" is wrong for llm_log). Per
// §6.3 this is a Policy/Admin-axis decision (N11), NOT to be silently subsumed
// under the data prune:
//
// TENANT-DECISION(prune-audit-tables): named retention boundary (Option B) — audit
// rows are KEPT (but for the write log of the tenant's scopes and its settings'
// audit, above); access_log.api_key_id and the write log of other scopes go NULL
// via their SET-NULL FK when the keys are hard-deleted; llm_log keeps the (FK-less) api_key_id column and the
// retention janitor (CTX_LLMLOG_RETENTION_DAYS) ages the bodies out. Umentscheidbar
// to Option A (DELETE ... WHERE api_key_id = ANY(keys) BEFORE the key delete) when
// a deployment needs a full compliance body-wipe on offboarding — but that is the
// Policy axis (§9 N11), not this mechanism wave.
//
// MODEL CONSUMERS (step 7b, design/01 §4.6 I-K6, B25): context_model_consumers
// .tenant_id and context_model_keys.consumer_id are ON DELETE RESTRICT (161), so
// a tenant with a consumer would fail step 8 with 23001 AFTER steps 1-7 already
// ran (a half-pruned tenant). Step 7b hard-deletes the tenant's model keys, then
// its consumers — two statements, keys first, so each key's prune row still
// resolves metadata.tenant_id through its consumer (a single CTE over both
// would lose it) — after locking the tenant's consumer rows FOR UPDATE, the
// consumer-then-keys order of every consumer writer (model_keys.go), which
// keeps a concurrent rotation or deactivation from deadlocking against it. It runs inside the step-7 transaction BEFORE the knowledge-key
// delete: the consumers' and keys' created_by_key/revoked_by_key reference
// context_api_keys ON DELETE SET NULL, and deleting the dependants first spares
// those updates on rows that are about to go. A rotation chain goes in one
// statement (rotated_from is SET NULL, the successor dies in the same
// statement). No batching: max_model_consumers caps a tenant at 64 consumers by
// default, a few rows each. This is the ONE delete path of both tables.
// The consumers' model grants (164) would go by ON DELETE CASCADE, but a
// cascaded grant's ungrant row finds its consumer gone (no metadata.tenant_id,
// scope '_global': server-admin-only history of a tenant-admin's grants) — so
// they are deleted first, in a statement of their own, under the same lock.
//
// LOCKS (issue #547): the dream links and the blocks go in batches, each in a
// transaction that takes the supersedes locks of all the tenant's scopes
// exclusively and in sorted order first (pruneScopeBlocks), as a scope purge
// batch takes its scope's —
// every other path that deletes, archives or moves blocks of a scope, writes
// its supersedes links or locks several of its blocks takes that lock, so a
// batch runs alone in its scope against them and holds no row any of them
// waits for while it waits for one of theirs. Without it a declaration (its
// source, then its target), a block batch (its identity rows in order) and a
// dream link batch (each link's ends, link by link) met the prune's delete in
// a lock cycle (40P01) — the prune lost and left the tenant half pruned. The
// locks are taken in the sorted order every multi-scope holder takes them in,
// and held for one batch: up to pruneBatchSize links, or up to pruneBatchSize
// blocks of one scope together with everything their parent_id cascade takes
// below them in the tenant's scopes, which the batch size does not bound — a
// batch of 2 000 blocks heading subtrees of about 6 000 rows held the locks
// 1.58 s in the review of #547 (63 ms per batch before, without the locks), up
// to 11 s beside a guard run and a second prune. Every writer of ANY of the
// tenant's scopes that takes one of those locks waits that long; since the
// prune's first step those are only the server's own runs and requests that
// authenticated before it (see "WRITERS"). A writer of another tenant's scope
// takes none of them and does not wait for the prune
// (TestTenantPruneBesideAuthenticatedWriters samples it).
//
// WRITERS (issues #547, #555, #593): nothing that names the tenant or one of its
// scopes outlives a prune that reports success. Its first step sets the
// tenant's status to 'offboarding' (markTenantOffboarding): ctx_auth refuses
// every key of a tenant that is not active, so a request that starts after it
// never reaches a write, and a server run's write for the tenant (the
// digest, the daily synthesis, the root map, the overview's persist:
// store.WithRunTenant) that asks after it writes nothing (holdRunTenant). It
// then waits for the run writes in flight, which hold the run tenant's gate
// (awaitRunTenantWrites), so they commit before the passes. The mark comes
// before that wait, not after it: the tenant's door closes at once, however
// long a run writes. Its key step comes next, before any data
// pass: it takes the gate of every key it deletes or takes a scope from —
// the tenant's keys, and every other key that names one of its scopes — and
// a request write holds its key's gate as its transaction's first lock
// (holdRequestKey), so the key step waits for the request writes in flight
// and every one after it that names one of the tenant's scopes finds its key
// gone or the scope taken and writes nothing (ErrRequestKeyGone). The passes over the tenant's scopes then run
// beside no writer of the tenant; the closing rounds after them
// (pruneTenantClose) take what a writer that holds no gate still wrote (an
// older instance during a rolling deploy) and delete the tenant row in the
// round that finds nothing. Before #555 the key step came after the passes,
// so the writers it stopped wrote into scopes whose pass had ended — a block
// pass beside a writer that wrote faster than a batch came round never ended
// (the pass ended only on a batch that found nothing) —, and a write in
// flight for the whole prune stayed in a scope no tenant owned, which the
// next tenant assigned that scope name owned (AssignTenantScope adopts the
// rows of a tenantless scope). The scope itself cannot tell a scope just
// deleted from one never assigned once the tenant row is gone; the writer's
// key, or its run's tenant, is the mark.
//
// TWO DELETES (issue #619): the transactions of all running deletes take turns
// (pruneTurnSQL), of two tenants or of one: each takes its turn before any
// gate or row, so two deletes never each hold what the other waits for. A
// step of one waits for a step of the other, the longest of them the key step
// of a tenant with a large access log.
//
// SECOND DELETE (issue #555): two deletes of one tenant can run side by side
// (an operator repeats one whose client gave up, or two instances get the
// same request), and each reads the tenant's scope names at its start. Once
// one of them has deleted the tenant row, a tenant created with the same slug
// can be assigned one of those names and write there; the other's statements,
// keyed by the names it read, deleted that tenant's rows and answered
// success. Every scope-keyed statement of the prune therefore names only a
// scope the tenant still owns (the context_tenant_scopes row of the scope with
// this tenant's id, in the statement itself): a scope that passed to another
// tenant is not touched, whatever runs beside, and a delete that finds the
// tenant row gone at its end answers ErrTenantNotFound. The statement's
// snapshot cannot see a row of the next owner without seeing the scope as
// that owner's — the next owner gets the scope only after the tenant row,
// and with it its scope mappings, is gone. Both deletes may run to their end;
// what they delete is the tenant's either way. No lock another delete waits
// for spans the delete, so none is left held when its instance dies part-way
// (the tenant stays offboarding and the next delete finishes it); the mark of
// a running delete (holdTenantDelete) spans it, and only keeps UpdateTenant
// from setting the tenant's status back.
//
// STAGED WRITES (issue #277): step 7 deletes the staged writes of the keys
// it deletes (context_pending_writes, which hold block content), right after
// them and in the same transaction; every writer of a stage holds its key
// row while it writes, so none is left behind (see the statement). Their
// foreign key on context_api_keys
// cascaded that until migration 194 dropped it: a key on the hypertable gave
// every chunk a copy of the key, so creating a chunk locked context_api_keys
// against every authentication's last_used_at write and dropping one (the
// confirm-retention eviction) took ACCESS EXCLUSIVE on it.
//
// stamp attributes the hard deletes of steps 7b and 7 in the audit trail
// (migrations 160, 161): they run in one transaction stamped with the caller's
// actor and request id and ALWAYS via='offboarding' — whatever stamp.Via says —
// so the prune/delete rows name the offboarding, never a psql edit.
//
// asOf, at most one, is for a delete that is run again on a database that was restored
// from an older dump: when the first one ran. Everything of the tenant goes all the
// same; of the files of the call archive only what they hold up to then, because a name
// of its scopes can have come back since and be nobody's (ArchiveOrder.takesScopes).
func PruneTenant(ctx context.Context, pool *pgxpool.Pool, tenantID string, stamp AuditStamp, asOf ...time.Time) (err error) {
	var upTo *time.Time
	if len(asOf) > 0 {
		upTo = &asOf[0]
	}
	if err := CheckAsOf(ctx, pool, upTo); err != nil {
		return err
	}
	// Existence + the malformed/absent → ErrTenantNotFound contract, reusing the
	// same oracle as GetTenant (no 22P02 → 500 side-channel).
	tn, err := GetTenant(ctx, pool, tenantID)
	if err != nil {
		return err
	}
	// The id as the database writes it, from here on: PostgreSQL reads the
	// same uuid in capitals, in braces or without hyphens, and a statement
	// that compares the tenant as text (the queued reconciles' group,
	// pruneQueueSQL) would miss its rows under another spelling.
	tenantID = tn.ID
	// The mark of a running delete, to its end (issue #593): the tenant's
	// status cannot be set back meanwhile (UpdateTenant).
	release, err := holdTenantDelete(ctx, pool, tenantID)
	if err != nil {
		return err
	}
	defer release()
	// 0: the door closes first (see "WRITERS" above).
	if err := markTenantOffboarding(ctx, pool, tenantID); err != nil {
		return err
	}
	// From here on a failure leaves the tenant offboarding and part of it
	// deleted; the caller says so (issue #555).
	defer func() {
		if err != nil && !errors.Is(err, ErrTenantNotFound) {
			err = fmt.Errorf("%w: %w", ErrTenantPruneIncomplete, err)
		}
	}()
	if err := awaitRunTenantWrites(ctx, pool, tenantID); err != nil {
		return err
	}
	scopes, err := TenantScopes(ctx, pool, tenantID)
	if err != nil {
		return fmt.Errorf("store: prune tenant scopes: %w", err)
	}
	scopes = sortedScopes(scopes)
	d, err := newArchiveDeletion(ctx, pool, "tenant_delete", tenantID, stamp)
	if err != nil {
		return err
	}
	d.upTo = upTo
	// 7b + 7, before every data pass (issue #555): the key step — HARD-delete
	// the tenant's model keys and model consumers (7b, see above), then its
	// knowledge keys and every key whose home is one of its scopes (7), and
	// take its scopes out of every other key. DeleteApiKey is a SOFT delete
	// (active=false, api_keys.go:102) which would leave the RESTRICT FK and
	// block step 8 with 23001; so would a deactivated consumer. It waits for
	// the request writes that hold one of those keys (lockRequestKeysExclusive)
	// and refuses every one after it (holdRequestKey), so the passes below run
	// beside no request write of the tenant's scopes ("WRITERS" above).
	if err := pruneTenantKeys(ctx, pool, tenantID, scopes, stamp); err != nil {
		return fmt.Errorf("store: prune tenant keys: %w", err)
	}
	// Before the blocks, the mappings of other tenants' projects onto them
	// (pruneForeignMaps).
	// 1-2: the dream links and the blocks, per scope and batch under the
	// scope's supersedes lock (pruneScopeBlocks); 3-5: the other scope-carried
	// tables in FK order (skip if the tenant owns no scope — nothing
	// scope-discriminated can belong to it then).
	if len(scopes) > 0 {
		if err := pruneForeignMaps(ctx, pool, tenantID, scopes); err != nil {
			return err
		}
		if err := pruneScopeBlocks(ctx, pool, d, scopes); err != nil {
			return err
		}
		for _, sd := range pruneScopeDeletes {
			if err := pruneDrain(ctx, pool, sd.sql, scopes, tenantID); err != nil {
				return fmt.Errorf("store: prune %s: %w", sd.table, err)
			}
		}
		// The call archive (issue #677): the recorded wire of the tenant's
		// model calls, prompts with its blocks in them.
		if err := pruneCallArchive(ctx, pool, d, scopes); err != nil {
			return err
		}
	}
	// 6: the secrets (PROJECT-SECRET-DRAIN, K14, design/02 §5.2 — the I-I gate
	// proves "PruneTenant -> 0 context_secrets rows of the tenant scope"), the
	// tenant's configuration, the graph's aggregates and the rows of other
	// tenants and keys that name one of its scopes (pruneScopeSweeps, issue
	// #555). Drained by SCOPE, so it MUST run before the scope teardown (step 8
	// CASCADE-clears the scope mapping) while `scopes` still lists the
	// tenant's scopes.
	// One transaction, stamped as the key step is: the configuration deletes
	// write their audit rows through their tables' triggers, and those rows
	// name the offboarding.
	stamp.Via = ViaOffboarding
	if len(scopes) > 0 {
		if err := pgxdb.Write(ctx, pool, pgxdb.At("store: prune sweeps"), func(tx pgx.Tx) error {
			if err := takePruneTurn(ctx, tx); err != nil {
				return err
			}
			if err := holdEraseLock(ctx, tx); err != nil {
				return err
			}
			if err := stampAudit(ctx, tx, stamp); err != nil {
				return err
			}
			_, err := pruneSweep(ctx, tx, d, scopes)
			return err
		}); err != nil {
			return fmt.Errorf("store: prune tenant %w", err)
		}
	}
	// Drain the project register (K14, design/03 §3.1/§7-W4). context_projects is
	// TENANT-keyed (FK tenant_id -> context_tenants is NO ACTION) AND scope-keyed
	// (FK scope -> context_tenant_scopes is NO ACTION), so it MUST go before BOTH the
	// tenant row delete (step 8) and the scope teardown. context_project_sync_runs
	// (079) AND context_project_sync_map (080, I-F) both CASCADE off context_projects.
	if err := pruneProjects(ctx, pool, tenantID); err != nil {
		return fmt.Errorf("store: prune tenant projects: %w", err)
	}
	// 8: the closing rounds over the scopes, then the tenant row in the round
	// that finds nothing; ON DELETE CASCADE clears context_tenant_scopes.
	return pruneTenantClose(ctx, pool, d, scopes, stamp)
}

// pruneTenantModelConsumers is step 7b (see PruneTenant, "MODEL CONSUMERS"):
// the tenant's consumer rows FOR UPDATE, their grants, the gateway limits,
// their model keys, the consumers.
func pruneTenantModelConsumers(ctx context.Context, tx pgx.Tx, tenantID string) error {
	// Consumer rows first, keys after: the lock order of every consumer
	// writer (RotateKey/UpdateConsumer lock the consumer FOR UPDATE, then
	// write its keys; so does the deactivation trigger). Deleting the keys
	// first would hold them while waiting for a consumer such a writer
	// holds — a deadlock (40P01) that rolls this step back.
	if _, err := tx.Exec(ctx,
		`SELECT 1 FROM context_model_consumers WHERE tenant_id = $1::uuid ORDER BY id FOR UPDATE`, tenantID); err != nil {
		return fmt.Errorf("model consumers lock: %w", err)
	}
	if _, err := tx.Exec(ctx,
		`DELETE FROM context_model_consumer_grants WHERE consumer_id IN (SELECT id FROM context_model_consumers WHERE tenant_id = $1::uuid)`,
		tenantID); err != nil {
		return fmt.Errorf("model grants: %w", err)
	}
	// W06-15: the limits rows of the tenant and its consumers, here in
	// the stamped transaction and before the consumers — a CASCADE
	// would write their audit rows without the tenant (consumer gone)
	// or without via (tenant row, step 8, outside this transaction).
	if err := pruneGatewayLimits(ctx, tx, tenantID); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx,
		`DELETE FROM context_model_keys WHERE consumer_id IN (SELECT id FROM context_model_consumers WHERE tenant_id = $1::uuid)`,
		tenantID); err != nil {
		return fmt.Errorf("model keys: %w", err)
	}
	if _, err := tx.Exec(ctx, `DELETE FROM context_model_consumers WHERE tenant_id = $1::uuid`, tenantID); err != nil {
		return fmt.Errorf("model consumers: %w", err)
	}
	return nil
}

// updateTenantSQL is UpdateTenant's statement.
const updateTenantSQL = `UPDATE context_tenants
    SET status       = COALESCE(NULLIF($2,''), status),
        display_name = COALESCE(NULLIF($3,''), display_name),
        updated_at   = now()
  WHERE id = $1::uuid
 RETURNING ` + tenantCols

// UpdateTenant patches status and/or display_name (empty string = leave
// unchanged, COALESCE(NULLIF(...))) and returns the updated row, or
// ErrTenantNotFound. The 059 CHECK is the backstop for an invalid status (the
// handler validates the status domain first → 400). Status='suspended' takes
// effect at the next auth via the 060 ctx_auth status gate; the per-turn cut for
// already-running sessions is E6 (T05c), not this function.
//
// A status other than 'offboarding' is refused while a delete of the tenant
// runs (ErrTenantDeleteRunning, issue #593): before, a tenant set back to
// active in the middle of its delete was open for writes until the delete
// was repeated — the running one deleted its data and then stopped short of
// the tenant row (ErrTenantStatusSetBack). Once the delete has ended
// part-way, or for a tenant set to 'offboarding' by hand, the status can be
// set back as before.
func UpdateTenant(ctx context.Context, pool *pgxpool.Pool, id, status, displayName string) (*Tenant, error) {
	if id == "" {
		return nil, ErrTenantNotFound
	}
	var t *Tenant
	var err error
	if status == "" || status == tenantStatusOffboarding {
		t, err = scanTenant(pool.QueryRow(ctx, updateTenantSQL, id, status, displayName))
	} else {
		t, err = updateTenantStatus(ctx, pool, id, status, displayName)
	}
	if errors.Is(err, ErrTenantDeleteRunning) {
		return nil, err
	}
	if err != nil {
		if pgxdb.AbsentOrMalformed(err) {
			return nil, ErrTenantNotFound
		}
		return nil, fmt.Errorf("store: update tenant: %w", err)
	}
	return t, nil
}

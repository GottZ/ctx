package handler

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/GottZ/ctx/internal/auth"
	"github.com/GottZ/ctx/internal/callarchive/record"
	"github.com/GottZ/ctx/internal/pgxdb"
	"github.com/GottZ/ctx/internal/store"
	"github.com/google/uuid"
)

// Tenant lifecycle manage-actions (MT T05a + T05b, Achse 01-T5; design/01 §4.3).
// All admin-gated via actionRequiresAdmin. T05a = create/list/get/update; T05b =
// delete = full-prune (this slice). The one remaining T05 concern is carved out
// along the design's own seam and deferred:
//   - E6 engine-turn suspend gate (per-turn status re-check, addendum §6.4,
//     chat/engine.go:208) = T05c. Note: status='suspended' set via tenant-update
//     ALREADY bites at the next auth through the 060 ctx_auth status gate; T05c
//     only adds the cut for already-running long-lived sessions (R-LEAK6).

// reservedSlug reports whether a tenant slug is in the system-reserved namespace
// ('_'-prefix, e.g. '_global' = the settings identity). design/01 §4.3 Finding
// 17: this is a SEPARATE gate from firstReservedScope (which checks home/allowed
// SCOPES, not a tenant slug — a new slug field does NOT inherit that gate). The
// 'default' slug is NOT '_'-prefixed and is protected only by UNIQUE(slug), so a
// second tenant-create slug='default' is a 409 (ErrTenantSlugExists), not 400.
func reservedSlug(slug string) bool {
	return strings.HasPrefix(slug, "_")
}

// slugPattern is the tenant-slug charset gate (BE5-1, Masterplan K5; design/04
// §D-A SEC-1). 1..24 chars of ASCII-lowercase alnum + internal hyphen, no
// leading/trailing hyphen. This deliberately excludes ':', whitespace, '_',
// uppercase and any non-ASCII/Unicode-homograph. It is Defense-in-Depth/hygiene,
// NOT the S1 collision-bearer (that is the scope name-gate + UNIQUE(slug)) — but
// it is load-bearing for clean prefix attribution: the D2a auto-prefix
// '<slug>:<name>' parses the slug off the LAST ':'; a ':'-or-whitespace-carrying
// slug would mis-attribute that prefix. The legacy 'default' slug satisfies it
// (grandfathered, no data migration).
var slugPattern = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,22}[a-z0-9])?$`)

// scopeNamePattern is the S1-bearing name gate for self-service scope-create
// (BE5-3, Masterplan K1; design/04 §D-A name-gate). The caller chooses ONLY the
// name part; the server prepends the resolved tenant slug to build
// '<slug>:<name>'. DNS-label style: 1..24 chars of ASCII-lowercase alnum +
// internal hyphen, no edge hyphen. It excludes ':' (the prefix separator — the
// structural S1 collision-bearer together with UNIQUE(slug)), whitespace, '_',
// uppercase and any non-ASCII/Unicode-homograph BY CONSTRUCTION, not by
// blacklist. Parsing the scope off the LAST ':' is then unambiguous (name carries
// no ':'), so (tenant,name)→scope is injective: two distinct tenants can never
// construct the same scope string.
var scopeNamePattern = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,22}[a-z0-9])?$`)

// scopeCreateSpec is the JSON shape under req.Data for scope-create. The caller
// supplies ONLY the bare name; the '<slug>:' prefix is derived server-side from
// the resolved tenant (never the payload) → cross-tenant prefix-injection is
// structurally impossible (S1). TenantID is a SERVER-ADMIN-ONLY override
// (provision for a foreign tenant); a non-server-admin's TenantID is ignored, so
// it can only ever address its OWN '<slug>:' namespace (S2). The frozen FE
// contract (web/src/lib/api/scopes.ts) sends this override as data.tenant_id.
type scopeCreateSpec struct {
	Name     string `json:"name"`
	TenantID string `json:"tenant_id,omitempty"`
}

type tenantSpec struct {
	Slug        string `json:"slug"`
	DisplayName string `json:"display_name"`
}

// maxTenantLimit is the upper bound per structural dimension (BEQ-1b, design/02
// §1). It sits SAFELY below int4-MAX so a fat-finger ("10_000_000_000 = basically
// unlimited") hits the write validation (→ 400) instead of overflowing the typed
// 069 INTEGER column (22003 → 500). 0 is a VALID stored value ("frozen": creation
// blocked without suspending the tenant); negative is rejected (the n >= -1
// permanent-lockout footgun).
const maxTenantLimit = 1_000_000

var (
	// errLimitRange — a present limit is negative or above maxTenantLimit (→ 400).
	errLimitRange = errors.New("max_scopes/max_keys must each be an integer between 0 and 1000000")
	// errLimitsBothNeeded — tenant-limit-set with a field missing from the JSON
	// object (→ 400). A partial PATCH must NOT silently relax a dimension to
	// unlimited; the set is REPLACE-semantics, both keys mandatory.
	errLimitsBothNeeded = errors.New("both max_scopes and max_keys are required")
)

// limitsFromData decodes + range-validates the structural limit fields from the
// manage payload. ONE helper feeds both write paths (tenant-create seeding and
// tenant-limit-set) so the validation can never diverge. Three states per field:
//   - ABSENT: requirePresence (limit-set) → errLimitsBothNeeded; otherwise (create
//     seed) → nil pointer = "leave the 069 column DEFAULT" (the caller seeds only
//     supplied dimensions).
//   - explicit null: → nil pointer = unlimited for that dimension (set-to-unlimited;
//     replace, not patch).
//   - a number: must be 0 <= v <= maxTenantLimit, else errLimitRange. 0 is valid
//     (frozen); a non-integer / negative / over-range value is errLimitRange.
//
// Presence is detected via map[string]json.RawMessage (a *int alone cannot tell
// absent from explicit null). The returned pointers carry only the parsed values;
// the absent-vs-null distinction is consumed HERE (it only changes which error or
// nil a field yields), so callers receive the clean (*int, *int).
func limitsFromData(data json.RawMessage, requirePresence bool) (maxScopes, maxKeys *int, err error) {
	var fields map[string]json.RawMessage
	if len(data) > 0 {
		if uerr := json.Unmarshal(data, &fields); uerr != nil {
			return nil, nil, uerr
		}
	}
	if maxScopes, err = oneLimitField(fields, "max_scopes", requirePresence); err != nil {
		return nil, nil, err
	}
	if maxKeys, err = oneLimitField(fields, "max_keys", requirePresence); err != nil {
		return nil, nil, err
	}
	return maxScopes, maxKeys, nil
}

// oneLimitField parses a single optional limit key (see limitsFromData). A present
// null (or empty raw) → nil = unlimited; a present number → a range-checked *int.
func oneLimitField(fields map[string]json.RawMessage, key string, requirePresence bool) (*int, error) {
	raw, present := fields[key]
	if !present {
		if requirePresence {
			return nil, errLimitsBothNeeded
		}
		return nil, nil // absent: keep the 069 DEFAULT (create) / no-op
	}
	if t := strings.TrimSpace(string(raw)); t == "null" || t == "" {
		return nil, nil // explicit null = unlimited for this dimension
	}
	var v int
	if json.Unmarshal(raw, &v) != nil {
		return nil, errLimitRange // non-integer (string, float, bool, ...) → 400
	}
	if v < 0 || v > maxTenantLimit {
		return nil, errLimitRange
	}
	return &v, nil
}

// errModelConsumerLimitRange — a present max_model_consumers is not an integer
// between 0 and maxTenantLimit (→ 400).
var errModelConsumerLimitRange = errors.New("max_model_consumers must be an integer between 0 and 1000000, or null for unlimited")

// modelConsumerLimitFromData reads the OPTIONAL max_model_consumers field of
// tenant-limit-set (N22, design/01 §4.9). Unlike max_scopes/max_keys it may be
// absent: absent (set=false) leaves the column as it is — the field arrived
// after the two mandatory ones, and making it mandatory would break every
// existing caller. Present: null = unlimited, a number = the cap, with the
// same range as the other two (0 = frozen: no new or reactivated consumer).
func modelConsumerLimitFromData(data json.RawMessage) (limit *int, set bool, err error) {
	var fields map[string]json.RawMessage
	if len(data) > 0 {
		if uerr := json.Unmarshal(data, &fields); uerr != nil {
			return nil, false, uerr
		}
	}
	if _, present := fields["max_model_consumers"]; !present {
		return nil, false, nil
	}
	v, err := oneLimitField(fields, "max_model_consumers", true)
	if err != nil {
		return nil, false, errModelConsumerLimitRange
	}
	return v, true, nil
}

// handleTenantLimitSet writes the structural per-tenant caps (BEQ-1b, design/02
// §3b). Tier tierServerAdmin (actionTier): the cap is an OPERATOR ceiling, never
// tenant-self-raisable (the tenant-usage-get READ is the tenant-admin counterpart
// — K10 tier-asymmetry). REPLACE-semantics: limitsFromData(req.Data, true) forces
// BOTH max_scopes and max_keys to be present (a missing field → 400, no silent
// uncap); a present null = unlimited, a present number = the cap. The model
// consumer cap max_model_consumers is optional (modelConsumerLimitFromData):
// absent leaves it, present writes it in the same UPDATE. Unknown/malformed
// id → 404 (no oracle). The 200 re-reads the row so the response echoes the stored
// limits (the frozen FE TenantResponse {success, tenant}); SetTenantLimits returns
// no row, so the re-get is how the echo is produced.
func (h *ManageHandler) handleTenantLimitSet(w http.ResponseWriter, r *http.Request, _ *auth.AuthResult, req manageRequest) {
	if req.ID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "error": "id required"})
		return
	}
	maxScopes, maxKeys, err := limitsFromData(req.Data, true)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "error": err.Error()})
		return
	}
	maxConsumers, setConsumers, err := modelConsumerLimitFromData(req.Data)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "error": err.Error()})
		return
	}
	if setConsumers {
		err = store.SetTenantLimitsWithModelConsumers(r.Context(), h.pool, req.ID, maxScopes, maxKeys, maxConsumers)
	} else {
		err = store.SetTenantLimits(r.Context(), h.pool, req.ID, maxScopes, maxKeys)
	}
	if err != nil {
		if errors.Is(err, store.ErrTenantNotFound) {
			writeJSON(w, http.StatusNotFound, map[string]any{"success": false, "error": "tenant not found"})
			return
		}
		adminWriteFailed(r, "manage: tenant-limit-set failed", err, statementOutcome(err))
		writeJSON(w, http.StatusInternalServerError, map[string]any{"success": false, "error": "set tenant limits failed"})
		return
	}
	// Echo the canonical stored row. SetTenantLimits already committed, so a re-read
	// failure here is purely cosmetic — still report success.
	tn, err := store.GetTenant(r.Context(), h.pool, req.ID)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"success": true})
		return
	}
	// The model consumer cap (161) is read on demand — it is not part of the
	// shared tenant read path (store.Tenant.MaxModelConsumers, omitempty). The
	// echo renders the key even for an unlimited cap (null), so the caller who
	// just lifted the cap reads the lifted value and not a missing key; a
	// failed read is cosmetic and leaves the key out.
	if capacity, err := store.TenantModelConsumerCap(r.Context(), h.pool, req.ID); err == nil {
		writeJSON(w, http.StatusOK, map[string]any{"success": true, "tenant": tenantWithCap{Tenant: tn, MaxModelConsumers: capacity}})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "tenant": tn})
}

// tenantWithCap is the tenant-limit-set echo: the shared tenant row with the
// 161 cap rendered explicitly — null for unlimited — where the shared row
// omits it (store.Tenant.MaxModelConsumers is omitempty because the read
// path serves schemas before 161). The outer field shadows the embedded one
// under the same JSON key.
type tenantWithCap struct {
	*store.Tenant
	MaxModelConsumers *int `json:"max_model_consumers"`
}

// handleTenantUsageGet returns one tenant's structural usage (scope_count +
// active-key_count) alongside its limits (BEQ-1b, design/02 §3 / design/05
// Cross-Doc #3). Tier tierTenantAdmin. SECURITY (the load-bearing pin): the target
// is ALWAYS ar.TenantID for a non-server-admin — req.ID is read ONLY when
// IsServerAdmin (byte-analog handleTenantQuotaGet). A tenant-admin B sending id=A
// is therefore counted against B, NEVER A → no cross-tenant counts oracle. An empty
// ar.TenantID (never happens for a valid non-server-admin key — ctx_auth guarantees
// one, and the tier gate already rejected it) collapses to a 404 (fail-closed).
func (h *ManageHandler) handleTenantUsageGet(w http.ResponseWriter, r *http.Request, ar *auth.AuthResult, req manageRequest) {
	if ar == nil {
		// Defense in depth — the tier gate already rejected anon callers.
		writeJSON(w, http.StatusUnauthorized, map[string]any{"success": false, "error": "unauthorized"})
		return
	}
	target := ar.TenantID
	if ar.IsServerAdmin() && req.ID != "" {
		target = req.ID
	}
	maxScopes, maxKeys, err := store.TenantLimits(r.Context(), h.pool, target)
	if err != nil {
		if errors.Is(err, store.ErrTenantNotFound) {
			writeJSON(w, http.StatusNotFound, map[string]any{"success": false, "error": "tenant not found"})
			return
		}
		writeJSON(w, http.StatusInternalServerError, map[string]any{"success": false, "error": "tenant limits lookup failed"})
		return
	}
	scopes, err := store.TenantScopes(r.Context(), h.pool, target)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"success": false, "error": "tenant scopes lookup failed"})
		return
	}
	// key_count counts ONLY active keys (ListApiKeys activeOnly=true) — consistent
	// with the KeySlot cap semantics: a revoked (soft-deleted) key frees its slot.
	keys, err := store.ListApiKeys(r.Context(), h.pool, target, true)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"success": false, "error": "tenant keys lookup failed"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"success": true,
		"usage": map[string]any{
			"tenant_id":   target,
			"max_scopes":  maxScopes,
			"max_keys":    maxKeys,
			"scope_count": len(scopes),
			"key_count":   len(keys),
		},
	})
}

// validTenantStatus is the lifecycle CHECK domain (059). Validated in the handler
// (→ 400) ahead of the DB CHECK backstop (23514).
func validTenantStatus(s string) bool {
	return s == "active" || s == "suspended" || s == "offboarding"
}

func (h *ManageHandler) handleTenantCreate(w http.ResponseWriter, r *http.Request, ar *auth.AuthResult, req manageRequest) {
	var spec tenantSpec
	if len(req.Data) == 0 || json.Unmarshal(req.Data, &spec) != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "error": "data payload required (slug, display_name)"})
		return
	}
	// Normalize the slug BEFORE the reserved-namespace check: a raw HasPrefix
	// would let a leading-whitespace slug (" _global") slip past the '_'-gate and
	// plant a near-homograph of the system sentinel. Trim, then validate + store
	// the trimmed value.
	spec.Slug = strings.TrimSpace(spec.Slug)
	if spec.Slug == "" || spec.DisplayName == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "error": "slug and display_name are required"})
		return
	}
	if reservedSlug(spec.Slug) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "error": "slug names starting with '_' are reserved (system namespace)"})
		return
	}
	// Charset gate (BE5-1): runs AFTER the reserved-namespace check so a '_'-slug
	// keeps its specific "reserved" 400, while everything else off-charset
	// (uppercase, ':', whitespace, '_'-internal, Unicode) is rejected here. Hard
	// hygiene for the D2a '<slug>:<name>' auto-prefix attribution.
	if !slugPattern.MatchString(spec.Slug) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "error": "slug must be 1-24 chars of a-z, 0-9, '-' (no leading/trailing '-')"})
		return
	}
	// BEQ-1b create-seeding (design/02 §3a): optional structural limits in the
	// create payload, validated by the SAME limitsFromData helper as tenant-limit-set
	// (symmetric range gate). Parse BEFORE the insert so a bad value 400s without
	// creating a tenant. requirePresence=false: an ABSENT dimension keeps the 069
	// column DEFAULT (25/50) — only supplied dimensions are seeded.
	seedScopes, seedKeys, err := limitsFromData(req.Data, false)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "error": err.Error()})
		return
	}
	// BE6-7 compound bootstrap (design/03 §6, design/01 Cross-Doc #3): the initial
	// scope is the auto-prefixed '<slug>:main', built from the gated slug (never the
	// payload — S1). The slug is already slugPattern-bounded (<= 24) and the name is
	// the fixed "main", so the result can never exceed the VARCHAR(50) budget; the
	// pre-check is defence-in-depth that yields a clean 400 ahead of the 22001 the
	// owner-key mint would otherwise raise (the ErrScopeTooLong path, design/03 §6).
	initialScope := spec.Slug + ":" + bootstrapScopeName
	if len(initialScope) > 50 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "error": "scope name too long (max 50 chars including the tenant prefix)"})
		return
	}
	tn, ownerKey, ownerPlaintext, err := h.bootstrapTenant(r.Context(), spec.Slug, spec.DisplayName, initialScope, seedScopes, seedKeys, auditStamp(r, ar))
	if err != nil {
		writeBootstrapError(w, r, err)
		return
	}
	// FLAT compound result (frozen FE contract TenantCreateResult, types.ts): the
	// owner-key plaintext is shown EXACTLY ONCE here (never persisted in clear — only
	// its SHA-256 hash, api_keys.go).
	writeJSON(w, http.StatusOK, map[string]any{
		"success":      true,
		"tenant":       tn,
		"scope":        initialScope,
		"owner_key_id": ownerKey.ID,
		"owner_key":    ownerPlaintext,
	})
}

// bootstrapScopeName is the name part of the initial auto-prefixed scope minted by
// the compound tenant-create. The registered scope is '<slug>:main' — a sane
// default home for the owner key so the tenant is immediately usable (not inert,
// K10). The slug carries the cross-tenant uniqueness (S1); 'main' is just the
// conventional first scope.
const bootstrapScopeName = "main"

// bootstrapTenant runs the ATOMIC compound tenant-create (design/03 §6, closing
// K10): in ONE transaction it (a) creates the tenant, (b) seeds the supplied
// structural limits over the 069 DEFAULTs, (c) registers the initial auto-prefixed
// scope CAP-FREE (maxScopes=-1, so the first scope never wedges on a max_scopes=0
// seed), and (d) mints the owner key (role='owner', home + allowed = that scope).
// Any step's failure rolls the whole tx back — there is never a half-created, inert
// tenant. The insert ORDER is load-bearing: the scope (c) is registered BEFORE the
// owner key (d) so the key's home_scope already exists in context_tenant_scopes
// (T22). The owner-key mint skips the key quota by construction (MintOwnerKey, no
// cap) and skips T22 legitimately (server-admin tenant-create, freshly registered
// own scope). It returns the tenant (with seeded limits echoed), the owner key
// record, and its plaintext (shown once). stamp attributes the owner-key mint in
// the audit trail (migration 160: via='api', actor = the creating server-admin).
func (h *ManageHandler) bootstrapTenant(ctx context.Context, slug, displayName, initialScope string, seedScopes, seedKeys *int, stamp store.AuditStamp) (*store.Tenant, store.ApiKey, string, error) {
	// The two labels are the caller's own words, not At("bootstrap"): the texts
	// have always been "bootstrap begin"/"bootstrap commit" without the colon,
	// and %w keeps writeBootstrapError's errors.As(&pgErr) path intact.
	var (
		tn        *store.Tenant
		key       store.ApiKey
		plaintext string
	)
	err := pgxdb.Write(ctx, h.pool, pgxdb.Stages{Begin: "bootstrap begin", Commit: "bootstrap commit"}, func(tx pgx.Tx) error {
		// (a) Tenant row. A duplicate slug surfaces as ErrTenantSlugExists (→ 409).
		var err error
		tn, err = store.CreateTenantTx(ctx, tx, slug, displayName)
		if err != nil {
			return err
		}

		// (b) Seed only the dimensions the payload supplied, merged over tn's 069
		// DEFAULTs (25/50) so an absent dimension keeps its default — inside this tx, so
		// the caps commit with the tenant (no uncapped window, design/04 §D-B S3).
		if seedScopes != nil || seedKeys != nil {
			newScopes, newKeys := tn.MaxScopes, tn.MaxKeys
			if seedScopes != nil {
				newScopes = seedScopes
			}
			if seedKeys != nil {
				newKeys = seedKeys
			}
			if err := store.SetTenantLimitsTx(ctx, tx, tn.ID, newScopes, newKeys); err != nil {
				return err
			}
			tn.MaxScopes, tn.MaxKeys = newScopes, newKeys
		}

		// (c) Register the initial scope CAP-FREE (maxScopes=-1), BEFORE the owner key.
		capFree := -1
		if _, err := store.AssignTenantScopeTx(ctx, tx, tn.ID, initialScope, &capFree); err != nil {
			return err
		}

		// (d) Owner key: the single sanctioned path to role='owner' (MintOwnerKey), home
		// + allowed pinned to the just-registered scope. A 22001 here (over-long scope)
		// is mapped to a clean 400 by writeBootstrapError, not an anonymous 500.
		key, plaintext, err = store.MintOwnerKey(ctx, tx, slug+" owner", initialScope, []string{initialScope}, tn.ID, stamp)
		return err
	})
	if err != nil {
		return nil, store.ApiKey{}, "", err
	}
	return tn, key, plaintext, nil
}

// adminWriteFailed is the failure line of an admin write route (tenants,
// scopes, grants, quotas; issue #483): the error, what the write left behind
// and the request id that joins it to the request line — no argument of the
// request, no name, no key.
func adminWriteFailed(r *http.Request, msg string, err error, outcome string) {
	ctx := r.Context()
	logRequestError(ctx, msg, "error", err, "write_outcome", outcome, "request_id", RequestIDFromContext(ctx))
}

// callerDataCodes are the data exceptions (SQLSTATE class 22) a value of the
// request causes on an admin write: a NUL character in text (22021) or in a
// JSON value (22P05), a value longer than its column (22001), a number out of
// its column's range (22003). The rest of class 22 stays a server fault — a
// division by zero, a vector of the wrong dimension (pgvector's 22000) come
// from the server's own statements and data, and so does a text that is no
// literal of its type (22P02): no admin route casts a request's value
// unchecked, while the audit stamp casts a server value (the actor key id).
var callerDataCodes = map[string]bool{"22001": true, "22003": true, "22021": true, "22P05": true}

// callerDataError returns the PostgreSQL error of a write the database
// refused for a value of the request (callerDataCodes, issue #505), nil for
// any other error. Such a refusal is the caller's mistake, like a taken name:
// the route answers it 4xx and writes no line, so an admin key cannot write
// ERROR lines at will.
func callerDataError(err error) *pgconn.PgError {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && callerDataCodes[pgErr.Code] {
		return pgErr
	}
	return nil
}

// writeCallerDataError answers err with status and the database's message
// (never its DETAIL, which can quote the refused row) when it is a
// callerDataError, and reports whether it did.
func writeCallerDataError(w http.ResponseWriter, status int, err error) bool {
	pgErr := callerDataError(err)
	if pgErr == nil {
		return false
	}
	writeJSON(w, status, map[string]any{"success": false,
		"error": "the database cannot store a value of the request: " + pgErr.Message})
	return true
}

// writeAdminFailure answers a failed admin write: 400 without a line when the
// database refused a value of the request (writeCallerDataError), else 500
// with text and the route's failure line (adminWriteFailed).
func writeAdminFailure(w http.ResponseWriter, r *http.Request, msg string, err error, outcome, text string) {
	if rej := requestKeyGoneReject(err); rej != nil {
		writeJSONReject(w, rej) // a refusal, not a fault (issue #555): no line
		return
	}
	if writeCallerDataError(w, http.StatusBadRequest, err) {
		return
	}
	adminWriteFailed(r, msg, err, outcome)
	writeJSON(w, http.StatusInternalServerError, map[string]any{"success": false, "error": text})
}

// writeBootstrapError maps a compound tenant-create failure to its HTTP status. A
// rolled-back tx means NO partial tenant escaped (the atomicity guarantee), so each
// of these is a clean terminal response. The 22001 (value too long) from the
// owner-key mint surfaces as a 400 'scope name too long' (design/03 §6
// ErrScopeTooLong), never an anonymous 500.
func writeBootstrapError(w http.ResponseWriter, r *http.Request, err error) {
	var pgErr *pgconn.PgError
	switch {
	case errors.Is(err, store.ErrTenantSlugExists):
		writeJSON(w, http.StatusConflict, map[string]any{"success": false, "error": "tenant slug already exists"})
	case errors.Is(err, store.ErrScopeExists):
		// The slug is UNIQUE and the scope is slug-derived, so a fresh tenant can
		// never collide here — defensive 409 rather than a misleading 500.
		writeJSON(w, http.StatusConflict, map[string]any{"success": false, "error": "initial scope already exists"})
	case errors.As(err, &pgErr) && pgErr.Code == "22001":
		writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "error": "scope name too long (max 50 chars including the tenant prefix)"})
	default:
		writeAdminFailure(w, r, "manage: tenant-create failed", err, writeOutcome(err), "create tenant failed")
	}
}

func (h *ManageHandler) handleTenantList(w http.ResponseWriter, r *http.Request, _ *auth.AuthResult, _ manageRequest) {
	tenants, err := store.ListTenants(r.Context(), h.pool)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"success": false, "error": "list tenants failed"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "tenants": tenants})
}

func (h *ManageHandler) handleTenantGet(w http.ResponseWriter, r *http.Request, _ *auth.AuthResult, req manageRequest) {
	if req.ID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "error": "id required"})
		return
	}
	tn, err := store.GetTenant(r.Context(), h.pool, req.ID)
	if errors.Is(err, store.ErrTenantNotFound) {
		writeJSON(w, http.StatusNotFound, map[string]any{"success": false, "error": "tenant not found"})
		return
	}
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"success": false, "error": "get tenant failed"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "tenant": tn})
}

func (h *ManageHandler) handleTenantUpdate(w http.ResponseWriter, r *http.Request, _ *auth.AuthResult, req manageRequest) {
	if req.ID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "error": "id required"})
		return
	}
	// status comes from req.Status; an optional display_name patch from data.
	displayName := ""
	if len(req.Data) > 0 {
		var spec tenantSpec
		if err := json.Unmarshal(req.Data, &spec); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "error": "unparseable data payload"})
			return
		}
		displayName = spec.DisplayName
	}
	if req.Status == "" && displayName == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "error": "nothing to update (provide status and/or display_name)"})
		return
	}
	if req.Status != "" && !validTenantStatus(req.Status) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "error": "status must be active, suspended, or offboarding"})
		return
	}
	tn, err := store.UpdateTenant(r.Context(), h.pool, req.ID, req.Status, displayName)
	if errors.Is(err, store.ErrTenantNotFound) {
		writeJSON(w, http.StatusNotFound, map[string]any{"success": false, "error": "tenant not found"})
		return
	}
	if errors.Is(err, store.ErrTenantDeleteRunning) {
		writeJSON(w, http.StatusConflict, map[string]any{"success": false, "error": tenantDeleteRunningMsg})
		return
	}
	if err != nil {
		writeAdminFailure(w, r, "manage: tenant-update failed", err, statementOutcome(err), "update tenant failed")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "tenant": tn})
}

// defaultTenantID is the fixed UUID of the single-tenant default tenant (059, E9
// slug 'default') that carries the ENTIRE legacy corpus (all of private/work/
// shared). It is referenced here only to GUARD it against tenant-delete. The
// canonical definition lives in the store layer (store.DefaultTenantID, T06);
// this is a package-local alias so the guard reads cleanly.
//
// TENANT-DECISION(prune-default-guard): tenant-delete REFUSES the default tenant
// (400) — a full-prune of it would destroy the whole single-tenant corpus (every
// block in every scope), irreversibly (W17 minimal blast-radius). The guard lives
// at the handler (policy) layer, NOT in store.PruneTenant (mechanism), so
// test-tenant teardown and a future deliberate operator path can still reach the
// raw prune. Umentscheidbar: an operator who genuinely offboards the default
// tenant must lift this guard explicitly.
const defaultTenantID = store.DefaultTenantID

// tenantDeleteIncompleteMsg is the answer of a tenant-delete that failed
// after its first step (store.ErrTenantPruneIncomplete): the tenant's state
// and the way on (issue #555).
const tenantDeleteIncompleteMsg = "delete tenant failed: the tenant is offboarding — its keys, sessions and OAuth tokens are refused — " +
	"and part of its data is deleted; run tenant-delete again to finish it"

// tenantOffboardingMsg answers a write that was to add something to a tenant
// whose delete has begun (store.ErrTenantOffboarding, issues #555, #593): a
// scope, a project or the re-init of one, a project-provision re-run, a key, a
// model consumer or its reactivation — and a write to the sealed secrets of
// one of its projects: a forge PATCH, a project delete, forge-token-set, the
// webhook secret's rotation or deactivation (issue #619).
const tenantOffboardingMsg = "the tenant is being deleted; it takes nothing new"

// tenantDeleteRunningMsg answers a tenant-update that names a status other
// than offboarding while a delete of the tenant runs
// (store.ErrTenantDeleteRunning, issue #593).
const tenantDeleteRunningMsg = "a delete of the tenant is running: its status stays offboarding until that delete has ended; nothing was changed"

// tenantDeleteStatusSetBackMsg answers a tenant-delete that stopped because
// the tenant's status was set back while it ran (store.ErrTenantStatusSetBack)
// by something other than tenant-update, which refuses that
// (tenantDeleteRunningMsg): an instance of an older version, or SQL. The
// tenant is not offboarding then, which tenantDeleteIncompleteMsg says.
const tenantDeleteStatusSetBackMsg = "delete tenant failed: the tenant's status was changed while the delete ran, so the tenant is not offboarding — " +
	"what is left of its keys, sessions and OAuth tokens authenticates again — and part of its data is deleted; run tenant-delete again to finish it"

// handleTenantDelete runs the T05b full-prune (store.PruneTenant): the FK-ordered,
// batched mass-DELETE of the tenant's scope-carried data, its keys, then the
// tenant row (design/01 §4.3.1). Admin-gated upstream (actionRequiresAdmin); the
// default tenant is additionally guarded (400). Unknown/malformed id → 404.
//
// The id is checked before PruneTenant runs (issue #505): an id that is no
// uuid names no tenant, and its NUL character would otherwise reach the
// database as a 22021. Every failure PruneTenant returns is then the
// server's — 500 with its line — since its statements commit one by one and
// write_outcome must say that an earlier one may have removed something.
// tenantDeleteDeadline bounds a tenant-delete that runs detached from its
// client (issue #555, review round): without it, a delete waiting on a lock
// that a session elsewhere never gives up ran until the process ended. Fixed,
// not a policy: a delete that reaches it stops at its next statement, rolls
// back the batch in flight, leaves the tenant offboarding and answers
// tenantDeleteIncompleteMsg — and the next tenant-delete goes on from what is
// left, so no tenant needs a longer one. Measured: 100 000 blocks in 9.1–9.8 s
// (TestPrune100kPlain), so 10 M blocks in about 16 min; the bound is more than
// seven times that. A delete holds one pool connection at a time (each batch
// its own transaction) and no model or write budget. A variable for tests.
var tenantDeleteDeadline = 2 * time.Hour

// tenantDeleteSpec is the optional data of `manage tenant-delete`. Unknown fields are
// refused: a misspelt as_of must not become a delete up to now, and nor must one without
// a value.
type tenantDeleteSpec struct {
	// AsOf: when the delete ran first, for one that is run again on a database
	// restored from a dump (store.PruneTenant).
	AsOf givenTime `json:"as_of"`
}

const tenantDeleteHelp = "data is optional and takes as_of alone (RFC 3339, never null: the as_of of the same delete's first run, on a database restored from a dump) — unknown fields are refused"

func (h *ManageHandler) handleTenantDelete(w http.ResponseWriter, r *http.Request, ar *auth.AuthResult, req manageRequest) {
	if req.ID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "error": "id required"})
		return
	}
	id, err := uuid.Parse(req.ID)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"success": false, "error": "tenant not found"})
		return
	}
	// The parsed id, not the string: PostgreSQL reads the default tenant's id
	// in capitals, in braces or without hyphens as the same uuid.
	if id.String() == defaultTenantID {
		writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "error": "the default tenant cannot be deleted"})
		return
	}
	var spec tenantDeleteSpec
	if len(req.Data) > 0 && decodeExact(req.Data, &spec) != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "error": tenantDeleteHelp})
		return
	}
	var deletion string
	with := []store.PruneOption{store.PruneDeletionID(&deletion)}
	if spec.AsOf.at != nil {
		with = append(with, store.PruneAsOf(*spec.AsOf.at))
	}
	// The delete runs to its end whatever the client does (issue #555), as a
	// confirmed purge does: a client that gave up (the CLI's 120 s, a proxy's
	// read timeout) cancelled the batch in flight and left the tenant
	// offboarding and half deleted. Its answer goes out through the
	// keepalive's rolling write deadline (query_keepalive.go): http.Server's
	// WriteTimeout (120 s) is fixed when the request was read, and a delete at
	// the target scale runs for minutes. Every batch is its own transaction,
	// so a delete that ends at shutdown leaves whole batches.
	ka := armQueryKeepalive(r.Context(), w, false)
	defer ka.close()
	w = ka
	// The key hard-delete is recorded as via='offboarding' with this server-admin
	// as actor (PruneTenant pins the channel; migration 160).
	dctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), tenantDeleteDeadline)
	defer cancel()
	defer record.OrdersGiven(dctx) // whatever comes of it
	err = store.PruneTenant(dctx, h.pool, req.ID, auditStamp(r, ar), with...)
	if errors.Is(err, store.ErrAsOfAhead) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "error": asOfAhead})
		return
	}
	if errors.Is(err, store.ErrTenantNotFound) {
		writeJSON(w, http.StatusNotFound, map[string]any{"success": false, "error": "tenant not found"})
		return
	}
	if err != nil {
		// PruneTenant deletes in several statements, each committing on its
		// own: what an earlier one removed is not known here.
		adminWriteFailed(r, "manage: tenant-delete failed", err, writeUnknown)
		msg := "delete tenant failed"
		switch {
		case errors.Is(err, store.ErrTenantStatusSetBack):
			msg = tenantDeleteStatusSetBackMsg
		case errors.Is(err, store.ErrTenantPruneIncomplete):
			msg = tenantDeleteIncompleteMsg
		}
		writeJSON(w, http.StatusInternalServerError, map[string]any{"success": false, "error": msg})
		return
	}
	body := map[string]any{"success": true, "deleted": req.ID, "cold_archives": store.TenantColdArchives(dctx, h.pool, id.String()).
		OrdersToCopy(dctx, h.pool, deletion, record.CopiesOrders())}
	at, scopes := store.TenantDeletedAsOf(dctx, h.pool, id.String())
	if at != nil {
		body["as_of"] = at
	}
	// The names of the scopes too: on a database restored from a dump that does not have
	// the tenant, a clear of each stands in for this delete, and nothing else knows them.
	about := []any{"tenant_id", id.String(), "scopes", scopes, "as_of", at, "request_id", RequestIDFromContext(r.Context())}
	if spec.AsOf.at != nil {
		left := store.TenantLeftByAsOf(dctx, h.pool, id.String())
		body["left_by_as_of"] = left
		about = append(about, "left_by_as_of", left)
	}
	slog.Info("manage: tenant deleted", about...)
	writeJSON(w, http.StatusOK, body)
}

// Cross-tenant grant manage-actions (MT T17, Achse 02-V4; design/02 §V4). The
// friend-tenant read channel: an admin grants tenant B read access to a scope
// owned by tenant A. Read takes effect at the grantee's NEXT auth (ctx_auth, 060,
// re-resolves read_scopes per request) — these actions never mutate a running
// session, and never touch the WRITE side. Admin-gated via actionRequiresAdmin
// using the server-global is_admin; per-tenant-admin scoping is Achse 05 (T25,
// §V4 deps note) — explicitly named, no hidden coupling.

type grantSpec struct {
	GranteeTenant string `json:"grantee_tenant"`
	GrantedScope  string `json:"granted_scope"`
}

func (h *ManageHandler) handleTenantGrantCreate(w http.ResponseWriter, r *http.Request, ar *auth.AuthResult, req manageRequest) {
	var spec grantSpec
	if len(req.Data) == 0 || json.Unmarshal(req.Data, &spec) != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "error": "data payload required (grantee_tenant, granted_scope)"})
		return
	}
	spec.GrantedScope = strings.TrimSpace(spec.GrantedScope)
	if spec.GranteeTenant == "" || spec.GrantedScope == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "error": "grantee_tenant and granted_scope are required"})
		return
	}
	// '_'-system scopes are never grantable. The granted_scope FK to
	// context_tenant_scopes is the fail-closed backstop (a '_'-scope is not an
	// ownable, registered scope → store ErrGrantUnknownTarget), but reject early
	// with a clear 400 — same reserved-namespace rule as reservedSlug/api_keys.go:44.
	if strings.HasPrefix(spec.GrantedScope, "_") {
		writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "error": "system scopes ('_'-prefixed) cannot be granted"})
		return
	}
	g, err := store.CreateTenantGrant(r.Context(), h.pool, spec.GranteeTenant, spec.GrantedScope, ar.ApiKeyID)
	switch {
	case errors.Is(err, store.ErrGrantExists):
		writeJSON(w, http.StatusConflict, map[string]any{"success": false, "error": "grant already exists"})
	case errors.Is(err, store.ErrGrantUnknownTarget):
		writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "error": "unknown grantee tenant or unregistered scope"})
	case err != nil:
		writeAdminFailure(w, r, "manage: tenant-grant-create failed", err, statementOutcome(err), "create grant failed")
	default:
		writeJSON(w, http.StatusOK, map[string]any{"success": true, "grant": g})
	}
}

func (h *ManageHandler) handleTenantGrantList(w http.ResponseWriter, r *http.Request, _ *auth.AuthResult, req manageRequest) {
	// req.ID, if present, narrows to one grantee tenant's grants; empty = all.
	grants, err := store.ListTenantGrants(r.Context(), h.pool, req.ID)
	if errors.Is(err, store.ErrGrantUnknownTarget) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "error": "malformed grantee_tenant filter"})
		return
	}
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"success": false, "error": "list grants failed"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "grants": grants})
}

func (h *ManageHandler) handleTenantGrantDelete(w http.ResponseWriter, r *http.Request, _ *auth.AuthResult, req manageRequest) {
	if req.ID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "error": "id required"})
		return
	}
	err := store.DeleteTenantGrant(r.Context(), h.pool, req.ID)
	if errors.Is(err, store.ErrGrantNotFound) {
		writeJSON(w, http.StatusNotFound, map[string]any{"success": false, "error": "grant not found"})
		return
	}
	if err != nil {
		writeAdminFailure(w, r, "manage: tenant-grant-delete failed", err, statementOutcome(err), "delete grant failed")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "deleted": req.ID})
}

// handleScopeCreate registers ONE self-service scope for a tenant (BE5-3,
// Masterplan K1; design/04 §D-A, design/01 §3). Tier tierTenantAdmin (NOT the
// server-admin tier of its tenant-* case neighbours): the handler is
// tenant-isolated — the binding tenant is ar.TenantID for a tenant-admin (a
// server-admin MAY target another via data.tenant_id / req.ID), and the scope
// PREFIX is the DB slug of that tenant, never the payload. A non-server-admin
// therefore can only write in its OWN '<slug>:' namespace → no cross-tenant squat
// (S1+S2). The name gate (scopeNamePattern) excludes ':' (S1 collision-bearer).
func (h *ManageHandler) handleScopeCreate(w http.ResponseWriter, r *http.Request, ar *auth.AuthResult, req manageRequest) {
	if ar == nil {
		// Defense in depth — the tier gate already rejected anon callers.
		writeJSON(w, http.StatusUnauthorized, map[string]any{"success": false, "error": "unauthorized"})
		return
	}
	var spec scopeCreateSpec
	if len(req.Data) == 0 || json.Unmarshal(req.Data, &spec) != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "error": "data payload required (name)"})
		return
	}
	// Target-tenant resolution (S2): a non-server-admin is ALWAYS bound to its own
	// ar.TenantID — the override (data.tenant_id, or the top-level req.ID) is read
	// ONLY for a server-admin. So an attacker can never choose the prefix authority
	// and never squat a foreign namespace. data.tenant_id is the frozen FE channel
	// (scopes.ts); req.ID is honoured as a fallback for the task's manage shape.
	override := spec.TenantID
	if override == "" {
		override = req.ID
	}
	bindingTenant := ar.TenantID
	if ar.IsServerAdmin() && override != "" {
		bindingTenant = override
	}
	tn, err := store.GetTenant(r.Context(), h.pool, bindingTenant)
	if errors.Is(err, store.ErrTenantNotFound) {
		writeJSON(w, http.StatusNotFound, map[string]any{"success": false, "error": "tenant not found"})
		return
	}
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"success": false, "error": "get tenant failed"})
		return
	}
	// Defense-in-depth: re-validate the STORED slug before building the prefix, so a
	// hypothetical off-charset legacy slug (':'/whitespace) cannot mis-attribute the
	// '<slug>:<name>' prefix. Fail-closed (500) rather than trust the create-time gate alone.
	if !slugPattern.MatchString(tn.Slug) {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"success": false, "error": "tenant slug is not prefix-safe"})
		return
	}
	name := strings.TrimSpace(spec.Name)
	if !scopeNamePattern.MatchString(name) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "error": "name must be 1-24 chars of a-z, 0-9, '-' (no leading/trailing '-', no ':')"})
		return
	}
	scope := tn.Slug + ":" + name
	if len(scope) > 50 {
		// context_tenant_scopes.scope is VARCHAR(50) — a hard backstop ahead of the
		// 22001 the INSERT would otherwise raise (→ 500); pre-check yields a clean 400.
		writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "error": "scope name too long (max 50 chars including the tenant prefix)"})
		return
	}
	// Limits are ALWAYS fetched for the BINDING (target) tenant, NEVER ar.TenantID —
	// otherwise a server-admin targeting tenant B would enforce A's cap. The read is
	// FAIL-CLOSED (S3): a transient error is a 500, never a silent default to
	// unlimited (a pool-exhaustion fault would otherwise void the quota).
	maxScopes, _, err := store.TenantLimits(r.Context(), h.pool, bindingTenant)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"success": false, "error": "tenant limits lookup failed"})
		return
	}
	if _, err := store.AssignTenantScope(r.Context(), h.pool, bindingTenant, scope, maxScopes); err != nil {
		switch {
		case errors.Is(err, store.ErrScopeExists):
			writeJSON(w, http.StatusConflict, map[string]any{"success": false, "error": "scope already exists"})
		case errors.Is(err, store.ErrScopeQuotaExceeded):
			writeJSON(w, http.StatusTooManyRequests, map[string]any{"success": false, "error": "tenant scope quota exceeded"})
		case errors.Is(err, store.ErrTenantNotFound):
			writeJSON(w, http.StatusNotFound, map[string]any{"success": false, "error": "tenant not found"})
		case errors.Is(err, store.ErrTenantOffboarding):
			writeJSON(w, http.StatusConflict, map[string]any{"success": false, "error": tenantOffboardingMsg})
		default:
			adminWriteFailed(r, "manage: scope-create failed", err, writeOutcome(err))
			writeJSON(w, http.StatusInternalServerError, map[string]any{"success": false, "error": "assign scope failed"})
		}
		return
	}
	// The quota accountant resolves scope → tenant from its cached generation;
	// a new scope is unknown to it (= ungated) until the next refresh. Refresh
	// now so a key minted into the new scope is under the tenant's quota from
	// its first call, not after a TTL window (GHSA 2026-10-31 §4).
	if h.quota != nil {
		if err := h.quota.RefreshNow(r.Context()); err != nil {
			slog.Warn("scope-create: quota refresh failed; the new scope is gated after the next TTL refresh", "scope", scope, "error", err)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "scope": scope, "tenant_id": bindingTenant})
}

// handleScopeList lists the caller's OWN tenant scopes (BE5-3; design/01 §3, FE
// scopes.ts listScopes). Tier tierTenantAdmin, server-side filtered on
// ar.TenantID — a server-admin MAY target another tenant via req.ID, but a
// non-server-admin NEVER sees foreign-tenant scopes (no enumeration). Distinct
// from the server-admin scope-overview (deliberately unscoped, whole-store).
//
// The rows are ScopeOverview-shaped to match the frozen FE
// ScopeOverviewListResponse, but block_count/key_count are 0 BY DESIGN: a
// per-scope count would need either the server-admin-only global GROUP-BY of
// store.ScopeOverviews (an index-scan over ALL blocks at the 1M target — wrong
// for a per-tenant list) or a new tenant-scoped count store function (out of this
// wave's file scope). The tenant-scoped read returns the scope inventory; the
// counts are a separate, deferrable enrichment.
func (h *ManageHandler) handleScopeList(w http.ResponseWriter, r *http.Request, ar *auth.AuthResult, req manageRequest) {
	if ar == nil {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"success": false, "error": "unauthorized"})
		return
	}
	target := ar.TenantID
	if ar.IsServerAdmin() && req.ID != "" {
		target = req.ID
	}
	scopes, err := store.TenantScopes(r.Context(), h.pool, target)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"success": false, "error": "list scopes failed"})
		return
	}
	tid := target
	rows := make([]store.ScopeOverview, 0, len(scopes))
	for _, s := range scopes {
		rows = append(rows, store.ScopeOverview{Scope: s, TenantID: &tid})
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "scopes": rows})
}


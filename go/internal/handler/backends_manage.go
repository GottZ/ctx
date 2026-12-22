package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"math"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/GottZ/ctx/internal/auth"
	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/dispatch"
	"github.com/GottZ/ctx/internal/httpx"
	"github.com/GottZ/ctx/internal/llm"
	"github.com/GottZ/ctx/internal/store"
	"github.com/jackc/pgx/v5"
)

// Backend pool manage actions (F3-P1, design 03 §3.4). All five are
// admin-gated via actionRequiresAdmin — without the gate, backend-create
// would be a corpus exfiltration/SSRF API (risk R1; F3 must not go live
// before G03, which is satisfied).
//
// Snapshot propagation is normative: every mutation ends with a SYNCHRONOUS
// pool reload after commit (immediate effect in this process — the only
// instant brake against a compromised backend is backend-update
// enabled=false); the 053 NOTIFY trigger additionally covers psql
// break-glass edits and multi-process convergence.

// backendSpec is the create/update payload. Pointer fields distinguish
// "absent" from zero for patch semantics; presence is double-checked via the
// raw key set where the zero value is meaningful.
type backendSpec struct {
	Name                  *string `json:"name"`
	BaseURL               *string `json:"base_url"`
	Protocol              *string `json:"protocol"`
	ProviderClass         *string `json:"provider_class"`
	APIKeyRef             *string `json:"api_key_ref"`
	Trust                 *string `json:"trust"`
	ConfirmTrustElevation bool    `json:"confirm_trust_elevation"`
	// ConfirmDataCollection guards arming metadata.allow_data_collection —
	// the ONLY way to lift the forced zdr/deny of an openrouter-class
	// backend (never implicit via trust elevation, design 03 §3.3).
	ConfirmDataCollection bool `json:"confirm_data_collection"`
	// ConfirmScoreDomainChange guards changing the effective
	// metadata.score_domain of a rerank-capable backend — the change
	// reinterprets every future ranking this backend produces and cuts
	// the comparability of the access-log score trail at the switch.
	ConfirmScoreDomainChange bool `json:"confirm_score_domain_change"`
	// ConfirmPlaintextCredential guards storing a plain http:// base_url
	// whose api_key_ref holds a ctx model key (B24/K-04-6, F-W5): every call
	// would carry the key unencrypted (backends_plaintext.go).
	ConfirmPlaintextCredential bool    `json:"confirm_plaintext_credential"`
	Locality                   *string `json:"locality"`
	// Scope is the tenant dimension (062, Modell C). HONORED ONLY for a
	// server-admin on create (free choice, defaults to _global); a tenant-admin
	// always has it forced to ar.HomeScope, and update ignores it entirely
	// (scope is immutable through the patch path) — see backendCreateScope.
	Scope        *string           `json:"scope"`
	Roles        []string          `json:"roles"`
	ModelMap     json.RawMessage   `json:"model_map"`
	Timeouts     map[string]int    `json:"timeouts"`
	NumCtx       *int              `json:"num_ctx"`
	Priority     *int              `json:"priority"`
	Enabled      *bool             `json:"enabled"`
	ExtraHeaders map[string]string `json:"extra_headers"`
	ExtraBody    map[string]any    `json:"extra_body"`
	Limits       map[string]any    `json:"limits"`
	Metadata     map[string]any    `json:"metadata"`
	// DisableProfiles is the disable-profile membership of this backend by profile
	// NAME (092, U01-W4, design §4.3/§5.2). It is NOT a Backend column — the
	// handler resolves the names to ids and syncs the join rows in the same Tx as
	// the backend write; hence it lives outside applySpec. Patch semantics via the
	// raw key set: an ABSENT key = no change; a PRESENT key (incl. [] or null) =
	// replace the full membership set ([] ⇒ remove all).
	DisableProfiles []string `json:"disable_profiles"`
	Probe           string   `json:"probe"` // backend-test only
}

// applySpec overlays the present payload fields onto b. keys is the raw
// field-presence set (patch semantics for maps/slices whose zero value is
// meaningful: an explicit empty roles list clears roles, an absent key
// keeps them).
func applySpec(b *backends.Backend, spec *backendSpec, keys map[string]json.RawMessage) error {
	if spec.Name != nil {
		b.Name = *spec.Name
	}
	if spec.BaseURL != nil {
		b.Host = *spec.BaseURL
	}
	if spec.Protocol != nil {
		b.Protocol = backends.Protocol(*spec.Protocol)
	}
	if spec.ProviderClass != nil {
		b.ProviderClass = *spec.ProviderClass
	}
	if spec.APIKeyRef != nil {
		b.APIKeyRef = *spec.APIKeyRef
	}
	if spec.Trust != nil {
		b.Trust = backends.Trust(*spec.Trust)
	}
	if spec.Locality != nil {
		b.Locality = *spec.Locality
	}
	if _, ok := keys["roles"]; ok {
		b.Roles = spec.Roles
	}
	if _, ok := keys["model_map"]; ok {
		mm, err := backends.ParseModelMap(spec.ModelMap)
		if err != nil {
			return fmt.Errorf("model_map: %w", err)
		}
		b.ModelMap = mm
	}
	if _, ok := keys["timeouts"]; ok {
		b.Timeouts = spec.Timeouts
	}
	if spec.NumCtx != nil {
		if err := int4Field("num_ctx", *spec.NumCtx); err != nil {
			return err
		}
		b.NumCtx = *spec.NumCtx
	}
	if spec.Priority != nil {
		if err := int4Field("priority", *spec.Priority); err != nil {
			return err
		}
		b.Priority = *spec.Priority
	}
	if spec.Enabled != nil {
		b.Enabled = *spec.Enabled
	}
	if _, ok := keys["extra_headers"]; ok {
		b.ExtraHeaders = spec.ExtraHeaders
	}
	if _, ok := keys["extra_body"]; ok {
		b.ExtraBody = spec.ExtraBody
	}
	if _, ok := keys["limits"]; ok {
		b.Limits = spec.Limits
	}
	if _, ok := keys["metadata"]; ok {
		b.Metadata = spec.Metadata
	}
	return nil
}

func parseBackendSpec(data json.RawMessage) (*backendSpec, map[string]json.RawMessage, error) {
	if len(data) == 0 {
		return nil, nil, fmt.Errorf("data payload required")
	}
	var spec backendSpec
	if err := json.Unmarshal(data, &spec); err != nil {
		return nil, nil, fmt.Errorf("unparseable data payload")
	}
	var keys map[string]json.RawMessage
	if err := json.Unmarshal(data, &keys); err != nil {
		return nil, nil, fmt.Errorf("unparseable data payload")
	}
	return &spec, keys, nil
}

// backendView renders one pool row for list/create/update responses.
// api_key_ref is the secret NAME (harmless); resolved values never leave
// the in-memory snapshot. extra_headers values are denylist-validated
// non-credentials and admin-only here.
func backendView(b *backends.Backend) map[string]any {
	return map[string]any{
		"id": b.ID, "name": b.Name, "base_url": b.Host,
		"protocol": string(b.Protocol), "provider_class": b.ProviderClass,
		"api_key_ref": b.APIKeyRef, "trust": string(b.Trust),
		"locality": b.Locality, "scope": b.Scope, "roles": b.Roles,
		"model_map": b.ModelMap, "timeouts": b.Timeouts, "num_ctx": b.NumCtx,
		"priority": b.Priority, "enabled": b.Enabled,
		"extra_headers": b.ExtraHeaders, "extra_body": b.ExtraBody,
		"limits": b.Limits, "metadata": b.Metadata,
	}
}

// backendCreateScope resolves the tenant scope a new backend row gets, enforcing
// the two-tier rule (MT T37, 04-W5 §4.6): a tenant-admin's backend is ALWAYS
// pinned to its own tenant (ar.HomeScope — the payload scope is ignored, exactly
// like the /api/store write-scope guard); only a server-admin may choose a scope
// freely (e.g. provision a tenant-private backend FOR a tenant, or a shared
// _global one), defaulting to _global when none is given. Empty/whitespace from a
// server-admin normalizes to _global so a write never lands a blank scope.
func backendCreateScope(ar *auth.AuthResult, specScope *string) string {
	if !ar.IsServerAdmin() {
		return ar.HomeScope // tenant-admin: forced to own tenant, never caller-chosen
	}
	if specScope != nil && *specScope != "" {
		return *specScope
	}
	return backends.GlobalScope
}

// backendWriteScopes is the permitted-tenant set passed to the store gate for
// update/delete (MT T37, 04-W5 §4.6/§5.5): nil for a server-admin (authority
// over every tenant — no scope predicate) and []string{ar.HomeScope} for a
// tenant-admin (only its own rows). The same set drives the in-handler pre-check
// so a foreign id never reaches the validation path.
func backendWriteScopes(ar *auth.AuthResult) []string {
	if ar.IsServerAdmin() {
		return nil
	}
	return []string{ar.HomeScope}
}

// backendVisibleToCaller reports whether this admin caller may SEE a backend in
// the given scope (MT T37, 04-W5): a server-admin sees every row; a tenant-admin
// sees _global ∪ its own tenant, via the exact Chain egress predicate. Drives
// the backend-list filter (read visibility — a shared _global backend is visible
// to every tenant-admin, just not mutable by one).
func backendVisibleToCaller(ar *auth.AuthResult, scope string) bool {
	return ar.IsServerAdmin() || backends.VisibleTo(scope, ar.HomeScope)
}

// backendWritableByCaller reports whether this admin caller may MUTATE a backend
// in the given scope (MT T37, 04-W5 §4.6) — strictly narrower than visibility: a
// tenant-admin owns ONLY its own tenant's rows (not _global, which it can see but
// not change; not a foreign tenant's). It mirrors backendWriteScopes exactly
// (nil ⇒ server-admin ⇒ all; else only ar.HomeScope), so the update/delete
// pre-check answers 404 on the same set the store gate rejects — no 422-vs-404
// oracle, and the store gate stays the fail-closed backstop.
func backendWritableByCaller(ar *auth.AuthResult, scope string) bool {
	return ar.IsServerAdmin() || scope == ar.HomeScope
}

// profileAcceptsBackend reports whether a backend of backendScope may be a member
// of a disable-profile of profileScope (092, U01-W4, §5.2 membership direction).
// A _global profile accepts a backend of ANY scope — this is the deliberate
// self-disable exception: a tenant-admin may hang its OWN backend on a _global
// profile (no cross-tenant effect, no privilege gain), so the toggle takes its
// backend out too. A scoped (tenant) profile accepts only its own scope's
// backends. This is the COUNTERPART to (and intentionally asymmetric with)
// resolveMembers' backendScopeMatches on the profile-edit path: there a _global
// profile takes only _global backends; here a tenant-admin self-selects from the
// backend side. The net invariant stays coherent — a scoped profile still only
// ever contains its own backends; only _global profiles gain tenant self-members.
func profileAcceptsBackend(profileScope, backendScope string) bool {
	return profileScope == backends.GlobalScope || profileScope == backendScope
}

// resolveDisableProfiles turns disable-profile NAMES into their ids for a backend
// of backendScope (092, U01-W4, §4.3/§5.2). The candidate set is every profile
// (a) VISIBLE to the caller (backendVisibleToCaller — server-admin: all;
// tenant-admin: _global ∪ own; a foreign tenant's profile is invisible ⇒ 422)
// AND (b) that a backend of this scope may legally join (profileAcceptsBackend).
// On a name collision across scopes the own-scope profile wins over a _global one
// (deterministic). An unknown/invisible/unacceptable name ⇒ 422 with the name.
func (h *ManageHandler) resolveDisableProfiles(ar *auth.AuthResult, backendScope string, names []string) ([]string, *errResponse) {
	if len(names) == 0 {
		return nil, nil
	}
	byName := make(map[string]backends.Profile)
	for _, p := range h.backendPool.Profiles() {
		if !backendVisibleToCaller(ar, p.Scope) || !profileAcceptsBackend(p.Scope, backendScope) {
			continue
		}
		if cur, ok := byName[p.Name]; ok && cur.Scope == backendScope {
			continue // keep the own-scope match; do not let a _global namesake overwrite it
		}
		byName[p.Name] = p
	}
	ids := make([]string, 0, len(names))
	for _, n := range names {
		p, ok := byName[n]
		if !ok {
			return nil, &errResponse{code: http.StatusUnprocessableEntity,
				msg: "disable profile " + n + " is unknown or not attachable for a backend in scope " + backendScope}
		}
		ids = append(ids, p.ID)
	}
	return ids, nil
}

// planDisableProfileSync decides whether the membership sync runs and to which
// ids (092, U01-W4). shouldSync=false when the disable_profiles key is ABSENT
// (nil = no change); a PRESENT key (incl. [] / null) yields shouldSync=true with
// the resolved ids (empty ⇒ the sync removes every membership). backendScope is
// the OWNER scope of the row being written (create: the assigned scope; update:
// the immutable prev scope).
func (h *ManageHandler) planDisableProfileSync(ar *auth.AuthResult, backendScope string, spec *backendSpec, keys map[string]json.RawMessage) ([]string, bool, *errResponse) {
	if _, ok := keys["disable_profiles"]; !ok {
		return nil, false, nil
	}
	ids, errResp := h.resolveDisableProfiles(ar, backendScope, spec.DisableProfiles)
	if errResp != nil {
		return nil, false, errResp
	}
	return ids, true, nil
}

// attachDisableProfiles adds the membership names (full, incl. inactive profiles)
// to a rendered backend view (092, U01-W4). Distinct from disabled_by_profiles
// (W2, the ACTIVE profiles currently taking it out of the chain — a status field):
// disable_profiles is the config-time membership the W6 checkbox dialog reflects.
// Omitted when empty (mirrors disabled_by_profiles' omit-when-empty rendering).
func (h *ManageHandler) attachDisableProfiles(v map[string]any, backendID string) {
	if names := h.backendPool.MemberOf()[backendID]; len(names) > 0 {
		v["disable_profiles"] = names
	}
}

// embedEquivalenceClaimed reports whether a row carries the vector-space
// equivalence proof flag (metadata.embed_equivalence_verified=true).
func embedEquivalenceClaimed(b *backends.Backend) bool {
	if b == nil || b.Metadata == nil {
		return false
	}
	v, _ := b.Metadata["embed_equivalence_verified"].(bool)
	return v
}

// checkEmbedEquivalenceClaim keeps the equivalence proof a SERVER-ADMIN
// statement. The flag lifts the external-embed 422 (validate.go) and is meant
// to be minted by the server's own cosine probe (backend-test
// probe:"embed-equivalence", tierServerAdmin); a tenant-admin could set it by
// hand in the metadata payload and run an embed backend of its own choosing
// (GHSA 2026-10-31 §8). A non-server-admin may not introduce the flag — on
// update it may only keep what the row already carried (prev nil on create),
// and only while the proven identity stays: the probe measured ONE host,
// wire protocol and embed model, so changing any of them while keeping the
// flag would carry a stale proof onto a different vector space. The embed
// roles belong to that identity too (§F-§8): adding dream-embed to a flagged
// row, or pointing its dream-embed role at another model through model_map,
// would put a vector space nobody measured into the background embeds under
// the old proof (sameEmbedIdentity).
// Returns false after writing the 422.
func checkEmbedEquivalenceClaim(w http.ResponseWriter, ar *auth.AuthResult, prev, next *backends.Backend) bool {
	if ar.IsServerAdmin() || !embedEquivalenceClaimed(next) {
		return true
	}
	if embedEquivalenceClaimed(prev) {
		if prev.Host == next.Host && prev.Protocol == next.Protocol && sameEmbedIdentity(prev, next) {
			return true
		}
		writeBackendValidation(w, []backends.FieldError{{Field: "metadata",
			Message: "embed_equivalence_verified was proven for this row's previous base_url, protocol, embed roles and embed models — drop the flag when changing them; a server-admin re-runs the equivalence probe"}})
		return false
	}
	writeBackendValidation(w, []backends.FieldError{{Field: "metadata",
		Message: "embed_equivalence_verified is set by the server's equivalence probe (backend-test, server-admin) — it cannot be claimed in the payload"}})
	return false
}

// checkBackendSecretRef is the write-time half of the pool's scope-bound secret
// resolution (GHSA 2026-10-31 §1). An api_key_ref must name a sealed secret in
// a scope the ROW resolves at reload (store.BackendSecretScopes: the row's own
// scope, plus _global only behind the tenant's allow_shared_secrets opt-in and
// only for the origin of a _global row carrying the same ref). Without it a
// tenant-admin could write a row with a base_url it controls and the NAME of an
// operator secret, and the reload would hand the operator's provider key to
// that host; the host binding (§B) keeps that true for an opted-in tenant too.
// host is the row's base_url as it will be stored. A ref that resolves in none
// of the row's scopes is a 422 field error at write time (visible), never a
// keyless backend later (silent). The message is identical for "unknown",
// "foreign" and "operator key, other host" so a tenant cannot probe _global
// secret names through it (§5.5). Empty ref = keyless row, no check.
// A server-managed name (store.ServerManagedSecretName: a project's forge
// token or webhook key, an OAuth client secret) is refused before the
// existence check, whether it exists or not: the pool never resolves one
// (store.ResolveRefSecret), and a key whose home scope is a project's scope
// would otherwise put the project's forge token on a row whose base_url it
// chose. Like every whole-row gate it refuses an update of a row written
// before the rule that keeps the reference; the brake and api_key_ref:""
// pass. Returns false after writing the response.
func (h *ManageHandler) checkBackendSecretRef(w http.ResponseWriter, r *http.Request, ref, rowScope, host string) bool {
	if strings.TrimSpace(ref) == "" {
		return true
	}
	if !store.ValidSecretName(ref) {
		writeBackendValidation(w, []backends.FieldError{{Field: "api_key_ref",
			Message: "takes a secret NAME (lowercase [a-z0-9._-], max 128 chars), never the secret value — create the secret first"}})
		return false
	}
	if store.ServerManagedSecretName(ref) {
		writeBackendValidation(w, []backends.FieldError{{Field: "api_key_ref", Message: serverManagedRefMessage}})
		return false
	}
	scopes, err := store.BackendSecretScopes(r.Context(), h.pool, rowScope, ref, host)
	if err != nil {
		internalError(w, r.Context(), "backends: shared-secrets opt-in check failed", err)
		return false
	}
	for _, scope := range scopes {
		exists, err := store.SecretExists(r.Context(), h.pool, ref, scope)
		if err != nil {
			internalError(w, r.Context(), "backends: secret existence check failed", err)
			return false
		}
		if exists {
			return true
		}
	}
	writeBackendValidation(w, []backends.FieldError{{Field: "api_key_ref",
		Message: "references a secret that does not exist in this backend's scope — create the secret first (a tenant backend resolves its own tenant's secrets; _global only with tenant.allow_shared_secrets, and only on the base_url origin of a _global backend using that secret)"}})
	return false
}

// serverManagedSpaces names the server-managed name spaces in refusal texts.
const serverManagedSpaces = store.ForgeTokenSecretPrefix + "*, " + store.WebhookSecretPrefix + "*, " + store.OAuthProviderSecretPrefix + "*"

// serverManagedRefMessage refuses a reference (api_key_ref, settings
// secret_ref) to a server-managed name.
const serverManagedRefMessage = "names a server-managed secret (" + serverManagedSpaces +
	") — ctx reads those itself and resolves none of them for a reference; seal a secret of your own under another name"

func writeBackendValidation(w http.ResponseWriter, errs []backends.FieldError) {
	writeJSON(w, http.StatusUnprocessableEntity, map[string]any{
		"success": false, "error": "validation failed", "fields": errs,
	})
}

// writeBackendTxFailure answers the two failures the transaction bracket owns
// with the wording the backend surface has always used: a failed BeginTx is
// "transaction begin failed", a failed Commit is "commit failed" — both a 500
// carrying only that text, never the driver's own (§2.9: no wire detail).
// The failure goes into action's line (adminWriteFailed, issue #483): a
// failed BeginTx wrote nothing; the bracket's commit carries no label
// (answeredTx), so a failed Commit is statementOutcome's.
func writeBackendTxFailure(w http.ResponseWriter, r *http.Request, action, stage string, err error) {
	msg, outcome := "commit failed", statementOutcome(err)
	if stage == "begin" {
		msg, outcome = "transaction begin failed", writeRolledBack
	}
	adminWriteFailed(r, "manage: "+action+" failed", err, outcome)
	writeJSON(w, http.StatusInternalServerError, map[string]any{"success": false, "error": msg})
}

// writeBackendStoreError answers a store error inside a backend write's
// transaction with the 422 and the error's text the backend surface has
// always answered; unless it is the caller's taken name, the failure goes
// into action's line — the transaction rolls back (issue #483). The store
// errors carry their statement's PostgreSQL error, whose text leaves out the
// DETAIL (a failing row would name every column), and no value of the
// request but that name.
//
// A value the database cannot store (callerDataError: a scope longer than
// its column — nulField and int4Field refuse the rest before) is the
// caller's refusal as well and writes no line (issue #505).
func writeBackendStoreError(w http.ResponseWriter, r *http.Request, action string, err error) {
	if rej := requestKeyGoneReject(err); rej != nil {
		writeJSONReject(w, rej) // the key was deleted while the request ran (issue #555)
		return
	}
	if !errors.Is(err, store.ErrBackendNameExists) && callerDataError(err) == nil {
		adminWriteFailed(r, "manage: "+action+" failed", err, writeRolledBack)
	}
	writeJSON(w, http.StatusUnprocessableEntity, map[string]any{"success": false, "error": err.Error()})
}

// int4Field refuses a value of an INTEGER column outside its range (issue
// #505): pgx would refuse to encode it at the store, a failure the backend
// surface answered 422 with an ERROR line — the caller's number all the same.
func int4Field(name string, v int) error {
	if v < math.MinInt32 || v > math.MaxInt32 {
		return fmt.Errorf("%s %d is out of range (%d to %d)", name, v, math.MinInt32, math.MaxInt32)
	}
	return nil
}

// nulFieldMessage is the field error of a value with a NUL character.
const nulFieldMessage = "carries a NUL character (U+0000), which the database stores neither in text nor in JSON"

// nulField returns the first field (in key order) of a backend write's data
// whose value — or a key or string anywhere inside it — carries a NUL
// character, "" when none does (issue #505). The database refuses such a
// value (22021 in text, 22P05 in JSON); refused here, the caller gets a 422
// naming the field and the server writes no line.
func nulField(keys map[string]json.RawMessage) string {
	for _, k := range slices.Sorted(maps.Keys(keys)) {
		var v any
		if strings.ContainsRune(k, 0) || (json.Unmarshal(keys[k], &v) == nil && carriesNUL(v)) {
			return k
		}
	}
	return ""
}

// carriesNUL reports whether a decoded JSON value holds a NUL character in a
// string or an object key, at any depth.
func carriesNUL(v any) bool {
	switch x := v.(type) {
	case string:
		return strings.ContainsRune(x, 0)
	case []any:
		return slices.ContainsFunc(x, carriesNUL)
	case map[string]any:
		for k, e := range x {
			if strings.ContainsRune(k, 0) || carriesNUL(e) {
				return true
			}
		}
	}
	return false
}

// reloadAfterMutation is the synchronous half of the snapshot propagation.
// The mutation is committed — a reload failure must not turn it into a
// client error; the NOTIFY path retries momentarily. The reload runs on a
// follow-up context (issue #453): a client that leaves no longer cuts it, and
// followUpTimeout ends one that hangs inside the shutdown's drain.
func (h *ManageHandler) reloadAfterMutation(ctx context.Context, action string) {
	ctx, cancel := followUpContext(ctx)
	defer cancel()
	_ = h.reloadBackendPool(ctx, action)
}

// reloadBackendPool is reloadAfterMutation on a context the caller already
// detached and bounded — for a route with more than one reload after its
// commit (the eject/gaming toggle, whose answer the failure decides). It logs
// a failure and returns it.
func (h *ManageHandler) reloadBackendPool(ctx context.Context, action string) error {
	err := h.backendPool.Reload(ctx)
	if err != nil {
		logRequestError(ctx, "backends: post-mutation reload failed — NOTIFY path will converge",
			"action", action, "error", err)
	}
	return err
}

func (h *ManageHandler) poolBackendByID(id string) *backends.Backend {
	for _, b := range h.backendPool.Snapshot() {
		if b.ID == id {
			return &b
		}
	}
	return nil
}

func (h *ManageHandler) handleBackendCreate(w http.ResponseWriter, r *http.Request, ar *auth.AuthResult, req manageRequest) {
	ctx := r.Context()
	spec, keys, err := parseBackendSpec(req.Data)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "error": err.Error()})
		return
	}
	if f := nulField(keys); f != "" {
		writeBackendValidation(w, []backends.FieldError{{Field: f, Message: nulFieldMessage}})
		return
	}

	// DDL defaults, fail-closed: trust starts at public (new backends are
	// explicitly promoted), locality derives from the URL when absent.
	b := &backends.Backend{
		Protocol:      backends.ProtocolOpenAI,
		ProviderClass: backends.ProviderGeneric,
		Trust:         backends.TrustPublic,
		Enabled:       true,
	}
	if err := applySpec(b, spec, keys); err != nil {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]any{"success": false, "error": err.Error()})
		return
	}
	if b.Locality == "" && b.Host != "" {
		if derived, derr := backends.DeriveLocality(b.Host); derr == nil {
			b.Locality = derived
		}
	}

	// Tenant scope is server-assigned, never caller-chosen for a tenant-admin
	// (forced to ar.HomeScope); only a server-admin picks it (T37, §4.6). Set
	// before validation/insert so the persisted row carries the right owner.
	b.Scope = backendCreateScope(ar, spec.Scope)

	// Trust elevation needs the confirm flag ON CREATE TOO: without it the
	// update-confirm would be trivially bypassed via direct create or
	// delete+create — and create with trust=full-trust + external base_url
	// is exactly the most dangerous single mutation (decision E7/§7).
	if b.Trust != backends.TrustPublic && !spec.ConfirmTrustElevation {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"success": false,
			"error":   fmt.Sprintf("creating a backend with trust %q requires confirm_trust_elevation:true — trust decides which content may flow here", b.Trust),
		})
		return
	}
	// Non-auto score_domain needs the confirm ON CREATE TOO — otherwise the
	// update-confirm is trivially bypassed via delete+create (same doctrine
	// as the trust confirm above). OffersRole: a row offering a reranker only
	// pinned ("pin/rerank") answers pinned rerank requests in its domain.
	if b.OffersRole(backends.RoleRerank) && b.ScoreDomain() != backends.ScoreDomainAuto && !spec.ConfirmScoreDomainChange {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"success": false,
			"error": fmt.Sprintf("creating a rerank-capable backend with score_domain %q requires confirm_score_domain_change:true — %s",
				b.ScoreDomain(), scoreDomainChainOfChange),
		})
		return
	}
	// Same bypass logic as the trust confirm: without the create-side check
	// the update-confirm would fall to a direct create.
	if dataCollectionEscapeOn(b) && !spec.ConfirmDataCollection {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"success": false,
			"error":   "metadata.allow_data_collection:true lifts the forced zdr/data_collection=deny of this openrouter backend — requires confirm_data_collection:true",
		})
		return
	}

	warnings, ok := h.gateBackendCreate(w, r, ar, b, spec.ConfirmPlaintextCredential)
	if !ok {
		return
	}

	// disable_profiles: resolve names → ids against the caller's visible+acceptable
	// profile set (§5.2) BEFORE opening the tx, so an unknown name is a 422 without
	// a half-written row.
	profileIDs, syncProfiles, perr := h.planDisableProfileSync(ar, b.Scope, spec, keys)
	if perr != nil {
		perr.write(w)
		return
	}

	if backendWriteBeforeTxHook != nil {
		backendWriteBeforeTxHook()
	}
	by := actorID(r)
	var id string
	if !answeredTx(ctx, h.pool, func(stage string, err error) { writeBackendTxFailure(w, r, "backend-create", stage, err) }, func(tx pgx.Tx) bool {
		if errs, err := embedSpaceRefusals(ctx, tx, b); !writeEmbedSpace(w, errs, err) {
			return false
		}
		var err error
		id, err = store.CreateBackend(ctx, tx, b, by)
		if err != nil {
			writeBackendStoreError(w, r, "backend-create", err)
			return false
		}
		// Join-sync in the SAME tx as the backend insert (per-backend atomic).
		if syncProfiles {
			if err := store.SyncBackendDisableProfiles(ctx, tx, id, profileIDs, by); err != nil {
				writeBackendStoreError(w, r, "backend-create", err)
				return false
			}
		}
		return true
	}) {
		return
	}
	b.ID = id
	h.reloadAfterMutation(ctx, "backend-create")

	v := backendView(b)
	v["capabilities"] = h.backendPool.Capabilities(b.ID)
	h.attachDisableProfiles(v, b.ID)
	resp := map[string]any{"success": true, "backend": v}
	if len(warnings) > 0 {
		resp["warnings"] = warnings
	}
	writeJSON(w, http.StatusOK, resp)
}

// backendWriteBeforeTxHook runs between the gates of backend-create and its
// transaction — a test seam for a cutover in that window (PR #638 review);
// nil in production.
var backendWriteBeforeTxHook func()

// isBrakeOnly reports whether an update payload is exactly {"enabled": false}
// — the instant brake (§F-ops). It changes neither target nor key nor any
// embed identity; it only takes the row out of every chain, which shrinks
// what the row can reach. The whole-row gates (gateBackendUpdate) re-judge the
// entire row, so a row written before a gate existed (a tenant row naming a
// _global secret without the opt-in or off the operator's origin, a tenant row
// on a private base_url) answered 422 to its own brake, for a server-admin
// too; the only ways out were api_key_ref:"" in the same payload or a delete.
// Any other key in the payload — even a harmless one next to enabled:false —
// and enabled:true take the fully gated path.
func isBrakeOnly(spec *backendSpec, keys map[string]json.RawMessage) bool {
	return len(keys) == 1 && spec.Enabled != nil && !*spec.Enabled
}

// gateBackendCreate runs the whole-row gates of backend-create on b:
// ValidateBackend, the embed-equivalence claim, the api_key_ref gate, the
// plaintext model-key confirm (B24; confirmed = confirm_plaintext_credential)
// and the embed space check (checkEmbedSpace), and names a chat row without a
// window (windowlessSynthesisWarning). Returns the warnings, or false after
// writing the 422/400.
func (h *ManageHandler) gateBackendCreate(w http.ResponseWriter, r *http.Request, ar *auth.AuthResult, b *backends.Backend, confirmed bool) ([]string, bool) {
	warnings, fieldErrs := backends.ValidateBackend(b)
	if len(fieldErrs) > 0 {
		writeBackendValidation(w, fieldErrs)
		return nil, false
	}
	if !checkEmbedEquivalenceClaim(w, ar, nil, b) {
		return nil, false
	}
	if !h.checkBackendSecretRef(w, r, b.APIKeyRef, b.Scope, b.Host) {
		return nil, false
	}
	for _, check := range []func() (string, bool){
		func() (string, bool) { return h.checkPlaintextModelKey(w, r, b, b.Scope, true, confirmed) },
		func() (string, bool) { return h.checkEmbedSpace(w, r, b) },
		// A row that cannot answer a question is named, not created silently (#701).
		func() (string, bool) { return h.windowlessSynthesisWarning(r.Context(), b), true },
	} {
		warn, ok := check()
		if !ok {
			return nil, false
		}
		if warn != "" {
			warnings = append(warnings, warn)
		}
	}
	return warnings, true
}

// gateBackendUpdate runs the whole-row gates of backend-update on next:
// ValidateBackend, the embed-equivalence claim, the api_key_ref gate, the
// plaintext model-key confirm (B24; confirmed = confirm_plaintext_credential)
// and the embed space check (checkEmbedSpace), and names a chat row without a
// window (windowlessSynthesisWarning).
// Returns the warnings, or false after writing the 422/400.
func (h *ManageHandler) gateBackendUpdate(w http.ResponseWriter, r *http.Request, ar *auth.AuthResult, prev, next *backends.Backend, confirmed bool) ([]string, bool) {
	warnings, fieldErrs := backends.ValidateBackend(next)
	if len(fieldErrs) > 0 {
		writeBackendValidation(w, fieldErrs)
		return nil, false
	}
	if !checkEmbedEquivalenceClaim(w, ar, prev, next) {
		return nil, false
	}
	// Scope is immutable through update, so the ref resolves in prev.Scope;
	// the host is the one the row will carry after this write (next.Host), so
	// re-hosting a row away from the operator's provider drops the fallback.
	if !h.checkBackendSecretRef(w, r, next.APIKeyRef, prev.Scope, next.Host) {
		return nil, false
	}
	// B24 arms when the write moves the key to another target or puts
	// another credential on it; scope is immutable through update.
	armed := next.Host != prev.Host || next.APIKeyRef != prev.APIKeyRef
	warn, ok := h.checkPlaintextModelKey(w, r, next, prev.Scope, armed, confirmed)
	if !ok {
		return nil, false
	}
	if warn != "" {
		warnings = append(warnings, warn)
	}
	if warn, ok = h.checkEmbedSpace(w, r, next); !ok {
		return nil, false
	}
	if warn != "" {
		warnings = append(warnings, warn)
	}
	if warn = h.windowlessSynthesisWarning(r.Context(), next); warn != "" {
		warnings = append(warnings, warn)
	}
	return warnings, true
}

func (h *ManageHandler) handleBackendUpdate(w http.ResponseWriter, r *http.Request, ar *auth.AuthResult, req manageRequest) {
	ctx := r.Context()
	if req.ID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "error": "id required"})
		return
	}
	prev := h.poolBackendByID(req.ID)
	if prev == nil || !backendWritableByCaller(ar, prev.Scope) {
		// A foreign or _global row is "not found" to a tenant-admin — identical
		// body to a truly missing id (no existence oracle, mirrors chat.go:402-
		// 404), and the validation path never runs on a row it cannot touch.
		writeJSON(w, http.StatusNotFound, map[string]any{"success": false, "error": "backend not found"})
		return
	}
	spec, keys, err := parseBackendSpec(req.Data)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "error": err.Error()})
		return
	}
	if f := nulField(keys); f != "" {
		writeBackendValidation(w, []backends.FieldError{{Field: f, Message: nulFieldMessage}})
		return
	}

	next := *prev
	next.APIKey = "" // never round-trip the resolved key through a write
	if err := applySpec(&next, spec, keys); err != nil {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]any{"success": false, "error": err.Error()})
		return
	}

	// Trust ELEVATION (toward full-trust = more content may flow) needs the
	// confirm flag — the opsec immutability edge in miniature; lowering is
	// free (design §3.4).
	if trustRankRose(prev.Trust, next.Trust) && !spec.ConfirmTrustElevation {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"success": false,
			"error":   fmt.Sprintf("raising trust from %q to %q requires confirm_trust_elevation:true — trust decides which content may flow here", prev.Trust, next.Trust),
		})
		return
	}
	// Confirm only when the escape ARMS (off → on) — re-saving a backend
	// that already carries it stays friction-free, mirroring trustRankRose.
	if dataCollectionEscapeOn(&next) && !dataCollectionEscapeOn(prev) && !spec.ConfirmDataCollection {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"success": false,
			"error":   "metadata.allow_data_collection:true lifts the forced zdr/data_collection=deny of this openrouter backend — requires confirm_data_collection:true",
		})
		return
	}
	// Changing the EFFECTIVE score domain of a rerank-capable backend
	// reinterprets every future ranking it produces. The confirm reply
	// carries the full chain of change so the operator decides informed.
	if scoreDomainChanged(prev, &next) && !spec.ConfirmScoreDomainChange {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"success": false,
			"error": fmt.Sprintf("changing score_domain %q → %q on a rerank-capable backend requires confirm_score_domain_change:true — %s",
				prev.ScoreDomain(), next.ScoreDomain(), scoreDomainChainOfChange),
		})
		return
	}

	// The instant brake skips the whole-row gates (isBrakeOnly); the trust,
	// data-collection and score-domain confirms above are no-ops for it
	// (nothing they compare changes).
	var warnings []string
	if !isBrakeOnly(spec, keys) {
		var ok bool
		if warnings, ok = h.gateBackendUpdate(w, r, ar, prev, &next, spec.ConfirmPlaintextCredential); !ok {
			return
		}
	}
	if scoreDomainChanged(prev, &next) {
		slog.Warn("backends: confirmed score_domain change",
			"backend", next.Name, "from", prev.ScoreDomain(), "to", next.ScoreDomain())
		warnings = append(warnings, fmt.Sprintf(
			"score_domain changed %s → %s (confirmed) — %s",
			prev.ScoreDomain(), next.ScoreDomain(), scoreDomainChainOfChange))
	}

	// disable_profiles rides on backend-update and inherits its write scope: the
	// row was already gated to the caller's own tenant above (backendWritableByCaller
	// + the store WHERE scope=ANY backstop), so a tenant-admin can only sync the
	// membership of a backend it owns. Scope is immutable through update, so the
	// candidate profiles resolve against prev.Scope (§5.2).
	profileIDs, syncProfiles, perr := h.planDisableProfileSync(ar, prev.Scope, spec, keys)
	if perr != nil {
		perr.write(w)
		return
	}

	by := actorID(r)
	if !answeredTx(ctx, h.pool, func(stage string, err error) { writeBackendTxFailure(w, r, "backend-update", stage, err) }, func(tx pgx.Tx) bool {
		// Store-layer scope gate (fail-closed backstop, §5.5): nil for a server-
		// admin, []string{ar.HomeScope} for a tenant-admin. A foreign row matches
		// zero rows atomically → found=false → 404 (no TOCTOU, no second call path).
		if errs, err := embedSpaceRefusals(ctx, tx, &next); !writeEmbedSpace(w, errs, err) {
			return false
		}
		found, err := store.UpdateBackend(ctx, tx, &next, by, backendWriteScopes(ar))
		if err != nil {
			writeBackendStoreError(w, r, "backend-update", err)
			return false
		}
		if !found {
			writeJSON(w, http.StatusNotFound, map[string]any{"success": false, "error": "backend not found"})
			return false
		}
		// Join-sync in the SAME tx as the backend update (per-backend atomic).
		if syncProfiles {
			if err := store.SyncBackendDisableProfiles(ctx, tx, next.ID, profileIDs, by); err != nil {
				writeBackendStoreError(w, r, "backend-update", err)
				return false
			}
		}
		return true
	}) {
		return
	}
	h.reloadAfterMutation(ctx, "backend-update")

	v := backendView(&next)
	v["capabilities"] = h.backendPool.Capabilities(next.ID)
	h.attachDisableProfiles(v, next.ID)
	resp := map[string]any{"success": true, "backend": v}
	if len(warnings) > 0 {
		resp["warnings"] = warnings
	}
	writeJSON(w, http.StatusOK, resp)
}

func (h *ManageHandler) handleBackendDelete(w http.ResponseWriter, r *http.Request, ar *auth.AuthResult, req manageRequest) {
	ctx := r.Context()
	if req.ID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "error": "id required"})
		return
	}
	// An id that is no uuid names no backend: the 404 of an unknown id,
	// before the database refuses the cast with the input in its error
	// (issue #483).
	if !uuidRe.MatchString(req.ID) {
		writeJSON(w, http.StatusNotFound, map[string]any{"success": false, "error": "backend not found"})
		return
	}
	by := actorID(r)
	var name string
	if !answeredTx(ctx, h.pool, func(stage string, err error) { writeBackendTxFailure(w, r, "backend-delete", stage, err) }, func(tx pgx.Tx) bool {
		// Store-layer scope gate (§4.6/§5.5): a tenant-admin deleting a foreign/
		// _global id matches zero rows → found=false → 404 (no oracle, no TOCTOU).
		deleted, found, err := store.DeleteBackend(ctx, tx, req.ID, by, backendWriteScopes(ar))
		if err != nil {
			adminWriteFailed(r, "manage: backend-delete failed", err, writeRolledBack)
			writeJSON(w, http.StatusInternalServerError, map[string]any{"success": false, "error": "delete failed"})
			return false
		}
		if !found {
			writeJSON(w, http.StatusNotFound, map[string]any{"success": false, "error": "backend not found"})
			return false
		}
		name = deleted
		return true
	}) {
		return
	}
	h.reloadAfterMutation(ctx, "backend-delete")
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "deleted": name})
}

func (h *ManageHandler) handleBackendList(w http.ResponseWriter, r *http.Request, ar *auth.AuthResult, _ manageRequest) {
	// Rows + live status merged (admin-gated). last_error is the sanitized
	// ErrClass — full URLs/provider bodies exist in slog only (§2.9).
	// Tenant-scoped (T37, §4.6): a server-admin sees every row; a tenant-admin
	// sees only _global ∪ its own — a foreign tenant-private backend is not even
	// disclosed as existing (egress topology, the read counterpart to Chain's
	// by-construction exclusion).
	snap := h.backendPool.Snapshot()
	status := h.backendPool.Status()
	statusByID := make(map[string]backends.BackendStatus, len(status))
	for _, s := range status {
		statusByID[s.ID] = s
	}
	list := make([]map[string]any, 0, len(snap))
	for i := range snap {
		if !backendVisibleToCaller(ar, snap[i].Scope) {
			continue
		}
		v := backendView(&snap[i])
		// The capability probe's answer for the row (FOLGE-Z Z1): vision
		// true|false|null (unknown), probed_at, source.
		v["capabilities"] = h.backendPool.Capabilities(snap[i].ID)
		// api_key_ref names a sealed secret. /api/secrets lists a tenant-admin
		// only its own scope's names, and the api_key_ref 422 answers unknown,
		// foreign and wrong-host alike so _global names cannot be probed (§5.5);
		// the list must not hand those names out on the _global rows a
		// tenant-admin can see (§B). Rows the caller may write keep the field —
		// the edit dialog round-trips it; the web table shows the others as
		// managed at server scope.
		writable := backendWritableByCaller(ar, snap[i].Scope)
		if !writable {
			delete(v, "api_key_ref")
		}
		// disable_profiles = full membership (incl. inactive profiles, U01-W4) so
		// the W6 checkbox dialog can pre-check every profile the backend belongs
		// to — distinct from disabled_by_profiles below (the ACTIVE subset).
		h.attachDisableProfiles(v, snap[i].ID)
		if s, ok := statusByID[snap[i].ID]; ok {
			if !writable {
				s = s.WithoutKeyState()
			}
			v["effective_state"] = s.EffectiveState
			v["cooldown_remaining_s"] = s.CooldownRemaining
			v["consecutive_fails"] = s.ConsecutiveFails
			// disabled_by_profiles rides the live-status merge (like
			// effective_state): the ACTIVE disable-profiles containing this
			// backend (092, U01-W2). Uniform for both admin tiers — a
			// tenant-admin sees it on the visible _global rows (U01-E2=a).
			if len(s.DisabledByProfiles) > 0 {
				v["disabled_by_profiles"] = s.DisabledByProfiles
			}
			if s.LastErrorClass != "" {
				v["last_error"] = s.LastErrorClass
			}
			if s.LastOK != "" {
				v["last_ok"] = s.LastOK
			}
			// Equal-priority balance (balance.md): who shares a role's load
			// with the row, and who keeps a fixed order beside it (another
			// model at the same priority). Same scope only.
			if len(s.SharesLoad) > 0 {
				v["shares_load"] = s.SharesLoad
			}
			if len(s.FixedOrder) > 0 {
				v["fixed_order"] = s.FixedOrder
			}
			// A row that proved to lead back to this instance is out of
			// every chain for this many more seconds (F-W11); a busy peer's
			// hint keeps it out of its group's choice (F-W10).
			if s.SelfLoopRemaining > 0 {
				v["self_loop_remaining_s"] = s.SelfLoopRemaining
			}
			if s.BusyRemaining > 0 {
				v["busy_remaining_s"] = s.BusyRemaining
			}
		}
		list = append(list, v)
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "backends": list})
}

// handleBackendTest probes one backend without settings effect: a
// reachability GET (llamacpp: /health; openrouter: /key with auth; generic:
// base_url), optionally a 1-token chat probe against the default model.
// openrouter-class backends additionally report credits and the default
// model's ZDR endpoint count (G29) — the count that predicts whether the
// forced zdr:true leaves a non-empty provider set.
func (h *ManageHandler) handleBackendTest(w http.ResponseWriter, r *http.Request, ar *auth.AuthResult, req manageRequest) {
	ctx := r.Context()
	// The embed-equivalence probe dispatches BEFORE the id gate: its candidate
	// may be an UNSAVED dialog spec (validation rejects persisting an external
	// embed backend unverified — test-before-create is the only viable order).
	if spec := equivSpecFromRequest(req.Data); spec.Probe == "embed-equivalence" {
		h.handleEmbedEquivalence(w, r, ar, req, spec)
		return
	} else if spec.Probe == probeWindow {
		// The window of a row or of an unsaved spec, before the seed writes
		// a chat row (backends_probe_models.go).
		h.handleWindowProbe(w, r, req, spec)
		return
	}
	if req.ID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "error": "id required"})
		return
	}
	b := h.poolBackendByID(req.ID)
	if b == nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"success": false, "error": "backend not found"})
		return
	}
	var spec backendSpec
	if len(req.Data) > 0 {
		_ = json.Unmarshal(req.Data, &spec)
	}

	checks := map[string]string{}
	start := time.Now()
	reachable := probeBackendURL(ctx, b, checks)
	latency := time.Since(start).Milliseconds()

	var models []modelCheck
	var window *windowReport
	switch {
	case reachable && spec.Probe == "chat":
		// The admin's principal derives from ctx inside Acquire (MW4,
		// design/03 §4.1.1) — ctx is the authenticated request context.
		probeChat(ctx, h.admitter, b, checks)
	case spec.Probe == probeModels && (reachable || baseURLAnswered(checks)):
		// One real request per model of the row, and its window (#701). A
		// base URL that answers with an HTTP error is a host that answers: a
		// vLLM server, or a llama.cpp server without its web UI, answers 404
		// at its root and serves /v1/chat/completions (#704 review). Only a
		// host that does not answer at all skips the requests, and a model
		// request that succeeds makes the row reachable.
		models, window = h.probeModelsOf(ctx, b, checks)
		reachable = reachable || slices.ContainsFunc(models, func(m modelCheck) bool { return m.Check == "ok" })
	}

	result := map[string]any{
		"success": true, "reachable": reachable,
		"latency_ms": latency, "checks": checks,
	}
	if spec.Probe == probeModels {
		result["models"] = models
		if window != nil {
			result["window"] = window
		}
	}
	if reachable && b.ProviderClass == backends.ProviderOpenRouter {
		if det := openRouterDetails(ctx, b); len(det) > 0 {
			result["openrouter"] = det
		}
	}
	writeJSON(w, http.StatusOK, result)
}

// openRouterDetails gathers the G29 detail checks: account credits from
// GET /v1/key (authenticated; limit_remaining is null on unlimited keys,
// usage is always present) and the ZDR endpoint count of the backend's
// default model from the public GET /v1/endpoints/zdr. A zero zdr_endpoints
// means the forced zdr:true will fail permanently with "no providers"
// (ClassNoProviders) — visible here BEFORE the first failover needs the
// backend. The /v1 segment matches the chat path's b.Host+"/v1/chat/..."
// convention: base_url is the API root WITHOUT the version segment
// (llama.cpp: host:port; OpenRouter: https://openrouter.ai/api).
func openRouterDetails(ctx context.Context, b *backends.Backend) map[string]any {
	details := map[string]any{}
	client := backendProbeClient(b)
	if body, ok := openRouterGET(ctx, client, b.Host+"/v1/key", b.APIKey); ok {
		var key struct {
			Data struct {
				LimitRemaining *float64 `json:"limit_remaining"`
				Usage          *float64 `json:"usage"`
			} `json:"data"`
		}
		if json.Unmarshal(body, &key) == nil {
			if key.Data.LimitRemaining != nil {
				details["credits_remaining"] = *key.Data.LimitRemaining
			}
			if key.Data.Usage != nil {
				details["usage_usd"] = *key.Data.Usage
			}
		}
	}
	model := sentChatModel(b, b.ModelFor(backends.RoleSynthesis).Model)
	if model == "" {
		return details
	}
	if body, ok := openRouterGET(ctx, client, b.Host+"/v1/endpoints/zdr", ""); ok {
		var zdr struct {
			Data []struct {
				ModelID string `json:"model_id"`
			} `json:"data"`
		}
		if json.Unmarshal(body, &zdr) == nil {
			n := 0
			for _, ep := range zdr.Data {
				if ep.ModelID == model {
					n++
				}
			}
			details["zdr_endpoints"] = n
		}
	}
	return details
}

// openRouterGET is one authenticated detail-check GET; non-200 or transport
// failure degrades to "field absent" — the reachability verdict was already
// made by probeBackendURL.
func openRouterGET(ctx context.Context, client *http.Client, url, apiKey string) ([]byte, bool) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, false
	}
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}
	resp, err := client.Do(req) //nolint:gosec // G704: admin-gated runtime data; reaching the configured backend is this action's function — tenant rows only through ssrfguard (backendProbeClient)
	if err != nil {
		return nil, false
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, false
	}
	// The full ZDR endpoint list is ~1 MB at 628 endpoints; cap generously.
	body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, false
	}
	return body, true
}

// dataCollectionEscapeOn mirrors llm.allowsDataCollection: only a literal
// bool true on an openrouter-class row arms the non-ZDR escape.
// scoreDomainChainOfChange is the operator-facing consequence chain of a
// score-domain switch, shipped in both the confirm-required error and the
// post-confirm warning. The corpus claim is inventory-backed (2026-08-02):
// dream, guard, digest and overview all persist without rerank — the only
// persisted rerank traces are the blended access-log scores and the
// scorefree llmlog telemetry row. Should a future pipeline persist
// rerank-derived artifacts, its reprocessing trigger belongs HERE.
const scoreDomainChainOfChange = "chain of change: (1) effective immediately (hot) — every future query ranking interprets this backend's scores under the new domain; (2) the context_access_log score trail was computed under the previous domain and is only comparable up to this switch; (3) no corpus reprocessing is required — no curation artifact (dream links, guard status, digest, overview) persists rerank-derived data"

// scoreDomainChanged reports whether the update flips the EFFECTIVE rerank
// score domain: raw metadata edits that resolve to the same domain (e.g.
// absent → explicit "auto") stay friction-free, mirroring trustRankRose.
// The role check covers both sides so dropping the rerank role in the same
// patch cannot smuggle the switch past the confirm; it counts a reranker
// offered only pinned ("pin/rerank", OffersRole) as rerank-capable — the
// gateway's pinned rerank answers read the same domain.
func scoreDomainChanged(prev, next *backends.Backend) bool {
	if !prev.OffersRole(backends.RoleRerank) && !next.OffersRole(backends.RoleRerank) {
		return false
	}
	return prev.ScoreDomain() != next.ScoreDomain()
}

func dataCollectionEscapeOn(b *backends.Backend) bool {
	if b.ProviderClass != backends.ProviderOpenRouter {
		return false
	}
	v, ok := b.Metadata["allow_data_collection"].(bool)
	return ok && v
}

// guardedProbeClient serves backend-test's own GETs against tenant rows.
var guardedProbeClient = httpx.GuardedPooledClient()

// openProbeClient serves them against _global rows: http.DefaultClient's
// transport, with the redirect rule of the row's chat wire — a hop only within
// the origin of the base_url (#459). The probe carries the row's key
// (x-api-key and extra_headers on an Anthropic row, a bearer token otherwise),
// which net/http alone copies to any redirect target. A redirect it does not
// follow is an answer of the host and reads as reachable, as it did for
// tenant rows: a generic row's probe GETs the bare base_url, and where that
// root points says nothing about the chat path. No host judged the key, so
// probeBackendURL names the redirect and leaves auth unverified.
var openProbeClient = &http.Client{CheckRedirect: httpx.SameOriginRedirect}

// backendProbeClient picks backend-test's client by the wire clients' rule
// (Backend.EgressGuarded, GHSA 2026-10-31 §3): a tenant row is probed only
// through the ssrfguard dialer — the test must not reach what the row's real
// calls cannot — while _global rows keep http.DefaultClient's transport.
func backendProbeClient(b *backends.Backend) *http.Client {
	if b.EgressGuarded() {
		return guardedProbeClient
	}
	return openProbeClient
}

func probeBackendURL(ctx context.Context, b *backends.Backend, checks map[string]string) bool {
	url := b.Host
	anthropic := b.Protocol == backends.ProtocolAnthropic
	switch {
	case anthropic:
		// The Messages API root answers nothing useful; /v1/models is the
		// cheapest keyed GET (same root convention: base_url + "/v1/...").
		// A bad key is a 401 here, reported as checks.auth below; the row
		// still counts as reachable, so a probe:"chat" goes on to the
		// 1-token chat, which 401s the same way — no tokens are billed.
		url += "/v1/models"
	case b.ProviderClass == backends.ProviderLlamaCpp:
		url += "/health"
	case b.ProviderClass == backends.ProviderOpenRouter:
		// /v1/key matches the chat path convention (base_url is the API root
		// without the version segment, b.Host+"/v1/...").
		url += "/v1/key"
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		checks["base_url"] = "error: invalid URL"
		return false
	}
	switch {
	case anthropic:
		// The wire's own header set: the row's extra_headers, then the
		// version pin and x-api-key on top (llm.SetAnthropicHeaders).
		llm.SetAnthropicHeaders(httpReq, b)
	case b.APIKey != "":
		httpReq.Header.Set("Authorization", "Bearer "+b.APIKey)
	}
	resp, err := backendProbeClient(b).Do(httpReq) //nolint:gosec // G704: admin-gated runtime data; reaching the row's URL is this action's function — tenant rows only through ssrfguard
	if err != nil {
		if httpx.IsBackendUnavailable(err) {
			checks["base_url"] = "error: unreachable"
		} else {
			checks["base_url"] = "error: request failed"
		}
		return false
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		checks["base_url"] = "ok"
		checks["auth"] = fmt.Sprintf("error: status %d", resp.StatusCode)
		return true
	}
	if resp.StatusCode >= 400 {
		checks["base_url"] = fmt.Sprintf(baseURLStatusError+"%d", resp.StatusCode)
		return false
	}
	checks["base_url"] = "ok"
	if resp.StatusCode >= 300 {
		// A redirect the client did not follow: the host answered, but no
		// host judged the key, and a call on this path meets the same
		// redirect — named here, and auth is not reported ok (#459).
		checks["redirect"] = fmt.Sprintf("status %d, not followed", resp.StatusCode)
		if b.APIKeyRef != "" {
			checks["auth"] = "unverified: redirect not followed"
		}
		return true
	}
	if b.APIKeyRef != "" {
		checks["auth"] = "ok"
	}
	return true
}

// baseURLStatusError prefixes checks["base_url"] when the base URL answered
// with an HTTP status probeBackendURL does not count as reachable (400 and
// above, but 401/403).
const baseURLStatusError = "error: status "

// baseURLAnswered reports whether probeBackendURL got such an answer: the
// host answers, at least on the path probed — probe "models" then still asks
// the model requests (handleBackendTest).
func baseURLAnswered(checks map[string]string) bool {
	return strings.HasPrefix(checks["base_url"], baseURLStatusError)
}

// probeChat runs the 1-token connectivity chat under a dispatch lease (MW3,
// design/01 §4.6 N8b): interactive — an admin waits synchronously; NumPredict
// 1 is negligible, but I-D1 knows no exception (every exception is a future
// unadmitted call site). The admin's principal derives from ctx inside
// Acquire (MW4, design/03 §4.1.1 — no principal parameter). Deliberately NO
// herald entry: 15 s, 1 token — no DB-/CPU-consideration the LLM-free arms
// would need signaled. The probe's usage stays unreported (the chatProbe
// seam returns no token counts) — it counts as one uncharged interactive
// release in the MW22 meter.
func probeChat(ctx context.Context, adm dispatch.Admitter, b *backends.Backend, checks map[string]string) {
	spec := b.ModelFor(backends.RoleChat)
	if spec.Model == "" {
		spec = b.ModelFor("default")
	}
	if spec.Model == "" {
		checks["chat"] = "error: no model in model_map"
		return
	}
	model := sentChatModel(b, spec.Model)
	checks["model_"+model] = chatCheck(ctx, adm, b, model)
}

// trustRankRose reports an elevation: the new trust admits MORE sensitive
// content than the old (the confirm-gated direction).
func trustRankRose(prev, next backends.Trust) bool {
	return next.Rank() > prev.Rank()
}

// probeChatTimeout is the 1-token connectivity probe's wire timeout; it
// doubles as the admission-anchored deadline hint of the probe's lease.
const probeChatTimeout = 15 * time.Second

// chatProbe is indirected for tests. llm.ProbeOptions keeps it a one-token
// call on every wire — on the anthropic wire without the thinking reserve,
// and with an empty max_tokens answer counted as reachable.
var chatProbe = func(ctx context.Context, b backends.Backend) (any, error) {
	return llm.Chat(ctx, b, "You are a connectivity probe.", "Reply with: ok",
		llm.ProbeOptions(), probeChatTimeout)
}

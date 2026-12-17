// Manage family type-* (WF T10, design/01 §5.4/§7-T10): first API exposure
// of the block-type registry. Reads (type-list/type-get) are tierOpen —
// every UI needs type metadata for badges — but HANDLER-scoped to
// '_global' ∪ the caller's own tenant namespace (K-T1: the gate admits, the
// handler scopes). Mutations are tierServerAdmin in tier 1 (only the
// '_global' namespace exists; the tenant-admin tier for tenant rows is wave
// T12) and deliberately carry NO second admin check here: the actionTier
// entry is the single gate, so the DB-less 403 probe stays a TRUE tier-gate
// probe (remove the entry ⇒ the probe reaches the store layer and fails red
// — the §5.4 fail-open trap made visible).
//
// Validation authority: blocktype.DecodePolicy — the SAME function the
// reload path uses (§3.3). No second validation path exists; a config this
// handler accepts is a config the registry can load.
package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"

	"github.com/GottZ/ctx/internal/auth"
	"github.com/GottZ/ctx/internal/blocktype"
	"github.com/GottZ/ctx/internal/store"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Row-column caps (design/01 §3.3 R1 — resource-exhaustion guard; the
// config-JSONB + array caps live in blocktype.DecodePolicy, these two are
// row columns outside the envelope).
const (
	maxTypeDisplayName = 200
	maxTypeDescription = 2000
)

// typeCreatePayload is the strict type-create shape (unknown keys ⇒ 400,
// §5.2 typo class: a misspelled field must never silently default).
type typeCreatePayload struct {
	Name        string          `json:"name"`
	Scope       string          `json:"scope,omitempty"`
	DisplayName string          `json:"display_name,omitempty"`
	Description string          `json:"description,omitempty"`
	IsDefault   bool            `json:"is_default,omitempty"`
	Config      json.RawMessage `json:"config,omitempty"`
}

// typeUpdatePayload is the strict type-update PATCH shape. name/scope are
// row identity (builtin name+scope immutable by design §3.2 — and a rename
// would orphan every referencing block), is_default is a two-row swap that
// ships with a real consumer; none of them is accepted here, and the strict
// decoder rejects them loudly instead of ignoring them.
type typeUpdatePayload struct {
	DisplayName *string         `json:"display_name,omitempty"`
	Description *string         `json:"description,omitempty"`
	Config      json.RawMessage `json:"config,omitempty"`
}

// tenantTypeScope is the caller's own tenant type namespace: its HomeScope —
// the key the block-type registry resolves the caller's requests by
// (SnapshotForRequest → RequestTenantScope). The background loops resolve a
// tenant by its identity scope instead (events.backgroundTenantFor: '_global'
// for the default tenant, the first owned scope otherwise), which is the same
// string for a tenant with one scope. It is NOT the tenant UUID: per design
// §11.1 the tenant identity IS the scope namespace, the key mutationScope uses
// for settings/secrets. A row under the UUID never reaches the registry (#112:
// the type answered GET but neither classified nor validated). An empty or
// reserved (_-prefixed) HomeScope yields "" — no tenant namespace, fail-closed
// (the registry serves such a caller the base set, too).
func tenantTypeScope(ar *auth.AuthResult) string {
	if ar == nil || ar.HomeScope == "" || strings.HasPrefix(ar.HomeScope, "_") {
		return ""
	}
	return ar.HomeScope
}

// typeVisibleScopes is the namespace set a caller may SEE (K-T1 handler
// scoping for the tierOpen reads): the shipped '_global' rows plus rows of
// the caller's own tenant namespace (tenantTypeScope) — exactly the rows the
// registry merges for the same caller, so what a read shows is what its
// writes classify and validate against.
func typeVisibleScopes(ar *auth.AuthResult) []string {
	scopes := []string{store.GlobalScope}
	if ts := tenantTypeScope(ar); ts != "" {
		scopes = append(scopes, ts)
	}
	return scopes
}

func (h *ManageHandler) handleTypeList(w http.ResponseWriter, r *http.Request, ar *auth.AuthResult) {
	ctx := r.Context()
	types, err := store.ListBlockTypes(ctx, h.pool, typeVisibleScopes(ar))
	if err != nil {
		logRequestError(ctx, "manage: type-list error", "error", err, "request_id", RequestIDFromContext(ctx))
		writeJSON(w, http.StatusInternalServerError, map[string]any{
			"success": false, "error": "Internal server error",
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"action":  "type-list",
		"success": true,
		"types":   types,
	})
}

func (h *ManageHandler) handleTypeGet(w http.ResponseWriter, r *http.Request, ar *auth.AuthResult, req manageRequest) {
	ctx := r.Context()
	if req.ID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"success": false, "error": "Missing required field: id (type UUID or name)",
		})
		return
	}
	bt, err := store.GetBlockType(ctx, h.pool, req.ID, typeVisibleScopes(ar))
	if err != nil {
		logRequestError(ctx, "manage: type-get error", "error", err, "request_id", RequestIDFromContext(ctx))
		writeJSON(w, http.StatusInternalServerError, map[string]any{
			"success": false, "error": "Internal server error",
		})
		return
	}
	if bt == nil {
		// 404-no-oracle (T24 shape): a foreign-tenant row reads identically.
		writeJSON(w, http.StatusNotFound, map[string]any{
			"success": false, "error": "Type not found",
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"action":  "type-get",
		"success": true,
		"type":    bt,
	})
}

func (h *ManageHandler) handleTypeCreate(w http.ResponseWriter, r *http.Request, ar *auth.AuthResult, req manageRequest) {
	ctx := r.Context()
	reqID := RequestIDFromContext(ctx)

	var p typeCreatePayload
	if msg := decodeStrict(req.Data, &p); msg != "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "error": msg})
		return
	}
	// Scope binding (§5.4 R1): tier 1 writes ONLY the '_global' namespace.
	// The tier gate already restricted the caller to server-admin; any other
	// requested scope is rejected until T12 ships the tenant-row tier — a
	// silently accepted foreign scope would be the S2 anti-pattern.
	if p.Scope != "" && p.Scope != store.GlobalScope {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]any{
			"success": false,
			"error":   "scope: only '_global' is writable in tier 1 (tenant-scoped types ship with the tenant-override wave)",
		})
		return
	}
	if msg := typeRowCaps(p.DisplayName, p.Description); msg != "" {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]any{"success": false, "error": msg})
		return
	}
	cfg := p.Config
	if len(cfg) == 0 {
		cfg = json.RawMessage(`{"v": 1}`) // all-defaults envelope (§3.3)
	}
	// THE validation authority (§3.3): name format, envelope version, strict
	// keys, cross-field rules, caps — same code path as the reload decoder.
	pol, err := blocktype.DecodePolicy(p.Name, store.GlobalScope, false, p.IsDefault, cfg)
	if err != nil {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]any{"success": false, "error": err.Error()})
		return
	}
	// D6 overlay gate (E2-6, wave C2-4) — the THIRD site of the same write
	// logic, added in C2-8's review round 2 (finding #1). Being pinned to
	// '_global' (:202) exempts this action from the ten NARROWING axes — those
	// compare an overlay against a base row and overlayWriteViolation returns
	// early for the base namespace itself — but NOT from the write.internal_only
	// clause, which measures against the COMPILED floor and therefore runs in
	// every scope (types_write.go internalOnlyWriteViolation).
	//
	// The state it covers is the one bruchpfad B15 names: while the '_global'
	// row of a builtin exists, CreateBlockType answers ErrBlockTypeExists (409)
	// and this path is unreachable for that name — but the tree treats the
	// missing row as a real state (registry.go logs "builtin row missing from
	// table — compiled-in default stays active"), and there this action
	// RE-CREATED the row from a zero-value body, dropping the lock the sibling
	// transport refuses to drop. Measured before the fix: 200, config `{"v": 1}`,
	// write.internal_only=false. A gate on only the REST seam would be the
	// divergent-gate anti-pattern the types_write.go header names (§5.1).
	if msg, err := overlayWriteViolation(ctx, h.pool, p.Name, store.GlobalScope, pol); err != nil {
		logRequestError(ctx, "manage: type-create overlay base", "error", err, "request_id", reqID)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"success": false, "error": "Internal server error"})
		return
	} else if msg != "" {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]any{"success": false, "error": msg})
		return
	}

	bt, err := store.CreateBlockType(ctx, h.pool, store.BlockTypeWrite{
		Name:        p.Name,
		Scope:       store.GlobalScope,
		DisplayName: p.DisplayName,
		Description: p.Description,
		IsDefault:   p.IsDefault,
		Config:      cfg,
		// Thresholds named in the request are cosines of the serving model
		// (migration 202): the row is stamped with it.
		StampGuardThresholds: blocktype.NamesGuardThresholds(cfg),
	}, &ar.ApiKeyID, reqID)
	if err != nil {
		h.writeTypeStoreError(w, "type-create", err, reqID)
		return
	}
	reloadBlockTypes(ctx, h.blocktypes, h.pool, "manage", reqID)
	writeJSON(w, http.StatusOK, map[string]any{
		"action":  "type-create",
		"success": true,
		"type":    bt,
	})
}

func (h *ManageHandler) handleTypeUpdate(w http.ResponseWriter, r *http.Request, ar *auth.AuthResult, req manageRequest) {
	ctx := r.Context()
	reqID := RequestIDFromContext(ctx)

	if req.ID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"success": false, "error": "Missing required field: id (type UUID or name)",
		})
		return
	}
	var p typeUpdatePayload
	if msg := decodeStrict(req.Data, &p); msg != "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "error": msg})
		return
	}
	if p.DisplayName == nil && p.Description == nil && len(p.Config) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"success": false, "error": "No fields to update (display_name, description, config)",
		})
		return
	}
	if msg := typeRowCaps(strOrEmpty(p.DisplayName), strOrEmpty(p.Description)); msg != "" {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]any{"success": false, "error": msg})
		return
	}

	// Resolve the row first: the new config validates against the ROW's
	// identity (name/scope/builtin/is_default feed the cross-field rules).
	cur, err := store.GetBlockType(ctx, h.pool, req.ID, typeVisibleScopes(ar))
	if err != nil {
		logRequestError(ctx, "manage: type-update lookup error", "error", err, "request_id", reqID)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"success": false, "error": "Internal server error"})
		return
	}
	if cur == nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"success": false, "error": "Type not found"})
		return
	}
	upd := store.BlockTypeUpdate{DisplayName: p.DisplayName, Description: p.Description}
	if len(p.Config) > 0 {
		// The request's config over the row's stored one (#565): a field the
		// request leaves out keeps its value. One function for both transports.
		merged, pol, err := mergedTypeConfig(cur, p.Config)
		if err != nil {
			writeJSON(w, http.StatusUnprocessableEntity, map[string]any{"success": false, "error": err.Error()})
			return
		}
		// D6 overlay gate (E2-6, wave C2-4) — the SECOND transport of the same
		// write logic. type-create is pinned to '_global' (:202) and cannot
		// produce an overlay, but this action patches through
		// typeVisibleScopes(ar), which carries the caller's tenant namespace:
		// a server-admin key reaches its HomeScope's tenant row from here. A
		// gate on only the REST seam would be the divergent-gate anti-pattern
		// the types_write.go header names (§5.1).
		if msg, err := overlayWriteViolation(ctx, h.pool, cur.Name, cur.Scope, pol); err != nil {
			logRequestError(ctx, "manage: type-update overlay base", "error", err, "request_id", reqID)
			writeJSON(w, http.StatusInternalServerError, map[string]any{"success": false, "error": "Internal server error"})
			return
		} else if msg != "" {
			writeJSON(w, http.StatusUnprocessableEntity, map[string]any{"success": false, "error": msg})
			return
		}
		upd.Config = merged
		upd.ExpectConfig = cur.Config // written only over the config it was merged with
		// The request's own config, not the merge: only a write that names
		// the thresholds binds them to the serving model (migration 202).
		dup, rev := blocktype.GuardThresholdNames(p.Config)
		upd.GuardThresholdsNamed = store.GuardThresholdNames{Duplicate: dup, Review: rev}
	}

	bt, err := store.UpdateBlockType(ctx, h.pool, cur.ID, typeVisibleScopes(ar), upd, &ar.ApiKeyID, reqID)
	if err != nil {
		h.writeTypeStoreError(w, "type-update", err, reqID)
		return
	}
	if bt == nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"success": false, "error": "Type not found"})
		return
	}
	reloadBlockTypes(ctx, h.blocktypes, h.pool, "manage", reqID)
	writeJSON(w, http.StatusOK, map[string]any{
		"action":  "type-update",
		"success": true,
		"type":    bt,
	})
}

func (h *ManageHandler) handleTypeDelete(w http.ResponseWriter, r *http.Request, ar *auth.AuthResult, req manageRequest) {
	ctx := r.Context()
	reqID := RequestIDFromContext(ctx)

	if req.ID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"success": false, "error": "Missing required field: id (type UUID or name)",
		})
		return
	}
	cur, err := store.GetBlockType(ctx, h.pool, req.ID, typeVisibleScopes(ar))
	if err != nil {
		logRequestError(ctx, "manage: type-delete lookup error", "error", err, "request_id", reqID)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"success": false, "error": "Internal server error"})
		return
	}
	if cur == nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"success": false, "error": "Type not found"})
		return
	}

	found, err := store.DeleteBlockType(ctx, h.pool, cur.ID, typeVisibleScopes(ar), &ar.ApiKeyID, reqID)
	if err != nil {
		h.writeTypeStoreError(w, "type-delete", err, reqID)
		return
	}
	if !found {
		writeJSON(w, http.StatusNotFound, map[string]any{"success": false, "error": "Type not found"})
		return
	}
	reloadBlockTypes(ctx, h.blocktypes, h.pool, "manage", reqID)
	writeJSON(w, http.StatusOK, map[string]any{
		"action":  "type-delete",
		"success": true,
		"deleted": cur.Name,
	})
}

// reloadBlockTypes refreshes the registry snapshot synchronously after a
// successful mutation (pattern: backend-* post-mutation pool reload) so the
// caller's next request sees the new policy at once. The 072 NOTIFY trigger
// fires too — this is a latency optimization, not the consistency mechanism
// — so a failure only logs (the listener reload heals eventually). nil
// registry = test wiring without blocktype consumers.
//
// One function for both transports (Z-03-07): the manage family and the REST
// /api/types writes ran identical copies that differed in nothing but the log
// prefix, so the prefix is the parameter. Each transport keeps its own word in
// the message ("manage:" / "types:") — the log line is what an operator greps.
//
// The write is committed: the reload runs on a follow-up context (issue
// #453) — a client that leaves no longer cuts it, and followUpTimeout ends
// one that hangs (holding the registry's reload lock, which the NOTIFY
// listener waits on) inside the shutdown's drain.
func reloadBlockTypes(ctx context.Context, reg *blocktype.Registry, pool *pgxpool.Pool, noun, reqID string) {
	if reg == nil {
		return
	}
	ctx, cancel := followUpContext(ctx)
	defer cancel()
	if err := reg.Reload(ctx, pool); err != nil {
		slog.Warn(noun+": block-type registry reload after mutation failed — NOTIFY listener will retry",
			"error", err, "request_id", reqID)
	}
}

// decodeStrict decodes a manage payload with DisallowUnknownFields (§5.2
// typo class). Empty msg = ok; otherwise the 400 message with the offending
// key in the decoder error.
func decodeStrict(data json.RawMessage, into any) string {
	if len(data) == 0 {
		return "Missing required field: data"
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(into); err != nil {
		return fmt.Sprintf("Invalid data format: %v", err)
	}
	return ""
}

// unionExcludes merges the canonical types_exclude with its legacy alias
// block_roles_exclude (seam 17). Both present ⇒ the UNION applies —
// monotone-restrictive (more excluded = narrower result), so the defined
// behaviour can never widen what either name alone would return. Order-
// preserving dedup, nil when both are empty (= no filter conjunct).
func unionExcludes(canonical, alias []string) []string {
	if len(alias) == 0 {
		return canonical
	}
	if len(canonical) == 0 {
		return alias
	}
	seen := make(map[string]bool, len(canonical)+len(alias))
	out := make([]string, 0, len(canonical)+len(alias))
	for _, s := range append(append([]string{}, canonical...), alias...) {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

// typeRowCaps enforces the §3.3 R1 row-column caps with the field path in
// the message (the config/array caps live in blocktype.DecodePolicy).
func typeRowCaps(displayName, description string) string {
	if len(displayName) > maxTypeDisplayName {
		return fmt.Sprintf("display_name exceeds %d characters (%d)", maxTypeDisplayName, len(displayName))
	}
	if len(description) > maxTypeDescription {
		return fmt.Sprintf("description exceeds %d characters (%d)", maxTypeDescription, len(description))
	}
	return ""
}

// writeTypeStoreError maps the store sentinel errors of the type-* family onto
// HTTP statuses. Thin wrapper over the package-level writeBlockTypeStoreError —
// the manage transport and the /api/types REST write transport share ONE
// error-mapping logic (design/03 §4.1 reconciliation: one logic, two
// transports).
func (h *ManageHandler) writeTypeStoreError(w http.ResponseWriter, action string, err error, reqID string) {
	writeBlockTypeStoreError(w, action, err, reqID)
}

// writeBlockTypeStoreError maps the block-type store sentinel errors onto HTTP
// statuses: exists/default-collision/builtin ⇒ 409 (permanent conflicts with
// the shipped registry / a per-scope uniqueness), in-use ⇒ 409 + the
// active/archived count split, rest ⇒ 500 (logged, no detail on the wire).
// Package-level and shared by BOTH the manage type-* family and the REST
// PUT/DELETE surface (design/03 §4.1): a status divergence between the two
// transports is impossible by construction.
func writeBlockTypeStoreError(w http.ResponseWriter, action string, err error, reqID string) {
	if rej := requestKeyGoneReject(err); rej != nil {
		writeJSONReject(w, rej) // the key was deleted while the request ran (issue #555)
		return
	}
	var inUse *store.BlockTypeInUseError
	switch {
	case errors.Is(err, store.ErrBlockTypeExists),
		errors.Is(err, store.ErrBlockTypeDefaultExists),
		errors.Is(err, store.ErrBlockTypeBuiltin),
		errors.Is(err, store.ErrBlockTypeConfigChanged):
		writeJSON(w, http.StatusConflict, map[string]any{"success": false, "error": err.Error()})
	case errors.As(err, &inUse):
		writeJSON(w, http.StatusConflict, map[string]any{
			"success": false,
			"error":   inUse.Error(),
			"blocks":  map[string]int{"active": inUse.Active, "archived": inUse.Archived},
		})
	default:
		logResponseError(w, action+" error", "error", err, "request_id", reqID)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"success": false, "error": "Internal server error"})
	}
}

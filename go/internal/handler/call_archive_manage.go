package handler

import (
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/GottZ/ctx/internal/auth"
	"github.com/GottZ/ctx/internal/store"
)

// callArchiveClearSpec is the data of `manage call-archive-clear` (#677):
// exactly one of tenant_id and scope. Unknown fields are refused.
type callArchiveClearSpec struct {
	TenantID string `json:"tenant_id"`
	Scope    string `json:"scope"`
	// AsOf: only rows that were there at that time. A clear that is run again on a
	// database restored from a dump names the as_of of the first one's answer.
	AsOf *time.Time `json:"as_of"`
}

const (
	callArchiveClearHelp = "data payload required: exactly one of tenant_id (uuid) and scope; optional as_of (RFC 3339: only rows that were there at that time) — unknown fields are refused"
	asOfAhead            = "as_of must not be in the future"
)

// handleCallArchiveClear is `manage call-archive-clear`: it deletes every
// call archive row (migration 204) that names one of a tenant's scopes, or
// one scope — the explicit way to empty what an opt-out (archive.opt_out)
// leaves: the opt-out only stops new rows. It does not stop recording; a
// tenant still listed in archive.tenants records again from its next call.
// Tier tierTenantAdmin with the purge's reader rule: a tenant-admin reaches
// its own tenant and the scopes it owns (another tenant and another tenant's
// scope answer the same 404 as an unknown one), a server-admin every tenant
// and every non-system scope. A row that also names a scope of another
// tenant goes with it: it shows the caller's blocks.
func (h *ManageHandler) handleCallArchiveClear(w http.ResponseWriter, r *http.Request, ar *auth.AuthResult, req manageRequest) {
	ctx := r.Context()
	if ar == nil {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"success": false, "error": "unauthorized"})
		return
	}
	var spec callArchiveClearSpec
	if len(req.Data) == 0 || decodeExact(req.Data, &spec) != nil || (spec.TenantID == "") == (spec.Scope == "") {
		writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "error": callArchiveClearHelp})
		return
	}
	notFound := func(what string) {
		writeJSON(w, http.StatusNotFound, map[string]any{"success": false, "error": what + " not found"})
	}
	clearing := store.ArchiveClear{Stamp: auditStamp(r, ar), AsOf: spec.AsOf}
	switch {
	case spec.TenantID != "":
		id, err := uuid.Parse(spec.TenantID)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "error": "tenant_id must be a uuid"})
			return
		}
		if !ar.IsServerAdmin() && id.String() != strings.ToLower(ar.TenantID) {
			notFound("tenant")
			return
		}
		clearing.TenantID = id.String()
		if clearing.Scopes, err = store.TenantScopes(ctx, h.pool, clearing.TenantID); err != nil {
			internalError(w, ctx, "manage: call-archive-clear: tenant scopes", err)
			return
		}
	default:
		if strings.HasPrefix(spec.Scope, "_") {
			writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "error": "scope must be a non-empty scope outside the '_' system namespace"})
			return
		}
		if !ar.IsServerAdmin() {
			owned, err := store.TenantScopes(ctx, h.pool, ar.TenantID)
			if err != nil {
				internalError(w, ctx, "manage: call-archive-clear: tenant scopes", err)
				return
			}
			if !slices.Contains(owned, spec.Scope) {
				notFound("scope")
				return
			}
			clearing.TenantID = ar.TenantID
		}
		clearing.Scopes = []string{spec.Scope}
	}
	cleared, err := store.ClearCallArchive(ctx, h.pool, clearing)
	if errors.Is(err, store.ErrAsOfAhead) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "error": asOfAhead})
		return
	}
	if err != nil {
		internalError(w, ctx, "manage: call-archive-clear failed", err)
		return
	}
	body := map[string]any{"success": true, "action": "call-archive-clear", "scopes": clearing.Scopes,
		"deleted": cleared.Rows, "cold_archives": cleared.ColdArchives}
	if !cleared.AsOf.IsZero() {
		body["as_of"] = cleared.AsOf
	}
	// The names and the time as well: a clear that ran after a dump was taken has to be
	// run again after a restore, and then the log is all that knows of it.
	slog.Info("manage: call archive cleared", "rows", cleared.Rows, "scopes", clearing.Scopes, "tenant_id", clearing.TenantID,
		"as_of", cleared.AsOf, "request_id", RequestIDFromContext(ctx))
	writeJSON(w, http.StatusOK, body)
}

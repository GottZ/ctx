// pack_remove.go — POST /api/pack/remove: the removal half of the pack
// lifecycle.
//
// Removal is scoped and identity-bound by construction: it archives every live
// block carrying (scope = req.scope, metadata->>'pack_uuid' = req.pack_uuid)
// in ONE transaction and answers the count. A client block without the mark, a
// block of another pack_uuid in the same scope, and every block of every other
// scope are not in the WHERE — the removal can never touch a block that does
// not belong to the named pack in the named scope. The scope and the
// pack_imports row survive, so a later import of the same version finds the
// same identity and reactivates those rows instead of creating new ones.
//
// --purge is the explicit retention flag, never the default: it deletes ONLY
// rows that were ALREADY archived before the call (then archives the live
// ones); purge never removes a live block, so a purge called without a prior
// archive answers purged=0 with the live rows archived. Both numbers are logged
// with the pack_uuid (slog). --dry-run reports would_archive / would_purge and
// writes nothing.
//
// A purge runs through the parent_id closure lock of the scope purge: the FK
// ON DELETE CASCADE would also delete children outside (scope, pack_uuid) —
// e.g. a client block in another scope. Such a closure refuses the purge with
// 409 pack_purge_blocked, deletes nothing and answers neutral wording (the
// closure's shape stays server-side; store.ErrPackPurgeChildOutside); a child
// inside the pack_uuid is counted and goes with it.
package handler

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/store"
)

// PackRemoveHandler serves POST /api/pack/remove. It needs only the pool:
// removal is one scoped transaction and books no write budget (an archive is
// not a content write; removal is a single operator act).
type PackRemoveHandler struct {
	pool *pgxpool.Pool
}

// NewPackRemoveHandler builds the removal handler.
func NewPackRemoveHandler(pool *pgxpool.Pool) *PackRemoveHandler {
	return &PackRemoveHandler{pool: pool}
}

// packRemoveRequest is the body of POST /api/pack/remove.
type packRemoveRequest struct {
	Scope    string `json:"scope"`
	PackUUID string `json:"pack_uuid"`
	Purge    bool   `json:"purge"`
	DryRun   bool   `json:"dry_run"`
}

// HandleRemove is POST /api/pack/remove. See the file comment for the exact
// blast radius. The route admits only an admin or tenant-admin key
// (RequireAdminOrTenantAdmin); the handler gates the scope: it must be
// writable to the key AND owned by the caller's own tenant (server admin
// excepted). Anything else answers 403 scope_denied before any lookup or
// write — a foreign scope exactly like an unknown one (no oracle).
func (h *PackRemoveHandler) HandleRemove(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	reqID := RequestIDFromContext(ctx)
	ar := AuthResultFromContext(ctx)
	if ar == nil || !ar.IsValid {
		writeJSONReject(w, classUnauthorized.reject("unauthorized"))
		return
	}
	var req packRemoveRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeHouseTooLarge(w, r, tooLarge.Limit)
			return
		}
		slog.Warn("pack remove: invalid request body", "error", err, "request_id", reqID)
		writeJSONReject(w, classInvalidBody.reject("Invalid request body"))
		return
	}
	if req.Scope == "" || req.PackUUID == "" {
		writeJSONReject(w, classMissingFields.reject("scope and pack_uuid are required"))
		return
	}
	if !validUUID(req.PackUUID) {
		writeJSONReject(w, classInvalidBody.reject("pack_uuid is not a uuid"))
		return
	}
	if !contains(writableBlockScopes(ar), req.Scope) {
		writeJSONReject(w, classScopeDenied.reject("Cannot write to requested scope"))
		return
	}
	// A tenant admin may remove/purge only a
	// scope its own tenant owns, even with a cross-tenant write grant; a
	// server admin may act on any scope. A foreign scope answers exactly like
	// an unknown one (same 403 scope_denied, no oracle).
	allowedScope, err := packScopeTenantAllowed(ctx, h.pool, ar, req.Scope)
	if err != nil {
		internalError(w, ctx, "pack remove: scope owner", err)
		return
	}
	if !allowedScope {
		writeJSONReject(w, classScopeDenied.reject("Cannot write to requested scope"))
		return
	}

	if req.DryRun {
		live, err := store.CountPackLive(ctx, h.pool, req.Scope, req.PackUUID)
		if err != nil {
			internalError(w, ctx, "pack remove: dry-run live count", err)
			return
		}
		wouldPurge := 0
		if req.Purge {
			wouldPurge, err = store.CountPackArchived(ctx, h.pool, req.Scope, req.PackUUID)
			if err != nil {
				internalError(w, ctx, "pack remove: dry-run archived count", err)
				return
			}
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"success":       true,
			"dry_run":       true,
			"scope":         req.Scope,
			"pack_uuid":     req.PackUUID,
			"purge":         req.Purge,
			"would_archive": live,
			"would_purge":   wouldPurge,
		})
		return
	}

	res, err := store.RemovePack(ctx, h.pool, req.Scope, req.PackUUID, req.Purge, auditStamp(r, ar))
	if errors.Is(err, store.ErrPackPurgeChildOutside) {
		writeJSONReject(w, classPackPurgeBlocked.reject(
			"pack remove: purge blocked — the pack cannot be purged in its current state; nothing was deleted"))
		return
	}
	if err != nil {
		internalError(w, ctx, "pack remove", err)
		return
	}
	// One line per removal with the identity and both counts: the purge half is
	// an explicit, logged operator decision.
	slog.Info("pack remove: archived pack blocks",
		"scope", req.Scope, "pack_uuid", req.PackUUID,
		"archived", res.Archived, "purged", res.Purged, "purge", req.Purge,
		"request_id", reqID)
	writeJSON(w, http.StatusOK, map[string]any{
		"success":   true,
		"dry_run":   false,
		"scope":     req.Scope,
		"pack_uuid": req.PackUUID,
		"archived":  res.Archived,
		"purged":    res.Purged,
		"purge":     req.Purge,
	})
}

package handler

import (
	"errors"
	"log/slog"
	"net/http"

	"github.com/GottZ/ctx/internal/auth"
	"github.com/GottZ/ctx/internal/store"
)

// callArchiveStoreRetireSpec is the data of `manage call-archive-store-retire` (#698).
// Unknown fields are refused.
type callArchiveStoreRetireSpec struct {
	Place string `json:"place"`
}

const callArchiveStoreRetireHelp = "data payload required: place (the directory of the call archive's files as the catalog names it) — unknown fields are refused"

// handleCallArchiveStoreRetire is `manage call-archive-store-retire`: the archive is to
// have this directory for its files no longer. It is the one way back to days that leave
// the table without a file, for their age or size: a directory that is not mounted, or a
// setting that is gone, is none. It is refused, with what it is needed for, while the
// place has files, open attempts or erasure orders, or a running ctxd has a directory. It is
// refused as well while a run over the files is at work, or something else holds a table of
// the catalog. It touches no file, and needs no archive.cold_dir.
func (h *ManageHandler) handleCallArchiveStoreRetire(w http.ResponseWriter, r *http.Request, _ *auth.AuthResult, req manageRequest) {
	var spec callArchiveStoreRetireSpec
	if len(req.Data) == 0 || decodeExact(req.Data, &spec) != nil || spec.Place == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "error": callArchiveStoreRetireHelp})
		return
	}
	at, err := store.RetireArchiveStore(r.Context(), h.pool, spec.Place)
	var used *store.StoreInUseError
	switch {
	case errors.As(err, &used):
		slog.Warn("manage: call-archive-store-retire refused", "place", spec.Place, "reason", used.Error(), "request_id", RequestIDFromContext(r.Context()))
		writeJSON(w, http.StatusConflict, map[string]any{"success": false, "error": used.Error(), "in_use": used.Use})
	case errors.Is(err, store.ErrNoSuchStore):
		writeJSON(w, http.StatusConflict, map[string]any{"success": false, "error": store.ErrNoSuchStore.Error() + ": " + spec.Place})
	case errors.Is(err, store.ErrArchiveRunAtWork):
		writeJSON(w, http.StatusConflict, map[string]any{"success": false, "error": store.ErrArchiveRunAtWork.Error()})
	case errors.Is(err, store.ErrCatalogHeld):
		// What PostgreSQL said is for the log alone.
		slog.Warn("manage: call-archive-store-retire refused", "place", spec.Place, "reason", err.Error(), "request_id", RequestIDFromContext(r.Context()))
		writeJSON(w, http.StatusConflict, map[string]any{"success": false, "error": store.ErrCatalogHeld.Error()})
	case err != nil:
		internalError(w, r.Context(), "manage: call-archive-store-retire failed", err)
	default:
		slog.Warn("manage: a place of the call archive's files was retired; without another one days leave the archive for their age and size without a file", "place", spec.Place, "request_id", RequestIDFromContext(r.Context()))
		writeJSON(w, http.StatusOK, map[string]any{"success": true, "action": "call-archive-store-retire", "place": spec.Place, "retired_at": at})
	}
}

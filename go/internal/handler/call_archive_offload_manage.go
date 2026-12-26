package handler

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/GottZ/ctx/internal/auth"
	"github.com/GottZ/ctx/internal/callarchive/cold"
)

// CallArchivePacker packs one UTC day of the call archive into a file
// (cold.Worker). The run does not end with the request.
type CallArchivePacker interface {
	Pack(ctx context.Context, day time.Time) (*cold.Result, error)
}

// SetCallArchivePacker wires call-archive-offload; nil: archive.cold_dir is
// not set, and the action answers 503.
func (h *ManageHandler) SetCallArchivePacker(p CallArchivePacker) { h.archivePacker = p }

// callArchiveOffloadSpec is the data of `manage call-archive-offload` (#698).
// Unknown fields are refused.
type callArchiveOffloadSpec struct {
	Day  string `json:"day"`
	Drop bool   `json:"drop"`
}

const (
	callArchiveOffloadHelp = "data payload required: day (a UTC day, YYYY-MM-DD) and drop (false) — unknown fields are refused"
	callArchiveOffloadDrop = "drop must be false: this release packs only, every row stays in the table"
	callArchiveOffloadOff  = "archive.cold_dir (CTX_ARCHIVE_COLD_DIR) is not set: this instance has no place for the call archive's files"
)

// handleCallArchiveOffload is `manage call-archive-offload`: it packs one day
// of the call archive into a file under archive.cold_dir and enters it in the
// catalog; every row stays in the table. Server admin only: a file holds the
// calls of every tenant. A day that is packed already answers from the catalog,
// so whoever lost the answer to a run asks again.
func (h *ManageHandler) handleCallArchiveOffload(w http.ResponseWriter, r *http.Request, _ *auth.AuthResult, req manageRequest) {
	answer := func(w http.ResponseWriter, status int, text string) {
		writeJSON(w, status, map[string]any{"success": false, "error": text})
	}
	var spec callArchiveOffloadSpec
	if len(req.Data) == 0 || decodeExact(req.Data, &spec) != nil {
		answer(w, http.StatusBadRequest, callArchiveOffloadHelp)
		return
	}
	day, err := time.Parse(time.DateOnly, spec.Day)
	if err != nil {
		answer(w, http.StatusBadRequest, callArchiveOffloadHelp)
		return
	}
	if spec.Drop {
		answer(w, http.StatusBadRequest, callArchiveOffloadDrop)
		return
	}
	if h.archivePacker == nil {
		answer(w, http.StatusServiceUnavailable, callArchiveOffloadOff)
		return
	}
	// A day takes longer than the server's write deadline may be: it rolls on
	// while the run works, as a purge's does.
	ka := armQueryKeepalive(r.Context(), w, false)
	defer ka.close()
	res, err := h.archivePacker.Pack(r.Context(), day)
	var no *cold.Refusal
	switch {
	case errors.As(err, &no):
		slog.Warn("manage: call-archive-offload refused", "day", spec.Day, "reason", no.Reason, "request_id", RequestIDFromContext(r.Context()))
		answer(ka, http.StatusConflict, no.Reason)
	case err != nil:
		internalError(ka, r.Context(), "manage: call-archive-offload failed", err)
	default:
		slog.Info("manage: call archive day packed", "day", spec.Day, "already_packed", res.AlreadyPacked, "file", res.File, "rows", res.Rows,
			"late_rows", res.LateRows, "bytes", res.FileBytes, "request_id", RequestIDFromContext(r.Context()))
		writeJSON(ka, http.StatusOK, map[string]any{"success": true, "action": "call-archive-offload", "archive": res})
	}
}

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

// CallArchivePacker packs one UTC day of the call archive into a file, takes a
// packed day out of the table, and applies erasure orders to files (cold.Worker).
// A run does not end with the request.
type CallArchivePacker interface {
	Pack(ctx context.Context, day time.Time) (*cold.Result, error)
	Drop(ctx context.Context, day time.Time) (*cold.Result, error)
	Apply(ctx context.Context, q cold.ApplyRequest) (*cold.Applied, error)
}

// SetCallArchivePacker wires call-archive-offload and call-archive-apply; nil:
// archive.cold_dir is not set, and the two answer 503.
func (h *ManageHandler) SetCallArchivePacker(p CallArchivePacker) { h.archivePacker = p }

// callArchiveOffloadSpec is the data of `manage call-archive-offload` (#698).
// Unknown fields are refused.
type callArchiveOffloadSpec struct {
	Day  string `json:"day"`
	Drop bool   `json:"drop"`
}

const (
	callArchiveOffloadHelp = "data payload required: day (a UTC day, YYYY-MM-DD) and drop (false: pack the day; true: take the packed day out of the table) — unknown fields are refused"
	callArchiveOffloadFail = "the packing failed, and the log says why. "
	callArchiveOffloadOff  = "archive.cold_dir (CTX_ARCHIVE_COLD_DIR) is not set: this instance has no place for the call archive's files"
)

// handleCallArchiveOffload is `manage call-archive-offload`: it packs one day
// of the call archive into a file under archive.cold_dir and enters it in the
// catalog, and every row stays in the table; with drop it checks the file of a
// packed day and takes the day out of the table. The two are two requests, so
// that somebody can look at the file, or copy it, in between. Server admin only:
// a file holds the calls of every tenant. A day that is packed, or dropped,
// already answers from the catalog, so whoever lost the answer to a run asks
// again.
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
	if h.archivePacker == nil {
		answer(w, http.StatusServiceUnavailable, callArchiveOffloadOff)
		return
	}
	// A day takes longer than the server's write deadline may be: it rolls on
	// while the run works, as a purge's does.
	ka := armQueryKeepalive(r.Context(), w, false)
	defer ka.close()
	run := h.archivePacker.Pack
	if spec.Drop {
		run = h.archivePacker.Drop
	}
	res, err := run(r.Context(), day)
	var no *cold.Refusal
	var stays *cold.StaysError
	switch {
	case errors.As(err, &no):
		slog.Warn("manage: call-archive-offload refused", "day", spec.Day, "drop", spec.Drop, "reason", no.Reason, "request_id", RequestIDFromContext(r.Context()))
		answer(ka, http.StatusConflict, no.Reason)
	case errors.As(err, &stays):
		// As internalError: the cause is for the log alone.
		logRequestError(r.Context(), "manage: call-archive-offload failed", "day", spec.Day, "error", err, "request_id", RequestIDFromContext(r.Context()))
		answer(ka, http.StatusInternalServerError, callArchiveOffloadFail+cold.DayStays)
	case err != nil:
		internalError(ka, r.Context(), "manage: call-archive-offload failed", err)
	default:
		slog.Info("manage: call archive day offloaded", "day", spec.Day, "drop", spec.Drop, "state", res.State, "already_packed", res.AlreadyPacked, "file", res.File, "rows", res.Rows,
			"late_rows", res.LateRows, "bytes", res.FileBytes, "request_id", RequestIDFromContext(r.Context()))
		writeJSON(ka, http.StatusOK, map[string]any{"success": true, "action": "call-archive-offload", "archive": res})
	}
}

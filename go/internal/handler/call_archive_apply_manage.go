package handler

import (
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/GottZ/ctx/internal/auth"
	"github.com/GottZ/ctx/internal/callarchive/cold"
	"github.com/GottZ/ctx/internal/store"
)

// callArchiveFileSpec names files of the call archive: one by the id of its
// archive, or those of a UTC day.
type callArchiveFileSpec struct {
	ArchiveID string `json:"archive_id"`
	Day       string `json:"day"`
}

var errFileSpec = errors.New("neither an archive nor a day, or both")

func (s callArchiveFileSpec) read() (archive string, day *time.Time, err error) {
	switch {
	case (s.ArchiveID == "") == (s.Day == ""):
		return "", nil, errFileSpec
	case s.ArchiveID != "":
		id, err := uuid.Parse(s.ArchiveID)
		return id.String(), nil, err
	}
	at, err := time.Parse(time.DateOnly, s.Day)
	return "", &at, err
}

// callArchiveApplySpec is the data of `manage call-archive-apply` (#698).
// Unknown fields are refused.
type callArchiveApplySpec struct {
	callArchiveFileSpec
	All bool `json:"all"`
}

func (s callArchiveApplySpec) request() (q cold.ApplyRequest, err error) {
	if s.All {
		if s.ArchiveID != "" || s.Day != "" {
			err = errFileSpec
		}
		return q, err
	}
	q.Archive, q.Day, err = s.read()
	return q, err
}

const callArchiveApplyHelp = "data payload required, exactly one of: archive_id (a full uuid), day (a UTC day, YYYY-MM-DD), all (true: every file that an erasure order waits for) — unknown fields are refused"

// handleCallArchiveApply is `manage call-archive-apply`: it takes the rows that
// the open erasure orders of files name out of those files, which a deletion in
// the table does not reach (cold.Apply). Nothing does so by itself. Server admin
// only: a file holds the calls of every tenant. It answers success when every
// file that was asked for has no order left to wait for from before the run and
// holds no row of one; otherwise 409, with what was done and what was not.
func (h *ManageHandler) handleCallArchiveApply(w http.ResponseWriter, r *http.Request, _ *auth.AuthResult, req manageRequest) {
	answer := func(w http.ResponseWriter, status int, text string) {
		writeJSON(w, status, map[string]any{"success": false, "error": text})
	}
	var spec callArchiveApplySpec
	if len(req.Data) == 0 || decodeExact(req.Data, &spec) != nil {
		answer(w, http.StatusBadRequest, callArchiveApplyHelp)
		return
	}
	q, err := spec.request()
	if err != nil {
		answer(w, http.StatusBadRequest, callArchiveApplyHelp)
		return
	}
	if h.archivePacker == nil {
		answer(w, http.StatusServiceUnavailable, callArchiveOffloadOff)
		return
	}
	// As for call-archive-offload: the run takes as long as it takes.
	ka := armQueryKeepalive(r.Context(), w, false)
	defer ka.close()
	res, err := h.archivePacker.Apply(r.Context(), q)
	var no *cold.Refusal
	switch {
	case errors.As(err, &no):
		slog.Warn("manage: call-archive-apply refused", "archive_id", spec.ArchiveID, "day", spec.Day, "all", spec.All, "reason", no.Reason, "request_id", RequestIDFromContext(r.Context()))
		answer(ka, http.StatusConflict, no.Reason)
		return
	case err != nil:
		internalError(ka, r.Context(), "manage: call-archive-apply failed", err)
		return
	}
	var removed, open int64
	var wrong []string
	for _, f := range res.Files {
		removed, open = removed+f.RowsRemoved, open+f.OrdersOpen
		day := f.RangeStart.UTC().Format(time.DateOnly)
		switch {
		case f.Refused != "":
			wrong = append(wrong, fmt.Sprintf("%s: %s", day, f.Refused))
		case f.Replaced != nil && !f.Replaced.Removed:
			wrong = append(wrong, fmt.Sprintf("%s: the file before, %s, holds the rows and could not be removed yet", day, f.Replaced.File))
		}
	}
	slog.Info("manage: call archive erasure orders applied", "files", len(res.Files), "not_done", len(wrong), "rows_removed", removed, "orders_open", open, "request_id", RequestIDFromContext(r.Context()))
	body := map[string]any{"success": len(wrong) == 0, "action": "call-archive-apply", "files": res.Files, "rows_removed": removed, "orders_open": open}
	status := http.StatusOK
	if len(wrong) > 0 {
		status = http.StatusConflict
		body["error"] = fmt.Sprintf("%d of %d files still hold rows that were deleted: %s", len(wrong), len(res.Files), strings.Join(wrong, "; "))
	}
	writeJSON(ka, status, body)
}

// callArchiveOfflineSpec is the data of `manage call-archive-offline` (#698).
type callArchiveOfflineSpec struct {
	callArchiveFileSpec
	Note string `json:"note"`
}

const callArchiveOfflineHelp = "data payload required: one of archive_id (a full uuid) and day (a UTC day, YYYY-MM-DD), and note (where the file is now) — unknown fields are refused"

// handleCallArchiveOffline is `manage call-archive-offline`: the operator has
// taken a file to where ctx cannot read it, and says where. The report names it
// with the note, its erasure orders stay open, and its day does not leave the
// table while it is a packed one. It touches no file. Once the file is back in its
// place, call-archive-apply finds it there and enters it as present.
func (h *ManageHandler) handleCallArchiveOffline(w http.ResponseWriter, r *http.Request, _ *auth.AuthResult, req manageRequest) {
	var spec callArchiveOfflineSpec
	var archive string
	var day *time.Time
	err := errFileSpec
	if len(req.Data) > 0 && decodeExact(req.Data, &spec) == nil && strings.TrimSpace(spec.Note) != "" {
		archive, day, err = spec.read()
	}
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "error": callArchiveOfflineHelp})
		return
	}
	files, err := store.SetArchiveFilesOffline(r.Context(), h.pool, archive, day, strings.TrimSpace(spec.Note))
	switch {
	case err != nil:
		internalError(w, r.Context(), "manage: call-archive-offline failed", err)
	case len(files) == 0:
		writeJSON(w, http.StatusConflict, map[string]any{"success": false, "error": "the catalog has no such file, packed or cold"})
	default:
		slog.Info("manage: call archive files marked offline", "files", len(files), "note", spec.Note, "request_id", RequestIDFromContext(r.Context()))
		writeJSON(w, http.StatusOK, map[string]any{"success": true, "action": "call-archive-offline", "files": files})
	}
}

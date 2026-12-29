// blocks-dates-* manage actions (#451): trigger + status of the date pass, the
// run that gives blocks the dates their content yields now. Server-admin like
// the other blocks-* runs: it goes over every tenant's blocks, and the samples
// name their titles.
//
// Part of ctx by GottZ and Damien Moon — The memory your LLM pretends to have.
// Source: https://github.com/GottZ/ctx
package handler

import (
	"net/http"

	"github.com/GottZ/ctx/internal/events"
)

// handleBlocksDatesStart launches a run. data: {"dry_run":bool,"limit":int} —
// dry_run counts and names the blocks without writing, limit 0 reads every one.
func (h *ManageHandler) handleBlocksDatesStart(w http.ResponseWriter, r *http.Request, req manageRequest) {
	h.handleBlocksRunStart(w, r, req, blocksRunSpec{
		action:  "blocks-dates-start",
		running: events.ErrDatesRunning,
		busyMsg: "Date pass already running",
		failMsg: "Failed to start the date pass",
		logNoun: "date pass",
		start:   AuditController.StartBlockDates,
		render:  h.writeBlocksDatesStatus,
	})
}

// handleBlocksDatesStatus reports the current or last run.
func (h *ManageHandler) handleBlocksDatesStatus(w http.ResponseWriter, r *http.Request) {
	if h.auditController == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{
			"success": false, "error": "Scheduler not enabled",
		})
		return
	}
	h.writeBlocksDatesStatus(w, r)
}

func (h *ManageHandler) writeBlocksDatesStatus(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "run": h.auditController.BlockDatesStatus()})
}

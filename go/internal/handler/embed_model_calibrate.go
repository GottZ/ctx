// The calibration of an embedding model on the manage surface (migration
// 202): embed-migration-calibrate writes the cosine values measured for a
// registered model (context_embed_models.calibration) and, without a
// calibration in the request, shows the stored one. Server-admin like the
// rest of the embed-migration family: the values decide for the whole vector
// space, every tenant's blocks included.
package handler

import (
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"slices"

	"github.com/GottZ/ctx/internal/blocktype"
	"github.com/GottZ/ctx/internal/embedmigration"
)

// embedModelCalibrateData is the req.Data of embed-migration-calibrate.
// Calibration absent or null: the stored calibration is shown, nothing is
// written.
type embedModelCalibrateData struct {
	ModelKey    string                      `json:"model_key"`
	Calibration *embedmigration.Calibration `json:"calibration"`
}

// embedModelCalibrationView is the answer: the model, whether it is the
// serving one (its values decide now), and its calibration (null: none —
// a confirm onto it is refused, and as the serving model it decides
// nothing).
type embedModelCalibrationView struct {
	ModelKey    string                      `json:"model_key"`
	Serving     *bool                       `json:"serving,omitempty"`
	Calibration *embedmigration.Calibration `json:"calibration"`
	// Unreadable says why a stored calibration is shown as null: it does
	// not decode or validate (written past this action); it is not used.
	Unreadable string `json:"unreadable,omitempty"`
}

// handleEmbedMigrationCalibrate validates and writes a model's calibration
// (embedmigration.SetCalibration), or shows it. The data is decoded
// strictly: a misspelt key would otherwise drop a value without a word
// (a type's threshold under a wrong name). The serving model's new values
// decide from the guard's next batch on; the register's NOTIFY reloads the
// config snapshot of every instance.
func (h *ManageHandler) handleEmbedMigrationCalibrate(w http.ResponseWriter, r *http.Request, req manageRequest) {
	ctx := r.Context()
	var d embedModelCalibrateData
	if msg := decodeStrict(req.Data, &d); msg != "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "error": "embed-migration-calibrate: " + msg})
		return
	}
	if d.ModelKey == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "error": "embed-migration-calibrate: model_key is required"})
		return
	}
	var warnings []string
	if d.Calibration != nil {
		// A type name the register could never hold is a misspelling, not a
		// type yet to come (review B9): refused like an unknown key. A
		// well-formed name no type carries yet is written — the calibration
		// may come first — and named in a warning.
		if g := d.Calibration.Guard; g != nil {
			var known *blocktype.Set
			if h.blocktypes != nil {
				known = h.blocktypes.Snapshot()
			}
			for _, name := range slices.Sorted(maps.Keys(g.Types)) {
				if !blocktype.ValidName(name) {
					writeJSON(w, http.StatusBadRequest, map[string]any{"success": false,
						"error": fmt.Sprintf("embed-migration-calibrate: calibration.guard.types: %q is no block type name (^[a-z0-9][a-z0-9-]{0,49}$)", name)})
					return
				}
				if known != nil {
					if _, ok := known.Resolve(name); !ok {
						warnings = append(warnings, fmt.Sprintf("calibration.guard.types: no block type %q is registered — its values apply once one is", name))
					}
				}
			}
		}
		if err := embedmigration.SetCalibration(ctx, h.pool, d.ModelKey, d.Calibration); err != nil {
			switch {
			case errors.Is(err, embedmigration.ErrCalibrationModelNotRegistered):
				writeJSON(w, http.StatusNotFound, map[string]any{"success": false, "error": err.Error()})
			case errors.Is(err, embedmigration.ErrCalibrationInvalid):
				writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "error": err.Error()})
			default:
				writeAdminFailure(w, r, "manage: "+req.Action+" failed", err, statementOutcome(err), err.Error())
			}
			return
		}
		// The values decide every tenant's automatic archive from the
		// guard's next batch on: a line names them (review B10).
		slog.InfoContext(ctx, "manage: embed model calibration written",
			"model", d.ModelKey, "threshold_duplicate", d.Calibration.Guard.ThresholdDuplicate,
			"threshold_review", d.Calibration.Guard.ThresholdReview, "types", len(d.Calibration.Guard.Types),
			"source", d.Calibration.Source, "request_id", RequestIDFromContext(ctx))
	}
	view := embedModelCalibrationView{ModelKey: d.ModelKey, Calibration: d.Calibration}
	if d.Calibration == nil {
		cal, err := embedmigration.ReadCalibration(ctx, h.pool, d.ModelKey)
		if errors.Is(err, embedmigration.ErrCalibrationModelNotRegistered) {
			writeJSON(w, http.StatusNotFound, map[string]any{"success": false, "error": err.Error()})
			return
		}
		if errors.Is(err, embedmigration.ErrCalibrationUnreadable) {
			view.Unreadable, err = err.Error(), nil
		}
		if err != nil {
			internalError(w, ctx, "manage: "+req.Action+": read calibration", err)
			return
		}
		view.Calibration = cal
	}
	// Whether the model serves: after a committed write a failed read leaves
	// the field out rather than answer the write as failed.
	if model, err := embedmigration.ReadServingModel(ctx, h.pool); err == nil {
		serving := model == d.ModelKey
		view.Serving = &serving
	} else if d.Calibration == nil {
		internalError(w, ctx, "manage: "+req.Action+": read serving model", err)
		return
	} else {
		logRequestError(ctx, "manage: "+req.Action+": calibration written, serving model not read", "error", err)
	}
	resp := map[string]any{"success": true, "model": view, "written": d.Calibration != nil}
	if len(warnings) > 0 {
		resp["warnings"] = warnings
	}
	writeJSON(w, http.StatusOK, resp)
}

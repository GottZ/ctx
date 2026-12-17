// The calibration of an embedding model on the manage surface (migration
// 202): embed-migration-calibrate writes the cosine values measured for a
// registered model (context_embed_models.calibration) and, without a
// calibration in the request, shows the stored one. Server-admin like the
// rest of the embed-migration family: the values decide for the whole vector
// space, every tenant's blocks included.
package handler

import (
	"errors"
	"net/http"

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
	if d.Calibration != nil {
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
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "model": view, "written": d.Calibration != nil})
}

//go:build integration

// Migration 202: manage embed-migration-calibrate writes a registered model's
// calibration (validated, decoded strictly) and shows it, with whether the
// model serves; an unknown model is a 404, invalid values and unknown keys a
// 400, and nothing is written by a refused request.
//
//	go test -tags=integration ./internal/handler/ -run TestEmbedMigrationCalibrate -count=1 -v
package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/blocktype"
	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/embedmigration"
	"github.com/GottZ/ctx/internal/testdb"
)

func TestEmbedMigrationCalibrate(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	reg := blocktype.NewRegistry() // the type names of a calibration are checked against it
	reg.Boot(ctx, pool)
	h := NewManageHandler(pool, config.NewStore(&config.Config{}), nil, backends.NewPool(pool, nil), nil, nil, nil, reg)
	if _, err := embedmigration.RegisterModel(ctx, pool, embedmigration.ModelParams{
		ModelKey: "cal-model", Family: "test", NativeDims: 1024, StoredDims: 1024}, nil); err != nil {
		t.Fatal(err)
	}
	type answer struct {
		Success bool   `json:"success"`
		Written bool   `json:"written"`
		Error   string `json:"error"`
		Model   struct {
			ModelKey    string                      `json:"model_key"`
			Serving     *bool                       `json:"serving"`
			Calibration *embedmigration.Calibration `json:"calibration"`
		} `json:"model"`
	}
	call := func(t *testing.T, data map[string]any) (int, answer) {
		t.Helper()
		rec := manageAdmin(t, h, map[string]any{"action": "embed-migration-calibrate", "data": data})
		var a answer
		if err := json.Unmarshal(rec.Body.Bytes(), &a); err != nil {
			t.Fatalf("answer %q: %v", rec.Body.String(), err)
		}
		return rec.Code, a
	}
	stored := func(t *testing.T) *embedmigration.Calibration {
		t.Helper()
		c, err := embedmigration.ReadCalibration(ctx, pool, "cal-model")
		if err != nil {
			t.Fatal(err)
		}
		return c
	}

	t.Run("show without calibration", func(t *testing.T) {
		code, a := call(t, map[string]any{"model_key": "cal-model"})
		if code != http.StatusOK || a.Written || a.Model.Calibration != nil || a.Model.Serving == nil || *a.Model.Serving {
			t.Errorf("%d %+v, want 200, nothing written, no calibration, not serving", code, a)
		}
	})
	cal := map[string]any{"guard": map[string]any{"threshold_duplicate": 0.995, "threshold_review": 0.935,
		"types": map[string]any{"issue": map[string]any{"threshold_duplicate": 0.99, "threshold_review": 0.925}}},
		"source": "measured on the ctx corpus"}
	t.Run("write", func(t *testing.T) {
		code, a := call(t, map[string]any{"model_key": "cal-model", "calibration": cal})
		if code != http.StatusOK || !a.Written || a.Model.Calibration == nil || a.Model.Calibration.Guard.ThresholdDuplicate != 0.995 {
			t.Fatalf("%d %+v, want 200 with the calibration written", code, a)
		}
		c := stored(t)
		if c == nil || c.Guard.ThresholdReview != 0.935 || *c.Guard.Types["issue"].ThresholdReview != 0.925 || c.Source != "measured on the ctx corpus" {
			t.Errorf("stored %+v", c)
		}
	})
	for _, c := range []struct {
		name string
		data map[string]any
		code int
		msg  string
	}{
		{"review above duplicate", map[string]any{"model_key": "cal-model", "calibration": map[string]any{"guard": map[string]any{"threshold_duplicate": 0.9, "threshold_review": 0.95}}}, http.StatusBadRequest, "review threshold at most"},
		{"no guard section", map[string]any{"model_key": "cal-model", "calibration": map[string]any{"source": "x"}}, http.StatusBadRequest, "no guard section"},
		{"a misspelt key", map[string]any{"model_key": "cal-model", "calibration": map[string]any{"guard": map[string]any{"threshold_duplicate": 0.99, "threshold_review": 0.9,
			"types": map[string]any{"issue": map[string]any{"threshold_dupe": 0.5}}}}}, http.StatusBadRequest, "threshold_dupe"},
		{"no model_key", map[string]any{"calibration": cal}, http.StatusBadRequest, "model_key is required"},
		{"a type name no type can carry", map[string]any{"model_key": "cal-model", "calibration": map[string]any{"guard": map[string]any{"threshold_duplicate": 0.99, "threshold_review": 0.9,
			"types": map[string]any{"Issue": map[string]any{"threshold_review": 0.95}}}}}, http.StatusBadRequest, `"Issue" is no block type name`},
		{"an unknown model", map[string]any{"model_key": "no-such-model", "calibration": cal}, http.StatusNotFound, "not registered"},
	} {
		t.Run(c.name, func(t *testing.T) {
			code, a := call(t, c.data)
			if code != c.code || !strings.Contains(a.Error, c.msg) {
				t.Errorf("%d %q, want %d naming %q", code, a.Error, c.code, c.msg)
			}
			if s := stored(t); s == nil || s.Guard.ThresholdDuplicate != 0.995 || s.Guard.Types["Issue"].ThresholdReview != nil {
				t.Errorf("a refused request changed the stored calibration: %+v", s)
			}
		})
	}
	t.Run("a type not registered yet is written, with a warning", func(t *testing.T) {
		rec := manageAdmin(t, h, map[string]any{"action": "embed-migration-calibrate", "data": map[string]any{"model_key": "cal-model",
			"calibration": map[string]any{"guard": map[string]any{"threshold_duplicate": 0.995, "threshold_review": 0.935,
				"types": map[string]any{"chat-archive": map[string]any{"threshold_review": 0.99}}}}}})
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `no block type \"chat-archive\" is registered`) {
			t.Errorf("%d %s, want 200 with a warning naming the type", rec.Code, rec.Body.String())
		}
		if s := stored(t); s == nil || s.Guard.Types["chat-archive"].ThresholdReview == nil {
			t.Errorf("stored %+v, want the type's entry written", s)
		}
	})
	t.Run("show the serving model", func(t *testing.T) {
		stampServe(t, pool, "cal-model")
		code, a := call(t, map[string]any{"model_key": "cal-model"})
		if code != http.StatusOK || a.Written || a.Model.Serving == nil || !*a.Model.Serving || a.Model.Calibration == nil {
			t.Errorf("%d %+v, want the serving model with its calibration", code, a)
		}
	})
}

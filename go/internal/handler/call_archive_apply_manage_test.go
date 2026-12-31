package handler

// `manage call-archive-apply` (#698) through the dispatch table: who may ask,
// what may be asked, and how a run's outcome is answered.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/auth"
	"github.com/GottZ/ctx/internal/callarchive/cold"
)

type applierFunc func(q cold.ApplyRequest) (*cold.Applied, error)

func (applierFunc) Pack(context.Context, time.Time) (*cold.Result, error) { panic("not asked for") }
func (applierFunc) Drop(context.Context, time.Time) (*cold.Result, error) { panic("not asked for") }

func (f applierFunc) Apply(_ context.Context, q cold.ApplyRequest) (*cold.Applied, error) {
	return f(q)
}

func TestCallArchiveApply(t *testing.T) {
	h := NewManageHandler(nil, nil, nil, nil, nil, nil, nil, nil)
	h.ownsHome = func(http.ResponseWriter, *http.Request) bool { return true }
	server := &auth.AuthResult{IsValid: true, IsAdmin: true, HomeScope: "_global"}
	call := func(ar *auth.AuthResult, action, data string) (int, map[string]any) {
		t.Helper()
		r := httptest.NewRequest(http.MethodPost, "/api/manage", bytes.NewReader([]byte(`{"action":"`+action+`","data":`+data+`}`)))
		rec := httptest.NewRecorder()
		h.HandleManage(rec, r.WithContext(context.WithValue(r.Context(), authResultKey, ar)))
		var body map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("%s: %v: %s", data, err, rec.Body)
		}
		return rec.Code, body
	}
	const id = "01a2b067-06d4-72f3-a7fc-1097ee4cfff9"

	// Without archive.cold_dir the command is off.
	if code, body := call(server, "call-archive-apply", `{"all":true}`); code != http.StatusServiceUnavailable || body["error"] != callArchiveOffloadOff {
		t.Errorf("without a directory: %d %v", code, body)
	}
	var asked []cold.ApplyRequest
	res, err := &cold.Applied{Files: []cold.AppliedFile{}}, error(nil)
	h.SetCallArchivePacker(applierFunc(func(q cold.ApplyRequest) (*cold.Applied, error) {
		asked = append(asked, q)
		return res, err
	}))
	for _, ar := range []*auth.AuthResult{
		{IsValid: true, HomeScope: "car-a", TenantID: "t"},
		{IsValid: true, HomeScope: "car-a", TenantID: "t", TenantRole: auth.RoleAdmin},
	} {
		for _, action := range []string{"call-archive-apply", "call-archive-offline", "call-archive-store-retire"} {
			if code, _ := call(ar, action, `{"day":"2026-12-10","note":"tape"}`); code != http.StatusForbidden {
				t.Errorf("%s with a key that is no server admin's: %d, want 403", action, code)
			}
		}
	}
	for _, data := range []string{`null`, `{}`, `{"all":false}`, `{"archive_id":"x"}`, `{"day":"10.12.2026"}`, `{"day":"2026-12-10","all":true}`, `{"archive_id":"` + id + `","all":true}`,
		`{"archive_id":"` + id + `","day":"2026-12-10"}`, `{"all":true,"dry":true}`, `{"all":"yes"}`} {
		if code, body := call(server, "call-archive-apply", data); code != http.StatusBadRequest || body["error"] != callArchiveApplyHelp {
			t.Errorf("%s: %d %v, want 400 with the help", data, code, body)
		}
	}
	for _, data := range []string{`null`, `{}`, `{"note":"tape"}`, `{"day":"2026-12-10"}`, `{"day":"2026-12-10","note":" "}`, `{"day":"2026-12-10","archive_id":"` + id + `","note":"tape"}`, `{"day":"2026-12-10","note":"tape","x":1}`} {
		if code, body := call(server, "call-archive-offline", data); code != http.StatusBadRequest || body["error"] != callArchiveOfflineHelp {
			t.Errorf("%s: %d %v, want 400 with the help", data, code, body)
		}
	}
	for _, data := range []string{`null`, `{}`, `{"place":""}`, `{"place":"/archive","force":true}`, `{"place":1}`} {
		if code, body := call(server, "call-archive-store-retire", data); code != http.StatusBadRequest || body["error"] != callArchiveStoreRetireHelp {
			t.Errorf("%s: %d %v, want 400 with the help", data, code, body)
		}
	}
	if len(asked) != 0 {
		t.Fatalf("a refused request ran: %v", asked)
	}

	if code, body := call(server, "call-archive-apply", `{"all":true}`); code != http.StatusOK || body["success"] != true || len(body["files"].([]any)) != 0 {
		t.Errorf("nothing to do: %d %v", code, body)
	}
	day := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
	res.Files = []cold.AppliedFile{{RangeStart: day, RowsRemoved: 3, OrdersApplied: 2, Replaced: &cold.ReplacedFile{File: "old", Removed: true}}, {RangeStart: day, RowsRemoved: 4, OrdersOpen: 1}}
	for _, data := range []string{`{"archive_id":"` + strings.ToUpper(id) + `"}`, `{"day":"2026-12-10"}`} {
		if code, body := call(server, "call-archive-apply", data); code != http.StatusOK || body["success"] != true || body["rows_removed"] != 7.0 || body["orders_open"] != 1.0 || body["error"] != nil {
			t.Errorf("%s: %d %v", data, code, body)
		}
	}
	if len(asked) != 3 || asked[0] != (cold.ApplyRequest{}) || asked[1].Archive != id || asked[1].Day != nil || asked[2].Archive != "" || !asked[2].Day.Equal(day) {
		t.Errorf("asked for %+v", asked)
	}

	// What was not done is no success, and what was is in the answer.
	res.Files[0].Replaced.Removed = false
	res.Files[1].Refused = "it is missing"
	code, body := call(server, "call-archive-apply", `{"all":true}`)
	text, _ := body["error"].(string)
	if code != http.StatusConflict || body["success"] != false || len(body["files"].([]any)) != 2 || !strings.Contains(text, "2 of 2 files") || !strings.Contains(text, "2026-12-10: it is missing") || !strings.Contains(text, "old, holds the rows") {
		t.Errorf("not done: %d %v", code, body)
	}
	res, err = nil, &cold.Refusal{Reason: "no such file"}
	if code, body := call(server, "call-archive-apply", `{"all":true}`); code != http.StatusConflict || body["error"] != "no such file" {
		t.Errorf("a refusal: %d %v, want 409 with the reason", code, body)
	}
	err = errors.New("the database is gone")
	if code, body := call(server, "call-archive-apply", `{"all":true}`); code != http.StatusInternalServerError || strings.Contains(body["error"].(string), "database is gone") {
		t.Errorf("a failure: %d %v, want 500 without the text", code, body)
	}
}

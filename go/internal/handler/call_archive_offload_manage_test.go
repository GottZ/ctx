package handler

// `manage call-archive-offload` (#698) through the dispatch table: who may
// ask, what may be asked, and how a run's outcome is answered.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/auth"
	"github.com/GottZ/ctx/internal/callarchive/cold"
)

type packerFunc func(day time.Time, drop bool) (*cold.Result, error)

func (f packerFunc) Pack(_ context.Context, day time.Time) (*cold.Result, error) {
	return f(day, false)
}

func (f packerFunc) Drop(_ context.Context, day time.Time) (*cold.Result, error) {
	return f(day, true)
}

func (packerFunc) Apply(context.Context, cold.ApplyRequest) (*cold.Applied, error) {
	return nil, errors.New("not asked for")
}

func TestCallArchiveOffload(t *testing.T) {
	h := NewManageHandler(nil, nil, nil, nil, nil, nil, nil, nil)
	h.ownsHome = func(http.ResponseWriter, *http.Request) bool { return true }
	server := &auth.AuthResult{IsValid: true, IsAdmin: true, HomeScope: "_global"}
	call := func(ar *auth.AuthResult, data string) (int, map[string]any) {
		t.Helper()
		r := httptest.NewRequest(http.MethodPost, "/api/manage", bytes.NewReader([]byte(`{"action":"call-archive-offload","data":`+data+`}`)))
		rec := httptest.NewRecorder()
		h.HandleManage(rec, r.WithContext(context.WithValue(r.Context(), authResultKey, ar)))
		var body map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("%s: %v: %s", data, err, rec.Body)
		}
		return rec.Code, body
	}
	const good = `{"day":"2026-12-10","drop":false}`

	// Without archive.cold_dir the command is off.
	if code, body := call(server, good); code != http.StatusServiceUnavailable || body["error"] != callArchiveOffloadOff {
		t.Errorf("without a directory: %d %v", code, body)
	}
	var asked []time.Time
	var dropped int
	var res *cold.Result
	var err error
	h.SetCallArchivePacker(packerFunc(func(day time.Time, drop bool) (*cold.Result, error) {
		asked = append(asked, day)
		if drop {
			dropped++
		}
		return res, err
	}))
	for _, ar := range []*auth.AuthResult{
		{IsValid: true, HomeScope: "car-a", TenantID: "t"},
		{IsValid: true, HomeScope: "car-a", TenantID: "t", TenantRole: auth.RoleAdmin},
	} {
		if code, _ := call(ar, good); code != http.StatusForbidden {
			t.Errorf("a key that is no server admin's: %d, want 403", code)
		}
	}
	for _, data := range []string{`null`, `{}`, `{"drop":false}`, `{"day":"10.12.2026"}`, `{"day":"2026-12-10T00:00:00Z"}`, `{"day":"2026-02-30"}`,
		`{"day":"2026-12-10","dorp":false}`, `{"day":"2026-12-10","drop":"no"}`} {
		if code, body := call(server, data); code != http.StatusBadRequest || body["error"] != callArchiveOffloadHelp {
			t.Errorf("%s: %d %v, want 400 with the help", data, code, body)
		}
	}
	if len(asked) != 0 {
		t.Fatalf("a refused request packed %v", asked)
	}

	res = &cold.Result{File: "f", Rows: 7}
	for _, data := range []string{good, `{"day":"2026-12-10"}`} {
		code, body := call(server, data)
		archive, _ := body["archive"].(map[string]any)
		if code != http.StatusOK || body["success"] != true || archive["file"] != "f" || archive["rows"] != 7.0 {
			t.Errorf("%s: %d %v", data, code, body)
		}
	}
	if want := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC); len(asked) != 2 || !asked[0].Equal(want) || dropped != 0 {
		t.Errorf("asked for %v (%d drops), want %s", asked, dropped, want)
	}
	if code, body := call(server, `{"day":"2026-12-10","drop":true}`); code != http.StatusOK || body["success"] != true || dropped != 1 || len(asked) != 3 {
		t.Errorf("drop: %d %v, %d drops, asked for %v", code, body, dropped, asked)
	}
	res, err = nil, &cold.Refusal{Reason: "no rows"}
	if code, body := call(server, good); code != http.StatusConflict || body["error"] != "no rows" {
		t.Errorf("a refusal: %d %v, want 409 with the reason", code, body)
	}
	err = errors.New("the database is gone")
	if code, body := call(server, good); code != http.StatusInternalServerError || strings.Contains(body["error"].(string), "database is gone") {
		t.Errorf("a failure: %d %v, want 500 without the text", code, body)
	}
	// Of a day that is owed a file the answer says so, and the log has the cause as ever.
	var log bytes.Buffer
	before := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&log, nil)))
	defer slog.SetDefault(before)
	err = &cold.StaysError{Err: err}
	code, body := call(server, good)
	if says, _ := body["error"].(string); code != http.StatusInternalServerError || !strings.Contains(says, "The day stays in the table until a file of it has been checked") || !strings.Contains(says, "the log says why") || strings.Contains(says, "database is gone") {
		t.Errorf("a failure of a day that stays: %d %v", code, body)
	}
	if line := log.String(); !strings.Contains(line, "level=ERROR") || !strings.Contains(line, "the database is gone") || !strings.Contains(line, "request_id") {
		t.Errorf("the log: %s", line)
	}
}

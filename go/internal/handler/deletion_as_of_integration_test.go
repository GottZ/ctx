//go:build integration

package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/auth"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// TestADeletionTakesATime: clear, purge and tenant-delete answer up to when they took
// rows, take that time to be run again, and refuse one that has not come yet or a name
// that is misspelt, before anything is deleted.
func TestADeletionTakesATime(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	h := NewManageHandler(pool, nil, nil, nil, nil, nil, nil, nil)
	server := &auth.AuthResult{IsValid: true, IsAdmin: true, HomeScope: "_global"}
	call := func(action, id string, data map[string]any) (int, map[string]any) {
		t.Helper()
		raw, _ := json.Marshal(map[string]any{"action": action, "id": id, "data": data})
		r := httptest.NewRequest(http.MethodPost, "/api/manage", bytes.NewReader(raw))
		r = r.WithContext(context.WithValue(r.Context(), authResultKey, server))
		rec := httptest.NewRecorder()
		h.HandleManage(rec, r)
		var body map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &body)
		return rec.Code, body
	}
	for action, data := range map[string]map[string]any{
		"call-archive-clear": {"scope": "dat-x"},
		"purge":              {"scope": "dat-x", "confirm_blocks": 0},
		"tenant-delete":      {},
	} {
		t.Run(action, func(t *testing.T) {
			tn, err := store.CreateTenant(ctx, pool, "dat", "dat")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := store.AssignTenantScope(ctx, pool, tn.ID, "dat-x", nil); err != nil {
				t.Fatal(err)
			}
			row := func() {
				t.Helper()
				if _, err := pool.Exec(ctx, `INSERT INTO context_call_archive (created_at, pipeline, scopes, stored_bytes) VALUES (clock_timestamp(), 'pk', '{dat-x}', 0)`); err != nil {
					t.Fatal(err)
				}
			}
			rows := func() (n int) {
				t.Helper()
				if err := pool.QueryRow(ctx, `SELECT count(*) FROM context_call_archive WHERE scopes = '{dat-x}'`).Scan(&n); err != nil {
					t.Fatal(err)
				}
				return n
			}
			with := func(key string, v any) map[string]any {
				d := map[string]any{key: v}
				for k, v := range data {
					d[k] = v
				}
				return d
			}
			row()
			time.Sleep(2 * time.Millisecond) // an id is of its millisecond
			between := time.Now()
			row()
			for _, d := range []map[string]any{with("as_of", time.Now().Add(time.Hour)), with("asof", between)} {
				if code, body := call(action, tn.ID, d); code != http.StatusBadRequest || rows() != 2 {
					t.Fatalf("%v: %d %v, %d rows left", d, code, body, rows())
				}
			}
			code, body := call(action, tn.ID, with("as_of", between))
			want := map[string]int{"tenant-delete": 0}[action]
			if action != "tenant-delete" {
				want = 1
			}
			got, err := time.Parse(time.RFC3339Nano, body["as_of"].(string))
			if code != http.StatusOK || err != nil || got.Sub(between).Abs() > time.Microsecond || rows() != want {
				t.Fatalf("%d %v, %d rows left, want %d", code, body, rows(), want)
			}
			if action == "tenant-delete" {
				return
			}
			if code, body = call(action, tn.ID, data); code != http.StatusOK || rows() != 0 || body["as_of"] == nil {
				t.Fatalf("up to now: %d %v, %d rows left", code, body, rows())
			}
			if err := store.PruneTenant(ctx, pool, tn.ID, store.AuditStamp{}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

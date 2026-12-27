//go:build integration

package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/auth"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// asOfCall runs a manage action.
func asOfCall(t *testing.T, h *ManageHandler, ar *auth.AuthResult) func(action, id string, data map[string]any) (int, map[string]any) {
	return func(action, id string, data map[string]any) (int, map[string]any) {
		t.Helper()
		raw, _ := json.Marshal(map[string]any{"action": action, "id": id, "data": data})
		r := httptest.NewRequest(http.MethodPost, "/api/manage", bytes.NewReader(raw))
		r = r.WithContext(context.WithValue(r.Context(), authResultKey, ar))
		rec := httptest.NewRecorder()
		h.HandleManage(rec, r)
		var body map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &body)
		return rec.Code, body
	}
}

// TestADeletionTakesATime: clear, purge and tenant-delete answer up to when they took
// rows, take that time to be run again, and refuse one that has not come yet, one that is
// null or empty, and a name that is misspelt, before anything is deleted.
func TestADeletionTakesATime(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	h := NewManageHandler(pool, nil, nil, nil, nil, nil, nil, nil)
	server := &auth.AuthResult{IsValid: true, IsAdmin: true, HomeScope: "_global"}
	call := asOfCall(t, h, server)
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
			for _, d := range []map[string]any{with("as_of", time.Now().Add(time.Hour)), with("asof", between), with("as_of", nil), with("as_of", "")} {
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

// TestADeletionSaysWhatItsTimeLeft: a deletion that was given a time says in its answer and
// in the log what it left because it came after that time, of the table and of the files.
// So a time that is too early does not look like a success that found nothing. Without a
// time neither says anything new.
func TestADeletionSaysWhatItsTimeLeft(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	call := asOfCall(t, NewManageHandler(pool, nil, nil, nil, nil, nil, nil, nil), &auth.AuthResult{IsValid: true, IsAdmin: true, HomeScope: "_global"})
	var log bytes.Buffer
	before := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&log, nil)))
	t.Cleanup(func() { slog.SetDefault(before) })
	day := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	const purgeAll, purgeSome = "the purge of the scope", "the purge of a category"
	// The scope has a block of the category and one of another, a blob, a row that shows the
	// first block and two that show none, all of today, and three rows without a block in a
	// file of the day, begun an hour after it.
	for _, tc := range []struct {
		name, at string
		left     map[string]any // nil: nothing is said
		matched  float64        // the files that an order names
	}{
		{"call-archive-clear", "2020-01-01T00:00:00Z", map[string]any{"call_archive": 3.0, "cold_archives": 1.0}, 0},
		{"call-archive-clear", "2026-12-10T12:00:00Z", map[string]any{"call_archive": 3.0, "cold_archives": 1.0}, 1},
		{"call-archive-clear", "2026-12-12T00:00:00Z", map[string]any{"call_archive": 3.0, "cold_archives": 0.0}, 1},
		// After its last row, before it was begun: a call that took long can be in it.
		{"call-archive-clear", "2026-12-11T00:30:00Z", map[string]any{"call_archive": 3.0, "cold_archives": 1.0}, 1},
		{"call-archive-clear", "", nil, 1},
		{purgeAll, "2020-01-01T00:00:00Z", map[string]any{"blocks": 2.0, "blobs": 1.0, "call_archive": 2.0, "cold_archives": 1.0}, 1},
		{purgeAll, "2026-12-12T00:00:00Z", map[string]any{"blocks": 2.0, "blobs": 1.0, "call_archive": 2.0, "cold_archives": 0.0}, 1},
		{purgeAll, "", nil, 1},
		{purgeSome, "2020-01-01T00:00:00Z", map[string]any{"blocks": 1.0, "blobs": 0.0, "call_archive": 0.0, "cold_archives": 0.0}, 0},
		{purgeSome, "", nil, 0},
		{"tenant-delete", "2020-01-01T00:00:00Z", map[string]any{"cold_archives": 1.0}, 0},
		{"tenant-delete", "2026-12-12T00:00:00Z", map[string]any{"cold_archives": 0.0}, 1},
		{"tenant-delete", "", nil, 1},
	} {
		t.Run(tc.name+", up to "+tc.at, func(t *testing.T) {
			for _, table := range []string{"erasure_targets", "erasures", "cold", ""} {
				exec(`TRUNCATE context_call_archive` + map[bool]string{true: "_"}[table != ""] + table + ` CASCADE`)
			}
			tn, err := store.CreateTenant(ctx, pool, "dal", "dal")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = store.PruneTenant(ctx, pool, tn.ID, store.AuditStamp{}) })
			if _, err := store.AssignTenantScope(ctx, pool, tn.ID, "dal-x", nil); err != nil {
				t.Fatal(err)
			}
			var block string
			if err := pool.QueryRow(ctx, `INSERT INTO context_blocks (category, title, content, scope) VALUES ('learnings', 'dal', 'x', 'dal-x') RETURNING id::text`).Scan(&block); err != nil {
				t.Fatal(err)
			}
			exec(`INSERT INTO context_blocks (category, title, content, scope) VALUES ('reference', 'dal', 'x', 'dal-x')`)
			exec(`INSERT INTO context_blobs (category, title, filename, mime_type, data, file_size, scope) VALUES ('learnings', 'dal', 'f', 'text/plain', 'x', 1, 'dal-x')`)
			exec(`INSERT INTO context_call_archive (created_at, pipeline, scopes, block_ids, stored_bytes) SELECT clock_timestamp(), 'pk', '{dal-x}', b.ids, 0 FROM (VALUES (NULL::uuid[]), (NULL), (ARRAY[$1::uuid])) AS b(ids)`, block)
			testdb.PutColdFile(t, pool, testdb.ColdFile{Day: day, State: "cold", Scopes: map[string]map[string]int64{"dal-x": {tn.ID: 3}}, WithoutBlocks: 3})
			exec(`UPDATE context_call_archive_cold SET id = uuidv7($1::timestamptz - clock_timestamp())`, day.Add(25*time.Hour))
			data := map[string]any{}
			if tc.at != "" {
				data["as_of"] = tc.at
			}
			action, id := tc.name, ""
			switch tc.name {
			case "call-archive-clear":
				data["scope"] = "dal-x"
			case "tenant-delete":
				id = tn.ID
			default:
				action, data["scope"] = "purge", "dal-x"
				if tc.name == purgeSome {
					data["category"] = "learnings"
				}
				_, dry := call(action, id, data)
				if got := dry["left_by_as_of"]; !reflect.DeepEqual(got, any(tc.left)) && (tc.left != nil || got != nil) {
					t.Errorf("the dry run says that %v is left, want %v", got, tc.left)
				}
				data["confirm_blocks"] = dry["confirm_blocks"]
			}
			log.Reset()
			code, body := call(action, id, data)
			left, said := body["left_by_as_of"]
			if code != http.StatusOK || said != (tc.left != nil) || said && !reflect.DeepEqual(left, any(tc.left)) {
				t.Errorf("%d, %v is left, want %v: %v", code, left, tc.left, body)
			}
			if cold, _ := body["cold_archives"].(map[string]any); cold["matched"] != tc.matched {
				t.Errorf("cold_archives %v, want %v matched", cold, tc.matched)
			}
			line := log.String()
			if strings.Contains(line, "left_by_as_of") != said || !strings.Contains(line, "dal-x") {
				t.Errorf("the log: %s", line)
			}
			for what, n := range tc.left {
				if !strings.Contains(line, fmt.Sprintf("%s:%v", what, n)) {
					t.Errorf("the log does not say %s:%v: %s", what, n, line)
				}
			}
		})
	}
}

// TestWhatItsTimeLeftCannotBeCounted (L6 of the review of #929): the deletion stands, and
// its answer says null of what it left, not a number that nobody has counted.
func TestWhatItsTimeLeftCannotBeCounted(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	call := asOfCall(t, NewManageHandler(pool, nil, nil, nil, nil, nil, nil, nil), &auth.AuthResult{IsValid: true, IsAdmin: true, HomeScope: "_global"})
	var log bytes.Buffer
	before := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&log, nil)))
	t.Cleanup(func() { slog.SetDefault(before) })
	testdb.PutColdFile(t, pool, testdb.ColdFile{Day: time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)}) // without one a purge asks no further
	// The time that a file was begun is asked for by this count alone.
	if _, err := pool.Exec(ctx, `ALTER TABLE context_call_archive_cold RENAME COLUMN packed_at TO not_there`); err != nil {
		t.Fatal(err)
	}
	for action, data := range map[string]map[string]any{
		"call-archive-clear": {"scope": "dan-x"},
		"purge":              {"scope": "dan-x", "confirm_blocks": 0},
		"tenant-delete":      {},
	} {
		t.Run(action, func(t *testing.T) {
			tn, err := store.CreateTenant(ctx, pool, "dan", "dan")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = store.PruneTenant(ctx, pool, tn.ID, store.AuditStamp{}) })
			if _, err := store.AssignTenantScope(ctx, pool, tn.ID, "dan-x", nil); err != nil {
				t.Fatal(err)
			}
			if _, err := pool.Exec(ctx, `INSERT INTO context_call_archive (created_at, pipeline, scopes, stored_bytes) VALUES (clock_timestamp(), 'pk', '{dan-x}', 0)`); err != nil {
				t.Fatal(err)
			}
			data["as_of"] = time.Now()
			log.Reset()
			code, body := call(action, tn.ID, data)
			left, said := body["left_by_as_of"]
			if code != http.StatusOK || !said || left != nil {
				t.Errorf("%d, left_by_as_of %v (there: %v), want null: %v", code, left, said, body)
			}
			if !strings.Contains(log.String(), "what a deletion left for the time it was given could not be counted") {
				t.Errorf("no warning: %s", log.String())
			}
			var rows int
			if err := pool.QueryRow(ctx, `SELECT count(*) FROM context_call_archive WHERE scopes = '{dan-x}'`).Scan(&rows); err != nil || rows != 0 {
				t.Errorf("%d rows are left, %v", rows, err)
			}
		})
	}
}

// TestAClearOfATenantWithoutAScope (L4 of the review of #929): there was nothing to count,
// and nothing is left. null would say that it could not be counted.
func TestAClearOfATenantWithoutAScope(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	call := asOfCall(t, NewManageHandler(pool, nil, nil, nil, nil, nil, nil, nil), &auth.AuthResult{IsValid: true, IsAdmin: true, HomeScope: "_global"})
	tn, err := store.CreateTenant(ctx, pool, "dao", "dao")
	if err != nil {
		t.Fatal(err)
	}
	for _, at := range []string{"", "2020-01-01T00:00:00Z"} {
		data := map[string]any{"tenant_id": tn.ID}
		want := map[string]any{"success": true, "action": "call-archive-clear", "scopes": nil, "deleted": 0.0, "cold_archives": map[string]any{"matched": 0.0, "pending": 0.0, "unpublished": 0.0}}
		if at != "" {
			data["as_of"], want["left_by_as_of"] = at, map[string]any{"call_archive": 0.0, "cold_archives": 0.0}
		}
		if code, body := call("call-archive-clear", "", data); code != http.StatusOK || !reflect.DeepEqual(body, want) {
			t.Errorf("up to %q: %d %v, want %v", at, code, body, want)
		}
	}
}

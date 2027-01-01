//go:build integration

// `manage call-archive-report` (#698) through the dispatch table: who may ask,
// what a question may look like, and the answer's shape; and the field
// cold_archives in the answers of the deletions.
//
//	go test -tags=integration ./internal/handler/ -run TestCallArchiveReport -count=1 -v
package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/auth"
	"github.com/GottZ/ctx/internal/callarchive"
	"github.com/GottZ/ctx/internal/callarchive/record"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

func TestCallArchiveReport(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	h := NewManageHandler(pool, nil, nil, nil, nil, nil, nil, nil)
	tn, err := store.CreateTenant(ctx, pool, "car", "car")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.AssignTenantScope(ctx, pool, tn.ID, "car-a", nil); err != nil {
		t.Fatal(err)
	}
	block, err := store.UpsertBlock(ctx, pool, "learnings", "car block", "content", nil, nil, "car-a", true, store.SensitivityWrite{}, "")
	if err != nil {
		t.Fatal(err)
	}
	server := &auth.AuthResult{IsValid: true, IsAdmin: true, HomeScope: "_global"}
	tenantAdmin := &auth.AuthResult{IsValid: true, ApiKeyID: "00000000-0000-0000-0000-00000000c0a1", HomeScope: "car-a", TenantID: tn.ID, TenantRole: auth.RoleAdmin}
	call := func(ar *auth.AuthResult, action, id string, data any) (int, map[string]any) {
		t.Helper()
		raw, err := json.Marshal(map[string]any{"action": action, "id": id, "data": data})
		if err != nil {
			t.Fatal(err)
		}
		r := httptest.NewRequest(http.MethodPost, "/api/manage", bytes.NewReader(raw))
		r = r.WithContext(context.WithValue(r.Context(), authResultKey, ar))
		rec := httptest.NewRecorder()
		h.HandleManage(rec, r)
		var body map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("%s: %v: %s", action, err, rec.Body.String())
		}
		return rec.Code, body
	}
	day := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
	file := testdb.PutColdFile(t, pool, testdb.ColdFile{Day: day, State: "cold", Scopes: map[string]map[string]int64{"car-a": {tn.ID: 3}},
		Blocks: []string{block.ID}, WithoutBlocks: 1, WithoutLog: 3})

	// A tenant admin does not get it, not even for its own tenant.
	if code, body := call(tenantAdmin, "call-archive-report", "", map[string]any{"tenant_id": tn.ID}); code != http.StatusForbidden || body["report"] != nil {
		t.Errorf("a tenant admin: %d %v, want 403", code, body)
	}
	for _, data := range []any{nil, map[string]any{}, map[string]any{"tenant": tn.ID}, map[string]any{"tenant_id": "car"}, map[string]any{"scope": ""},
		map[string]any{"scope": []any{"car-a", nil}}, map[string]any{"block_id": []string{}}, map[string]any{"scope": 3},
		map[string]any{"since": "2026-12-10T00:00:00Z", "until": "2026-12-10T00:00:00Z"}} {
		if code, body := call(server, "call-archive-report", "", data); code != http.StatusBadRequest || body["error"] != callArchiveReportHelp {
			t.Errorf("%v: %d %v, want 400 with the help", data, code, body)
		}
	}
	// One value or a list of them, ids in any spelling PostgreSQL reads.
	for _, data := range []any{map[string]any{"scope": "car-a"}, map[string]any{"scope": []string{"car-x", "car-a"}, "api_key_id": nil},
		map[string]any{"tenant_id": strings.ToUpper(tn.ID)}, map[string]any{"block_id": block.ID}, map[string]any{"since": "2026-12-10T12:00:00+01:00"}} {
		code, body := call(server, "call-archive-report", "", data)
		report, _ := body["report"].(map[string]any)
		files, _ := report["files"].([]any)
		if code != http.StatusOK || len(files) != 1 || files[0].(map[string]any)["id"] != file || report["files_for_access"] != 1.0 {
			t.Errorf("%v: %d %v, want the file", data, code, body)
		}
	}
	code, body := call(server, "call-archive-report", "", map[string]any{"api_key_id": tenantAdmin.ApiKeyID})
	report, _ := body["report"].(map[string]any)
	if out, _ := report["not_excluded"].([]any); code != http.StatusOK || len(out) != 1 || len(report["files"].([]any)) != 0 {
		t.Errorf("a key the file does not know: %d %v, want it among those not excluded", code, body)
	}

	// A stopped run's file, with what the janitor of this instance knows of it, and one
	// that it has not looked at.
	const known, unknown = "00000000-0000-0000-0000-0000000000a1", "00000000-0000-0000-0000-0000000000a2"
	for i, attempt := range []string{known, unknown} {
		if _, err := pool.Exec(ctx, `INSERT INTO context_call_archive_cold (id, range_start, range_end, state, attempt) VALUES (uuidv7(), $1, $1::timestamptz + interval '1 day', 'packing', $2::uuid)`, day.AddDate(0, 0, i+1), attempt); err != nil {
			t.Fatal(err)
		}
	}
	rows, only := 12, 5
	run, stop := context.WithCancel(ctx)
	janitor := record.New(record.Options{Tidy: func(context.Context) (map[string]callarchive.KeptFile, error) {
		return map[string]callarchive.KeptFile{known: {File: "f.ctxarc", Reason: "5 of its 12 rows are nowhere else", Rows: &rows, RowsOnlyHere: &only, CheckedAt: day}}, nil
	}})
	record.Install(janitor)
	defer record.Install(nil)
	go func() {
		for janitor.Stats().LastJanitor == nil {
			time.Sleep(time.Millisecond)
		}
		stop()
	}()
	janitor.Run(run)
	_, body = call(server, "call-archive-report", "", map[string]any{"scope": "car-a"})
	report, _ = body["report"].(map[string]any)
	if got, err := json.Marshal(report["unpublished_files"]); err != nil || strings.Count(string(got), `"attempt"`) != 2 || strings.Count(string(got), `"kept"`) != 1 ||
		!strings.Contains(string(got), `"attempt":"`+known+`","kept":{"checked_at":"2026-12-10T00:00:00Z","file":"f.ctxarc","reason":"5 of its 12 rows are nowhere else","rows":12,"rows_only_here":5}`) {
		t.Errorf("unpublished_files %s", got)
	}

	// Every day that waits for its packing, one that is cleared with them, with what this
	// instance can do about it. Not one outside of the question.
	owed := day.AddDate(0, 0, 5)
	for _, at := range []time.Time{owed, day.AddDate(0, 0, -1), day.AddDate(0, 0, 8)} {
		testdb.PutColdFile(t, pool, testdb.ColdFile{Day: at, State: "packing"})
		if _, err := pool.Exec(ctx, `INSERT INTO context_call_archive (created_at, pipeline, scopes) VALUES ($1, 'car', '{car-b}')`, at.Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
	const cannot, command = "this instance has no archive.cold_dir", `ctx manage call-archive-offload '' '{"day":"2026-12-15","drop":false}'`
	for _, directory := range []bool{false, true} {
		if directory {
			h.SetCallArchivePacker(packerFunc(nil))
			defer h.SetCallArchivePacker(nil)
		}
		_, body = call(server, "call-archive-report", "", map[string]any{"scope": "car-a", "since": day.AddDate(0, 0, 1), "until": day.AddDate(0, 0, 7)})
		report, _ = body["report"].(map[string]any)
		days, _ := report["owed_days"].([]any)
		if len(days) != 3 {
			t.Fatalf("owed_days %v, want three", report["owed_days"])
		}
		first, last := days[0].(map[string]any), days[2].(map[string]any)
		if why, _ := first["reason"].(string); first["attempt"] != known || !strings.Contains(why, "f.ctxarc") || !strings.Contains(why, "5 of its 12 rows") ||
			!strings.Contains(why, "can be the only copy: look at it") || !strings.Contains(why, "in the table again, pack the day again") || strings.Contains(why, "nothing is left") {
			t.Errorf("the day of the file that stays: %v", first)
		}
		if why, _ := last["reason"].(string); last["day"] != "2026-12-15T00:00:00Z" || last["attempt"] != nil || !strings.Contains(why, command) || strings.Contains(why, cannot) == directory {
			t.Errorf("with a directory %v: %v", directory, last)
		}
	}

	// The deletions say how many files they reach, and how many orders are to be copied: with
	// a place in the catalog, whether this instance has the directory or not.
	want := func(what string, body map[string]any, matched, pending float64, orders any) {
		t.Helper()
		cold, _ := body["cold_archives"].(map[string]any)
		if cold["matched"] != matched || cold["pending"] != pending || cold["orders_not_copied"] != orders {
			t.Errorf("%s: cold_archives %v, want %v matched, %v pending and %v orders (%v)", what, body["cold_archives"], matched, pending, orders, body)
		}
	}
	if _, err := pool.Exec(ctx, `INSERT INTO context_call_archive_stores (id, place, retired_at) VALUES (gen_random_uuid(), '/mnt/was', now())`); err != nil {
		t.Fatal(err)
	}
	_, body = call(tenantAdmin, "purge", "", map[string]any{"scope": "car-a", "category": "learnings"})
	want("the dry run of a purge", body, 1, 0, nil)
	_, body = call(tenantAdmin, "call-archive-clear", "", map[string]any{"scope": "car-a"})
	want("a clear beside a place that is retired", body, 1, 1, nil)
	copies := func(context.Context) (record.CopiedOrders, error) { return record.CopiedOrders{}, nil }
	record.Install(record.New(record.Options{CopyOrders: copies}))
	_, body = call(tenantAdmin, "purge", "", map[string]any{"scope": "car-a", "category": "learnings"})
	want("a dry run with a directory", body, 1, 1, nil)
	_, body = call(tenantAdmin, "purge", "", map[string]any{"scope": "car-a", "category": "learnings", "confirm_blocks": 1})
	want("a purge with a directory", body, 1, 1, 1.0)
	record.Install(nil)
	if err := store.IntendArchiveStore(ctx, pool, "/mnt/is"); err != nil { // another ctxd has it, and nothing could open it yet
		t.Fatal(err)
	}
	// An earlier run of the same delete had its own answer.
	if _, err := pool.Exec(ctx, `INSERT INTO context_call_archive_erasures (deletion_id, reason, covers, scopes, as_of, tenant_id) VALUES (uuidv7(interval '-1 hour'), 'tenant_delete', 'scopes', '{car-a}', now(), $1::uuid)`, tn.ID); err != nil {
		t.Fatal(err)
	}
	_, body = call(server, "tenant-delete", tn.ID, nil)
	var given float64
	if err := pool.QueryRow(ctx, `SELECT count(*) - 1 FROM context_call_archive_erasures WHERE reason = 'tenant_delete' AND tenant_id = $1::uuid`, tn.ID).Scan(&given); err != nil || given < 1 {
		t.Fatalf("the delete of the tenant gave %v orders (%v)", given, err)
	}
	want("the delete of the tenant", body, 1, 1, given)

	var actors int
	if err := pool.QueryRow(ctx, `SELECT count(*)::int FROM context_call_archive_erasures WHERE actor_key_id = $1::uuid AND reason IN ('clear', 'purge')`, tenantAdmin.ApiKeyID).Scan(&actors); err != nil || actors != 2 {
		t.Errorf("%d orders name who asked (%v), want the clear's and the purge's", actors, err)
	}
}

// TestCallArchiveOffline: a file that an operator has put away is reported with
// the note, unreachable, with its orders open.
func TestCallArchiveOffline(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	h := NewManageHandler(pool, nil, nil, nil, nil, nil, nil, nil)
	day := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
	id := testdb.PutColdFile(t, pool, testdb.ColdFile{Day: day, State: "cold", Scopes: map[string]map[string]int64{"car-a": {"": 3}}})
	testdb.PutColdFile(t, pool, testdb.ColdFile{Day: day.AddDate(0, 0, 1), State: "empty"})
	if _, err := pool.Exec(ctx, `WITH s AS (INSERT INTO context_call_archive_stores (id, place) VALUES (gen_random_uuid(), '/mnt/x') RETURNING id)
	  INSERT INTO context_call_archive_copies (archive_id, generation, store_id, file_name, file_bytes, file_sha256, state) SELECT c.id, c.generation, s.id, c.range_start::text, 1, sha256(''), 'present' FROM s, context_call_archive_cold c`); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ClearCallArchive(ctx, pool, store.ArchiveClear{Scopes: []string{"car-a"}, Stamp: store.APIStamp("", "r")}); err != nil {
		t.Fatal(err)
	}
	call := func(data string) (int, map[string]any) {
		t.Helper()
		r := httptest.NewRequest(http.MethodPost, "/api/manage", strings.NewReader(`{"action":"call-archive-offline","data":`+data+`}`))
		rec := httptest.NewRecorder()
		h.HandleManage(rec, r.WithContext(context.WithValue(r.Context(), authResultKey, &auth.AuthResult{IsValid: true, IsAdmin: true, HomeScope: "_global"})))
		var body map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("%v: %s", err, rec.Body)
		}
		return rec.Code, body
	}
	if code, body := call(`{"day":"2026-12-11","note":"tape 3"}`); code != http.StatusConflict {
		t.Errorf("a day without a file: %d %v", code, body)
	}
	for _, data := range []string{`{"day":"2026-12-10","note":"tape 2"}`, `{"archive_id":"` + id + `","note":" tape 3 "}`} {
		code, body := call(data)
		files, _ := body["files"].([]any)
		if code != http.StatusOK || body["success"] != true || len(files) != 1 || files[0].(map[string]any)["id"] != id || files[0].(map[string]any)["orders_open"] != 1.0 {
			t.Errorf("%s: %d %v", data, code, body)
		}
	}
	report, err := store.ReportCallArchive(ctx, pool, store.ArchiveQuestion{Scopes: []string{"car-a"}})
	if err != nil || len(report.Files) != 1 || report.Erasure != 1 {
		t.Fatalf("%+v %v", report, err)
	}
	if f := report.Files[0]; f.Reachable || f.Copies[0].State != "offline" || *f.Copies[0].Note != "tape 3" || len(f.Erasures) != 1 {
		t.Errorf("the report: %+v", f)
	}
	var others int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM context_call_archive_copies WHERE state = 'present'`).Scan(&others); err != nil || others != 1 {
		t.Errorf("%d other files are as they were (%v), want 1", others, err)
	}
}

// TestCallArchiveStoreRetire: the answers of the one command that takes a directory of the
// call archive's files out of the catalog. It names what the place is needed for, and needs
// no archive.cold_dir itself.
func TestCallArchiveStoreRetire(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	h := NewManageHandler(pool, nil, nil, nil, nil, nil, nil, nil)
	id := testdb.PutColdFile(t, pool, testdb.ColdFile{Day: time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC), State: "cold"})
	if _, err := pool.Exec(ctx, `WITH s AS (INSERT INTO context_call_archive_stores (id, place) VALUES (gen_random_uuid(), '/mnt/x') RETURNING id)
	  INSERT INTO context_call_archive_copies (archive_id, generation, store_id, file_name, file_bytes, file_sha256, state) SELECT c.id, c.generation, s.id, 'the file', 1, sha256(''), 'present' FROM s, context_call_archive_cold c`); err != nil {
		t.Fatal(err)
	}
	call := func(place string) (int, map[string]any) {
		t.Helper()
		r := httptest.NewRequest(http.MethodPost, "/api/manage", strings.NewReader(`{"action":"call-archive-store-retire","data":{"place":"`+place+`"}}`))
		rec := httptest.NewRecorder()
		h.HandleManage(rec, r.WithContext(context.WithValue(r.Context(), authResultKey, &auth.AuthResult{IsValid: true, IsAdmin: true, HomeScope: "_global"})))
		var body map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("%v: %s", err, rec.Body)
		}
		return rec.Code, body
	}
	code, body := call("/mnt/x")
	use, _ := body["in_use"].(map[string]any)
	files, _ := use["files"].([]any)
	if code != http.StatusConflict || body["success"] != false || len(files) != 1 || files[0].(map[string]any)["id"] != id || files[0].(map[string]any)["file"] != "the file" ||
		fmt.Sprint(use["attempts"], use["instances"], use["orders_open"]) != "[] [] 0" || !strings.HasPrefix(body["error"].(string), "/mnt/x is not retired: it has 1 files") {
		t.Errorf("a place with a file: %d %v", code, body)
	}
	if code, body := call("/mnt/y"); code != http.StatusConflict || !strings.HasSuffix(body["error"].(string), ": /mnt/y") {
		t.Errorf("a place nobody knows: %d %v", code, body)
	}
	if _, err := pool.Exec(ctx, `UPDATE context_call_archive_cold SET state = 'expired'`); err != nil {
		t.Fatal(err)
	}
	if code, body := call("/mnt/x"); code != http.StatusOK || body["success"] != true || body["place"] != "/mnt/x" || body["retired_at"] == nil {
		t.Errorf("a place that is needed for nothing: %d %v", code, body)
	}
	if code, _ := call("/mnt/x"); code != http.StatusConflict {
		t.Errorf("asked again: %d", code)
	}
}

// TestCallArchiveStoreRetireWhileTheCatalogIsHeld: another transaction keeps the command from
// a table of the catalog for longer than it waits: from that of the places by a write, from
// one that the command only reads by a lock that keeps readers out, as a migration takes. The
// answer says so and to ask again, and nothing is retired. Once that transaction is over, the
// same request retires the place.
func TestCallArchiveStoreRetireWhileTheCatalogIsHeld(t *testing.T) {
	const locked = `LOCK TABLE context_call_archive_%s IN ACCESS EXCLUSIVE MODE`
	for name, c := range map[string]struct {
		holds string
		asks  string // the holder, while the command waits for it: a deadlock
		log   string
	}{
		"a write to the places":         {holds: `INSERT INTO context_call_archive_stores (id, place) VALUES (gen_random_uuid(), '/mnt/y')`, log: "SQLSTATE 55P03"},
		"the days":                      {holds: fmt.Sprintf(locked, "cold"), log: "SQLSTATE 55P03"},
		"the files":                     {holds: fmt.Sprintf(locked, "copies"), log: "SQLSTATE 55P03"},
		"the orders":                    {holds: fmt.Sprintf(locked, "erasure_targets"), log: "SQLSTATE 55P03"},
		"the days, and then the places": {holds: fmt.Sprintf(locked, "cold"), asks: fmt.Sprintf(locked, "stores"), log: "SQLSTATE 40P01"},
	} {
		t.Run(name, func(t *testing.T) {
			pool := testdb.SetupTestDB(t)
			ctx, stop := context.WithTimeout(context.Background(), 4*callarchive.LockWait)
			defer stop()
			h := NewManageHandler(pool, nil, nil, nil, nil, nil, nil, nil)
			if err := store.IntendArchiveStore(ctx, pool, "/mnt/x"); err != nil {
				t.Fatal(err)
			}
			holder, err := pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = holder.Rollback(context.Background()) }()
			if c.asks != "" { // the command is the one that looks for the deadlock
				if _, err := holder.Exec(ctx, `SET LOCAL deadlock_timeout = '1min'`); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := holder.Exec(ctx, c.holds); err != nil {
				t.Fatal(err)
			}
			var log bytes.Buffer
			before := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&log, nil)))
			t.Cleanup(func() { slog.SetDefault(before) })
			call := func(ctx context.Context) (int, map[string]any) {
				t.Helper()
				r := httptest.NewRequest(http.MethodPost, "/api/manage", strings.NewReader(`{"action":"call-archive-store-retire","data":{"place":"/mnt/x"}}`))
				rec := httptest.NewRecorder()
				h.HandleManage(rec, r.WithContext(context.WithValue(ctx, authResultKey, &auth.AuthResult{IsValid: true, IsAdmin: true, HomeScope: "_global"})))
				var body map[string]any
				if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
					t.Fatalf("%v: %s", err, rec.Body)
				}
				return rec.Code, body
			}
			asked := make(chan error, 1)
			if c.asks == "" {
				asked <- nil
				// The wait that ends with the request says nothing about the catalog.
				brief, end := context.WithTimeout(ctx, callarchive.LockWait/2)
				defer end()
				if code, body := call(brief); code != http.StatusInternalServerError {
					t.Errorf("a request that ends before the wait does: %d %v", code, body)
				}
			} else {
				go func() {
					for waits := false; !waits; {
						if err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_locks WHERE NOT granted AND relation = 'context_call_archive_cold'::regclass AND database = (SELECT oid FROM pg_database WHERE datname = current_database()))`).Scan(&waits); err != nil {
							asked <- err
							return
						}
					}
					_, err := holder.Exec(ctx, c.asks)
					asked <- err
				}()
			}
			code, body := call(ctx)
			if _, used := body["in_use"]; code != http.StatusConflict || body["success"] != false || used || body["error"] != "something holds the catalog of the archive's files: ask again when it is done" {
				t.Errorf("while the catalog is held: %d %v", code, body)
			}
			if !strings.Contains(log.String(), c.log) {
				t.Errorf("the log does not say what was waited for: %s", log.String())
			}
			if err := <-asked; err != nil {
				t.Fatal(err)
			}
			if err := holder.Rollback(ctx); err != nil {
				t.Fatal(err)
			}
			var retired int
			if err := pool.QueryRow(ctx, `SELECT count(*)::int FROM context_call_archive_stores WHERE retired_at IS NOT NULL`).Scan(&retired); err != nil || retired != 0 {
				t.Errorf("%d places are retired (%v), want none", retired, err)
			}
			if code, body := call(ctx); code != http.StatusOK || body["success"] != true || body["place"] != "/mnt/x" || body["retired_at"] == nil {
				t.Errorf("once it is not: %d %v", code, body)
			}
		})
	}
}

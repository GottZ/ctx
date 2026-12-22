//go:build integration

// Issue #555, point 3: a tenant-delete that stops part-way says so, and a
// client that gives up does not stop it.
package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// TestTenantDeleteFailureNamesTheStateAndTheWay: a delete that fails after
// its first step (here: its key step refused by a trigger) answers what holds
// — the tenant is offboarding, its keys refused, part of it deleted — and the
// way on, run the delete again; before, the answer was "delete tenant failed".
func TestTenantDeleteFailureNamesTheStateAndTheWay(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	admin, _ := kaServerAdmin(ctx, t, pool)
	h := mcHandler(t, pool, false, false)
	tn := auMakeTenant(ctx, t, pool, h, admin, "i555-fail")
	if _, err := store.UpsertBlock(ctx, pool, "learnings", "i555 fail block", "content", nil, nil, tn.scope, true, store.SensitivityWrite{}, ""); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`CREATE FUNCTION i555_refuse_key_delete() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'i555 probe fault'; END $$`,
		`CREATE TRIGGER i555_refuse_key_delete BEFORE DELETE ON context_api_keys FOR EACH ROW EXECUTE FUNCTION i555_refuse_key_delete()`,
	} {
		if _, err := pool.Exec(ctx, q); err != nil {
			t.Fatalf("fault fixture: %v", err)
		}
	}
	status, resp := kaManage(t, h, admin, "0555-f0", map[string]any{"action": "tenant-delete", "id": tn.id})
	var state string
	if err := pool.QueryRow(ctx, `SELECT status FROM context_tenants WHERE id = $1::uuid`, tn.id).Scan(&state); err != nil {
		t.Fatal(err)
	}
	msg, _ := resp["error"].(string)
	t.Logf("answer %d %q; tenant status %s", status, msg, state)
	if status != http.StatusInternalServerError || state != "offboarding" {
		t.Fatalf("answer %d, tenant %s: want 500 and offboarding", status, state)
	}
	if !strings.Contains(msg, "offboarding") || !strings.Contains(msg, "run tenant-delete again") {
		t.Errorf("the answer of a delete that stopped part-way: %q — want the tenant's state (offboarding, its keys refused) and the way on (run it again)", msg)
	}
}

// statementHold stops the first statement match accepts until release.
type statementHold struct {
	match   func(sql string) bool
	once    sync.Once
	held    chan struct{}
	release chan struct{}
}

func (s *statementHold) TraceQueryStart(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
	if s.match(d.SQL) {
		s.once.Do(func() {
			close(s.held)
			<-s.release
		})
	}
	return ctx
}

func (s *statementHold) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// TestTenantDeleteRunsOnWhenItsClientLeaves: the client of a tenant-delete
// gives up while the delete works (its request context ends, as when the CLI's
// timeout or a proxy closes the connection). Before, the delete stopped at its
// next statement and left the tenant offboarding and half deleted; now it runs
// to its end.
func TestTenantDeleteRunsOnWhenItsClientLeaves(t *testing.T) {
	plain, dsn := testdb.SetupTestDBWithDSN(t)
	ctx := context.Background()
	admin, _ := kaServerAdmin(ctx, t, plain)
	setup := mcHandler(t, plain, false, false)
	tn := auMakeTenant(ctx, t, plain, setup, admin, "i555-left")
	for i := range 5 {
		if _, err := store.UpsertBlock(ctx, plain, "learnings", fmt.Sprintf("i555 left %d", i), "content", nil, nil, tn.scope, true, store.SensitivityWrite{}, ""); err != nil {
			t.Fatal(err)
		}
	}

	hold := &statementHold{match: func(sql string) bool { return strings.Contains(sql, "DELETE FROM context_dream_links WHERE ctid IN") },
		held: make(chan struct{}), release: make(chan struct{})}
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.Tracer = hold
	traced, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(traced.Close)
	h := mcHandler(t, traced, false, false)

	body, _ := json.Marshal(map[string]any{"action": "tenant-delete", "id": tn.id})
	reqCtx, cancel := context.WithCancel(context.WithValue(context.WithValue(ctx, authResultKey, admin), requestIDKey, "0555-f1"))
	req := httptest.NewRequest(http.MethodPost, "/api/manage", strings.NewReader(string(body))).WithContext(reqCtx)
	rec := httptest.NewRecorder()
	done := make(chan struct{})
	go func() { h.HandleManage(rec, req); close(done) }()
	select {
	case <-hold.held:
	case <-done:
		t.Fatalf("the delete answered before its first batch: %d %s", rec.Code, rec.Body.String())
	case <-time.After(20 * time.Second):
		t.Fatal("the delete did not reach its first batch")
	}
	cancel() // the client gives up
	close(hold.release)
	<-done

	var tenants, blocks int
	deadline := time.Now().Add(10 * time.Second)
	for {
		if err := plain.QueryRow(ctx, `SELECT (SELECT count(*) FROM context_tenants WHERE id = $1::uuid)::int, (SELECT count(*) FROM context_blocks WHERE scope = $2)::int`, tn.id, tn.scope).Scan(&tenants, &blocks); err != nil {
			t.Fatal(err)
		}
		if tenants == 0 || time.Now().After(deadline) {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Logf("after the client left: answer %d %.200q; tenant rows %d, blocks in its scope %d", rec.Code, rec.Body.String(), tenants, blocks)
	if tenants != 0 || blocks != 0 {
		t.Errorf("a delete whose client left stopped part-way: tenant rows %d, blocks %d — want it run to its end", tenants, blocks)
	}
}

// TestTenantUpdateIsRefusedWhileTheDeleteRuns (issue #593): tenant-update to
// active or suspended while a tenant-delete of the tenant works answers 409
// with the reason and changes nothing; the delete goes on to its end. Before,
// it answered 200, opened the tenant for writes in the middle of its delete,
// and the delete stopped short of the tenant row with 500.
func TestTenantUpdateIsRefusedWhileTheDeleteRuns(t *testing.T) {
	plain, dsn := testdb.SetupTestDBWithDSN(t)
	ctx := context.Background()
	admin, _ := kaServerAdmin(ctx, t, plain)
	setup := mcHandler(t, plain, false, false)
	tn := auMakeTenant(ctx, t, plain, setup, admin, "i593-set")
	hold := &statementHold{match: func(sql string) bool { return strings.Contains(sql, "DELETE FROM context_dream_links WHERE ctid IN") },
		held: make(chan struct{}), release: make(chan struct{})}
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.Tracer = hold
	traced, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(traced.Close)
	type answer struct {
		status int
		body   map[string]any
	}
	done := make(chan answer, 1)
	h := mcHandler(t, traced, false, false)
	go func() {
		st, body := kaManage(t, h, admin, "0593-del", map[string]any{"action": "tenant-delete", "id": tn.id})
		done <- answer{st, body}
	}()
	select {
	case <-hold.held:
	case a := <-done:
		t.Fatalf("the delete answered before its first batch: %d %v", a.status, a.body)
	case <-time.After(20 * time.Second):
		t.Fatal("the delete did not reach its first batch")
	}
	for _, status := range []string{"active", "suspended"} {
		st, body := kaManage(t, setup, admin, "0593-set", map[string]any{"action": "tenant-update", "id": tn.id, "status": status})
		if st != http.StatusConflict || body["error"] != tenantDeleteRunningMsg {
			t.Errorf("tenant-update to %s while the delete runs: %d %v, want 409 %q", status, st, body, tenantDeleteRunningMsg)
		}
	}
	close(hold.release)
	if a := <-done; a.status != http.StatusOK {
		t.Errorf("the delete beside the refused updates: %d %v, want 200", a.status, a.body)
	}
	if st, body := kaManage(t, setup, admin, "0593-gone", map[string]any{"action": "tenant-update", "id": tn.id, "status": "active"}); st != http.StatusNotFound {
		t.Errorf("tenant-update after the delete: %d %v, want 404", st, body)
	}
}

// TestTenantDeleteAnswersPastTheWriteTimeout: a delete that runs longer than
// the server's write timeout (here 1 s, in production 120 s) still reaches
// its client: the keepalive rolls the write deadline while the delete works.
// Without it the answer was written after the deadline and the client read a
// closed connection.
func TestTenantDeleteAnswersPastTheWriteTimeout(t *testing.T) {
	shrinkHeartbeat(t, 100*time.Millisecond, time.Second)
	plain, dsn := testdb.SetupTestDBWithDSN(t)
	ctx := context.Background()
	admin, _ := kaServerAdmin(ctx, t, plain)
	setup := mcHandler(t, plain, false, false)
	tn := auMakeTenant(ctx, t, plain, setup, admin, "i555-wt")
	if _, err := store.UpsertBlock(ctx, plain, "learnings", "i555 wt", "content", nil, nil, tn.scope, true, store.SensitivityWrite{}, ""); err != nil {
		t.Fatal(err)
	}
	hold := &statementHold{match: func(sql string) bool { return strings.Contains(sql, "DELETE FROM context_dream_links WHERE ctid IN") },
		held: make(chan struct{}), release: make(chan struct{})}
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.Tracer = hold
	traced, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(traced.Close)
	h := mcHandler(t, traced, false, false)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{WriteTimeout: time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c := context.WithValue(context.WithValue(r.Context(), authResultKey, admin), requestIDKey, "0555-wt")
		h.HandleManage(w, r.WithContext(c))
	})}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	go func() { <-hold.held; time.Sleep(3 * time.Second); close(hold.release) }()
	body, _ := json.Marshal(map[string]any{"action": "tenant-delete", "id": tn.id})
	start := time.Now()
	resp, err := http.Post("http://"+ln.Addr().String()+"/api/manage", "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatalf("a delete of %s past the 1 s write timeout: %v — its answer was lost", time.Since(start).Round(time.Millisecond), err)
	}
	b, rerr := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if rerr != nil || resp.StatusCode != http.StatusOK || !strings.Contains(string(b), `"success":true`) {
		t.Fatalf("a delete of %s past the 1 s write timeout: %d %q (%v), want 200 success", time.Since(start).Round(time.Millisecond), resp.StatusCode, b, rerr)
	}
}

// TestTenantDeleteStopsAtItsDeadline: a delete that runs past its deadline
// (here 300 ms; in production tenantDeleteDeadline) stops at its next
// statement, answers that the tenant is offboarding and the delete has to run
// again, and the next delete finishes it.
func TestTenantDeleteStopsAtItsDeadline(t *testing.T) {
	plain, dsn := testdb.SetupTestDBWithDSN(t)
	ctx := context.Background()
	admin, _ := kaServerAdmin(ctx, t, plain)
	setup := mcHandler(t, plain, false, false)
	tn := auMakeTenant(ctx, t, plain, setup, admin, "i555-dl")
	if _, err := store.UpsertBlock(ctx, plain, "learnings", "i555 dl", "content", nil, nil, tn.scope, true, store.SensitivityWrite{}, ""); err != nil {
		t.Fatal(err)
	}
	orig := tenantDeleteDeadline
	tenantDeleteDeadline = 300 * time.Millisecond
	t.Cleanup(func() { tenantDeleteDeadline = orig })
	hold := &statementHold{match: func(sql string) bool { return strings.Contains(sql, "DELETE FROM context_dream_links WHERE ctid IN") },
		held: make(chan struct{}), release: make(chan struct{})}
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.Tracer = hold
	traced, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(traced.Close)
	go func() { <-hold.held; time.Sleep(time.Second); close(hold.release) }()
	status, resp := kaManage(t, mcHandler(t, traced, false, false), admin, "0555-dl", map[string]any{"action": "tenant-delete", "id": tn.id})
	msg, _ := resp["error"].(string)
	if status != http.StatusInternalServerError || !strings.Contains(msg, "offboarding") || !strings.Contains(msg, "run tenant-delete again") {
		t.Fatalf("a delete past its deadline: %d %v, want 500 naming the state and the way on", status, resp)
	}
	var st string
	if err := plain.QueryRow(ctx, `SELECT status FROM context_tenants WHERE id = $1::uuid`, tn.id).Scan(&st); err != nil || st != "offboarding" {
		t.Fatalf("tenant after the deadline: %q (%v), want offboarding", st, err)
	}
	tenantDeleteDeadline = orig
	if status, resp := kaManage(t, setup, admin, "0555-dl2", map[string]any{"action": "tenant-delete", "id": tn.id}); status != http.StatusOK {
		t.Fatalf("the next delete: %d %v", status, resp)
	}
}

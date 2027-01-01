//go:build integration

// The deletions and the copies of their erasure orders (#698): each one's answer counts the
// orders of its own run, and each one has the copying woken, whatever came of it.
//
//	go test -tags=integration ./internal/handler/ -run 'TestEachDeleteOfATenant|TestADeletionWakes' -count=1 -v
package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/auth"
	"github.com/GottZ/ctx/internal/callarchive/record"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// orderWatch is the recorder of an instance with a directory. It sends how many orders the
// catalog has each time that it is told to copy them.
type orderWatch struct {
	t     *testing.T
	pool  *pgxpool.Pool
	asked chan int64
}

func (w *orderWatch) count() (n int64) {
	if err := w.pool.QueryRow(context.Background(), `SELECT count(*) FROM context_call_archive_erasures`).Scan(&n); err != nil {
		w.t.Error(err)
	}
	return n
}

func watchOrders(t *testing.T, pool *pgxpool.Pool) *orderWatch {
	t.Helper()
	w := &orderWatch{t, pool, make(chan int64, 100)}
	r := record.New(record.Options{JanitorEvery: time.Hour, CopyOrders: func(context.Context) (record.CopiedOrders, error) {
		w.asked <- w.count()
		return record.CopiedOrders{}, nil
	}})
	record.Install(r)
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); r.Run(ctx) }()
	t.Cleanup(func() { stop(); <-done; record.Install(nil) })
	w.woken("the start", 0)
	return w
}

// woken waits until the copying was asked for, once more, with at least n orders to find.
func (w *orderWatch) woken(behind string, n int64) {
	w.t.Helper()
	select {
	case found := <-w.asked:
		if found < n {
			w.t.Errorf("behind %s: the copying was asked for when the catalog had %d orders, want %d", behind, found, n)
		}
	case <-time.After(testdb.CommitHoldBound):
		w.t.Fatalf("behind %s: the copying was not asked for", behind)
	}
}

// manageAnswer is the answer to a request of a server admin.
type manageAnswer struct {
	code int
	body map[string]any
}

// standing starts the request and returns when it stands before its first statement with
// needle in it. goOn lets it go on, and answer waits for its end.
func standing(ctx context.Context, t *testing.T, dsn, needle, action, id, data string) (goOn func(), answer func() manageAnswer) {
	t.Helper()
	stands, free, ended := make(chan struct{}), make(chan struct{}), make(chan manageAnswer, 1)
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.Tracer = &onStatement{needle: needle, do: func() {
		close(stands)
		select {
		case <-free:
		case <-ctx.Done():
		}
	}}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	go func() {
		r := httptest.NewRequest(http.MethodPost, "/api/manage", strings.NewReader(`{"action":"`+action+`","id":"`+id+`","data":`+data+`}`))
		rec := httptest.NewRecorder()
		NewManageHandler(pool, nil, nil, nil, nil, nil, nil, nil).HandleManage(rec, r.WithContext(context.WithValue(r.Context(), authResultKey, &auth.AuthResult{IsValid: true, IsAdmin: true, HomeScope: "_global"})))
		a := manageAnswer{code: rec.Code}
		if err := json.Unmarshal(rec.Body.Bytes(), &a.body); err != nil {
			t.Errorf("%s: %v: %s", action, err, rec.Body)
		}
		ended <- a
	}()
	select {
	case <-stands:
	case a := <-ended:
		t.Fatalf("%s ended before it stood: %+v", action, a)
	case <-ctx.Done():
		t.Fatalf("%s does not come to %q", action, needle)
	}
	return func() { close(free) }, func() manageAnswer {
		t.Helper()
		select {
		case a := <-ended:
			return a
		case <-ctx.Done():
			t.Fatalf("%s does not end", action)
			return manageAnswer{}
		}
	}
}

// tenantToDelete has a scope with a block, so that its delete gives an order for the block
// and others for the scope.
func tenantToDelete(t *testing.T, pool *pgxpool.Pool, slug string) (id string) {
	t.Helper()
	ctx := context.Background()
	tn, err := store.CreateTenant(ctx, pool, slug, slug)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.AssignTenantScope(ctx, pool, tn.ID, slug, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := store.UpsertBlock(ctx, pool, "learnings", slug+" block", "content", nil, nil, slug, true, store.SensitivityWrite{}, ""); err != nil {
		t.Fatal(err)
	}
	return tn.ID
}

// TestADeletionWakesTheCopying: behind each of the three deletions the orders are copied at
// once, and not at the next run of the janitor. Not before it either: each of them stands
// before it can give an order, and what wakes the copying until then is used up by then.
func TestADeletionWakesTheCopying(t *testing.T) {
	pool, dsn := testdb.SetupTestDBWithDSN(t)
	ctx := testdb.HangGuard(t)
	id := tenantToDelete(t, pool, "wake-a")
	w := watchOrders(t, pool)
	for _, d := range []struct{ action, id, data string }{
		{"call-archive-clear", "", `{"scope":"wake-a"}`},
		{"purge", "", `{"scope":"wake-a","category":"learnings","confirm_blocks":1}`},
		{"tenant-delete", id, `null`},
	} {
		before := w.count()
		goOn, answer := standing(ctx, t, dsn, "hashtext('ctx:archive-erase')", d.action, d.id, d.data)
		record.OrdersGiven(ctx)
		w.woken("a word of this test", before)
		goOn()
		if a := answer(); a.code != http.StatusOK || a.body["success"] != true {
			t.Fatalf("%s: %+v", d.action, a)
		}
		given := w.count()
		if given <= before {
			t.Fatalf("%s gave no order: %d before, %d after", d.action, before, given)
		}
		w.woken(d.action, given)
	}
}

// TestEachDeleteOfATenantCountsItsOwnOrders: two deletes of one tenant run side by side. The
// answer of the one that ends first says how many orders it gave itself, while the other,
// which began later, has given fewer. The other finds the tenant gone, and the order that it
// gave is copied as well.
func TestEachDeleteOfATenantCountsItsOwnOrders(t *testing.T) {
	pool, dsn := testdb.SetupTestDBWithDSN(t)
	ctx := testdb.HangGuard(t)
	id := tenantToDelete(t, pool, "side-a")
	w := watchOrders(t, pool)
	// Each stands between two of its transactions: it has gone over the scope once, and has
	// given the orders of that.
	const projects = "FROM context_projects WHERE tenant_id = $1::uuid ORDER BY id"
	firstGoesOn, first := standing(ctx, t, dsn, projects, "tenant-delete", id, `null`)
	secondGoesOn, second := standing(ctx, t, dsn, projects, "tenant-delete", id, `null`)

	firstGoesOn()
	a := first()
	// The orders of each run, the one that began first before the other.
	rows, err := pool.Query(ctx, `SELECT count(*) FROM context_call_archive_erasures GROUP BY deletion_id ORDER BY deletion_id`)
	if err != nil {
		t.Fatal(err)
	}
	n, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil || len(n) != 2 || n[0] == n[1] {
		t.Fatalf("orders of the runs %v (%v), want two runs that differ", n, err)
	}
	cold, _ := a.body["cold_archives"].(map[string]any)
	if a.code != http.StatusOK || cold["orders_not_copied"] != float64(n[0]) {
		t.Errorf("the first delete: %+v, want its own %d orders, not the %d of the other", a, n[0], n[1])
	}
	w.woken("the first delete", n[0]+n[1])
	secondGoesOn()
	if a := second(); a.code != http.StatusNotFound {
		t.Errorf("the second delete: %+v, want 404", a)
	}
	w.woken("the delete that found the tenant gone", n[0]+n[1])
}

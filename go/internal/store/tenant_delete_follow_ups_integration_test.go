//go:build integration

// Issue #593: the follow-ups of the tenant-delete's gates (#555).
//
//   - The early count of a key's write window runs before the scope locks of
//     a batch, not inside the section they serialise (point 1).
//   - A stage and a confirm hold the request key's gate (point 2).
//   - A key that lost a scope to the delete still writes into the scopes it
//     kept (point 3).
//   - The delete marks the tenant before it waits for the tenant's runs, and
//     queues no lock while it waits (point 4).
//   - A tenant whose delete runs keeps its status (point 5).
//   - The tenant row is locked over the last round's scope count (point 6).
//   - The names of the deleted keys' principals go with them (point 7).
package store_test

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/auth"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// stmtLog records the statements of a pool in the order they are sent, those
// of a batch included. ended, when set (before the pool's first statement),
// runs at the end of each statement outside a batch, on its goroutine.
type stmtLog struct {
	mu    sync.Mutex
	sqls  []string
	ended func()
}

func (l *stmtLog) add(sql string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.sqls = append(l.sqls, sql)
}

func (l *stmtLog) TraceQueryStart(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
	l.add(d.SQL)
	return ctx
}
func (l *stmtLog) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {
	if l.ended != nil {
		l.ended()
	}
}
func (l *stmtLog) TraceBatchStart(ctx context.Context, _ *pgx.Conn, d pgx.TraceBatchStartData) context.Context {
	for _, q := range d.Batch.QueuedQueries {
		l.add(q.SQL)
	}
	return ctx
}
func (l *stmtLog) TraceBatchQuery(context.Context, *pgx.Conn, pgx.TraceBatchQueryData) {}
func (l *stmtLog) TraceBatchEnd(context.Context, *pgx.Conn, pgx.TraceBatchEndData)     {}

// at is the positions of the statements that contain part.
func (l *stmtLog) at(part string) []int {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []int
	for i, s := range l.sqls {
		if strings.Contains(s, part) {
			out = append(out, i)
		}
	}
	return out
}

// loggedPool is a pool on dsn whose statements land in the returned log.
func loggedPool(t *testing.T, dsn string) (*pgxpool.Pool, *stmtLog) {
	t.Helper()
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	l := &stmtLog{}
	cfg.ConnConfig.Tracer = l
	p, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Close)
	return p, l
}

// eventually polls cond until it holds, at most testdb.CommitHoldBound; done,
// when not nil, ends the wait: what was to be observed is over.
func eventually(t *testing.T, what string, done <-chan error, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(testdb.CommitHoldBound)
	for !cond() {
		select {
		case err := <-done:
			t.Fatalf("%s: over (%v) before it was seen", what, err)
		default:
		}
		if !time.Now().Before(deadline) {
			t.Fatalf("%s: not seen within %s", what, testdb.CommitHoldBound)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// ends waits for the result of something that has to end now.
func ends(t *testing.T, what string, c <-chan error) error {
	t.Helper()
	select {
	case err := <-c:
		return err
	case <-time.After(testdb.CommitHoldBound):
		t.Fatalf("%s did not end within %s", what, testdb.CommitHoldBound)
		return nil
	}
}

func countRows(t *testing.T, pool *pgxpool.Pool, sql string, args ...any) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(context.Background(), sql, args...).Scan(&n); err != nil {
		t.Fatalf("count %q: %v", sql, err)
	}
	return n
}

// listingKey mints a key of the default tenant with its home in private that
// may write scope as well, and authenticates it: the request context that
// was there before scope's tenant was deleted.
func listingKey(t *testing.T, f *p547Fixture, label, scope string) (context.Context, *auth.AuthResult) {
	t.Helper()
	_, raw, err := store.MintKeyWithQuota(context.Background(), f.pool, label, "private", []string{"private", scope}, []string{scope},
		store.DefaultTenantID, "member", auth.ScopeNarrowingOptional, nil, store.AuditStamp{})
	if err != nil {
		t.Fatal(err)
	}
	return gateAuth(t, f.pool, raw)
}

const windowCountSQL = "count(*)::int FROM context_access_log"

// Point 1. A batch beside a holder of its scope's lock has counted its key's
// window before it asks for that lock, and between the lock and its writes
// it counts no more: the section every writer of the scope waits for holds
// the one count that decides, under the budget lock, as a batch without the
// early refusal does. Before, a second scan ran inside it.
func TestBatchCountsItsWindowBeforeTheScopeLock(t *testing.T) {
	f := newP547Fixture(t)
	ctx := context.Background()
	key, _, err := store.CreateApiKey(ctx, f.pool, "window-count", "private", nil, store.DefaultTenantID)
	if err != nil {
		t.Fatal(err)
	}
	pool, log := loggedPool(t, f.dsn)
	batch := func(title string, limit int) error {
		_, err := store.UpsertBlocks(ctx, pool, []store.BatchUpsert{{Category: "learnings", Title: title, Content: title, Scope: "private", ScopeExplicit: true}},
			key.ID, f.set, &store.WriteBudget{APIKeyID: key.ID, Limit: limit})
		return err
	}
	if err := batch("first", 10); err != nil {
		t.Fatal(err)
	}
	locks, counts := log.at("ctx:supersedes:"), log.at(windowCountSQL)
	budgetLock, insert := log.at("ctx:write-budget"), log.at("INSERT INTO context_blocks")
	if len(locks) != 1 || len(budgetLock) != 1 || len(insert) != 1 {
		t.Fatalf("scope locks %v, budget locks %v, inserts %v of one batch, want one each", locks, budgetLock, insert)
	}
	if len(counts) != 2 || counts[0] > locks[0] || counts[1] < budgetLock[0] {
		t.Errorf("the window is counted at %v; the scope lock is taken at %d, the budget lock at %d — want one count before the first and one after the second",
			counts, locks[0], budgetLock[0])
	}
}

// Point 1, the other half: the early count may be old by the wait for the
// scope lock. Bookings that left the window meanwhile must not refuse the
// batch: it counts again before it refuses. Here the key's one booking is
// moved out of the window while the batch waits for the lock.
func TestBatchRefusalCountsTheWindowAgain(t *testing.T) {
	f := newP547Fixture(t)
	ctx := context.Background()
	key, _, err := store.CreateApiKey(ctx, f.pool, "window-again", "private", nil, store.DefaultTenantID)
	if err != nil {
		t.Fatal(err)
	}
	budget := &store.WriteBudget{APIKeyID: key.ID, Limit: 1}
	item := func(title string) []store.BatchUpsert {
		return []store.BatchUpsert{{Category: "learnings", Title: title, Content: title, Scope: "private", ScopeExplicit: true}}
	}
	if _, err := store.UpsertBlocks(ctx, f.pool, item("spends the window"), key.ID, f.set, budget); err != nil {
		t.Fatal(err)
	}
	var over *store.WriteBudgetError
	if _, err := store.UpsertBlocks(ctx, f.pool, item("over"), key.ID, f.set, budget); !errors.As(err, &over) || over.Used != 1 {
		t.Fatalf("a batch over the window: %v, want the refusal naming 1 used", err)
	}
	holder, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = holder.Rollback(ctx) }()
	if err := store.LockSupersedesScope(ctx, holder, "private"); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := store.UpsertBlocks(ctx, f.pool, item("fits once the window moved"), key.ID, f.set, budget)
		done <- err
	}()
	testdb.WaitBlockedBy(t, f.pool, holder.Conn().PgConn().PID(), nil, "the batch", "advisory")
	if _, err := f.pool.Exec(ctx, `UPDATE context_access_log SET created_at = created_at - interval '2 minutes' WHERE api_key_id = $1::uuid`, key.ID); err != nil {
		t.Fatal(err)
	}
	if err := holder.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if err := ends(t, "the batch", done); err != nil {
		t.Errorf("a batch whose window emptied while it waited for the scope lock: %v", err)
	}
}

// Point 2. A key of another tenant that wrote into the tenant's scope stages
// a write in a request that authenticated before the delete, after the
// delete. A stage that names the lost scope is refused — a batch that only
// names it beside the scope its row binds included —, and so is the confirm
// of a card in it; stages and confirms in the scope the key kept go on, and
// a card that was open before the delete goes with it when it names the lost
// scope, as its row's or as one of its items'.
// Before, the late stage left one row naming the scope of the deleted
// tenant, with the staged content in it.
func TestNoStageOfALostScopeOutlivesTheDelete(t *testing.T) {
	f := newP547Fixture(t)
	ctx := context.Background()
	tenantID, scopes, _ := pruneWritersTenant(t, f, "stg", 1)
	s := scopes[0]
	rctx, ar := listingKey(t, f, "stg listing", s)
	payload := json.RawMessage(`{"op":"store"}`)
	stage := func(scope, hash string) error {
		_, err := store.StagePendingWrite(rctx, f.pool, ar.ApiKeyID, scope, "store", "mcp", payload, hash, time.Hour)
		return err
	}
	batch := func(hash string, items ...string) error {
		tx, err := f.pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		card := store.CanonicalWrite{Op: store.OpStoreBatch, Scope: "private"}
		for _, scope := range items {
			card.Items = append(card.Items, store.CanonicalWrite{Op: "store", Scope: scope, Category: "learnings", Title: "stg item", Content: "staged for " + scope})
		}
		_, canonical, err := card.PayloadHash()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.StagePendingWriteTx(rctx, tx, ar.ApiKeyID, "private", store.OpStoreBatch, "mcp", canonical, hash, time.Hour, items...); err != nil {
			return err
		}
		return tx.Commit(ctx)
	}
	if err := errors.Join(stage(s, "stg open"), stage("private", "stg own"), batch("stg open batch", "private", s), batch("stg own batch", "private")); err != nil {
		t.Fatal(err)
	}
	if err := store.PruneTenant(ctx, f.pool, tenantID, store.AuditStamp{}); err != nil {
		t.Fatalf("tenant-delete: %v", err)
	}

	if err := stage(s, "stg late"); !errors.Is(err, store.ErrRequestKeyGone) {
		t.Errorf("a stage into the lost scope after the delete: %v, want ErrRequestKeyGone", err)
	}
	if err := batch("stg late batch", "private", s); !errors.Is(err, store.ErrRequestKeyGone) {
		t.Errorf("a staged batch with an item in the lost scope: %v, want ErrRequestKeyGone", err)
	}
	if _, err := store.ConsumePendingWrite(rctx, f.pool, ar.ApiKeyID, "stg open", s); !errors.Is(err, store.ErrRequestKeyGone) {
		t.Errorf("a confirm in the lost scope after the delete: %v, want ErrRequestKeyGone", err)
	}
	if n := countRows(t, f.pool, `SELECT count(*)::int FROM context_pending_writes WHERE scope = $1 OR payload::text LIKE '%' || $1 || '%'`, s); n != 0 {
		t.Errorf("%d stage(s) name %s, a scope no tenant owns after the delete", n, s)
	}
	if err := errors.Join(batch("stg own later batch", "private"), stage("private", "stg own later")); err != nil {
		t.Errorf("stages into the kept scope: %v", err)
	}
	for _, hash := range []string{"stg own", "stg own batch"} {
		if _, err := store.ConsumePendingWrite(rctx, f.pool, ar.ApiKeyID, hash, "private"); err != nil {
			t.Errorf("a confirm of %q in the kept scope: %v", hash, err)
		}
	}
}

// Point 2, the order: a stage in flight holds the key's gate, so the
// delete's key step waits for it and the sweeps take its row.
func TestStageHoldsTheRequestKeysGate(t *testing.T) {
	f := newP547Fixture(t)
	tenantID, scopes, _ := pruneWritersTenant(t, f, "stf", 1)
	rctx, ar := listingKey(t, f, "stf listing", scopes[0])
	held, hold := testdb.HoldCommitPool(t, f.dsn, func(sql string) bool { return strings.Contains(sql, "INSERT INTO context_pending_writes") })
	keyStepWaitsFor(t, f, tenantID, hold, func() error {
		_, err := store.StagePendingWrite(rctx, held, ar.ApiKeyID, scopes[0], "store", "mcp", json.RawMessage(`{"op":"store"}`), "stf", time.Hour)
		return err
	})
	if n := countRows(t, f.pool, `SELECT count(*)::int FROM context_pending_writes WHERE scope = $1`, scopes[0]); n != 0 {
		t.Errorf("%d stage(s) name the scope of the deleted tenant", n)
	}
}

// keyStepWaitsFor runs write, whose transaction hold holds at its COMMIT, and
// a delete of the tenant beside it: the delete's key step waits for the
// gate the write holds, and both end without an error once it is let go.
func keyStepWaitsFor(t *testing.T, f *p547Fixture, tenantID string, hold *testdb.CommitHold, write func() error) {
	t.Helper()
	wrote := make(chan error, 1)
	go func() { wrote <- write() }()
	pid := hold.Wait(t)
	pruned, over := make(chan error, 1), make(chan struct{})
	go func() {
		pruned <- store.PruneTenant(context.Background(), f.pool, tenantID, store.AuditStamp{})
		close(over)
	}()
	testdb.WaitBlockedBy(t, f.pool, pid, over, "the delete's key step", "advisory")
	hold.Release()
	if err := ends(t, "the held write", wrote); err != nil {
		t.Fatalf("the write in flight: %v", err)
	}
	if err := ends(t, "the delete", pruned); err != nil {
		t.Fatalf("tenant-delete: %v", err)
	}
}

// Point 2, the confirm: a consume in flight holds the gate too. The sweep of
// the stages in the tenant's scopes deletes nothing when it waited for an
// update of the row (the hypertable's modify node, pendingWriteKeySQL), so
// the key step has to come after the consume, not beside it.
func TestConsumeHoldsTheRequestKeysGate(t *testing.T) {
	f := newP547Fixture(t)
	tenantID, scopes, _ := pruneWritersTenant(t, f, "cns", 1)
	rctx, ar := listingKey(t, f, "cns listing", scopes[0])
	if _, err := store.StagePendingWrite(rctx, f.pool, ar.ApiKeyID, scopes[0], "store", "mcp", json.RawMessage(`{"op":"store"}`), "cns", time.Hour); err != nil {
		t.Fatal(err)
	}
	held, hold := testdb.HoldCommitPool(t, f.dsn, func(sql string) bool { return strings.Contains(sql, "SET consumed_at = now()") })
	keyStepWaitsFor(t, f, tenantID, hold, func() error {
		_, err := store.ConsumePendingWrite(rctx, held, ar.ApiKeyID, "cns", scopes[0])
		return err
	})
	if n := countRows(t, f.pool, `SELECT count(*)::int FROM context_pending_writes WHERE scope = $1`, scopes[0]); n != 0 {
		t.Errorf("%d consumed stage(s) name the scope of the deleted tenant", n)
	}
}

// Point 3. Four writers of a key of another tenant write into its own home,
// each in one request that authenticated before the delete, while the delete
// takes one of the key's other scopes: none is refused, before, beside or
// after the key step. Before, every one was refused from the key step on.
func TestAKeyThatLostAScopeStillWritesItsHomeBesideTheDelete(t *testing.T) {
	f := newP547Fixture(t)
	ctx := context.Background()
	tenantID, scopes, _ := pruneWritersTenant(t, f, "hom", 2)
	pruneWritersSeed(t, f, scopes, 200)
	rctx, ar := listingKey(t, f, "hom listing", scopes[0])
	stop := make(chan struct{})
	var wg sync.WaitGroup
	var written, after atomic.Int64
	var ended atomic.Bool
	var failed atomic.Value
	for _, name := range []string{"single", "batch", "blob", "update"} {
		id := f.block(t, "private", "hom "+name)
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; ; i++ {
				select {
				case <-stop:
					return
				default:
				}
				late := ended.Load()
				content := strings.Repeat("x", i%7+1)
				var err error
				switch name {
				case "single":
					_, err = store.UpsertBlock(rctx, f.pool, "learnings", "hom single", content, nil, nil, "private", true, store.SensitivityWrite{}, "")
				case "batch":
					_, err = store.UpsertBlocks(rctx, f.pool, []store.BatchUpsert{{Category: "learnings", Title: "hom batch", Content: content, Scope: "private", ScopeExplicit: true}},
						ar.ApiKeyID, f.set, &store.WriteBudget{APIKeyID: ar.ApiKeyID})
				case "blob":
					_, err = store.UpsertBlob(rctx, f.pool, "files", "hom blob", "f.txt", "text/plain", "private", []byte(content), nil, nil, "")
				case "update":
					_, _, err = store.UpdateBlockBooked(rctx, f.pool, id, store.UpdateBlockData{Content: &content}, []string{"private", scopes[0]}, &store.WriteBudget{APIKeyID: ar.ApiKeyID})
				}
				if err != nil {
					failed.CompareAndSwap(nil, name+": "+err.Error())
					return
				}
				written.Add(1)
				if late {
					after.Add(1)
				}
			}
		}()
	}
	eventually(t, "the writers write", nil, func() bool { return written.Load() >= 8 || failed.Load() != nil })
	perr := store.PruneTenant(ctx, f.pool, tenantID, store.AuditStamp{})
	ended.Store(true)
	if failed.Load() == nil {
		eventually(t, "the writers write after the delete", nil, func() bool { return after.Load() >= 8 || failed.Load() != nil })
	}
	close(stop)
	wg.Wait()
	if perr != nil {
		t.Fatalf("tenant-delete: %v", perr)
	}
	if msg := failed.Load(); msg != nil {
		t.Fatalf("a write into the key's own home: %v (after %d that went through)", msg, written.Load())
	}
	t.Logf("%d writes into the key's own home, %d of them after the delete, none refused", written.Load(), after.Load())
}

// Point 3, the batch and the update that name a lost and a kept scope at
// once, and the project writers: the scope that decides is the one the write
// touches, read under the gate. The key loses its scope to a key edit here,
// so the rows of the lost scope still stand.
func TestALostScopeRefusesOnlyTheWritesThatNameIt(t *testing.T) {
	f := newP547Fixture(t)
	ctx := context.Background()
	_, scopes, _ := pruneWritersTenant(t, f, "edt", 2)
	lost, kept := scopes[0], scopes[1]
	_, raw, err := store.MintKeyWithQuota(ctx, f.pool, "edt", "private", []string{"private", lost, kept}, []string{lost, kept}, store.DefaultTenantID, "member",
		auth.ScopeNarrowingOptional, nil, store.AuditStamp{})
	if err != nil {
		t.Fatal(err)
	}
	rctx, ar := gateAuth(t, f.pool, raw)
	inLost, inKept, movesOut := f.block(t, lost, "edt lost"), f.block(t, kept, "edt kept"), f.block(t, lost, "edt out")
	projects := map[string]string{}
	for _, s := range []string{lost, kept} {
		var id string
		if err := f.pool.QueryRow(ctx, `INSERT INTO context_projects (tenant_id, scope, identity, display_name, forge)
			SELECT ts.tenant_id, ts.scope, 'github:o/'||ts.scope, ts.scope, '{"kind":"github","owner":"o","repo":"r"}'::jsonb
			  FROM context_tenant_scopes ts WHERE ts.scope = $1 RETURNING id::text`, s).Scan(&id); err != nil {
			t.Fatal(err)
		}
		projects[s] = id
	}
	if _, err := f.pool.Exec(ctx, `UPDATE context_api_keys SET allowed_scopes = array_remove(allowed_scopes, $2), write_scopes = array_remove(write_scopes, $2) WHERE id = $1::uuid`, ar.ApiKeyID, lost); err != nil {
		t.Fatal(err)
	}

	content := "changed"
	writable := []string{"private", lost, kept}
	update := func(id string, d store.UpdateBlockData) error {
		_, _, err := store.UpdateBlock(rctx, f.pool, id, d, writable)
		return err
	}
	batch := func(items ...store.BatchUpsert) error {
		_, err := store.UpsertBlocks(rctx, f.pool, items, ar.ApiKeyID, f.set, nil)
		return err
	}
	item := func(scope string) store.BatchUpsert {
		return store.BatchUpsert{Category: "learnings", Title: "edt batch", Content: "x", Scope: scope, ScopeExplicit: true}
	}
	change := func(id string, d store.UpdateBlockData) store.BatchUpsert {
		return store.BatchUpsert{Update: &store.BatchUpdate{ID: id, Data: d, WriteScopes: writable}}
	}
	target := func(scope string) error {
		tx, err := f.pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		return store.LockForgeTarget(rctx, tx, projects[scope], json.RawMessage(`{"kind":"github","owner":"o","repo":"r"}`))
	}
	forge := json.RawMessage(`{"kind":"github","owner":"o","repo":"other"}`)
	project := func(scope string) error {
		_, _, err := store.UpdateProject(rctx, f.pool, projects[scope], nil, forge, "")
		return err
	}
	drop := func(scope string) error {
		_, err := store.DeleteProject(rctx, f.pool, projects[scope])
		return err
	}
	gone := "01990000-0000-7000-8000-000000000593"
	for _, c := range []struct {
		name    string
		write   func() error
		refused bool
	}{
		{"an update of a block in the lost scope", func() error { return update(inLost, store.UpdateBlockData{Content: &content}) }, true},
		{"a move out of the lost scope", func() error { return update(movesOut, store.UpdateBlockData{Scope: &kept}) }, true},
		{"a move into the lost scope", func() error { return update(inKept, store.UpdateBlockData{Scope: &lost}) }, true},
		{"an update of a block that is not there", func() error { return update(gone, store.UpdateBlockData{Content: &content}) }, true},
		{"an update of a block in a kept scope", func() error { return update(inKept, store.UpdateBlockData{Content: &content}) }, false},
		{"a batch with an item in each", func() error { return batch(item(kept), item(lost)) }, true},
		{"a batch that updates a block of the lost scope", func() error { return batch(item(kept), change(inLost, store.UpdateBlockData{Content: &content})) }, true},
		{"a batch that moves a block into the lost scope", func() error { return batch(change(inKept, store.UpdateBlockData{Scope: &lost})) }, true},
		{"a batch that updates a block that is not there", func() error { return batch(change(gone, store.UpdateBlockData{Content: &content})) }, true},
		{"a batch in the kept scopes", func() error { return batch(item(kept), item("private")) }, false},
		{"a chat session that reads the lost scope", func() error {
			_, err := store.CreateSession(rctx, f.pool, "private", []string{"private", lost}, ar.ApiKeyID, "edt")
			return err
		}, true},
		{"a chat session in the kept scopes", func() error {
			_, err := store.CreateSession(rctx, f.pool, "private", []string{"private", kept}, ar.ApiKeyID, "edt")
			return err
		}, false},
		{"the forge target of a project in the lost scope", func() error { return target(lost) }, true},
		{"the forge target of a project in a kept scope", func() error { return target(kept) }, false},
		{"a forge change of a project in the lost scope", func() error { return project(lost) }, true},
		{"a forge change of a project in a kept scope", func() error { return project(kept) }, false},
		{"the delete of a project in the lost scope", func() error { return drop(lost) }, true},
		{"the delete of a project in a kept scope", func() error { return drop(kept) }, false},
	} {
		if err := c.write(); errors.Is(err, store.ErrRequestKeyGone) != c.refused || (!c.refused && err != nil) {
			t.Errorf("%s: %v, want refused %v", c.name, err, c.refused)
		}
	}
	if n := countRows(t, f.pool, `SELECT count(*)::int FROM context_blocks WHERE scope = $1`, lost); n != 2 {
		t.Errorf("%d blocks in the lost scope after the refused writes, want the 2 it held", n)
	}
	if n := countRows(t, f.pool, `SELECT count(*)::int FROM context_blocks WHERE id = $1::uuid AND content = 'edt lost content'`, inLost); n != 1 {
		t.Error("the block of the lost scope was changed")
	}
}

// Point 4. A run writes for the tenant for as long as it likes (the
// overview's persist, up to rebuild_timeout); a tenant-delete beside it
// closes the tenant's door at once — the status is offboarding while the run
// still writes, the tenant's key no longer authenticates, another run of the
// tenant is refused instead of queueing behind the delete — and waits for
// the run's write before its key step, so the passes delete its rows. No
// request of the delete waits in the lock manager meanwhile. Before, the
// delete asked for the gate exclusively first: the tenant stayed active and
// open until the run had ended, and every other run waited behind it.
func TestTenantDeleteClosesTheDoorBesideALongRun(t *testing.T) {
	f := newP547Fixture(t)
	ctx := context.Background()
	tenantID, scopes, raw := pruneWritersTenant(t, f, "door", 1)
	run := store.WithRunTenant(ctx, tenantID)
	upsert := func(ctx context.Context, pool *pgxpool.Pool, title string) error {
		_, err := store.UpsertBlock(ctx, pool, "index", title, "a run's map", nil, nil, scopes[0], true, store.SensitivityWrite{}, "")
		return err
	}
	held, hold := testdb.HoldCommitPool(t, f.dsn, func(sql string) bool { return strings.Contains(sql, "INSERT INTO context_blocks") })
	long := make(chan error, 1)
	go func() { long <- upsert(run, held, "door long run") }()
	hold.Wait(t)
	// A run of another tenant writes over the whole test: not the delete's.
	neighbour, _, _ := pruneWritersTenant(t, f, "door-other", 1)
	theirs, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = theirs.Rollback(ctx) }()
	if err := store.HoldRunTenant(ctx, theirs, neighbour); err != nil {
		t.Fatal(err)
	}

	pool, log := loggedPool(t, f.dsn)
	pruned := make(chan error, 1)
	go func() { pruned <- store.PruneTenant(ctx, pool, tenantID, store.AuditStamp{}) }()
	eventually(t, "the tenant offboarding while its run writes", pruned, func() bool {
		return countRows(t, f.pool, `SELECT count(*)::int FROM context_tenants WHERE id = $1::uuid AND status = 'offboarding'`, tenantID) == 1
	})
	if ar, err := auth.Authenticate(ctx, f.pool, raw); err != nil || ar.IsValid {
		t.Errorf("a key of the tenant beside the waiting delete: valid %v, %v — want it refused", ar.IsValid, err)
	}
	other := make(chan error, 1)
	go func() { other <- upsert(run, f.pool, "door other run") }()
	if err := ends(t, "another run of the tenant", other); !errors.Is(err, store.ErrRunTenantGone) {
		t.Errorf("another run of the tenant beside the waiting delete: %v, want ErrRunTenantGone at once", err)
	}
	eventually(t, "the delete looks for the run again and again", pruned, func() bool { return len(log.at("ctx:run-tenant")) >= 3 })
	if n := countRows(t, f.pool, `SELECT count(*)::int FROM pg_locks WHERE locktype = 'advisory' AND NOT granted`); n != 0 {
		t.Errorf("%d advisory lock request(s) wait beside the run, want none", n)
	}
	if n := log.at("FROM context_api_keys"); len(n) != 0 {
		t.Errorf("the delete's key step began (statements %v) before the run's write ended", n)
	}
	hold.Release()
	if err := ends(t, "the long run", long); err != nil {
		t.Fatalf("the run's write: %v", err)
	}
	if err := ends(t, "the delete", pruned); err != nil {
		t.Fatalf("tenant-delete: %v", err)
	}
	if blocks, links, other, tenant := pruneLeftovers(t, f.pool, tenantID, scopes); blocks+links+other+tenant != 0 {
		t.Errorf("%d blocks, %d links, %d other rows, tenant row %d left", blocks, links, other, tenant)
	}
}

// Point 4, the deadline: a delete whose time runs out while it waits for a
// run says that the tenant is offboarding (ErrTenantPruneIncomplete), and the
// next one goes on.
func TestTenantDeleteThatStopsWaitingForARunIsIncomplete(t *testing.T) {
	f := newP547Fixture(t)
	ctx := context.Background()
	tenantID, _, _ := pruneWritersTenant(t, f, "tired", 1)
	tx, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := store.HoldRunTenant(ctx, tx, tenantID); err != nil {
		t.Fatal(err)
	}
	pool, log := loggedPool(t, f.dsn)
	dctx, stop := context.WithCancel(ctx)
	defer stop()
	// Stopped by its own goroutine at the end of its second look at the run,
	// so between two looks, where it waits. A cancel that meets a statement on
	// its way out is the driver's "write failed: i/o timeout", which does not
	// name the cancellation.
	log.ended = func() {
		if len(log.at("ctx:run-tenant")) >= 2 {
			stop()
		}
	}
	pruned := make(chan error, 1)
	go func() { pruned <- store.PruneTenant(dctx, pool, tenantID, store.AuditStamp{}) }()
	if err := ends(t, "the stopped delete", pruned); !errors.Is(err, store.ErrTenantPruneIncomplete) || !errors.Is(err, context.Canceled) {
		t.Errorf("a delete stopped while it waited: %v, want ErrTenantPruneIncomplete and the cancellation", err)
	}
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if err := store.PruneTenant(ctx, f.pool, tenantID, store.AuditStamp{}); err != nil {
		t.Errorf("the next delete: %v", err)
	}
}

// Point 5. While a delete of the tenant runs, no status but offboarding is
// taken; a new display name and another tenant's status are. The delete then
// ends in success, where it stopped short of the tenant row before. Once a
// delete has ended part-way, and for a tenant an operator set to offboarding
// by hand, the status can be set back.
func TestTenantStatusStaysWhileItsDeleteRuns(t *testing.T) {
	f := newP547Fixture(t)
	ctx := context.Background()
	tenantID, scopes, raw := pruneWritersTenant(t, f, "stay", 1)
	f.block(t, scopes[0], "stay seed")
	otherID, _, _ := pruneWritersTenant(t, f, "stay-other", 1)
	set := func(id, status, name string) error {
		_, err := store.UpdateTenant(ctx, f.pool, id, status, name)
		return err
	}
	if err := errors.Join(set(tenantID, "offboarding", ""), set(tenantID, "active", "")); err != nil {
		t.Fatalf("offboarding set and taken back by hand, no delete running: %v", err)
	}

	stopped, stop := context.WithCancel(ctx)
	h := keyStepHold()
	first := make(chan error, 1)
	go func() { first <- store.PruneTenant(stopped, pruneHoldPool(t, f.dsn, h), tenantID, store.AuditStamp{}) }()
	waitPruneHeld(t, h, first)
	for _, status := range []string{"active", "suspended"} {
		if err := set(strings.ToUpper(tenantID), status, "renamed"); !errors.Is(err, store.ErrTenantDeleteRunning) {
			t.Errorf("status %s while the delete runs: %v, want ErrTenantDeleteRunning", status, err)
		}
	}
	if ar, err := auth.Authenticate(ctx, f.pool, raw); err != nil || ar.IsValid {
		t.Errorf("a key of the tenant after the refused change: valid %v, %v", ar.IsValid, err)
	}
	if err := errors.Join(set(tenantID, "", "stay renamed"), set(tenantID, "offboarding", ""), set(otherID, "suspended", ""), set(otherID, "active", "")); err != nil {
		t.Errorf("a display name, offboarding again, and another tenant's status: %v", err)
	}
	if n := countRows(t, f.pool, `SELECT count(*)::int FROM context_tenants WHERE id = $1::uuid AND status = 'offboarding' AND display_name = 'stay renamed'`, tenantID); n != 1 {
		t.Error("the tenant is not offboarding under its new name")
	}
	stop()
	close(h.release)
	if err := ends(t, "the stopped delete", first); !errors.Is(err, store.ErrTenantPruneIncomplete) {
		t.Fatalf("the stopped delete: %v, want ErrTenantPruneIncomplete", err)
	}
	if err := set(tenantID, "active", ""); err != nil {
		t.Errorf("active right after a delete that stopped part-way: %v", err)
	}

	h = keyStepHold()
	second := make(chan error, 1)
	go func() { second <- store.PruneTenant(ctx, pruneHoldPool(t, f.dsn, h), tenantID, store.AuditStamp{}) }()
	waitPruneHeld(t, h, second)
	if err := set(tenantID, "active", ""); !errors.Is(err, store.ErrTenantDeleteRunning) {
		t.Errorf("active while the second delete runs: %v, want ErrTenantDeleteRunning", err)
	}
	close(h.release)
	if err := ends(t, "the second delete", second); err != nil {
		t.Errorf("a delete beside a refused status change: %v", err)
	}
	if err := set(tenantID, "active", ""); !errors.Is(err, store.ErrTenantNotFound) {
		t.Errorf("active after the delete: %v, want ErrTenantNotFound", err)
	}
	if n := countRows(t, f.pool, `SELECT count(*)::int FROM pg_locks WHERE locktype = 'advisory' AND classid = hashtext('ctx:tenant-delete')::oid`); n != 0 {
		t.Errorf("%d mark(s) of a running delete left", n)
	}
}

// Point 5, the order: a status change that found no delete stands before its
// UPDATE when the delete begins. It holds the tenant's row since before that
// read, so the delete's own mark waits for it and comes after it: the tenant
// is offboarding, and the delete ends. Without the row held over the read,
// or with a mark that leaves out a tenant that is offboarding already (a
// repeated delete), the change landed on a tenant whose delete had begun.
func TestTenantStatusChangeBeforeTheDeletesMark(t *testing.T) {
	f := newP547Fixture(t)
	ctx := context.Background()
	for _, from := range []string{"active", "offboarding"} {
		t.Run("from "+from, func(t *testing.T) {
			tenantID, scopes, _ := pruneWritersTenant(t, f, "begin-"+from, 1)
			f.block(t, scopes[0], "begin seed")
			if _, err := store.UpdateTenant(ctx, f.pool, tenantID, from, ""); err != nil {
				t.Fatal(err)
			}
			h := newPruneHold(func(sql string) bool { return strings.Contains(sql, "NULLIF($2,'')") })
			set := make(chan error, 1)
			go func() {
				_, err := store.UpdateTenant(ctx, pruneHoldPool(t, f.dsn, h), tenantID, "active", "")
				set <- err
			}()
			waitPruneHeld(t, h, set)
			pool, log := loggedPool(t, f.dsn)
			pruned := make(chan error, 1)
			go func() { pruned <- store.PruneTenant(ctx, pool, tenantID, store.AuditStamp{}) }()
			past := false
			eventually(t, "the delete's mark waits for the tenant row, or the delete is past it", pruned, func() bool {
				past = len(log.at("ctx:run-tenant")) > 0
				return past || countRows(t, f.pool, `SELECT count(*)::int FROM pg_stat_activity
					WHERE query LIKE 'UPDATE context_tenants SET status = ''offboarding''%' AND wait_event_type = 'Lock' AND cardinality(pg_blocking_pids(pid)) > 0`) == 1
			})
			if past {
				t.Error("the delete went past its mark while a status change stood between its check and its UPDATE")
			}
			close(h.release)
			if err := ends(t, "the status change", set); err != nil {
				t.Errorf("the status change that came before the delete's mark: %v", err)
			}
			if err := ends(t, "the delete", pruned); err != nil {
				t.Errorf("the delete that began beside a status change: %v", err)
			}
		})
	}
}

// Point 5: two status changes of one tenant beside each other never take one
// another for a delete.
func TestTwoTenantStatusChangesSideBySide(t *testing.T) {
	f := newP547Fixture(t)
	tenantID, _, _ := pruneWritersTenant(t, f, "two", 1)
	held, hold := testdb.HoldCommitPool(t, f.dsn, func(sql string) bool { return strings.Contains(sql, "UPDATE context_tenants") })
	set := func(pool *pgxpool.Pool, status string, c chan<- error) {
		_, err := store.UpdateTenant(context.Background(), pool, tenantID, status, "")
		c <- err
	}
	first, second := make(chan error, 1), make(chan error, 1)
	go set(held, "suspended", first)
	pid := hold.Wait(t)
	go set(f.pool, "active", second)
	testdb.WaitBlockedBy(t, f.pool, pid, nil, "the second status change", "transactionid")
	hold.Release()
	if err := errors.Join(ends(t, "the first status change", first), ends(t, "the second status change", second)); err != nil {
		t.Errorf("two status changes of one tenant, no delete: %v", err)
	}
}

// Point 6. A scope mapping written without asking (an instance of an older
// version) between the last round's scope count and the tenant row's delete:
// the round holds the tenant row since before the count, so the mapping's
// foreign key waits for it and finds the tenant gone. Without the row lock
// the mapping committed in between and the row's delete cascaded it away:
// the delete answered success over a scope it had never read.
func TestTheLastRoundHoldsTheTenantRowOverItsScopeCount(t *testing.T) {
	f := newP547Fixture(t)
	ctx := context.Background()
	tenantID, scopes, _ := pruneWritersTenant(t, f, "lastrow", 1)
	f.block(t, scopes[0], "lastrow seed")
	h := newPruneHold(func(sql string) bool { return strings.Contains(sql, "DELETE FROM context_tenants WHERE id") })
	pruned := make(chan error, 1)
	go func() { pruned <- store.PruneTenant(ctx, pruneHoldPool(t, f.dsn, h), tenantID, store.AuditStamp{}) }()
	waitPruneHeld(t, h, pruned)

	const late = "lastrow-late"
	mapped := make(chan error, 1)
	go func() {
		_, err := f.pool.Exec(ctx, `INSERT INTO context_tenant_scopes (scope, tenant_id) VALUES ($1, $2::uuid)`, late, tenantID)
		mapped <- err
	}()
	var merr error
	waits := false
	eventually(t, "the mapping waits for the tenant row, or is written", nil, func() bool {
		select {
		case merr = <-mapped:
			return true
		default:
		}
		waits = countRows(t, f.pool, `SELECT count(*)::int FROM pg_stat_activity
			WHERE query LIKE 'INSERT INTO context_tenant_scopes%' AND wait_event_type = 'Lock' AND cardinality(pg_blocking_pids(pid)) > 0`) == 1
		return waits
	})
	close(h.release)
	if err := ends(t, "the delete", pruned); err != nil {
		t.Errorf("tenant-delete: %v", err)
	}
	if waits {
		merr = ends(t, "the mapping", mapped)
	}
	var pgErr *pgconn.PgError
	if !waits || !errors.As(merr, &pgErr) || pgErr.Code != "23503" {
		t.Errorf("a mapping between the count and the tenant row's delete: %v (waited: %v) — want it to wait and find no tenant (23503)", merr, waits)
	}
}

// Point 7. The keys the delete deletes leave their principals behind (the
// access log names its writer by them), but not the keys' labels in them: a
// principal of nobody any more has no name and no mail address. One that
// another key or an external login still belongs to keeps both, and so do
// the principals of other tenants' keys. The label stays in the key's
// 'delete' audit row.
func TestTenantDeleteClearsThePrincipalsOfItsKeys(t *testing.T) {
	f := newP547Fixture(t)
	ctx := context.Background()
	tenantID, scopes, raw := pruneWritersTenant(t, f, "prn", 1)
	rctx, ar := gateAuth(t, f.pool, raw)
	if _, err := store.UpsertBlocks(rctx, f.pool, []store.BatchUpsert{{Category: "learnings", Title: "prn", Content: "x", Scope: scopes[0], ScopeExplicit: true}},
		ar.ApiKeyID, f.set, &store.WriteBudget{APIKeyID: ar.ApiKeyID}); err != nil {
		t.Fatal(err)
	}
	mint := func(label, home, tenant string) (key, principal string) {
		k, _, err := store.CreateApiKey(ctx, f.pool, label, home, nil, tenant)
		if err != nil {
			t.Fatal(err)
		}
		if err := f.pool.QueryRow(ctx, `UPDATE context_principals p SET primary_email = $2 FROM context_api_keys k
			WHERE k.id = $1::uuid AND p.id = k.principal_id RETURNING p.id::text`, k.ID, label+"@example.net").Scan(&principal); err != nil {
			t.Fatal(err)
		}
		return k.ID, principal
	}
	_, alone := mint("prn alone", scopes[0], tenantID)
	_, foreignHome := mint("prn foreign home", scopes[0], store.DefaultTenantID)
	_, shared := mint("prn shared", scopes[0], tenantID)
	second, _ := mint("prn second key", "private", store.DefaultTenantID)
	_, login := mint("prn login", scopes[0], tenantID)
	_, bystander := mint("prn bystander", "private", store.DefaultTenantID)
	for _, stmt := range []struct {
		sql  string
		args []any
	}{
		{`UPDATE context_api_keys SET principal_id = $2::uuid WHERE id = $1::uuid`, []any{second, shared}},
		{`INSERT INTO context_external_identities (principal_id, provider, issuer, subject) VALUES ($1::uuid, 'github', 'https://example.net', 'prn')`, []any{login}},
	} {
		if _, err := f.pool.Exec(ctx, stmt.sql, stmt.args...); err != nil {
			t.Fatal(err)
		}
	}
	var writer string
	if err := f.pool.QueryRow(ctx, `SELECT principal_id::text FROM context_api_keys WHERE id = $1::uuid`, ar.ApiKeyID).Scan(&writer); err != nil {
		t.Fatal(err)
	}
	if err := store.PruneTenant(ctx, f.pool, tenantID, store.AuditStamp{}); err != nil {
		t.Fatalf("tenant-delete: %v", err)
	}
	named := func(id string) bool {
		var name, mail *string
		if err := f.pool.QueryRow(ctx, `SELECT display_name, primary_email FROM context_principals WHERE id = $1::uuid`, id).Scan(&name, &mail); err != nil {
			t.Fatalf("principal %s: %v", id, err)
		}
		return name != nil || mail != nil
	}
	for what, id := range map[string]string{"the tenant's writing key": writer, "the tenant's other key": alone, "a key homed in the tenant's scope": foreignHome} {
		if named(id) {
			t.Errorf("the principal of %s still has a name", what)
		}
	}
	for what, id := range map[string]string{"another key's too": shared, "an external login's": login, "a key of another tenant": bystander} {
		if !named(id) {
			t.Errorf("the principal that is %s lost its name", what)
		}
	}
	if n := countRows(t, f.pool, `SELECT count(*)::int FROM context_access_log WHERE principal_id = $1::uuid AND api_key_id IS NULL`, writer); n == 0 {
		t.Error("the access log no longer names the writer's principal")
	}
	rows, err := f.pool.Query(ctx, `SELECT old_value->>'label' FROM context_settings_audit WHERE entity_type = 'api_key' AND action = 'delete' AND old_value->>'label' LIKE 'prn%'`)
	if err != nil {
		t.Fatal(err)
	}
	labels, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(labels, "prn alone") {
		t.Errorf("the delete audit rows name %v, want the deleted keys' labels in them", labels)
	}
}

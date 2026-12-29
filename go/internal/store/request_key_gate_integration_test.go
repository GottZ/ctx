//go:build integration

// Issue #555, review round: the gate a request's write holds (a shared
// advisory lock per key, store.holdRequestKey) and the one a server run's
// write holds (per tenant, store.holdRunTenant), against the tenant-delete
// that takes the first exclusively, in its key step, for every key it deletes
// or takes a scope from, and waits for the holders of the second.
package store_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/auth"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// gateAuth authenticates the plaintext key raw as a request's middleware does
// and returns the context its writes carry.
func gateAuth(t *testing.T, pool *pgxpool.Pool, raw string) (context.Context, *auth.AuthResult) {
	t.Helper()
	ar, err := auth.Authenticate(context.Background(), pool, raw)
	if err != nil || !ar.IsValid {
		t.Fatalf("authenticate: %+v, %v", ar, err)
	}
	return requestCtx(context.Background(), ar), ar
}

// nextMultiXact is the next MultiXact id the last checkpoint recorded, after
// a checkpoint.
func nextMultiXact(t *testing.T, pool *pgxpool.Pool) int64 {
	t.Helper()
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `CHECKPOINT`); err != nil {
		t.Fatalf("checkpoint: %v", err)
	}
	var n string
	if err := pool.QueryRow(ctx, `SELECT next_multixact_id::text FROM pg_control_checkpoint()`).Scan(&n); err != nil {
		t.Fatalf("next multixact: %v", err)
	}
	var v int64
	if _, err := fmt.Sscan(n, &v); err != nil {
		t.Fatalf("next multixact %q: %v", n, err)
	}
	return v
}

// TestRequestKeyGateMakesNoMultiXact: a request's write holds its key's gate
// while the key authenticates 20 more times (each authentication writes the
// key row's last_used_at). The gate lives in the lock manager, so the key row
// gets no MultiXact; the key row's FOR KEY SHARE held over the write (the
// first form of #555) gave it one, for every authentication beside a holder.
func TestRequestKeyGateMakesNoMultiXact(t *testing.T) {
	f := newP547Fixture(t)
	ctx := context.Background()
	_, scopes, raw := pruneWritersTenant(t, f, "gmx", 1)
	rctx, ar := gateAuth(t, f.pool, raw)
	held, hold := testdb.HoldCommitPool(t, f.dsn, func(sql string) bool { return strings.Contains(sql, "INSERT INTO context_blocks") })
	before := nextMultiXact(t, f.pool)
	done := make(chan error, 1)
	go func() {
		_, err := store.UpsertBlock(rctx, held, "learnings", "gmx held", "a held write", nil, nil, scopes[0], true, store.SensitivityWrite{}, "")
		done <- err
	}()
	hold.Wait(t)
	for i := range 20 {
		var ok bool
		if err := f.pool.QueryRow(ctx, `SELECT is_valid FROM ctx_auth_by_id($1::uuid)`, ar.ApiKeyID).Scan(&ok); err != nil || !ok {
			t.Fatalf("authentication %d beside the held write: %v, %v", i, ok, err)
		}
	}
	hold.Release()
	if err := <-done; err != nil {
		t.Fatalf("held write: %v", err)
	}
	if after := nextMultiXact(t, f.pool); after != before {
		t.Fatalf("%d MultiXacts created by 20 authentications beside one held write — want 0", after-before)
	}
}

// TestKeyStepNotStarvedByOverlappingWriters: eight writers of the tenant's
// key, each a block batch of 20 items in a loop without a pause, so their
// transactions overlap all the time; a tenant-delete beside them. The key
// step waits only for the transactions that hold the gate when it asks for
// it — the lock manager queues every later shared request behind its
// exclusive one. One batch stands at its COMMIT, so the key step has a holder
// to wait for as long as the test looks: the other seven write on beside that
// holder, and from the key step's request on each of them ends the batch it
// is in and queues behind the request. Until the key step has asked, the
// writers go on past it, so it has to ask at once. Until it lists the gates it
// takes, the delete sends nothing twice, word for word: no statement within one
// transaction, no whole transaction, no statement outside one, and a batch counts
// as one statement. What asks again is a poll. One thing the delete does ask
// again, whether a server run's write still holds the tenant's gate: here one
// holds it as the delete starts and ends once the delete has found it twice. The
// statement after the list is the one that asks for the first gate. In that
// transaction each statement up to the list answers, and the one that asks queues,
// before the writers have ended more than the batches they had open (openBatches).
// The one that asks does not answer beside the held batch — one that does gave up
// (a try, a lock timeout) and has to ask again. Then the held batch commits, and
// the delete ends. What is compared is who got the gate after whom; how long a
// batch takes, and with it the key step's wait, depends on the host. A key step
// that comes late with nothing sent in that transaction meanwhile is a slow host
// to this test.
func TestKeyStepNotStarvedByOverlappingWriters(t *testing.T) {
	const writers = 8
	// The batches that may end while the key step's statement on the gate is out
	// and its request not in the queue: the one each writer beside the held one
	// had open as the statement went out, or had committed and not counted yet.
	// One more took the gate after that. The seven write into the same scopes,
	// which a batch locks, so their batches end one after the other: eight of
	// them, against one statement that has nothing to do but queue. The same goes
	// for each statement the transaction sends before that one: its begin, the
	// turn, which no other delete holds here, and the list of the gates, which
	// reads and waits for nobody. Measured without a fault, idle and with 8 tests
	// on 2 cores: 0 or 1. A statement that tries for 2 s and queues only then lets
	// eight by on an idle host within the first half second. With 8 tests on 2
	// cores the batches are slow too: such runs were red in 21 of 24 in one
	// measurement and in 0 to 5 of 24 on a busier host. That is a gap in what the
	// test catches there, not a test that wavers without a fault.
	const openBatches = writers - 1
	f := newP547Fixture(t)
	ctx := testdb.HangGuard(t)
	tenantID, scopes, raw := pruneWritersTenant(t, f, "gst", 3)
	pool := zzGatePool(t, f.dsn, 16)
	// Opened before the held pool, so closed after the held batch is let go.
	keyStepSQL := &keyStepTracer{open: openBatches}
	deletes := mkTracedPool(t, f.pool, keyStepSQL)
	held, hold := testdb.HoldCommitPool(t, f.dsn, func(sql string) bool { return strings.Contains(sql, "INSERT INTO context_blocks") })
	rctx, ar := gateAuth(t, pool, raw)
	stop := make(chan struct{})
	end := sync.OnceFunc(func() { close(stop) })
	t.Cleanup(end) // before the pools close: a failed step leaves no writer running
	var wg sync.WaitGroup
	var written [writers]atomic.Int64
	var refused atomic.Int64
	var failed atomic.Value
	for g := range writers {
		// A batch locks its scopes until it ends, so the held one writes into a
		// scope of its own; the others share two.
		on, into := pool, scopes[:2]
		if g == 0 {
			on, into = held, scopes[2:]
		}
		wg.Go(func() {
			for i := 0; ; i++ {
				select {
				case <-stop:
					return
				default:
				}
				items := make([]store.BatchUpsert, 20)
				for k := range items {
					items[k] = store.BatchUpsert{Category: "learnings", Title: fmt.Sprintf("gst %d %d %d", g, i, k), Content: "overlapping", Scope: into[k%len(into)], ScopeExplicit: true}
				}
				_, err := store.UpsertBlocks(rctx, on, items, ar.ApiKeyID, f.set, nil)
				switch {
				case err == nil:
					written[g].Add(1)
				case errors.Is(err, store.ErrRequestKeyGone):
					refused.Add(1)
					return
				default:
					failed.CompareAndSwap(nil, err.Error())
					return
				}
			}
		})
	}
	counts := func() (n [writers]int64) {
		for g := range n {
			n[g] = written[g].Load()
		}
		return n
	}
	// Set before the delete starts, which is the first to send on its pool.
	keyStepSQL.ended = func() (sum int64) {
		for _, n := range counts() {
			sum += n
		}
		return sum
	}
	pruned := make(chan error, 1)
	await := func(step string, done func() bool) {
		t.Helper()
		for {
			ok := done()
			if msg := failed.Load(); msg != nil {
				t.Fatalf("until %s: a writer failed: %v", step, msg)
			}
			if what := keyStepSQL.late.Load(); what != nil {
				t.Fatalf("until %s: the key step did not come to the gates at once, and the writers go on past it: %s", step, *what)
			}
			if sql := keyStepSQL.between.Load(); sql != nil {
				t.Fatalf("until %s: the key step listed the gates it takes and then sent a statement that asks for none — it did not queue, and the writers go on past it: %s", step, *sql)
			}
			// Read after done: a request seen in the queue that is not the
			// key step's first was sent after the first had answered.
			if keyStepSQL.answered.Load() {
				t.Fatalf("until %s: the key step's first statement on the gate answered beside a batch that holds it — the key step did not queue, and the writers go on past it", step)
			}
			if ok {
				return
			}
			select {
			case err := <-pruned:
				t.Fatalf("until %s: the tenant-delete ended beside a batch that holds the gate (%v)", step, err)
			case <-ctx.Done():
				t.Fatalf("until %s: %v", step, ctx.Err())
			case <-time.After(2 * time.Millisecond):
			}
		}
	}
	hold.Wait(t)
	before := counts()
	await("every other writer has written beside the held batch", func() bool {
		for g, n := range counts() {
			if g != 0 && n == before[g] {
				return false
			}
		}
		return true
	})
	run, err := pool.Begin(ctx)
	if err == nil {
		t.Cleanup(func() { _ = run.Rollback(context.Background()) }) // before the pool closes
		err = store.HoldRunTenant(ctx, run, tenantID)
	}
	if err != nil {
		t.Fatalf("a server run's write takes the tenant's gate: %v", err)
	}
	start := time.Now()
	go func() { pruned <- store.PruneTenant(ctx, deletes, tenantID, store.AuditStamp{}) }()
	await("the delete looks again for the run's write", func() bool {
		if keyStepSQL.listed.Load() {
			t.Fatal("the key step listed the gates it takes beside a run's write that holds the tenant's gate — the delete did not wait for it")
		}
		return keyStepSQL.looks.Load() > 1
	})
	if err := run.Rollback(ctx); err != nil {
		t.Fatalf("the run's write ends: %v", err)
	}
	// The queue of the key's gate: the key step's request, the writers'.
	queue := func() (keyStep, shared int) {
		t.Helper()
		if err := pool.QueryRow(ctx, `SELECT count(*) FILTER (WHERE mode = 'ExclusiveLock')::int, count(*) FILTER (WHERE mode = 'ShareLock')::int
			  FROM pg_locks WHERE locktype = 'advisory' AND NOT granted
			   AND classid = hashtext('ctx:request-key')::oid AND objid = hashtext($1::uuid::text)::oid`, ar.ApiKeyID).Scan(&keyStep, &shared); err != nil {
			t.Fatalf("the gate's queue: %v", err)
		}
		return keyStep, shared
	}
	await("the key step waits for the gate", func() bool {
		// Counted before the queue is read: these ended without the request in it.
		var passed int64
		if from := keyStepSQL.asked.Load(); from != nil {
			passed = keyStepSQL.ended() - *from
		}
		keyStep, _ := queue()
		if keyStep == 0 && passed > openBatches {
			t.Fatalf("%d batches ended while the key step's statement on the gate was out and its request not in the queue, want at most the %d that were open — the statement did not queue, and the writers go on past it", passed, openBatches)
		}
		return keyStep > 0
	})
	asked := counts()
	// Counted after the request was seen in the queue, a writer has at most
	// one batch to come: the one that held the gate by then, or one committed
	// and not counted yet. A second took the gate past the request.
	noneBarged := func() {
		t.Helper()
		for g, n := range counts() {
			if n -= asked[g]; n > 1 {
				t.Fatalf("writer %d got %d batches through after the key step had asked for the gate — the key step waits behind the writers' stream", g, n)
			}
		}
	}
	await("the other writers queue behind the key step", func() bool {
		noneBarged()
		keyStep, shared := queue()
		return keyStep > 0 && shared == writers-1
	})
	hold.Release()
	perr := <-pruned
	took := time.Since(start)
	end()
	wg.Wait()
	if msg := failed.Load(); msg != nil {
		t.Fatalf("a writer failed: %v", msg)
	}
	if perr != nil {
		t.Fatalf("tenant-delete: %v", perr)
	}
	noneBarged()
	if !keyStepSQL.listed.Load() || !keyStepSQL.answered.Load() {
		t.Fatalf("seen on the delete's pool: the list of gates %v, a statement that names the gate %v, want both — the test did not see the key step ask for it", keyStepSQL.listed.Load(), keyStepSQL.answered.Load())
	}
	// The held batch's writer may stop before it asks again.
	if n := refused.Load(); n < writers-1 {
		t.Fatalf("%d writers refused, want the %d that queued behind the key step", n, writers-1)
	}
	if blocks, links, other, tenant := pruneLeftovers(t, f.pool, tenantID, scopes); blocks+links+other+tenant != 0 {
		t.Fatalf("%d blocks, %d links, %d other rows, tenant %d left", blocks, links, other, tenant)
	}
	t.Logf("8 overlapping writers: batches per writer %v when the key step had asked for the gate, %v in the end; the delete took %s",
		asked, counts(), took.Round(time.Millisecond))
}

// keyStepTracer watches, on the delete's pool, the key step come to the gates
// of the keys that go: that the delete sends nothing twice until it lists them,
// the transaction that lists them, and in it the first statement that asks for
// one. That a transaction is this one shows only when it sends the list, so
// what was out too long in the delete's current transaction is kept until then.
// The delete sends one statement after the other: sent, done and slow are its
// goroutine's alone.
type keyStepTracer struct {
	open     int64                  // the batches that may end while one statement is out
	ended    func() int64           // the batches that have ended so far
	sent     []string               // the statements of the delete's current transaction
	done     []string               // its transactions that have ended, and its statements outside one
	slow     string                 // the first in its current transaction that was out for longer than open
	late     atomic.Pointer[string] // what kept it from the gates: sent twice, or slow in the transaction that has listed them
	looks    atomic.Int64           // its looks for a run's write that found one
	listed   atomic.Bool            // the list has answered
	between  atomic.Pointer[string] // the first statement after the list, if it does not name the gate
	asked    atomic.Pointer[int64]  // ended, as the first statement that names the gate went out
	answered atomic.Bool            // one that names it has answered
}

type keyStepTracerKey struct{}

// starts is called as sql goes out: a statement, or a batch as one (its
// statements joined). What it puts into the context is called with the rows of
// the answer.
func (k *keyStepTracer) starts(ctx context.Context, conn *pgx.Conn, sql string) context.Context {
	answers := func(int64) {}
	switch from := k.ended(); {
	case strings.Contains(sql, "'ctx:request-key'"):
		k.asked.CompareAndSwap(nil, &from)
		answers = func(int64) { k.answered.Store(true) }
	case k.asked.Load() != nil:
	case k.listed.Load():
		k.between.CompareAndSwap(nil, &sql)
	default:
		if conn.PgConn().TxStatus() == 'I' { // a transaction's begin, or a statement outside one
			k.sent, k.slow = nil, ""
		}
		k.once(k.sent, sql)
		k.sent = append(k.sent, sql)
		answers = func(rows int64) {
			if n := k.ended() - from; n > k.open && k.slow == "" {
				k.slow = fmt.Sprintf("%d batches ended, want at most the %d that were open, while one statement of its transaction was out: %s", n, k.open, sql)
			}
			if strings.HasSuffix(sql, store.PruneKeyDeleteGatesSQLForTest) {
				if what := k.slow; what != "" {
					k.late.CompareAndSwap(nil, &what)
				}
				k.listed.Store(true)
			}
			if conn.PgConn().TxStatus() != 'I' {
				return
			}
			all := strings.Join(k.sent, "; ")
			if all == store.RunTenantHoldersSQLForTest && rows > 0 {
				k.looks.Add(1) // so it has to look again
				return
			}
			k.once(k.done, all)
			k.done = append(k.done, all)
		}
	}
	return context.WithValue(ctx, keyStepTracerKey{}, answers)
}

// once notes that the delete sends what for the second time.
func (k *keyStepTracer) once(before []string, what string) {
	if slices.Contains(before, what) {
		what = "before it listed them, the delete sent something twice, as a poll does (if it does not poll, send it once or in one batch, or except it in keyStepTracer as the look for a run's write is): " + what
		k.late.CompareAndSwap(nil, &what)
	}
}

func (k *keyStepTracer) answers(ctx context.Context, rows int64) {
	if answers, ok := ctx.Value(keyStepTracerKey{}).(func(int64)); ok {
		answers(rows)
	}
}

func (k *keyStepTracer) TraceQueryStart(ctx context.Context, conn *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
	return k.starts(ctx, conn, d.SQL)
}

func (k *keyStepTracer) TraceQueryEnd(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryEndData) {
	k.answers(ctx, d.CommandTag.RowsAffected())
}

func (k *keyStepTracer) TraceBatchStart(ctx context.Context, conn *pgx.Conn, d pgx.TraceBatchStartData) context.Context {
	var all []string
	for _, q := range d.Batch.QueuedQueries {
		all = append(all, q.SQL)
	}
	return k.starts(ctx, conn, strings.Join(all, "; "))
}

func (k *keyStepTracer) TraceBatchQuery(context.Context, *pgx.Conn, pgx.TraceBatchQueryData) {}

func (k *keyStepTracer) TraceBatchEnd(ctx context.Context, _ *pgx.Conn, _ pgx.TraceBatchEndData) {
	k.answers(ctx, 0)
}

// zzGatePool is a pool of n connections on dsn.
func zzGatePool(t *testing.T, dsn string, n int32) *pgxpool.Pool {
	t.Helper()
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	cfg.MaxConns = n
	p, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Close)
	return p
}

// TestKeyStepBesideAWriterOfAnotherInstance: the request's write runs on one
// pool (an instance), the tenant-delete on another; the write is held at its
// COMMIT. The delete's key step waits on the gate (advisory locks are
// database-wide), the write commits, the delete's passes after the key step
// delete its row, and the next write of the same request is refused.
func TestKeyStepBesideAWriterOfAnotherInstance(t *testing.T) {
	f := newP547Fixture(t)
	ctx := context.Background()
	tenantID, scopes, raw := pruneWritersTenant(t, f, "gin", 1)
	rctx, _ := gateAuth(t, f.pool, raw)
	instance1, hold := testdb.HoldCommitPool(t, f.dsn, func(sql string) bool { return strings.Contains(sql, "INSERT INTO context_blocks") })
	done := make(chan error, 1)
	go func() {
		_, err := store.UpsertBlock(rctx, instance1, "learnings", "gin held", "held at its commit", nil, nil, scopes[0], true, store.SensitivityWrite{}, "")
		done <- err
	}()
	pid := hold.Wait(t)
	pruned := make(chan error, 1)
	go func() { pruned <- store.PruneTenant(ctx, f.pool, tenantID, store.AuditStamp{}) }()
	testdb.WaitBlockedBy(t, f.pool, pid, nil, "the key step of the other instance", "advisory")
	hold.Release()
	if err := <-done; err != nil {
		t.Fatalf("held write: %v", err)
	}
	if err := <-pruned; err != nil {
		t.Fatalf("tenant-delete: %v", err)
	}
	if blocks, links, other, tenant := pruneLeftovers(t, f.pool, tenantID, scopes); blocks+links+other+tenant != 0 {
		t.Fatalf("%d blocks, %d links, %d other rows, tenant %d left", blocks, links, other, tenant)
	}
	if _, err := store.UpsertBlock(rctx, instance1, "learnings", "gin after", "after the delete", nil, nil, scopes[0], true, store.SensitivityWrite{}, ""); !errors.Is(err, store.ErrRequestKeyGone) {
		t.Fatalf("a write of the same request after the delete: %v, want ErrRequestKeyGone", err)
	}
}

// TestRequestKeyGateHashCollision: two keys of two tenants whose ids hash to
// one gate. A write of the first key is held at its COMMIT while the second
// tenant is deleted: the delete's key step waits for it (the shared lock),
// then both go on — the write committed and stays (its tenant lives), and the
// first key writes on. A collision costs waiting, not a wrong answer.
func TestRequestKeyGateHashCollision(t *testing.T) {
	f := newP547Fixture(t)
	ctx := context.Background()
	_, scopesA, rawA := pruneWritersTenant(t, f, "gha", 1)
	tenantB, scopesB, rawB := pruneWritersTenant(t, f, "ghb", 1)
	// Two uuids with one hashtext: no production path picks a key's id, so
	// the fixture gives the two keys these ids by hand, before anything names
	// them.
	var idA, idB string
	if err := f.pool.QueryRow(ctx, `
		WITH u AS (SELECT gen_random_uuid() AS id FROM generate_series(1, 300000))
		SELECT min(id::text), max(id::text) FROM u GROUP BY hashtext(id::text) HAVING count(*) > 1 LIMIT 1`).Scan(&idA, &idB); err != nil {
		t.Fatalf("find a hash collision: %v", err)
	}
	for _, k := range []struct{ raw, id string }{{rawA, idA}, {rawB, idB}} {
		ar, err := auth.Authenticate(ctx, f.pool, k.raw)
		if err != nil || !ar.IsValid {
			t.Fatalf("authenticate: %v", err)
		}
		if _, err := f.pool.Exec(ctx, `UPDATE context_api_keys SET id = $2::uuid WHERE id = $1::uuid`, ar.ApiKeyID, k.id); err != nil {
			t.Fatalf("give the key its id: %v", err)
		}
	}
	var same bool
	if err := f.pool.QueryRow(ctx, `SELECT hashtext($1::uuid::text) = hashtext($2::uuid::text)`, idA, idB).Scan(&same); err != nil || !same {
		t.Fatalf("the two ids do not collide: %v", err)
	}
	ctxA, arA := gateAuth(t, f.pool, rawA)
	if arA.ApiKeyID != idA {
		t.Fatalf("key A authenticated as %s, want %s", arA.ApiKeyID, idA)
	}
	held, hold := testdb.HoldCommitPool(t, f.dsn, func(sql string) bool { return strings.Contains(sql, "INSERT INTO context_blocks") })
	done := make(chan error, 1)
	go func() {
		_, err := store.UpsertBlock(ctxA, held, "learnings", "gha held", "held while the other tenant is deleted", nil, nil, scopesA[0], true, store.SensitivityWrite{}, "")
		done <- err
	}()
	pid := hold.Wait(t)
	pruned := make(chan error, 1)
	go func() { pruned <- store.PruneTenant(ctx, f.pool, tenantB, store.AuditStamp{}) }()
	testdb.WaitBlockedBy(t, f.pool, pid, nil, "the other tenant's key step", "advisory")
	hold.Release()
	if err := <-done; err != nil {
		t.Fatalf("held write of key A: %v", err)
	}
	if err := <-pruned; err != nil {
		t.Fatalf("tenant-delete of B: %v", err)
	}
	if _, err := store.UpsertBlock(ctxA, f.pool, "learnings", "gha after", "after the other delete", nil, nil, scopesA[0], true, store.SensitivityWrite{}, ""); err != nil {
		t.Fatalf("key A after B's delete: %v", err)
	}
	var a, b int
	_ = f.pool.QueryRow(ctx, `SELECT count(*)::int FROM context_blocks WHERE scope = $1`, scopesA[0]).Scan(&a)
	_ = f.pool.QueryRow(ctx, `SELECT count(*)::int FROM context_blocks WHERE scope = $1`, scopesB[0]).Scan(&b)
	if a != 2 || b != 0 {
		t.Fatalf("blocks: %d in A's scope (want 2), %d in B's (want 0)", a, b)
	}
}

// TestTenantPruneEndsBesideAWriterWithoutAGate: four writers that hold no
// gate (a writer of an older binary, a path without a key) write into the
// tenant's scopes as fast as they can for the whole delete. The delete
// cannot outrun them, but it ends: its passes end on a batch that drains
// what is there, and the closing rounds give up with an answer that says so.
// Before, the block pass ended only on a batch that found nothing — beside
// such writers it never did (the CI's pair test stood ten minutes in one).
func TestTenantPruneEndsBesideAWriterWithoutAGate(t *testing.T) {
	f := newP547Fixture(t)
	tenantID, scopes, _ := pruneWritersTenant(t, f, "gng", 2)
	stop := make(chan struct{})
	var wg sync.WaitGroup
	var written atomic.Int64
	for g := range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; ; i++ {
				select {
				case <-stop:
					return
				default:
				}
				if _, err := store.UpsertBlock(context.Background(), f.pool, "learnings", fmt.Sprintf("gng %d %d", g, i), "no gate", nil, nil, scopes[i%2], true, store.SensitivityWrite{}, ""); err == nil {
					written.Add(1)
				}
			}
		}()
	}
	// The delete starts beside writers that write: without one write through
	// it would run alone and prove nothing.
	for wait := time.Now(); written.Load() == 0; time.Sleep(5 * time.Millisecond) {
		if time.Since(wait) > 10*time.Second {
			close(stop)
			wg.Wait()
			t.Fatal("no writer without a gate got a write through within 10 s")
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	start := time.Now()
	perr := store.PruneTenant(ctx, f.pool, tenantID, store.AuditStamp{})
	took := time.Since(start)
	close(stop)
	wg.Wait()
	if errors.Is(perr, context.DeadlineExceeded) || ctx.Err() != nil {
		t.Fatalf("the delete did not end within 20 s beside writers without a gate (%d writes): %v", written.Load(), perr)
	}
	if perr != nil && !errors.Is(perr, store.ErrTenantPruneIncomplete) {
		t.Fatalf("tenant-delete: %v", perr)
	}
	t.Logf("the delete ended after %s beside %d writes without a gate: %v", took.Round(time.Millisecond), written.Load(), perr)
}

// TestTenantDeleteBesideARunWrite: a server run's write for the tenant
// (store.WithRunTenant) held at its COMMIT makes the delete wait for it before
// its key step, and the passes delete its row; a run's write after the
// delete's first step writes nothing (ErrRunTenantGone) — also one that comes after the
// whole delete, when the scope belongs to no tenant — and the next tenant
// with the slug reads nothing of it.
func TestTenantDeleteBesideARunWrite(t *testing.T) {
	f := newP547Fixture(t)
	ctx := context.Background()
	tenantID, scopes, _ := pruneWritersTenant(t, f, "grun", 1)
	run := store.WithRunTenant(ctx, tenantID)
	held, hold := testdb.HoldCommitPool(t, f.dsn, func(sql string) bool { return strings.Contains(sql, "INSERT INTO context_blocks") })
	done := make(chan error, 1)
	go func() {
		_, err := store.UpsertBlock(run, held, "index", "grun digest", "a run's map", nil, nil, scopes[0], true, store.SensitivityWrite{}, "")
		done <- err
	}()
	hold.Wait(t)
	pool, log := loggedPool(t, f.dsn)
	pruned := make(chan error, 1)
	go func() { pruned <- store.PruneTenant(ctx, pool, tenantID, store.AuditStamp{}) }()
	// The delete has looked for the gate's holders twice: it waits.
	eventually(t, "the delete waits for the run's write", pruned, func() bool { return len(log.at("ctx:run-tenant")) >= 2 })
	hold.Release()
	if err := <-done; err != nil {
		t.Fatalf("held run write: %v", err)
	}
	if err := <-pruned; err != nil {
		t.Fatalf("tenant-delete: %v", err)
	}
	if _, err := store.UpsertBlock(run, f.pool, "index", "grun late", "a run that read the tenant before its delete", nil, nil, scopes[0], true, store.SensitivityWrite{}, ""); !errors.Is(err, store.ErrRunTenantGone) {
		t.Fatalf("a run's write after the delete: %v, want ErrRunTenantGone", err)
	}
	next, err := store.CreateTenant(ctx, f.pool, "grun", "grun")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.AssignTenantScope(ctx, f.pool, next.ID, scopes[0], nil); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := f.pool.QueryRow(ctx, `SELECT count(*)::int FROM context_blocks WHERE scope = $1`, scopes[0]).Scan(&n); err != nil || n != 0 {
		t.Fatalf("the next owner of %s finds %d blocks (%v), want 0", scopes[0], n, err)
	}
}

// TestTenantDeleteTakesItsScopesFromOtherKeys (B2): a server-admin mints two
// keys of the default tenant that name the tenant's scopes — one with its
// home in the first, one with the second in its allowed and write scopes —
// and both write there in requests that authenticated before the delete. The
// delete deletes the first key (its home dies) and takes the scope from the
// second (it lives on): neither request writes into the tenant's scopes after
// the key step, a write of the second key that was held at its COMMIT across
// the key step is deleted with the tenant, the second key still writes its
// own home, and a new authentication of it names none of the scopes the next
// owner of the slug gets.
func TestTenantDeleteTakesItsScopesFromOtherKeys(t *testing.T) {
	f := newP547Fixture(t)
	ctx := context.Background()
	tenantID, scopes, _ := pruneWritersTenant(t, f, "gfk", 2)
	_, rawHome, err := store.CreateApiKey(ctx, f.pool, "bridge home", scopes[0], nil, store.DefaultTenantID)
	if err != nil {
		t.Fatal(err)
	}
	_, rawList, err := store.MintKeyWithQuota(ctx, f.pool, "bridge list", "private", []string{"private", scopes[1]}, []string{scopes[1]}, store.DefaultTenantID, "member", "optional", nil, store.AuditStamp{})
	if err != nil {
		t.Fatal(err)
	}
	homeCtx, arHome := gateAuth(t, f.pool, rawHome)
	listCtx, arList := gateAuth(t, f.pool, rawList)
	held, hold := testdb.HoldCommitPool(t, f.dsn, func(sql string) bool { return strings.Contains(sql, "INSERT INTO context_blocks") })
	done := make(chan error, 1)
	go func() {
		_, err := store.UpsertBlock(listCtx, held, "learnings", "gfk held", "held across the key step", nil, nil, scopes[1], true, store.SensitivityWrite{}, "")
		done <- err
	}()
	pid := hold.Wait(t)
	pruned := make(chan error, 1)
	go func() { pruned <- store.PruneTenant(ctx, f.pool, tenantID, store.AuditStamp{}) }()
	testdb.WaitBlockedBy(t, f.pool, pid, nil, "the key step", "advisory")
	hold.Release()
	if err := <-done; err != nil {
		t.Fatalf("held write of the listing key: %v", err)
	}
	if err := <-pruned; err != nil {
		t.Fatalf("tenant-delete: %v", err)
	}
	if blocks, links, other, tenant := pruneLeftovers(t, f.pool, tenantID, scopes); blocks+links+other+tenant != 0 {
		t.Fatalf("%d blocks, %d links, %d other rows, tenant %d left", blocks, links, other, tenant)
	}
	if _, err := store.UpsertBlock(homeCtx, f.pool, "learnings", "gfk home late", "x", nil, nil, scopes[0], true, store.SensitivityWrite{}, ""); !errors.Is(err, store.ErrRequestKeyGone) {
		t.Fatalf("the home key's request after the delete: %v, want ErrRequestKeyGone", err)
	}
	if _, err := store.UpsertBlock(listCtx, f.pool, "learnings", "gfk list late", "x", nil, nil, scopes[1], true, store.SensitivityWrite{}, ""); !errors.Is(err, store.ErrRequestKeyGone) {
		t.Fatalf("the listing key's request (authenticated before) after the delete: %v, want ErrRequestKeyGone", err)
	}
	var homeLeft int
	if err := f.pool.QueryRow(ctx, `SELECT count(*)::int FROM context_api_keys WHERE id = $1::uuid`, arHome.ApiKeyID).Scan(&homeLeft); err != nil || homeLeft != 0 {
		t.Fatalf("the key whose home was the tenant's scope: %d rows (%v), want 0", homeLeft, err)
	}
	listAgain, ar2 := gateAuth(t, f.pool, rawList)
	for _, s := range append(append(append([]string{ar2.HomeScope}, ar2.AllowedScopes...), ar2.WriteScopes...), ar2.ReadScopes...) {
		if s == scopes[0] || s == scopes[1] {
			t.Fatalf("the listing key still names %s after the delete: %+v", s, ar2)
		}
	}
	if ar2.ApiKeyID != arList.ApiKeyID {
		t.Fatalf("the listing key changed its id")
	}
	if _, err := store.UpsertBlock(listAgain, f.pool, "learnings", "gfk own", "its own home", nil, nil, "private", true, store.SensitivityWrite{}, ""); err != nil {
		t.Fatalf("the listing key in its own home after the delete: %v", err)
	}
}

// TestRequestKeyGateQueueProbe (opt-in, CTX_P555_QUEUE_PROBE=1): the two
// locks side by side, outside the store — eight sessions that hold a shared
// lock in overlapping transactions of 2–6 ms without a pause, and one session
// that asks for the exclusive one 50 times (rolled back each time): the key
// row's FOR KEY SHARE against its DELETE, and the advisory gate against its
// exclusive form. It prints the waits of the exclusive side.
func TestRequestKeyGateQueueProbe(t *testing.T) {
	if os.Getenv("CTX_P555_QUEUE_PROBE") != "1" {
		t.Skip("opt-in: CTX_P555_QUEUE_PROBE=1")
	}
	f := newP547Fixture(t)
	ctx := context.Background()
	_, _, raw := pruneWritersTenant(t, f, "gqp", 1)
	_, ar := gateAuth(t, f.pool, raw)
	pool := zzGatePool(t, f.dsn, 16)
	forms := []struct{ name, share, exclusive string }{
		{"key row FOR KEY SHARE / DELETE", `SELECT 1 FROM context_api_keys WHERE id = $1::uuid FOR KEY SHARE`, `DELETE FROM context_api_keys WHERE id = $1::uuid`},
		{"advisory gate shared / exclusive", `SELECT pg_advisory_xact_lock_shared(hashtext('ctx:request-key'), hashtext($1::uuid::text))`, `SELECT pg_advisory_xact_lock(hashtext('ctx:request-key'), hashtext($1::uuid::text))`},
	}
	for _, form := range forms {
		stop := make(chan struct{})
		var wg sync.WaitGroup
		for g := range 8 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				time.Sleep(time.Duration(g) * time.Millisecond)
				for i := 0; ; i++ {
					select {
					case <-stop:
						return
					default:
					}
					tx, err := pool.Begin(ctx)
					if err != nil {
						return
					}
					_, _ = tx.Exec(ctx, form.share, ar.ApiKeyID)
					time.Sleep(time.Duration(2+(g+i)%5) * time.Millisecond)
					_ = tx.Commit(ctx)
				}
			}()
		}
		time.Sleep(300 * time.Millisecond)
		var waits []time.Duration
		for range 50 {
			tx, err := pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			began := time.Now()
			if _, err := tx.Exec(ctx, form.exclusive, ar.ApiKeyID); err != nil {
				t.Fatalf("%s: %v", form.name, err)
			}
			waits = append(waits, time.Since(began))
			_ = tx.Rollback(ctx)
			time.Sleep(10 * time.Millisecond)
		}
		close(stop)
		wg.Wait()
		t.Logf("%-34s exclusive side, 50 asks beside 8 overlapping holders: p50 %s, p90 %s, max %s",
			form.name, pct(waits, 0.5), pct(waits, 0.9), pct(waits, 1))
	}
}

// pct is the q-quantile of ds.
func pct(ds []time.Duration, q float64) time.Duration {
	s := append([]time.Duration(nil), ds...)
	for i := range s {
		for j := i + 1; j < len(s); j++ {
			if s[j] < s[i] {
				s[i], s[j] = s[j], s[i]
			}
		}
	}
	i := int(q*float64(len(s))+0.5) - 1
	if i < 0 {
		i = 0
	}
	if i >= len(s) {
		i = len(s) - 1
	}
	return s[i].Round(10 * time.Microsecond)
}

// TestKeyStepWaitsForOneWriteOfALongRequest (the production question of the
// CI hang): one long request of the tenant's key — an ingest of 200 chunks,
// each its own write transaction, one after the other — is under way when the
// tenant is deleted. The key step waits for the chunk transaction that holds
// the gate when it asks, not for the request's next ones: the request's next
// chunk queues behind the key step and finds its key gone. So a long request
// holds the delete up for one of its write transactions, whatever its length.
func TestKeyStepWaitsForOneWriteOfALongRequest(t *testing.T) {
	f := newP547Fixture(t)
	ctx := context.Background()
	tenantID, scopes, raw := pruneWritersTenant(t, f, "glr", 1)
	rctx, _ := gateAuth(t, f.pool, raw)
	var source string
	if err := f.pool.QueryRow(ctx, `INSERT INTO context_sources (file_path, file_hash, scope) VALUES ('/glr', 'h', $1) RETURNING id::text`, scopes[0]).Scan(&source); err != nil {
		t.Fatal(err)
	}
	var waits atomic.Bool // the key step waits for the gate
	var afterStart, written atomic.Int64
	refusedAt := make(chan time.Time, 1)
	go func() {
		for i := range 200 {
			_, err := store.InsertChunk(rctx, f.pool, source, i, "learnings", fmt.Sprintf("glr chunk %d", i), "a chunk of a long ingest", nil, nil, scopes[0])
			if errors.Is(err, store.ErrRequestKeyGone) {
				refusedAt <- time.Now()
				return
			}
			if err != nil {
				t.Errorf("chunk %d: %v", i, err)
				refusedAt <- time.Time{}
				return
			}
			written.Add(1)
			if waits.Load() {
				afterStart.Add(1)
			}
		}
		refusedAt <- time.Time{}
	}()
	for deadline := time.Now().Add(10 * time.Second); written.Load() < 20; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("the long request wrote %d chunks in 10 s", written.Load())
		}
	}
	// The key step's request, once the lock manager has queued it. A key step
	// that came between two chunks and never waited is not seen, and none is
	// counted after it: the next chunk is refused.
	over, watched := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(watched)
		for !waits.Load() {
			select {
			case <-over:
				return
			default:
			}
			var n int
			if err := f.pool.QueryRow(ctx, `SELECT count(*)::int FROM pg_locks
				WHERE locktype = 'advisory' AND NOT granted AND mode = 'ExclusiveLock' AND classid = hashtext('ctx:request-key')::oid`).Scan(&n); err != nil {
				t.Errorf("the key step's request: %v", err)
				return
			}
			waits.Store(n > 0)
		}
	}()
	start := time.Now()
	err := store.PruneTenant(ctx, f.pool, tenantID, store.AuditStamp{})
	close(over)
	<-watched
	if err != nil {
		t.Fatalf("tenant-delete: %v", err)
	}
	at := <-refusedAt
	if at.IsZero() {
		t.Fatalf("the long request was never refused (%d chunks written)", written.Load())
	}
	// At most the chunk in flight when the key step asked for the gate: the
	// next one queues behind the request. The ask was a statement noted
	// before pgx sent it, and on a busy host up to three chunks committed in
	// between; the queued request is the event itself.
	if n := afterStart.Load(); n > 1 {
		t.Fatalf("%d chunks of the long request committed while the key step waited for the gate — it waited for more than the write in flight", n)
	}
	if blocks, links, other, tenant := pruneLeftovers(t, f.pool, tenantID, scopes); blocks+links+other+tenant != 0 {
		t.Fatalf("%d blocks, %d links, %d other rows, tenant %d left", blocks, links, other, tenant)
	}
	t.Logf("a 200-chunk ingest in flight: %d chunks before the key step waited for the gate, %d after, refused %s after the delete began", written.Load()-afterStart.Load(), afterStart.Load(), at.Sub(start).Round(time.Millisecond))
}

// passTracer counts, on the delete's pool, the block picks of its passes
// (prunePickSQL) before its last pass statement (the projects) and marks when
// its first data pass statement (the dream links of the first batch) begins.
type passTracer struct {
	mu        sync.Mutex
	picks     int
	drains    int
	closing   bool
	firstPass atomic.Int64
}

func (p *passTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
	p.mu.Lock()
	defer p.mu.Unlock()
	switch {
	case strings.Contains(d.SQL, "DELETE FROM context_projects WHERE tenant_id"):
		p.closing = true
	case p.closing:
	case strings.Contains(d.SQL, "DELETE FROM context_dream_links WHERE ctid IN"):
		p.firstPass.CompareAndSwap(0, time.Now().UnixNano())
	case strings.HasPrefix(d.SQL, "SELECT id::text FROM context_blocks WHERE scope = ANY"):
		p.picks++
	case strings.HasPrefix(d.SQL, "DELETE FROM context_blobs WHERE ctid IN"):
		p.drains++
	}
	return ctx
}

func (*passTracer) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// TestTenantPruneOrderAndPassEnds: the key step comes before the data passes,
// so no request write of the tenant commits once the first pass statement has
// begun (eight writers of the tenant's key write in a loop across the whole
// delete); and a pass ends on the batch that drains what is there — one block
// pick per scope and one blob drain for a tenant with fewer rows than a batch,
// where a pass that ended only on a batch that found nothing took two.
func TestTenantPruneOrderAndPassEnds(t *testing.T) {
	f := newP547Fixture(t)
	ctx := context.Background()
	tenantID, scopes, raw := pruneWritersTenant(t, f, "gord", 3)
	for i, s := range scopes {
		f.block(t, s, fmt.Sprintf("gord seed %d", i))
		if _, err := store.UpsertBlob(ctx, f.pool, "files", fmt.Sprintf("gord blob %d", i), "f.txt", "text/plain", s, []byte("x"), nil, nil, ""); err != nil {
			t.Fatal(err)
		}
	}
	rctx, ar := gateAuth(t, f.pool, raw)
	stop := make(chan struct{})
	var wg sync.WaitGroup
	var lastCommit atomic.Int64
	for g := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; ; i++ {
				select {
				case <-stop:
					return
				default:
				}
				_, err := store.UpsertBlocks(rctx, f.pool, []store.BatchUpsert{{Category: "learnings", Title: fmt.Sprintf("gord %d %d", g, i), Content: "x", Scope: scopes[i%3], ScopeExplicit: true}}, ar.ApiKeyID, f.set, nil)
				if err == nil {
					now := time.Now().UnixNano()
					for {
						old := lastCommit.Load()
						if now <= old || lastCommit.CompareAndSwap(old, now) {
							break
						}
					}
				} else if errors.Is(err, store.ErrRequestKeyGone) {
					return
				}
			}
		}()
	}
	time.Sleep(100 * time.Millisecond)
	pt := &passTracer{}
	cfg, err := pgxpool.ParseConfig(f.dsn)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.Tracer = pt
	dpool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(dpool.Close)
	perr := store.PruneTenant(ctx, dpool, tenantID, store.AuditStamp{})
	close(stop)
	wg.Wait()
	if perr != nil {
		t.Fatalf("tenant-delete: %v", perr)
	}
	if fp, lc := pt.firstPass.Load(), lastCommit.Load(); fp == 0 || lc >= fp {
		t.Fatalf("a request write of the tenant committed %s after the first pass statement began — the key step did not come first",
			time.Duration(lc-fp))
	}
	if pt.picks != len(scopes) || pt.drains != 1 {
		t.Fatalf("the passes ran %d block picks over %d scopes and %d blob drains — want one each: a pass ends on the batch that drains what is there", pt.picks, len(scopes), pt.drains)
	}
	if blocks, links, other, tenant := pruneLeftovers(t, f.pool, tenantID, scopes); blocks+links+other+tenant != 0 {
		t.Fatalf("%d blocks, %d links, %d other rows, tenant %d left", blocks, links, other, tenant)
	}
}

// TestKeyStepHoldsNoGateOfAKeyItKeeps (review of the round): the key step
// takes the tenant's scopes from a key of another tenant in a short
// transaction of its own, and deletes the keys that go in a second one —
// whose key delete sets the access log rows of those keys to NULL, millions
// at the target scale. While that second transaction is held at its COMMIT,
// the other tenant's key writes into its own home at once: its gate is not
// held. Before, both ran in one transaction holding every gate, and the other
// tenant's writes waited for the whole cascade.
func TestKeyStepHoldsNoGateOfAKeyItKeeps(t *testing.T) {
	f := newP547Fixture(t)
	ctx := context.Background()
	tenantID, scopes, _ := pruneWritersTenant(t, f, "gkk", 1)
	_, raw, err := store.MintKeyWithQuota(ctx, f.pool, "keeps", "private", []string{"private", scopes[0]}, []string{scopes[0]}, store.DefaultTenantID, "member", "optional", nil, store.AuditStamp{})
	if err != nil {
		t.Fatal(err)
	}
	held, hold := testdb.HoldCommitPool(t, f.dsn, func(sql string) bool { return strings.HasPrefix(sql, "DELETE FROM context_api_keys WHERE tenant_id") })
	pruned := make(chan error, 1)
	go func() { pruned <- store.PruneTenant(ctx, held, tenantID, store.AuditStamp{}) }()
	hold.Wait(t)
	// A request of the kept key that authenticates now, while the key delete
	// stands at its COMMIT.
	kctx, _ := gateAuth(t, f.pool, raw)
	done := make(chan error, 1)
	go func() {
		_, err := store.UpsertBlock(kctx, f.pool, "learnings", "gkk own", "its own home", nil, nil, "private", true, store.SensitivityWrite{}, "")
		done <- err
	}()
	waited := false
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("the kept key's write into its home beside the key delete: %v", err)
		}
	case <-time.After(5 * time.Second):
		waited = true
		t.Errorf("the kept key's write into its home waited 5 s for the key delete — its gate is held by it")
	}
	hold.Release()
	if err := <-pruned; err != nil {
		t.Fatalf("tenant-delete: %v", err)
	}
	if waited {
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Fatal("the kept key's write did not end after the delete")
		}
	}
}

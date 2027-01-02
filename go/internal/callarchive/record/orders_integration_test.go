//go:build integration

package record_test

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/callarchive"
	"github.com/GottZ/ctx/internal/callarchive/record"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// orderCounts is the tracer of a ctxd's pool. It has the time at which each count of the
// erasure orders is to end, and holds one before it asks the database, or one that has its
// answer before that is in the status. loop is called there as well, by every count of the
// janitor's loop.
type orderCounts struct {
	ends chan time.Time // zero: it may take for ever
	ask  atomic.Pointer[heldCount]
	hold atomic.Pointer[heldCount]
	loop func()
}

type heldCount struct{ reached, free chan struct{} }

type countKey struct{}
type loopKey struct{} // in the context of the loop

func (o *orderCounts) TraceQueryStart(ctx context.Context, _ *pgx.Conn, q pgx.TraceQueryStartData) context.Context {
	if !strings.Contains(q.SQL, "FROM context_call_archive_erasures") {
		return ctx
	}
	end, _ := ctx.Deadline()
	o.ends <- end
	if h := o.ask.Swap(nil); h != nil {
		close(h.reached)
		<-h.free
	}
	return context.WithValue(ctx, countKey{}, true)
}

func (o *orderCounts) TraceQueryEnd(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryEndData) {
	if ctx.Value(countKey{}) == nil {
		return
	}
	if h := o.hold.Swap(nil); h != nil {
		close(h.reached)
		<-h.free
	}
	if ctx.Value(loopKey{}) != nil && o.loop != nil {
		o.loop()
	}
}

// orderFixture is the recorder of a ctxd on a pool of its own, whose loop does not run yet.
type orderFixture struct {
	pool, own *pgxpool.Pool // the test's, the ctxd's
	rec       *record.Recorder
	counts    *orderCounts
}

func newOrderFixture(t *testing.T, ctx context.Context, opts record.Options) *orderFixture {
	t.Helper()
	pool, dsn := testdb.SetupTestDBWithDSN(t)
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	f := &orderFixture{pool: pool, counts: &orderCounts{ends: make(chan time.Time, 64)}}
	cfg.ConnConfig.Tracer = f.counts
	if f.own, err = pgxpool.NewWithConfig(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(f.own.Close)
	if err := f.own.Ping(ctx); err != nil { // the time of a count is for the count
		t.Fatal(err)
	}
	opts.Pool, opts.JanitorEvery = f.own, time.Hour
	f.rec = record.New(opts)
	record.Install(f.rec)
	t.Cleanup(func() { record.Install(nil) })
	return f
}

// run starts the janitor's loop. stop ends it and waits until it has.
func (f *orderFixture) run(t *testing.T, ctx context.Context) (stop func()) {
	ctx, cancel := context.WithCancel(context.WithValue(ctx, loopKey{}, true))
	done := make(chan struct{})
	go func() { defer close(done); f.rec.Run(ctx) }()
	stop = func() { cancel(); <-done }
	t.Cleanup(stop)
	return stop
}

// lock has every count of the orders wait for their table, until release.
func (f *orderFixture) lock(t *testing.T, ctx context.Context) (release func()) {
	t.Helper()
	held, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	release = func() { _ = held.Rollback(context.Background()) }
	t.Cleanup(release)
	if _, err := held.Exec(ctx, `LOCK TABLE context_call_archive_erasures IN ACCESS EXCLUSIVE MODE`); err != nil {
		t.Fatal(err)
	}
	return release
}

// waiting is how many counts of the orders wait for their table.
func (f *orderFixture) waiting(t *testing.T, ctx context.Context) (n int) {
	t.Helper()
	if err := f.pool.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock' AND query LIKE '%FROM context_call_archive_erasures%'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// orderStatus is order_copies of the status as its reader gets it.
type orderStatus struct {
	At        time.Time `json:"at"`
	Orders    *int64    `json:"orders"`
	NotCopied *int64    `json:"not_copied"`
	Error     string    `json:"error"`
}

// said is what the status says of the orders, nil when it does not speak of them, and raw that
// as it is written.
func (f *orderFixture) said() (s *orderStatus, raw string) {
	out, err := json.Marshal(f.rec.Stats().OrderCopies)
	if err == nil {
		err = json.Unmarshal(out, &s)
	}
	if err != nil {
		return nil, err.Error()
	}
	return s, string(out)
}

// give has an order in the catalog, as a deletion leaves one.
func (f *orderFixture) give(ctx context.Context) error {
	_, err := f.pool.Exec(ctx, `INSERT INTO context_call_archive_erasures (deletion_id, reason, covers, scopes, as_of) VALUES (uuidv7(), 'clear', 'scopes', '{private}', now())`)
	return err
}

// numbers: both are known, and are these.
func (s *orderStatus) numbers(orders, notCopied int64) bool {
	return s != nil && s.Orders != nil && *s.Orders == orders && s.NotCopied != nil && *s.NotCopied == notCopied && s.Error == ""
}

// unknown: a count failed, so there is no number, and the status says when that was and why.
func (s *orderStatus) unknown() bool {
	return s != nil && !s.At.IsZero() && s.Orders == nil && s.NotCopied == nil && strings.Contains(s.Error, "could not be counted")
}

// next is what comes from c; a test that waits for it in vain ends with ctx.
func next[T any](t *testing.T, ctx context.Context, what string, c <-chan T) (v T) {
	t.Helper()
	select {
	case v = <-c:
	case <-ctx.Done():
		t.Fatalf("%s: %v", what, ctx.Err())
	}
	return v
}

// copiesNothing is a directory that has no order, and answers so.
func copiesNothing(context.Context) (record.CopiedOrders, error) { return record.CopiedOrders{}, nil }

// TestTheCountBehindADeletionEnds (#698): nobody waits for the count of the erasure orders
// behind a deletion, and the request that asked for the deletion does not end it. So it has
// a bound of its own: on a database that does not get to it, it gives its connection back,
// the pool of a ctxd that ends can be closed, and the status says that nothing is known.
func TestTheCountBehindADeletionEnds(t *testing.T) {
	ctx := testdb.HangGuard(t)
	f := newOrderFixture(t, ctx, record.Options{CopyOrders: copiesNothing})
	release := f.lock(t, ctx)
	const bound = callarchive.InsertTimeout // no other is set
	request, leave := context.WithCancel(ctx)
	leave() // the client is gone before the count begins
	before := time.Now()
	record.OrdersGiven(request)
	after := time.Now()
	waitFor(t, testdb.CommitHoldBound, "the count, which waits for the table", func() bool { return f.waiting(t, ctx) == 1 })
	// The end of ctxd allows for that time and for no more: 15 s of requests, this, and the
	// 15 s that the driver gives a connection to close are within the 36 s of its stop.
	if end := next(t, ctx, "the end of the count", f.counts.ends); end.Before(before.Add(bound)) || end.After(after.Add(bound)) {
		t.Errorf("the count is to end %s after the deletion, want %s", end.Sub(before), bound)
	}
	closed := make(chan struct{})
	go func() { defer close(closed); f.own.Close() }()
	select {
	case <-closed:
	case <-time.After(4 * bound):
		t.Errorf("the pool is not closed %s after a count that may take %s", 4*bound, bound)
		release()
		<-closed
		return
	}
	waitFor(t, testdb.CommitHoldBound, "the status of a count that ended", func() bool { s, _ := f.said(); return s != nil })
	if s, raw := f.said(); !s.unknown() {
		t.Errorf("the status: %s, want that it is not known", raw)
	}
}

// TestACountThatWaitsForItsTurnEnds (#698): one count runs at a time, and that of the
// janitor's loop has no bound. The one behind a deletion that waits for it has its own, and
// then the status says that nothing is known: not what it said before, which is not true any
// more. Nor is that what the count of the loop finds, which can have its answer from before
// the deletion. So that one counts again, and the status has the orders of the deletion
// before the loop goes to the directory, where it can hang.
func TestACountThatWaitsForItsTurnEnds(t *testing.T) {
	for _, hangs := range []string{"at the table", "with its answer"} {
		t.Run(hangs, func(t *testing.T) {
			ctx := testdb.HangGuard(t)
			var f *orderFixture
			type look struct {
				s   *orderStatus
				raw string
			}
			looks := make(chan look, 64)
			f = newOrderFixture(t, ctx, record.Options{CopyOrders: func(ctx context.Context) (record.CopiedOrders, error) {
				s, raw := f.said()
				looks <- look{s, raw}
				return copiesNothing(ctx)
			}})
			record.OrdersGiven(ctx)
			waitFor(t, testdb.CommitHoldBound, "the first count", func() bool { s, _ := f.said(); return s.numbers(0, 0) })
			order := func() {
				if err := f.give(ctx); err != nil {
					t.Fatal(err)
				}
			}
			var release func()
			if hangs == "at the table" {
				order()
				release = f.lock(t, ctx)
				f.run(t, ctx)
				waitFor(t, testdb.CommitHoldBound, "the count of the loop, which waits for the table", func() bool { return f.waiting(t, ctx) == 1 })
			} else {
				h := &heldCount{make(chan struct{}), make(chan struct{})}
				release = sync.OnceFunc(func() { close(h.free) })
				f.counts.hold.Store(h)
				f.run(t, ctx)
				t.Cleanup(release) // before the loop is waited for
				next(t, ctx, "the count of the loop, which has its answer", h.reached)
				order()
			}
			if s, raw := f.said(); !s.numbers(0, 0) {
				t.Fatalf("the status before the deletion: %s", raw)
			}
			begin := time.Now()
			record.OrdersGiven(ctx)
			waitFor(t, testdb.CommitHoldBound, "the end of the count that waits for its turn", func() bool { s, _ := f.said(); return !s.numbers(0, 0) })
			if took := time.Since(begin); took < callarchive.InsertTimeout {
				t.Errorf("it gave up after %s, want %s", took, callarchive.InsertTimeout)
			}
			if s, raw := f.said(); !s.unknown() {
				t.Errorf("the status behind it: %s, want that it is not known", raw)
			}
			if n := f.waiting(t, ctx); hangs == "at the table" && n != 1 {
				t.Errorf("%d counts wait for the table, want that of the loop alone", n)
			}
			release()
			if l := next(t, ctx, "the loop at the directory", looks); !l.s.numbers(1, 1) {
				t.Errorf("the status when the loop comes to the directory: %s, want the order that was given while it counted", l.raw)
			}
		})
	}
}

// TestDeletionsDoNotKeepTheLoopFromTheDirectory (#698): while deletions follow each other and
// every count takes longer than the one behind a deletion waits, each count of the loop is
// overtaken. It counts again once, not for as long as they come, and goes to the directory:
// two counts from one visit there to the next, as many as it makes without any deletion. The
// status has no number then, since none of them has every order. When the deletions are over,
// the run that the last one has woken puts that right.
func TestDeletionsDoNotKeepTheLoopFromTheDirectory(t *testing.T) {
	const visits = 3 // the first one behind the start of the loop, the others behind a copying
	ctx := testdb.HangGuard(t)
	type look struct {
		s      *orderStatus
		raw    string
		counts int
	}
	looks := make(chan look, 64)
	var f *orderFixture
	var given atomic.Int64
	counts, seen, over := 0, 0, false // of the loop, which is one goroutine
	// The bound is a short one: no count behind a deletion has to get anywhere within it.
	f = newOrderFixture(t, ctx, record.Options{InsertTimeout: 50 * time.Millisecond, CopyOrders: func(ctx context.Context) (record.CopiedOrders, error) {
		s, raw := f.said()
		looks <- look{s, raw, counts}
		counts, seen = 0, seen+1
		over = over || seen == visits
		return copiesNothing(ctx)
	}})
	f.counts.loop = func() { // it has its answer, and a deletion comes and gives up before it is in the status
		if counts++; over || counts > 2 {
			over = true
			return
		}
		if err := f.give(ctx); err != nil {
			t.Error(err)
		}
		given.Add(1)
		_, was := f.said()
		asked := record.OrderCountsAskedForTest(f.rec)
		record.OrdersGiven(ctx)
		if record.OrderCountsAskedForTest(f.rec) == asked {
			t.Error("the deletion has no number yet and has woken the loop: a run that is over by then has the lower ones, and no other comes")
		}
		for raw := was; raw == was && ctx.Err() == nil; _, raw = f.said() {
			time.Sleep(time.Millisecond)
		}
	}
	f.run(t, ctx)
	for n := 1; n <= visits; n++ {
		l := next(t, ctx, "the loop at the directory", looks)
		if l.counts > 2 {
			t.Fatalf("visit %d at the directory comes behind %d counts, and only since the deletions stopped at that; want 2", n, l.counts)
		}
		if !l.s.unknown() || !strings.Contains(l.s.Error, "another count has not ended") {
			t.Errorf("the status at visit %d, behind %d counts: %s, want that it is not known, and why", n, l.counts, l.raw)
		}
	}
	waitFor(t, testdb.CommitHoldBound, "the count of a run that no deletion overtakes", func() bool { s, _ := f.said(); return s.numbers(given.Load(), given.Load()) })
}

// TestACountHasWhatCameWhileItWaited (#698): the loop's count waits for its turn, and the count
// of a deletion that waits behind it gives up before that. What the loop's count finds has the
// order of this deletion. So it is not overtaken, and says its number without another count.
func TestACountHasWhatCameWhileItWaited(t *testing.T) {
	ctx := testdb.HangGuard(t)
	type look struct {
		s      *orderStatus
		raw    string
		counts int
	}
	looks := make(chan look, 64)
	var f *orderFixture
	counts := 0 // of the loop, which is one goroutine
	f = newOrderFixture(t, ctx, record.Options{CopyOrders: func(ctx context.Context) (record.CopiedOrders, error) {
		s, raw := f.said()
		looks <- look{s, raw, counts}
		return copiesNothing(ctx)
	}})
	f.counts.loop = func() { counts++ }
	h := &heldCount{make(chan struct{}), make(chan struct{})}
	release := sync.OnceFunc(func() { close(h.free) })
	f.counts.hold.Store(h)
	record.OrdersGiven(ctx)
	next(t, ctx, "the count of a deletion, which has its answer", h.reached)
	before := record.OrderCountsAskedForTest(f.rec)
	f.run(t, ctx)
	t.Cleanup(release) // before the loop is waited for
	waitFor(t, testdb.CommitHoldBound, "the count of the loop, which waits for its turn", func() bool { return record.OrderCountsAskedForTest(f.rec) > before })
	if err := f.give(ctx); err != nil {
		t.Fatal(err)
	}
	record.OrdersGiven(ctx)
	waitFor(t, testdb.CommitHoldBound, "the end of the count behind it", func() bool { s, _ := f.said(); return s.unknown() })
	release()
	if l := next(t, ctx, "the loop at the directory", looks); !l.s.numbers(1, 1) || l.counts != 1 {
		t.Errorf("the status when the loop comes to the directory, behind %d counts: %s, want the order behind 1", l.counts, l.raw)
	}
}

// TestACutOffCountHasTheNumberOfItsDeletion (#698): a count that began after a deletion has the
// order of it. The count of this deletion can have its turn behind that one and be cut off. It
// says so with the number of its deletion, so what the other one found stays in the status. One
// that has its answer when its time is up says that, as the count that began last.
func TestACutOffCountHasTheNumberOfItsDeletion(t *testing.T) {
	for _, cut := range []string{"before it has an answer", "with its answer"} {
		t.Run(cut, func(t *testing.T) {
			ctx := testdb.HangGuard(t)
			f := newOrderFixture(t, ctx, record.Options{CopyOrders: copiesNothing})
			if err := f.give(ctx); err != nil {
				t.Fatal(err)
			}
			first, second := record.CountOrdersForTest(f.rec), record.CountOrdersForTest(f.rec)
			h := &heldCount{make(chan struct{}), make(chan struct{})}
			free := sync.OnceFunc(func() { close(h.free) })
			t.Cleanup(free)
			if cut == "with its answer" {
				f.counts.hold.Store(h)
			} else {
				second(ctx)
				if s, raw := f.said(); !s.numbers(1, 1) {
					t.Fatalf("the status behind the count of the second deletion: %s, want the order", raw)
				}
				f.counts.ask.Store(h)
			}
			timed, up := context.WithCancel(ctx)
			defer up()
			done := make(chan struct{})
			go func() { defer close(done); first(timed) }()
			next(t, ctx, "the count of the first deletion, which has its turn", h.reached)
			up()
			if cut == "with its answer" { // and the second one gives up behind it
				second(timed)
				if s, raw := f.said(); !s.unknown() {
					t.Fatalf("the status behind a count that had no turn: %s, want that it is not known", raw)
				}
			}
			free()
			next(t, ctx, "the end of that count", done)
			if s, raw := f.said(); !s.numbers(1, 1) {
				t.Errorf("the status behind a count that was cut off: %s, want the order that a count has found", raw)
			}
		})
	}
}

// TestACountThatFailsHasNoNumber (#698): how many orders the database has is not known then,
// and 0 would say that it has none. At an instance with a directory and at one without.
func TestACountThatFailsHasNoNumber(t *testing.T) {
	for name, opts := range map[string]record.Options{"with a directory": {CopyOrders: copiesNothing}, "without one": {}} {
		t.Run(name, func(t *testing.T) {
			ctx := testdb.HangGuard(t)
			f := newOrderFixture(t, ctx, opts)
			if err := store.IntendArchiveStore(ctx, f.pool, "/nowhere"); err != nil { // another one has one
				t.Fatal(err)
			}
			f.lock(t, ctx)
			stop := f.run(t, ctx)
			waitFor(t, testdb.CommitHoldBound, "the count, which waits for the table", func() bool { return f.waiting(t, ctx) == 1 })
			stop()
			if s, raw := f.said(); !s.unknown() || !strings.Contains(raw, `"orders":null`) || !strings.Contains(raw, `"not_copied":null`) {
				t.Errorf("the status: %s, want that no number is known", raw)
			}
		})
	}
}

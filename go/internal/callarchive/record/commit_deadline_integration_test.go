//go:build integration

package record_test

import (
	"bytes"
	"context"
	"errors"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/callarchive/record"
	"github.com/GottZ/ctx/internal/testdb"
)

// insertDeadline is the insert timeout the tests below begin with: short, so
// that a held insert passes it soon. What an insert takes before its INSERT or
// its COMMIT is a few milliseconds here and up to the host elsewhere: an
// insert given up before the statement the test holds is made again with
// twice the time (untilHeld).
const insertDeadline = time.Second

// untilHeld runs try, on a fixture of its own each time, until it held the
// insert at its statement (issue #369: "no COMMIT was held" on a loaded host).
func untilHeld(t *testing.T, try func(d time.Duration) (held bool)) {
	t.Helper()
	for d := insertDeadline; !try(d); d *= 2 {
		if d > 30*time.Second {
			t.Fatalf("no insert reached the held statement within its deadline of %s", d)
		}
		t.Logf("the insert passed its deadline of %s before the held statement", d)
	}
}

// TestInsertHeldPastTheDeadline holds a row's insert past the writer's
// deadline (#775), before its COMMIT (a lock holds the INSERT; the COMMIT
// never reaches the database) and after it (the database commits, its
// answer is held), and checks the counters, the budget and the table
// against each other: a row the database stored is recorded and keeps its
// bytes on the budget, a row it did not store is failed and gives them
// back, and a row nobody can tell about counts as failed.
func TestInsertHeldPastTheDeadline(t *testing.T) {
	t.Run("before the commit", func(t *testing.T) {
		untilHeld(t, func(d time.Duration) bool {
			f := newFixture(t, record.Options{InsertTimeout: d})
			a := f.tenant(t, "dl-a", "dl-a1")
			f.setPolicy(func(p *record.Policy) { p.Tenants = map[string]bool{a: true} })
			ctx := context.Background()
			lock, err := f.pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = lock.Rollback(ctx) }()
			if _, err := lock.Exec(ctx, `LOCK TABLE context_call_archive IN SHARE MODE`); err != nil {
				t.Fatal(err)
			}
			f.call(t, "guard-verdict", "dl-a1")
			for began := time.Now(); !f.waits(t, "INSERT INTO context_call_archive%"); time.Sleep(10 * time.Millisecond) {
				if f.rec.Stats().Failed > 0 {
					return false
				}
				if time.Since(began) > d+testdb.CommitHoldBound {
					t.Fatalf("no insert waits for the lock and none failed: %+v", f.rec.Stats())
				}
			}
			// The writer gives the row up at its deadline while the lock still
			// holds the INSERT; pgx cancels the statement as it closes the
			// connection.
			f.settle(t)
			if err := lock.Rollback(ctx); err != nil {
				t.Fatal(err)
			}
			f.noBackendRuns(t, "INSERT INTO context_call_archive%")
			f.wantFailedAndAbsent(t)
			return true
		})
	})

	t.Run("the COMMIT never reaches the database", func(t *testing.T) {
		// The COMMIT is held on its way out until the deadline and never
		// sent, and the end of the connection is lost on the way: the
		// database keeps the transaction open, idle, until its idle limit
		// ends it. The writer waits for that answer, not for a clock.
		f := heldCall(t, holdCommitAndOrphan)
		f.wantFailedAndAbsent(t)
	})

	t.Run("after the commit", func(t *testing.T) {
		f := heldCall(t, holdAnswer)
		s := f.rec.Stats()
		inflight, committed := record.BudgetForTest(f.rec, "guard-verdict")
		rows, stored := f.rows(t, `true`), f.sum(t, `true`)
		if rows != 1 || s.Recorded != 1 || s.Failed != 0 || inflight != 0 || committed != stored {
			t.Errorf("rows %d (%d B stored), recorded %d, failed %d, budget in flight %d committed %d; want the stored row recorded and its %d B booked",
				rows, stored, s.Recorded, s.Failed, inflight, committed, stored)
		}
	})

	t.Run("after the commit, the database cannot be asked", func(t *testing.T) {
		// The database committed, and from the deadline on no connection of
		// the writer's pool reaches it: nobody can tell, and the row counts
		// as failed, as before #775 (the table holds it all the same).
		f := heldCall(t, holdAnswerThenDown)
		s := f.rec.Stats()
		inflight, committed := record.BudgetForTest(f.rec, "guard-verdict")
		if rows := f.rows(t, `true`); rows != 1 || s.Recorded != 0 || s.Failed != 1 || inflight != 0 || committed != 0 {
			t.Errorf("rows %d, recorded %d, failed %d, budget in flight %d committed %d; want the row the database stored counted as failed, nothing booked",
				rows, s.Recorded, s.Failed, inflight, committed)
		}
	})
}

// heldCall makes one call of tenant dl-b's scope dl-b1 whose row's COMMIT a
// commitHold of mode held past the insert's deadline, and returns its
// fixture once the writer is done with the row.
func heldCall(t *testing.T, mode holdMode) (f *fixture) {
	t.Helper()
	untilHeld(t, func(d time.Duration) (held bool) {
		var hold *commitHold
		f, hold = heldFixture(t, mode, d)
		f.call(t, "guard-verdict", "dl-b1")
		if !hold.wait(t, func() bool { return f.rec.Stats().Failed > 0 }) {
			return false
		}
		f.settle(t)
		return true
	})
	return f
}

// heldFixture is a fixture whose recorder writes through a pool with a
// commitHold of mode (insert timeout d), for a call of tenant dl-b's scope
// dl-b1.
func heldFixture(t *testing.T, mode holdMode, d time.Duration) (*fixture, *commitHold) {
	t.Helper()
	f := newFixture(t, record.Options{})
	a := f.tenant(t, "dl-b", "dl-b1")
	f.setPolicy(func(p *record.Policy) { p.Tenants = map[string]bool{a: true} })
	held, hold := commitHoldPool(t, f.pool.Config().ConnString(), mode)
	f.rec = record.New(record.Options{Pool: held, InsertTimeout: d, Policy: func() record.Policy { return *f.pol.Load() }})
	record.Install(f.rec)
	return f, hold
}

// wantFailedAndAbsent: one row failed, none recorded, nothing booked on the
// budget, and the table holds no row.
func (f *fixture) wantFailedAndAbsent(t *testing.T) {
	t.Helper()
	s := f.rec.Stats()
	inflight, committed := record.BudgetForTest(f.rec, "guard-verdict")
	if rows := f.rows(t, `true`); rows != 0 || s.Recorded != 0 || s.Failed != 1 || inflight != 0 || committed != 0 {
		t.Errorf("rows %d, recorded %d, failed %d, budget in flight %d committed %d; want 0 rows, 0 recorded, 1 failed, nothing booked",
			rows, s.Recorded, s.Failed, inflight, committed)
	}
}

// noBackendRuns waits until no backend of the test database runs a
// statement that matches like (pg_stat_activity), and fails the test after
// 10 s.
func (f *fixture) noBackendRuns(t *testing.T, like string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		var n int
		if err := f.pool.QueryRow(context.Background(), `SELECT count(*)::int FROM pg_stat_activity
		  WHERE datname = current_database() AND pid <> pg_backend_pid() AND state <> 'idle' AND query LIKE $1`, like).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("a backend still runs a statement like %q", like)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// holdMode is what a commitHold does with the first COMMIT of its pool.
type holdMode int

const (
	// holdAnswer: the COMMIT reaches the database, which commits; the read
	// of its answer waits until a deadline is set on the connection (pgx's
	// deadline handler sets one when the statement's context ends) and then
	// fails as a timeout, as an answer late on the wire does.
	holdAnswer holdMode = iota
	// holdAnswerThenDown: holdAnswer, and from the deadline on every
	// connection of the pool fails, and no new one is made.
	holdAnswerThenDown
	// holdCommitAndOrphan: the COMMIT is held on its way out until the
	// deadline and never sent; the connection then swallows what is written
	// to it and stays open (its end is lost on the way), so the database
	// keeps the transaction open.
	holdCommitAndOrphan
)

// commitHold holds the first COMMIT a connection of its pool sends, as its
// mode says.
type commitHold struct {
	mode    holdMode
	mu      sync.Mutex
	used    bool
	held    chan struct{}
	heldOne sync.Once
	// cut is set when the held COMMIT ended at a deadline; down when the
	// pool's connections fail (holdAnswerThenDown).
	cut, down atomic.Bool
	orphans   []net.Conn
}

// wait waits until the COMMIT was held and ended at the insert's deadline;
// false: the writer gave the row up (failed) before its COMMIT.
func (h *commitHold) wait(t *testing.T, failed func() bool) bool {
	t.Helper()
	for deadline := time.Now().Add(testdb.CommitHoldBound); !h.cut.Load(); time.Sleep(5 * time.Millisecond) {
		over := failed()
		select {
		case <-h.held:
		default:
			if over { // read before held: a row whose COMMIT is held fails after it
				return false
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("no COMMIT was held to the insert's deadline within %s", testdb.CommitHoldBound)
		}
	}
	return true
}

var errDown = errors.New("commit hold: the database is out of reach")

// commitHoldPool returns a pool on the database at dsn whose first COMMIT
// is held as mode says; closed when the test ends, with the connections it
// left open.
func commitHoldPool(t *testing.T, dsn string, mode holdMode) (*pgxpool.Pool, *commitHold) {
	t.Helper()
	h := &commitHold{mode: mode, held: make(chan struct{})}
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.DialFunc = func(ctx context.Context, network, addr string) (net.Conn, error) {
		if h.down.Load() {
			return nil, errDown
		}
		c, err := (&net.Dialer{}).DialContext(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		return &holdConn{Conn: c, h: h}, nil
	}
	pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		pool.Close()
		h.mu.Lock()
		defer h.mu.Unlock()
		for _, c := range h.orphans {
			_ = c.Close()
		}
	})
	return pool, h
}

// holdConn is a connection of a commitHoldPool.
type holdConn struct {
	net.Conn
	h *commitHold

	mu        sync.Mutex
	readArmed bool
	orphan    bool
	deadline  time.Time
}

// commitQuery is pgx's COMMIT on the wire: a simple query (pgx sends a
// statement without arguments that way) of the text "commit".
var commitQuery = []byte("commit\x00")

// claim reports whether b is the pool's first COMMIT.
func (c *holdConn) claim(b []byte) bool {
	if len(b) == 0 || b[0] != 'Q' || !bytes.Contains(b, commitQuery) {
		return false
	}
	c.h.mu.Lock()
	defer c.h.mu.Unlock()
	if c.h.used {
		return false
	}
	c.h.used = true
	c.mu.Lock()
	c.deadline = time.Time{}
	c.mu.Unlock()
	return true
}

// untilDeadline waits until a deadline set on the connection has passed.
func (c *holdConn) untilDeadline() {
	c.h.heldOne.Do(func() { close(c.h.held) })
	for {
		time.Sleep(time.Millisecond)
		c.mu.Lock()
		d := c.deadline
		c.mu.Unlock()
		if !d.IsZero() && !time.Now().Before(d) {
			return
		}
	}
}

func (c *holdConn) Write(b []byte) (int, error) {
	if c.h.down.Load() {
		return 0, errDown
	}
	c.mu.Lock()
	orphan := c.orphan
	c.mu.Unlock()
	if orphan {
		return len(b), nil
	}
	if c.claim(b) {
		if c.h.mode == holdCommitAndOrphan {
			c.untilDeadline()
			c.mu.Lock()
			c.orphan = true
			c.mu.Unlock()
			c.h.mu.Lock()
			c.h.orphans = append(c.h.orphans, c.Conn)
			c.h.mu.Unlock()
			c.h.cut.Store(true)
			return 0, os.ErrDeadlineExceeded
		}
		c.mu.Lock()
		c.readArmed = true
		c.mu.Unlock()
	}
	return c.Conn.Write(b)
}

func (c *holdConn) Read(b []byte) (int, error) {
	if c.h.down.Load() {
		return 0, errDown
	}
	c.mu.Lock()
	armed, orphan := c.readArmed, c.orphan
	c.readArmed = false
	c.mu.Unlock()
	switch {
	case orphan:
		return 0, net.ErrClosed
	case !armed:
		return c.Conn.Read(b)
	}
	c.untilDeadline()
	if c.h.mode == holdAnswerThenDown {
		c.h.down.Store(true)
	}
	c.h.cut.Store(true)
	return 0, os.ErrDeadlineExceeded
}

func (c *holdConn) Close() error {
	c.mu.Lock()
	orphan := c.orphan
	c.mu.Unlock()
	if orphan {
		return nil
	}
	return c.Conn.Close()
}

func (c *holdConn) SetDeadline(t time.Time) error {
	c.mu.Lock()
	c.deadline = t
	c.mu.Unlock()
	return c.Conn.SetDeadline(t)
}

func (c *holdConn) SetReadDeadline(t time.Time) error {
	c.mu.Lock()
	c.deadline = t
	c.mu.Unlock()
	return c.Conn.SetReadDeadline(t)
}

func (c *holdConn) SetWriteDeadline(t time.Time) error {
	c.mu.Lock()
	c.deadline = t
	c.mu.Unlock()
	return c.Conn.SetWriteDeadline(t)
}

//go:build integration

package events

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/testdb"
)

// TestBlockDatesPassEndsWithTheScheduler: a shutdown in the middle of a live
// run ends it at the block it is at, and says so, instead of failing on every
// block left.
func TestBlockDatesPassEndsWithTheScheduler(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	bg := context.Background()
	if _, err := pool.Exec(bg, `INSERT INTO context_blocks (category, title, content, scope)
		SELECT 'c', 'block ' || i, 'on 2031-02-03', 'private' FROM generate_series(1, 20) i`); err != nil {
		t.Fatal(err)
	}
	s := NewScheduler(pool, config.NewStore(captureTestConfig(t, 12)), backends.NewPool(nil, nil), StartupConfig{})
	tx, err := pool.Begin(bg) // the first write waits for its block
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(bg) }()
	if _, err := tx.Exec(bg, `SELECT 1 FROM context_blocks FOR UPDATE`); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(bg)
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.runBlockDates(ctx, false, 0)
	}()
	testdb.WaitBlockedBy(t, pool, tx.Conn().PgConn().PID(), done, "the pass's first write", "")
	cancel()
	<-done
	if st := s.BlockDatesStatus(); !st.Aborted || st.LastError != "shutdown" || st.Failed != 1 || st.Stale != 1 {
		t.Errorf("after a shutdown at the first of 20 blocks: %+v", st)
	}
}

// TestBlockDatesPassReadsEveryBlock (#451): the pass goes over more
// blocks than one batch holds, a dry run writes nothing, a limit stops it, a
// live run writes every block that needs it, and the next one finds none.
func TestBlockDatesPassReadsEveryBlock(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	const n = classifyBatchSize + 7
	if _, err := pool.Exec(ctx, `INSERT INTO context_blocks (category, title, content, scope)
		SELECT 'c', 'block ' || i, 'on 2031-02-03', CASE WHEN i % 2 = 0 THEN 'private' ELSE 'elsewhere' END FROM generate_series(1, $1::int) i`, n); err != nil {
		t.Fatal(err)
	}
	s := NewScheduler(pool, config.NewStore(captureTestConfig(t, 12)), backends.NewPool(nil, nil), StartupConfig{})
	run := func(dry bool, limit int) DatesStatus {
		t.Helper()
		if err := s.StartBlockDates(dry, limit); err != nil {
			t.Fatal(err)
		}
		for deadline := time.Now().Add(time.Minute); s.BlockDatesStatus().Running; time.Sleep(5 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatal("the pass does not end")
			}
		}
		return s.BlockDatesStatus()
	}
	s.blockDates.status.Running = true
	if err := s.StartBlockDates(true, 0); !errors.Is(err, ErrDatesRunning) {
		t.Errorf("a second run beside a running one: %v, want ErrDatesRunning", err)
	}
	s.blockDates.status.Running = false
	for _, c := range []struct {
		what           string
		dry            bool
		limit          int
		scanned, stale int
		written        int
	}{
		{"a dry run", true, 0, n, n, 0},
		{"a live run with a limit", false, 3, 3, 3, 3},
		{"a live run", false, 0, n, n - 3, n - 3},
		{"the run after it", true, 0, n, 0, 0},
	} {
		st := run(c.dry, c.limit)
		if st.Scanned != c.scanned || st.Stale != c.stale || st.StaleRows != c.stale || st.Written != c.written || st.Failed+st.Changed != 0 || st.Aborted {
			t.Errorf("%s: %+v; want %d scanned, %d stale, %d written", c.what, st, c.scanned, c.stale, c.written)
		}
		if len(st.Samples) != min(c.stale, classifySampleCap) {
			t.Errorf("%s: %d samples for %d stale blocks", c.what, len(st.Samples), c.stale)
		}
	}
}

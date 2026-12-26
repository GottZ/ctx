//go:build integration

package record_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/GottZ/ctx/internal/callarchive/record"
	"github.com/GottZ/ctx/internal/testdb"
)

// catalogFixture is an archive with rows at given ages, in days.
type catalogFixture struct {
	*fixture
	asked  []time.Time // DropPacked was asked for
	answer error
}

func day(ago int) time.Time {
	return time.Now().UTC().Truncate(24*time.Hour).AddDate(0, 0, -ago)
}

func newCatalogFixture(t *testing.T, withDirectory bool, ages ...int) *catalogFixture {
	t.Helper()
	f := &catalogFixture{}
	var o record.Options
	if withDirectory {
		o.DropPacked = func(ctx context.Context, d time.Time) error {
			f.asked = append(f.asked, d)
			if f.answer != nil {
				return f.answer
			}
			// What the drop of a packed day does to the table (cold.Drop).
			if _, err := f.pool.Exec(ctx, `UPDATE context_call_archive_cold SET state = 'cold', cold_at = now() WHERE range_start = $1 AND state = 'packed'`, d); err != nil {
				return err
			}
			_, err := f.pool.Exec(ctx, `SELECT drop_chunks('context_call_archive', newer_than => $1::timestamptz, older_than => $1::timestamptz + interval '1 day')`, d)
			return err
		}
	}
	f.fixture = newFixture(t, o)
	for i, ago := range ages {
		if _, err := f.pool.Exec(context.Background(), `INSERT INTO context_call_archive (created_at, pipeline, prompt_version, scopes, stored_bytes) VALUES ($1, 'jd', $2::int::text, '{jd}', 10)`, day(ago).Add(time.Hour), i); err != nil {
			t.Fatal(err)
		}
	}
	return f
}

func (f *catalogFixture) janitor(t *testing.T) record.Stats {
	t.Helper()
	if err := f.rec.Janitor(context.Background()); err != nil {
		t.Fatal(err)
	}
	return f.rec.Stats()
}

// ages are the days that have rows, in days ago, oldest first.
func (f *catalogFixture) ages(t *testing.T) (out []int) {
	t.Helper()
	rows, err := f.pool.Query(context.Background(), `SELECT ($1::date - (created_at AT TIME ZONE 'UTC')::date)::int FROM context_call_archive GROUP BY 1 ORDER BY 1 DESC`, day(0))
	if err != nil {
		t.Fatal(err)
	}
	if out, err = pgx.CollectRows(rows, pgx.RowTo[int]); err != nil {
		t.Fatal(err)
	}
	return out
}

// TestJanitorAndFiles (#698): a day no file holds goes for its age or its size
// as it always did. A packed one goes by the way that reads its file, and stays
// when it does not get through there, or when this instance has no directory to
// read it in. Rows that came after the file of their day are in no file, and stay.
func TestJanitorAndFiles(t *testing.T) {
	age := func(p *record.Policy) { p.RetentionDays = 30 }
	size := func(p *record.Policy) { p.MaxBytes = 25 } // two rows of 10
	t.Run("no file", func(t *testing.T) {
		f := newCatalogFixture(t, true, 60, 40, 3)
		f.setPolicy(age)
		if s, left := f.janitor(t), f.ages(t); !slices.Equal(left, []int{3}) || s.ChunksDropped != 2 || s.StrataLost != 2 || s.DaysKept != 0 || len(f.asked) != 0 {
			t.Errorf("left %v, asked %v, %+v", left, f.asked, s)
		}
	})
	t.Run("a day being packed has no file yet", func(t *testing.T) {
		f := newCatalogFixture(t, true, 40, 3)
		testdb.PutColdFile(t, f.pool, testdb.ColdFile{Day: day(40), State: "packing"})
		f.setPolicy(age)
		if s, left := f.janitor(t), f.ages(t); !slices.Equal(left, []int{3}) || s.DaysKept != 0 {
			t.Errorf("left %v, %+v", left, s)
		}
	})
	t.Run("the file was given up", func(t *testing.T) {
		f := newCatalogFixture(t, true, 40, 3)
		testdb.PutColdFile(t, f.pool, testdb.ColdFile{Day: day(40), State: "expired", Rows: 1})
		f.setPolicy(age)
		if s, left := f.janitor(t), f.ages(t); !slices.Equal(left, []int{3}) || s.DaysKept != 0 || len(f.asked) != 0 {
			t.Errorf("left %v, %+v", left, s)
		}
	})
	for name, limit := range map[string]func(*record.Policy){"by age": age, "by size": size} {
		t.Run("packed, "+name, func(t *testing.T) {
			f := newCatalogFixture(t, true, 60, 40, 3)
			testdb.PutColdFile(t, f.pool, testdb.ColdFile{Day: day(60), Rows: 1})
			f.setPolicy(limit)
			want := map[string][]int{"by age": {3}, "by size": {40, 3}}[name]
			if s, left := f.janitor(t), f.ages(t); !slices.Equal(left, want) || len(f.asked) != 1 || !f.asked[0].Equal(day(60)) || s.StrataLost != int64(2-len(want)) || s.DaysKept != 0 {
				t.Errorf("left %v, asked %v, %+v; what a file holds is not lost", left, f.asked, s)
			}
		})
		t.Run("packed and not to be checked, "+name, func(t *testing.T) {
			for _, with := range []bool{true, false} {
				f := newCatalogFixture(t, with, 60, 40, 3)
				f.answer = errors.New("the file is damaged")
				testdb.PutColdFile(t, f.pool, testdb.ColdFile{Day: day(60), Rows: 1})
				f.setPolicy(limit)
				// For its size, the day behind it stays as well: nothing holds it.
				want := map[string][]int{"by age": {60, 3}, "by size": {60, 40, 3}}[name]
				for range 2 {
					if s, left := f.janitor(t), f.ages(t); !slices.Equal(left, want) || s.DaysKept != 1 || s.DropsSkipped != 0 {
						t.Errorf("with a directory %v: left %v, %+v", with, left, s)
					}
				}
				if with && len(f.asked) != 1 {
					t.Errorf("the file was read %d times in two runs", len(f.asked))
				}
			}
		})
		t.Run("rows that came late, "+name, func(t *testing.T) {
			f := newCatalogFixture(t, true, 60, 40, 3)
			testdb.PutColdFile(t, f.pool, testdb.ColdFile{Day: day(60), Rows: 1, State: "cold"})
			testdb.PutColdFile(t, f.pool, testdb.ColdFile{Day: day(60), Part: 2, State: "packing", Rows: 1})
			f.setPolicy(limit)
			if left := f.ages(t); len(left) != 3 {
				t.Fatal(left)
			}
			f.janitor(t)
			if left := f.ages(t); !slices.Equal(left, []int{60, 3}) || len(f.asked) != 0 {
				t.Errorf("left %v, asked %v", left, f.asked)
			}
		})
	}
	t.Run("the archive is held", func(t *testing.T) {
		f := newCatalogFixture(t, true, 60, 3)
		testdb.PutColdFile(t, f.pool, testdb.ColdFile{Day: day(60), Rows: 1})
		f.answer = fmt.Errorf("behind a dump: %w", record.ErrBusy)
		f.setPolicy(age)
		if s := f.janitor(t); s.DaysKept != 0 || s.DropsSkipped != 1 || s.LastDropSkipped == nil {
			t.Errorf("%+v", s)
		}
		f.answer = nil
		if s := f.janitor(t); s.DropsSkipped != 1 || s.ChunksDropped != 1 {
			t.Errorf("the next run: %+v", s)
		}
	})
}

// TestJanitorAsksTheCatalogUnderTheLock: the packer publishes a day between the
// janitor's look at the catalog and its drop. The day stays: its file has not
// been read.
func TestJanitorAsksTheCatalogUnderTheLock(t *testing.T) {
	ctx := context.Background()
	f := newCatalogFixture(t, true, 60, 3)
	f.setPolicy(func(p *record.Policy) { p.RetentionDays = 30 })
	packer, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = packer.Rollback(ctx) }()
	if _, err := packer.Exec(ctx, testdb.HoldEraseLock); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- f.rec.Janitor(ctx) }()
	for end := time.Now().Add(record.LockWait); testdb.EraseLockWaiters(t, f.pool) == 0; time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("the janitor does not wait for the packer")
		}
	}
	testdb.PutColdFile(t, f.pool, testdb.ColdFile{Day: day(60), Rows: 1})
	if err := packer.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if left := f.ages(t); !slices.Equal(left, []int{60, 3}) || len(f.asked) != 0 {
		t.Errorf("left %v, asked %v", left, f.asked)
	}
}

// reader holds the day that is ago days old for a while, as a long query does.
func (f *catalogFixture) reader(t *testing.T, ago int, during time.Duration) {
	t.Helper()
	ctx := context.Background()
	var chunk string
	if err := f.pool.QueryRow(ctx, `SELECT format('%I.%I', chunk_schema, chunk_name) FROM timescaledb_information.chunks WHERE hypertable_name = 'context_call_archive' AND range_start = $1`, day(ago)).Scan(&chunk); err != nil {
		t.Fatal(err)
	}
	f.hold(t, `LOCK TABLE `+chunk+` IN ACCESS SHARE MODE`, during)
}

func (f *catalogFixture) hold(t *testing.T, lock string, during time.Duration) {
	t.Helper()
	tx, err := f.pool.Begin(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(context.Background(), lock); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	time.AfterFunc(during, func() { defer close(done); _ = tx.Rollback(context.Background()) })
	t.Cleanup(func() { <-done })
}

const holdEraseLockShared = `SELECT pg_advisory_xact_lock_shared(hashtext('ctx:archive-erase'), 0)`

// TestJanitorDropsOneDayAtATime (review of #911, L1): with three days due and a
// reader on each, that let go one after the other, no deletion waits behind the
// janitor for longer than LockWait: it takes one day in a transaction. In one for
// all three the lock was held for as long as the last reader read.
func TestJanitorDropsOneDayAtATime(t *testing.T) {
	ctx := context.Background()
	f := newCatalogFixture(t, false, 60, 50, 40, 3)
	f.setPolicy(func(p *record.Policy) { p.RetentionDays = 30 })
	for i, ago := range []int{60, 50, 40} {
		f.reader(t, ago, time.Duration(i+1)*record.LockWait*9/10)
	}
	stop, longest := make(chan struct{}), make(chan time.Duration)
	go func() {
		var most time.Duration
		defer func() { longest <- most }()
		for {
			select {
			case <-stop:
				return
			case <-time.After(5 * time.Millisecond):
			}
			began := time.Now()
			if _, err := f.pool.Exec(ctx, holdEraseLockShared); err != nil {
				t.Error(err)
				return
			}
			most = max(most, time.Since(began))
		}
	}()
	s := f.janitor(t)
	close(stop)
	if waited := <-longest; waited < record.LockWait/2 || waited > record.LockWait+time.Second/2 {
		t.Errorf("the longest a deletion waited is %s, want about %s", waited, record.LockWait*9/10)
	}
	if left := f.ages(t); !slices.Equal(left, []int{3}) || s.ChunksDropped != 3 {
		t.Errorf("left %v, %+v", left, s)
	}
}

// TestJanitorWaitsForAllItsLocksTogether: what it waited for the first lock is
// gone from its wait for the second. Here each comes within LockWait, and both
// together do not.
func TestJanitorWaitsForAllItsLocksTogether(t *testing.T) {
	f := newCatalogFixture(t, false, 60, 3)
	f.setPolicy(func(p *record.Policy) { p.RetentionDays = 30 })
	f.hold(t, holdEraseLockShared, record.LockWait*7/10)
	f.reader(t, 60, record.LockWait*14/10)
	began := time.Now()
	s := f.janitor(t)
	if left, waited := f.ages(t), time.Since(began); len(left) != 2 || s.DropsSkipped != 1 || s.LastDropSkipped == nil || waited > record.LockWait*13/10 {
		t.Errorf("left %v after %s, %+v", left, waited, s)
	}
}

// TestJanitorBehindADeletion: a deletion that runs for long keeps the day in the
// table, within the wait, and the next run drops it.
func TestJanitorBehindADeletion(t *testing.T) {
	ctx := context.Background()
	f := newCatalogFixture(t, false, 60, 3)
	f.setPolicy(func(p *record.Policy) { p.RetentionDays = 30 })
	deletion, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = deletion.Rollback(ctx) }()
	if _, err := deletion.Exec(ctx, holdEraseLockShared); err != nil {
		t.Fatal(err)
	}
	began := time.Now()
	s := f.janitor(t)
	if left, waited := f.ages(t), time.Since(began); len(left) != 2 || waited > 2*record.LockWait || s.DropsSkipped != 1 {
		t.Errorf("left %v after %s, %+v", left, waited, s)
	}
	if err := deletion.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if s, left := f.janitor(t), f.ages(t); len(left) != 1 || s.ChunksDropped != 1 {
		t.Errorf("left %v, %+v", left, s)
	}
}

// TestJanitorTidiesFirst: what a stopped packing run left goes when ctxd starts,
// and whatever that comes to, the janitor does its work.
func TestJanitorTidiesFirst(t *testing.T) {
	var tidied atomic.Int64
	f := newFixture(t, record.Options{Tidy: func(context.Context) error {
		tidied.Add(1)
		return errors.New("the disk is not there")
	}})
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); f.rec.Run(ctx) }()
	for end := time.Now().Add(30 * time.Second); f.rec.Stats().LastJanitor == nil && time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
	}
	stop()
	<-done
	if s := f.rec.Stats(); tidied.Load() != 1 || s.LastJanitor == nil || s.JanitorError != "" {
		t.Errorf("tidied %d times, %+v", tidied.Load(), s)
	}
}

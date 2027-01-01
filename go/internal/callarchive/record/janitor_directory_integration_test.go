//go:build integration

package record_test

import (
	"bytes"
	"context"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/GottZ/ctx/internal/callarchive/record"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

const enterPlace = `INSERT INTO context_call_archive_stores (id, place, retired_at) VALUES (gen_random_uuid(), '/archive', CASE WHEN $1 THEN now() END)`

func (f *catalogFixture) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	if _, err := f.pool.Exec(context.Background(), sql, args...); err != nil {
		t.Fatal(err)
	}
}

// otherCtxd is a session of another instance, as its name says it (internal/instances).
func (f *catalogFixture) otherCtxd(t *testing.T, id string) {
	t.Helper()
	c := f.pool.Config().ConnConfig.Copy()
	c.RuntimeParams["application_name"] = "ctxd " + id + " v217 env="
	conn, err := pgx.ConnectConfig(context.Background(), c)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close(context.Background()) })
}

// olderCtxd is one of a release that does not name its sessions: its listener waits.
func (f *catalogFixture) olderCtxd(t *testing.T) {
	t.Helper()
	conn, err := pgx.ConnectConfig(context.Background(), f.pool.Config().ConnConfig.Copy())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close(context.Background()) })
	if _, err := conn.Exec(context.Background(), `listen "ctx_events"`); err != nil {
		t.Fatal(err)
	}
}

// wants is the start of a ctxd with the directory.
func (f *catalogFixture) wants(t *testing.T, dir string) {
	t.Helper()
	if err := store.IntendArchiveStore(context.Background(), f.pool, dir); err != nil {
		t.Fatal(err)
	}
}

var limits = map[string]func(*record.Policy){
	"by age":  func(p *record.Policy) { p.RetentionDays = 30 },
	"by size": func(p *record.Policy) { p.MaxBytes = 15 }, // one row of 10
}

// TestNoDayGoesWithoutAFile (#698, W1): with a directory for the archive's files, this
// instance's, one that the catalog knows, or another ctxd's, a day that no file has stays,
// whatever its age and the size of the archive, and is named with the command that packs
// it. Without one it goes, and so does one whose file somebody has given up.
func TestNoDayGoesWithoutAFile(t *testing.T) {
	for name, limit := range limits {
		for where, c := range map[string]struct {
			own     bool
			prepare func(t *testing.T, f *catalogFixture)
			stays   bool
			says    string
		}{
			"no directory":                {false, func(*testing.T, *catalogFixture) {}, false, ""},
			"this instance's":             {true, func(*testing.T, *catalogFixture) {}, true, "this instance has /archive (archive.cold_dir)"},
			"one the catalog knows":       {false, func(t *testing.T, f *catalogFixture) { f.exec(t, enterPlace, false) }, true, `the catalog knows /archive, and this instance has no archive.cold_dir. If there is to be no such directory any more, take it out of the catalog (ctx manage call-archive-store-retire '' '{"place":"/archive"}')`},
			"one that is retired":         {false, func(t *testing.T, f *catalogFixture) { f.exec(t, enterPlace, true) }, false, ""},
			"another ctxd's":              {false, func(t *testing.T, f *catalogFixture) { f.otherCtxd(t, "dBCD2345") }, true, "another one has: ctxd dBCD2345 (pid "},
			"another ctxd's without one":  {false, func(t *testing.T, f *catalogFixture) { f.otherCtxd(t, "nBCD2345") }, false, ""},
			"another ctxd's, unsaid":      {false, func(t *testing.T, f *catalogFixture) { f.otherCtxd(t, "ABCD2345") }, true, "another one may have one without saying so: ctxd ABCD2345 of a release that does not say whether it has one (pid "},
			"an older ctxd's":             {false, func(t *testing.T, f *catalogFixture) { f.olderCtxd(t) }, true, "another one may have one without saying so: a ctxd of an older release (pid "},
			"one that never opened":       {false, func(t *testing.T, f *catalogFixture) { f.wants(t, "/archive") }, true, `a ctxd was started with /archive as archive.cold_dir, and nothing could open that directory yet`},
			"retired here, and yet given": {true, func(t *testing.T, f *catalogFixture) { f.exec(t, enterPlace, true) }, true, "this instance has /archive"},
			"the file was given up": {true, func(t *testing.T, f *catalogFixture) {
				testdb.PutColdFile(t, f.pool, testdb.ColdFile{Day: day(60), State: "expired", Rows: 1})
				testdb.PutColdFile(t, f.pool, testdb.ColdFile{Day: day(40), State: "expired", Rows: 1})
			}, false, ""},
		} {
			t.Run(name+", "+where, func(t *testing.T) {
				f := newCatalogFixture(t, c.own, 60, 40, 3)
				c.prepare(t, f)
				f.setPolicy(limit)
				log := &bytes.Buffer{}
				old := slog.Default()
				slog.SetDefault(slog.New(slog.NewTextHandler(log, nil)))
				defer slog.SetDefault(old)
				var s record.Stats
				for range 2 { // it is named each time, and in the log once
					s = f.janitor(t)
				}
				left := f.ages(t)
				if !c.stays {
					if !slices.Equal(left, []int{3}) || s.DaysKept != 0 || s.ChunksDropped != 2 || s.StrataLost != 2 {
						t.Errorf("left %v, %+v", left, s)
					}
					return
				}
				// By size the oldest day ends the run.
				want := map[string][]time.Time{"by age": {day(60), day(40)}, "by size": {day(60)}}[name]
				if !slices.Equal(left, []int{60, 40, 3}) || s.DaysKept != len(want) || s.ChunksDropped != 0 || s.StrataLost != 0 || s.DropsSkipped != 0 || len(f.asked) != 0 {
					t.Errorf("left %v, asked %v, %+v", left, f.asked, s)
				}
				for i, k := range s.KeptDays {
					if i >= len(want) || !k.Day.Equal(want[i]) || !strings.Contains(k.Reason, c.says) || !strings.Contains(k.Reason, store.PackCommand(want[i])) {
						t.Errorf("kept: %s %q", k.Day, k.Reason)
					}
				}
				if n := strings.Count(log.String(), "stays in the table"); n != len(want) {
					t.Errorf("%d times in the log: %s", n, log)
				}
			})
		}
	}
}

// TestAChunkOfDaysIsGivenUpAsAWhole: a chunk that is longer than a day, which only an
// operator can make, stays until each of its days was given up, with the rows of all.
func TestAChunkOfDaysIsGivenUpAsAWhole(t *testing.T) {
	ctx := context.Background()
	f := newCatalogFixture(t, true, 3)
	f.exec(t, `SELECT set_chunk_time_interval('context_call_archive', interval '2 days')`)
	f.exec(t, `INSERT INTO context_call_archive (created_at, pipeline, scopes, stored_bytes) VALUES ($1, 'jd', '{jd}', 10)`, day(60))
	var start time.Time
	var days int
	if err := f.pool.QueryRow(ctx, `SELECT range_start, extract(day FROM range_end - range_start)::int FROM timescaledb_information.chunks WHERE hypertable_name = 'context_call_archive' ORDER BY range_start LIMIT 1`).Scan(&start, &days); err != nil || days != 2 {
		t.Fatalf("a chunk of %d days (%v)", days, err)
	}
	f.exec(t, `DELETE FROM context_call_archive WHERE created_at < $1`, day(30))
	f.exec(t, `INSERT INTO context_call_archive (created_at, pipeline, scopes, stored_bytes) SELECT $1::timestamptz + n * interval '1 day', 'jd', '{jd}', 10 FROM generate_series(0, 1) n`, start)
	f.setPolicy(limits["by age"])
	for given, left := range []int{3, 3, 1} { // days that have rows
		if given > 0 {
			testdb.PutColdFile(t, f.pool, testdb.ColdFile{Day: start.AddDate(0, 0, given-1), State: "expired", Rows: 1})
		}
		if s := f.janitor(t); len(f.ages(t)) != left {
			t.Errorf("%d of 2 days given up: left %v, %+v", given, f.ages(t), s)
		}
	}
}

// TestADirectoryDoesNotKeepAnEmptyDay: nothing leaves unpacked with a chunk without rows.
func TestADirectoryDoesNotKeepAnEmptyDay(t *testing.T) {
	for name, limit := range limits {
		t.Run(name, func(t *testing.T) {
			f := newCatalogFixture(t, true, 60, 3, 2)
			f.exec(t, `DELETE FROM context_call_archive WHERE created_at < $1`, day(30))
			f.setPolicy(limit)
			s := f.janitor(t)
			kept := map[string]int{"by age": 0, "by size": 1}[name] // by size the next one, of 3 days ago, is due
			if left := f.ages(t); !slices.Equal(left, []int{3, 2}) || s.ChunksDropped != 1 || s.DaysKept != kept {
				t.Errorf("left %v, %+v", left, s)
			}
		})
	}
}

// TestADirectoryThatComesWhileTheDropWaits (#698, W1, point c): the archive had no
// directory when the janitor listed its days, and has one before the day goes: entered
// while the janitor waits for the erase lock, for the day behind a reader, or for the table
// of the places, whose entry is being written then. The day stays, and is named.
func TestADirectoryThatComesWhileTheDropWaits(t *testing.T) {
	ctx := context.Background()
	for name, c := range map[string]struct {
		hold string // "": the entry itself
	}{
		"for the erase lock": {hold: testdb.HoldEraseLock},
		"for the day":        {hold: "day"},
		"for the places":     {},
	} {
		t.Run(name, func(t *testing.T) {
			f := newCatalogFixture(t, false, 60, 40, 3)
			f.setPolicy(limits["by age"])
			tx, err := f.pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback(ctx) }()
			switch c.hold {
			case "":
				_, err = tx.Exec(ctx, enterPlace, false)
			case "day":
				_, err = tx.Exec(ctx, `LOCK TABLE `+f.chunk(t, 60)+` IN ACCESS SHARE MODE`)
			default:
				_, err = tx.Exec(ctx, c.hold)
			}
			if err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() { done <- f.rec.Janitor(ctx) }()
			for waits, end := false, time.Now().Add(record.LockWait); !waits; time.Sleep(time.Millisecond) {
				if time.Now().After(end) {
					t.Fatal("the janitor does not wait")
				}
				if err := f.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_locks WHERE NOT granted AND database = (SELECT oid FROM pg_database WHERE datname = current_database()))`).Scan(&waits); err != nil {
					t.Fatal(err)
				}
			}
			if c.hold != "" {
				// If the janitor kept it out, it would give up first, and count that.
				f.exec(t, enterPlace, false)
			}
			if err := tx.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			if left, s := f.ages(t), f.rec.Stats(); !slices.Equal(left, []int{60, 40, 3}) || s.DaysKept != 2 || s.DropsSkipped != 0 || !strings.Contains(s.KeptDays[0].Reason, "the catalog knows /archive") {
				t.Errorf("left %v, %+v", left, s)
			}
		})
	}
}

// TestAPlaceIsNotEnteredBesideADrop: from the last look into the table of the places to the
// commit of a drop nobody enters one, so no day goes after the catalog has it.
func TestAPlaceIsNotEnteredBesideADrop(t *testing.T) {
	ctx := context.Background()
	f := newCatalogFixture(t, false, 60, 3)
	f.setPolicy(limits["by age"])
	tx, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	// The drop is held where it takes the chunk out of the list of all, behind its last look.
	const chunks = `_timescaledb_catalog.chunk`
	if _, err := tx.Exec(ctx, `LOCK TABLE `+chunks+` IN SHARE MODE`); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- f.rec.Janitor(ctx) }()
	for waits, end := false, time.Now().Add(record.LockWait); !waits; time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("the drop does not come to the list of the chunks")
		}
		if err := f.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_locks WHERE NOT granted AND locktype = 'relation' AND relation = $1::text::regclass)`, chunks).Scan(&waits); err != nil {
			t.Fatal(err)
		}
	}
	soon, stop := context.WithTimeout(ctx, record.LockWait/10)
	defer stop()
	if _, err := f.pool.Exec(soon, enterPlace, false); err == nil {
		t.Error("a place was entered while a day goes that no file has")
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if left := f.ages(t); !slices.Equal(left, []int{3}) {
		t.Errorf("left %v", left)
	}
}

// TestADayIsGivenUp: the statement that the reason of an owed day names takes the day out
// of the table and out of the catalog, of that day alone, also with a directory.
func TestADayIsGivenUp(t *testing.T) {
	ctx := context.Background()
	f := newCatalogFixture(t, true, 60, 40, 3)
	for _, ago := range []int{60, 40} {
		testdb.PutColdFile(t, f.pool, testdb.ColdFile{Day: day(ago), State: "packing"})
	}
	f.exec(t, `UPDATE context_call_archive_cold SET attempt = NULL`)
	f.setPolicy(limits["by age"])
	s := f.janitor(t)
	give := store.GiveUpSQL(day(60), "IS NULL")
	if len(s.OwedDays) != 2 || !strings.Contains(s.OwedDays[0].Reason, give) || !slices.Equal(f.ages(t), []int{60, 40, 3}) {
		t.Fatalf("left %v, %+v", f.ages(t), s)
	}
	if _, err := f.pool.Exec(ctx, give, pgx.QueryExecModeSimpleProtocol); err != nil { // several in one, as psql sends them
		t.Fatal(err)
	}
	if s = f.janitor(t); !slices.Equal(f.ages(t), []int{40, 3}) || len(s.OwedDays) != 1 || s.DaysKept != 1 {
		t.Errorf("left %v, %+v", f.ages(t), s)
	}
	var entries string
	if err := f.pool.QueryRow(ctx, `SELECT string_agg(range_start::date::text, ' ') FROM context_call_archive_cold`).Scan(&entries); err != nil || entries != day(40).Format(time.DateOnly) {
		t.Errorf("in the catalog: %q (%v)", entries, err)
	}
}

// TestADayIsNotGivenUpByAnOldStatement: whoever runs the statement later than it was
// written does not take a day that a file has by now, nor the rows that came after that
// file and are in none, nor a day that a run is at.
func TestADayIsNotGivenUpByAnOldStatement(t *testing.T) {
	const attempt = "00000000-0000-4000-8000-000000000001"
	for name, c := range map[string]struct{ give, state, attempt string }{
		"packed since":                {"IS NULL", "packed", ""},
		"packed since, by that run":   {"= '" + attempt + "'", "packed", ""},
		"packed, and written anew":    {"IS NULL", "packed", attempt},
		"dropped since, and late":     {"IS NULL", "cold", ""},
		"emptied since, and late":     {"IS NULL", "empty", ""},
		"a run has taken it up":       {"IS NULL", "packing", attempt},
		"the run was cleared":         {"= '" + attempt + "'", "packing", ""},
		"another run has taken it up": {"= '00000000-0000-4000-8000-000000000002'", "packing", attempt},
	} {
		t.Run(name, func(t *testing.T) {
			f := newCatalogFixture(t, true, 60, 3)
			testdb.PutColdFile(t, f.pool, testdb.ColdFile{Day: day(60), State: c.state, Rows: 1})
			f.exec(t, `UPDATE context_call_archive_cold SET attempt = NULLIF($1, '')::uuid`, c.attempt)
			f.exec(t, store.GiveUpSQL(day(60), c.give), pgx.QueryExecModeSimpleProtocol)
			var entries int
			if err := f.pool.QueryRow(context.Background(), `SELECT count(*) FROM context_call_archive_cold`).Scan(&entries); err != nil || entries != 1 || !slices.Equal(f.ages(t), []int{60, 3}) {
				t.Errorf("left %v, %d entries (%v)", f.ages(t), entries, err)
			}
		})
	}
}

// giveUp runs the statement of the day that is 60 days old beside the test.
func (f *catalogFixture) giveUp(ctx context.Context, attempt string) <-chan error {
	done := make(chan error, 1)
	go func() {
		_, err := f.pool.Exec(ctx, store.GiveUpSQL(day(60), attempt), pgx.QueryExecModeSimpleProtocol)
		done <- err
	}()
	return done
}

// TestNoRunTakesUpADayThatIsGivenUp: the statement has looked into the catalog and waits for
// a reader of the day. A run that would take the day up now waits, and comes when it is gone.
func TestNoRunTakesUpADayThatIsGivenUp(t *testing.T) {
	ctx, stop := context.WithTimeout(context.Background(), time.Minute)
	defer stop()
	f := newCatalogFixture(t, true, 60, 3)
	chunk := f.chunk(t, 60)
	tx, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if _, err := tx.Exec(ctx, `LOCK TABLE `+chunk+` IN ACCESS SHARE MODE`); err != nil {
		t.Fatal(err)
	}
	done := f.giveUp(ctx, "IS NULL")
	for waits := false; !waits; time.Sleep(time.Millisecond) {
		if err := f.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_locks WHERE NOT granted AND locktype = 'relation' AND relation = $1::text::regclass)`, chunk).Scan(&waits); err != nil {
			t.Fatal(err)
		}
	}
	taken := make(chan error, 1)
	go func() {
		_, err := f.pool.Exec(ctx, `INSERT INTO context_call_archive_cold (id, range_start, range_end, state, attempt) VALUES (gen_random_uuid(), $1, $2, 'packing', gen_random_uuid())`, day(60), day(59))
		taken <- err
	}()
	for waits := false; !waits; time.Sleep(time.Millisecond) {
		select {
		case err := <-taken:
			t.Fatalf("a run has taken the day up while it goes (%v)", err)
		default:
		}
		if err := f.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_locks WHERE NOT granted AND locktype = 'relation' AND relation = 'context_call_archive_cold'::regclass)`).Scan(&waits); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if err := <-taken; err != nil {
		t.Error(err)
	}
	if left := f.ages(t); !slices.Equal(left, []int{3}) {
		t.Errorf("left %v", left)
	}
}

// TestGivingUpWaitsNoLongerThanADrop: behind a reader of the day that stays, a dump for
// one, the statement ends with nothing done, and whoever waited behind it, a deletion or a
// run that packs another day, goes on.
func TestGivingUpWaitsNoLongerThanADrop(t *testing.T) {
	ctx, stop := context.WithTimeout(context.Background(), time.Minute)
	defer stop()
	f := newCatalogFixture(t, true, 60, 3)
	testdb.PutColdFile(t, f.pool, testdb.ColdFile{Day: day(60), State: "packing"})
	tx, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if _, err := tx.Exec(ctx, `LOCK TABLE `+f.chunk(t, 60)+` IN ACCESS SHARE MODE`); err != nil {
		t.Fatal(err)
	}
	done := f.giveUp(ctx, "IS NULL")
	select {
	case err := <-done:
		if !record.Waited(err) {
			t.Errorf("behind a reader of the day: %v", err)
		}
	case <-time.After(4 * record.LockWait): // it asks for three locks
		t.Fatal("the statement waits on")
	}
	if _, err := f.pool.Exec(ctx, record.EraseLockSQL+`; UPDATE context_call_archive_cold SET created_at = created_at`, pgx.QueryExecModeSimpleProtocol); err != nil {
		t.Error(err)
	}
	var entries int
	if err := f.pool.QueryRow(ctx, `SELECT count(*) FROM context_call_archive_cold`).Scan(&entries); err != nil || entries != 1 || !slices.Equal(f.ages(t), []int{60, 3}) {
		t.Errorf("left %v, %d entries (%v)", f.ages(t), entries, err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-f.giveUp(ctx, "IS NULL"); err != nil || !slices.Equal(f.ages(t), []int{3}) {
		t.Errorf("asked again: %v, left %v", err, f.ages(t))
	}
}

// TestADayIsGivenUpBesideItsRun: the attempt that the statement names is being cleared
// (it writes to the catalog next) or published (it takes the erase lock next), with its entry
// locked. Neither waits for the other in a circle: the day goes, and the entry is the run's.
func TestADayIsGivenUpBesideItsRun(t *testing.T) {
	const attempt = "00000000-0000-4000-8000-000000000001"
	for name, next := range map[string]string{
		"cleared":   `UPDATE context_call_archive_cold SET attempt = NULL`,
		"published": record.EraseLockSQL,
	} {
		t.Run(name, func(t *testing.T) {
			ctx, stop := context.WithTimeout(context.Background(), time.Minute)
			defer stop()
			f := newCatalogFixture(t, true, 60, 3)
			testdb.PutColdFile(t, f.pool, testdb.ColdFile{Day: day(60), State: "packing"})
			f.exec(t, `UPDATE context_call_archive_cold SET attempt = $1::uuid`, attempt)
			tx, err := f.pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback(context.Background()) }()
			if _, err := tx.Exec(ctx, `SELECT 1 FROM context_call_archive_cold FOR UPDATE`); err != nil {
				t.Fatal(err)
			}
			done := f.giveUp(ctx, "= '"+attempt+"'")
			select {
			case err := <-done:
				if err != nil {
					t.Error(err)
				}
			case <-time.After(4 * record.LockWait):
				t.Error("the statement waits for the run")
				if _, err := tx.Exec(ctx, next); err != nil {
					t.Errorf("the run: %v", err)
				}
				_ = tx.Rollback(ctx)
				t.Fatalf("the statement: %v", <-done)
			}
			if _, err := tx.Exec(ctx, next); err != nil {
				t.Errorf("the run: %v", err)
			}
			if err := tx.Commit(ctx); err != nil {
				t.Error(err)
			}
			if left := f.ages(t); !slices.Equal(left, []int{3}) {
				t.Errorf("left %v", left)
			}
		})
	}
}

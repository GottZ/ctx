//go:build integration

package record_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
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

// catalogFixture is an archive with rows at given ages, in days.
type catalogFixture struct {
	*fixture
	asked  []time.Time // DropPacked was asked for
	answer error
	beside func(ctx context.Context) error // runs while DropPacked does
}

func day(ago int) time.Time {
	return time.Now().UTC().Truncate(24*time.Hour).AddDate(0, 0, -ago)
}

func newCatalogFixture(t *testing.T, withDirectory bool, ages ...int) *catalogFixture {
	t.Helper()
	return newCatalogFixtureEvery(t, 0, withDirectory, ages...)
}

func newCatalogFixtureEvery(t *testing.T, every time.Duration, withDirectory bool, ages ...int) *catalogFixture {
	t.Helper()
	f := &catalogFixture{}
	o := record.Options{JanitorEvery: every}
	if withDirectory {
		o.Directory = "/archive"
		o.DropPacked = func(ctx context.Context, d time.Time) error {
			f.asked = append(f.asked, d)
			if f.answer != nil {
				return f.answer
			}
			if f.beside != nil {
				if err := f.beside(ctx); err != nil {
					return err
				}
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

// givenUp enters that somebody has given up the file of the day that is ago days old: it
// goes as it is, also where the archive has a directory.
func (f *catalogFixture) givenUp(t *testing.T, ago int) {
	t.Helper()
	testdb.PutColdFile(t, f.pool, testdb.ColdFile{Day: day(ago), State: "expired", Rows: 1})
}

// because fails unless s names the day that is 60 days old as the one that stays, with
// a reason that has text.
func (f *catalogFixture) because(t *testing.T, s record.Stats, text string) {
	t.Helper()
	if k := s.KeptDays; len(k) != 1 || !k[0].Day.Equal(day(60)) || !strings.Contains(k[0].Reason, text) {
		t.Errorf("the days that stay: %+v, want the one of 60 days ago, %q", k, text)
	}
}

// TestJanitorAndFiles (#698): a day no file holds goes for its age or its size
// as it always did, where the archive has no directory for files
// (TestNoDayGoesWithoutAFile) or somebody has given the file up. A packed one goes by the way that reads its file, and stays
// when it does not get through there, or when this instance has no directory to
// read it in. Rows that came after the file of their day are in no file, and stay.
func TestJanitorAndFiles(t *testing.T) {
	age := func(p *record.Policy) { p.RetentionDays = 30 }
	size := func(p *record.Policy) { p.MaxBytes = 25 } // two rows of 10
	t.Run("no file", func(t *testing.T) {
		f := newCatalogFixture(t, false, 60, 40, 3)
		f.setPolicy(age)
		if s, left := f.janitor(t), f.ages(t); !slices.Equal(left, []int{3}) || s.ChunksDropped != 2 || s.StrataLost != 2 || s.DaysKept != 0 || len(f.asked) != 0 {
			t.Errorf("left %v, asked %v, %+v", left, f.asked, s)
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
			f.givenUp(t, 40)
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
				f.givenUp(t, 40)
				f.answer = errors.New("the file is damaged")
				testdb.PutColdFile(t, f.pool, testdb.ColdFile{Day: day(60), Rows: 1})
				f.setPolicy(limit)
				// For its size, the day behind it stays as well: nothing holds it.
				want := map[string][]int{"by age": {60, 3}, "by size": {60, 40, 3}}[name]
				for range 2 {
					s, left := f.janitor(t), f.ages(t)
					if !slices.Equal(left, want) || s.DaysKept != 1 || s.DropsSkipped != 0 {
						t.Errorf("with a directory %v: left %v, %+v", with, left, s)
					}
					f.because(t, s, map[bool]string{true: "the file is damaged", false: "no archive.cold_dir"}[with])
				}
				if with && len(f.asked) != 1 {
					t.Errorf("the file was read %d times in two runs", len(f.asked))
				}
			}
		})
		t.Run("rows that came late, "+name, func(t *testing.T) {
			f := newCatalogFixture(t, true, 60, 40, 3)
			f.givenUp(t, 40)
			testdb.PutColdFile(t, f.pool, testdb.ColdFile{Day: day(60), Rows: 1, State: "cold"})
			testdb.PutColdFile(t, f.pool, testdb.ColdFile{Day: day(60), Part: 2, State: "packing", Rows: 1})
			f.setPolicy(limit)
			if left := f.ages(t); len(left) != 3 {
				t.Fatal(left)
			}
			s, left := f.janitor(t), f.ages(t)
			if !slices.Equal(left, []int{60, 3}) || len(f.asked) != 0 || s.DaysKept != 1 {
				t.Errorf("left %v, asked %v, %+v", left, f.asked, s)
			}
			f.because(t, s, "its rows came after the file")
		})
		// M1 of the review of #917: they do not lose that with the last row of the file.
		t.Run("rows that came late, and orders took all of the file, "+name, func(t *testing.T) {
			f := newCatalogFixture(t, true, 60, 40, 3)
			f.givenUp(t, 40)
			testdb.PutColdFile(t, f.pool, testdb.ColdFile{Day: day(60), State: "empty"})
			f.setPolicy(limit)
			s, left := f.janitor(t), f.ages(t)
			if !slices.Equal(left, []int{60, 3}) || len(f.asked) != 0 || s.DaysKept != 1 {
				t.Errorf("left %v, asked %v, %+v", left, f.asked, s)
			}
			f.because(t, s, "its rows came after the file")
		})
	}
	// F1 and F4 of the review of #922. The packing has not come to a file: it is at
	// work, or was stopped. By size the day behind it stays as well.
	for name, limit := range map[string]func(*record.Policy){"by age": age, "by size": size} {
		for _, with := range []bool{true, false} {
			t.Run(fmt.Sprintf("owed a file, %s, with a directory %v", name, with), func(t *testing.T) {
				f := newCatalogFixture(t, with, 60, 40, 3)
				f.givenUp(t, 40)
				testdb.PutColdFile(t, f.pool, testdb.ColdFile{Day: day(60), State: "packing"})
				f.setPolicy(limit)
				want := map[string][]int{"by age": {60, 3}, "by size": {60, 40, 3}}[name]
				var log bytes.Buffer
				before := slog.Default()
				slog.SetDefault(slog.New(slog.NewTextHandler(&log, nil)))
				defer slog.SetDefault(before)
				for range 2 {
					s, left := f.janitor(t), f.ages(t)
					if !slices.Equal(left, want) || len(f.asked) != 0 || s.DaysKept != 1 || s.DropsSkipped != 0 {
						t.Errorf("left %v, asked %v, %+v", left, f.asked, s)
					}
					f.because(t, s, map[bool]string{true: "pack the day again", false: "NO copy of it is left"}[with])
				}
				for _, says := range []string{"waits to be packed", "is due to be dropped and stays"} {
					if n := strings.Count(log.String(), says); n != 1 {
						t.Errorf("%d warnings in two runs that a day %s, want one:\n%s", n, says, log.String())
					}
				}
				// Packed at last, it goes in the next run: the runs before have not put it off.
				if _, err := f.pool.Exec(context.Background(), `UPDATE context_call_archive_cold SET state = 'packed', generation = 1 WHERE state = 'packing'`); err != nil {
					t.Fatal(err)
				}
				if s, left := f.janitor(t), f.ages(t); with && (len(f.asked) != 1 || slices.Contains(left, 60) || s.DaysKept != 0) {
					t.Errorf("packed: left %v, asked %v, %+v", left, f.asked, s)
				}
			})
		}
	}
	t.Run("the file was given up, with a note of late rows", func(t *testing.T) {
		f := newCatalogFixture(t, true, 40, 3)
		testdb.PutColdFile(t, f.pool, testdb.ColdFile{Day: day(40), State: "expired", Rows: 1})
		testdb.PutColdFile(t, f.pool, testdb.ColdFile{Day: day(40), Part: 2, State: "packing", Rows: 1})
		f.setPolicy(age)
		if s, left := f.janitor(t), f.ages(t); !slices.Equal(left, []int{3}) || s.DaysKept != 0 {
			t.Errorf("left %v, %+v", left, s)
		}
	})
	t.Run("no row in the table and none in the file", func(t *testing.T) {
		f := newCatalogFixture(t, true, 60, 3)
		testdb.PutColdFile(t, f.pool, testdb.ColdFile{Day: day(60), State: "empty"})
		if _, err := f.pool.Exec(context.Background(), `DELETE FROM context_call_archive WHERE created_at < $1`, day(30)); err != nil {
			t.Fatal(err)
		}
		f.setPolicy(age)
		s := f.janitor(t)
		var chunks int
		if err := f.pool.QueryRow(context.Background(), `SELECT count(*) FROM timescaledb_information.chunks WHERE hypertable_name = 'context_call_archive'`).Scan(&chunks); err != nil || chunks != 1 || s.DaysKept != 0 || s.ChunksDropped != 1 {
			t.Errorf("%d chunks (%v), %+v", chunks, err, s)
		}
	})
	t.Run("late rows that are deleted", func(t *testing.T) {
		f := newCatalogFixture(t, true, 60, 3)
		testdb.PutColdFile(t, f.pool, testdb.ColdFile{Day: day(60), Rows: 1, State: "cold"})
		testdb.PutColdFile(t, f.pool, testdb.ColdFile{Day: day(60), Part: 2, State: "packing", Rows: 1})
		if _, err := f.pool.Exec(context.Background(), `DELETE FROM context_call_archive WHERE created_at < $1`, day(30)); err != nil {
			t.Fatal(err)
		}
		f.setPolicy(age)
		s := f.janitor(t)
		var chunks, parts int
		if err := f.pool.QueryRow(context.Background(), `SELECT (SELECT count(*) FROM timescaledb_information.chunks WHERE hypertable_name = 'context_call_archive'), (SELECT count(*) FROM context_call_archive_cold)`).Scan(&chunks, &parts); err != nil || chunks != 1 || parts != 1 || s.DaysKept != 0 {
			t.Errorf("%d chunks, %d parts in the catalog (%v), %+v", chunks, parts, err, s)
		}
	})
	t.Run("a day that stays is asked for ever less often", func(t *testing.T) {
		const every = 300 * time.Millisecond
		f := newCatalogFixtureEvery(t, every, true, 60, 3)
		f.answer = errors.New("the file is damaged")
		testdb.PutColdFile(t, f.pool, testdb.ColdFile{Day: day(60), Rows: 1})
		f.setPolicy(age)
		var at []time.Time
		for began := time.Now(); len(at) < 4 && time.Since(began) < 30*time.Second; time.Sleep(5 * time.Millisecond) {
			f.janitor(t)
			if len(f.asked) > len(at) {
				at = append(at, time.Now())
			}
		}
		for i, want := 1, every; i < len(at); i, want = i+1, 2*want {
			if gap := at[i].Sub(at[i-1]); gap < want-50*time.Millisecond {
				t.Errorf("try %d came %s after the one before, want %s", i+1, gap, want)
			}
		}
		if len(at) != 4 {
			t.Errorf("%d tries", len(at))
		}
	})
	t.Run("the archive is held", func(t *testing.T) {
		f := newCatalogFixture(t, true, 60, 50, 3)
		testdb.PutColdFile(t, f.pool, testdb.ColdFile{Day: day(60), Rows: 1})
		testdb.PutColdFile(t, f.pool, testdb.ColdFile{Day: day(50), Rows: 1})
		f.answer = fmt.Errorf("behind a dump: %w", record.ErrBusy)
		f.setPolicy(age)
		f.setPolicy(func(p *record.Policy) { p.MaxBytes = 5 }) // and the archive is over its limit
		if s := f.janitor(t); s.DaysKept != 0 || s.DropsSkipped != 1 || s.LastDropSkipped == nil || len(f.asked) != 1 {
			t.Errorf("asked %d times, %+v", len(f.asked), s)
		}
		f.answer = nil
		if s := f.janitor(t); s.DropsSkipped != 1 || s.ChunksDropped != 2 {
			t.Errorf("the next run: %+v", s)
		}
	})
}

// owed are the days that the status names as waiting for their packing, in days ago,
// with what it says of each.
func (f *catalogFixture) owed(t *testing.T, s record.Stats) (says map[int]string) {
	t.Helper()
	var status struct {
		Owed []struct {
			Day    time.Time `json:"day"`
			Since  time.Time `json:"since"`
			Reason string    `json:"reason"`
		} `json:"owed_days"`
	}
	raw, err := json.Marshal(s)
	if err == nil {
		err = json.Unmarshal(raw, &status)
	}
	if err != nil {
		t.Fatal(err)
	}
	says = map[int]string{}
	for _, d := range status.Owed {
		if time.Since(d.Since) > time.Hour {
			t.Errorf("%s waits since %s", d.Day, d.Since)
		}
		says[int(day(0).Sub(d.Day)/(24*time.Hour))] = d.Reason
	}
	return says
}

// TestAnOwedDayIsNamedAtOnce (M2 of the review of #924): a day whose packing was stopped
// stays for good, and takes the room of new rows in the end. No setting makes it due
// here, and the status and the log name it, with what to do about it at an instance that
// has the directory, and at one that has not.
func TestAnOwedDayIsNamedAtOnce(t *testing.T) {
	ctx := context.Background()
	const runLock = `(hashtext('ctx:archive-cold-run'), 0)`
	for _, with := range []bool{true, false} {
		t.Run(fmt.Sprintf("with a directory %v", with), func(t *testing.T) {
			f := newCatalogFixture(t, with, 60, 40, 20, 3)
			testdb.PutColdFile(t, f.pool, testdb.ColdFile{Day: day(60), State: "packing"})
			testdb.PutColdFile(t, f.pool, testdb.ColdFile{Day: day(40), Rows: 1})
			testdb.PutColdFile(t, f.pool, testdb.ColdFile{Day: day(40), Part: 2, State: "packing", Rows: 1}) // late rows
			testdb.PutColdFile(t, f.pool, testdb.ColdFile{Day: day(30), State: "packing"})                   // it has no row
			if _, err := f.pool.Exec(ctx, `INSERT INTO context_call_archive_cold (id, range_start, range_end, state, attempt) VALUES (gen_random_uuid(), $1, $2, 'packing', '00000000-0000-4000-8000-00000000abcd')`, day(20), day(19)); err != nil {
				t.Fatal(err)
			}
			var log bytes.Buffer
			before := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&log, nil)))
			defer slog.SetDefault(before)

			// A run is at work: it can be the packing of the day that has an attempt.
			run, err := f.pool.Acquire(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer run.Release()
			if _, err := run.Exec(ctx, `SELECT pg_advisory_lock`+runLock); err != nil {
				t.Fatal(err)
			}
			says := f.owed(t, f.janitor(t))
			if len(says) != 2 || !strings.Contains(says[20], "a packing run has it open, or a stopped one had while another is at work now: that one clears it, or the next run of the janitor does") || strings.Count(log.String(), "waits to be packed") != 1 {
				t.Errorf("while a run is at work: %v\n%s", says, log.String())
			}
			if _, err := run.Exec(ctx, `SELECT pg_advisory_unlock`+runLock); err != nil {
				t.Fatal(err)
			}
			for range 2 {
				says = f.owed(t, f.janitor(t))
			}
			command := fmt.Sprintf(`ctx manage call-archive-offload '' '{"day":"%s","drop":false}'`, day(60).Format(time.DateOnly))
			if len(says) != 2 || !strings.Contains(says[60], command) || !strings.Contains(says[60], "archive.max_bytes") {
				t.Errorf("%v", says)
			}
			if n := strings.Count(log.String(), "level=WARN"); n != 2 || !strings.Contains(log.String(), "call-archive-offload") {
				t.Errorf("%d warnings in three runs, want one a day:\n%s", n, log.String())
			}
			if with {
				if strings.Contains(says[60]+says[20], "no archive.cold_dir") || !strings.Contains(says[20], "the files of attempt 00000000-0000-4000-8000-00000000abcd, is not cleared") {
					t.Errorf("an instance that has the directory: %v", says)
				}
			} else {
				if !strings.Contains(says[60], "this instance has no archive.cold_dir") || !strings.Contains(says[20], "attempt 00000000-0000-4000-8000-00000000abcd can be the only copy") || strings.Contains(says[20], "DELETE") {
					t.Errorf("an instance without a directory: %v", says)
				}
				// What it says does what it says: the day goes.
				first, statement, _ := strings.Cut(says[60], "BEGIN ")
				if statement = "BEGIN " + statement; !strings.Contains(first, "ctx-callarchive adopt") {
					t.Errorf("the day is given up before a forgotten file was looked for: %s", first)
				}
				if _, err := f.pool.Exec(ctx, statement, pgx.QueryExecModeSimpleProtocol); err != nil { // several in one, as psql sends them
					t.Fatalf("%q: %v", statement, err)
				}
				f.setPolicy(func(p *record.Policy) { p.RetentionDays = 50 })
				if says = f.owed(t, f.janitor(t)); len(says) != 1 || !slices.Equal(f.ages(t), []int{40, 20, 3}) {
					t.Errorf("given up: %v, left %v", says, f.ages(t))
				}
				return
			}
			// Without a row in the table there is nothing to pack, and what the run left counts.
			if _, err := f.pool.Exec(ctx, `INSERT INTO context_call_archive_cold (id, range_start, range_end, state, attempt) VALUES (gen_random_uuid(), $1, $2, 'packing', gen_random_uuid())`, day(10), day(9)); err != nil {
				t.Fatal(err)
			}
			if says = f.owed(t, f.janitor(t)); !strings.Contains(says[10], "The table has no row of the day, so what the run left can be the only copy") || strings.Contains(says[10], "nothing is left to pack") != with || strings.Contains(says[10], "call-archive-offload") {
				t.Errorf("a day without a row: %v", says)
			}
			if _, err := f.pool.Exec(ctx, `DELETE FROM context_call_archive_cold WHERE range_start = $1`, day(10)); err != nil {
				t.Fatal(err)
			}
			// Packed, it waits no more; and one that loses its last row goes.
			if _, err := f.pool.Exec(ctx, `UPDATE context_call_archive_cold SET state = 'packed', generation = 1 WHERE range_start = $1`, day(60)); err != nil {
				t.Fatal(err)
			}
			if _, err := f.pool.Exec(ctx, `UPDATE context_call_archive_cold SET attempt = NULL WHERE range_start = $1`, day(20)); err != nil {
				t.Fatal(err)
			}
			if says = f.owed(t, f.janitor(t)); len(says) != 1 || says[20] == "" {
				t.Errorf("one is packed: %v", says)
			}
			if _, err := f.pool.Exec(ctx, `DELETE FROM context_call_archive WHERE created_at >= $1 AND created_at < $2`, day(20), day(19)); err != nil {
				t.Fatal(err)
			}
			if says = f.owed(t, f.janitor(t)); len(says) != 0 {
				t.Errorf("nothing is left of the other: %v", says)
			}
		})
	}
}

// TestAnOwedDayIsNamedInAnyTimeZone: an archive's day has 24 hours, that of the session
// 23 where the clocks go forward. All rows of this one came in the last of them.
func TestAnOwedDayIsNamedInAnyTimeZone(t *testing.T) {
	ctx := context.Background()
	f := newCatalogFixture(t, true)
	conf := f.pool.Config()
	conf.ConnConfig.RuntimeParams["timezone"] = "Europe/Berlin"
	pool, err := pgxpool.NewWithConfig(ctx, conf)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	at := time.Date(2026, 3, 29, 0, 0, 0, 0, time.UTC)
	testdb.PutColdFile(t, f.pool, testdb.ColdFile{Day: at, State: "packing"})
	if _, err := pool.Exec(ctx, `INSERT INTO context_call_archive (created_at, pipeline, scopes) VALUES ($1, 'jd', '{jd}')`, at.Add(23*time.Hour+30*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if days, err := store.OwedArchiveDays(ctx, pool, nil, nil); err != nil || len(days) != 1 || !days[0].Day.Equal(at) {
		t.Errorf("%+v, %v", days, err)
	}
}

// TestJanitorLooksAgainUnderTheLock: what the janitor saw before it had the lock
// can have changed. The packer publishes a day that had no file, or begins with one,
// and a row comes into a day that had none left: all of them stay.
func TestJanitorLooksAgainUnderTheLock(t *testing.T) {
	ctx := context.Background()
	for name, c := range map[string]struct {
		before, meanwhile func(t *testing.T, f *catalogFixture)
	}{
		"a file": {func(*testing.T, *catalogFixture) {}, func(t *testing.T, f *catalogFixture) {
			testdb.PutColdFile(t, f.pool, testdb.ColdFile{Day: day(60), Rows: 1})
		}},
		"a packing run": {func(*testing.T, *catalogFixture) {}, func(t *testing.T, f *catalogFixture) {
			testdb.PutColdFile(t, f.pool, testdb.ColdFile{Day: day(60), State: "packing"})
		}},
		"a late row": {func(t *testing.T, f *catalogFixture) {
			testdb.PutColdFile(t, f.pool, testdb.ColdFile{Day: day(60), Rows: 1, State: "cold"})
			if _, err := f.pool.Exec(ctx, `DELETE FROM context_call_archive WHERE created_at < $1`, day(30)); err != nil {
				t.Fatal(err)
			}
		}, func(t *testing.T, f *catalogFixture) {
			if _, err := f.pool.Exec(ctx, `INSERT INTO context_call_archive (created_at, pipeline, scopes) VALUES ($1, 'jd', '{jd}')`, day(60)); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newCatalogFixture(t, false, 60, 3)
			c.before(t, f)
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
			c.meanwhile(t, f)
			if err := packer.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			if left := f.ages(t); !slices.Equal(left, []int{60, 3}) || len(f.asked) != 0 {
				t.Errorf("left %v, asked %v", left, f.asked)
			}
		})
	}
}

// TestAPackingThatBeginsWhileTheDropWaits (L1 of the review of #924): the catalog is
// asked behind the last lock. While a reader holds the janitor off the day, a packing
// run enters it; or its entry is being written as the janitor has the day at last. The
// day stays in both, for the packing to read.
func TestAPackingThatBeginsWhileTheDropWaits(t *testing.T) {
	ctx := context.Background()
	const enter = `INSERT INTO context_call_archive_cold (id, range_start, range_end, part, state, attempt) VALUES (gen_random_uuid(), $1, $2, 1, 'packing', gen_random_uuid())`
	for name, readerHolds := range map[string]bool{"behind a reader": true, "beside the entry": false} {
		t.Run(name, func(t *testing.T) {
			f := newCatalogFixture(t, false, 60, 3)
			f.setPolicy(func(p *record.Policy) { p.RetentionDays = 30 })
			tx, err := f.pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback(ctx) }()
			if readerHolds {
				_, err = tx.Exec(ctx, `LOCK TABLE `+f.chunk(t, 60)+` IN ACCESS SHARE MODE`)
			} else {
				_, err = tx.Exec(ctx, enter, day(60), day(59))
			}
			if err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() { done <- f.rec.Janitor(ctx) }()
			for waits, end := false, time.Now().Add(record.LockWait); !waits && time.Now().Before(end); time.Sleep(time.Millisecond) {
				if err := f.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_locks WHERE locktype = 'relation' AND NOT granted AND database = (SELECT oid FROM pg_database WHERE datname = current_database()))`).Scan(&waits); err != nil {
					t.Fatal(err)
				}
			}
			if readerHolds {
				// The janitor waits for the day, and keeps nobody from the catalog for that.
				soon, stop := context.WithTimeout(ctx, record.LockWait/4)
				defer stop()
				if _, err := f.pool.Exec(soon, enter, day(60), day(59)); err != nil {
					t.Fatal(err)
				}
			}
			if err := tx.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			if left, s := f.ages(t), f.rec.Stats(); !slices.Equal(left, []int{60, 3}) || s.DropsSkipped != 1 {
				t.Errorf("left %v, %+v", left, s)
			}
		})
	}
}

// chunk is the table of the day that is ago days old.
func (f *catalogFixture) chunk(t *testing.T, ago int) (name string) {
	t.Helper()
	if err := f.pool.QueryRow(context.Background(), `SELECT format('%I.%I', chunk_schema, chunk_name) FROM timescaledb_information.chunks WHERE hypertable_name = 'context_call_archive' AND range_start = $1`, day(ago)).Scan(&name); err != nil {
		t.Fatal(err)
	}
	return name
}

// reader holds the day that is ago days old for a while, as a long query does.
func (f *catalogFixture) reader(t *testing.T, ago int, during time.Duration) {
	t.Helper()
	f.hold(t, `LOCK TABLE `+f.chunk(t, ago)+` IN ACCESS SHARE MODE`, during)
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

// TestJanitorGoesOnBehindADayThatIsGone: a day that somebody else dropped after
// the janitor listed it is nothing to wait for, so the days behind it go in the
// same run.
func TestJanitorGoesOnBehindADayThatIsGone(t *testing.T) {
	f := newCatalogFixture(t, true, 60, 50, 40, 3)
	f.givenUp(t, 40)
	testdb.PutColdFile(t, f.pool, testdb.ColdFile{Day: day(60)})
	f.beside = func(ctx context.Context) error {
		_, err := f.pool.Exec(ctx, `SELECT drop_chunks('context_call_archive', newer_than => $1::timestamptz, older_than => $1::timestamptz + interval '1 day')`, day(50))
		return err
	}
	f.setPolicy(func(p *record.Policy) { p.RetentionDays = 30 })
	if s, left := f.janitor(t), f.ages(t); !slices.Equal(left, []int{3}) || s.ChunksDropped != 2 || s.DropsSkipped != 0 || s.DaysKept != 0 {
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

// TestJanitorMeasuresBesideADrop: a chunk that is dropped between the list of
// the chunks and its measurement is no failure of the janitor's run.
func TestJanitorMeasuresBesideADrop(t *testing.T) {
	ctx := context.Background()
	f := newCatalogFixture(t, false, 60, 3)
	drop, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = drop.Rollback(ctx) }()
	if _, err := drop.Exec(ctx, `SELECT drop_chunks('context_call_archive', older_than => $1::timestamptz)`, day(30)); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- f.rec.Janitor(ctx) }()
	for waits, end := false, time.Now().Add(30*time.Second); !waits; time.Sleep(time.Millisecond) {
		if err := f.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_locks WHERE locktype = 'relation' AND NOT granted AND database = (SELECT oid FROM pg_database WHERE datname = current_database()))`).Scan(&waits); err != nil || time.Now().After(end) {
			t.Fatalf("the measurement does not wait: %v", err)
		}
	}
	if err := drop.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Error(err)
	}
	if s := f.rec.Stats(); s.Bytes != 10 {
		t.Errorf("%+v, want the bytes of the row that is left", s)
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
	f := newFixture(t, record.Options{Tidy: func(context.Context) (map[string]callarchive.KeptFile, error) {
		tidied.Add(1)
		return nil, errors.New("the disk is not there")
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

// TestWhatTheFilesSay: behind each run of the janitor one file is checked. What the check
// says is in the status, and in the log once; a check that could not be made leaves what
// was known, and says why. An owed day that a silent run holds is named, and why.
func TestWhatTheFilesSay(t *testing.T) {
	var log lockedLog
	before := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&log, nil)))
	defer slog.SetDefault(before)
	bad := []callarchive.UnfitFile{{Day: day(40), File: "a.ctxarc", State: "damaged", Since: day(1), Reason: "a bit"}}
	type answer struct {
		last  callarchive.FileCheck
		unfit []callarchive.UnfitFile
		err   error
	}
	answers := []answer{
		{callarchive.FileCheck{At: day(1), File: "a.ctxarc"}, bad, nil},
		{callarchive.FileCheck{}, bad, errors.New("not mounted")},
		{callarchive.FileCheck{}, nil, record.ErrBusy},
		{callarchive.FileCheck{At: day(0), File: "b.ctxarc"}, []callarchive.UnfitFile{}, nil},
	}
	next, seen := make(chan answer), make(chan struct{})
	since := day(0)
	f := newFixture(t, record.Options{JanitorEvery: time.Millisecond, DropPacked: func(context.Context, time.Time) error { return record.ErrSilent },
		Silent: func() *callarchive.SilentRun {
			return &callarchive.SilentRun{Since: since} // nothing was heard of it at all
		},
		Check: func(ctx context.Context) (callarchive.FileCheck, []callarchive.UnfitFile, error) {
			select {
			case seen <- struct{}{}: // the one before is in the status
			case <-ctx.Done():
				return callarchive.FileCheck{}, nil, ctx.Err()
			}
			select {
			case a := <-next:
				return a.last, a.unfit, a.err
			case <-ctx.Done():
				return callarchive.FileCheck{}, nil, ctx.Err()
			}
		}})
	conn, err := f.pool.Acquire(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	for _, sql := range []string{
		`INSERT INTO context_call_archive (created_at, pipeline, scopes) VALUES (now() - interval '20 days', 'jd', '{jd}')`,
		`INSERT INTO context_call_archive_cold (id, range_start, range_end, state, attempt) SELECT gen_random_uuid(), d, d + interval '1 day', 'packing', gen_random_uuid() FROM date_bin('1 day', now() - interval '20 days', '2000-01-01Z'::timestamptz) d`,
		`SELECT pg_advisory_lock(` + store.ArchiveRunLock + `)`,
	} {
		if _, err := conn.Exec(context.Background(), sql); err != nil {
			t.Fatal(err)
		}
	}
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); f.rec.Run(ctx) }()
	defer func() { stop(); <-done }()
	<-seen
	if s := f.rec.Stats(); len(s.OwedDays) != 1 || !strings.HasPrefix(s.OwedDays[0].Reason, "the run at work has been silent since "+since.Format(time.RFC3339)+", without a word about what it does, so nothing packs the day") || s.SilentRun == nil || strings.Count(log.String(), "a day waits to be packed") != 1 {
		t.Errorf("a day that a silent run holds: %+v, the log:\n%s", s.OwedDays, log.String())
	}
	for i, a := range answers {
		next <- a
		<-seen
		s := f.rec.Stats()
		wantFile, wantError, wantUnfit := "a.ctxarc", "", 1
		if i > 0 {
			wantError = "not mounted"
		}
		if i == 3 {
			wantFile, wantError, wantUnfit = "b.ctxarc", "", 0
		}
		if s.LastFileCheck == nil || s.LastFileCheck.File != wantFile || s.LastFileCheck.Error != wantError || len(s.UnfitFiles) != wantUnfit {
			t.Errorf("answer %d: %+v, %+v", i, s.LastFileCheck, s.UnfitFiles)
		}
	}
	for _, once := range []string{"level=WARN msg=\"call archive: a file does not pass its check", "level=WARN msg=\"call archive: no file of the archive can be checked", "did not pass its check is in order again"} {
		if n := strings.Count(log.String(), once); n != 1 {
			t.Errorf("%d times %q in the log:\n%s", n, once, log.String())
		}
	}
}

// lockedLog is a log that more than one goroutine writes to.
type lockedLog struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

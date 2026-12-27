//go:build integration

package cold

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/GottZ/ctx/internal/store"
)

// clockAhead sets the clock of the database ahead of this process's by d, or behind it: what
// a statement of ctx reads from it, and what the tables of the call archive take from it by
// default.
func (f *packFixture) clockAhead(t testing.TB, d time.Duration) {
	t.Helper()
	by := fmt.Sprintf("interval '%d milliseconds'", d.Milliseconds())
	f.exec(t, `CREATE SCHEMA other_clock;
	  CREATE FUNCTION other_clock.now() RETURNS timestamptz LANGUAGE sql STABLE AS $$ SELECT pg_catalog.now() + `+by+` $$;
	  CREATE FUNCTION other_clock.statement_timestamp() RETURNS timestamptz LANGUAGE sql STABLE AS $$ SELECT pg_catalog.statement_timestamp() + `+by+` $$;
	  CREATE FUNCTION other_clock.clock_timestamp() RETURNS timestamptz LANGUAGE sql VOLATILE AS $$ SELECT pg_catalog.clock_timestamp() + `+by+` $$;
	  CREATE FUNCTION other_clock.uuidv7() RETURNS uuid LANGUAGE sql VOLATILE AS $$ SELECT pg_catalog.uuidv7(`+by+`) $$;
	  DO $$ DECLARE c record; BEGIN
	    FOR c IN SELECT table_name, column_name, column_default FROM information_schema.columns
	              WHERE table_schema = 'public' AND table_name LIKE 'context\_call\_archive%' AND column_default IN ('now()', 'uuidv7()') LOOP
	      EXECUTE format('ALTER TABLE %I ALTER %I SET DEFAULT other_clock.%s', c.table_name, c.column_name, c.column_default);
	    END LOOP;
	    -- Only behind a schema that is named does pg_catalog not come first.
	    EXECUTE format('ALTER DATABASE %I SET search_path = public, other_clock, pg_catalog', current_database());
	  END $$`)
	f.pool.Reset()
	if ahead := time.Until(f.clock(t)); (ahead - d).Abs() > 10*time.Second {
		t.Fatalf("the clock of the database is ahead by %s, want %s", ahead, d)
	}
}

// stopped is an attempt to pack the day that was stopped when its file had its name. A run
// that ended before that has left no such file, so it is none, whatever its error was.
func (f *packFixture) stopped(t testing.TB) attempt {
	t.Helper()
	var a *attempt
	h := testHooks{after: func(n int, now attempt) error {
		if n != 3 {
			return nil
		}
		a = &now
		return errDisk
	}, disk: func(d disk) disk { return keeping{d} }}
	if _, err := Pack(context.Background(), f.options(h), packDay); err == nil || a == nil {
		t.Fatalf("the run did not stop when its file had its name: %v", err)
	}
	return *a
}

// TestTheClockOfCtxdIsNotTheDatabases: the clock of ctxd is a minute ahead of the database's,
// or behind it. Whether a deletion took rows of a file is a question of which came first, and
// it is answered as with one clock.
func TestTheClockOfCtxdIsNotTheDatabases(t *testing.T) {
	ctx := context.Background()
	const breath = 5 * time.Millisecond // an id is of its millisecond
	for name, ahead := range map[string]time.Duration{"ctxd is ahead": -time.Minute, "ctxd is behind": time.Minute} {
		for of, del := range deletions {
			t.Run(name+", "+of+" after the file", func(t *testing.T) {
				f := newPackFixture(t)
				f.clockAhead(t, ahead)
				f.calls(t, 6)
				packed := f.pack(t, testHooks{})
				f.drop(t, testHooks{})
				f.forget(t)
				del(f, t, nil)
				if got, _ := f.report(t, packed.File); got.State != "cold" || got.RowsTaken != 6 {
					t.Fatalf("%+v", got)
				}
			})
			t.Run(name+", "+of+" run again up to a time before the file", func(t *testing.T) {
				f := newPackFixture(t)
				f.clockAhead(t, ahead)
				f.calls(t, 6)
				time.Sleep(breath)
				before := f.clock(t)
				time.Sleep(breath)
				packed := f.pack(t, testHooks{})
				f.drop(t, testHooks{})
				f.forget(t)
				del(f, t, &before)
				if got, _ := f.report(t, packed.File); got.State != "" || got.RowsTaken != 0 || !strings.Contains(got.Reason, "takes 6 of its rows by its words") {
					t.Fatalf("%+v", got)
				}
			})
			// The rows went without an order, so the file of the stopped attempt is the only
			// copy of them, and no deletion that is run again takes it.
			t.Run(name+", "+of+" run again up to a time before a file that was left", func(t *testing.T) {
				f := newPackFixture(t)
				f.clockAhead(t, ahead)
				f.calls(t, 6)
				time.Sleep(breath)
				before := f.clock(t)
				time.Sleep(breath)
				a := f.stopped(t)
				f.exec(t, noRows)
				del(f, t, &before)
				kept, err := Tidy(ctx, f.options(testHooks{}))
				if k := kept[a.id]; err != nil || k.RowsOnlyHere == nil || *k.RowsOnlyHere != 6 || !slices.Contains(f.files(t), a.file()) {
					t.Fatalf("%+v, %v, the files: %q", kept, err, f.files(t))
				}
			})
		}
		t.Run(name+", a purge at work beside a file that was left", func(t *testing.T) {
			f := newPackFixture(t)
			f.clockAhead(t, ahead)
			f.calls(t, 6)
			end := f.halfAPurge(t, beforeItsPass)
			f.stopped(t)
			end()
			if kept, err := Tidy(ctx, f.options(testHooks{})); err != nil || len(kept) != 0 || len(f.files(t)) != 0 {
				t.Fatalf("%+v, %v, the files: %q", kept, err, f.files(t))
			}
		})
		// left_by_as_of counts a file that was begun after the time.
		t.Run(name+", a time before the file and one after it", func(t *testing.T) {
			f := newPackFixture(t)
			f.clockAhead(t, ahead)
			f.calls(t, 6)
			var times []time.Time
			for i := range 2 {
				time.Sleep(breath)
				times = append(times, f.clock(t))
				time.Sleep(breath)
				if i == 0 {
					f.pack(t, testHooks{})
					f.drop(t, testHooks{})
				}
			}
			for i, want := range []int64{1, 0} {
				got, err := store.ClearCallArchive(ctx, f.pool, store.ArchiveClear{Scopes: []string{"pk-b"}, AsOf: &times[i]})
				if err != nil || got.LeftByAsOf["cold_archives"] != want {
					t.Errorf("up to %s: %+v, %v, want %d files", times[i], got.LeftByAsOf, err, want)
				}
			}
		})
	}
}

// noTime is what the database answers a question for its time with (clockFails).
const noTime = "PK001"

// clockFails has the database fail when it is asked for an id of its time (store.ClockID),
// and with nothing else: the defaults of the tables keep the function that they have.
func (f *packFixture) clockFails(t testing.TB) (mended func()) {
	t.Helper()
	f.exec(t, `CREATE SCHEMA no_clock;
	  CREATE FUNCTION no_clock.uuidv7() RETURNS uuid LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'no time' USING ERRCODE = '`+noTime+`'; END $$;
	  DO $$ BEGIN EXECUTE format('ALTER DATABASE %I SET search_path = public, no_clock, pg_catalog', current_database()); END $$`)
	f.pool.Reset()
	return func() {
		t.Helper()
		f.exec(t, `DROP FUNCTION no_clock.uuidv7()`)
	}
}

// isNoTime: the answer is the error of the question.
func isNoTime(err error) bool {
	var pg *pgconn.PgError
	return errors.As(err, &pg) && pg.Code == noTime
}

// TestADeletionThatGetsNoTime: a deletion that cannot ask the database since when it is at
// work answers with that error, and nothing is deleted (a tenant is offboarding by then, as
// after every delete that stops). Asked again, it takes the rows.
func TestADeletionThatGetsNoTime(t *testing.T) {
	ctx := context.Background()
	one := int64(1)
	purge := store.PurgeQuery{Scope: "pk-b", AllTenants: true}
	for name, del := range map[string]func(*packFixture) error{
		"clear of a scope": func(f *packFixture) error {
			_, err := store.ClearCallArchive(ctx, f.pool, store.ArchiveClear{Scopes: []string{"pk-b"}})
			return err
		},
		"clear of a tenant": func(f *packFixture) error {
			_, err := store.ClearCallArchive(ctx, f.pool, store.ArchiveClear{TenantID: f.b, Scopes: []string{"pk-b"}})
			return err
		},
		"dry run of a purge": func(f *packFixture) error {
			_, err := store.PurgeScope(ctx, f.pool, purge)
			return err
		},
		"purge of a scope": func(f *packFixture) error {
			q := purge
			q.ConfirmBlocks = &one
			_, err := store.PurgeScope(ctx, f.pool, q)
			return err
		},
		"delete of a tenant": func(f *packFixture) error {
			return store.PruneTenant(ctx, f.pool, f.b, store.APIStamp(uuid.NewString(), "pk"))
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newPackFixture(t)
			block := must(collect[string](f.pool.Query(ctx, `INSERT INTO context_blocks (category, title, content, scope) VALUES ('learnings', 'pk block', 'pk', 'pk-b') RETURNING id::text`)))
			f.calls(t, 3)
			f.calls(t, 3, block...)
			if _, _, err := store.CreateApiKey(ctx, f.pool, "pk", "pk-b", []string{"pk-b"}, f.b); err != nil {
				t.Fatal(err)
			}
			there := func() string {
				t.Helper()
				return must(collect[string](f.pool.Query(ctx, `SELECT format('%s rows, %s blocks, %s keys, %s orders', (SELECT count(*) FROM context_call_archive),
				  (SELECT count(*) FROM context_blocks WHERE scope = 'pk-b'), (SELECT count(*) FROM context_api_keys WHERE home_scope = 'pk-b'), (SELECT count(*) FROM context_call_archive_erasures))`)))[0]
			}
			const all = "6 rows, 1 blocks, 1 keys, 0 orders"
			mended := f.clockFails(t)
			if err := del(f); !isNoTime(err) {
				t.Errorf("without a time: %v", err)
			}
			if got := there(); got != all {
				t.Errorf("without a time: %s, want %s", got, all)
			}
			mended()
			if err := del(f); err != nil {
				t.Errorf("asked again: %v", err)
			}
			want := "0 rows, "
			if name == "dry run of a purge" {
				want = all
			}
			if got := there(); !strings.HasPrefix(got, want) {
				t.Errorf("asked again: %s, want %s", got, want)
			}
		})
	}
}

// TestAPackingThatGetsNoTime: a packing that cannot ask the database when its file is begun
// answers with that error. No file is begun, and the day stays owed one.
func TestAPackingThatGetsNoTime(t *testing.T) {
	f := newPackFixture(t)
	f.calls(t, 6)
	table := f.table(t)
	mended := f.clockFails(t)
	if res, err := Pack(context.Background(), f.options(testHooks{}), packDay); !isNoTime(err) {
		t.Errorf("without a time: %+v, %v", res, err)
	}
	if f.table(t) != table {
		t.Error("the table is not as it was")
	}
	f.takeOwed(t, 1)
	f.nothingPacked(t)
	mended()
	f.packed(t, f.pack(t, testHooks{}), nil)
}

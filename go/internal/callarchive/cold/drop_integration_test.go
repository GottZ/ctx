//go:build integration

// Dropping a packed day (#698, step 3, second half): after every outcome each
// row of the day can be read exactly once, in the table or in a file that is
// cold, and no day leaves the table whose file has not been read whole.
package cold

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/callarchive/arcfile"
	"github.com/GottZ/ctx/internal/callarchive/record"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
	"github.com/GottZ/ctx/internal/testtree"
)

func (f *packFixture) drop(t testing.TB, h testHooks) *Result {
	t.Helper()
	res, err := Drop(context.Background(), f.options(h), packDay)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func (f *packFixture) exec(t testing.TB, sql string, args ...any) {
	t.Helper()
	if _, err := f.pool.Exec(context.Background(), sql, args...); err != nil {
		t.Fatal(err)
	}
}

// once fails unless exactly the rows want can be read, each once: from the
// table and from the files that are cold. A packed file is a copy.
func (f *packFixture) once(t testing.TB, want []string) {
	t.Helper()
	got := f.dayIDs(t)
	cold, err := collect[string](f.pool.Query(context.Background(), `SELECT p.file_name FROM context_call_archive_cold c JOIN context_call_archive_copies p ON p.archive_id = c.id AND p.generation = c.generation WHERE c.state = 'cold'`))
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range cold {
		file, err := os.Open(filepath.Join(f.dir, name))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := arcfile.Read(file, arcfile.ReaderOptions{}, func(r *arcfile.Row) error { got = append(got, r.ID()); return nil }); err != nil {
			t.Fatal(err)
		}
		_ = file.Close()
	}
	want = slices.Clone(want)
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("%d rows can be read (%d in %d cold files), want %d, each once", len(got), len(got)-len(f.dayIDs(t)), len(cold), len(want))
	}
}

// stays fails unless Drop refuses for a reason with text, and the table and the
// state of the archive are as they were.
func (f *packFixture) stays(t testing.TB, o Options, text string) *Refusal {
	t.Helper()
	before := f.table(t)
	res, err := Drop(context.Background(), o, packDay)
	var no *Refusal
	if !errors.As(err, &no) || !strings.Contains(no.Reason, text) {
		t.Fatalf("%+v %v, want a refusal with %q", res, err, text)
	}
	if f.table(t) != before {
		t.Error("the table changed")
	}
	if c := f.catalog(t); !strings.Contains(strings.Join(c, " "), " packed rows=") {
		t.Errorf("catalog %q", c)
	}
	return no
}

// TestDropADay: the day leaves the table, its neighbours stay, the file has it,
// and asking again answers the same.
func TestDropADay(t *testing.T) {
	f := newPackFixture(t)
	ids := f.seed(t, 150)
	var no *Refusal
	if _, err := Drop(context.Background(), f.options(testHooks{}), packDay); !errors.As(err, &no) || !strings.Contains(no.Reason, "is not packed") {
		t.Fatalf("a day without a file: %v", err)
	}
	packed := f.pack(t, testHooks{})
	res := f.drop(t, testHooks{})
	if res.State != "cold" || res.ColdAt == nil || res.ID != packed.ID || res.File != packed.File || res.Drop == nil || res.Drop.ErasedRows != 0 || res.LateRows != 0 {
		t.Errorf("%+v %+v", res, res.Drop)
	}
	f.once(t, ids)
	var rows, chunks int
	if err := f.pool.QueryRow(context.Background(), `SELECT (SELECT count(*) FROM context_call_archive), (SELECT count(*) FROM timescaledb_information.chunks WHERE hypertable_name = 'context_call_archive')`).Scan(&rows, &chunks); err != nil || rows != 2 || chunks != 2 {
		t.Errorf("%d rows in %d chunks are left (%v), want the two neighbours", rows, chunks, err)
	}
	if got, want := f.catalog(t), []string{"archive p1 g1 cold rows=150", "copy " + res.File + " present"}; !slices.Equal(got, want) {
		t.Errorf("catalog %q, want %q", got, want)
	}
	again := f.drop(t, testHooks{})
	if again.State != "cold" || again.Drop != nil || again.ID != res.ID {
		t.Errorf("asked again: %+v", again)
	}
	if _, err := Pack(context.Background(), f.options(testHooks{}), packDay); !errors.As(err, &no) || !strings.Contains(no.Reason, "state cold") {
		t.Errorf("packing a cold day: %v", err)
	}
}

// TestDropKeepsLateRows: rows that no file holds are in the table after the
// drop, with everything they have: those the packing counted, those that came
// later, and one whose insert was still open when the file was published (which
// late_rows cannot know).
func TestDropKeepsLateRows(t *testing.T) {
	for _, counted := range []int{0, 3} {
		t.Run(fmt.Sprintf("%d counted", counted), func(t *testing.T) {
			f := newPackFixture(t)
			ids := f.seed(t, 60)
			open, err := f.pool.Begin(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = open.Rollback(context.Background()) }()
			var id string
			if err := open.QueryRow(context.Background(), `INSERT INTO context_call_archive (created_at, pipeline, scopes) VALUES ($1, 'pk', '{pk-a}') RETURNING id::text`, packDay.Add(time.Hour)).Scan(&id); err != nil {
				t.Fatal(err)
			}
			var late []string
			res := f.pack(t, testHooks{after: func(n int, _ attempt) error {
				for i := range counted {
					if n == 5 {
						late = append(late, f.row(t, packDay.Add(2*time.Hour), 1000+i))
					}
				}
				return nil
			}})
			if res.LateRows != int64(counted) {
				t.Fatalf("late rows %d, want %d", res.LateRows, counted)
			}
			if err := open.Commit(context.Background()); err != nil {
				t.Fatal(err)
			}
			late = append(late, id)
			for i := range 500 {
				late = append(late, f.row(t, packDay.Add(3*time.Hour+time.Duration(i)*time.Second), 2000+i))
			}
			digest := func() (sum string) {
				if err := f.pool.QueryRow(context.Background(), `SELECT count(*) || md5(string_agg(t::text, '|' ORDER BY t.id)) FROM context_call_archive t WHERE t.id = ANY($1::uuid[])`, late).Scan(&sum); err != nil {
					t.Fatal(err)
				}
				return sum
			}
			before := digest()
			dropped := f.drop(t, testHooks{})
			if dropped.LateRows != int64(len(late)) || digest() != before {
				t.Errorf("%d late rows (%+v), want %d as they were", dropped.LateRows, dropped, len(late))
			}
			f.once(t, append(ids, late...))
			if got, want := f.catalog(t)[1], fmt.Sprintf("archive p2 g0 packing rows=%d", len(late)); got != want {
				t.Errorf("catalog %q, want %q", got, want)
			}
		})
	}
	t.Run("deleted since", func(t *testing.T) {
		f := newPackFixture(t)
		ids := f.seed(t, 12)
		f.pack(t, testHooks{after: func(n int, _ attempt) error {
			if n == 5 {
				f.exec(t, `INSERT INTO context_call_archive (created_at, pipeline, scopes) VALUES ($1, 'pk', '{pk-late}')`, packDay)
			}
			return nil
		}})
		f.clear(t, "pk-late")
		if res := f.drop(t, testHooks{}); res.LateRows != 0 || len(f.catalog(t)) != 2 {
			t.Errorf("%+v, catalog %q", res, f.catalog(t))
		}
		f.once(t, ids)
	})
}

// TestDropRefuses: nothing leaves the table on the word of the catalog.
func TestDropRefuses(t *testing.T) {
	file := func(f *packFixture, res *Result) string { return filepath.Join(f.dir, res.File) }
	for name, c := range map[string]struct {
		break_ func(t *testing.T, f *packFixture, res *Result)
		text   string
		state  string // of the copy afterwards
	}{
		"a byte is another one": {func(t *testing.T, f *packFixture, res *Result) {
			b := must(os.ReadFile(file(f, res)))
			b[len(b)/2] ^= 1
			if err := os.WriteFile(file(f, res), b, 0o600); err != nil {
				t.Fatal(err)
			}
		}, "is damaged", "damaged"},
		"it is cut": {func(t *testing.T, f *packFixture, res *Result) {
			if err := os.Truncate(file(f, res), res.FileBytes-1); err != nil {
				t.Fatal(err)
			}
		}, "is damaged", "damaged"},
		"it is gone": {func(t *testing.T, f *packFixture, res *Result) {
			if err := os.Remove(file(f, res)); err != nil {
				t.Fatal(err)
			}
		}, "is missing", "missing"},
		"it is another whole file": {func(t *testing.T, f *packFixture, res *Result) {
			f.rewrite(t, attempt{archive: res.ID, id: strings.Split(res.File, ".")[3], start: packDay, part: 1, generation: 1}, func(_ *arcfile.Header, r *arcfile.Row) bool { return r == nil || !strings.Contains(string(r.Request), `"n":3,`) })
		}, "is damaged", "damaged"},
		"the catalog has it as removed": {func(t *testing.T, f *packFixture, _ *Result) {
			f.exec(t, `UPDATE context_call_archive_copies SET state = 'removed'`)
		}, "as removed", "removed"},
		"a row was changed": {func(t *testing.T, f *packFixture, _ *Result) {
			f.exec(t, `UPDATE context_call_archive SET model = 'another' WHERE created_at = $1`, packDay)
		}, "has another content in the table", "present"},
		"a body was changed": {func(t *testing.T, f *packFixture, _ *Result) {
			f.exec(t, `UPDATE context_call_archive SET response_z = NULL WHERE created_at = $1`, packDay)
		}, "has another content in the table", "present"},
		"a row went without an order": {func(t *testing.T, f *packFixture, _ *Result) {
			f.exec(t, `DELETE FROM context_call_archive WHERE created_at = $1`, packDay)
		}, "lacks 1 of the 12 rows", "present"},
		"a release added a column": {func(t *testing.T, f *packFixture, _ *Result) {
			f.exec(t, `ALTER TABLE context_call_archive ADD COLUMN zz_null TEXT, ADD COLUMN zz_new INT NOT NULL DEFAULT 7`)
		}, `has a column "zz_new"`, "present"},
		"every row went without an order": {func(t *testing.T, f *packFixture, _ *Result) {
			f.exec(t, `DELETE FROM context_call_archive WHERE created_at >= $1 AND created_at < $2`, packDay, packDay.AddDate(0, 0, 1))
		}, "lacks 12 of the 12 rows", "present"},
		"the chunk went by hand": {func(t *testing.T, f *packFixture, _ *Result) {
			f.exec(t, `SELECT drop_chunks('context_call_archive', newer_than => $1::timestamptz, older_than => $2::timestamptz)`, packDay, packDay.AddDate(0, 0, 1))
		}, "no chunk of", "present"},
		"a row went, and the order is for another file": {func(t *testing.T, f *packFixture, _ *Result) {
			other := testdb.PutColdFile(t, f.pool, testdb.ColdFile{Day: packDay.AddDate(0, 0, -9), State: "cold", Rows: 1, Blocks: []string{f.blockA}})
			f.exec(t, `DELETE FROM context_call_archive WHERE created_at = $1`, packDay)
			f.exec(t, `WITH o AS (INSERT INTO context_call_archive_erasures (deletion_id, reason, covers, block_ids, as_of) VALUES (gen_random_uuid(), 'purge', 'blocks', ARRAY[$1::uuid], now()) RETURNING id)
			  INSERT INTO context_call_archive_erasure_targets (erasure_id, archive_id) SELECT id, $2::uuid FROM o`, f.blockA, other)
		}, "lacks 1 of the 12 rows", "present"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newPackFixture(t)
			f.seed(t, 12)
			res := f.pack(t, testHooks{})
			c.break_(t, f, res)
			if no := f.stays(t, f.options(testHooks{}), c.text); no.Busy {
				t.Error("the reason goes away by itself?")
			}
			var state string
			if err := f.pool.QueryRow(context.Background(), `SELECT state FROM context_call_archive_copies`).Scan(&state); err != nil || state != c.state {
				t.Errorf("the catalog has the file as %q (%v), want %q", state, err, c.state)
			}
		})
	}
	t.Run("a column without a value", func(t *testing.T) {
		f := newPackFixture(t)
		ids := f.seed(t, 12)
		f.pack(t, testHooks{})
		f.exec(t, `ALTER TABLE context_call_archive ADD COLUMN zz_null TEXT`)
		f.drop(t, testHooks{})
		f.once(t, ids)
	})
	// The comparison takes as long as the reading: what has the name then has to
	// be the file that was read.
	for at := 1; at <= 3; at++ {
		t.Run(fmt.Sprintf("exchanged after step %d", at), func(t *testing.T) {
			f := newPackFixture(t)
			f.seed(t, 12)
			res := f.pack(t, testHooks{})
			var once bool
			f.stays(t, f.options(testHooks{dropped: func(n int, _ pgx.Tx) error {
				if n != at || once {
					return nil
				}
				once = true
				b := must(os.ReadFile(file(f, res)))
				b[len(b)/2] ^= 1
				return errors.Join(os.WriteFile(file(f, res)+".new", b, 0o600), os.Rename(file(f, res)+".new", file(f, res)))
			}}), "is damaged")
		})
	}
	t.Run("the copy is given up while it is compared", func(t *testing.T) {
		f := newPackFixture(t)
		f.seed(t, 12)
		f.pack(t, testHooks{})
		f.stays(t, f.options(testHooks{dropped: func(n int, _ pgx.Tx) error {
			if n == 3 {
				f.exec(t, `UPDATE context_call_archive_copies SET state = 'removed'`)
			}
			return nil
		}}), "not as it was a moment ago")
	})
	t.Run("the directory", func(t *testing.T) {
		f := newPackFixture(t)
		f.seed(t, 12)
		f.pack(t, testHooks{})
		o := f.options(testHooks{})
		o.Memory = -1
		f.stays(t, o, "less memory")
		o = f.options(testHooks{disk: func(d disk) disk { return brokenDisk{disk: d, fails: "open file", calls: new([]string)} }})
		f.stays(t, o, "no space left")
		f.exec(t, `WITH s AS (INSERT INTO context_call_archive_stores (id, place) VALUES (gen_random_uuid(), '/elsewhere') RETURNING id) UPDATE context_call_archive_copies SET store_id = s.id FROM s`)
		f.stays(t, f.options(testHooks{}), "is in another place (/elsewhere)")
	})
}

// TestDropAfterDeletions: rows that were deleted after the day was packed are
// missing in the table for a reason the orders give, whatever deletion it was,
// and the orders stay open: the file that is cold now still holds them.
func TestDropAfterDeletions(t *testing.T) {
	ctx, stamp := context.Background(), store.APIStamp(uuid.NewString(), "pk")
	purge := func(t *testing.T, f *packFixture, scope string) {
		t.Helper()
		q := store.PurgeQuery{Scope: scope, AllTenants: true, Stamp: stamp}
		dry, err := store.PurgeScope(ctx, f.pool, q)
		if err != nil {
			t.Fatal(err)
		}
		q.ConfirmBlocks = &dry.Counted.Blocks
		if _, err := store.PurgeScope(ctx, f.pool, q); err != nil {
			t.Fatal(err)
		}
	}
	for name, run := range map[string]func(t *testing.T, f *packFixture){
		"the blocks of a purge":        func(t *testing.T, f *packFixture) { purge(t, f, "pk-a") },
		"a purge of what has no block": func(t *testing.T, f *packFixture) { purge(t, f, "pk-b") },
		"a clear by name":              func(t *testing.T, f *packFixture) { f.clear(t, "pk-gone") },
		"a clear of a tenant": func(t *testing.T, f *packFixture) {
			if _, err := store.ClearCallArchive(ctx, f.pool, store.ArchiveClear{TenantID: f.b, Scopes: []string{"pk-b"}, Stamp: stamp}); err != nil {
				t.Fatal(err)
			}
		},
		"the delete of a tenant": func(t *testing.T, f *packFixture) {
			if err := store.PruneTenant(ctx, f.pool, f.a, stamp); err != nil {
				t.Fatal(err)
			}
		},
		"everything": func(t *testing.T, f *packFixture) {
			for _, s := range []string{"pk-a", "pk-b", "pk-gone"} {
				f.clear(t, s)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newPackFixture(t)
			ids := f.seed(t, 12)
			f.pack(t, testHooks{})
			run(t, f)
			left := len(f.dayIDs(t))
			res := f.drop(t, testHooks{})
			if left == 12 || res.Drop.ErasedRows != int64(12-left) || res.State != "cold" {
				t.Errorf("%d rows were left: %+v %+v", left, res, res.Drop)
			}
			f.once(t, ids)
			var open int
			if err := f.pool.QueryRow(ctx, `SELECT count(*) FROM context_call_archive_erasure_targets WHERE archive_id = $1::uuid AND applied_at IS NULL`, res.ID).Scan(&open); err != nil || open == 0 {
				t.Errorf("%d open orders name the file (%v)", open, err)
			}
		})
	}
	// What an order does not take: by the time, by the owner, by the block.
	at := packDay.Add(time.Hour)
	g := goneRow{at: at, callStart: at.Add(-time.Minute), scopes: []string{"x", "y"}, owners: []string{"t1", ""}, noBlocks: true}
	for _, c := range []struct {
		o    order
		want bool
	}{
		{order{"scopes", []string{"x"}, "", at}, true},
		{order{"scopes", []string{"x"}, "", at.Add(-time.Second)}, false},
		{order{"scopes", []string{"x"}, "t1", at}, true},
		{order{"scopes", []string{"x"}, "t2", at}, false},
		{order{"scopes", []string{"y"}, "t2", at}, true},
		{order{"scopes", []string{"z"}, "", at}, false},
		{order{"scopes_without_blocks", []string{"x"}, "", at.Add(-time.Second)}, true},
		{order{"scopes_without_blocks", []string{"x"}, "", at.Add(-time.Hour)}, false},
	} {
		if got := c.o.takes(g); got != c.want {
			t.Errorf("%+v takes %+v: %v", c.o, g, got)
		}
	}
	g.noBlocks = false
	if (order{"scopes_without_blocks", []string{"x"}, "", at}).takes(g) {
		t.Error("an order for rows without a block takes one that shows some")
	}
}

// TestDeletedWhileDropping: a deletion that commits after the file was read is
// found under the lock, and the day is dropped with its order; one that waits
// for the lock while the chunk goes deletes the rows that were put back.
func TestDeletedWhileDropping(t *testing.T) {
	t.Run("before the lock", func(t *testing.T) {
		for at := 1; at <= 3; at++ {
			f := newPackFixture(t)
			ids := f.seed(t, 30)
			f.pack(t, testHooks{})
			rounds := 0
			res := f.drop(t, testHooks{dropped: func(n int, _ pgx.Tx) error {
				if n == 1 {
					rounds++
				}
				if n == at && rounds == 1 {
					f.clear(t, "pk-a")
				}
				return nil
			}})
			if rounds != 2 || res.Drop.ErasedRows != 10 {
				t.Errorf("at %d: %d rounds, %+v", at, rounds, res.Drop)
			}
			f.once(t, ids)
		}
	})
	t.Run("one after the other", func(t *testing.T) {
		f := newPackFixture(t)
		ids := f.seed(t, 30)
		f.pack(t, testHooks{})
		round := 0
		res := f.drop(t, testHooks{dropped: func(n int, _ pgx.Tx) error {
			if n == 1 {
				if round++; round == 1 {
					f.clear(t, "pk-a")
				}
			}
			if n == 2 && round == 2 {
				f.clear(t, "pk-b")
			}
			return nil
		}})
		if round != 3 || res.Drop.ErasedRows != 20 {
			t.Errorf("%d rounds, %+v", round, res.Drop)
		}
		f.once(t, ids)
	})
	t.Run("behind the lock", func(t *testing.T) {
		f := newPackFixture(t)
		ids := f.seed(t, 30)
		f.pack(t, testHooks{})
		f.row(t, packDay.Add(time.Hour), 1000) // in pk-b
		other := f.row(t, packDay.Add(time.Hour), 1001)
		done := make(chan store.ArchiveCleared, 1)
		res := f.drop(t, testHooks{dropped: func(n int, _ pgx.Tx) error {
			if n == 5 {
				go func() { done <- f.clear(t, "pk-b") }()
				until(t, "the deletion waits", func() bool { return testdb.EraseLockWaiters(t, f.pool) == 1 })
			}
			return nil
		}})
		cleared := <-done
		if cleared.Rows != 1 || *cleared.ColdArchives != (store.ColdArchives{Matched: 1, Pending: 1}) || res.LateRows != 2 {
			t.Errorf("the deletion took %+v %+v of %+v", cleared, cleared.ColdArchives, res)
		}
		f.once(t, append(ids, other))
	})
	t.Run("without an end", func(t *testing.T) {
		f := newPackFixture(t)
		f.seed(t, 12)
		f.pack(t, testHooks{})
		rounds := 0
		o := f.options(testHooks{dropped: func(n int, _ pgx.Tx) error {
			if n == 3 {
				rounds++
				f.exec(t, `UPDATE context_call_archive SET pipeline = pipeline WHERE created_at = $1`, packDay)
			}
			return nil
		}})
		f.stays(t, o, "keep changing")
		if rounds != 2 {
			t.Errorf("gave up after %d rounds, want 2", rounds)
		}
	})
}

// TestInsertWhileDropping: an insert into the day that waits for the chunk while
// it is dropped is not lost.
func TestInsertWhileDropping(t *testing.T) {
	for _, late := range []int{0, 5} {
		f := newPackFixture(t)
		ids := f.seed(t, 30)
		f.pack(t, testHooks{})
		for i := range late {
			ids = append(ids, f.row(t, packDay.Add(time.Hour), i))
		}
		done := make(chan string, 1)
		f.drop(t, testHooks{dropped: func(n int, _ pgx.Tx) error {
			if n == 4 {
				go func() { done <- f.row(t, packDay.Add(2*time.Hour), 7) }()
				until(t, "the insert waits", func() (waits bool) {
					if err := f.pool.QueryRow(context.Background(), `SELECT EXISTS (SELECT 1 FROM pg_locks WHERE locktype = 'relation' AND NOT granted AND database = (SELECT oid FROM pg_database WHERE datname = current_database()))`).Scan(&waits); err != nil {
						t.Fatal(err)
					}
					return waits
				})
			}
			return nil
		}})
		f.once(t, append(ids, <-done))
	}
}

// chunkName is the table of the day.
func (f *packFixture) chunkName(t testing.TB) (name string) {
	t.Helper()
	if err := f.pool.QueryRow(context.Background(), `SELECT format('%I.%I', chunk_schema, chunk_name) FROM timescaledb_information.chunks WHERE hypertable_name = 'context_call_archive' AND range_start = $1`, packDay).Scan(&name); err != nil {
		t.Fatal(err)
	}
	return name
}

// TestDropStepsAside: behind a long reader of the day or a long deletion, Drop
// gives up within its wait, all its locks together, and says that it is worth
// asking again. An insert into the day comes through in its five seconds.
func TestDropStepsAside(t *testing.T) {
	ctx := context.Background()
	for name, hold := range map[string]func(f *packFixture, t *testing.T) string{
		"a reader of the day": func(f *packFixture, t *testing.T) string {
			return `LOCK TABLE ` + f.chunkName(t) + ` IN ACCESS SHARE MODE`
		},
		"a deletion": func(*packFixture, *testing.T) string {
			return `SELECT pg_advisory_xact_lock_shared(hashtext('ctx:archive-erase'), 0)`
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newPackFixture(t)
			f.seed(t, 12)
			f.pack(t, testHooks{})
			holder, err := f.pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = holder.Rollback(ctx) }()
			if _, err := holder.Exec(ctx, hold(f, t)); err != nil {
				t.Fatal(err)
			}
			var longest atomic.Int64
			stop, stopped := make(chan struct{}), make(chan int)
			go func() {
				n := 0
				defer func() { stopped <- n }()
				for ; ; n++ {
					select {
					case <-stop:
						return
					default:
					}
					began := time.Now()
					f.exec(t, `INSERT INTO context_call_archive (created_at, pipeline, scopes) VALUES ($1, 'pk', '{pk-late}')`, packDay.Add(time.Hour))
					longest.Store(max(longest.Load(), int64(time.Since(began))))
				}
			}()
			began := time.Now()
			_, err = Drop(ctx, f.options(testHooks{}), packDay)
			waited := time.Since(began)
			close(stop)
			inserts := <-stopped
			var no *Refusal
			if !errors.As(err, &no) || !no.Busy || !errors.Is(err, record.ErrBusy) || waited > 2*record.LockWait || inserts == 0 || time.Duration(longest.Load()) > dropWithin+time.Second/2 {
				t.Errorf("%v after %s, busy %v; %d inserts, the longest took %s", err, waited, no != nil && no.Busy, inserts, time.Duration(longest.Load()))
			}
			_ = holder.Rollback(ctx)
			if res := f.drop(t, testHooks{}); res.LateRows != int64(inserts) {
				t.Errorf("afterwards: %+v, want the %d late rows", res, inserts)
			}
		})
	}
	t.Run("a dump", func(t *testing.T) {
		f := newPackFixture(t)
		f.seed(t, 12)
		f.pack(t, testHooks{})
		dump, err := pgx.Connect(ctx, f.dsn+"&application_name=pg_dump")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = dump.Close(ctx) }()
		if no := f.stays(t, f.options(testHooks{}), "pg_dump"); !no.Busy {
			t.Error("a dump ends")
		}
	})
	t.Run("a dump that begins meanwhile", func(t *testing.T) {
		f := newPackFixture(t)
		f.seed(t, 12)
		f.pack(t, testHooks{})
		var dump *pgx.Conn
		f.stays(t, f.options(testHooks{dropped: func(n int, _ pgx.Tx) (err error) {
			if n == 3 {
				dump, err = pgx.Connect(ctx, f.dsn+"&application_name=pg_dump")
			}
			return err
		}}), "pg_dump")
		_ = dump.Close(ctx)
	})
}

// TestDropLockOrder: while Drop waits for the erase lock it holds neither the
// file's catalog row nor the chunk. The deletion it waits for asks for both.
func TestDropLockOrder(t *testing.T) {
	ctx := context.Background()
	f := newPackFixture(t)
	ids := f.seed(t, 12)
	f.pack(t, testHooks{})
	deletion, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = deletion.Rollback(ctx) }()
	for _, sql := range []string{`SELECT pg_advisory_xact_lock_shared(hashtext('ctx:archive-erase'), 0)`, `SET LOCAL lock_timeout = '500ms'`} {
		if _, err := deletion.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	done := make(chan error, 1)
	go func() {
		_, err := Drop(ctx, f.options(testHooks{}), packDay)
		done <- err
	}()
	until(t, "the drop waits", func() bool { return testdb.EraseLockWaiters(t, f.pool) == 1 })
	for _, sql := range []string{`SELECT 1 FROM context_call_archive_cold FOR KEY SHARE`, `LOCK TABLE ` + f.chunkName(t) + ` IN ROW EXCLUSIVE MODE`} {
		if _, err := deletion.Exec(ctx, sql); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	if err := deletion.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Error(err)
	}
	f.once(t, ids)
}

// TestDropTakesOneChunk: a drop that did not take exactly the chunk of the day is
// taken back.
func TestDropTakesOneChunk(t *testing.T) {
	f := newPackFixture(t)
	ids := f.seed(t, 12)
	f.pack(t, testHooks{})
	before := f.table(t)
	_, err := Drop(context.Background(), f.options(testHooks{dropped: func(n int, tx pgx.Tx) error {
		if n != 4 {
			return nil
		}
		_, err := tx.Exec(context.Background(), `SELECT drop_chunks('context_call_archive', newer_than => $1::timestamptz, older_than => $2::timestamptz)`, packDay, packDay.AddDate(0, 0, 1))
		return err
	}}), packDay)
	if err == nil || !strings.Contains(err.Error(), "not the chunk of the day") || f.table(t) != before {
		t.Errorf("%v; the table is as it was: %v", err, f.table(t) == before)
	}
	f.once(t, ids)
}

// TestDropThatTakesTooLong: what is done under the locks has an end, too.
func TestDropThatTakesTooLong(t *testing.T) {
	f := newPackFixture(t)
	f.seed(t, 12)
	f.pack(t, testHooks{})
	began := time.Now()
	f.stays(t, f.options(testHooks{dropped: func(n int, tx pgx.Tx) error {
		if n == 5 {
			time.Sleep(dropWithin)
		}
		return nil
	}}), "took longer")
	if took := time.Since(began); took > 2*dropWithin {
		t.Errorf("after %s", took)
	}
}

// TestDroppedAndTheAnswerLost: the server has committed and the connection is
// gone. The day is cold, and the run says so.
func TestDroppedAndTheAnswerLost(t *testing.T) {
	for name, late := range map[string]time.Duration{"in time": 0, "when its time is over": dropWithin} {
		t.Run(name, func(t *testing.T) { testDroppedAndTheAnswerLost(t, late) })
	}
}

func testDroppedAndTheAnswerLost(t *testing.T, late time.Duration) {
	f := newPackFixture(t)
	ids := f.seed(t, 12)
	f.pack(t, testHooks{})
	var armed atomic.Bool
	cfg, err := pgxpool.ParseConfig(f.dsn)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.DialFunc = func(ctx context.Context, network, addr string) (net.Conn, error) {
		c, err := (&net.Dialer{}).DialContext(ctx, network, addr)
		return &cutConn{Conn: c, armed: &armed}, err
	}
	pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	o := f.options(testHooks{dropped: func(n int, _ pgx.Tx) error {
		if n == 6 {
			time.Sleep(late)
			armed.Store(true)
		}
		return nil
	}})
	o.Pool = pool
	res, err := Drop(context.Background(), o, packDay)
	if err != nil || armed.Load() || res.State != "cold" || res.Drop == nil {
		t.Fatalf("%+v %v (armed: %v)", res, err, armed.Load())
	}
	f.once(t, ids)
}

// TestKilledWhileDropping: SIGKILL after each step of Drop. Every row can be
// read exactly once, and the next Drop ends the work.
func TestKilledWhileDropping(t *testing.T) {
	for step := 1; step <= 7; step++ {
		t.Run(fmt.Sprintf("step %d", step), func(t *testing.T) {
			f := newPackFixture(t)
			ids := f.seed(t, 60)
			f.pack(t, testHooks{})
			for i := range 5 {
				ids = append(ids, f.row(t, packDay.Add(time.Hour), i))
			}
			f.child(t, dropping+step).kill()
			until(t, "the dead run's lock is free", func() bool { return f.runLockFree(t) })
			until(t, "the dead run's transaction is over", func() (over bool) {
				if err := f.pool.QueryRow(context.Background(), `SELECT NOT EXISTS (SELECT 1 FROM pg_locks WHERE locktype = 'advisory' AND classid = hashtext('ctx:archive-erase')::oid AND database = (SELECT oid FROM pg_database WHERE datname = current_database()))`).Scan(&over); err != nil {
					t.Fatal(err)
				}
				return over
			})
			f.once(t, ids)
			if state := f.catalog(t)[0]; strings.Contains(state, "cold") != (step == 7) {
				t.Errorf("after step %d: %s", step, state)
			}
			if res := f.drop(t, testHooks{}); res.State != "cold" || res.LateRows != 5 || (res.Drop == nil) != (step == 7) {
				t.Errorf("the next run: %+v", res)
			}
			f.once(t, ids)
		})
	}
}

// TestDropOneAtATime: two instances are asked; one drops the day, the other is
// told to come back.
func TestDropOneAtATime(t *testing.T) {
	f := newPackFixture(t)
	ids := f.seed(t, 12)
	f.pack(t, testHooks{})
	var second error
	f.drop(t, testHooks{dropped: func(n int, _ pgx.Tx) error {
		if n == 2 {
			_, second = Drop(context.Background(), f.options(testHooks{}), packDay)
		}
		return nil
	}})
	if !errors.Is(second, record.ErrBusy) {
		t.Errorf("the second one: %v", second)
	}
	f.once(t, ids)
}

// What a stopped packing run left.

// TestDeletionsNameAStoppedAttempt: the file of a run that was killed after it
// had its final name is whole and readable. A deletion and the report say that
// it is there, and Tidy, which ctxd calls at its start, removes it.
func TestDeletionsNameAStoppedAttempt(t *testing.T) {
	ctx := context.Background()
	f := newPackFixture(t)
	f.seed(t, 12)
	f.child(t, 5).kill()
	until(t, "the dead run's lock is free", func() bool { return f.runLockFree(t) })
	if n := len(f.files(t)); n != 2 {
		t.Fatalf("%d files, want the dead run's two", n)
	}
	dry, err := store.PurgeScope(ctx, f.pool, store.PurgeQuery{Scope: "pk-a", AllTenants: true, Stamp: store.APIStamp(uuid.NewString(), "pk")})
	if err != nil {
		t.Fatal(err)
	}
	if want := (store.ColdArchives{Unpublished: 1}); *dry.ColdArchives != want || *f.clear(t, "pk-b").ColdArchives != want {
		t.Errorf("a purge would reach %+v, want %+v, and a clear too", dry.ColdArchives, want)
	}
	if dry, err = store.PurgeScope(ctx, f.pool, store.PurgeQuery{Scope: "pk-a", AllTenants: true, Filter: store.PurgeFilter{Category: "nothing"}, Stamp: store.APIStamp(uuid.NewString(), "pk")}); err != nil || *dry.ColdArchives != (store.ColdArchives{}) {
		t.Errorf("a purge that takes nothing: %+v %v", dry, err)
	}
	report, err := store.ReportCallArchive(ctx, f.pool, store.ArchiveQuestion{Scopes: []string{"pk-b"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Unpublished) != 1 || !strings.Contains(f.files(t)[0], report.Unpublished[0].Attempt) || !report.Unpublished[0].RangeStart.Equal(packDay) {
		t.Errorf("the report has %+v, the directory %q", report.Unpublished, f.files(t))
	}
	since := packDay.AddDate(0, 0, 1)
	if report, err = store.ReportCallArchive(ctx, f.pool, store.ArchiveQuestion{Scopes: []string{"pk-b"}, Since: &since}); err != nil || len(report.Unpublished) != 0 {
		t.Errorf("a question about other days: %+v %v", report, err)
	}

	if err := Tidy(ctx, f.options(testHooks{})); err != nil {
		t.Fatal(err)
	}
	f.nothingPacked(t)
	if got := *f.clear(t, "pk-b").ColdArchives; got != (store.ColdArchives{}) {
		t.Errorf("afterwards: %+v", got)
	}
}

// TestTidyKeepsWhatItCannotRemove: the files of an attempt that stopped in a
// place that is retired since are out of reach. Deletions go on counting them.
func TestTidyKeepsWhatItCannotRemove(t *testing.T) {
	f := newPackFixture(t)
	f.seed(t, 12)
	f.child(t, 5).kill()
	until(t, "the dead run's lock is free", func() bool { return f.runLockFree(t) })
	f.exec(t, `UPDATE context_call_archive_stores SET retired_at = now()`)
	old := f.dir
	f.dir = testtree.Scratch(t)
	if err := Tidy(context.Background(), f.options(testHooks{})); err != nil {
		t.Fatal(err)
	}
	if got := *f.clear(t, "pk-b").ColdArchives; got != (store.ColdArchives{Unpublished: 1}) {
		t.Errorf("%+v, and the files are still in %s", got, old)
	}
	// Another day is packed beside it.
	if res, err := Pack(context.Background(), f.options(testHooks{}), packDay.AddDate(0, 0, 1)); err != nil {
		t.Errorf("%+v %v", res, err)
	}
}

// TestTidyLeavesARun: a run in progress is not what Tidy is for, and without
// anything left it does not touch the directory.
func TestTidyLeavesARun(t *testing.T) {
	f := newPackFixture(t)
	f.seed(t, 12)
	if err := Tidy(context.Background(), f.options(testHooks{})); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(f.dir, markerName)); !os.IsNotExist(err) {
		t.Errorf("Tidy used the directory: %v", err)
	}
	res := f.pack(t, testHooks{after: func(n int, _ attempt) error {
		if n == 3 {
			return Tidy(context.Background(), f.options(testHooks{}))
		}
		return nil
	}})
	f.packed(t, res, nil)
}

// The janitor.

// TestJanitorDropsThroughTheFile: the archive's janitor takes a packed day out
// of the table for its age only by way of Drop: the file is read, and what is not in it
// stays. A day with a damaged file stays whole, a day nobody packed goes.
func TestJanitorDropsThroughTheFile(t *testing.T) {
	f := newPackFixture(t)
	ids := f.seed(t, 12) // and a row in each neighbour
	res := f.pack(t, testHooks{})
	late := f.row(t, packDay.Add(time.Hour), 1)
	f.exec(t, `INSERT INTO context_call_archive (created_at, pipeline, scopes) VALUES (now(), 'pk', '{pk-a}')`)
	days := int(time.Since(packDay)/(24*time.Hour)) - 2
	if days < 1 {
		t.Skip("the day is too young for a retention")
	}
	b := must(os.ReadFile(filepath.Join(f.dir, res.File)))
	if err := os.WriteFile(filepath.Join(f.dir, res.File), bytes.Repeat([]byte("x"), len(b)), 0o600); err != nil {
		t.Fatal(err)
	}
	janitor := func() record.Stats {
		t.Helper()
		rec := record.New(record.Options{Pool: f.pool, Policy: func() record.Policy { return record.Policy{RetentionDays: days} },
			DropPacked: func(ctx context.Context, day time.Time) error {
				_, err := Drop(ctx, f.options(testHooks{}), day)
				return err
			}})
		if err := rec.Janitor(context.Background()); err != nil {
			t.Fatal(err)
		}
		return rec.Stats()
	}
	if s := janitor(); s.DaysKept != 1 || s.ChunksDropped != 2 {
		t.Errorf("with a damaged file: %+v", s)
	}
	f.once(t, append(slices.Clone(ids), late))

	if err := os.WriteFile(filepath.Join(f.dir, res.File), b, 0o600); err != nil {
		t.Fatal(err)
	}
	f.exec(t, `UPDATE context_call_archive_copies SET state = 'present'`)
	if s := janitor(); s.DaysKept != 1 || s.ChunksDropped != 1 { // for the late row
		t.Errorf("with the file: %+v", s)
	}
	f.once(t, append(slices.Clone(ids), late))
	if s := janitor(); s.DaysKept != 1 || s.ChunksDropped != 0 {
		t.Errorf("the late row is in no file: %+v", s)
	}
	f.once(t, append(ids, late))
}

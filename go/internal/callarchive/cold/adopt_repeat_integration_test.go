//go:build integration

package cold

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/callarchive/arcfile"
	"github.com/GottZ/ctx/internal/callarchive/record"
	"github.com/GottZ/ctx/internal/store"
)

// The deletions of these tests, run up to asOf; nil: up to now, which the answer names.
var deletions = map[string]func(*packFixture, testing.TB, *time.Time) time.Time{
	"clear of a scope": func(f *packFixture, t testing.TB, asOf *time.Time) time.Time {
		return must(store.ClearCallArchive(context.Background(), f.pool, store.ArchiveClear{Scopes: []string{"pk-b"}, AsOf: asOf})).AsOf
	},
	"clear of a tenant": func(f *packFixture, t testing.TB, asOf *time.Time) time.Time {
		return must(store.ClearCallArchive(context.Background(), f.pool, store.ArchiveClear{TenantID: f.b, Scopes: []string{"pk-b"}, AsOf: asOf})).AsOf
	},
	"purge of a scope": func(f *packFixture, t testing.TB, asOf *time.Time) time.Time {
		q := store.PurgeQuery{Scope: "pk-b", AllTenants: true, AsOf: asOf}
		q.ConfirmBlocks = &must(store.PurgeScope(context.Background(), f.pool, q)).Counted.Blocks
		return must(store.PurgeScope(context.Background(), f.pool, q)).AsOf
	},
	"delete of a tenant": func(f *packFixture, t testing.TB, asOf *time.Time) time.Time {
		var given []store.PruneOption
		if asOf != nil {
			given = append(given, store.PruneAsOf(*asOf))
		}
		if err := store.PruneTenant(context.Background(), f.pool, f.b, store.APIStamp(uuid.NewString(), "pk"), given...); err != nil {
			t.Fatal(err)
		}
		at, _ := store.TenantDeletedAsOf(context.Background(), f.pool, f.b)
		return *at
	},
}

// calls writes n rows of pk-b on the day, of calls that begin now. Their created_at is of
// the day, so before every deletion of a test: only their ids, and what a row without
// blocks says of its call, tell that they came after one, as with a call that takes long.
func (f *packFixture) calls(t testing.TB, n int, blocks ...string) (ids []string) {
	t.Helper()
	for i := range n {
		id := f.row(t, packDay.Add(time.Duration(i+1)*time.Hour), 1)
		if len(blocks) > 0 {
			f.exec(t, `UPDATE context_call_archive SET block_ids = $2::uuid[] WHERE id = $1::uuid`, id, blocks)
		} else {
			f.exec(t, `UPDATE context_call_archive SET decode = jsonb_build_object('call_started_at', clock_timestamp()) WHERE id = $1::uuid`, id)
		}
		ids = append(ids, id)
	}
	return ids
}

// clock is the time of the database.
func (f *packFixture) clock(t testing.TB) time.Time {
	t.Helper()
	return must(collect[time.Time](f.pool.Query(context.Background(), `SELECT clock_timestamp()`)))[0]
}

// restored is f after everything but its directory was lost and dump was restored.
func (f *packFixture) restored(t *testing.T, dump string) *packFixture {
	t.Helper()
	g := *f
	g.dsn = restores["into a new database"](t, f, dump)
	g.pool = must(pgxpool.New(context.Background(), g.dsn))
	t.Cleanup(g.pool.Close)
	return &g
}

// report is what a dry run says of the file.
func (f *packFixture) report(t testing.TB, name string) (AdoptedFile, string) {
	t.Helper()
	res, err := f.adopt(t, AdoptRequest{DeletionsRepeated: true})
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(res.Files, func(a AdoptedFile) bool { return a.File == name })
	if i < 0 {
		t.Fatalf("nothing is said of %s: %+v", name, res)
	}
	return res.Files[i], res.Store
}

// taken takes the file by the runbook: adopt, then call-archive-apply.
func (f *packFixture) taken(t testing.TB, name, id string) {
	t.Helper()
	res, err := f.adopt(t, AdoptRequest{Apply: true, DeletionsRepeated: true, Store: id})
	if err != nil {
		t.Fatal(err)
	}
	if got := fate(t, res, name); got != "cold" {
		t.Fatalf("%q, want cold", got)
	}
	if _, err := Apply(context.Background(), f.options(testHooks{}), ApplyRequest{}); err != nil {
		t.Fatal(err)
	}
}

// TestARepeatedDeletionTakesWhatTheFirstTook: the way of the runbook after a restore
// (repeat each deletion, adopt, call-archive-apply) takes no row that came after the
// first deletion, neither from a file nor from the table.
func TestARepeatedDeletionTakesWhatTheFirstTook(t *testing.T) {
	for name, del := range deletions {
		for _, withRows := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, a dump with the rows: %v", name, withRows), func(t *testing.T) {
				f := newPackFixture(t)
				f.calls(t, 6)
				dump := f.dumpDatabase(t, withRows)
				at := del(f, t, nil)
				later := f.calls(t, 6)
				packed := f.pack(t, testHooks{})
				f.drop(t, testHooks{})
				f.once(t, later)

				g := f.restored(t, dump)
				if n := len(g.dayIDs(t)); withRows != (n == 6) {
					t.Fatalf("the dump brought %d rows", n)
				}
				since := g.calls(t, 2) // of the restored database
				if !withRows {
					del(g, t, nil)
					if got, _ := g.report(t, packed.File); got.RowsTaken != 6 || got.Orders == 0 || got.Orders != len(got.ByOrder) || got.ByOrder[0].Rows != 6 || !got.ByOrder[0].AsOf.After(at) {
						t.Fatalf("a deletion up to now: the dry run does not say that it takes all: %+v", got)
					}
					if name == "delete of a tenant" {
						return // there is none left to delete again
					}
					g.exec(t, `TRUNCATE context_call_archive_erasures CASCADE`) // as if the dump was restored again
					since = g.calls(t, 2)
				}
				if again := del(g, t, &at); !again.Equal(at) {
					t.Fatalf("up to %s, not %s", again, at)
				}
				if name != "delete of a tenant" { // of which nothing stays
					if got := g.dayIDs(t); !slices.Equal(slices.Sorted(slices.Values(got)), slices.Sorted(slices.Values(since))) {
						t.Fatalf("the table has %d rows of the day, want the %d that came after the restore", len(got), len(since))
					}
				}
				g.exec(t, noRows)
				got, id := g.report(t, packed.File)
				if got.RowsTaken != 0 || got.Orders != 0 || got.State != "cold" {
					t.Fatalf("%+v", got)
				}
				g.taken(t, packed.File, id)
				g.once(t, later)
			})
		}
	}
}

// TestADeletedTenantRunAgain is the case that the one above leaves out: a delete of a
// tenant, up to the time of the first, on a dump without the rows. The scope's name came
// back as nobody's, so the later rows look like the tenant's.
func TestADeletedTenantRunAgain(t *testing.T) {
	f := newPackFixture(t)
	f.calls(t, 6)
	dump := f.dumpDatabase(t, false)
	at := deletions["delete of a tenant"](f, t, nil)
	later := f.calls(t, 6)
	packed := f.pack(t, testHooks{})
	f.drop(t, testHooks{})
	g := f.restored(t, dump)
	deletions["delete of a tenant"](g, t, &at)
	got, id := g.report(t, packed.File)
	if got.RowsTaken != 0 {
		t.Fatalf("%+v", got)
	}
	g.taken(t, packed.File, id)
	g.once(t, later)
	var files, places int
	var who string
	if err := g.pool.QueryRow(context.Background(), `SELECT count(*) FILTER (WHERE new_value->'file'->>'file' = $1 AND new_value->'file'->>'state' = 'cold'), count(*) FILTER (WHERE new_value ? 'other_database'), min(metadata->>'uid')
	  FROM context_settings_audit WHERE entity_type = 'call_archive_adopt'`, packed.File).Scan(&files, &places, &who); err != nil || files != 1 || places != 1 || who != fmt.Sprint(os.Geteuid()) {
		t.Errorf("the history: %d files, %d places, by %q, %v", files, places, who, err)
	}
}

// TestAPurgeThatCannotBeRepeated: blocks that came after the dump and were purged, in a
// scope that the dump has and in one that it does not have. The report counts the rows,
// and a clear of the scope by its name, up to the time of the purge, takes them.
func TestAPurgeThatCannotBeRepeated(t *testing.T) {
	ctx := context.Background()
	for _, scope := range []string{"pk-b", "pk-later"} {
		t.Run(scope, func(t *testing.T) {
			f := newPackFixture(t)
			dump := f.dumpDatabase(t, false)
			if scope == "pk-later" {
				tn := must(store.CreateTenant(ctx, f.pool, scope, scope))
				if _, err := store.AssignTenantScope(ctx, f.pool, tn.ID, scope, nil); err != nil {
					t.Fatal(err)
				}
			}
			var block string
			if err := f.pool.QueryRow(ctx, `INSERT INTO context_blocks (category, title, content, scope) VALUES ('reference', 'later', 'x', $1) RETURNING id::text`, scope).Scan(&block); err != nil {
				t.Fatal(err)
			}
			gone := f.calls(t, 4, block)
			f.exec(t, `UPDATE context_call_archive SET scopes = ARRAY[$1] WHERE id = ANY($2::uuid[])`, scope, gone)
			packed := f.pack(t, testHooks{})
			f.drop(t, testHooks{})
			q := store.PurgeQuery{Scope: scope, AllTenants: true}
			q.ConfirmBlocks = &must(store.PurgeScope(ctx, f.pool, q)).Counted.Blocks
			at := must(store.PurgeScope(ctx, f.pool, q)).AsOf
			if n := f.openOrders(t); n == 0 {
				t.Fatal("the purge did not reach the file")
			}

			g := f.restored(t, dump)
			if again, err := store.PurgeScope(ctx, g.pool, store.PurgeQuery{Scope: scope, AllTenants: true, AsOf: &at}); err != nil || again.Counted.Blocks != 0 {
				t.Fatalf("%+v, %v", again, err)
			}
			got, _ := g.report(t, packed.File)
			if got.RowsTaken != 0 || got.UnknownBlocks != 4 {
				t.Fatalf("%+v", got)
			}
			must(store.ClearCallArchive(ctx, g.pool, store.ArchiveClear{Scopes: []string{scope}, AsOf: &at}))
			got, id := g.report(t, packed.File)
			if got.RowsTaken != 4 || got.UnknownBlocks != 0 {
				t.Fatalf("after the clear: %+v", got)
			}
			if _, err := g.adopt(t, AdoptRequest{Apply: true, DeletionsRepeated: true, Store: id}); err != nil {
				t.Fatal(err)
			}
			if _, err := Apply(ctx, g.options(testHooks{}), ApplyRequest{}); err != nil {
				t.Fatal(err)
			}
			g.once(t, nil)
		})
	}
}

// TestARepeatedDeletionThatIsAnother: the rows were in the table after the first
// deletion, so what takes them now is not what ran then.
func TestARepeatedDeletionThatIsAnother(t *testing.T) {
	f := newPackFixture(t)
	f.calls(t, 6)
	at := f.clock(t)
	packed := f.pack(t, testHooks{})
	f.drop(t, testHooks{})
	f.forget(t)
	f.exec(t, noRows)
	deletions["clear of a scope"](f, t, &at)
	if got, _ := f.report(t, packed.File); got.State != "" || !strings.Contains(got.Reason, "cannot be told") || got.RowsTaken != 0 {
		t.Fatalf("%+v", got)
	}
	deletions["clear of a scope"](f, t, nil) // they are to go
	if got, _ := f.report(t, packed.File); got.State != "cold" || got.RowsTaken != 6 {
		t.Fatalf("%+v", got)
	}
}

// TestARepeatedDeletionWithALateTime: run again up to a time that is after rows which the
// first one left, but before their day was packed. It takes those rows by its words, and
// they were in the table after that time. So the file stays out, whichever deletion it
// is, and no row goes that nobody deleted.
func TestARepeatedDeletionWithALateTime(t *testing.T) {
	for name, del := range deletions {
		t.Run(name, func(t *testing.T) {
			f := newPackFixture(t)
			f.calls(t, 6)
			dump := f.dumpDatabase(t, false)
			at := del(f, t, nil)
			later := f.calls(t, 6)
			time.Sleep(5 * time.Millisecond) // an id is of its millisecond
			late := f.clock(t)
			time.Sleep(5 * time.Millisecond)
			packed := f.pack(t, testHooks{})
			f.drop(t, testHooks{})

			g := f.restored(t, dump)
			del(g, t, &late)
			got, id := g.report(t, packed.File)
			if got.State != "" || got.RowsTaken != 0 || !strings.Contains(got.Reason, "takes 6 of its rows by its words") {
				t.Fatalf("up to %s, the first ran at %s: %+v", late, at, got)
			}
			res, err := g.adopt(t, AdoptRequest{Apply: true, DeletionsRepeated: true, Store: id})
			if err != nil {
				t.Fatal(err)
			}
			if got := fate(t, res, packed.File); !strings.Contains(got, "cannot be told") || len(g.states(t)) != 0 {
				t.Fatalf("%q, the catalog: %q", got, g.states(t))
			}
			if _, err := Apply(context.Background(), g.options(testHooks{}), ApplyRequest{}); err != nil {
				t.Fatal(err)
			}
			if lines, _ := g.lines(t, packed.File); len(lines) != len(later) {
				t.Fatalf("the file has %d rows, want %d", len(lines), len(later))
			}
		})
	}
}

// What a purge of pk-b waits for: a drop, while it counts and has taken its time (as_of)
// already; and a row on its way to the table, when it has counted, before its pass over the
// archive.
const (
	whileItCounts = record.EraseLockSQL
	beforeItsPass = `SELECT pg_advisory_xact_lock_shared(hashtext('ctx:archive-scope'), hashtext('pk-b'))`
)

// halfAPurge begins a purge of pk-b, which has no block, and returns when it waits for the
// lock at. end lets it go on, and returns when it is done.
func (f *packFixture) halfAPurge(t *testing.T, at string) (end func()) {
	t.Helper()
	ctx := context.Background()
	tx := must(f.pool.Begin(ctx))
	t.Cleanup(func() { _ = tx.Rollback(ctx) })
	if _, err := tx.Exec(ctx, at); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		none := int64(0)
		_, err := store.PurgeScope(ctx, f.pool, store.PurgeQuery{Scope: "pk-b", AllTenants: true, ConfirmBlocks: &none})
		done <- err
	}()
	for waits := false; !waits; {
		if len(done) > 0 {
			t.Fatalf("the purge did not wait: %v", <-done)
		}
		if err := f.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_locks WHERE locktype = 'advisory' AND NOT granted)`).Scan(&waits); err != nil {
			t.Fatal(err)
		}
	}
	time.Sleep(5 * time.Millisecond) // an id is of its millisecond
	return func() {
		t.Helper()
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
}

// behind is a tracer that calls fn when the answer of the first statement with sql has come,
// before whoever asked has it.
type behind struct {
	sql  string
	fn   func()
	once sync.Once
}

type behindIt struct{}

func (b *behind) TraceQueryStart(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
	return context.WithValue(ctx, behindIt{}, strings.Contains(d.SQL, b.sql))
}

func (b *behind) TraceQueryEnd(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryEndData) {
	if it, _ := ctx.Value(behindIt{}).(bool); it {
		b.once.Do(b.fn)
	}
}

// purgeBehindItsTime is halfAPurge, but the purge stops when it has read its time (as_of),
// before its next statement.
func (f *packFixture) purgeBehindItsTime(t *testing.T) (end func()) {
	t.Helper()
	ctx := context.Background()
	stops, goOn := make(chan struct{}), make(chan struct{})
	cfg := f.pool.Config()
	cfg.ConnConfig.Tracer = &behind{sql: `SELECT coalesce($1::timestamptz, now())`, fn: func() { close(stops); <-goOn }}
	pool := must(pgxpool.NewWithConfig(ctx, cfg))
	t.Cleanup(pool.Close)
	release := sync.OnceFunc(func() { close(goOn) })
	t.Cleanup(release)
	done := make(chan error, 1)
	go func() {
		none := int64(0)
		_, err := store.PurgeScope(ctx, pool, store.PurgeQuery{Scope: "pk-b", AllTenants: true, ConfirmBlocks: &none})
		done <- err
	}()
	select {
	case <-stops:
	case err := <-done:
		t.Fatalf("the purge did not stop behind its time: %v", err)
	}
	time.Sleep(5 * time.Millisecond) // an id is of its millisecond
	return func() {
		t.Helper()
		time.Sleep(5 * time.Millisecond)
		release()
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
}

// TestAPurgeThatRanWhileTheDayWasPacked: an ordinary purge of a whole scope counts, and
// its order comes at its end, after a day was packed and published. The order names the
// time of the count, which is before the file was begun, and it names the file. adopt goes
// by it: the file is not one that is in doubt, whether the table has the other rows of the
// day or, as after a dump without them, none.
func TestAPurgeThatRanWhileTheDayWasPacked(t *testing.T) {
	f := newPackFixture(t)
	f.calls(t, 6)
	other := f.calls(t, 1)[0]
	f.exec(t, `UPDATE context_call_archive SET scopes = '{pk-a}' WHERE id = $1::uuid`, other)

	end := f.halfAPurge(t, beforeItsPass)
	packed := f.pack(t, testHooks{})
	end()
	if packed.Rows != 7 || f.openOrders(t) != 1 {
		t.Fatalf("%d rows packed, %d orders wait", packed.Rows, f.openOrders(t))
	}

	if res, err := f.adopt(t, AdoptRequest{}); err != nil || res.Known != 1 || len(res.Files) != 0 {
		t.Fatalf("beside the table: %+v, %v", res, err)
	}
	f.exec(t, noRows)
	if got, _ := f.report(t, packed.File); got.State != "cold" || got.RowsTaken != 6 {
		t.Fatalf("without the rows of the table: %+v", got)
	}
	f.taken(t, packed.File, "")
	f.once(t, []string{other})
}

// TestAClearThatBeganBeforeTheFile: a clear of many batches is given its order in the first
// one, and one of the later ones deletes the rows of a day that was packed meanwhile, and
// names the file. The test has one batch, and gives its order the times of before.
func TestAClearThatBeganBeforeTheFile(t *testing.T) {
	f := newPackFixture(t)
	f.calls(t, 6)
	time.Sleep(5 * time.Millisecond)
	began := f.clock(t)
	time.Sleep(5 * time.Millisecond)
	packed := f.pack(t, testHooks{})
	deletions["clear of a scope"](f, t, nil)
	f.exec(t, `UPDATE context_call_archive_erasures SET created_at = $1, as_of = $1`, began)
	if got, _ := f.report(t, packed.File); got.State != "cold" || got.RowsTaken != 6 {
		t.Fatalf("%+v", got)
	}
}

// TestAdoptBesideWhatIsLeftOfALaterFile: a later generation of which only another name
// is there keeps the lower one out, whether the catalog knows that one or not.
func TestAdoptBesideWhatIsLeftOfALaterFile(t *testing.T) {
	word := AdoptRequest{Apply: true, DeletionsRepeated: true}
	base := func(g int) string { return fmt.Sprintf("2026-12-10.p1.g%d.%s", g, newID()) }
	file := func(name string) func(testing.TB, string) string {
		return func(t testing.TB, dir string) string {
			if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o600); err != nil {
				t.Fatal(err)
			}
			return name
		}
	}
	for name, make := range map[string]func(testing.TB, string) string{
		"its index":           file(base(2) + arcfile.IndexSuffix),
		"a copy":              file(base(2) + arcfile.Suffix + ".bak"),
		"half a file":         file(base(3) + arcfile.Suffix + ".tmp"),
		"another of the same": file(base(1) + arcfile.Suffix + ".bak"),
		"a directory": func(t testing.TB, dir string) string {
			name := base(2) + arcfile.Suffix
			if err := os.Mkdir(filepath.Join(dir, name), 0o700); err != nil {
				t.Fatal(err)
			}
			return name
		},
		"a link": func(t testing.TB, dir string) string {
			name := base(2) + arcfile.Suffix
			if err := os.Symlink("nowhere", filepath.Join(dir, name)); err != nil {
				t.Fatal(err)
			}
			return name
		},
	} {
		for _, known := range []bool{false, true} {
			if known && name == "another of the same" {
				continue // the catalog says which of the two counted
			}
			t.Run(fmt.Sprintf("%s, the catalog knows the first: %v", name, known), func(t *testing.T) {
				f := newPackFixture(t)
				rows := f.calls(t, 3)
				packed := f.pack(t, testHooks{})
				if !known {
					f.forget(t)
				}
				f.exec(t, noRows) // as after a dump without the rows
				left := make(t, f.dir)
				res, err := f.adopt(t, word)
				if err != nil {
					t.Fatal(err)
				}
				if got := fate(t, res, packed.File); !strings.Contains(got, left+" is left of generation") {
					t.Fatalf("%q", got)
				}
				fate(t, res, left)
				if known != slices.Equal(f.states(t), []string{"2026-12-10 p1 g1 packed"}) {
					t.Fatalf("the catalog: %q", f.states(t))
				}
				if err := os.Remove(filepath.Join(f.dir, left)); err != nil {
					t.Fatal(err)
				}
				if res, err = f.adopt(t, word); err != nil || fate(t, res, packed.File) != "cold" {
					t.Fatalf("%+v, %v", res, err)
				}
				f.once(t, rows)
			})
		}
	}
}

// TestAdoptWaitsForADeletion: a deletion that is not committed yet has its rows still in
// the table for everybody else. adopt waits for it, and what it had compared does not
// hold any more; when it takes too long, the file stays out.
func TestAdoptWaitsForADeletion(t *testing.T) {
	ctx := context.Background()
	// An order for a time before the file was begun, of rows that the table does not have.
	const doubt = `INSERT INTO context_call_archive_erasures (deletion_id, reason, covers, scopes, as_of) VALUES (uuidv7(), 'clear', 'scopes', '{pk-b}', now() - interval '1 minute')`
	for name, tc := range map[string]struct {
		commit bool
		gone   bool // the table has none of the rows
		does   string
		want   string
	}{
		"it commits":                   {commit: true, does: noRows, want: "changed while"},
		"it commits, and brings doubt": {commit: true, gone: true, does: doubt, want: "changed while"},
		"it takes long":                {does: noRows, want: "a deletion of archive rows is running"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newPackFixture(t)
			f.calls(t, 3)
			f.exec(t, `UPDATE context_call_archive SET id = uuidv7('-1 hour')`)
			packed := f.pack(t, testHooks{})
			f.forget(t)
			if tc.gone {
				f.exec(t, noRows)
			}
			tx := must(f.pool.Begin(ctx))
			defer func() { _ = tx.Rollback(ctx) }()
			for _, sql := range []string{`SELECT pg_advisory_xact_lock_shared(hashtext('ctx:archive-erase'), 0)`, tc.does} {
				if _, err := tx.Exec(ctx, sql); err != nil {
					t.Fatal(err)
				}
			}
			type answer struct {
				res *Adopted
				err error
			}
			done := make(chan answer, 1)
			go func() {
				res, err := Adopt(ctx, f.options(testHooks{}), AdoptRequest{Apply: true, DeletionsRepeated: true})
				done <- answer{res, err}
			}()
			for waits := false; tc.commit && !waits; {
				if len(done) > 0 {
					t.Fatalf("adopt did not wait: %+v", <-done)
				}
				if err := f.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_locks WHERE locktype = 'advisory' AND NOT granted)`).Scan(&waits); err != nil {
					t.Fatal(err)
				}
			}
			if tc.commit {
				if err := tx.Commit(ctx); err != nil {
					t.Fatal(err)
				}
			}
			got := <-done
			if got.err != nil {
				t.Fatal(got.err)
			}
			if s := fate(t, got.res, packed.File); !strings.Contains(s, tc.want) || len(f.states(t)) != 0 {
				t.Fatalf("%q, the catalog: %q", s, f.states(t))
			}
		})
	}
}

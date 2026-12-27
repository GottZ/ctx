//go:build integration

package cold

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/callarchive/arcfile"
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
		var given []time.Time
		if asOf != nil {
			given = append(given, *asOf)
		}
		if err := store.PruneTenant(context.Background(), f.pool, f.b, store.APIStamp(uuid.NewString(), "pk"), given...); err != nil {
			t.Fatal(err)
		}
		return *store.TenantDeletedAsOf(context.Background(), f.pool, f.b)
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
	ctx := context.Background()
	f := newPackFixture(t)
	f.calls(t, 6)
	at := must(collect[time.Time](f.pool.Query(ctx, `SELECT clock_timestamp()`)))[0]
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
	for name, tc := range map[string]struct {
		commit bool
		want   string
	}{"it commits": {true, "changed while"}, "it takes long": {false, "a deletion of archive rows is running"}} {
		t.Run(name, func(t *testing.T) {
			f := newPackFixture(t)
			f.calls(t, 3)
			packed := f.pack(t, testHooks{})
			f.forget(t)
			tx := must(f.pool.Begin(ctx))
			defer func() { _ = tx.Rollback(ctx) }()
			for _, sql := range []string{`SELECT pg_advisory_xact_lock_shared(hashtext('ctx:archive-erase'), 0)`, noRows} {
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
				res, err := Adopt(ctx, f.options(testHooks{}), AdoptRequest{Apply: true})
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

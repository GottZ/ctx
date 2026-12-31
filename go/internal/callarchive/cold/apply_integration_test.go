//go:build integration

// Applying erasure orders to files (#698, step 4): a rewrite takes out of a file
// what an order names, and nothing else; at any moment the catalog has exactly one
// valid generation; and an order counts as applied only when the file that is
// valid holds none of its rows.
package cold

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/GottZ/ctx/internal/callarchive/arcfile"
	"github.com/GottZ/ctx/internal/callarchive/record"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// apply applies the open orders of every file and fails when one is refused.
func (f *packFixture) apply(t testing.TB, h testHooks) *Applied {
	t.Helper()
	res, err := Apply(context.Background(), f.options(h), ApplyRequest{})
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range res.Files {
		if a.Refused != "" {
			t.Fatalf("refused: %+v", a)
		}
	}
	return res
}

// one is apply for a single file.
func (f *packFixture) one(t testing.TB, h testHooks) AppliedFile {
	t.Helper()
	res := f.apply(t, h)
	if len(res.Files) != 1 {
		t.Fatalf("%d files, want one: %+v", len(res.Files), res.Files)
	}
	return res.Files[0]
}

// current is the name of the file that the catalog has as the day's valid one,
// and fails unless it is there, whole and what the catalog says, and unless the
// directory holds nothing else but its index and others.
func (f *packFixture) current(t testing.TB, others ...string) (name string, lines map[string]string) {
	t.Helper()
	var n int
	var sum, sizes string
	if err := f.pool.QueryRow(context.Background(), `SELECT count(*), min(p.file_name), min(encode(c.file_sha256, 'hex')), min(c.rows || ' ' || c.file_bytes || ' ' || p.file_bytes || ' ' || cardinality(c.block_ids) || ' ' || (c.file_sha256 = p.file_sha256))
	  FROM context_call_archive_cold c JOIN context_call_archive_copies p ON p.archive_id = c.id AND p.generation = c.generation AND p.state = 'present' WHERE c.state IN ('packed', 'cold')`).Scan(&n, &name, &sum, &sizes); err != nil || n != 1 {
		t.Fatalf("%d valid generations (%v): %q", n, err, f.catalog(t))
	}
	lines, idx := f.lines(t, name)
	if want := fmt.Sprintf("%d %d %d %d true", idx.Rows, idx.File.Bytes, idx.File.Bytes, len(idx.BlockIDs)); sum != idx.File.SHA256 || sizes != want {
		t.Errorf("the catalog has %s %s, the file is %s %s", sum, sizes, idx.File.SHA256, want)
	}
	names := append(slices.Clone(others), name, indexName(name))
	slices.Sort(names)
	if got := f.files(t); !slices.Equal(got, names) {
		t.Errorf("files %q, want %q", got, names)
	}
	return name, lines
}

// lines are the row lines of a file, by id.
func (f *packFixture) lines(t testing.TB, name string) (map[string]string, *arcfile.Index) {
	t.Helper()
	file, err := os.Open(filepath.Join(f.dir, name))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = file.Close() }()
	lines := map[string]string{}
	idx, err := arcfile.Read(file, arcfile.ReaderOptions{}, func(r *arcfile.Row) error { lines[r.ID()] = string(r.Line()); return nil })
	if err != nil {
		t.Fatal(err)
	}
	return lines, idx
}

// openOrders is the number of orders that wait for a file.
func (f *packFixture) openOrders(t testing.TB) (n int) {
	t.Helper()
	if err := f.pool.QueryRow(context.Background(), `SELECT count(*) FROM context_call_archive_erasure_targets WHERE applied_at IS NULL`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func (f *packFixture) purge(t testing.TB, scope string) {
	t.Helper()
	q := store.PurgeQuery{Scope: scope, AllTenants: true, Stamp: store.APIStamp(uuid.NewString(), "pk")}
	dry, err := store.PurgeScope(context.Background(), f.pool, q)
	if err != nil {
		t.Fatal(err)
	}
	q.ConfirmBlocks = &dry.Counted.Blocks
	if _, err := store.PurgeScope(context.Background(), f.pool, q); err != nil {
		t.Fatal(err)
	}
}

// mixed adds rows to the day that name several scopes and blocks, one with an
// empty list of blocks, and two without blocks whose calls began before and after
// the present.
func (f *packFixture) mixed(t testing.TB) {
	t.Helper()
	var blockB string
	if err := f.pool.QueryRow(context.Background(), `INSERT INTO context_blocks (category, title, content, scope) VALUES ('learnings', 'pk block b', 'pk', 'pk-b') RETURNING id::text`).Scan(&blockB); err != nil {
		t.Fatal(err)
	}
	for i, r := range []struct {
		scopes, blocks []string
		decode         string
	}{
		{[]string{"pk-a", "pk-b"}, []string{f.blockA, blockB}, `{}`},
		{[]string{"pk-b", "pk-a"}, nil, `{}`},
		{[]string{"pk-b"}, []string{f.blockA}, `{}`},
		{[]string{"pk-gone", "pk-b"}, []string{blockB}, `{}`},
		{[]string{"pk-b"}, []string{}, `{}`},
		{[]string{"pk-other"}, []string{blockB, f.blockA}, `{}`},
		{[]string{"pk-b"}, nil, `{"call_started_at": "2026-12-10T01:02:03.000004+00:00"}`},
		{[]string{"pk-b"}, nil, `{"call_started_at": "2999-01-01T00:00:00+00:00"}`},
		{[]string{"pk-other"}, nil, `{}`},
	} {
		f.exec(t, `INSERT INTO context_call_archive (created_at, pipeline, scopes, block_ids, decode, request_z) VALUES ($1, 'pk', $2, $3::uuid[], $4::jsonb, $5)`,
			packDay.Add(time.Duration(i)*time.Hour+time.Minute), r.scopes, r.blocks, r.decode, f.enc.EncodeAll(fmt.Appendf(nil, "mixed %d", i), nil))
	}
}

// TestApplyTakesWhatTheTableLost: the same rows stand in the table and in the
// file. A deletion takes some in the table; applied to the file, its orders
// leave exactly the rows that the table has left, each line as it was. Once for
// a file whose day is in the table still, which is dropped afterwards, and once
// for one that is cold.
func TestApplyTakesWhatTheTableLost(t *testing.T) {
	ctx, stamp := context.Background(), store.APIStamp(uuid.NewString(), "pk")
	for name, run := range map[string]func(t *testing.T, f *packFixture){
		"a purge of a scope with blocks": func(t *testing.T, f *packFixture) { f.purge(t, "pk-a") },
		"a purge of another":             func(t *testing.T, f *packFixture) { f.purge(t, "pk-b") },
		"a purge with a filter": func(t *testing.T, f *packFixture) {
			q := store.PurgeQuery{Scope: "pk-b", Filter: store.PurgeFilter{Category: "learnings"}, AllTenants: true, Stamp: stamp}
			dry, err := store.PurgeScope(ctx, f.pool, q)
			if err != nil {
				t.Fatal(err)
			}
			q.ConfirmBlocks = &dry.Counted.Blocks
			if _, err := store.PurgeScope(ctx, f.pool, q); err != nil {
				t.Fatal(err)
			}
		},
		"a clear by name": func(t *testing.T, f *packFixture) { f.clear(t, "pk-gone") },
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
		"several": func(t *testing.T, f *packFixture) { f.purge(t, "pk-a"); f.clear(t, "pk-gone"); f.purge(t, "pk-b") },
	} {
		for _, state := range []string{"packed", "cold"} {
			t.Run(name+", "+state, func(t *testing.T) {
				f := newPackFixture(t)
				f.seed(t, 40)
				f.mixed(t)
				packed := f.pack(t, testHooks{})
				if state == "cold" {
					// The day leaves the table and comes back beside its file.
					f.exec(t, `CREATE TABLE twin AS SELECT * FROM context_call_archive WHERE created_at >= $1 AND created_at < $2`, packDay, packDay.AddDate(0, 0, 1))
					f.drop(t, testHooks{})
					f.exec(t, `INSERT INTO context_call_archive SELECT * FROM twin`)
				}
				before, _ := f.lines(t, packed.File)
				run(t, f)
				left := f.dayIDs(t)
				if len(left) == len(before) || len(left) == 0 {
					t.Fatalf("%d of %d rows are left in the table: no case", len(left), len(before))
				}
				orders := f.openOrders(t)
				res := f.one(t, testHooks{})
				if res.RowsBefore != int64(len(before)) || res.RowsRemoved != int64(len(before)-len(left)) || res.OrdersApplied != int64(orders) || res.OrdersOpen != 0 || res.Generation != 2 || res.State != state ||
					res.Replaced == nil || res.Replaced.File != packed.File || res.Replaced.SHA256 != packed.SHA256 || !res.Replaced.Removed {
					t.Errorf("%+v", res)
				}
				name, after := f.current(t)
				if name != res.File || !strings.HasPrefix(name, "2026-12-10.p1.g2.") {
					t.Errorf("file %s, answer %s", name, res.File)
				}
				for _, id := range left {
					if after[id] != before[id] {
						t.Errorf("row %s has another line: %.200q, was %.200q", id, after[id], before[id])
					}
				}
				if got := slices.Sorted(maps.Keys(after)); !slices.Equal(got, left) {
					t.Errorf("%d rows are left in the file, %d in the table", len(got), len(left))
				}
				if n := f.openOrders(t); n != 0 {
					t.Errorf("%d open orders", n)
				}
				var removed, applied int64
				if err := f.pool.QueryRow(ctx, `SELECT sum(rows_removed), min(applied_generation) FROM context_call_archive_erasure_targets`).Scan(&removed, &applied); err != nil || removed < res.RowsRemoved || applied != 2 {
					t.Errorf("the orders say %d rows, from generation %d on (%v)", removed, applied, err)
				}
				if got, want := f.catalog(t), "copy "+packed.File+" removed"; !slices.Contains(got, want) {
					t.Errorf("catalog %q, want %q", got, want)
				}
				if state == "packed" {
					if res := f.drop(t, testHooks{}); res.State != "cold" || res.Generation != 2 || res.Drop.ErasedRows != 0 {
						t.Errorf("the drop afterwards: %+v %+v", res, res.Drop)
					}
					f.once(t, left)
				}
				if again := f.apply(t, testHooks{}); len(again.Files) != 0 {
					t.Errorf("applied twice: %+v", again.Files)
				}
			})
		}
	}
}

// TestApplyLeavesWhatNoOrderNames: in the table a purge also takes rows that show
// a block which is gone. No order says so, and a file keeps them.
func TestApplyLeavesWhatNoOrderNames(t *testing.T) {
	f := newPackFixture(t)
	f.seed(t, 12)
	f.exec(t, `INSERT INTO context_call_archive (created_at, pipeline, scopes, block_ids) VALUES ($1, 'pk', '{pk-a}', ARRAY[gen_random_uuid()])`, packDay.Add(time.Hour))
	f.pack(t, testHooks{})
	f.purge(t, "pk-a")
	var id string
	for _, l := range f.dayIDs(t) {
		id += l
	}
	res := f.one(t, testHooks{})
	if _, after := f.current(t); res.RowsRemoved != 4 || len(after) != 9 || len(f.dayIDs(t)) != 8 {
		t.Errorf("%d rows went, %d are left in the file and %d in the table (%s), want 4, 9 and 8", res.RowsRemoved, len(after), len(f.dayIDs(t)), id)
	}
}

// TestLateRowsOutliveTheFile (M1 of the review of #917): a row that came after its
// day was packed is in no file and stays past the retention, also when an order
// has taken every row of that file. It goes when the operator gives the file up.
func TestLateRowsOutliveTheFile(t *testing.T) {
	ctx := context.Background()
	for _, state := range []string{"packed", "cold"} {
		t.Run(state, func(t *testing.T) {
			f := newPackFixture(t)
			for i := range 6 {
				f.row(t, packDay.Add(time.Duration(i)*time.Hour), 2) // pk-gone
			}
			f.pack(t, testHooks{})
			late := []string{f.row(t, packDay.Add(20*time.Hour), 1)} // pk-b
			if state == "cold" {
				f.drop(t, testHooks{})
			}
			f.clear(t, "pk-gone")
			if res := f.one(t, testHooks{}); res.State != "empty" {
				t.Fatalf("%+v", res)
			}
			janitor := func() {
				t.Helper()
				rec := record.New(record.Options{Pool: f.pool, Policy: func() record.Policy {
					return record.Policy{Record: true, RetentionDays: int(time.Since(packDay)/(24*time.Hour)) - 2, MaxBytes: 1 << 40}
				}, DropPacked: func(ctx context.Context, d time.Time) error {
					_, err := Drop(ctx, f.options(testHooks{}), d)
					return err
				}})
				if err := rec.Janitor(ctx); err != nil {
					t.Error(err)
				}
			}
			janitor()
			if got := f.dayIDs(t); !slices.Equal(got, late) {
				t.Errorf("the day has the rows %q, want the late one, %q", got, late)
			}
			f.exec(t, `UPDATE context_call_archive_cold SET state = 'expired' WHERE part = 1`)
			janitor()
			if got := f.dayIDs(t); len(got) != 0 {
				t.Errorf("the day was given up and has the rows %q", got)
			}
		})
	}
}

// TestTheOldFileVanishes (L3 of the review of #917): somebody takes the old file
// away, or cuts it, while the new one is finished, and the run ends without its
// COMMIT. The new one is all there is of the rows then, and stays. So it does when
// the catalog had the old one as offline from before the run, which read it all the
// same (L1 of the second review): nobody has said since that it was put away.
func TestTheOldFileVanishes(t *testing.T) {
	for _, c := range []struct {
		step    int
		spoil   func(old string) error
		offline bool
	}{{4, os.Remove, false}, {6, os.Remove, false}, {6, func(old string) error { return os.Truncate(old, 100) }, false}, {4, os.Remove, true}, {6, os.Remove, true}} {
		step := c.step
		f := newPackFixture(t)
		f.seed(t, 12)
		packed := f.pack(t, testHooks{})
		f.drop(t, testHooks{})
		f.clear(t, "pk-b")
		if c.offline {
			if _, err := store.SetArchiveFilesOffline(context.Background(), f.pool, packed.ID, nil, "tape 3"); err != nil {
				t.Fatal(err)
			}
		}
		old := filepath.Join(f.dir, packed.File)
		data := must(os.ReadFile(old))
		if _, err := Apply(context.Background(), f.options(testHooks{applied: func(n int, _ pgx.Tx) error {
			if n != step {
				return nil
			}
			return errors.Join(c.spoil(old), errDisk)
		}}), ApplyRequest{}); err == nil {
			t.Fatal("the run did not end")
		}
		if _, err := Tidy(context.Background(), f.options(testHooks{})); err == nil || !strings.Contains(err.Error(), packed.File) {
			t.Errorf("tidy: %v", err)
		}
		found := false
		for _, name := range f.files(t) {
			if strings.HasSuffix(name, arcfile.Suffix) && name != packed.File {
				found = true
				if lines, _ := f.lines(t, name); len(lines) != 8 {
					t.Errorf("%s has %d rows, want 8", name, len(lines))
				}
			}
		}
		if !found {
			t.Fatalf("stopped at step %d: no file is left: %q", step, f.files(t))
		}
		// The old one comes back: the orders are applied to it as ever.
		if err := os.WriteFile(old, data, 0o600); err != nil {
			t.Fatal(err)
		}
		if res := f.one(t, testHooks{}); res.RowsRemoved != 4 || res.Generation != 2 {
			t.Errorf("%+v", res)
		}
		f.current(t)
	}
}

// TestARefusedFileHoldsUpNoOther: the old file of one day goes away while it is
// written anew, and the run refuses that day. The next day is done all the same. An
// operator who has put the file away and said so has it, and nothing is left behind;
// otherwise the new file stays.
func TestARefusedFileHoldsUpNoOther(t *testing.T) {
	ctx := context.Background()
	next := packDay.AddDate(0, 0, 1)
	for _, offline := range []bool{true, false} {
		f := newPackFixture(t)
		f.seed(t, 12)
		f.row(t, next.Add(time.Hour), 1) // pk-b, beside one of pk-a
		first := f.pack(t, testHooks{})
		second, err := Pack(ctx, f.options(testHooks{}), next)
		if err != nil {
			t.Fatal(err)
		}
		f.clear(t, "pk-b")
		away := false
		res, err := Apply(ctx, f.options(testHooks{applied: func(n int, _ pgx.Tx) error {
			if n != 6 || away {
				return nil
			}
			away = true
			if offline {
				if _, err := store.SetArchiveFilesOffline(ctx, f.pool, first.ID, nil, "tape 3"); err != nil {
					return err
				}
			}
			if err := os.Remove(filepath.Join(f.dir, first.File)); err != nil || offline {
				return err // the transaction finds the catalog changed
			}
			return refuse("not now")
		}}), ApplyRequest{})
		if err != nil {
			t.Fatalf("offline %v: %v", offline, err)
		}
		if len(res.Files) != 2 || res.Files[0].Refused == "" || res.Files[0].OrdersOpen != 1 || res.Files[1].Refused != "" || res.Files[1].RowsRemoved != 1 {
			t.Errorf("offline %v: %+v", offline, res.Files)
		}
		names := f.files(t)
		if slices.Contains(names, second.File) || !slices.Contains(names, res.Files[1].File) {
			t.Errorf("offline %v: %q", offline, names)
		}
		// Of the first day the index of the old file, and the new one if it stays.
		if kept := slices.ContainsFunc(names, func(n string) bool {
			return strings.HasPrefix(n, "2026-12-10.p1.g2.") && strings.HasSuffix(n, arcfile.Suffix)
		}); kept == offline {
			t.Errorf("offline %v: the new file is there: %v; %q", offline, kept, names)
		}
		if _, err := Tidy(ctx, f.options(testHooks{})); (err == nil) != offline {
			t.Errorf("offline %v: tidy: %v", offline, err)
		}
	}
}

// TestApplyReadsTheFileAlone: after a restore the table is empty. The file keeps
// its rows all the same.
func TestApplyReadsTheFileAlone(t *testing.T) {
	f := newPackFixture(t)
	f.seed(t, 12)
	packed := f.pack(t, testHooks{})
	f.clear(t, "pk-b")
	f.exec(t, `TRUNCATE context_call_archive`)
	if res := f.one(t, testHooks{}); res.RowsRemoved != 4 {
		t.Errorf("%+v", res)
	}
	if _, after := f.current(t); len(after) != 8 {
		t.Errorf("%d rows are left, want 8", len(after))
	}
	// The question of docs/operations.md for the copies elsewhere.
	doc := string(must(os.ReadFile("../../../../docs/operations.md")))
	_, doc, _ = strings.Cut(doc, "#### Taking deleted rows out of the files")
	_, doc, _ = strings.Cut(doc, "```sql\n")
	sql, _, found := strings.Cut(doc, "```")
	var name, sum, state string
	var removed *time.Time
	var rows int64
	if err := f.pool.QueryRow(context.Background(), sql).Scan(&name, &sum, &state, &removed, &rows); err != nil || !found || name != packed.File || sum != packed.SHA256 || state != "removed" || removed == nil || rows != 4 {
		t.Errorf("%s %s %s %v %d (%v)", name, sum, state, removed, rows, err)
	}
}

// TestApplyWithoutAHit: an order that names a file and takes no row of it is
// applied, and the file stays the one it is. So does the file of the next owner of
// a scope, which no order names, or takes no row of.
func TestApplyWithoutAHit(t *testing.T) {
	ctx, stamp := context.Background(), store.APIStamp(uuid.NewString(), "pk")
	f := newPackFixture(t)
	f.seed(t, 12)
	first := f.pack(t, testHooks{})
	if err := store.PruneTenant(ctx, f.pool, f.b, stamp); err != nil {
		t.Fatal(err)
	}
	next, err := store.CreateTenant(ctx, f.pool, "pk-next", "pk-next")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.AssignTenantScope(ctx, f.pool, next.ID, "pk-b", nil); err != nil {
		t.Fatal(err)
	}
	day := packDay.AddDate(0, 0, -3)
	for i := range 6 {
		f.row(t, day.Add(time.Duration(i)*time.Hour), i)
	}
	second, err := Pack(ctx, f.options(testHooks{}), day)
	if err != nil {
		t.Fatal(err)
	}
	if res := f.one(t, testHooks{}); res.ID != first.ID || res.RowsRemoved != 4 {
		t.Errorf("%+v", res)
	}
	// The order of the former owner over the file of the next one.
	f.exec(t, `INSERT INTO context_call_archive_erasure_targets (erasure_id, archive_id) SELECT id, $1::uuid FROM context_call_archive_erasures WHERE covers = 'scopes'`, second.ID)
	f.exec(t, `UPDATE context_call_archive_copies SET checked_at = NULL WHERE archive_id = $1::uuid`, second.ID)
	open := f.openOrders(t)
	res := f.one(t, testHooks{applied: func(n int, _ pgx.Tx) error {
		if n >= 2 && n <= 6 {
			t.Errorf("step %d: a file is written", n)
		}
		return nil
	}})
	if open == 0 || res.ID != second.ID || res.RowsRemoved != 0 || res.OrdersApplied != int64(open) || res.Generation != 1 || res.File != second.File || res.Replaced != nil {
		t.Errorf("%+v", res)
	}
	if _, idx := f.lines(t, second.File); idx.File.SHA256 != second.SHA256 || idx.Rows != 6 {
		t.Errorf("the file is another one: %+v", idx.File)
	}
	var state string
	if err := f.pool.QueryRow(ctx, `SELECT p.state || ' ' || c.generation || ' ' || (p.checked_at IS NOT NULL) FROM context_call_archive_cold c JOIN context_call_archive_copies p ON p.archive_id = c.id WHERE c.id = $1::uuid`, second.ID).Scan(&state); err != nil || state != "present 1 true" || f.openOrders(t) != 0 {
		t.Errorf("%q %v, %d open orders", state, err, f.openOrders(t))
	}
}

// TestApplyTakesEveryRow: a file of which nothing is left goes, and its catalog
// row stays. An order that came meanwhile has nothing to wait for either.
func TestApplyTakesEveryRow(t *testing.T) {
	for _, state := range []string{"packed", "cold"} {
		t.Run(state, func(t *testing.T) {
			f := newPackFixture(t)
			f.seed(t, 12)
			packed := f.pack(t, testHooks{})
			if state == "cold" {
				f.drop(t, testHooks{})
			}
			for _, s := range []string{"pk-a", "pk-b", "pk-gone"} {
				f.clear(t, s)
			}
			res := f.one(t, testHooks{applied: func(n int, _ pgx.Tx) error {
				if n == 1 {
					f.clear(t, "pk-a")
				}
				return nil
			}})
			if res.State != "empty" || res.File != "" || res.RowsRemoved != 12 || res.OrdersApplied != 4 || res.OrdersOpen != 0 || res.Generation != 2 || res.Replaced == nil || !res.Replaced.Removed {
				t.Errorf("%+v", res)
			}
			if got, want := f.catalog(t), []string{"archive p1 g2 empty rows=0", "copy " + packed.File + " removed"}; !slices.Equal(got, want) || len(f.files(t)) != 0 || f.openOrders(t) != 0 {
				t.Errorf("catalog %q, want %q; files %q, %d open orders", got, want, f.files(t), f.openOrders(t))
			}
			again, err := Apply(context.Background(), f.options(testHooks{}), ApplyRequest{Archive: res.ID})
			if err != nil || len(again.Files) != 1 || again.Files[0].Refused != "" || again.Files[0].State != "empty" {
				t.Errorf("asked again: %+v %v", again, err)
			}
			var no *Refusal
			if _, err := Drop(context.Background(), f.options(testHooks{}), packDay); !errors.As(err, &no) || !strings.Contains(no.Reason, "state empty") {
				t.Errorf("a drop of the day: %v", err)
			}
		})
	}
}

// TestApplyWhileOrdersCome: an order that comes while the file is written stays
// open, its rows are in the new file, and the next run takes them. A deletion that
// comes behind the lock waits and names the file.
func TestApplyWhileOrdersCome(t *testing.T) {
	for _, step := range []int{1, 2, 3, 4, 5, 6} {
		t.Run(fmt.Sprintf("after step %d", step), func(t *testing.T) {
			f := newPackFixture(t)
			f.seed(t, 12)
			f.pack(t, testHooks{})
			f.drop(t, testHooks{})
			f.clear(t, "pk-b")
			res := f.one(t, testHooks{applied: func(n int, _ pgx.Tx) error {
				if n == step {
					if c := f.clear(t, "pk-gone"); c.ColdArchives.Pending != 1 {
						t.Errorf("the deletion reaches %+v", c.ColdArchives)
					}
				}
				return nil
			}})
			if res.RowsRemoved != 4 || res.OrdersApplied != 1 || res.OrdersOpen != 1 || f.openOrders(t) != 1 {
				t.Errorf("%+v", res)
			}
			if _, after := f.current(t); len(after) != 8 {
				t.Errorf("%d rows, want 8", len(after))
			}
			if res := f.one(t, testHooks{}); res.RowsRemoved != 4 || res.OrdersOpen != 0 || res.Generation != 3 {
				t.Errorf("the next run: %+v", res)
			}
			if _, after := f.current(t); len(after) != 4 {
				t.Errorf("%d rows, want 4", len(after))
			}
		})
	}
	t.Run("behind the lock", func(t *testing.T) {
		f := newPackFixture(t)
		f.seed(t, 12)
		f.pack(t, testHooks{})
		f.clear(t, "pk-b")
		done := make(chan store.ArchiveCleared, 1)
		res := f.one(t, testHooks{applied: func(n int, _ pgx.Tx) error {
			if n == inSettle {
				go func() { done <- f.clear(t, "pk-gone") }()
				until(t, "the deletion waits", func() bool { return testdb.EraseLockWaiters(t, f.pool) == 1 })
			}
			return nil
		}})
		if c := <-done; c.ColdArchives.Pending != 1 || res.OrdersOpen != 0 || res.OrdersApplied != 1 || f.openOrders(t) != 1 {
			t.Errorf("the deletion reaches %+v; %+v", c.ColdArchives, res)
		}
	})
}

// TestApplyLockOrder: while a rewrite waits for the erase lock it does not hold
// the file's catalog row, which the deletion it waits for asks for.
func TestApplyLockOrder(t *testing.T) {
	ctx := context.Background()
	f := newPackFixture(t)
	f.seed(t, 12)
	f.pack(t, testHooks{})
	f.clear(t, "pk-b")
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
		_, err := Apply(ctx, f.options(testHooks{}), ApplyRequest{})
		done <- err
	}()
	until(t, "the rewrite waits", func() bool { return testdb.EraseLockWaiters(t, f.pool) == 1 })
	if _, err := deletion.Exec(ctx, `SELECT 1 FROM context_call_archive_cold FOR KEY SHARE`); err != nil {
		t.Fatal(err)
	}
	if err := deletion.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil || f.openOrders(t) != 0 {
		t.Errorf("%v, %d open orders", err, f.openOrders(t))
	}
	f.current(t)
}

// TestApplyStepsAside: behind a deletion that runs for longer than the work on
// the file took, the rewrite gives up, and leaves nothing behind.
func TestApplyStepsAside(t *testing.T) {
	ctx := context.Background()
	f := newPackFixture(t)
	f.seed(t, 12)
	packed := f.pack(t, testHooks{})
	f.clear(t, "pk-b")
	tx, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, testdb.HoldEraseLock); err != nil {
		t.Fatal(err)
	}
	took, waited := testdb.MeasureWait(t, record.LockWait, func() (_, _ time.Duration) {
		since, began := testdb.ServerClock(t, f.pool), time.Now()
		res, err := Apply(ctx, f.options(testHooks{}), ApplyRequest{})
		took := time.Since(began)
		if err != nil || len(res.Files) != 1 || !strings.Contains(res.Files[0].Refused, "holding the archive") || res.Files[0].OrdersOpen != 1 {
			t.Fatalf("%+v %v", res, err)
		}
		if took > 3*record.LockWait {
			t.Errorf("gave up after %s, want no more than %s", took, 3*record.LockWait)
		}
		return took, since()
	})
	if took < record.LockWait {
		t.Errorf("gave up after %s, %s by the server's clock, want no less than %s", took, waited, record.LockWait)
	}
	if name, _ := f.current(t); name != packed.File {
		t.Errorf("the file is %s", name)
	}
}

// TestApplyRefuses: a file that does not pass its check is not written anew. The
// catalog says what is wrong, the orders stay open, the report goes on naming the
// file, and once it is back they are applied.
func TestApplyRefuses(t *testing.T) {
	ctx := context.Background()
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
		"it is offline": {func(t *testing.T, f *packFixture, res *Result) {
			f.exec(t, `UPDATE context_call_archive_copies SET state = 'offline', note = 'tape 3'`)
			if err := os.Remove(file(f, res)); err != nil {
				t.Fatal(err)
			}
		}, "is offline (tape 3)", "offline"},
		"it is another whole file": {func(t *testing.T, f *packFixture, res *Result) {
			f.rewrite(t, attempt{archive: res.ID, id: strings.Split(res.File, ".")[3], start: packDay, part: 1, generation: 1}, func(_ *arcfile.Header, r *arcfile.Row) bool {
				return r == nil || !strings.Contains(string(r.Request), `"n":3,`)
			})
		}, "is damaged", "damaged"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newPackFixture(t)
			f.seed(t, 12)
			packed := f.pack(t, testHooks{})
			f.drop(t, testHooks{})
			f.clear(t, "pk-b")
			good := must(os.ReadFile(file(f, packed)))
			c.break_(t, f, packed)
			files := f.files(t)
			res, err := Apply(ctx, f.options(testHooks{}), ApplyRequest{Archive: packed.ID})
			if err != nil || len(res.Files) != 1 || !strings.Contains(res.Files[0].Refused, c.text) {
				t.Fatalf("%+v %v, want a refusal with %q", res, err, c.text)
			}
			if a := res.Files[0]; a.OrdersOpen != 1 || a.OrdersApplied != 0 || a.RowsRemoved != 0 || a.Generation != 1 || a.File != packed.File || f.openOrders(t) != 1 || !slices.Equal(f.files(t), files) {
				t.Errorf("%+v; files %q", a, f.files(t))
			}
			if got, want := f.catalog(t), []string{"archive p1 g1 cold rows=12", "copy " + packed.File + " " + c.state}; !slices.Equal(got, want) {
				t.Errorf("catalog %q, want %q", got, want)
			}
			report, err := store.ReportCallArchive(ctx, f.pool, store.ArchiveQuestion{Scopes: []string{"pk-b"}})
			if err != nil || report.Erasure != 1 || len(report.Files) != 1 || report.Files[0].Reachable || len(report.Files[0].Erasures) != 1 {
				t.Errorf("the report: %+v %v", report, err)
			}
			if err := os.WriteFile(file(f, packed), good, 0o600); err != nil {
				t.Fatal(err)
			}
			if a := f.one(t, testHooks{}); a.RowsRemoved != 4 {
				t.Errorf("once it is back: %+v", a)
			}
			if _, after := f.current(t); len(after) != 8 {
				t.Errorf("%d rows, want 8", len(after))
			}
			if report, err = store.ReportCallArchive(ctx, f.pool, store.ArchiveQuestion{Scopes: []string{"pk-b"}}); err != nil || report.Erasure != 0 || len(report.Files) != 0 {
				t.Errorf("the report afterwards: %+v %v", report, err)
			}
		})
	}
	f := newPackFixture(t)
	f.seed(t, 12)
	packed := f.pack(t, testHooks{})
	f.clear(t, "pk-b")
	refused := func(o Options, q ApplyRequest, text string) {
		t.Helper()
		res, err := Apply(ctx, o, q)
		f.exec(t, `UPDATE context_call_archive_copies SET state = 'present'`) // the last case
		var no *Refusal
		if errors.As(err, &no) {
			err = nil
			res = &Applied{Files: []AppliedFile{{Refused: no.Reason}}}
		}
		if err != nil || len(res.Files) != 1 || !strings.Contains(res.Files[0].Refused, text) {
			t.Errorf("%+v %v, want a refusal with %q", res, err, text)
		}
		if got, want := f.catalog(t), []string{"archive p1 g1 packed rows=12", "copy " + packed.File + " present"}; !slices.Equal(got, want) || f.openOrders(t) != 1 || len(f.files(t)) != 2 {
			t.Errorf("catalog %q, want %q; %d open orders, files %q", got, want, f.openOrders(t), f.files(t))
		}
	}
	f.exec(t, `UPDATE context_call_archive_cold SET block_ids = '{}'`)
	refused(f.options(testHooks{}), ApplyRequest{}, "another list of blocks")
	f.exec(t, `UPDATE context_call_archive_cold SET block_ids = ARRAY[$1::uuid]`, f.blockA)
	refused(f.options(testHooks{}), ApplyRequest{Archive: uuid.NewString()}, "no such file")
	day := packDay.AddDate(0, 0, 1)
	refused(f.options(testHooks{}), ApplyRequest{Day: &day}, "no such file")
	o := f.options(testHooks{})
	o.Memory = -1
	refused(o, ApplyRequest{}, "less memory")
	o.Memory = 1 << 20
	refused(o, ApplyRequest{}, "MiB beside the server")
	refused(f.options(testHooks{disk: func(d disk) disk { return fullDisk{d} }}), ApplyRequest{}, "1000 bytes free")
	refused(f.options(testHooks{applied: func(n int, _ pgx.Tx) error {
		if n == 6 {
			f.exec(t, `UPDATE context_call_archive_copies SET state = 'offline'`)
		}
		return nil
	}}), ApplyRequest{}, "not as it was a moment ago")
}

// TestApplySeveralFiles: the files go one after the other, the oldest day first; one
// that is refused does not stop the next, and only what was asked for is touched.
func TestApplySeveralFiles(t *testing.T) {
	ctx := context.Background()
	f := newPackFixture(t)
	var packed []*Result
	for i := range 3 {
		day := packDay.AddDate(0, 0, -i)
		for n := range 6 {
			f.row(t, day.Add(time.Duration(n)*time.Hour), n)
		}
		res, err := Pack(ctx, f.options(testHooks{}), day)
		if err != nil {
			t.Fatal(err)
		}
		packed = append(packed, res)
	}
	f.clear(t, "pk-b")
	res, err := Apply(ctx, f.options(testHooks{}), ApplyRequest{Day: &packDay})
	if err != nil || len(res.Files) != 1 || res.Files[0].ID != packed[0].ID || res.Files[0].RowsRemoved != 2 || f.openOrders(t) != 2 {
		t.Fatalf("one day: %+v %v, %d open orders", res, err, f.openOrders(t))
	}
	if err := os.Truncate(filepath.Join(f.dir, packed[2].File), 100); err != nil {
		t.Fatal(err)
	}
	res, err = Apply(ctx, f.options(testHooks{}), ApplyRequest{})
	if err != nil || len(res.Files) != 2 || res.Files[0].ID != packed[2].ID || res.Files[0].Refused == "" || res.Files[1].ID != packed[1].ID || res.Files[1].RowsRemoved != 2 || f.openOrders(t) != 1 {
		t.Errorf("the rest: %+v %v, %d open orders", res, err, f.openOrders(t))
	}
}

// changing is a disk whose new archive files become what change makes of them
// between their name and their reading back.
type changing struct {
	disk
	change func(name string)
}

func (d changing) Open(name string) (io.ReadCloser, error) {
	if strings.Contains(name, ".g2.") {
		d.change(name)
	}
	return d.disk.Open(name)
}

// TestApplyPublishesNoUncheckedFile: whatever is wrong with the file just
// written, the generation before stays the valid one, and the new file goes.
func TestApplyPublishesNoUncheckedFile(t *testing.T) {
	f := newPackFixture(t)
	f.seed(t, 12)
	packed := f.pack(t, testHooks{})
	f.clear(t, "pk-b")
	next := func(name string) attempt {
		return attempt{archive: packed.ID, id: strings.Split(name, ".")[3], start: packDay, part: 1, generation: 2}
	}
	var gone *arcfile.Row
	if _, err := arcfile.Read(bytes.NewReader(must(os.ReadFile(filepath.Join(f.dir, packed.File)))), arcfile.ReaderOptions{}, func(r *arcfile.Row) error {
		if gone == nil && strings.Contains(string(r.Columns), "pk-b") {
			gone = &arcfile.Row{Columns: bytes.Clone(r.Columns), Request: bytes.Clone(r.Request), Response: bytes.Clone(r.Response), Inputs: bytes.Clone(r.Inputs), ScopeTenants: slices.Clone(r.ScopeTenants), Log: r.Log}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]func(name string){
		"a byte is another one": func(name string) {
			b := must(os.ReadFile(filepath.Join(f.dir, name)))
			b[len(b)/2] ^= 1
			if err := os.WriteFile(filepath.Join(f.dir, name), b, 0o600); err != nil {
				t.Error(err)
			}
		},
		"a row that stays is missing": func(name string) {
			f.rewrite(t, next(name), func(_ *arcfile.Header, r *arcfile.Row) bool {
				return r == nil || !strings.Contains(string(r.Request), `"n":3,`)
			})
		},
		"the last row is missing": func(name string) {
			f.rewrite(t, next(name), func(_ *arcfile.Header, r *arcfile.Row) bool {
				return r == nil || !strings.Contains(string(r.Request), `"n":11,`)
			})
		},
		"a row has another body": func(name string) {
			f.rewrite(t, next(name), func(_ *arcfile.Header, r *arcfile.Row) bool {
				if r != nil && strings.Contains(string(r.Request), `"n":3,`) {
					r.Response = []byte("x")
				}
				return true
			})
		},
		"a row that goes is there": func(name string) {
			first := true
			f.rewrite(t, next(name), func(_ *arcfile.Header, r *arcfile.Row) bool {
				if r != nil && first {
					first = false
					*r = *gone
				}
				return true
			})
		},
		"it says another generation": func(name string) {
			f.rewrite(t, next(name), func(h *arcfile.Header, _ *arcfile.Row) bool {
				if h != nil {
					h.Archive.Generation = 3
				}
				return true
			})
		},
		"it has another header": func(name string) {
			f.rewrite(t, next(name), func(h *arcfile.Header, _ *arcfile.Row) bool { return true })
		},
	} {
		t.Run(name, func(t *testing.T) {
			f.wrongOnPurpose(t, packed.ID, nil, change, name == "it has another header")
			res, err := Apply(context.Background(), f.options(testHooks{disk: func(d disk) disk { return changing{d, change} }}), ApplyRequest{})
			if err != nil || len(res.Files) != 1 || !strings.Contains(res.Files[0].Refused, "the file just written") {
				t.Errorf("%+v %v", res, err)
			}
			if name, lines := f.current(t); name != packed.File || len(lines) != 12 || f.openOrders(t) != 1 {
				t.Errorf("the file is %s with %d rows, %d open orders", name, len(lines), f.openOrders(t))
			}
		})
	}
	t.Run("a row was not marked as one that goes", func(t *testing.T) {
		f.wrongOnPurpose(t, packed.ID, func(w *rewrite) {
			for i := range w.rows {
				w.rows[i].goes = false
			}
		}, func(string) {}, false)
	})
	f.apply(t, testHooks{})
}

// wrongOnPurpose takes a rewrite of the file up to its check, with what change
// makes of the new file taken for what was written: the check has to find it by
// the rows alone. spoil changes what the rewrite knows of the rows before it
// writes. harmless: it is no other file by its rows.
func (f *packFixture) wrongOnPurpose(t *testing.T, id string, spoil func(w *rewrite), change func(name string), harmless bool) {
	t.Helper()
	ctx := context.Background()
	r := &run{Options: f.options(testHooks{})}
	defer r.close()
	if err := r.open(ctx); err != nil {
		t.Fatal(err)
	}
	file, err := r.target(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	w := &rewrite{run: r, t: file}
	if w.orders, err = store.OpenArchiveOrders(ctx, f.pool, id, file.Generation); err != nil {
		t.Fatal(err)
	}
	if err := w.judge(ctx); err != nil {
		t.Fatal(err)
	}
	if spoil != nil {
		spoil(w)
	}
	a := attempt{archive: id, id: newID(), start: file.Start, part: file.Part, generation: file.Generation + 1}
	defer func() {
		for _, name := range a.names() {
			_ = r.place.Remove(name)
		}
	}()
	if _, err := w.write(ctx, a); err != nil {
		t.Fatal(err)
	}
	if err := r.place.Publish(a.tmp(), a.file()); err != nil {
		t.Fatal(err)
	}
	change(a.file())
	b := must(os.ReadFile(filepath.Join(f.dir, a.file())))
	written, err := arcfile.Read(bytes.NewReader(b), arcfile.ReaderOptions{}, nil)
	if err != nil {
		return // not whole: no rows to tell it by
	}
	if _, err := w.check(ctx, a, written); (err == nil) != harmless {
		t.Errorf("the check of the file as written: %v", err)
	}
}

// TestApplyExchangedMeanwhile: the file is read twice. What the second reading
// finds has to be what the orders were asked about.
func TestApplyExchangedMeanwhile(t *testing.T) {
	for name, change := range map[string]func(r *arcfile.Row) bool{
		"without the last row":   func(r *arcfile.Row) bool { return r == nil || !strings.Contains(string(r.Request), `"n":11,`) },
		"without the first ones": func(r *arcfile.Row) bool { return r == nil || !strings.Contains(string(r.Columns), "pk-a") },
		"in one frame": func(r *arcfile.Row) bool {
			if r != nil {
				r.ScopeTenants = []string{""}
			}
			return true
		},
		"another header": func(*arcfile.Row) bool { return true },
	} {
		t.Run(name, func(t *testing.T) {
			f := newPackFixture(t)
			f.seed(t, 12)
			packed := f.pack(t, testHooks{})
			f.clear(t, "pk-b")
			good := must(os.ReadFile(filepath.Join(f.dir, packed.File)))
			res, err := Apply(context.Background(), f.options(testHooks{applied: func(n int, _ pgx.Tx) error {
				if n == 2 {
					f.rewrite(t, attempt{archive: packed.ID, id: strings.Split(packed.File, ".")[3], start: packDay, part: 1, generation: 1}, func(_ *arcfile.Header, r *arcfile.Row) bool { return change(r) })
				}
				return nil
			}}), ApplyRequest{})
			if err != nil || len(res.Files) != 1 || !strings.Contains(res.Files[0].Refused, "changed while it was written anew") {
				t.Errorf("%+v %v", res, err)
			}
			if err := os.WriteFile(filepath.Join(f.dir, packed.File), good, 0o600); err != nil {
				t.Fatal(err)
			}
			if name, _ := f.current(t); name != packed.File || f.openOrders(t) != 1 {
				t.Errorf("the file is %s", name)
			}
		})
	}
}

// TestApplyCopiesFrames: a frame of which no row goes has its bytes in the new
// file. The source is written with another window than a rewrite would give it.
func TestApplyCopiesFrames(t *testing.T) {
	f := newPackFixture(t)
	f.seed(t, 12)
	// A frame names its window when it is longer than a block, 128 KiB.
	f.exec(t, `UPDATE context_call_archive SET request_z = $1 WHERE created_at < $2`, f.enc.EncodeAll(bytes.Repeat([]byte("wort "), 40_000), nil), packDay.Add(6*time.Hour))
	packed := f.pack(t, testHooks{})
	f.rewrite(t, attempt{archive: packed.ID, id: strings.Split(packed.File, ".")[3], start: packDay, part: 1, generation: 1}, func(*arcfile.Header, *arcfile.Row) bool { return true })
	src := must(os.ReadFile(filepath.Join(f.dir, packed.File)))
	_, was := f.lines(t, packed.File)
	for _, table := range []string{"cold SET", "copies SET"} {
		f.exec(t, `UPDATE context_call_archive_`+table+` file_sha256 = decode($1, 'hex'), file_bytes = $2`, was.File.SHA256, was.File.Bytes)
	}
	f.clear(t, "pk-b")
	res := f.one(t, testHooks{})
	dst := must(os.ReadFile(filepath.Join(f.dir, res.File)))
	_, now := f.lines(t, res.File)
	var gone []string
	for _, fr := range was.Frames {
		if !bytes.Contains(dst, src[fr.Offset:fr.Offset+fr.Bytes]) {
			gone = append(gone, fmt.Sprint(fr.Tenants))
		}
	}
	if want := []string{fmt.Sprint([]string{f.b})}; !slices.Equal(gone, want) || len(now.Frames) != len(was.Frames)-1 {
		t.Errorf("the frames of %q were not copied, want %q; %d frames, were %d", gone, want, len(now.Frames), len(was.Frames))
	}
	if !reflect.DeepEqual(now.Archive.RangeStart, was.Archive.RangeStart) || now.Migration != was.Migration || now.Archive.Generation != 2 {
		t.Errorf("header %+v, was %+v", now.Archive, was.Archive)
	}
}

// TestKilledWhileApplying: SIGKILL after each step. The catalog has one valid
// generation, whose file is there and whole; before the COMMIT it has every row,
// after it those that no order takes. The next run ends the work and leaves one
// file.
func TestKilledWhileApplying(t *testing.T) {
	for _, step := range []int{1, 2, 3, 4, 5, 6, inSettle, 7, 8} {
		for _, state := range []string{"packed", "cold"} {
			t.Run(fmt.Sprintf("step %d, %s", step, state), func(t *testing.T) {
				f := newPackFixture(t)
				f.seed(t, 60)
				packed := f.pack(t, testHooks{})
				if state == "cold" {
					f.drop(t, testHooks{})
				}
				f.clear(t, "pk-b")
				all, _ := f.lines(t, packed.File)
				f.child(t, applying+step).kill()
				until(t, "the dead run's lock is free", func() bool { return f.runLockFree(t) })
				until(t, "the dead run's transaction is over", func() (over bool) {
					if err := f.pool.QueryRow(context.Background(), `SELECT NOT EXISTS (SELECT 1 FROM pg_locks WHERE locktype = 'advisory' AND classid = hashtext('ctx:archive-erase')::oid AND database = (SELECT oid FROM pg_database WHERE datname = current_database()))`).Scan(&over); err != nil {
						t.Fatal(err)
					}
					return over
				})
				var valid string
				if err := f.pool.QueryRow(context.Background(), `SELECT p.file_name FROM context_call_archive_cold c JOIN context_call_archive_copies p ON p.archive_id = c.id AND p.generation = c.generation AND p.state = 'present' WHERE c.state = $1`, state).Scan(&valid); err != nil {
					t.Fatal(err)
				}
				lines, _ := f.lines(t, valid)
				left := maps.Clone(all)
				maps.DeleteFunc(left, func(_, l string) bool { return strings.Contains(l, `"scopes":["pk-b"]`) })
				if want := map[bool]map[string]string{false: all, true: left}[step == 8]; !maps.Equal(lines, want) || len(left) != 40 {
					t.Errorf("after step %d the valid file has %d rows, want %d", step, len(lines), len(want))
				}
				if n := f.openOrders(t); (n == 0) != (step == 8) {
					t.Errorf("after step %d: %d open orders", step, n)
				}
				if step == 8 && len(f.files(t)) != 4 {
					t.Errorf("files %q, want both generations", f.files(t))
				}
				// ctxd's start clears up what the dead run left, and applies nothing.
				if _, err := Tidy(context.Background(), Options{Pool: f.pool, Dir: f.dir}); err != nil {
					t.Fatal(err)
				}
				if name, _ := f.current(t); name != valid {
					t.Errorf("the clearing has changed the file to %s", name)
				}
				f.apply(t, testHooks{})
				if _, after := f.current(t); !maps.Equal(after, left) || f.openOrders(t) != 0 {
					t.Errorf("the next run: %d rows, want %d; %d open orders", len(after), len(left), f.openOrders(t))
				}
			})
		}
	}
	t.Run("the next run clears", func(t *testing.T) {
		f := newPackFixture(t)
		f.seed(t, 12)
		f.pack(t, testHooks{})
		f.clear(t, "pk-b")
		f.child(t, applying+8).kill()
		until(t, "the dead run's lock is free", func() bool { return f.runLockFree(t) })
		if res := f.apply(t, testHooks{}); len(res.Files) != 0 {
			t.Errorf("%+v", res.Files)
		}
		f.current(t)
	})
}

// keeping is a disk that removes no file of the archive.
type keeping struct{ disk }

func (k keeping) Remove(name string) error {
	if kind(name) == "marker" {
		return k.disk.Remove(name)
	}
	return errDisk
}

// TestApplyDiskFailures: a directory that fails at any call leaves one valid
// generation. If it fails when the old file is to go, the answer says so, and the
// next run removes it.
func TestApplyDiskFailures(t *testing.T) {
	calls := []string{}
	f := newPackFixture(t)
	f.seed(t, 12)
	f.pack(t, testHooks{})
	f.clear(t, "pk-b")
	f.apply(t, testHooks{disk: func(d disk) disk { return brokenDisk{disk: d, calls: &calls} }})
	slices.Sort(calls)
	t.Run("the old file stays", func(t *testing.T) {
		f := newPackFixture(t)
		f.seed(t, 12)
		packed := f.pack(t, testHooks{})
		f.clear(t, "pk-b")
		if res := f.one(t, testHooks{disk: func(d disk) disk { return keeping{d} }}); res.Replaced == nil || res.Replaced.Removed {
			t.Errorf("%+v", res)
		}
		if !slices.Contains(f.files(t), packed.File) || !slices.Contains(f.catalog(t), "copy "+packed.File+" replaced") {
			t.Errorf("files %q, catalog %q", f.files(t), f.catalog(t))
		}
		// It says so as long as that is so, and stands in the way of nothing else.
		stuck := f.options(testHooks{disk: func(d disk) disk { return keeping{d} }})
		var no *Refusal
		if _, err := Tidy(context.Background(), stuck); err == nil {
			t.Error("the clearing says that all is well")
		}
		if _, err := Apply(context.Background(), stuck, ApplyRequest{}); !errors.As(err, &no) || !strings.Contains(no.Reason, packed.File) {
			t.Errorf("asked again: %v", err)
		}
		// Asked for by its name, the file is done, and what is left of it is said.
		if res, err := Apply(context.Background(), stuck, ApplyRequest{Day: &packDay}); err != nil || len(res.Files) != 1 || res.Files[0].Replaced == nil || res.Files[0].Replaced.File != packed.File || res.Files[0].Replaced.Removed {
			t.Errorf("asked for by its day: %+v %v", res, err)
		}
		if res, err := Drop(context.Background(), stuck, packDay); err != nil || res.State != "cold" {
			t.Errorf("the drop beside it: %+v %v", res, err)
		}
		if _, err := Tidy(context.Background(), f.options(testHooks{})); err != nil {
			t.Error(err)
		}
		f.current(t)
	})
	for _, call := range slices.Compact(calls) {
		t.Run(call, func(t *testing.T) {
			f := newPackFixture(t)
			f.seed(t, 12)
			f.pack(t, testHooks{})
			f.clear(t, "pk-b")
			res, err := Apply(context.Background(), f.options(testHooks{disk: func(d disk) disk { return brokenDisk{disk: d, fails: call, calls: new([]string)} }}), ApplyRequest{})
			switch {
			case err != nil: // what it left could not be taken back
				if !strings.Contains(err.Error(), "the next run removes it") {
					t.Errorf("%v", err)
				}
			case len(res.Files) != 1 || (res.Files[0].Refused == "") == (res.Files[0].Replaced == nil):
				t.Errorf("%+v", res.Files)
			case res.Files[0].Refused == "" && !strings.HasPrefix(call, "remove"):
				t.Errorf("went through: %+v %+v", res.Files[0], res.Files[0].Replaced)
			}
			f.apply(t, testHooks{})
			if _, after := f.current(t); len(after) != 8 || f.openOrders(t) != 0 {
				t.Errorf("the next run: %d rows, want 8; %d open orders", len(after), f.openOrders(t))
			}
		})
	}
}

// loseTheLock ends the session that holds the run lock.
func (f *packFixture) loseTheLock(t testing.TB) {
	t.Helper()
	f.exec(t, `SELECT pg_terminate_backend(pid) FROM pg_locks WHERE locktype = 'advisory' AND classid = hashtext('ctx:archive-cold-run')::oid AND database = (SELECT oid FROM pg_database WHERE datname = current_database())`)
	until(t, "the run lock is free", func() bool { return f.runLockFree(t) })
}

// TestApplyLosesTheLock: a rewrite whose session with the run lock ends does not
// publish, whatever its other connections still do. It leaves nothing behind
// either, even when another run has cleared up, or done its work, in between.
func TestApplyLosesTheLock(t *testing.T) {
	for _, between := range []string{"", "Tidy", "Apply"} {
		for _, step := range []int{2, 3, 4, 5, 6, inSettle} {
			if step == inSettle && between != "" {
				continue // it would wait for the transaction, which has the row
			}
			t.Run(fmt.Sprintf("%s after step %d", between, step), func(t *testing.T) {
				f := newPackFixture(t)
				f.seed(t, 12)
				packed := f.pack(t, testHooks{})
				f.clear(t, "pk-b")
				var other AppliedFile
				res, err := Apply(context.Background(), f.options(testHooks{applied: func(n int, _ pgx.Tx) error {
					if n != step {
						return nil
					}
					f.loseTheLock(t)
					switch between {
					case "Tidy":
						_, err := Tidy(context.Background(), f.options(testHooks{}))
						return err
					case "Apply":
						other = f.one(t, testHooks{})
					}
					return nil
				}}), ApplyRequest{})
				if err == nil && res.Files[0].Refused == "" {
					t.Errorf("went through: %+v", res)
				}
				name, _ := f.current(t)
				if between == "Apply" && (name != other.File || f.openOrders(t) != 0) || between != "Apply" && (name != packed.File || f.openOrders(t) != 1) {
					t.Errorf("the file is %s, %d open orders", name, f.openOrders(t))
				}
				f.apply(t, testHooks{})
				f.current(t)
			})
		}
	}
}

// TestClearingKeepsTheOnlyFile (reading of #917 by a stranger): a catalog that was
// restored from a dump, taken while a file was written anew, has that attempt as
// open. But it was published, and the file before it is gone: what the attempt
// wrote is all there is.
func TestClearingKeepsTheOnlyFile(t *testing.T) {
	ctx := context.Background()
	f := newPackFixture(t)
	f.seed(t, 12)
	packed := f.pack(t, testHooks{})
	f.drop(t, testHooks{})
	old := must(os.ReadFile(filepath.Join(f.dir, packed.File)))
	f.clear(t, "pk-b")
	tables := []string{"cold", "copies", "erasures", "erasure_targets"}
	res := f.one(t, testHooks{applied: func(n int, _ pgx.Tx) error {
		if n == 2 {
			for _, table := range tables {
				f.exec(t, `CREATE TABLE dump_`+table+` AS SELECT * FROM context_call_archive_`+table)
			}
		}
		return nil
	}})
	f.exec(t, `TRUNCATE context_call_archive_cold, context_call_archive_copies, context_call_archive_erasures, context_call_archive_erasure_targets`)
	for _, table := range tables {
		f.exec(t, `INSERT INTO context_call_archive_`+table+` SELECT * FROM dump_`+table)
	}
	if _, err := Tidy(ctx, f.options(testHooks{})); err == nil || !strings.Contains(err.Error(), res.File) {
		t.Errorf("the clearing: %v, want it to name %s", err, res.File)
	}
	if _, err := Pack(ctx, f.options(testHooks{}), packDay.AddDate(0, 0, 1)); err != nil {
		t.Errorf("another day beside it: %v", err)
	}
	if lines, idx := f.lines(t, res.File); len(lines) != 8 || idx.File.SHA256 != res.SHA256 {
		t.Errorf("%d rows are left, want 8", len(lines))
	}
	refused, err := Apply(ctx, f.options(testHooks{}), ApplyRequest{})
	if err != nil || len(refused.Files) != 1 || !strings.Contains(refused.Files[0].Refused, "is missing") {
		t.Errorf("%+v %v", refused, err)
	}
	// The file that the catalog knows is back, and is damaged: a copy of the same
	// size is not it.
	bad := slices.Clone(old)
	bad[len(bad)/2] ^= 1
	if err := os.WriteFile(filepath.Join(f.dir, packed.File), bad, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Tidy(ctx, f.options(testHooks{})); err == nil || !slices.Contains(f.files(t), res.File) {
		t.Fatalf("beside a damaged file: %v, files %q", err, f.files(t))
	}
	// With the right one in its place, all goes on.
	if err := os.WriteFile(filepath.Join(f.dir, packed.File), old, 0o600); err != nil {
		t.Fatal(err)
	}
	if again := f.one(t, testHooks{}); again.RowsRemoved != 4 {
		t.Errorf("%+v", again)
	}
	if _, err := os.Stat(filepath.Join(f.dir, res.File)); !os.IsNotExist(err) {
		t.Errorf("the attempt's file: %v", err)
	}
}

// TestReplacedFileStaysWithoutTheNewOne: a rewrite was stopped behind its COMMIT,
// and the new file is lost before the old one is removed. The old one is what is
// left of the rows.
func TestReplacedFileStaysWithoutTheNewOne(t *testing.T) {
	f := newPackFixture(t)
	f.seed(t, 12)
	packed := f.pack(t, testHooks{})
	f.clear(t, "pk-b")
	res := f.one(t, testHooks{disk: func(d disk) disk { return keeping{d} }})
	good := must(os.ReadFile(filepath.Join(f.dir, res.File)))
	bad := slices.Clone(good)
	bad[len(bad)/2] ^= 1
	for _, content := range [][]byte{good[:len(good)-1], bad} { // cut, and of the same size
		if err := os.WriteFile(filepath.Join(f.dir, res.File), content, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := Tidy(context.Background(), f.options(testHooks{})); err == nil || !strings.Contains(err.Error(), packed.File+" stays") || !slices.Contains(f.files(t), packed.File) {
			t.Fatalf("%v, files %q", err, f.files(t))
		}
	}
	f.exec(t, `UPDATE context_call_archive_copies SET state = 'offline' WHERE state = 'present'`)
	if _, err := Tidy(context.Background(), f.options(testHooks{})); err != nil || slices.Contains(f.files(t), packed.File) {
		t.Errorf("with the new one put away: %v, files %q", err, f.files(t))
	}
	f.exec(t, `UPDATE context_call_archive_copies SET state = 'present' WHERE state = 'offline'`)
	if err := os.WriteFile(filepath.Join(f.dir, res.File), good, 0o600); err != nil {
		t.Fatal(err)
	}
	f.current(t)
}

// TestApplyFindsAFileThatIsBack: a file that was put away, or found missing or
// damaged, is present again when somebody asks for it and it is whole, with no
// order that waits for it.
func TestApplyFindsAFileThatIsBack(t *testing.T) {
	for _, state := range []string{"offline", "missing", "damaged"} {
		t.Run(state, func(t *testing.T) {
			f := newPackFixture(t)
			ids := f.seed(t, 12)
			packed := f.pack(t, testHooks{})
			f.exec(t, `UPDATE context_call_archive_copies SET state = $1, note = 'tape 3'`, state)
			f.stays(t, f.options(testHooks{}), "as "+state)
			hidden := filepath.Join(f.dir, "hidden")
			if err := os.Rename(filepath.Join(f.dir, packed.File), hidden); err != nil {
				t.Fatal(err)
			}
			res, err := Apply(context.Background(), f.options(testHooks{}), ApplyRequest{Day: &packDay})
			if err != nil || len(res.Files) != 1 || res.Files[0].Refused == "" {
				t.Errorf("while it is away: %+v %v", res, err)
			}
			if err := os.Rename(hidden, filepath.Join(f.dir, packed.File)); err != nil {
				t.Fatal(err)
			}
			if res := f.apply(t, testHooks{}); len(res.Files) != 0 {
				t.Errorf("without a name: %+v", res)
			}
			res, err = Apply(context.Background(), f.options(testHooks{}), ApplyRequest{Day: &packDay})
			if err != nil || len(res.Files) != 1 || res.Files[0].Refused != "" || res.Files[0].Generation != 1 || res.Files[0].RowsRemoved != 0 {
				t.Errorf("once it is back: %+v %v", res, err)
			}
			if name, _ := f.current(t); name != packed.File {
				t.Errorf("the file is %s", name)
			}
			f.drop(t, testHooks{})
			f.once(t, ids)
		})
	}
}

// TestAppliedAndTheAnswerLost: the server has committed and the connection is
// gone. The new file is the valid one, and the run says so.
func TestAppliedAndTheAnswerLost(t *testing.T) {
	for name, scopes := range map[string][]string{"a new file": {"pk-b"}, "none left": {"pk-a", "pk-b", "pk-gone"}} {
		t.Run(name, func(t *testing.T) {
			f := newPackFixture(t)
			f.seed(t, 12)
			f.pack(t, testHooks{})
			for _, s := range scopes {
				f.clear(t, s)
			}
			var armed atomic.Bool
			o := f.options(testHooks{applied: func(n int, _ pgx.Tx) error {
				if n == 7 {
					armed.Store(true)
				}
				return nil
			}})
			o.Pool = f.cutPool(t, &armed)
			res, err := Apply(context.Background(), o, ApplyRequest{})
			if err != nil || len(res.Files) != 1 || res.Files[0].Refused != "" || res.Files[0].Generation != 2 || armed.Load() {
				t.Fatalf("%+v %v (armed: %v)", res, err, armed.Load())
			}
			// The run lock went with the connection, so the old file can be there still.
			if n := f.openOrders(t); n != 0 {
				t.Errorf("%d open orders (%v)", n, err)
			}
			f.apply(t, testHooks{})
			if len(scopes) == 1 {
				if _, after := f.current(t); len(after) != 8 {
					t.Errorf("%d rows, want 8", len(after))
				}
			} else if len(f.files(t)) != 0 {
				t.Errorf("files %q", f.files(t))
			}
		})
	}
}

// TestDiscardLeavesAPublishedFile: whoever takes back what a rewrite left asks the
// catalog first. The COMMIT can have gone through and nobody have learnt of it.
func TestDiscardLeavesAPublishedFile(t *testing.T) {
	f := newPackFixture(t)
	f.seed(t, 12)
	f.pack(t, testHooks{})
	f.clear(t, "pk-b")
	res := f.one(t, testHooks{})
	d, err := openDirectory(f.dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = d.root.Close() }()
	if err := discardRewrite(context.Background(), f.pool, d, attempt{archive: res.ID, id: strings.Split(res.File, ".")[3], start: packDay, part: 1, generation: 2}, ""); err != nil {
		t.Error(err)
	}
	if name, _ := f.current(t); name != res.File {
		t.Errorf("the file is %s", name)
	}
}

// TestApplyBesideTheRest: deletions, a drop, a packing run and a second rewrite
// beside rewrites. Nothing deadlocks, and in the end the file has the rows that
// no deletion took.
func TestApplyBesideTheRest(t *testing.T) {
	ctx := context.Background()
	f := newPackFixture(t)
	f.seed(t, 90)
	other := packDay.AddDate(0, 0, -5)
	for i := range 9 {
		f.row(t, other.Add(time.Duration(i)*time.Hour), i)
	}
	for i := range 20 {
		f.exec(t, `INSERT INTO context_call_archive (created_at, pipeline, scopes) SELECT $1, 'pk', ARRAY[$2] FROM generate_series(1, 5)`, packDay.Add(time.Duration(i)*time.Minute), fmt.Sprintf("pk-x%d", i))
	}
	packed := f.pack(t, testHooks{})
	var wg sync.WaitGroup
	stop := make(chan struct{})
	try := func(name string, do func() error) {
		wg.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
				}
				var no *Refusal
				if err := do(); err != nil && !errors.As(err, &no) {
					t.Errorf("%s: %v", name, err)
				}
			}
		})
	}
	for range 2 {
		try("apply", func() error {
			res, err := Apply(ctx, f.options(testHooks{}), ApplyRequest{})
			if err == nil {
				for _, a := range res.Files {
					if a.Refused != "" && !strings.Contains(a.Refused, "holding the archive") {
						t.Errorf("refused: %+v", a)
					}
				}
			}
			return err
		})
	}
	try("drop", func() error { _, err := Drop(ctx, f.options(testHooks{}), packDay); return err })
	try("pack", func() error { _, err := Pack(ctx, f.options(testHooks{}), other); return err })
	try("report", func() error {
		_, err := store.ReportCallArchive(ctx, f.pool, store.ArchiveQuestion{Scopes: []string{"pk-x3"}})
		return err
	})
	for i := range 20 {
		f.clear(t, fmt.Sprintf("pk-x%d", i))
	}
	close(stop)
	wg.Wait()
	f.apply(t, testHooks{})
	if n := f.openOrders(t); n != 0 {
		t.Errorf("%d open orders", n)
	}
	var name string
	if err := f.pool.QueryRow(ctx, `SELECT p.file_name FROM context_call_archive_cold c JOIN context_call_archive_copies p ON p.archive_id = c.id AND p.generation = c.generation WHERE c.id = $1::uuid`, packed.ID).Scan(&name); err != nil {
		t.Fatal(err)
	}
	if lines, _ := f.lines(t, name); len(lines) != 90 {
		t.Errorf("%d rows are left, want 90", len(lines))
	}
}

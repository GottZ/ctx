//go:build integration

package cold

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/callarchive/arcfile"
	"github.com/GottZ/ctx/internal/callarchive/export"
	"github.com/GottZ/ctx/internal/callarchive/record"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// until waits for what another session or process does.
func until(t testing.TB, what string, done func() bool) {
	t.Helper()
	for end := time.Now().Add(60 * time.Second); !done(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("waited in vain: %s", what)
		}
	}
}

// clear deletes the rows of scope by the way of the product and returns what it
// says about the files.
func (f *packFixture) clear(t testing.TB, scope string) store.ArchiveCleared {
	t.Helper()
	res, err := store.ClearCallArchive(context.Background(), f.pool, store.ArchiveClear{Scopes: []string{scope}, Stamp: store.APIStamp(uuid.NewString(), "pk")})
	if err != nil {
		t.Fatal(err)
	}
	return res
}

// A run that is killed.

// TestPackChild is not a test: it is the process that TestKilledAfterEachStep
// kills. It packs the day and stops for good at the step it is told, after it
// has said so.
func TestPackChild(t *testing.T) {
	dsn := os.Getenv("PACK_CHILD_DSN")
	if dsn == "" {
		t.Skip("a child of TestKilledAfterEachStep")
	}
	pool, err := pgxpool.New(context.Background(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	stop, _ := strconv.Atoi(os.Getenv("PACK_CHILD_STEP"))
	if stop == copyingOrders {
		c, err := CopyOrders(context.Background(), Options{Pool: pool, Dir: os.Getenv("PACK_CHILD_DIR"), test: testHooks{disk: func(d disk) disk { return standsStill{d} }}})
		t.Fatalf("the child was not killed: %+v %v", c, err)
	}
	if stop >= applying+inSettle {
		res, err := Apply(context.Background(), Options{Pool: pool, Dir: os.Getenv("PACK_CHILD_DIR"), Memory: 64 << 20, test: testHooks{applied: func(n int, _ pgx.Tx) error {
			if n == stop-applying {
				fmt.Printf("\nat step %d\n", stop)
				select {}
			}
			return nil
		}}}, ApplyRequest{})
		t.Fatalf("the child was not killed: %+v %v", res, err)
	}
	if stop > dropping {
		res, err := Drop(context.Background(), Options{Pool: pool, Dir: os.Getenv("PACK_CHILD_DIR"), Memory: 64 << 20, test: testHooks{dropped: func(n int, _ pgx.Tx) error {
			if n == stop-dropping {
				fmt.Printf("\nat step %d\n", stop)
				select {}
			}
			return nil
		}}}, packDay)
		t.Fatalf("the child was not killed: %+v %v", res, err)
	}
	res, err := Pack(context.Background(), Options{Pool: pool, Dir: os.Getenv("PACK_CHILD_DIR"), Memory: 64 << 20, test: testHooks{after: func(n int, _ attempt) error {
		if n == stop {
			fmt.Printf("\nat step %d\n", n)
			select {}
		}
		return nil
	}, publishing: func() {
		if stop == inPublish {
			fmt.Printf("\nat step %d\n", inPublish)
			select {}
		}
	}}}, packDay)
	t.Fatalf("the child was not killed: %+v %v", res, err)
}

// inPublish is the step within the publishing transaction.
const inPublish = -1

// dropping and a step of Drop is what a child stops at that drops the day.
const dropping = 100

// applying and a step of a rewrite is what a child stops at that applies orders.
const applying = 200

// copyingOrders is a child that copies the erasure orders and stops before the first file is
// on the disk.
const copyingOrders = 300

type child struct {
	cmd *exec.Cmd
	out *bytes.Buffer
}

// child starts one and waits until it says that it is at the step.
func (f *packFixture) child(t *testing.T, step int) *child {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestPackChild$", "-test.v") //nolint:gosec // G204: the test binary itself
	cmd.Env = append(os.Environ(), "PACK_CHILD_DSN="+f.dsn, "PACK_CHILD_DIR="+f.dir, "PACK_CHILD_STEP="+strconv.Itoa(step))
	pipe, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	c := &child{cmd: cmd, out: &bytes.Buffer{}}
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.kill() })
	buf := make([]byte, 256)
	for !strings.Contains(c.out.String(), fmt.Sprintf("at step %d\n", step)) {
		n, err := pipe.Read(buf)
		c.out.Write(buf[:n])
		if err != nil {
			t.Fatalf("the child ended before step %d: %s (%v)", step, c.out, err)
		}
	}
	return c
}

// kill is SIGKILL, and returns once the process is gone.
func (c *child) kill() {
	_ = c.cmd.Process.Kill()
	_ = c.cmd.Wait()
}

// runLockFree: the server has noticed that the session is gone.
func (f *packFixture) runLockFree(t testing.TB) bool {
	t.Helper()
	var held bool
	if err := f.pool.QueryRow(context.Background(), `SELECT EXISTS (SELECT 1 FROM pg_locks WHERE locktype = 'advisory' AND objsubid = 2 AND classid = hashtext('ctx:archive-cold-run')::oid
	  AND database = (SELECT oid FROM pg_database WHERE datname = current_database()))`).Scan(&held); err != nil {
		t.Fatal(err)
	}
	return !held
}

// TestKilledAfterEachStep: SIGKILL after a page of step 2, after each of the
// six steps, and within the publishing transaction. The table is as it was, and
// the next run removes exactly what the dead one left and packs the day.
func TestKilledAfterEachStep(t *testing.T) {
	for _, step := range []int{0, 1, 2, 3, 4, 5, inPublish, 6} {
		t.Run(fmt.Sprintf("step %d", step), func(t *testing.T) {
			f := newPackFixture(t)
			f.seed(t, 120)
			before := f.table(t)
			// Files of somebody else, with names much like the run's own.
			others := []string{"2026-12-10.p1.g1." + uuid.NewString() + ".ctxarc", uuid.NewString() + "." + uuid.NewString() + ".ctxarc.tmp"}
			for _, name := range others {
				if err := os.WriteFile(filepath.Join(f.dir, name), []byte(name), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			f.child(t, step).kill()
			until(t, "the dead run's lock is free", func() bool { return f.runLockFree(t) })

			if f.table(t) != before {
				t.Error("the table changed")
			}
			left := f.files(t)
			catalog := f.catalog(t)
			switch {
			case step == 6 && (len(catalog) != 2 || !strings.HasPrefix(catalog[0], "archive p1 g1 packed")):
				t.Errorf("after the last step: catalog %q", catalog)
			case step != 6 && (len(catalog) != 1 || !strings.HasPrefix(catalog[0], "archive p1 g0 packing attempt")):
				t.Errorf("a run that was killed before the publication: catalog %q", catalog)
			case step != 1 && len(left) == len(others):
				t.Errorf("the dead run left no file: %q", left)
			}

			res := f.pack(t, testHooks{})
			if res.AlreadyPacked != (step == 6) {
				t.Errorf("the next run: %+v", res)
			}
			f.packed(t, res, others)
			for _, name := range others {
				if b, err := os.ReadFile(filepath.Join(f.dir, name)); err != nil || string(b) != name {
					t.Errorf("somebody else's file: %q %v", b, err)
				}
			}
			if f.table(t) != before {
				t.Error("the table changed")
			}
		})
	}
}

// The file against what was read.

// rewrite reads the file of a run and writes it anew through change, whole in
// itself: with its own checksums and its own seal.
func (f *packFixture) rewrite(t testing.TB, a attempt, change func(h *arcfile.Header, r *arcfile.Row) (keep bool)) {
	t.Helper()
	name := filepath.Join(f.dir, a.file())
	b, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	idx, err := arcfile.Read(bytes.NewReader(b), arcfile.ReaderOptions{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	h := arcfile.Header{Archive: idx.Archive, CtxVersion: idx.CtxVersion, Migration: idx.Migration}
	change(&h, nil)
	var out bytes.Buffer
	w, err := arcfile.NewWriter(&out, h, arcfile.WriterOptions{WindowBytes: 1 << 20})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := arcfile.Read(bytes.NewReader(b), arcfile.ReaderOptions{}, func(r *arcfile.Row) error {
		if !change(nil, r) {
			return nil
		}
		return w.Write(r)
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Close(nil); err != nil {
		t.Fatal(err)
	}
	if _, err := arcfile.Read(bytes.NewReader(out.Bytes()), arcfile.ReaderOptions{}, nil); err != nil {
		t.Fatalf("the changed file is not whole in itself: %v", err)
	}
	if err := os.WriteFile(name, out.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
}

// TestFileIsNotTheDay: a file that `verify` takes, whole in itself, and that
// is not the day all the same is never published.
func TestFileIsNotTheDay(t *testing.T) {
	f := newPackFixture(t)
	ids := f.seed(t, 12)
	before := f.table(t)
	row := func(change func(r *arcfile.Row) bool) func(*arcfile.Header, *arcfile.Row) bool {
		return func(_ *arcfile.Header, r *arcfile.Row) bool { return r == nil || r.ID() != ids[3] || change(r) }
	}
	for _, c := range []struct {
		name, want string
		change     func(*arcfile.Header, *arcfile.Row) bool
	}{
		{"a row is missing", "11 rows, 12 were read", row(func(*arcfile.Row) bool { return false })},
		{"a body is empty", "another content", row(func(r *arcfile.Row) bool { r.Request = nil; return true })},
		{"NULL in place of an empty body", "another content", func(_ *arcfile.Header, r *arcfile.Row) bool {
			if r != nil && r.ID() == ids[2] {
				r.Response = nil
			}
			return true
		}},
		{"a column is another", "another content", row(func(r *arcfile.Row) bool {
			r.Columns = bytes.Replace(r.Columns, []byte(`"pipeline":"pk"`), []byte(`"pipeline":"pc"`), 1)
			return true
		})},
		{"the caller is missing", "another content", row(func(r *arcfile.Row) bool { r.Log = &arcfile.Log{APIKeyID: ids[0]}; return true })},
		{"another owner of a scope", "another content", row(func(r *arcfile.Row) bool { r.ScopeTenants = []string{ids[0]}; return true })},
		{"another row", "was not read from the table", row(func(r *arcfile.Row) bool {
			r.Columns = bytes.Replace(r.Columns, []byte(ids[3]), []byte(uuid.NewString()), 1)
			return true
		})},
		{"filters", "an export with filters", func(h *arcfile.Header, _ *arcfile.Row) bool {
			if h != nil {
				h.Filters = []byte(`{"include_credentials":true}`)
			}
			return true
		}},
		{"another archive", "not generation 1 of part 1", func(h *arcfile.Header, _ *arcfile.Row) bool {
			if h != nil {
				h.Archive.ID = uuid.NewString()
			}
			return true
		}},
		{"another range", "not generation 1 of part 1", func(h *arcfile.Header, _ *arcfile.Row) bool {
			if h != nil {
				next := h.Archive.RangeEnd.AddDate(0, 0, 1)
				h.Archive.RangeEnd = &next
			}
			return true
		}},
		{"no range", "does not say which range", func(h *arcfile.Header, _ *arcfile.Row) bool {
			if h != nil {
				h.Archive.RangeStart = nil
			}
			return true
		}},
	} {
		_, err := Pack(context.Background(), f.options(testHooks{after: func(n int, a attempt) error {
			if n == 3 {
				f.rewrite(t, a, c.change)
			}
			return nil
		}}), packDay)
		var no *Refusal
		if !errors.As(err, &no) || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want %q", c.name, err, c.want)
		}
		f.takeOwed(t, 1)
		f.nothingPacked(t)
	}

	// The export of the very same rows by the operator's tool, and a bit that
	// flipped on the disk.
	for name, spoil := range map[string]func(path string) error{
		"an export with filters": func(path string) error {
			var out bytes.Buffer
			sum, err := export.Export(context.Background(), f.pool, &out, export.Options{Since: packDay, Until: packDay.AddDate(0, 0, 1), IncludeCredentials: true})
			if err != nil || sum.Counts.Rows != 12 {
				return fmt.Errorf("the export: %+v %w", sum, err)
			}
			return os.WriteFile(path, out.Bytes(), 0o600)
		},
		"the file is damaged": func(path string) error {
			b, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			b[len(b)/2] ^= 4
			return os.WriteFile(path, b, 0o600)
		},
	} {
		_, err := Pack(context.Background(), f.options(testHooks{after: func(n int, a attempt) error {
			if n != 3 {
				return nil
			}
			return spoil(filepath.Join(f.dir, a.file()))
		}}), packDay)
		if err == nil || !strings.Contains(err.Error(), strings.TrimPrefix(name, "the file ")) && !strings.Contains(err.Error(), "another content") {
			t.Errorf("%s: %v", name, err)
		}
		f.takeOwed(t, 1)
		f.nothingPacked(t)
	}
	if f.table(t) != before {
		t.Error("the table changed")
	}
}

// The file against the table at the publication.

// TestDeletedWhilePacked: rows that a deletion takes after the file was read
// are not in the file that is published: it is written anew.
func TestDeletedWhilePacked(t *testing.T) {
	// After the first page (step 0) the rows of the other tenant are listed and
	// not read yet: they are gone before the file could have them.
	for at, attempts := range map[int]int{0: 1, 2: 2, 4: 2, 5: 2} {
		f := newPackFixture(t)
		ids := f.seed(t, 12)
		once := true
		res := f.pack(t, testHooks{after: func(n int, _ attempt) error {
			if n == at && once {
				once = false
				if res := f.clear(t, "pk-b"); res.Rows != 4 || res.ColdArchives == nil || res.ColdArchives.Matched != 0 {
					t.Errorf("the deletion: %+v", res)
				}
			}
			return nil
		}})
		idx := f.packed(t, res, nil)
		if res.Rows != 8 || res.Run.Attempts != attempts || idx.Tenants[f.b] != 0 {
			t.Errorf("deleted after step %d: %+v, tenants %v", at, res, idx.Tenants)
		}
		if got := f.dayIDs(t); slices.Contains(got, ids[1]) || len(got) != 8 {
			t.Errorf("the table: %q", got)
		}
	}
}

// TestChangedWhilePacked: nothing in ctx changes a row of the archive. Should
// somebody do it by hand, the file has the row as the table has it.
func TestChangedWhilePacked(t *testing.T) {
	f := newPackFixture(t)
	ids := f.seed(t, 12)
	once := true
	res := f.pack(t, testHooks{after: func(n int, _ attempt) error {
		if n == 4 && once {
			once = false
			_, err := f.pool.Exec(context.Background(), `UPDATE context_call_archive SET pipeline = 'changed' WHERE id = $1::uuid`, ids[0])
			return err
		}
		return nil
	}})
	if idx := f.packed(t, res, nil); res.Run.Attempts != 2 || idx.Pipelines["changed"] != 1 {
		t.Errorf("%+v, pipelines %v", res, idx.Pipelines)
	}
}

// TestKeepsChanging: a day that is another one after every reading is given up,
// not read for ever.
func TestKeepsChanging(t *testing.T) {
	f := newPackFixture(t)
	f.seed(t, 12)
	rounds := 0
	_, err := Pack(context.Background(), f.options(testHooks{after: func(n int, _ attempt) error {
		if n != 4 {
			return nil
		}
		rounds++
		_, err := f.pool.Exec(context.Background(), `UPDATE context_call_archive SET pipeline = pipeline || 'x' WHERE created_at = $1`, packDay)
		return err
	}}), packDay)
	var no *Refusal
	if !errors.As(err, &no) || !strings.Contains(no.Reason, "keep changing") || rounds != 2 {
		t.Errorf("after %d rounds: %v", rounds, err)
	}
	f.takeOwed(t, 1)
	f.nothingPacked(t)
}

// TestDeletionsBesideLateRows: rows that come in as fast as a deletion takes
// others do not look like a day that changes for ever.
func TestDeletionsBesideLateRows(t *testing.T) {
	f := newPackFixture(t)
	ids := f.seed(t, 12)
	rounds := 0
	res := f.pack(t, testHooks{after: func(n int, _ attempt) error {
		if n != 4 || rounds == 4 {
			return nil
		}
		_, err := f.pool.Exec(context.Background(), `DELETE FROM context_call_archive WHERE id = $1::uuid`, ids[rounds])
		rounds++
		f.row(t, packDay.Add(time.Hour), 2)
		f.row(t, packDay.Add(time.Hour), 2)
		return err
	}})
	f.packed(t, res, nil)
	if res.Run.Attempts != 5 || res.Rows != 16 {
		t.Errorf("%+v, %d attempts", res, res.Run.Attempts)
	}
}

// TestListedAndNotRead: a row that was not there when its page was read counts
// as deleted. Should it be there at the publication all the same, it is neither
// gone nor late, and the day is read again.
func TestListedAndNotRead(t *testing.T) {
	f := newPackFixture(t)
	ids := f.seed(t, 12)
	move := func(id, by string) error {
		_, err := f.pool.Exec(context.Background(), `UPDATE context_call_archive SET created_at = created_at + $2::interval WHERE id = $1::uuid`, id, by)
		return err
	}
	rounds := 0
	res := f.pack(t, testHooks{after: func(n int, _ attempt) error {
		switch {
		case n == 0 && rounds == 0: // the page of the first tenant's rows is read, the second's is not
			rounds++
			return move(ids[1], "-1 hour") // before the first row of its page
		case n == 4 && rounds == 1:
			rounds++
			return move(ids[1], "1 hour")
		}
		return nil
	}})
	f.packed(t, res, nil)
	if rounds != 2 || res.Run.Attempts != 2 || res.Rows != 12 || res.LateRows != 0 {
		t.Errorf("%+v", res)
	}
}

// TestScopeMovesWhilePacked: a deletion goes by the owner a file gives a scope.
// One that gets another owner while the day is packed has the new one in the
// file.
func TestScopeMovesWhilePacked(t *testing.T) {
	f := newPackFixture(t)
	f.seed(t, 12)
	once := true
	res := f.pack(t, testHooks{after: func(n int, _ attempt) error {
		if n == 5 && once {
			once = false
			_, err := f.pool.Exec(context.Background(), `UPDATE context_tenant_scopes SET tenant_id = $1::uuid WHERE scope = 'pk-a'`, f.b)
			return err
		}
		return nil
	}})
	if idx := f.packed(t, res, nil); res.Run.Attempts != 2 || idx.Tenants[f.a] != 0 || idx.Tenants[f.b] != 8 {
		t.Errorf("%+v, tenants %v", res, idx.Tenants)
	}
}

// TestEveryRowDeletedWhilePacked: nothing is left to pack.
func TestEveryRowDeletedWhilePacked(t *testing.T) {
	f := newPackFixture(t)
	f.seed(t, 6)
	_, err := Pack(context.Background(), f.options(testHooks{after: func(n int, _ attempt) error {
		if n == 2 {
			for _, scope := range []string{"pk-a", "pk-b", "pk-gone"} {
				f.clear(t, scope)
			}
		}
		return nil
	}}), packDay)
	var no *Refusal
	if !errors.As(err, &no) || !strings.Contains(err.Error(), "were deleted") {
		t.Errorf("%v", err)
	}
	f.takeOwed(t, 1)
	f.nothingPacked(t)
}

// TestLateRows: rows that come after the file was read stay in the table, and
// the catalog says that the day has them: they are its next part, which no run
// writes yet. A deletion does not take that row for a file.
func TestLateRows(t *testing.T) {
	f := newPackFixture(t)
	f.seed(t, 12)
	var late []string
	h := testHooks{after: func(n int, _ attempt) error {
		if n == 2 {
			late = []string{f.row(t, packDay.Add(23*time.Hour), 1), f.row(t, packDay.Add(time.Hour), 4), f.row(t, packDay.Add(20*time.Hour), 2)}
		}
		return nil
	}}
	res := f.pack(t, h)
	f.packed(t, res, nil, late...)
	if res.Rows != 12 || res.Run.Attempts != 1 {
		t.Errorf("%+v", res)
	}
	var first, last time.Time
	var part int
	if err := f.pool.QueryRow(context.Background(), `SELECT first_row, last_row, part FROM context_call_archive_cold WHERE state = 'packing' AND attempt IS NULL`).Scan(&first, &last, &part); err != nil {
		t.Fatal(err)
	}
	if !first.Equal(packDay.Add(time.Hour)) || !last.Equal(packDay.Add(23*time.Hour)) || part != 2 {
		t.Errorf("late rows from %s to %s in part %d", first, last, part)
	}
	if again := f.pack(t, testHooks{}); !again.AlreadyPacked || again.LateRows != 3 {
		t.Errorf("asked again: %+v", again)
	}
	f.packed(t, res, nil, late...)
	if res := f.clear(t, "pk-b"); res.Rows != 6 || res.ColdArchives.Matched != 1 {
		t.Errorf("a deletion names %+v, want the one file", res.ColdArchives)
	}
}

// TestDeletionNamesThePackedFile: what is deleted after the publication is
// still in the file, and an order says so, by blocks and by scope.
func TestDeletionNamesThePackedFile(t *testing.T) {
	f := newPackFixture(t)
	f.seed(t, 12)
	res := f.pack(t, testHooks{})
	q := store.PurgeQuery{Scope: "pk-a", AllTenants: true, Stamp: store.APIStamp(uuid.NewString(), "pk")}
	dry, err := store.PurgeScope(context.Background(), f.pool, q)
	if err != nil {
		t.Fatal(err)
	}
	q.ConfirmBlocks = &dry.Counted.Blocks
	purged, err := store.PurgeScope(context.Background(), f.pool, q)
	if err != nil {
		t.Fatal(err)
	}
	if dry.ColdArchives.Matched != 1 || purged.ColdArchives.Matched != 1 || purged.ColdArchives.Pending != 1 {
		t.Errorf("the purge: dry %+v, run %+v", dry.ColdArchives, purged.ColdArchives)
	}
	if cleared := f.clear(t, "pk-b"); cleared.Rows != 4 || cleared.ColdArchives.Matched != 1 {
		t.Errorf("the clear: %+v %+v", cleared, cleared.ColdArchives)
	}
	report, err := store.ReportCallArchive(context.Background(), f.pool, store.ArchiveQuestion{BlockIDs: []string{f.blockA}, Scopes: []string{"pk-b"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Files) != 1 || report.Files[0].ID != res.ID || report.Erasure != 1 || len(report.Files[0].Erasures) != 2 {
		t.Errorf("report %+v", report)
	}
}

// TestEveryDeletionNamesThePackedFile: by a tenant, by a name nobody owns, and
// with the tenant itself, the owners are found in the form the packer writes
// them.
func TestEveryDeletionNamesThePackedFile(t *testing.T) {
	stamp := store.APIStamp(uuid.NewString(), "pk")
	for name, run := range map[string]func(ctx context.Context, f *packFixture) (*store.ColdArchives, store.ArchiveQuestion, error){
		"a clear of a tenant": func(ctx context.Context, f *packFixture) (*store.ColdArchives, store.ArchiveQuestion, error) {
			res, err := store.ClearCallArchive(ctx, f.pool, store.ArchiveClear{TenantID: f.b, Scopes: []string{"pk-b"}, Stamp: stamp})
			return res.ColdArchives, store.ArchiveQuestion{TenantIDs: []string{f.b}}, err
		},
		"a clear of a scope nobody owns": func(ctx context.Context, f *packFixture) (*store.ColdArchives, store.ArchiveQuestion, error) {
			res, err := store.ClearCallArchive(ctx, f.pool, store.ArchiveClear{Scopes: []string{"pk-gone"}, Stamp: stamp})
			return res.ColdArchives, store.ArchiveQuestion{Scopes: []string{"pk-gone"}}, err
		},
		"the delete of a tenant": func(ctx context.Context, f *packFixture) (*store.ColdArchives, store.ArchiveQuestion, error) {
			err := store.PruneTenant(ctx, f.pool, f.a, stamp)
			return store.TenantColdArchives(ctx, f.pool, f.a), store.ArchiveQuestion{TenantIDs: []string{f.a}}, err
		},
	} {
		f := newPackFixture(t)
		f.seed(t, 12)
		res := f.pack(t, testHooks{})
		reached, q, err := run(context.Background(), f)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if reached == nil || reached.Matched != 1 || reached.Pending != 1 {
			t.Errorf("%s names %+v, want the one file", name, reached)
		}
		report, err := store.ReportCallArchive(context.Background(), f.pool, q)
		if err != nil {
			t.Fatal(err)
		}
		if len(report.Files) != 1 || report.Files[0].ID != res.ID || report.Erasure != 1 {
			t.Errorf("%s: report %+v", name, report)
		}
	}
}

// The two locks.

// TestPublicationWaitsForADeletion: a deletion that has looked for its rows
// and has not ended comes first; the rows it takes are not in the file.
func TestPublicationWaitsForADeletion(t *testing.T) {
	f := newPackFixture(t)
	ids := f.seed(t, 12)
	ctx := context.Background()
	tx, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	// The deletion in the order of the product (store, holdEraseLock).
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock_shared(hashtext('ctx:archive-erase'), 0)`); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `DELETE FROM context_call_archive WHERE id = $1::uuid`, ids[5]); err != nil {
		t.Fatal(err)
	}
	done := make(chan *Result, 1)
	go func() { done <- f.pack(t, testHooks{}) }()
	until(t, "the publication waits", func() bool { return testdb.EraseLockWaiters(t, f.pool) == 1 })
	if got := f.catalog(t); len(got) != 1 || !strings.Contains(got[0], "packing attempt") {
		t.Errorf("while the deletion runs: %q", got)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	res := <-done
	f.packed(t, res, nil)
	if res.Rows != 11 || res.Run.Attempts != 2 {
		t.Errorf("%+v", res)
	}
}

// TestDeletionWaitsForThePublication: a deletion that asks while the file is
// being published waits, and then names it.
func TestDeletionWaitsForThePublication(t *testing.T) {
	f := newPackFixture(t)
	f.seed(t, 12)
	ctx := context.Background()
	inside, goOn := make(chan struct{}), make(chan struct{})
	packed := make(chan *Result, 1)
	go func() {
		packed <- f.pack(t, testHooks{publishing: func() { close(inside); <-goOn }})
	}()
	<-inside
	cleared := make(chan store.ArchiveCleared, 1)
	go func() { cleared <- f.clear(t, "pk-b") }()
	until(t, "the deletion waits", func() bool { return testdb.EraseLockWaiters(t, f.pool) == 1 })
	// An insert into the day does not.
	insert, cancel := context.WithTimeout(ctx, record.LockWait)
	defer cancel()
	if _, err := f.pool.Exec(insert, `INSERT INTO context_call_archive (created_at, pipeline, scopes) VALUES ($1, 'late', '{pk-a}')`, packDay.Add(time.Hour)); err != nil {
		t.Errorf("an insert beside the publication: %v", err)
	}
	close(goOn)
	res := <-packed
	if gone := <-cleared; gone.Rows != 4 || gone.ColdArchives == nil || gone.ColdArchives.Matched != 1 {
		t.Errorf("the deletion: %+v %+v", gone, gone.ColdArchives)
	}
	var named string
	if err := f.pool.QueryRow(ctx, `SELECT archive_id::text FROM context_call_archive_erasure_targets`).Scan(&named); err != nil || named != res.ID {
		t.Errorf("the order names %s, the file is %s (%v)", named, res.ID, err)
	}
	if res.Rows != 12 {
		t.Errorf("%+v", res)
	}
}

// TestPublicationStepsAside: behind a deletion that runs for long, the
// publication does not hold up the others: it gives its place in the queue up,
// and asks again.
func TestPublicationStepsAside(t *testing.T) {
	f := newPackFixture(t)
	f.seed(t, 12)
	ctx := context.Background()
	long, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = long.Rollback(ctx) }()
	if _, err := long.Exec(ctx, `SELECT pg_advisory_xact_lock_shared(hashtext('ctx:archive-erase'), 0)`); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	pack := func(h testHooks) {
		_, err := Pack(ctx, f.options(h), packDay)
		done <- err
	}
	go pack(testHooks{})
	until(t, "the publication waits", func() bool { return testdb.EraseLockWaiters(t, f.pool) == 1 })
	began := time.Now()
	f.clear(t, "pk-b") // queued behind it
	if waited := time.Since(began); waited > 2*record.LockWait {
		t.Errorf("a deletion waited %s behind the publication", waited)
	}
	// The day took less than that to pack, so there is little to lose.
	var no *Refusal
	if err := <-done; !errors.As(err, &no) || !strings.Contains(no.Reason, "a deletion of archive rows has been running") {
		t.Errorf("the publication: %v", err)
	}
	f.takeOwed(t, 1)
	f.nothingPacked(t)

	// With more work to lose it goes on asking until the deletion is over.
	go pack(testHooks{after: func(n int, _ attempt) error {
		if n == 2 {
			time.Sleep(record.LockWait + time.Second)
		}
		return nil
	}})
	until(t, "the publication waits", func() bool { return testdb.EraseLockWaiters(t, f.pool) == 1 })
	// One transaction of another deletion goes through when it has stepped aside.
	if _, err := f.pool.Exec(ctx, `SELECT pg_advisory_xact_lock_shared(hashtext('ctx:archive-erase'), 0)`); err != nil {
		t.Fatal(err)
	}
	until(t, "the publication asks again", func() bool { return testdb.EraseLockWaiters(t, f.pool) == 1 })
	if err := long.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Errorf("once the deletion is over: %v", err)
	}
}

// Two instances.

// TestOneRunAtATime: while an instance packs, another is told so.
func TestOneRunAtATime(t *testing.T) {
	f := newPackFixture(t)
	f.seed(t, 12)
	other, err := pgxpool.New(context.Background(), f.dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	asked := 0
	res := f.pack(t, testHooks{after: func(n int, _ attempt) error {
		o := f.options(testHooks{})
		o.Pool = other
		_, err := Pack(context.Background(), o, packDay)
		var no *Refusal
		if !errors.As(err, &no) || !strings.Contains(no.Reason, "is at work already, here or by another instance") {
			t.Errorf("at step %d the other instance: %v", n, err)
		}
		asked++
		return nil
	}})
	if asked != 7 {
		t.Errorf("asked %d times", asked)
	}
	f.packed(t, res, nil)
	if !f.runLockFree(t) {
		t.Error("the run lock is still held")
	}
}

// TestLostLock: an instance that loses the connection with its lock stops, the
// other one packs, and nothing the first still does publishes or damages
// anything.
func TestLostLock(t *testing.T) {
	for _, at := range []int{1, 2, 3, 4, 5} {
		f := newPackFixture(t)
		f.seed(t, 12)
		ctx := context.Background()
		other, err := pgxpool.New(ctx, f.dsn)
		if err != nil {
			t.Fatal(err)
		}
		var res *Result
		_, err = Pack(ctx, f.options(testHooks{after: func(n int, a attempt) error {
			if n != at {
				return nil
			}
			var dead bool
			if err := f.pool.QueryRow(ctx, `SELECT pg_terminate_backend(pid) FROM pg_locks WHERE locktype = 'advisory' AND objsubid = 2 AND classid = hashtext('ctx:archive-cold-run')::oid`).Scan(&dead); err != nil || !dead {
				t.Errorf("the lock's connection: %v %v", dead, err)
			}
			until(t, "the lock is free", func() bool { return f.runLockFree(t) })
			o := f.options(testHooks{})
			o.Pool = other
			if res, err = Pack(ctx, o, packDay); err != nil {
				t.Errorf("the other instance: %v", err)
			}
			// The first goes on as if it had not noticed: its own attempt is
			// not in the catalog any more.
			r := &run{Options: f.options(testHooks{}), place: &place{id: storeID(t, f.pool)}, start: packDay, end: packDay.AddDate(0, 0, 1)}
			if err := enterIndex(ctx, f.pool, a, &arcfile.Index{File: arcfile.File{SHA256: strings.Repeat("0", 64)}}); !errors.Is(err, errSuperseded) {
				t.Errorf("its index: %v", err)
			}
			if _, err := r.publishOnce(ctx, a, &arcfile.Index{}, nil); !errors.Is(err, errSuperseded) {
				t.Errorf("its publication: %v", err)
			}
			return nil
		}}), packDay)
		if err == nil || !strings.Contains(err.Error(), "the run lock is lost") {
			t.Errorf("lost at step %d: %v", at, err)
		}
		f.packed(t, res, nil)
		other.Close()
	}
}

func storeID(t testing.TB, pool *pgxpool.Pool) (id string) {
	t.Helper()
	if err := pool.QueryRow(context.Background(), `SELECT id::text FROM context_call_archive_stores`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

// TestAttemptIsAskedFor: an archive whose catalog row names another attempt is
// that one's to publish.
func TestAttemptIsAskedFor(t *testing.T) {
	// After step 4 the index is not in the catalog row yet, after step 5 it is.
	for at, rows := range map[int]string{4: "?", 5: "12"} {
		testAttemptIsAskedFor(t, at, rows)
	}
}

func testAttemptIsAskedFor(t *testing.T, at int, rows string) {
	f := newPackFixture(t)
	f.seed(t, 12)
	_, err := Pack(context.Background(), f.options(testHooks{after: func(n int, a attempt) error {
		if n != at {
			return nil
		}
		_, err := f.pool.Exec(context.Background(), `UPDATE context_call_archive_cold SET attempt = gen_random_uuid() WHERE id = $1::uuid`, a.archive)
		return err
	}}), packDay)
	if !errors.Is(err, errSuperseded) {
		t.Errorf("%v", err)
	}
	if got := f.catalog(t); !slices.Equal(got, []string{"archive p1 g0 packing attempt rows=" + rows}) {
		t.Errorf("the other attempt's row after step %d: %q", at, got)
	}
	if got := f.files(t); len(got) > 0 {
		t.Errorf("its own files stayed: %q", got)
	}
}

// TestLostAnswerToTheCommit: the publication went through and its answer did
// not. The run finds it in the catalog, and does not take its file away.
func TestLostAnswerToTheCommit(t *testing.T) {
	f := newPackFixture(t)
	f.seed(t, 12)
	res := f.pack(t, testHooks{after: func(n int, _ attempt) error {
		if n == 6 {
			return fmt.Errorf("commit: %w", io.ErrUnexpectedEOF)
		}
		return nil
	}})
	f.packed(t, res, nil)
}

// cutConn is a connection that, once armed, lets the next COMMIT through and
// ends before its answer.
type cutConn struct {
	net.Conn
	armed *atomic.Bool
	cut   atomic.Bool
}

func (c *cutConn) Write(b []byte) (int, error) {
	if bytes.Contains(b, []byte("commit\x00")) && c.armed.CompareAndSwap(true, false) {
		c.cut.Store(true)
	}
	return c.Conn.Write(b)
}

func (c *cutConn) Read(b []byte) (int, error) {
	n, err := c.Conn.Read(b)
	if c.cut.Load() {
		_ = c.Close()
		return 0, io.ErrUnexpectedEOF
	}
	return n, err
}

// TestConnectionEndsAtTheCommit is the same on the wire: the server has
// committed and the connection is gone.
func TestConnectionEndsAtTheCommit(t *testing.T) {
	f := newPackFixture(t)
	f.seed(t, 12)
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
	o := f.options(testHooks{publishing: func() { armed.Store(true) }})
	o.Pool = pool
	res, err := Pack(context.Background(), o, packDay)
	if err != nil || armed.Load() || res.Run == nil {
		t.Fatalf("%+v %v (armed: %v)", res, err, armed.Load())
	}
	f.packed(t, res, nil)
}

// TestClearingBesideThePublication: whoever clears a stopped attempt waits for
// a publication of it that has not ended, and then leaves its file alone.
func TestClearingBesideThePublication(t *testing.T) {
	f := newPackFixture(t)
	f.seed(t, 12)
	ctx := context.Background()
	cleared := make(chan error, 1)
	res := f.pack(t, testHooks{publishing: func() {
		d, err := openDirectory(f.dir)
		if err != nil {
			t.Error(err)
			return
		}
		p := &place{disk: d, id: storeID(t, f.pool)}
		go func() { cleared <- (&run{Options: f.options(testHooks{}), start: packDay}).clearStopped(ctx, p) }()
		until(t, "the clearing waits for the attempt's row", func() bool {
			var n int
			if err := f.pool.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock' AND query LIKE '%FOR UPDATE%'`).Scan(&n); err != nil {
				t.Fatal(err)
			}
			return n == 1
		})
	}})
	if err := <-cleared; err != nil {
		t.Error(err)
	}
	f.packed(t, res, nil)
}

// TestClearedHalfway: a run that clears an attempt and fails before its own end
// has removed the files and left the catalog row. The attempt does not publish
// a file that is not there.
func TestClearedHalfway(t *testing.T) {
	f := newPackFixture(t)
	f.seed(t, 12)
	_, err := Pack(context.Background(), f.options(testHooks{after: func(n int, _ attempt) error {
		if n != 5 {
			return nil
		}
		d, err := openDirectory(f.dir)
		if err != nil {
			return err
		}
		p := &place{disk: brokenDisk{d, "sync names", new([]string)}, id: storeID(t, f.pool)}
		if err := (&run{Options: f.options(testHooks{}), start: packDay}).clearStopped(context.Background(), p); err == nil {
			t.Error("the clearing did not fail")
		}
		return nil
	}}), packDay)
	if !errors.Is(err, errSuperseded) {
		t.Errorf("%v", err)
	}
	f.takeOwed(t, 1)
	f.nothingPacked(t)
}

// TestStoppedRun: a run that is told to stop, at a shutdown, takes back what it
// has written.
func TestStoppedRun(t *testing.T) {
	f := newPackFixture(t)
	f.seed(t, 12)
	for at := range 6 {
		ctx, cancel := context.WithCancel(context.Background())
		_, err := Pack(ctx, f.options(testHooks{after: func(n int, _ attempt) error {
			if n == at {
				cancel()
				return ctx.Err()
			}
			return nil
		}}), packDay)
		if !errors.Is(err, context.Canceled) {
			t.Errorf("stopped at step %d: %v", at, err)
		}
		f.takeOwed(t, 1)
		f.nothingPacked(t)
		if !f.runLockFree(t) {
			t.Error("the run lock is still held")
		}
	}
}

// TestEraseLockIsOneLock: the publication and the deletions of internal/store
// ask for the same lock, and the run lock is another.
func TestEraseLockIsOneLock(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	if record.EraseLockSQL != testdb.HoldEraseLock {
		t.Errorf("the publication asks with %q", record.EraseLockSQL)
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, record.EraseLockSQL); err != nil {
		t.Fatal(err)
	}
	var got bool
	if err := pool.QueryRow(ctx, `SELECT pg_try_advisory_lock_shared(hashtext('ctx:archive-erase'), 0)`).Scan(&got); err != nil || got {
		t.Errorf("the shared side beside the publication: %v %v", got, err)
	}
	conn, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	if err := conn.QueryRow(ctx, tryRunLockSQL).Scan(&got); err != nil || !got {
		t.Errorf("the run lock beside the erase lock: %v %v", got, err)
	}
	if _, err := conn.Exec(ctx, releaseRunLockSQL); err != nil {
		t.Error(err)
	}
}

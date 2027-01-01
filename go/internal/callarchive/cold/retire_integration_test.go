//go:build integration

package cold

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/instances"
	"github.com/GottZ/ctx/internal/store"
)

func (f *packFixture) retired(t *testing.T) (n int) {
	t.Helper()
	if err := f.pool.QueryRow(context.Background(), `SELECT count(*) FROM context_call_archive_stores WHERE retired_at IS NOT NULL`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// called is a session of another ctxd, named so.
func (f *packFixture) called(t *testing.T, name string) (end func()) {
	t.Helper()
	c := f.pool.Config().ConnConfig.Copy()
	c.RuntimeParams["application_name"] = name
	conn, err := pgx.ConnectConfig(context.Background(), c)
	if err != nil {
		t.Fatal(err)
	}
	return func() { _ = conn.Close(context.Background()) }
}

// TestAPlaceInUseIsNotRetired (#698, W1, point e): a place is needed while the catalog has
// rows in a file of it, wherever that file is now, a file with deleted rows to remove, a
// run that was stopped, or a ctxd with a directory. The refusal names what it is, and
// nothing is changed.
func TestAPlaceInUseIsNotRetired(t *testing.T) {
	ctx := context.Background()
	for name, c := range map[string]struct {
		prepare func(t *testing.T, f *packFixture)
		right   func(u store.ArchiveStoreUse) bool
		says    string
	}{
		"a packed file": {func(t *testing.T, f *packFixture) { f.pack(t, testHooks{}) }, func(u store.ArchiveStoreUse) bool {
			return len(u.Files) == 1 && u.Files[0].State == "packed" && u.Files[0].Day.Equal(packDay) && strings.HasPrefix(u.Files[0].File, "2026-12-10.p1.g1.") && u.OrdersOpen == 0
		}, "it has 1 files, for which 0 erasure orders are open"},
		"a cold file": {func(t *testing.T, f *packFixture) { f.pack(t, testHooks{}); f.drop(t, testHooks{}) }, func(u store.ArchiveStoreUse) bool {
			return len(u.Files) == 1 && u.Files[0].State == "cold"
		}, "it has 1 files"},
		"a cold file that is put away": {func(t *testing.T, f *packFixture) {
			f.pack(t, testHooks{})
			f.drop(t, testHooks{})
			if files, err := store.SetArchiveFilesOffline(ctx, f.pool, "", &packDay, "tape 3"); err != nil || len(files) != 1 {
				t.Fatal(files, err)
			}
		}, func(u store.ArchiveStoreUse) bool { return len(u.Files) == 1 && u.Files[0].Copy == copyOffline }, "it has 1 files"},
		"a file that is missing": {func(t *testing.T, f *packFixture) {
			f.pack(t, testHooks{})
			f.exec(t, `UPDATE context_call_archive_copies SET state = 'missing'`)
		}, func(u store.ArchiveStoreUse) bool { return len(u.Files) == 1 && u.Files[0].Copy == "missing" }, "it has 1 files"},
		"an open order": {func(t *testing.T, f *packFixture) { f.pack(t, testHooks{}); f.clear(t, "pk-a") }, func(u store.ArchiveStoreUse) bool {
			return len(u.Files) == 1 && u.OrdersOpen > 0
		}, "erasure orders are open"},
		"a replaced file that is still there": {func(t *testing.T, f *packFixture) {
			f.pack(t, testHooks{})
			f.exec(t, `UPDATE context_call_archive_cold SET state = 'empty'`)
			f.exec(t, `UPDATE context_call_archive_copies SET state = 'replaced'`)
		}, func(u store.ArchiveStoreUse) bool { return len(u.Files) == 1 && u.Files[0].Copy == "replaced" }, "it has 1 files"},
		"a packing that was stopped": {func(t *testing.T, f *packFixture) {
			f.stopped(t)
		}, func(u store.ArchiveStoreUse) bool { return len(u.Attempts) == 1 && u.Attempts[0].Day.Equal(packDay) }, "1 runs over its files were stopped"},
		"a rewrite that was stopped": {func(t *testing.T, f *packFixture) {
			f.pack(t, testHooks{})
			f.exec(t, `UPDATE context_call_archive_cold SET attempt = gen_random_uuid()`)
		}, func(u store.ArchiveStoreUse) bool { return len(u.Files) == 1 && len(u.Attempts) == 1 }, "were stopped"},
		"another ctxd with a directory": {func(t *testing.T, f *packFixture) {
			t.Cleanup(f.called(t, "ctxd dBCD2345 v217 env="))
		}, func(u store.ArchiveStoreUse) bool { return len(u.Instances) == 1 }, "1 ctxd have archive.cold_dir, or do not say whether they have (ctxd dBCD2345 (pid"},
		"a ctxd that does not say": {func(t *testing.T, f *packFixture) {
			t.Cleanup(f.called(t, "ctxd ABCD2345 v217 env="))
		}, func(u store.ArchiveStoreUse) bool { return len(u.Instances) == 1 }, "does not say whether it has one"},
		"a ctxd that does not say, under a name of its operator's": {func(t *testing.T, f *packFixture) {
			t.Cleanup(f.called(t, "ctxd ABCD2345 v217 env= -"))
		}, func(u store.ArchiveStoreUse) bool { return len(u.Instances) == 1 }, "does not say whether it has one"},
		"a run at work": {func(t *testing.T, f *packFixture) {
			_, unlock, err := lockRun(ctx, f.pool)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(unlock)
		}, nil, store.ErrArchiveRunAtWork.Error()},
	} {
		t.Run(name, func(t *testing.T) {
			f := newPackFixture(t)
			f.seed(t, 4)
			if _, err := Tidy(ctx, f.options(testHooks{})); err != nil { // the start of ctxd: the place is entered
				t.Fatal(err)
			}
			c.prepare(t, f)
			before := strings.Join(f.catalog(t), "\n")
			_, err := store.RetireArchiveStore(ctx, f.pool, f.dir)
			var used *store.StoreInUseError
			if err == nil || !strings.Contains(err.Error(), c.says) || errors.As(err, &used) != (c.right != nil) || used != nil && !c.right(used.Use) {
				t.Errorf("%v, %+v", err, used)
			}
			if after := strings.Join(f.catalog(t), "\n"); f.retired(t) != 0 || after != before {
				t.Errorf("%d retired, the catalog %q, before %q", f.retired(t), after, before)
			}
		})
	}
}

// TestAPlaceIsRetired: with nothing left there the command goes through, and it alone
// makes days leave without a file again. A place nobody knows is none. The directory of a
// retired place is not taken again, and an instance that has it keeps its days.
func TestAPlaceIsRetired(t *testing.T) {
	ctx := context.Background()
	for name, p := range due(t) {
		t.Run(name, func(t *testing.T) {
			f := newPackFixture(t)
			f.seed(t, 4)
			f.alone(t)
			if _, err := Tidy(ctx, f.options(testHooks{})); err != nil {
				t.Fatal(err)
			}
			table := f.table(t)
			t.Cleanup(f.called(t, "ctxd nBCD2345 v218 env=")) // a ctxd that has none holds nothing up
			// No directory at this instance: a setting that is gone switches nothing off.
			if s := f.janitor(t, false, p); s.DaysKept != 1 || f.table(t) != table {
				t.Errorf("the catalog knows a place: %+v", s)
			}
			if _, err := store.RetireArchiveStore(ctx, f.pool, "/elsewhere"); !errors.Is(err, store.ErrNoSuchStore) || f.retired(t) != 0 {
				t.Errorf("a place nobody knows: %v", err)
			}
			at, err := store.RetireArchiveStore(ctx, f.pool, f.dir)
			if err != nil || time.Since(at).Abs() > time.Minute || f.retired(t) != 1 {
				t.Fatalf("%v %v", at, err)
			}
			if _, err := store.RetireArchiveStore(ctx, f.pool, f.dir); !errors.Is(err, store.ErrNoSuchStore) {
				t.Errorf("retired twice: %v", err)
			}
			if _, err := Pack(ctx, f.options(testHooks{}), packDay); err == nil || !strings.Contains(err.Error(), "the catalog has retired "+f.dir+": give this instance a new, empty directory") {
				t.Errorf("packing into a retired place: %v", err)
			}
			f.takeOwed(t, 1)
			if s := f.janitor(t, true, p); s.DaysKept != 1 || f.table(t) != table {
				t.Errorf("an instance that has the directory: %+v", s)
			}
			if s := f.janitor(t, false, p); s.DaysKept != 0 || s.ChunksDropped != 1 || len(f.dayIDs(t)) != 0 {
				t.Errorf("no directory any more: %+v", s)
			}
		})
	}
}

// TestADirectoryIsEnteredAtTheStart: the first run of the janitor enters the directory in
// the catalog, so an instance without one keeps its days, also while this one is down.
// Stopped between the marker and the entry it is entered by the next one, under the same
// id. A directory that is refused is none, and says so.
func TestADirectoryIsEnteredAtTheStart(t *testing.T) {
	ctx := context.Background()
	f := newPackFixture(t)
	f.seed(t, 4)
	f.alone(t)
	places := func() (n int) {
		if err := f.pool.QueryRow(ctx, `SELECT count(*) FROM context_call_archive_stores WHERE place = $1`, f.dir).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if err := os.Chmod(f.dir, 0o755); err != nil { //nolint:gosec // G302: the refusal is what is tested
		t.Fatal(err)
	}
	if _, err := Tidy(ctx, f.options(testHooks{})); err == nil || places() != 0 {
		t.Errorf("a directory that everybody can read: %v, %d places", err, places())
	}
	if err := os.Chmod(f.dir, 0o700); err != nil { //nolint:gosec // G302: a directory
		t.Fatal(err)
	}
	for range 2 {
		if kept, err := Tidy(ctx, f.options(testHooks{})); err != nil || kept == nil || places() != 1 {
			t.Fatalf("%v %v, %d places", kept, err, places())
		}
	}
	// Stopped before the entry: the marker is there, and the catalog knows nothing.
	marker, err := os.ReadFile(filepath.Join(f.dir, markerName))
	if err != nil {
		t.Fatal(err)
	}
	f.exec(t, `DELETE FROM context_call_archive_stores`)
	if _, err := Tidy(ctx, f.options(testHooks{})); err != nil || places() != 1 {
		t.Errorf("behind a stopped run: %v, %d places", err, places())
	}
	if again, err := os.ReadFile(filepath.Join(f.dir, markerName)); err != nil || string(again) != string(marker) {
		t.Errorf("another marker: %s (%v)", again, err)
	}
	table := f.table(t)
	for name, p := range due(t) {
		if s := f.janitor(t, false, p); s.DaysKept != 1 || f.table(t) != table || !strings.Contains(s.KeptDays[0].Reason, store.RetireCommand(f.dir)) {
			t.Errorf("%s, an instance without a directory: %+v", name, s)
		}
	}
}

// TestADayGoesByItsFileAlone: the day that stays goes once it is packed, whoever's janitor
// it is that has the directory, and none of its rows is lost.
func TestADayGoesByItsFileAlone(t *testing.T) {
	for name, p := range due(t) {
		t.Run(name, func(t *testing.T) {
			f := newPackFixture(t)
			ids := f.seed(t, 4)
			f.alone(t)
			if s := f.janitor(t, true, p); s.DaysKept != 1 || len(f.dayIDs(t)) != len(ids) || !strings.Contains(s.KeptDays[0].Reason, store.PackCommand(packDay)) {
				t.Errorf("before it is packed: %+v", s)
			}
			f.throughAFile(t, p, ids)
		})
	}
}

// TestThisCtxdHasADirectory: the instance that is asked counts as well. It is a process of its
// own, because a name from instances.NameSessions stays for as long as the process runs, and a
// test that stands for a child of ctxd (TestAPlaceStaysForACtxdThatCameSince) is to have none.
func TestThisCtxdHasADirectory(t *testing.T) {
	const childDSN = "NAMED_CHILD_DSN"
	if dsn := os.Getenv(childDSN); dsn != "" {
		instances.NameSessions(217, nil, true)
		pool := must(pgxpool.New(context.Background(), dsn))
		defer pool.Close()
		if have, err := instances.ArchiveDirs(context.Background(), pool); err != nil || len(have) != 1 || have[0] != "the ctxd that answers" {
			t.Errorf("%q %v", have, err)
		}
		return
	}
	f := newPackFixture(t)
	cmd := exec.Command(os.Args[0], "-test.run=^TestThisCtxdHasADirectory$", "-test.v") //nolint:gosec // G204: the test binary itself
	cmd.Env = append(os.Environ(), childDSN+"="+f.dsn, "PGAPPNAME=")
	if out, err := cmd.CombinedOutput(); err != nil || !strings.Contains(string(out), "--- PASS: TestThisCtxdHasADirectory") {
		t.Errorf("%v\n%s", err, out)
	}
}

// TestAPlaceMoves: the marker says whose the directory is and which place, and its path
// does not: a directory that was moved is the same place, and its files are dropped by.
func TestAPlaceMoves(t *testing.T) {
	f := newPackFixture(t)
	ids := f.seed(t, 4)
	f.pack(t, testHooks{})
	moved := f.dir + "-moved"
	if err := os.Rename(f.dir, moved); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(moved) })
	f.dir = moved
	if res := f.drop(t, testHooks{}); res.State != "cold" {
		t.Errorf("%+v", res)
	}
	f.once(t, ids)
}

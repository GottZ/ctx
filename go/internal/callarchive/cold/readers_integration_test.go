//go:build integration

package cold

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/callarchive/arcfile"
	"github.com/GottZ/ctx/internal/callarchive/export"
	"github.com/GottZ/ctx/internal/testdb"
)

// readWriter runs fn before the n-th write.
type readWriter struct {
	bytes.Buffer
	n  int
	fn func()
}

func (w *readWriter) Write(p []byte) (int, error) {
	if w.n--; w.n == 0 {
		w.fn()
	}
	return w.Buffer.Write(p)
}

// showable gives the rows headers in the form the recorder writes.
func (f *packFixture) showable(t testing.TB) {
	t.Helper()
	f.exec(t, `UPDATE context_call_archive SET headers = '{"X-A": ["a\u2028b"]}'`)
}

// exported are the ids of an export, listed those of a listing.
func exported(t testing.TB, data []byte) (ids []string) {
	t.Helper()
	if _, err := arcfile.Read(bytes.NewReader(data), arcfile.ReaderOptions{}, func(r *arcfile.Row) error { ids = append(ids, r.ID()); return nil }); err != nil {
		t.Fatal(err)
	}
	return ids
}

func listed(text string) (ids []string) {
	for line := range strings.Lines(text) {
		_, id, _ := strings.Cut(line, " id=")
		ids = append(ids, id[:36])
	}
	return ids
}

// TestReadersInTheMiddleOfADrop: a reader that comes while the dropping
// transaction has the day, with the chunk gone and the late rows set aside, waits
// for its end and has every row, whether it only begins or is on its way.
func TestReadersInTheMiddleOfADrop(t *testing.T) {
	for name, n := range map[string]int{"at the start": 0, "on the way": 3} {
		for reader, read := range map[string]func(f *packFixture, w *readWriter) ([]string, error){
			"export": func(f *packFixture, w *readWriter) ([]string, error) {
				o := export.Options{IncludeCredentials: true, BatchSize: 2, ColdDir: f.dir}
				o.File.FrameBytes = 1
				_, err := export.Export(context.Background(), f.pool, w, o)
				if err != nil {
					return nil, err
				}
				return exported(t, w.Bytes()), nil
			},
			"show": func(f *packFixture, w *readWriter) ([]string, error) {
				_, err := export.Show(context.Background(), f.pool, w, export.Options{IncludeCredentials: true, BatchSize: 2, ColdDir: f.dir}, export.ShowOptions{})
				return listed(w.String()), err
			},
		} {
			t.Run(reader+" "+name, func(t *testing.T) {
				f := newPackFixture(t)
				f.seed(t, 12)
				f.showable(t)
				f.pack(t, testHooks{})
				for i := range 6 {
					f.row(t, packDay.Add(time.Duration(4*i+1)*time.Hour), i)
				}
				f.exec(t, `UPDATE context_call_archive SET headers = NULL WHERE headers->>'x' IS NOT NULL`)
				var want []string
				if err := f.pool.QueryRow(context.Background(), `SELECT array_agg(id::text ORDER BY id) FROM context_call_archive`).Scan(&want); err != nil {
					t.Fatal(err)
				}
				within, dropped := make(chan struct{}), make(chan error, 1)
				drop := func() {
					go func() {
						_, err := Drop(context.Background(), f.options(testHooks{dropped: func(n int, _ pgx.Tx) error {
							if n == 5 {
								close(within)
								time.Sleep(300 * time.Millisecond) // the reader asks now
							}
							return nil
						}}), packDay)
						dropped <- err
					}()
					<-within
				}
				if n == 0 {
					drop()
				}
				// Another default than READ COMMITTED must not let it see the archive as it
				// was before it waited.
				cfg := f.pool.Config()
				cfg.ConnConfig.RuntimeParams["default_transaction_isolation"] = "repeatable read"
				reader, err := pgxpool.NewWithConfig(context.Background(), cfg)
				if err != nil {
					t.Fatal(err)
				}
				defer reader.Close()
				of := *f
				of.pool = reader
				got, err := read(&of, &readWriter{n: n, fn: drop})
				if err != nil {
					t.Fatal(err)
				}
				if err := <-dropped; err != nil {
					t.Fatal(err)
				}
				slices.Sort(got)
				if !slices.Equal(got, want) {
					t.Errorf("%d rows, want %d", len(got), len(want))
				}
			})
		}
	}
}

// TestAReaderHoldsNoLockWhileItReadsAFile: a deletion and a drop of another day
// go on while a cold file is read, for as long as that takes.
func TestAReaderHoldsNoLockWhileItReadsAFile(t *testing.T) {
	f := newPackFixture(t)
	f.seed(t, 12)
	f.showable(t)
	res := f.pack(t, testHooks{})
	f.drop(t, testHooks{})
	// A pipe in place of the file: who opens it waits for one that writes.
	file := filepath.Join(f.dir, res.File)
	data, err := os.ReadFile(file) //nolint:gosec // G304: the test's own
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(file, 0o600); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		var out bytes.Buffer
		_, err := export.Show(context.Background(), f.pool, &out, export.Options{IncludeCredentials: true, ColdDir: f.dir}, export.ShowOptions{})
		if n := len(listed(out.String())); err == nil && n != 14 {
			t.Errorf("%d rows", n)
		}
		done <- err
	}()
	w, err := os.OpenFile(file, os.O_WRONLY, 0) //nolint:gosec // G304: returns once the reader has it open
	if err != nil {
		t.Fatal(err)
	}
	if n := testdb.EraseLockWaiters(t, f.pool); n != 0 {
		t.Errorf("%d wait for the erase lock", n)
	}
	var held int
	if err := f.pool.QueryRow(context.Background(), `SELECT count(*) FROM pg_locks l JOIN pg_stat_activity a USING (pid) WHERE l.locktype = 'advisory' OR a.state LIKE 'idle in%'`).Scan(&held); err != nil || held != 0 {
		t.Errorf("the reader holds %d locks or transactions (%v)", held, err)
	}
	f.clear(t, "pk-b") // a deletion goes through
	if _, err := w.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

//go:build integration

package cold

import (
	"bytes"
	"context"
	"errors"
	"fmt"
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

// atQuestion runs fn when a session asks for the erasure orders of a file for the
// n-th time, or within that question: before the statement that reads the blocks
// of the orders found. What its reader knows of the catalog is older then.
type atQuestion struct {
	n      int
	within bool
	fn     func()
}

func (q *atQuestion) TraceQueryStart(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
	if strings.Contains(d.SQL, "JOIN context_call_archive_erasures e") {
		blocks := strings.Contains(d.SQL, "covers = 'blocks'")
		if !blocks {
			q.n--
		}
		if q.n == 0 && blocks == q.within {
			q.n = -1
			q.fn()
		}
	}
	return ctx
}

func (*atQuestion) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// TestReadersOfAFileThatIsReplaced (L1 of the review of #916): the orders are
// applied while a reader has the old file, which is still to be read: it was not
// removed yet, or the reader has a copy of the directory. No row comes out from
// then on that an applied order names, and every other one does. It is tried at
// each moment at which the reader asks for orders, for deletions from before it
// began and for later ones. An export asks once for each group of rows, here a
// scope, and what is written by then is written.
func TestReadersOfAFileThatIsReplaced(t *testing.T) {
	ctx := context.Background()
	readers := map[string]func(pool *pgxpool.Pool, out *bytes.Buffer, o export.Options) ([]string, error){
		"export": func(pool *pgxpool.Pool, out *bytes.Buffer, o export.Options) ([]string, error) {
			if _, err := export.Export(ctx, pool, out, o); err != nil {
				return nil, err
			}
			return exported(t, out.Bytes()), nil
		},
		"show": func(pool *pgxpool.Pool, out *bytes.Buffer, o export.Options) ([]string, error) {
			_, err := export.Show(ctx, pool, out, o, export.ShowOptions{})
			return listed(out.String()), err
		},
	}
	// Per run of Apply, the scopes that are deleted for it.
	for what, runs := range map[string][][]string{
		"some rows":      {{"pk-a", "pk-b"}},
		"every row":      {{"pk-a", "pk-b", "pk-gone"}},
		"in two applies": {{"pk-a"}, {"pk-b"}},
	} {
		for name, read := range readers {
			for _, when := range []string{"before", "within", "after"} {
				before := when != "after"
				if when == "within" && len(runs) > 1 {
					continue // a deletion that comes within a question comes behind it
				}
				fired := true
				for n := 1; fired; n++ {
					t.Run(fmt.Sprintf("%s, %s, deleted %s, question %d", what, name, when, n), func(t *testing.T) {
						f := newPackFixture(t)
						ids := f.seed(t, 12) // of pk-a, pk-b, pk-gone, and so on
						f.showable(t)
						f.pack(t, testHooks{})
						packed := f.drop(t, testHooks{})
						o := export.Options{Since: packDay, Until: packDay.AddDate(0, 0, 1), IncludeCredentials: true, BatchSize: 2, ColdDir: f.dir}
						o.File.FrameBytes = 1 // a row is out when it is written
						if len(runs) > 1 {    // the second one removes what the first one left
							o.ColdDir = t.TempDir()
							if err := os.CopyFS(o.ColdDir, os.DirFS(f.dir)); err != nil {
								t.Fatal(err)
							}
						}
						// expected: false for a deleted row.
						expected := map[string]bool{}
						for _, id := range ids {
							expected[id] = true
						}
						deletion := func(scopes []string) {
							for _, scope := range scopes {
								if scope == "pk-a" { // its rows show a block
									f.purge(t, scope)
								} else {
									f.clear(t, scope)
								}
								for i := slices.Index([]string{"pk-a", "pk-b", "pk-gone"}, scope); i < len(ids); i += 3 {
									expected[ids[i]] = false
								}
							}
						}
						if before {
							deletion(runs[0])
						}
						var out bytes.Buffer
						written := map[int]bool{} // scopes
						fired = false
						cfg := f.pool.Config()
						cfg.ConnConfig.Tracer = &atQuestion{n: n, within: when == "within", fn: func() {
							fired = true
							_, _ = arcfile.Read(bytes.NewReader(out.Bytes()), arcfile.ReaderOptions{}, func(r *arcfile.Row) error {
								if i := slices.Index(ids, r.ID()); expected[r.ID()] {
									written[i%3] = true
								}
								return nil
							})
							for i, scopes := range runs {
								if i > 0 || !before {
									deletion(scopes)
								}
								stop := errors.New("stopped behind the COMMIT")
								if _, err := Apply(ctx, f.options(testHooks{applied: func(step int, _ pgx.Tx) error {
									if step == 8 && len(runs) == 1 {
										return stop
									}
									return nil
								}}), ApplyRequest{}); err != nil && !errors.Is(err, stop) {
									t.Error(err)
								}
							}
							if open := f.openOrders(t); open != 0 {
								t.Errorf("%d orders are open", open)
							}
							if _, err := os.Stat(filepath.Join(o.ColdDir, packed.File)); err != nil {
								t.Error(err)
							}
						}}
						pool, err := pgxpool.NewWithConfig(ctx, cfg)
						if err != nil {
							t.Fatal(err)
						}
						defer pool.Close()
						got, err := read(pool, &out, o)
						if err != nil {
							t.Fatal(err)
						}
						var want []string
						for i, id := range ids {
							if expected[id] || written[i%3] {
								want = append(want, id)
							}
						}
						slices.Sort(got)
						slices.Sort(want)
						if !slices.Equal(got, want) {
							t.Errorf("%d rows came out, not %d; those of %d scopes were written before", len(got), len(want), len(written))
						}
					})
				}
			}
		}
	}
}

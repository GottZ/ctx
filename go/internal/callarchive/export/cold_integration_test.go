//go:build integration

package export_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/klauspost/compress/zstd"

	"github.com/GottZ/ctx/internal/callarchive/arcfile"
	"github.com/GottZ/ctx/internal/callarchive/cold"
	"github.com/GottZ/ctx/internal/callarchive/export"
	"github.com/GottZ/ctx/internal/callarchive/record"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
	"github.com/GottZ/ctx/internal/testtree"
)

// coldDay is the first day the tests pack.
var coldDay = time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)

// coldFixture is an archive of some days, whose rows belong to tenant A, to
// tenant B, to both and to nobody.
type coldFixture struct {
	pool  *pgxpool.Pool
	dir   string
	a, b  string // the tenants of the scopes cf-a and cf-b
	block string // in cf-a
	enc   *zstd.Encoder
	calls map[string]string // the call of each row
}

func newColdFixture(t *testing.T) *coldFixture {
	t.Helper()
	f := &coldFixture{pool: testdb.SetupTestDB(t), dir: testtree.Scratch(t), calls: map[string]string{}}
	ctx := context.Background()
	for _, x := range []struct {
		slug string
		id   *string
	}{{"cf-a", &f.a}, {"cf-b", &f.b}} {
		tn, err := store.CreateTenant(ctx, f.pool, x.slug, x.slug)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.AssignTenantScope(ctx, f.pool, tn.ID, x.slug, nil); err != nil {
			t.Fatal(err)
		}
		*x.id = tn.ID
	}
	if err := f.pool.QueryRow(ctx, `INSERT INTO context_blocks (category, title, content, scope) VALUES ('learnings', 'cf block', 'cf', 'cf-a') RETURNING id::text`).Scan(&f.block); err != nil {
		t.Fatal(err)
	}
	enc, err := zstd.NewWriter(nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = enc.Close() })
	f.enc = enc
	return f
}

// row writes row n at the time at: by n its scopes, its bodies (text, no text,
// empty, NULL, longer than show prints), its sensitivity and its headers.
func (f *coldFixture) row(t testing.TB, at time.Time, n int) (id string) {
	t.Helper()
	z := func(b []byte) []byte {
		if b == nil {
			return nil
		}
		return f.enc.EncodeAll(b, nil)
	}
	scopes := [][]string{{"cf-a"}, {"cf-b"}, {"cf-b", "cf-a"}, {"cf-gone"}}[n%4]
	var blocks []string
	if n%4 == 0 {
		blocks = []string{f.block}
	}
	request := fmt.Appendf(nil, `{"n":%d,"text":"line\n\u2028 <b>%s\u202e"}`, n, strings.Repeat("wört ", n%7*200))
	response := [][]byte{fmt.Appendf(nil, "answer \x1b[31m %d ", n), {0xff, 0xfe, byte(n)}, {}, nil}[n%5%4]
	sensitivity := []*string{sp("internal"), sp("public"), sp("credentials"), nil, sp("personal")}[n%5]
	var level, sent, holds any
	if n%6 != 0 {
		level, sent = "all", `[{"method":"POST","target":"/v1/x","headers":[["Host","h"],["X-A","a\u2028b"]]}]`
	}
	if n%6 == 1 {
		holds = []string{"Authorization"}
	}
	call := uuid.Must(uuid.NewV7()).String()
	if err := f.pool.QueryRow(context.Background(), `INSERT INTO context_call_archive
	  (created_at, pipeline, call_id, scopes, block_ids, sensitivity, request_z, request_bytes, response_z, response_bytes, stored_bytes, decode, header_level, request_headers, credential_headers)
	  VALUES ($1, $2, $3::uuid, $4::text[], $5::uuid[], $6, $7, $8, $9, $10, 100, jsonb_build_object('b', 1.50, 'a', E'x\u2028<y>'::text, 'big', 12345678901234567890), $11, $12::jsonb, $13::text[]) RETURNING id::text`,
		at, []string{"p1", "p2"}[n%2], call, scopes, blocks, sensitivity, z(request), len(request), z(response), len(response), level, sent, holds).Scan(&id); err != nil {
		t.Fatal(err)
	}
	f.calls[id] = call
	return id
}

// seed fills days days with n rows each, three of them at the same time, and
// writes one row right before the first and one right behind the last.
func (f *coldFixture) seed(t testing.TB, days, n int) (ids []string) {
	t.Helper()
	ids = append(ids, f.row(t, coldDay.Add(-time.Microsecond), 0))
	for d := range days {
		for i := range n {
			ids = append(ids, f.row(t, coldDay.AddDate(0, 0, d).Add(time.Duration(i/3*3)*24*time.Hour/time.Duration(n)), i))
		}
	}
	return append(ids, f.row(t, coldDay.AddDate(0, 0, days), 0))
}

func (f *coldFixture) options() cold.Options {
	return cold.Options{Pool: f.pool, Dir: f.dir, Memory: 64 << 20}
}

func (f *coldFixture) pack(t testing.TB, day int) *cold.Result {
	t.Helper()
	res, err := cold.Pack(context.Background(), f.options(), coldDay.AddDate(0, 0, day))
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func (f *coldFixture) drop(t testing.TB, day int) *cold.Result {
	t.Helper()
	res, err := cold.Drop(context.Background(), f.options(), coldDay.AddDate(0, 0, day))
	if err != nil {
		t.Fatal(err)
	}
	return res
}

// frames are the bytes of an export without its header and its seal, which
// name the file and the time.
func frames(t *testing.T, data []byte) []byte {
	t.Helper()
	_, idx := readIDs(t, data)
	if len(idx.Frames) == 0 {
		return nil
	}
	const sealBytes = 8 + len("ctxarc-seal sha256 ") + 64 + 1
	return bytes.Clone(data[idx.Frames[0].Offset : len(data)-sealBytes])
}

// windows are selections of a walk over the first two of three days.
func (f *coldFixture) windows(ids []string) map[string]export.Options {
	end := coldDay.AddDate(0, 0, 3).Add(time.Hour)
	return map[string]export.Options{
		"everything":            {Until: end, IncludeCredentials: true},
		"without credentials":   {Until: end},
		"small pages":           {Until: end, IncludeCredentials: true, BatchSize: 2},
		"a tenant":              {Until: end, IncludeCredentials: true, TenantID: strings.ToUpper(f.a)},
		"two scopes":            {Until: end, IncludeCredentials: true, Scopes: []string{"cf-b", "cf-gone"}},
		"a pipeline":            {Until: end, Pipelines: []string{"p2"}},
		"a pipeline nobody has": {Until: end, Pipelines: []string{"p3"}},
		"from noon to noon":     {Since: coldDay.Add(12 * time.Hour), Until: coldDay.Add(36 * time.Hour), IncludeCredentials: true},
		"at one time":           {Since: coldDay, Until: coldDay.Add(time.Microsecond), IncludeCredentials: true},
		"one call":              {Until: end, IncludeCredentials: true, CallID: strings.ToUpper(f.calls[ids[5]])},
		"one row":               {Until: end, IncludeCredentials: true, Limit: 1},
		"some rows":             {Until: end, IncludeCredentials: true, Limit: 17, BatchSize: 4},
		"most rows":             {Until: end, Limit: 32, BatchSize: 4},
		"few rows":              {Until: end, IncludeCredentials: true, Limit: 4},
	}
}

// read runs every window as an export and as two listings.
func (f *coldFixture) read(t *testing.T, ids []string) map[string][]byte {
	t.Helper()
	got := map[string][]byte{}
	for name, o := range f.windows(ids) {
		o.ColdDir = f.dir
		o.File.FrameBytes = 2000
		var out bytes.Buffer
		sum, err := export.Export(context.Background(), f.pool, &out, o)
		if err != nil {
			t.Fatalf("export of %s: %v", name, err)
		}
		if len(sum.Missing) > 0 {
			t.Errorf("export of %s: %+v is missing", name, sum.Missing)
		}
		got["export of "+name] = frames(t, out.Bytes())
		for _, view := range []export.ShowOptions{{}, {Content: true, ContentMax: 40}} {
			out.Reset()
			sum, err := export.Show(context.Background(), f.pool, &out, o, view)
			if err != nil {
				t.Fatalf("show of %s: %v", name, err)
			}
			fmt.Fprintf(&out, "%+v", sum)
			got[fmt.Sprintf("show of %s, contents %v", name, view.Content)] = bytes.Clone(out.Bytes())
		}
	}
	return got
}

func same(t *testing.T, what string, got, want map[string][]byte) {
	t.Helper()
	for name, w := range want {
		if g := got[name]; !bytes.Equal(g, w) {
			at := 0
			for at < len(g) && at < len(w) && g[at] == w[at] {
				at++
			}
			from := max(0, at-80)
			t.Errorf("%s: %s: %d bytes, want %d; they part at %d:\n%.200q\nwant\n%.200q", what, name, len(g), len(w), at, g[from:], w[from:])
		}
	}
}

// TestReadersSeeColdDays: what show and export give of an archive does not
// change with where its days are: in the table, packed (in both), or cold (in a
// file alone), with rows that came late, and with scopes that got another owner
// since the file was written.
func TestReadersSeeColdDays(t *testing.T) {
	f := newColdFixture(t)
	ids := f.seed(t, 3, 24)
	want := f.read(t, ids)
	for name, w := range want {
		if strings.HasPrefix(name, "export") && len(w) == 0 && !strings.Contains(name, "nobody") {
			t.Fatalf("%s: the fixture has no row for it", name)
		}
	}
	first := f.pack(t, 0)
	f.pack(t, 1)
	same(t, "packed", f.read(t, ids), want)
	if err := os.Rename(filepath.Join(f.dir, first.File), filepath.Join(f.dir, "aside")); err != nil {
		t.Fatal(err)
	}
	same(t, "packed, and the file is gone", f.read(t, ids), want)
	if err := os.Rename(filepath.Join(f.dir, "aside"), filepath.Join(f.dir, first.File)); err != nil {
		t.Fatal(err)
	}

	// Rows of the packed days, between the others and at the same times.
	for i := range 9 {
		f.row(t, coldDay.Add(time.Duration(i)*5*time.Hour), i)
	}
	want = f.read(t, ids)
	if res := f.drop(t, 0); res.LateRows != 5 {
		t.Errorf("%d rows came late", res.LateRows)
	}
	same(t, "one day cold", f.read(t, ids), want)
	f.drop(t, 1)
	same(t, "both days cold", f.read(t, ids), want)
	defer export.SetPassBytes(1500)()
	same(t, "in several passes", f.read(t, ids), want)
}

// TestScopesThatChangedHands: a scope that has another owner than when the file
// was written belongs to today's, in a file as in the table: in the groups of an
// export, in its scope_tenants and for the filter.
func TestScopesThatChangedHands(t *testing.T) {
	f := newColdFixture(t)
	ids := f.seed(t, 2, 24)
	f.pack(t, 0)
	f.pack(t, 1)
	ctx := context.Background()
	// Tenant B's rows and the shared ones join A's group, the ones of nobody get B.
	if _, err := f.pool.Exec(ctx, `UPDATE context_tenant_scopes SET tenant_id = $1::uuid WHERE scope = 'cf-b'`, f.a); err != nil {
		t.Fatal(err)
	}
	if _, err := store.AssignTenantScope(ctx, f.pool, f.b, "cf-gone", nil); err != nil {
		t.Fatal(err)
	}
	want := f.read(t, ids)
	f.drop(t, 0)
	f.drop(t, 1)
	same(t, "cold", f.read(t, ids), want)
}

// dropAt drops a day before the n-th write.
type dropAt struct {
	bytes.Buffer
	n    int
	drop func()
}

func (d *dropAt) Write(p []byte) (int, error) {
	if d.n--; d.n == 0 {
		d.drop()
	}
	return d.Buffer.Write(p)
}

// TestDropWhileItIsRead: a day that turns cold while it is exported or shown,
// at any place, is read to its end.
func TestDropWhileItIsRead(t *testing.T) {
	for n := 1; n < 66; n += 7 {
		n, tenant := n, false
		if n > 50 {
			n, tenant = n-54, true // before row 3 and row 10 of the 13 of one tenant
		}
		t.Run(fmt.Sprintf("%d, one tenant %v", n, tenant), func(t *testing.T) {
			f := newColdFixture(t)
			f.seed(t, 2, 24)
			f.pack(t, 0)
			f.pack(t, 1)
			f.row(t, coldDay.Add(3*time.Hour), 1)
			f.row(t, coldDay.Add(27*time.Hour), 2)
			o := export.Options{Until: coldDay.AddDate(0, 0, 3), IncludeCredentials: n%2 == 0 || n > 25, BatchSize: 3, ColdDir: f.dir}
			if tenant {
				o.TenantID, o.IncludeCredentials = f.b, true
			}
			o.File.FrameBytes = 1 // a row in a frame, so that each is a write
			var want, shown bytes.Buffer
			if _, err := export.Export(context.Background(), f.pool, &want, o); err != nil {
				t.Fatal(err)
			}
			wantSum, err := export.Show(context.Background(), f.pool, &shown, o, export.ShowOptions{})
			if err != nil {
				t.Fatal(err)
			}
			// First, so that no day is cold when it begins.
			dropped := false
			got := &dropAt{n: n, drop: func() { f.drop(t, 1); dropped = true }}
			gotSum, err := export.Show(context.Background(), f.pool, got, o, export.ShowOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if !dropped || !bytes.Equal(got.Bytes(), shown.Bytes()) || gotSum.Counts != wantSum.Counts {
				t.Errorf("a listing beside a drop (it was: %v) is another one: counts %+v, want %+v", dropped, gotSum.Counts, wantSum.Counts)
			}
			dropped = false
			got = &dropAt{n: n, drop: func() { f.drop(t, 0); dropped = true }}
			if _, err := export.Export(context.Background(), f.pool, got, o); err != nil {
				t.Fatal(err)
			}
			if !dropped || !bytes.Equal(frames(t, got.Bytes()), frames(t, want.Bytes())) {
				t.Errorf("an export beside a drop (it was: %v) has other rows", dropped)
			}
		})
	}
}

// TestReadersBesideDrops: exports and listings that run while days turn cold,
// with calls still coming in, have every row once.
func TestReadersBesideDrops(t *testing.T) {
	f := newColdFixture(t)
	const days = 5
	ids := f.seed(t, days, 40)
	for d := range days {
		f.pack(t, d)
	}
	o := export.Options{Until: coldDay.AddDate(0, 0, days+1), IncludeCredentials: true, BatchSize: 7, ColdDir: f.dir}
	slices.Sort(ids)
	var wg sync.WaitGroup
	done := make(chan struct{})
	ctx := context.Background()
	for i := range 4 {
		wg.Go(func() {
			for last := false; !last; {
				select {
				case <-done:
					last = true // and once more with every day cold
				default:
				}
				var out bytes.Buffer
				var got []string
				if i%2 == 0 {
					if _, err := export.Export(ctx, f.pool, &out, o); err != nil {
						t.Error(err)
						return
					}
					if _, err := arcfile.Read(&out, arcfile.ReaderOptions{}, func(r *arcfile.Row) error { got = append(got, r.ID()); return nil }); err != nil {
						t.Error(err)
						return
					}
				} else {
					if _, err := export.Show(ctx, f.pool, &out, o, export.ShowOptions{}); err != nil {
						t.Error(err)
						return
					}
					for line := range strings.Lines(out.String()) {
						_, id, _ := strings.Cut(line, " id=")
						got = append(got, id[:36])
					}
				}
				late := 0
				got = slices.DeleteFunc(got, func(id string) bool {
					_, seeded := slices.BinarySearch(ids, id)
					if !seeded {
						late++
					}
					return !seeded
				})
				slices.Sort(got)
				if !slices.Equal(got, ids) {
					t.Errorf("reader %d has %d rows (%d different), want %d", i, len(got), len(slices.Compact(slices.Clone(got))), len(ids))
				}
			}
		})
	}
	for d := range days {
		for i := range 5 {
			f.row(t, coldDay.AddDate(0, 0, d).Add(time.Duration(i)*time.Hour), i)
		}
		for {
			_, err := cold.Drop(ctx, f.options(), coldDay.AddDate(0, 0, d))
			if err == nil {
				break
			}
			if !errors.Is(err, record.ErrBusy) {
				t.Fatal(err)
			}
		}
	}
	close(done)
	wg.Wait()
}

// TestReadersLeaveOutDeletedRows: the rows an erasure order names are in the
// cold file still, and no reader shows them, whatever deletion it was and
// whether it came before or after the drop, or while the file was read.
func TestReadersLeaveOutDeletedRows(t *testing.T) {
	ctx, stamp := context.Background(), store.APIStamp(uuid.NewString(), "cf")
	all := export.Options{Until: coldDay.AddDate(0, 0, 3), IncludeCredentials: true}
	for name, del := range map[string]func(t *testing.T, f *coldFixture){
		"the blocks of a purge": func(t *testing.T, f *coldFixture) {
			q := store.PurgeQuery{Scope: "cf-a", AllTenants: true, Stamp: stamp}
			dry, err := store.PurgeScope(ctx, f.pool, q)
			if err != nil {
				t.Fatal(err)
			}
			q.ConfirmBlocks = &dry.Counted.Blocks
			if _, err := store.PurgeScope(ctx, f.pool, q); err != nil {
				t.Fatal(err)
			}
		},
		"a clear by name": func(t *testing.T, f *coldFixture) {
			if _, err := store.ClearCallArchive(ctx, f.pool, store.ArchiveClear{Scopes: []string{"cf-gone"}, Stamp: stamp}); err != nil {
				t.Fatal(err)
			}
		},
		"the delete of a tenant": func(t *testing.T, f *coldFixture) {
			if err := store.PruneTenant(ctx, f.pool, f.b, stamp); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			// The table says what the deletion leaves.
			f := newColdFixture(t)
			ids := f.seed(t, 2, 24)
			f.pack(t, 0)
			f.pack(t, 1)
			f.drop(t, 1)
			o := all
			o.ColdDir = f.dir
			o.File.FrameBytes = 1
			o.BatchSize = 3
			// It comes when the rows of tenant A are written, and some of B's.
			const written = 18
			late := &dropAt{n: written, drop: func() { del(t, f) }}
			if _, err := export.Export(ctx, f.pool, late, o); err != nil {
				t.Fatal(err)
			}
			during, _ := readIDs(t, late.Bytes())
			f.drop(t, 0)
			var left []string
			rows, err := f.pool.Query(ctx, `SELECT id::text FROM context_call_archive`)
			if err != nil {
				t.Fatal(err)
			}
			for rows.Next() {
				var id string
				if err := rows.Scan(&id); err != nil {
					t.Fatal(err)
				}
				left = append(left, id)
			}
			if err := rows.Err(); err != nil {
				t.Fatal(err)
			}
			for i, id := range ids[1 : len(ids)-1] {
				n := i % 24
				if !map[string]bool{"the blocks of a purge": n%4 == 0 || n%4 == 2, "a clear by name": n%4 == 3, "the delete of a tenant": n%4 == 1 || n%4 == 2}[name] {
					left = append(left, id)
				}
			}
			slices.Sort(left)
			var out bytes.Buffer
			sum, err := export.Export(ctx, f.pool, &out, o)
			if err != nil {
				t.Fatal(err)
			}
			got, _ := readIDs(t, out.Bytes())
			slices.Sort(got)
			if !slices.Equal(got, left) || sum.Counts.Rows != int64(len(left)) || len(left) >= len(ids) {
				t.Errorf("the export has %d rows, want %d of %d; counts %+v", len(got), len(left), len(ids), sum.Counts)
			}
			out.Reset()
			if sum, err = export.Show(ctx, f.pool, &out, o, export.ShowOptions{}); err != nil || strings.Count(out.String(), " id=") != len(left) || sum.Counts.Rows != int64(len(left)) {
				t.Errorf("show has %d rows, want %d; counts %+v (%v)", strings.Count(out.String(), " id="), len(left), sum.Counts, err)
			}
			o.IncludeCredentials = false
			if sum, err = export.Show(ctx, f.pool, io.Discard, o, export.ShowOptions{}); err != nil || sum.Counts.Rows+max(sum.Counts.SkippedCredentials, sum.Counts.SkippedCredentialHeaders) > int64(len(left)) {
				t.Errorf("counts of what is held back %+v, of %d rows (%v)", sum.Counts, len(left), err)
			}
			// Of the export that ran meanwhile only a page was read ahead.
			for i, id := range during {
				if _, ok := slices.BinarySearch(left, id); !ok && i > written+o.BatchSize {
					t.Errorf("row %d of an export was deleted when %d were written", i, written)
				}
			}
			if len(during) < len(left) || len(during) == len(ids) {
				t.Errorf("an export during the deletion has %d rows of %d, %d are left", len(during), len(ids), len(left))
			}
		})
	}
}

// TestColdFileThatCannotBeRead: a day whose file is gone, cut, another one or
// nowhere to be looked for ends a reader, which says which day and file it is;
// with Partial it goes on, and the export says what it lacks.
func TestColdFileThatCannotBeRead(t *testing.T) {
	ctx := context.Background()
	for name, c := range map[string]struct {
		spoil func(t *testing.T, f *coldFixture, file, other string)
		why   string
	}{
		"gone": {func(t *testing.T, _ *coldFixture, file, _ string) { check(t, os.Remove(file)) }, "it is not in "},
		"cut": {func(t *testing.T, _ *coldFixture, file, _ string) {
			st, err := os.Stat(file)
			check(t, err)
			check(t, os.Truncate(file, st.Size()-100))
		}, "the file is damaged or not whole"},
		"another day":  {func(t *testing.T, _ *coldFixture, file, other string) { check(t, os.Rename(other, file)) }, "not the file of the catalog"},
		"no directory": {func(_ *testing.T, f *coldFixture, _, _ string) { f.dir = "" }, "CTX_ARCHIVE_COLD_DIR"},
		"no copy in the catalog": {func(t *testing.T, f *coldFixture, _, _ string) {
			_, err := f.pool.Exec(ctx, `DELETE FROM context_call_archive_copies`)
			check(t, err)
		}, "names no copy"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newColdFixture(t)
			f.seed(t, 2, 12)
			res := f.pack(t, 0)
			other := f.pack(t, 1)
			f.drop(t, 0)
			c.spoil(t, f, filepath.Join(f.dir, res.File), filepath.Join(f.dir, other.File))
			o := export.Options{Until: coldDay.AddDate(0, 0, 3), IncludeCredentials: true, ColdDir: f.dir}
			var out bytes.Buffer
			_, err := export.Export(ctx, f.pool, &out, o)
			if !errors.Is(err, export.ErrMissing) || !strings.Contains(err.Error(), c.why) || !strings.Contains(err.Error(), "2026-12-10 (12 rows in ") || out.Len() > 0 {
				t.Errorf("the export ends with %v, after %d bytes", err, out.Len())
			}
			sum, err := export.Show(ctx, f.pool, &out, o, export.ShowOptions{})
			if !errors.Is(err, export.ErrMissing) || !strings.Contains(err.Error(), "2026-12-10 (12 rows in ") || sum.Counts.Rows != 13 {
				t.Errorf("show ends with %v, after %d rows, want the 13 of the days behind", err, sum.Counts.Rows)
			}
			o.Limit = 13 // it never comes to that day
			if _, err := export.Show(ctx, f.pool, &out, o, export.ShowOptions{}); err != nil {
				t.Error(err)
			}
			o.Limit, o.Partial = 0, true
			out.Reset()
			if sum, err = export.Export(ctx, f.pool, &out, o); err != nil || sum.Counts.Rows != 14 || len(sum.Missing) != 1 || sum.Missing[0].Day != "2026-12-10" || sum.Missing[0].Rows != 12 || !strings.Contains(sum.Missing[0].Reason, c.why) {
				t.Errorf("a partial export: %+v (%v)", sum, err)
			}
			if _, _, trailer, _ := readArchive(t, out.Bytes()); !strings.Contains(string(trailer["counts"]), `"missing_days":[{"day":"2026-12-10"`) {
				t.Errorf("the trailer of a partial export: %s", trailer["counts"])
			}
			if sum, err = export.Show(ctx, f.pool, io.Discard, o, export.ShowOptions{}); err != nil || sum.Counts.Rows != 14 || len(sum.Missing) != 1 {
				t.Errorf("a partial listing: %+v (%v)", sum, err)
			}
		})
	}
}

// TestColdFileThatChangesWhileItIsRead: an export checks a file and reads its
// rows after that; one that was replaced in between, even by its copy, ends it.
func TestColdFileThatChangesWhileItIsRead(t *testing.T) {
	f := newColdFixture(t)
	f.seed(t, 1, 12)
	file := filepath.Join(f.dir, f.pack(t, 0).File)
	f.drop(t, 0)
	data, err := os.ReadFile(file) //nolint:gosec // G304: the test's own
	check(t, err)
	out := &dropAt{n: 1, drop: func() {
		check(t, os.WriteFile(file+".copy", data, 0o600))
		check(t, os.Rename(file+".copy", file))
	}}
	_, err = export.Export(context.Background(), f.pool, out, export.Options{Until: coldDay.AddDate(0, 0, 3), IncludeCredentials: true, ColdDir: f.dir})
	if err == nil || !strings.Contains(err.Error(), "2026-12-10 (12 rows in ") || !strings.Contains(err.Error(), "changed while it was read") {
		t.Errorf("the export ends with %v", err)
	}

	// A listing in several passes has shown rows of the day when its file is gone:
	// then it is no day to go on without.
	defer export.SetPassBytes(1)()
	out = &dropAt{n: 4, drop: func() { check(t, os.Remove(file)) }}
	sum, err := export.Show(context.Background(), f.pool, out, export.Options{Until: coldDay.AddDate(0, 0, 3), IncludeCredentials: true, ColdDir: f.dir, Partial: true}, export.ShowOptions{})
	if err == nil || !strings.Contains(err.Error(), "it is not in ") || len(sum.Missing) != 0 {
		t.Errorf("the listing ends with %v, %+v", err, sum)
	}
}

// TestPackedDayWithoutRows: a packed day the table has no row of any more was
// deleted, and the orders say so, or it was lost, and the readers do.
func TestPackedDayWithoutRows(t *testing.T) {
	ctx := context.Background()
	f := newColdFixture(t)
	f.seed(t, 2, 12)
	f.pack(t, 0)
	f.pack(t, 1)
	o := export.Options{Until: coldDay.AddDate(0, 0, 3), IncludeCredentials: true, ColdDir: f.dir}
	for _, scope := range []string{"cf-a", "cf-b", "cf-gone"} {
		_, err := store.ClearCallArchive(ctx, f.pool, store.ArchiveClear{Scopes: []string{scope}, Stamp: store.APIStamp(uuid.NewString(), "cf")})
		check(t, err)
	}
	var out bytes.Buffer
	if sum, err := export.Export(ctx, f.pool, &out, o); err != nil || sum.Counts.Rows != 0 {
		t.Errorf("an export of deleted days: %+v (%v)", sum.Counts, err)
	}
	if sum, err := export.Show(ctx, f.pool, &out, o, export.ShowOptions{}); err != nil || sum.Counts.Rows != 0 {
		t.Errorf("a listing of deleted days: %+v (%v)", sum.Counts, err)
	}
	// What a database has that was restored from a dump: the catalog, and no row.
	_, err := f.pool.Exec(ctx, `TRUNCATE context_call_archive_erasures CASCADE`)
	check(t, err)
	o.TenantID = f.a
	if _, err := export.Export(ctx, f.pool, &out, o); !errors.Is(err, export.ErrMissing) || !strings.Contains(err.Error(), "2026-12-10 (3 rows in ") || !strings.Contains(err.Error(), "restore from a dump") {
		t.Errorf("an export of lost days: %v", err)
	}
	if _, err := export.Show(ctx, f.pool, &out, o, export.ShowOptions{}); !errors.Is(err, export.ErrMissing) || !strings.Contains(err.Error(), "2026-12-11 (3 rows in ") {
		t.Errorf("a listing of lost days: %v", err)
	}
	o.Partial = true
	if sum, err := export.Show(ctx, f.pool, &out, o, export.ShowOptions{}); err != nil || len(sum.Missing) != 2 || sum.Counts.Rows != 0 {
		t.Errorf("a partial listing of lost days: %+v (%v)", sum, err)
	}
}

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

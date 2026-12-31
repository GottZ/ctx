//go:build integration

// Packing a day of the call archive (#698, step 3, first half) against a real
// database and a real directory: the file holds the day, the table keeps it,
// and whatever happens on the way leaves both as they were or the day packed.
//
//	go test -tags=integration ./internal/callarchive/cold/ -count=1 -v
package cold

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/klauspost/compress/zstd"

	"github.com/GottZ/ctx/internal/callarchive/arcfile"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
	"github.com/GottZ/ctx/internal/testtree"
)

// packDay is the day the tests pack: past, so that it is over.
var packDay = time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)

type packFixture struct {
	pool       *pgxpool.Pool
	dsn        string
	dir        string
	a, b       string // tenants of the scopes pk-a and pk-b
	key        string // the API key of the calls with an even number
	consumer   string // the consumer of the odd ones
	blockA     string // in pk-a, shown by every row of that scope
	enc        *zstd.Encoder
	lateLogAge time.Duration
	disk       os.FileInfo // the directory that start takes for the top of a file system
}

func newPackFixture(t *testing.T) *packFixture {
	t.Helper()
	pool, dsn := testdb.SetupTestDBWithDSN(t)
	f := &packFixture{pool: pool, dsn: dsn, dir: testtree.Scratch(t), key: uuid.NewString(), consumer: uuid.NewString()}
	ctx := context.Background()
	for _, x := range []struct {
		slug string
		id   *string
	}{{"pk-a", &f.a}, {"pk-b", &f.b}} {
		tn, err := store.CreateTenant(ctx, f.pool, x.slug, x.slug)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.AssignTenantScope(ctx, f.pool, tn.ID, x.slug, nil); err != nil {
			t.Fatal(err)
		}
		*x.id = tn.ID
	}
	if err := f.pool.QueryRow(ctx, `INSERT INTO context_blocks (category, title, content, scope) VALUES ('learnings', 'pk block', 'pk', 'pk-a') RETURNING id::text`).Scan(&f.blockA); err != nil {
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

// row writes row n of a day, at the time at. Its bodies are, by n, text, bytes
// that are no text, empty and NULL; its call has a row in the LLM log.
func (f *packFixture) row(t testing.TB, at time.Time, n int) (id string) {
	t.Helper()
	z := func(b []byte) []byte {
		if b == nil {
			return nil
		}
		return f.enc.EncodeAll(b, nil)
	}
	request := fmt.Appendf(nil, `{"n":%d,"text":"line\n\u2028 %s"}`, n, strings.Repeat("wort ", n%50))
	response := [][]byte{fmt.Appendf(nil, "answer %d ", n), {0xff, 0xfe, byte(n)}, {}, nil}[n%4]
	var inputs []byte
	if n%3 == 0 {
		inputs = fmt.Appendf(nil, "inputs of %d", n)
	}
	scope, blocks := []string{"pk-a", "pk-b", "pk-gone"}[n%3], []string{f.blockA}
	if n%3 != 0 {
		blocks = nil
	}
	call := uuid.NewString()
	if err := f.pool.QueryRow(context.Background(), `INSERT INTO context_call_archive
	  (created_at, pipeline, call_id, scopes, block_ids, sensitivity, request_z, request_bytes, response_z, response_bytes, inputs_z, stored_bytes, decode, headers)
	  VALUES ($1, 'pk', $2::uuid, ARRAY[$3], $4::uuid[], 'credentials', $5, $6, $7, $8, $9, 100, '{"b": 1.50, "a": [1, 2], "big": 12345678901234567890}', '{"x": "a\u2028b"}') RETURNING id::text`,
		at, call, scope, blocks, z(request), len(request), z(response), len(response), z(inputs)).Scan(&id); err != nil {
		t.Fatal(err)
	}
	var key, consumer *string
	switch n % 4 {
	case 0, 2:
		key = &f.key
	case 1:
		consumer = &f.consumer
	}
	if _, err := f.pool.Exec(context.Background(), `INSERT INTO context_llm_log (created_at, pipeline, model, host, api_key_id, consumer_id, metadata)
	  VALUES ($1, 'pk', 'm', 'h', $2::uuid, $3::uuid, jsonb_build_object('call_id', $4::text))`, at.Add(time.Second+f.lateLogAge), key, consumer, call); err != nil {
		t.Fatal(err)
	}
	return id
}

// seed fills the day with n rows and its neighbours with one each.
func (f *packFixture) seed(t testing.TB, n int) (ids []string) {
	t.Helper()
	for i := range n {
		ids = append(ids, f.row(t, packDay.Add(time.Duration(i)*24*time.Hour/time.Duration(n)), i))
	}
	f.row(t, packDay.Add(-time.Microsecond), 0)
	f.row(t, packDay.AddDate(0, 0, 1), 0)
	return ids
}

// alone leaves packDay as the one old day of the table, beside the running one: another
// would be due as well, and no file has it.
func (f *packFixture) alone(t testing.TB) {
	t.Helper()
	f.exec(t, `SELECT drop_chunks('context_call_archive', older_than => $1::timestamptz)`, packDay)
	f.exec(t, `SELECT drop_chunks('context_call_archive', newer_than => $1::timestamptz, older_than => date_trunc('day', now(), 'UTC'))`, packDay.AddDate(0, 0, 1))
	f.row(t, time.Now(), 0)
}

func (f *packFixture) options(h testHooks) Options {
	return Options{Pool: f.pool, Dir: f.dir, Memory: 64 << 20, test: h}
}

func (f *packFixture) pack(t testing.TB, h testHooks) *Result {
	t.Helper()
	res, err := Pack(context.Background(), f.options(h), packDay)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

// table is a digest of every row of the archive.
func (f *packFixture) table(t testing.TB) (sum string) {
	t.Helper()
	if err := f.pool.QueryRow(context.Background(), `SELECT count(*) || md5(string_agg(t::text, '|' ORDER BY t.created_at, t.id)) FROM context_call_archive t`).Scan(&sum); err != nil {
		t.Fatal(err)
	}
	return sum
}

// dayIDs are the ids of the day's rows in the table, sorted.
func (f *packFixture) dayIDs(t testing.TB) []string {
	t.Helper()
	rows, err := f.pool.Query(context.Background(), `SELECT id::text FROM context_call_archive WHERE created_at >= $1 AND created_at < $2 ORDER BY id`, packDay, packDay.AddDate(0, 0, 1))
	if err != nil {
		t.Fatal(err)
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	return ids
}

// files are the names in the directory but the marker, sorted.
func (f *packFixture) files(t testing.TB) []string {
	t.Helper()
	entries, err := os.ReadDir(f.dir)
	if err != nil {
		t.Fatal(err)
	}
	names := []string{}
	for _, e := range entries {
		if e.Name() != markerName {
			names = append(names, e.Name())
		}
	}
	return names
}

// catalog is one line per row of the catalog and of its copies.
func (f *packFixture) catalog(t testing.TB) []string {
	t.Helper()
	rows, err := f.pool.Query(context.Background(), `SELECT 'archive p' || part || ' g' || generation || ' ' || state || CASE WHEN attempt IS NULL THEN '' ELSE ' attempt' END || ' rows=' || coalesce(rows::text, '?') FROM context_call_archive_cold
	  UNION ALL SELECT 'copy ' || file_name || ' ' || state FROM context_call_archive_copies ORDER BY 1`)
	if err != nil {
		t.Fatal(err)
	}
	lines, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	return lines
}

// packed fails unless the day is packed: the catalog names one file, the
// directory holds it and its index and nothing else but others, and the file
// holds exactly the rows of the day that the table has, less late.
func (f *packFixture) packed(t testing.TB, res *Result, others []string, late ...string) *arcfile.Index {
	t.Helper()
	want := []string{"archive p1 g1 packed rows=" + fmt.Sprint(res.Rows), "copy " + res.File + " present"}
	if len(late) > 0 {
		want = slices.Insert(want, 1, fmt.Sprintf("archive p2 g0 packing rows=%d", len(late)))
	}
	if got := f.catalog(t); !slices.Equal(got, want) {
		t.Errorf("catalog %q, want %q", got, want)
	}
	names := append(slices.Clone(others), res.File, res.Index)
	slices.Sort(names)
	if got := f.files(t); !slices.Equal(got, names) {
		t.Errorf("files %q, want %q", got, names)
	}
	file, err := os.Open(filepath.Join(f.dir, res.File))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = file.Close() }()
	var ids []string
	idx, err := arcfile.Read(file, arcfile.ReaderOptions{}, func(r *arcfile.Row) error {
		ids = append(ids, r.ID())
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(ids)
	inTable := slices.DeleteFunc(f.dayIDs(t), func(id string) bool { return slices.Contains(late, id) })
	if !slices.Equal(ids, inTable) {
		t.Errorf("the file holds %d rows, the table %d: %q, %q", len(ids), len(inTable), ids, inTable)
	}
	if res.SHA256 != idx.File.SHA256 || res.Rows != idx.Rows || res.LateRows != int64(len(late)) {
		t.Errorf("result %+v for the file %+v", res, idx.File)
	}
	return idx
}

// nothingPacked fails unless the catalog and the directory are empty.
func (f *packFixture) nothingPacked(t testing.TB) {
	t.Helper()
	if got := f.catalog(t); len(got) > 0 {
		t.Errorf("catalog %q, want nothing", got)
	}
	if got := f.files(t); len(got) > 0 {
		t.Errorf("files %q, want none", got)
	}
}

// takeOwed fails unless the catalog has exactly n days that are owed a file, because
// somebody wanted them packed and there is none, and takes the entries away.
func (f *packFixture) takeOwed(t testing.TB, n int64) {
	t.Helper()
	tag, err := f.pool.Exec(context.Background(), `DELETE FROM context_call_archive_cold WHERE state = 'packing' AND attempt IS NULL AND part = 1`)
	if err != nil {
		t.Fatal(err)
	}
	if got := tag.RowsAffected(); got != n {
		t.Errorf("%d days are owed a file, want %d", got, n)
	}
}

// TestPackADay: the file holds every row of the day with all it has, the
// catalog has its index, the table is untouched, and asking again changes
// nothing.
func TestPackADay(t *testing.T) {
	f := newPackFixture(t)
	ids := f.seed(t, 330) // three groups of 110 rows: each ends its pages by their number
	// Rows the plan takes for large ones, and a column of no bytes at all.
	if _, err := f.pool.Exec(context.Background(), `UPDATE context_call_archive SET stored_bytes = 9 << 20 WHERE id = ANY($1::uuid[])`, []string{ids[1], ids[4], ids[7], ids[10], ids[100]}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.pool.Exec(context.Background(), `UPDATE context_call_archive SET stored_bytes = 20 << 20 WHERE id = ANY($1::uuid[])`, []string{ids[2], ids[5], ids[329]}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.pool.Exec(context.Background(), `UPDATE context_call_archive SET response_z = '' WHERE id = $1::uuid`, ids[0]); err != nil {
		t.Fatal(err)
	}
	before := f.table(t)
	res := f.pack(t, testHooks{})
	if res.AlreadyPacked || res.State != "packed" || res.Rows != 330 || res.Run == nil || res.Run.Attempts != 1 || res.Place != f.dir {
		t.Errorf("result %+v", res)
	}
	if !strings.HasPrefix(res.File, "2026-12-10.p1.g1.") || !strings.HasSuffix(res.File, ".ctxarc") {
		t.Errorf("file name %s", res.File)
	}
	idx := f.packed(t, res, nil)
	if f.table(t) != before {
		t.Error("the table changed")
	}
	for _, name := range append(f.files(t), markerName) {
		if st, err := os.Stat(filepath.Join(f.dir, name)); err != nil || st.Mode().Perm() != 0o600 {
			t.Errorf("%s: %v %v, want 0600", name, st.Mode(), err)
		}
	}
	if idx.Filters != nil || idx.Archive.ID != res.ID || idx.Migration == 0 || idx.CtxVersion == "" || idx.File.Version != 2 {
		t.Errorf("header %+v", idx)
	}
	if want := map[string]int64{f.key: 165}; !reflect.DeepEqual(idx.APIKeys, want) {
		t.Errorf("API keys %v, want %v", idx.APIKeys, want)
	}
	if want := map[string]int64{f.consumer: 83}; !reflect.DeepEqual(idx.Consumers, want) || idx.RowsWithoutLog != 0 || idx.RowsWithoutCaller != 82 {
		t.Errorf("consumers %v (want %v), without log %d, without caller %d", idx.Consumers, want, idx.RowsWithoutLog, idx.RowsWithoutCaller)
	}

	// Every column and every body, as the table has them.
	file, err := os.Open(filepath.Join(f.dir, res.File))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = file.Close() }()
	dec, err := zstd.NewReader(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer dec.Close()
	if _, err := arcfile.Read(file, arcfile.ReaderOptions{}, func(r *arcfile.Row) error {
		var same bool
		var z [3][]byte
		if err := f.pool.QueryRow(context.Background(), `SELECT to_jsonb(t) - 'request_z' - 'response_z' - 'inputs_z' = $2::jsonb, request_z, response_z, inputs_z
		  FROM context_call_archive t WHERE id = $1::uuid`, r.ID(), string(r.Columns)).Scan(&same, &z[0], &z[1], &z[2]); err != nil {
			return err
		}
		if !same {
			t.Errorf("row %s: other columns: %s", r.ID(), r.Columns)
		}
		for i, got := range [][]byte{r.Request, r.Response, r.Inputs} {
			if (z[i] == nil) != (got == nil) {
				t.Errorf("row %s, body %d: NULL and not NULL", r.ID(), i)
				continue
			}
			if want, err := dec.DecodeAll(z[i], nil); z[i] != nil && (err != nil || !bytes.Equal(want, got)) {
				t.Errorf("row %s, body %d: %q, want %q (%v)", r.ID(), i, got, want, err)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// The index file is the catalog's and the file's.
	b, err := os.ReadFile(filepath.Join(f.dir, res.Index))
	if err != nil {
		t.Fatal(err)
	}
	if b, err = dec.DecodeAll(b, nil); err != nil {
		t.Fatal(err)
	}
	var beside arcfile.Index
	if err := json.Unmarshal(b, &beside); err != nil || !reflect.DeepEqual(&beside, idx) {
		t.Errorf("index file %+v, want %+v (%v)", beside, idx, err)
	}
	report, err := store.ReportCallArchive(context.Background(), f.pool, store.ArchiveQuestion{APIKeyIDs: []string{f.key}, BlockIDs: []string{f.blockA}, TenantIDs: []string{f.b}, Scopes: []string{"pk-gone"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Files) != 1 || len(report.NotExcluded) != 0 {
		t.Fatalf("report %+v", report)
	}
	file1 := report.Files[0]
	if m := file1.Matches; m.APIKeyID[f.key] != 165 || !slices.Equal(m.BlockID, []string{f.blockA}) || m.TenantID[f.b] != 110 || !reflect.DeepEqual(m.Scope["pk-gone"], map[string]int64{"": 110}) ||
		!file1.Reachable || file1.OnlyInFile || file1.Name != res.File || file1.Copies[0].CheckedAt == nil {
		t.Errorf("report %+v", file1)
	}

	again := f.pack(t, testHooks{after: func(n int, _ attempt) error { return fmt.Errorf("step %d of a second packing", n) }})
	if !again.AlreadyPacked || again.Run != nil {
		t.Errorf("a second time: %+v", again)
	}
	again.AlreadyPacked, res.Run = false, nil
	if !reflect.DeepEqual(again, res) {
		t.Errorf("a second time %+v, first %+v", again, res)
	}
	f.packed(t, res, nil)
}

// TestPackRefuses: what must not be packed is not, with a reason, and nothing
// is written for it.
func TestPackRefuses(t *testing.T) {
	f := newPackFixture(t)
	f.seed(t, 4)
	f.row(t, time.Now(), 1)
	ctx := context.Background()
	for _, c := range []struct {
		name string
		day  time.Time
		want string
	}{
		{"the running day", time.Now().UTC().Truncate(24 * time.Hour), "is not over"},
		{"a day to come", time.Now().UTC().Truncate(24*time.Hour).AddDate(0, 0, 3), "is not over"},
		{"a day without rows", packDay.AddDate(0, 0, -9), "no rows of 2026-12-01"},
	} {
		_, err := Pack(ctx, f.options(testHooks{}), c.day)
		var no *Refusal
		if !errors.As(err, &no) || !strings.Contains(no.Reason, c.want) || strings.Contains(err.Error(), DayStays) {
			t.Errorf("%s: %v, want %q", c.name, err, c.want)
		}
		f.nothingPacked(t)
	}
	// A chunk that is no day: whoever dropped it would drop other rows too.
	if _, err := f.pool.Exec(ctx, `SELECT set_chunk_time_interval('context_call_archive', interval '6 hours')`); err != nil {
		t.Fatal(err)
	}
	short := packDay.AddDate(0, 0, -20)
	f.row(t, short.Add(time.Hour), 1)
	if _, err := Pack(ctx, f.options(testHooks{}), short); err == nil || !strings.Contains(err.Error(), "which is not one UTC day") {
		t.Errorf("a chunk of six hours: %v", err)
	}
	f.nothingPacked(t) // an entry would keep a chunk that no release can pack
	// None of them has made the directory a place, or left a trace in it.
	var places int
	if err := f.pool.QueryRow(ctx, `SELECT count(*) FROM context_call_archive_stores`).Scan(&places); err != nil || places != 0 {
		t.Errorf("%d places (%v)", places, err)
	}
	if entries, err := os.ReadDir(f.dir); err != nil || len(entries) != 0 {
		t.Errorf("the directory: %v %v", entries, err)
	}
	for _, state := range []string{"cold", "empty", "expired"} {
		id := testdb.PutColdFile(t, f.pool, testdb.ColdFile{Day: packDay, State: state, Rows: 3})
		if _, err := Pack(ctx, f.options(testHooks{}), packDay); err == nil || !strings.Contains(err.Error(), "in the state "+state) {
			t.Errorf("a day in the state %s: %v", state, err)
		}
		if _, err := f.pool.Exec(ctx, `DELETE FROM context_call_archive_cold WHERE id = $1::uuid`, id); err != nil {
			t.Fatal(err)
		}
	}
	if got := f.files(t); len(got) > 0 {
		t.Errorf("files %q", got)
	}
}

// TestPackedDayAsked: a packed day is answered whatever became of its rows and
// of the directory; one whose file is gone, by the catalog, is not called packed.
func TestPackedDayAsked(t *testing.T) {
	f := newPackFixture(t)
	f.seed(t, 4)
	res := f.pack(t, testHooks{})
	for _, scope := range []string{"pk-a", "pk-b", "pk-gone"} {
		f.clear(t, scope)
	}
	o := f.options(testHooks{disk: func(d disk) disk { return fullDisk{d} }})
	if again, err := Pack(context.Background(), o, packDay); err != nil || !again.AlreadyPacked || again.File != res.File {
		t.Errorf("without its rows, on a full disk: %+v %v", again, err)
	}
	for _, state := range []string{"removed", "damaged", "missing"} {
		if _, err := f.pool.Exec(context.Background(), `UPDATE context_call_archive_copies SET state = $1`, state); err != nil {
			t.Fatal(err)
		}
		var no *Refusal
		if _, err := Pack(context.Background(), o, packDay); !errors.As(err, &no) || !strings.Contains(no.Reason, res.File+", as "+state) {
			t.Errorf("with its file %s: %v", state, err)
		}
	}
}

// TestStoppedAttemptGoesFirst: the next command clears what a stopped attempt
// left, whatever it answers: also when a row is all the day has left, and when it
// asks for a day that is packed. A packed day is answered even when the clearing
// fails. (A day without any row: TestAStoppedAttemptWithoutRows.)
func TestStoppedAttemptGoesFirst(t *testing.T) {
	f := newPackFixture(t)
	f.seed(t, 4)
	stop := func(day time.Time) {
		t.Helper()
		h := testHooks{after: func(n int, _ attempt) error { return map[bool]error{true: errDisk}[n == 5] },
			disk: func(d disk) disk { return brokenDisk{d, "remove file", new([]string)} }}
		if _, err := Pack(context.Background(), f.options(h), day); err == nil {
			t.Fatal("the run did not stop")
		}
		if got := f.files(t); len(got) == 0 {
			t.Fatal("the stopped run left nothing")
		}
	}
	stop(packDay)
	for _, scope := range []string{"pk-a", "pk-gone"} {
		f.clear(t, scope)
	}
	if _, err := Pack(context.Background(), f.options(testHooks{}), packDay.AddDate(0, 0, 5)); err == nil || !strings.Contains(err.Error(), "no rows of 2026-12-15") {
		t.Errorf("a day without rows: %v", err)
	}
	f.takeOwed(t, 1)
	f.nothingPacked(t)

	f.seed(t, 4)
	res := f.pack(t, testHooks{})
	next := packDay.AddDate(0, 0, 1)
	stop(next)
	broken := testHooks{disk: func(d disk) disk { return brokenDisk{d, "remove file", new([]string)} }}
	if again := f.pack(t, broken); !again.AlreadyPacked {
		t.Errorf("a packed day beside what cannot be cleared: %+v", again)
	}
	if again := f.pack(t, testHooks{}); !again.AlreadyPacked {
		t.Errorf("a packed day: %+v", again)
	}
	f.takeOwed(t, 1)
	f.packed(t, res, nil)
}

// TestStoppedElsewhere: an attempt that stopped in a place that is retired
// since does not hold up the next run, and that names the files it leaves.
func TestStoppedElsewhere(t *testing.T) {
	f := newPackFixture(t)
	f.seed(t, 4)
	var log bytes.Buffer
	defer slog.SetDefault(slog.Default())
	slog.SetDefault(slog.New(slog.NewTextHandler(&log, nil)))
	var stopped attempt
	h := testHooks{after: func(n int, a attempt) error { stopped = a; return map[bool]error{true: errDisk}[n == 3] },
		disk: func(d disk) disk { return brokenDisk{d, "remove file", new([]string)} }}
	if _, err := Pack(context.Background(), f.options(h), packDay); err == nil {
		t.Fatal("the first run did not stop")
	}
	// Retired as of a day before, as an operator may write it.
	if _, err := f.pool.Exec(context.Background(), `UPDATE context_call_archive_stores SET retired_at = now() - interval '1 day'`); err != nil {
		t.Fatal(err)
	}
	old := f.dir
	f.dir = testtree.Scratch(t)
	f.packed(t, f.pack(t, testHooks{}), nil)
	if out := log.String(); !strings.Contains(out, "retired") || !strings.Contains(out, old) || !strings.Contains(out, stopped.file()) {
		t.Errorf("the log does not name the files that stay in %s:\n%s", old, out)
	}
}

// TestPlace: a directory that is not a place for such files, or not this
// database's, is refused and left as it is.
func TestPlace(t *testing.T) {
	f := newPackFixture(t)
	f.seed(t, 4)
	ctx := context.Background()
	base := testtree.Scratch(t)
	mk := func(name string, mode os.FileMode) string {
		dir := filepath.Join(base, name)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(dir, mode); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	put := func(dir, name, text string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	refused := func(name, dir, want string) {
		t.Helper()
		list := func() (names []string) {
			_ = testtree.WalkDir(dir, func(p string, _ fs.DirEntry, _ error) error { names = append(names, p); return nil })
			return names
		}
		before := list()
		o := f.options(testHooks{})
		o.Dir = dir
		_, err := Pack(ctx, o, packDay)
		var no *Refusal
		if !errors.As(err, &no) || !strings.Contains(no.Reason, want) {
			t.Errorf("%s: %v, want %q", name, err, want)
		}
		if after := list(); !slices.Equal(before, after) {
			t.Errorf("%s: files %q, before %q", name, after, before)
		}
		if got := f.catalog(t); !slices.Equal(got, []string{"archive p1 g0 packing rows=?"}) {
			t.Errorf("%s: catalog %q", name, got)
		}
	}
	repo := mk("repo", 0o700)
	if err := os.Mkdir(filepath.Join(repo, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	shared, err := os.MkdirTemp("/tmp", "ctx-cold-test-") // 0700, and still the wrong place
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.RemoveAll(shared) }()
	link := filepath.Join(base, "link")
	if err := os.Symlink(shared, link); err != nil {
		t.Fatal(err)
	}
	refused("a relative path", "cold", "not an absolute path")
	refused("no directory", filepath.Join(base, "nope"), "no such file")
	refused("open to the group", mk("open", 0o750), "has to be 0700")
	refused("in a git tree", mk("repo/a/b", 0o700), "git working tree")
	refused("below /tmp", shared, "every process of the host can read")
	refused("a link to a place below /tmp", link, "every process of the host can read")
	half := mk("half", 0o700)
	put(half, markerName, `{"format":"ctxarc-store","ver`)
	refused("half a marker", half, "no marker this release reads")

	// A marker that could not be written is not there, and the next run writes it.
	var calls []string
	for _, fails := range []string{"create marker", "write marker", "sync marker", "publish marker"} {
		o := f.options(testHooks{disk: func(d disk) disk { return brokenDisk{d, fails, new([]string)} }})
		if _, err := Pack(ctx, o, packDay); err == nil || !strings.Contains(err.Error(), "no space left") {
			t.Errorf("%s fails: %v", fails, err)
		}
		if entries, err := os.ReadDir(f.dir); err != nil || len(entries) != 0 {
			t.Errorf("%s fails: the directory holds %v (%v)", fails, entries, err)
		}
	}
	put(f.dir, markerName+".tmp", "half of what a killed run wrote")
	o := f.options(testHooks{disk: func(d disk) disk { return brokenDisk{d, "", &calls} }, after: func(int, attempt) error { return errDisk }})
	if _, err := Pack(ctx, o, packDay); err == nil {
		t.Error("the run did not stop")
	}
	if want := []string{"remove marker", "create marker", "sync marker", "publish marker", "sync names"}; len(calls) < 5 || !slices.Equal(calls[:5], want) {
		t.Errorf("the first use calls %q, want %q", calls, want)
	}

	// The first use writes the marker, and one that a stopped run left is taken.
	f.pack(t, testHooks{})
	if _, err := f.pool.Exec(ctx, `DELETE FROM context_call_archive_copies`); err != nil {
		t.Fatal(err)
	}
	if _, err := f.pool.Exec(ctx, `DELETE FROM context_call_archive_cold`); err != nil {
		t.Fatal(err)
	}
	own, err := os.ReadFile(filepath.Join(f.dir, markerName))
	if err != nil {
		t.Fatal(err)
	}
	var m marker
	if err := json.Unmarshal(own, &m); err != nil {
		t.Fatal(err)
	}
	var id string
	if err := f.pool.QueryRow(ctx, `SELECT id::text FROM context_call_archive_stores WHERE place = $1`, f.dir).Scan(&id); err != nil || id != m.ID {
		t.Fatalf("the catalog knows %s, the marker is %s (%v)", id, m.ID, err)
	}

	refused("not mounted", mk("empty", 0o700), "Is the disk mounted?")
	other := m
	other.ID = uuid.NewString()
	twin := mk("twin", 0o700)
	put(twin, markerName, string(must(json.Marshal(other))))
	refused("another place of this database", twin, "not the place the catalog knows")
	other = m
	other.Database++
	restored := mk("restored", 0o700)
	put(restored, markerName, string(must(json.Marshal(other))))
	refused("another database of the cluster", restored, "belongs to another database")
	other = m
	other.Cluster = "1"
	put(restored, markerName, string(must(json.Marshal(other))))
	refused("another cluster", restored, "belongs to another database")

	if _, err := f.pool.Exec(ctx, `UPDATE context_call_archive_stores SET retired_at = now()`); err != nil {
		t.Fatal(err)
	}
	moved := mk("moved", 0o700)
	put(moved, markerName, string(own))
	refused("a retired place", moved, "retired")
	if _, err := f.pool.Exec(ctx, `DELETE FROM context_call_archive_stores`); err != nil {
		t.Fatal(err)
	}
	o = f.options(testHooks{})
	o.Dir = moved
	if _, err := Pack(ctx, o, packDay); err != nil {
		t.Errorf("a marker the catalog does not know yet: %v", err)
	}
	if err := f.pool.QueryRow(ctx, `SELECT id::text FROM context_call_archive_stores`).Scan(&id); err != nil || id != m.ID {
		t.Errorf("the catalog took %s for the marker %s (%v)", id, m.ID, err)
	}
}

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

// TestCallersOfLongCalls: a call's log row is written when the call ends, which
// can be days after the row of an attempt.
func TestCallersOfLongCalls(t *testing.T) {
	f := newPackFixture(t)
	f.lateLogAge = 9 * 24 * time.Hour
	f.seed(t, 8)
	if _, err := f.pool.Exec(context.Background(), `INSERT INTO context_call_archive (created_at, pipeline, scopes, call_id) VALUES ($1, 'pk', '{pk-a}', gen_random_uuid()), ($1, 'pk', '{pk-a}', NULL)`, packDay); err != nil {
		t.Fatal(err)
	}
	// A call can have more than one log row. The one that names nobody does not
	// win, first or last.
	for _, at := range []string{"-1 minute", "1 minute"} {
		if _, err := f.pool.Exec(context.Background(), `INSERT INTO context_llm_log (created_at, pipeline, model, host, metadata)
		  SELECT created_at + $1::interval, 'pk', 'm', 'h', metadata FROM context_llm_log WHERE api_key_id IS NOT NULL OR consumer_id IS NOT NULL`, at); err != nil {
			t.Fatal(err)
		}
	}
	idx := f.packed(t, f.pack(t, testHooks{}), nil)
	if idx.APIKeys[f.key] != 4 || idx.Consumers[f.consumer] != 2 || idx.RowsWithoutCaller != 2 || idx.RowsWithoutLog != 2 {
		t.Errorf("index %+v", idx)
	}
}

// brokenDisk fails one of its calls.
type brokenDisk struct {
	disk
	fails string
	calls *[]string
}

var errDisk = &fs.PathError{Op: "write", Path: "x", Err: errors.New("no space left on device")}

func (d brokenDisk) call(name string) error {
	*d.calls = append(*d.calls, name)
	if name == d.fails {
		return errDisk
	}
	return nil
}

// kind is a name without its ids.
func kind(name string) string {
	switch {
	case strings.HasPrefix(name, markerName):
		return "marker"
	case strings.Contains(name, ".ctxidx"):
		return "index"
	}
	return "file"
}

func (d brokenDisk) Create(name string) (outFile, error) {
	if err := d.call("create " + kind(name)); err != nil {
		return nil, err
	}
	f, err := d.disk.Create(name)
	return brokenFile{f, d, kind(name)}, err
}

func (d brokenDisk) Publish(from, to string) error {
	if err := d.call("publish " + kind(to)); err != nil {
		return err
	}
	return d.disk.Publish(from, to)
}

func (d brokenDisk) Sync() error { return errors.Join(d.call("sync names"), d.disk.Sync()) }

func (d brokenDisk) Open(name string) (io.ReadCloser, error) {
	if err := d.call("open " + kind(name)); err != nil {
		return nil, err
	}
	return d.disk.Open(name)
}

func (d brokenDisk) Remove(name string) error {
	return errors.Join(d.call("remove "+kind(name)), d.disk.Remove(name))
}

type brokenFile struct {
	outFile
	d    brokenDisk
	kind string
}

// Write writes half of what it is given before it fails, as a full disk does.
func (f brokenFile) Write(p []byte) (int, error) {
	if f.d.fails == "write "+f.kind {
		n, _ := f.outFile.Write(p[:len(p)/2])
		return n, errDisk
	}
	return f.outFile.Write(p)
}

func (f brokenFile) Sync() error { return errors.Join(f.d.call("sync "+f.kind), f.outFile.Sync()) }

// TestDiskFailures: whatever the directory refuses, at whatever step, the
// table is as it was, nothing is published, and nothing is left behind.
func TestDiskFailures(t *testing.T) {
	f := newPackFixture(t)
	f.seed(t, 12)
	f.pack(t, testHooks{}) // the marker
	reset := func() {
		for _, q := range []string{`DELETE FROM context_call_archive_copies`, `DELETE FROM context_call_archive_cold`} {
			if _, err := f.pool.Exec(context.Background(), q); err != nil {
				t.Fatal(err)
			}
		}
		for _, name := range f.files(t) {
			if err := os.Remove(filepath.Join(f.dir, name)); err != nil {
				t.Fatal(err)
			}
		}
	}
	reset()
	before := f.table(t)
	for _, fails := range []string{"create file", "write file", "sync file", "publish file", "open file", "create index", "write index", "sync index", "publish index"} {
		var calls []string
		_, err := Pack(context.Background(), f.options(testHooks{disk: func(d disk) disk { return brokenDisk{d, fails, &calls} }}), packDay)
		var no *Refusal
		if !errors.As(err, &no) || !strings.Contains(err.Error(), "no space left on device") {
			t.Errorf("%s fails: %v", fails, err)
		}
		if f.table(t) != before {
			t.Errorf("%s fails: the table changed", fails)
		}
		f.takeOwed(t, 1)
		f.nothingPacked(t)
	}

	// The names of the directory: once for the file, once for the index, each
	// after the name was given and before the next step. A failure there, and a
	// file that cannot be removed, leave the attempt to the next run.
	var calls []string
	res := f.pack(t, testHooks{disk: func(d disk) disk { return brokenDisk{d, "", &calls} }})
	if want := []string{"create file", "sync file", "publish file", "sync names", "open file", "create index", "sync index", "publish index", "sync names"}; !slices.Equal(calls, want) {
		t.Errorf("calls %q, want %q", calls, want)
	}
	f.packed(t, res, nil)
	reset()
	for _, fails := range []string{"sync names", "remove file"} {
		h := testHooks{disk: func(d disk) disk { return brokenDisk{d, fails, new([]string)} }}
		if fails == "remove file" {
			h.after = func(n int, _ attempt) error { return map[bool]error{true: errDisk}[n == 4] }
		}
		if _, err := Pack(context.Background(), f.options(h), packDay); err == nil || !strings.Contains(err.Error(), "the next run removes it") {
			t.Errorf("%s fails: %v", fails, err)
		}
		if got := f.catalog(t); !slices.Equal(got, []string{"archive p1 g0 packing attempt rows=?"}) {
			t.Errorf("%s fails: catalog %q", fails, got)
		}
		// And a next run that cannot remove it either packs nothing.
		if _, err := Pack(context.Background(), f.options(testHooks{disk: func(d disk) disk { return brokenDisk{d, "remove file", new([]string)} }}), packDay); err == nil || strings.Contains(err.Error(), "enter the attempt") {
			t.Errorf("%s fails: the next run took no notice: %v", fails, err)
		}
		f.packed(t, f.pack(t, testHooks{}), nil)
		reset()
	}
	if f.table(t) != before {
		t.Error("the table changed")
	}
}

// TestFreeSpace: the day is not begun when its size in the table is not free.
func TestFreeSpace(t *testing.T) {
	f := newPackFixture(t)
	f.seed(t, 4)
	h := testHooks{disk: func(d disk) disk { return fullDisk{d} }}
	if _, err := Pack(context.Background(), f.options(h), packDay); err == nil || !strings.Contains(err.Error(), "has 1000 bytes free") {
		t.Errorf("a full disk: %v", err)
	}
	f.takeOwed(t, 1)
	f.nothingPacked(t)
}

type fullDisk struct{ disk }

func (fullDisk) Free() (uint64, bool, error) { return 1000, true, nil }

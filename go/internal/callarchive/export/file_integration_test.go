//go:build integration

package export_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/klauspost/compress/zstd"

	"github.com/GottZ/ctx/internal/callarchive/arcfile"
	"github.com/GottZ/ctx/internal/callarchive/coldfile"
	"github.com/GottZ/ctx/internal/callarchive/export"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// seedGroups writes n rows a minute apart whose scopes belong to tenant A, to
// tenant B, to both and to nobody, in turn, and returns their ids, oldest
// first, with the ids of the two tenants.
func seedGroups(t *testing.T, pool *pgxpool.Pool, n int) (ids []string, a, b string) {
	t.Helper()
	ctx := context.Background()
	for _, x := range []struct {
		slug, scope string
		id          *string
	}{{"grp-a", "grp-a1", &a}, {"grp-b", "grp-b1", &b}} {
		tn, err := store.CreateTenant(ctx, pool, x.slug, x.slug)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.AssignTenantScope(ctx, pool, tn.ID, x.scope, nil); err != nil {
			t.Fatal(err)
		}
		*x.id = tn.ID
	}
	enc, err := zstd.NewWriter(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = enc.Close() }()
	scopes := [][]string{{"grp-a1"}, {"grp-b1"}, {"grp-b1", "grp-a1"}, {"grp-gone"}}
	for i := range n {
		var id string
		if err := pool.QueryRow(ctx, `INSERT INTO context_call_archive (created_at, pipeline, scopes, sensitivity, block_ids, request_z, stored_bytes)
		  VALUES (date_trunc('hour', now()) - make_interval(mins => $1), 'dream', $2::text[], $3, ARRAY[uuidv7()], $4, 1) RETURNING id::text`,
			n-i, scopes[i%len(scopes)], []string{"internal", "credentials", "public"}[i%3], enc.EncodeAll(fmt.Appendf(nil, "row %d", i), nil)).Scan(&id); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	return ids, a, b
}

// readIDs reads a file as ctx does and returns the ids in its order.
func readIDs(t *testing.T, data []byte) ([]string, *arcfile.Index) {
	t.Helper()
	var ids []string
	idx, err := arcfile.Read(bytes.NewReader(data), arcfile.ReaderOptions{}, func(r *arcfile.Row) error {
		ids = append(ids, r.ID())
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return ids, idx
}

// TestExportByTenantGroup: the rows of one tenant group stand together, each
// group oldest first and in a frame of its own; the limit takes the oldest
// rows of the window, whoever's they are.
func TestExportByTenantGroup(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	ids, a, b := seedGroups(t, pool, 12)
	pick := func(from, n int) (out []string) {
		for i := from; i < n; i += 4 {
			out = append(out, ids[i])
		}
		return out
	}
	for _, c := range []struct {
		limit, batch, rows int
	}{{0, 0, 12}, {0, 1, 12}, {0, 2, 12}, {6, 2, 6}, {12, 0, 12}, {50, 0, 12}} {
		var out bytes.Buffer
		sum, err := export.Export(ctx, pool, &out, export.Options{IncludeCredentials: true, Limit: c.limit, BatchSize: c.batch, File: arcfile.WriterOptions{WindowBytes: 1 << 20}})
		if err != nil {
			t.Fatal(err)
		}
		got, idx := readIDs(t, out.Bytes())
		want := slices.Concat(pick(0, c.rows), pick(1, c.rows), pick(2, c.rows), pick(3, c.rows))
		if !slices.Equal(got, want) {
			t.Errorf("limit %d, page %d: order\n%q\nwant\n%q", c.limit, c.batch, got, want)
		}
		if reached := c.limit > 0 && c.limit <= 12; sum.Counts.Rows != int64(c.rows) || sum.Counts.LimitReached != reached {
			t.Errorf("limit %d: counts %+v", c.limit, sum.Counts)
		}
		var owners []string
		for _, f := range idx.Frames {
			owners = append(owners, fmt.Sprint(f.Tenants, f.RowsWithoutTenant > 0))
		}
		both := []string{a, b}
		sort.Strings(both)
		if w := []string{fmt.Sprint([]string{a}, false), fmt.Sprint([]string{b}, false), fmt.Sprint(both, false), fmt.Sprint([]string{}, true)}; !slices.Equal(owners, w) {
			t.Errorf("frames of %q, want %q", owners, w)
		}
		if sum.Counts.Tenants != 2 || sum.Counts.ScopesWithoutTenant != 1 || idx.RowsWithoutLog != idx.Rows || len(idx.BlockIDs) != c.rows {
			t.Errorf("counts %+v, index %+v", sum.Counts, idx)
		}
		var migration int
		if err := pool.QueryRow(ctx, `SELECT max(version) FROM _migrations`).Scan(&migration); err != nil {
			t.Fatal(err)
		}
		if idx.Migration != migration || idx.CtxVersion == "" || idx.Archive == nil || !idx.Archive.RangeEnd.Equal(sum.Filters.Until) || idx.Archive.RangeStart != nil {
			t.Errorf("header: migration %d (want %d), ctx %q, archive %+v", idx.Migration, migration, idx.CtxVersion, idx.Archive)
		}
	}
}

// TestExportOfEqualTimes: rows of one created_at come whole and in the order
// of their ids, whatever the page cuts.
func TestExportOfEqualTimes(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `INSERT INTO context_call_archive (id, created_at, pipeline, scopes, sensitivity)
	  SELECT gen_random_uuid(), date_trunc('hour', now()) - make_interval(mins => (i / 10)::int), 'dream', ARRAY[CASE WHEN i % 3 = 0 THEN 'private' ELSE 'shared' END], 'internal' FROM generate_series(1, 40) i`); err != nil {
		t.Fatal(err)
	}
	rows, err := pool.Query(ctx, `SELECT id::text FROM context_call_archive ORDER BY created_at, id`)
	if err != nil {
		t.Fatal(err)
	}
	want, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	for _, batch := range []int{1, 3, 7, 40} {
		var out bytes.Buffer
		if _, err := export.Export(ctx, pool, &out, export.Options{IncludeCredentials: true, BatchSize: batch}); err != nil {
			t.Fatal(err)
		}
		if got, _ := readIDs(t, out.Bytes()); !slices.Equal(got, want) {
			t.Errorf("page %d: %d rows in the order\n%q\nwant\n%q", batch, len(got), got, want)
		}
	}
}

// TestExportEdgeBelowAMicrosecond: the database reads an edge in
// microseconds, and so does the range the file states.
func TestExportEdgeBelowAMicrosecond(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	ids, _, _ := seedGroups(t, pool, 4)
	var at time.Time
	if err := pool.QueryRow(ctx, `SELECT created_at FROM context_call_archive WHERE id = $1::uuid`, ids[1]).Scan(&at); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if _, err := export.Export(ctx, pool, &out, export.Options{IncludeCredentials: true, Since: at.Add(700), Until: at.Add(time.Microsecond + 700)}); err != nil {
		t.Fatal(err)
	}
	if got, _ := readIDs(t, out.Bytes()); !slices.Equal(got, ids[1:2]) {
		t.Errorf("rows %q, want %q", got, ids[1:2])
	}
}

// writeHook runs fn with the first byte written.
type writeHook struct {
	bytes.Buffer
	fn func()
}

func (h *writeHook) Write(p []byte) (int, error) {
	if h.fn != nil {
		h.fn()
		h.fn = nil
	}
	return h.Buffer.Write(p)
}

// TestExportOfRowsThatGo: rows that leave the table between the list and
// their page are missing, and the file says what it holds (#698 point 12).
func TestExportOfRowsThatGo(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	ids, _, _ := seedGroups(t, pool, 8)
	out := &writeHook{fn: func() {
		if _, err := pool.Exec(ctx, `DELETE FROM context_call_archive WHERE id = ANY($1::uuid[])`, []string{ids[1], ids[4]}); err != nil {
			t.Error(err)
		}
	}}
	sum, err := export.Export(ctx, pool, out, export.Options{IncludeCredentials: true, BatchSize: 1})
	if err != nil {
		t.Fatal(err)
	}
	got, idx := readIDs(t, out.Bytes())
	if want := []string{ids[0], ids[5], ids[2], ids[6], ids[3], ids[7]}; !slices.Equal(got, want) || sum.Counts.Rows != 6 || idx.Rows != 6 {
		t.Errorf("rows %q, want %q; counts %+v", got, want, sum.Counts)
	}
}

// TestExportOfEntriesThatNameNothing: a row the table allows is a row the
// export writes, with a NULL or an empty text among its scopes as well.
func TestExportOfEntriesThatNameNothing(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `INSERT INTO context_call_archive (pipeline, scopes, sensitivity, block_ids)
	  VALUES ('dream', ARRAY['private', NULL], 'internal', ARRAY[NULL]::uuid[]), ('dream', ARRAY[''], 'internal', '{}'), ('', ARRAY[NULL]::text[], '', NULL)`); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if _, err := export.Export(ctx, pool, &out, export.Options{IncludeCredentials: true}); err != nil {
		t.Fatal(err)
	}
	if ids, idx := readIDs(t, out.Bytes()); len(ids) != 3 || idx.RowsWithoutScope != 3 || idx.RowsWithoutBlockIDs != 3 {
		t.Errorf("%d rows, index %+v", len(ids), idx)
	}
}

// TestExportOwnerOfTheEmptyScope: a NULL among the scopes is not the scope
// with the empty name, which a tenant can own.
func TestExportOwnerOfTheEmptyScope(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	_, a, _ := seedGroups(t, pool, 0)
	if _, err := pool.Exec(ctx, `INSERT INTO context_tenant_scopes (scope, tenant_id) VALUES ('', $1::uuid)`, a); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO context_call_archive (created_at, pipeline, scopes, sensitivity)
	  VALUES (now() - interval '2 min', 'dream', ARRAY[NULL]::text[], 'internal'), (now() - interval '1 min', 'dream', ARRAY['', NULL], 'internal')`); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if _, err := export.Export(ctx, pool, &out, export.Options{}); err != nil {
		t.Fatal(err)
	}
	var owners [][]string
	if _, err := arcfile.Read(bytes.NewReader(out.Bytes()), arcfile.ReaderOptions{}, func(r *arcfile.Row) error {
		owners = append(owners, r.ScopeTenants)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if want := [][]string{{""}, {a, ""}}; !reflect.DeepEqual(owners, want) {
		t.Errorf("owners %q, want %q", owners, want)
	}
}

// TestExportWithoutTheRightToMigrations: a role that may read the archive and
// not _migrations exports and shows; the header leaves the migration out.
func TestExportWithoutTheRightToMigrations(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	seedGroups(t, pool, 4)
	if _, err := pool.Exec(ctx, `DROP ROLE IF EXISTS arch_reader; CREATE ROLE arch_reader; GRANT USAGE ON SCHEMA public TO arch_reader;
	  GRANT SELECT ON context_call_archive, context_tenant_scopes TO arch_reader`); err != nil {
		t.Fatal(err)
	}
	cfg := pool.Config()
	cfg.ConnConfig.RuntimeParams["role"] = "arch_reader"
	reader, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		reader.Close()
		_, _ = pool.Exec(ctx, `DROP OWNED BY arch_reader; DROP ROLE arch_reader`)
	})
	var out bytes.Buffer
	if _, err := export.Export(ctx, reader, &out, export.Options{IncludeCredentials: true}); err != nil {
		t.Fatal(err)
	}
	if ids, idx := readIDs(t, out.Bytes()); len(ids) != 4 || idx.Migration != 0 {
		t.Errorf("%d rows, migration %d", len(ids), idx.Migration)
	}
	if _, err := export.Show(ctx, reader, &out, export.Options{}, export.ShowOptions{}); err != nil {
		t.Error(err)
	}
	// Once there is a file it has to know which days are cold, or say that it
	// cannot.
	testdb.PutColdFile(t, pool, testdb.ColdFile{State: "cold", Day: time.Now().AddDate(0, 0, -9)})
	if _, err := export.Show(ctx, reader, &out, export.Options{}, export.ShowOptions{}); !errors.Is(err, coldfile.ErrNoRight) {
		t.Errorf("without a right to the catalog: %v", err)
	}
	if _, err := pool.Exec(ctx, `GRANT SELECT ON context_call_archive_cold, context_call_archive_copies, context_call_archive_erasures, context_call_archive_erasure_targets TO arch_reader`); err != nil {
		t.Fatal(err)
	}
	if _, err := export.Show(ctx, reader, &out, export.Options{}, export.ShowOptions{}); !errors.Is(err, export.ErrMissing) {
		t.Errorf("with it: %v", err)
	}
}

// TestShowFile: a file shows the rows the table shows, under every filter,
// with the same rows held back and the same counts.
func TestShowFile(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	seed(t, pool)
	ids, a, _ := seedGroups(t, pool, 8)
	var file bytes.Buffer
	if _, err := export.Export(ctx, pool, &file, export.Options{IncludeCredentials: true}); err != nil {
		t.Fatal(err)
	}
	lines := func(s string) []string {
		l := strings.Split(s, "\n")
		sort.Strings(l)
		return l
	}
	// The edges lie within a microsecond of a row: the table compares in
	// microseconds, and so does the file.
	var from, to time.Time
	if err := pool.QueryRow(ctx, `SELECT min(created_at), max(created_at) FROM context_call_archive WHERE id = ANY($1::uuid[])`, []string{ids[2], ids[6]}).Scan(&from, &to); err != nil {
		t.Fatal(err)
	}
	for name, opts := range map[string]export.Options{
		"all":          {IncludeCredentials: true},
		"held back":    {},
		"pipeline":     {Pipelines: []string{"dream"}},
		"call":         {CallID: callA},
		"CALL":         {CallID: strings.ToUpper(callA)},
		"scope":        {Scopes: []string{"grp-a1", "private"}, IncludeCredentials: true},
		"tenant":       {TenantID: strings.ToUpper(a), IncludeCredentials: true},
		"since, until": {Since: from.Add(700), Until: to.Add(700), Scopes: []string{"grp-a1", "grp-b1", "grp-gone"}, IncludeCredentials: true},
	} {
		view := export.ShowOptions{Content: true, ContentMax: 9}
		var want, got bytes.Buffer
		wantSum, err := export.Show(ctx, pool, &want, opts, view)
		if err != nil {
			t.Fatal(err)
		}
		gotSum, err := export.ShowFile(bytes.NewReader(file.Bytes()), &got, opts, view, arcfile.ReaderOptions{})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if wantSum.Counts.Rows == 0 || gotSum.Counts != wantSum.Counts {
			t.Errorf("%s: counts of the file %+v, of the table %+v", name, gotSum.Counts, wantSum.Counts)
		}
		if name == "since, until" && gotSum.Counts.Rows != 4 {
			t.Errorf("%s: %d rows, want 4", name, gotSum.Counts.Rows)
		}
		if g, w := lines(got.String()), lines(want.String()); !slices.Equal(g, w) {
			t.Errorf("%s: the file shows\n%s\nthe table\n%s", name, got.String(), want.String())
		}
	}
	// The limit ends the read at the row, in the order of the file.
	var got bytes.Buffer
	sum, err := export.ShowFile(bytes.NewReader(file.Bytes()), &got, export.Options{Limit: 1, Scopes: []string{"grp-a1"}, IncludeCredentials: true}, export.ShowOptions{}, arcfile.ReaderOptions{})
	if err != nil || sum.Counts.Rows != 1 || !sum.Counts.LimitReached || !strings.Contains(got.String(), "id="+ids[0]+" ") {
		t.Errorf("limit 1: %v, %+v\n%s", err, sum.Counts, got.String())
	}
}

// TestShowFileOfVersion1: a file of version 1 is shown too; it does not say
// who owns a scope, so the tenant filter refuses instead of guessing.
func TestShowFileOfVersion1(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "arcfile", "testdata", "v1-export.zst"))
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	sum, err := export.ShowFile(bytes.NewReader(data), &out, export.Options{}, export.ShowOptions{Content: true}, arcfile.ReaderOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if c := sum.Counts; c.Rows != 1 || c.SkippedCredentials != 1 || c.SkippedUnclassified != 1 || !strings.Contains(out.String(), `response: \xff\xfe not UTF-8 \x00`) {
		t.Errorf("counts %+v\n%s", c, out.String())
	}
	b, err := json.Marshal(sum.Filters)
	if err != nil || strings.Contains(string(b), "until") {
		t.Errorf("filters %s, %v: a read without an upper edge names none", b, err)
	}
	if _, err := export.ShowFile(bytes.NewReader(data), &out, export.Options{TenantID: callA}, export.ShowOptions{}, arcfile.ReaderOptions{}); !errors.Is(err, export.ErrNoOwners) {
		t.Errorf("tenant filter on version 1: %v, want ErrNoOwners", err)
	}
}

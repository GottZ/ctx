//go:build integration

// The report over the call archive's files (issue #698): which files a request
// for access or erasure needs, which it cannot rule out, and what the table
// itself still holds.
//
//	go test -tags=integration ./internal/store/ -run 'TestArchiveReport' -count=1 -v
package store_test

import (
	"context"
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

func reportIDs(files []store.ArchiveFile) (ids []string) {
	for _, f := range files {
		ids = append(ids, f.ID)
	}
	return ids
}

// reportFixture is a catalog of five files, one per day from erasureDay on.
type reportFixture struct {
	*erasureFixture
	next          string // the tenant of er-c
	key, consumer string
	// packed: rows of the tenant, its day in the table too. cold: rows of a key
	// of the tenant. noLog: cold, of er-c, callers unknown. whole: cold, of
	// er-c, its index says everything. dropped: packed, but the table has lost
	// the day.
	packed, cold, noLog, whole, dropped string
}

func newReportFixture(t *testing.T) *reportFixture {
	t.Helper()
	f := &reportFixture{erasureFixture: newErasureFixture(t),
		key: "0195a000-0000-7000-8000-00000000a001", consumer: "0195a000-0000-7000-8000-00000000b001"}
	f.next = f.p547Fixture.tenant(t, "er-n", "er-c", "")
	day := func(n int) time.Time { return erasureDay.AddDate(0, 0, n) }
	f.packed = testdb.PutColdFile(t, f.pool, testdb.ColdFile{Day: day(0), Scopes: owned(f.scope, f.tenant, 7), Blocks: []string{f.block}})
	f.cold = testdb.PutColdFile(t, f.pool, testdb.ColdFile{Day: day(1), State: "cold", Scopes: map[string]map[string]int64{f.scope: {f.tenant: 4, f.next: 2}, f.other: {f.tenant: 1}},
		Keys: map[string]int64{f.key: 3}, Callers: map[string]int64{f.consumer: 2}, WithoutBlocks: 5})
	f.noLog = testdb.PutColdFile(t, f.pool, testdb.ColdFile{Day: day(2), State: "cold", Scopes: owned("er-c", f.next, 9), WithoutLog: 9})
	f.whole = testdb.PutColdFile(t, f.pool, testdb.ColdFile{Day: day(3), State: "cold", Scopes: owned("er-c", f.next, 9)})
	f.dropped = testdb.PutColdFile(t, f.pool, testdb.ColdFile{Day: day(4), Scopes: owned(f.scope, f.tenant, 3), WithoutTenant: 1})
	testdb.PutColdFile(t, f.pool, testdb.ColdFile{Day: day(5), State: "packing", Scopes: owned(f.scope, f.tenant, 3)})
	testdb.PutColdFile(t, f.pool, testdb.ColdFile{Day: day(6), State: "empty", Scopes: owned(f.scope, f.tenant, 3)})
	return f
}

func (f *reportFixture) report(t *testing.T, q store.ArchiveQuestion) *store.ArchiveReport {
	t.Helper()
	r, err := store.ReportCallArchive(context.Background(), f.pool, q)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// TestArchiveReport asks each question once.
func TestArchiveReport(t *testing.T) {
	ctx := context.Background()
	f := newReportFixture(t)
	// The packed day in the table: a row that shows the block, one of another
	// scope of the tenant; and a row of today by the key, one by nobody known.
	f.row(t, erasureDay.Add(time.Hour), []string{f.scope}, f.block)
	f.row(t, erasureDay.Add(2*time.Hour), []string{f.other})
	if _, err := f.pool.Exec(ctx, `WITH c AS (INSERT INTO context_call_archive (call_id, pipeline, scopes) SELECT uuidv7(), 'er', '{er-c}' FROM generate_series(1, 2) RETURNING call_id),
	    l AS (INSERT INTO context_llm_log (pipeline, model, host, api_key_id, metadata) SELECT 'er', 'm', 'h', $1::uuid, jsonb_build_object('call_id', call_id) FROM c LIMIT 1)
	  INSERT INTO context_llm_log (pipeline, model, host, metadata) VALUES ('er', 'm', 'h', '{"call_id": "no uuid"}')`, f.key); err != nil {
		t.Fatal(err)
	}
	other := "0195a000-0000-7000-8000-00000000dead"
	since, until := erasureDay.AddDate(0, 0, 1), erasureDay.AddDate(0, 0, 3)
	for _, c := range []struct {
		name               string
		q                  store.ArchiveQuestion
		files, notExcluded []string
		access             int64
		inTable            int64
	}{
		{"a tenant", store.ArchiveQuestion{TenantIDs: []string{f.tenant}}, []string{f.packed, f.cold, f.dropped}, nil, 2, 2},
		{"a tenant of which one file cannot say whose a scope was", store.ArchiveQuestion{TenantIDs: []string{f.next}}, []string{f.cold, f.noLog, f.whole}, []string{f.dropped}, 3, 2},
		{"a scope", store.ArchiveQuestion{Scopes: []string{f.scope}}, []string{f.packed, f.cold, f.dropped}, nil, 2, 1},
		{"a key", store.ArchiveQuestion{APIKeyIDs: []string{f.key}}, []string{f.cold}, []string{f.noLog}, 1, 1},
		{"a consumer", store.ArchiveQuestion{ConsumerIDs: []string{f.consumer}}, []string{f.cold}, []string{f.noLog}, 1, 0},
		{"a block", store.ArchiveQuestion{BlockIDs: []string{f.block}}, []string{f.packed}, []string{f.cold}, 0, 1},
		{"a key nobody used", store.ArchiveQuestion{APIKeyIDs: []string{other}}, nil, []string{f.noLog}, 0, 0},
		{"a person: a key or a block", store.ArchiveQuestion{APIKeyIDs: []string{f.key}, BlockIDs: []string{other, f.block}}, []string{f.packed, f.cold}, []string{f.noLog}, 1, 2},
		{"a range alone", store.ArchiveQuestion{Since: &since, Until: &until}, []string{f.cold, f.noLog}, nil, 2, 0},
		{"a tenant in a range", store.ArchiveQuestion{TenantIDs: []string{f.tenant}, Since: &since}, []string{f.cold, f.dropped}, nil, 2, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := f.report(t, c.q)
			if got := reportIDs(r.Files); !slices.Equal(got, c.files) {
				t.Errorf("files %v, want %v", got, c.files)
			}
			if got := reportIDs(r.NotExcluded); !slices.Equal(got, c.notExcluded) {
				t.Errorf("not excluded %v, want %v", got, c.notExcluded)
			}
			if r.Access != c.access || r.InTable.Rows != c.inTable {
				t.Errorf("%d files for access and %d rows in the table, want %d and %d", r.Access, r.InTable.Rows, c.access, c.inTable)
			}
			if callers := len(c.q.APIKeyIDs)+len(c.q.ConsumerIDs) > 0; callers != (r.InTable.RowsWithoutLog != nil) || callers && *r.InTable.RowsWithoutLog != 3 {
				t.Errorf("rows without a log row: %v", r.InTable.RowsWithoutLog)
			}
		})
	}

	r := f.report(t, store.ArchiveQuestion{Scopes: []string{f.scope, f.other}, APIKeyIDs: []string{f.key}})
	i := slices.IndexFunc(r.Files, func(x store.ArchiveFile) bool { return x.ID == f.cold })
	if i < 0 {
		t.Fatal("the cold file is missing")
	}
	if m := r.Files[i].Matches; !maps.EqualFunc(m.Scope, map[string]map[string]int64{f.scope: {f.tenant: 4, f.next: 2}, f.other: {f.tenant: 1}}, maps.Equal) || !maps.Equal(m.APIKeyID, map[string]int64{f.key: 3}) || m.TenantID != nil {
		t.Errorf("rows per value %+v, want 4 and 2 of the scope by its owners, 1 of the other, 3 of the key", m)
	}
	if m := r.InTable.Matches; !maps.Equal(m.Scope, map[string]int64{f.scope: 1, f.other: 1}) || !maps.Equal(m.APIKeyID, map[string]int64{f.key: 1}) {
		t.Errorf("rows per value in the table %+v", m)
	}
	if u := r.NotExcluded[0].Unknown; !maps.Equal(u, map[string]int64{"api_key_id": 9}) {
		t.Errorf("why a file is not excluded: %v, want its 9 rows without a caller", u)
	}
}

// TestArchiveReportNamesWhatIsOpen: the places of a file with every generation
// it had, and the orders it waits for, one line per deletion. An order that is
// applied is gone from it; a deletion that stopped is listed until a later one
// of the same scopes went through.
func TestArchiveReportNamesWhatIsOpen(t *testing.T) {
	ctx := context.Background()
	f := newReportFixture(t)
	if _, err := f.pool.Exec(ctx, `WITH s AS (INSERT INTO context_call_archive_stores (id, place, note) VALUES (uuidv7(), '/cold', 'tape 3') RETURNING id)
	  INSERT INTO context_call_archive_copies (archive_id, generation, store_id, file_name, file_bytes, file_sha256, state, note)
	  SELECT $1::uuid, g.n, s.id, 'day-g' || g.n || '.ctxarc', 10, sha256('x'), g.state, g.note FROM s, (VALUES (1, 'replaced', NULL), (2, 'offline', 'in the safe')) AS g(n, state, note)`, f.cold); err != nil {
		t.Fatal(err)
	}
	if _, err := f.pool.Exec(ctx, `UPDATE context_call_archive_cold SET generation = 2 WHERE id = $1::uuid`, f.cold); err != nil {
		t.Fatal(err)
	}
	q := store.ArchiveQuestion{TenantIDs: []string{f.tenant}}
	if r := f.report(t, q); r.Erasure != 0 || len(r.Unfinished) != 0 {
		t.Fatalf("before any deletion: %+v", r)
	}
	// A clear that stops at its first delete. Neither a purge of the scope, nor a
	// clear of another one, nor one of the same names for their next owner does
	// what it left.
	f.row(t, time.Now(), []string{f.scope})
	eraseLockProbe(t, f.pool, 1)
	clearing := store.ArchiveClear{TenantID: f.tenant, Scopes: []string{f.scope, f.other}, Stamp: f.stamp}
	if _, err := store.ClearCallArchive(ctx, f.pool, clearing); err == nil {
		t.Fatal("premise: the clear went through")
	}
	if _, err := f.purge(ctx, store.PurgeQuery{Scope: f.scope}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ClearCallArchive(ctx, f.pool, store.ArchiveClear{Scopes: []string{"er-c"}}); err != nil { // of other scopes
		t.Fatal(err)
	}
	if _, err := f.pool.Exec(ctx, `INSERT INTO context_call_archive_erasures (deletion_id, reason, covers, scopes, as_of, completed_at, tenant_id)
	    VALUES (uuidv7(), 'clear', 'scopes', $1::text[], now(), now(), $2::uuid)`, []string{f.scope, f.other}, f.next); err != nil { // of the names, for another tenant
		t.Fatal(err)
	}
	r := f.report(t, q)
	if len(r.Unfinished) != 1 || r.Unfinished[0].Reason != "clear" || !slices.Equal(r.Unfinished[0].Scopes, []string{f.scope, f.other}) || *r.Unfinished[0].TenantID != f.tenant {
		t.Fatalf("unfinished: %+v, want the clear that stopped", r.Unfinished)
	}
	if r.Erasure != 3 {
		t.Errorf("%d files wait for an order, want the tenant's 3", r.Erasure)
	}
	i := slices.IndexFunc(r.Files, func(x store.ArchiveFile) bool { return x.ID == f.cold })
	c := r.Files[i]
	if len(c.Erasures) != 2 || c.Erasures[0].Reason != "clear" || c.Erasures[1].Reason != "purge" || c.Erasures[1].Orders != 1 || *c.Erasures[1].RequestID != f.stamp.RequestID {
		t.Errorf("the open orders of the cold file: %+v, want the clear's and the purge's", c.Erasures)
	}
	if c.Name != "day-g2.ctxarc" || c.Reachable || len(c.Copies) != 2 || c.Copies[1].File != "day-g1.ctxarc" || c.Copies[1].State != "replaced" || c.Copies[1].SHA256 == "" ||
		*c.Copies[0].Note != "in the safe" || *c.Copies[0].PlaceNote != "tape 3" || c.Copies[1].Note != nil {
		t.Errorf("the places of the cold file: %q reachable %t %+v", c.Name, c.Reachable, c.Copies)
	}
	// The clear again; the purge's order is applied to the file.
	if _, err := store.ClearCallArchive(ctx, f.pool, clearing); err != nil {
		t.Fatal(err)
	}
	if _, err := f.pool.Exec(ctx, `UPDATE context_call_archive_erasure_targets g SET applied_at = now(), applied_generation = 3, rows_removed = 1
	   FROM context_call_archive_erasures e WHERE e.id = g.erasure_id AND e.reason = 'purge'`); err != nil {
		t.Fatal(err)
	}
	r = f.report(t, q)
	if len(r.Unfinished) != 0 {
		t.Errorf("unfinished after the same clear went through: %+v", r.Unfinished)
	}
	for _, x := range r.Files {
		if len(x.Erasures) != 2 || slices.ContainsFunc(x.Erasures, func(e store.ArchiveErasures) bool { return e.Reason != "clear" }) {
			t.Errorf("file %s waits for %+v, want the two clears alone", x.ID, x.Erasures)
		}
	}
}

// TestArchiveReportNamesAFileThatWaitsForTheAsker: a file can wait for an order
// of a tenant that its index does not know: its rows name another's scope alone
// and show a block of the tenant. Asked for the tenant after its delete, the
// report names the file; the ids of the blocks are nowhere else by then.
func TestArchiveReportNamesAFileThatWaitsForTheAsker(t *testing.T) {
	ctx := context.Background()
	f := newReportFixture(t)
	file := testdb.PutColdFile(t, f.pool, testdb.ColdFile{Day: erasureDay.AddDate(0, 0, 9), State: "cold", Scopes: owned("er-c", f.next, 2), Blocks: []string{f.block}})
	since := erasureDay.AddDate(0, 0, 9)
	ofTenant := store.ArchiveQuestion{TenantIDs: []string{f.tenant}, Since: &since}
	if r := f.report(t, ofTenant); len(r.Files) != 0 {
		t.Fatalf("before the deletion: %+v", r.Files)
	}
	if _, err := f.purge(ctx, store.PurgeQuery{Scope: f.scope, Filter: store.PurgeFilter{Category: "learnings"}}); err != nil {
		t.Fatal(err)
	}
	r := f.report(t, ofTenant)
	if got := reportIDs(r.Files); !slices.Equal(got, []string{file}) || r.Erasure != 1 || r.Access != 0 || len(r.Files[0].Erasures) != 1 || *r.Files[0].Erasures[0].TenantID != f.tenant {
		t.Errorf("asked for the tenant: files %v, %d for erasure, %d for access, want %s for erasure alone", got, r.Erasure, r.Access, file)
	}
	if r := f.report(t, store.ArchiveQuestion{TenantIDs: []string{"0195a000-0000-7000-8000-00000000dead"}, Since: &since}); len(r.Files) != 0 {
		t.Errorf("asked for another tenant: %+v", r.Files)
	}
	// An order over scopes names them itself.
	if _, err := f.pool.Exec(ctx, `WITH o AS (INSERT INTO context_call_archive_erasures (deletion_id, reason, covers, scopes, as_of, completed_at) VALUES (uuidv7(), 'clear', 'scopes', '{er-gone,er-c}', now(), now()) RETURNING id)
	  INSERT INTO context_call_archive_erasure_targets (erasure_id, archive_id) SELECT id, $1::uuid FROM o`, file); err != nil {
		t.Fatal(err)
	}
	if r := f.report(t, store.ArchiveQuestion{Scopes: []string{"er-gone"}, Since: &since}); r.Erasure != 1 || r.Access != 0 {
		t.Errorf("asked for a scope of the order: %+v", r)
	}
	if _, err := f.pool.Exec(ctx, `UPDATE context_call_archive_erasure_targets SET applied_at = now(), applied_generation = 2, rows_removed = 1`); err != nil {
		t.Fatal(err)
	}
	if r := f.report(t, ofTenant); len(r.Files) != 0 {
		t.Errorf("once the order is applied: %+v", r.Files)
	}
}

// TestArchiveReportWaitsForADayBeingDropped: the report reads the catalog and
// the table on one side of a drop, so it waits for one that runs.
func TestArchiveReportWaitsForADayBeingDropped(t *testing.T) {
	ctx := testdb.HangGuard(t)
	f := newErasureFixture(t)
	inFile := f.row(t, erasureDay.Add(time.Hour), []string{f.scope})
	file := testdb.PutColdFile(t, f.pool, testdb.ColdFile{Day: erasureDay, Scopes: owned(f.scope, f.tenant, 1)})
	d := f.beginDrop(t)
	if err := d.lock(ctx); err != nil {
		t.Fatal(err)
	}
	if err := d.drop(ctx, file, []string{inFile}); err != nil {
		t.Fatal(err)
	}
	type answer struct {
		r   *store.ArchiveReport
		err error
	}
	done := make(chan answer, 1)
	go func() {
		r, err := store.ReportCallArchive(ctx, f.pool, store.ArchiveQuestion{Scopes: []string{f.scope}})
		done <- answer{r, err}
	}()
	erasureWait(t, "the report waits for the erase lock", func() bool { return testdb.EraseLockWaiters(t, f.pool) == 1 })
	if err := d.tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	a := <-done
	if a.err != nil {
		t.Fatal(a.err)
	}
	if a.r.InTable.Rows != 0 || a.r.Access != 1 || len(a.r.Files) != 1 || a.r.Files[0].State != "cold" {
		t.Errorf("%d rows in the table and %d files for access (%+v), want none and the file", a.r.InTable.Rows, a.r.Access, a.r.Files)
	}
}

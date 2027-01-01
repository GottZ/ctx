//go:build integration

// The erasure orders of the call archive (issue #698, layer 2): every hard
// deletion names, in its own transactions, each file of the catalog that may
// hold what it deletes, also beside a transaction that takes a day out of the
// table at the same moment; and none names a file for what belongs to the next
// owner of a scope name.
//
// No release writes the catalog yet: its rows are made by hand
// (testdb.PutColdFile), and the transaction that drops a day is written here in
// the order the design gives it (erase lock, chunk, rows the file lacks, drop,
// those rows back, catalog).
//
//	go test -tags=integration ./internal/store/ -run 'TestErasure' -count=1 -v
package store_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// erasureDay is the day the tests' files hold: past, so that every order is
// younger than its rows.
var erasureDay = time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)

type erasureFixture struct {
	*p547Fixture
	tenant, scope, other string // other: a second scope of the tenant
	block                string // in scope
	stamp                store.AuditStamp
}

func newErasureFixture(t *testing.T) *erasureFixture {
	t.Helper()
	f := &erasureFixture{p547Fixture: newP547Fixture(t), scope: "er-a", other: "er-b",
		stamp: store.APIStamp("0195a000-0000-7000-8000-00000000c0de", "er-request")}
	f.tenant = f.p547Fixture.tenant(t, "er", f.scope, f.other)
	f.block = f.p547Fixture.block(t, f.scope, "er block")
	return f
}

// row puts one row into the archive's table and returns its id.
func (f *erasureFixture) row(t *testing.T, at time.Time, scopes []string, blocks ...string) (id string) {
	t.Helper()
	if err := f.pool.QueryRow(context.Background(), `INSERT INTO context_call_archive (created_at, pipeline, scopes, block_ids)
	  VALUES ($1, 'er', $2::text[], $3::uuid[]) RETURNING id::text`, at, scopes, blocks).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

func owned(scope, tenant string, rows int64) map[string]map[string]int64 {
	return map[string]map[string]int64{scope: {tenant: rows}}
}

// erasureOrder is an order as a file names it.
type erasureOrder struct {
	Deletion, Reason, Covers, Tenant, Actor, Request string
	Blocks, Scopes                                   []string
	AsOf                                             time.Time
	Complete                                         bool
}

// orders lists the orders that name the file id, oldest first; "" lists all.
func (f *erasureFixture) orders(t *testing.T, id string) []erasureOrder {
	t.Helper()
	rows, err := f.pool.Query(context.Background(), `SELECT e.deletion_id::text, e.reason, e.covers, coalesce(e.tenant_id::text, ''),
	         coalesce(e.actor_key_id::text, ''), coalesce(e.request_id, ''), e.block_ids::text[], e.scopes, e.as_of, e.completed_at IS NOT NULL
	    FROM context_call_archive_erasures e
	   WHERE $1 = '' OR EXISTS (SELECT 1 FROM context_call_archive_erasure_targets g WHERE g.erasure_id = e.id AND g.archive_id::text = $1 AND g.applied_at IS NULL)
	   ORDER BY e.created_at, e.id`, id)
	if err != nil {
		t.Fatal(err)
	}
	out, err := pgx.CollectRows(rows, pgx.RowToStructByPos[erasureOrder])
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func (f *erasureFixture) purge(ctx context.Context, q store.PurgeQuery) (*store.PurgeResult, error) {
	q.AllTenants, q.Stamp = true, f.stamp
	dry, err := store.PurgeScope(ctx, f.pool, q)
	if err != nil {
		return nil, err
	}
	q.ConfirmBlocks = &dry.Counted.Blocks
	return store.PurgeScope(ctx, f.pool, q)
}

// erasurePath is one way to delete rows of the archive for good.
type erasurePath struct {
	name, reason string
	// covers of the orders that must name a file with the path's rows.
	covers string
	// blocks: the path's rows show f.block; else they show none.
	blocks bool
	// byName: a server admin's, of a scope whoever owns it.
	byName bool
	run    func(ctx context.Context, f *erasureFixture) (*store.ColdArchives, error)
}

var erasurePaths = []erasurePath{
	{"a filtered purge", "purge", "blocks", true, false, func(ctx context.Context, f *erasureFixture) (*store.ColdArchives, error) {
		res, err := f.purge(ctx, store.PurgeQuery{Scope: f.scope, Filter: store.PurgeFilter{Category: "learnings"}})
		if err != nil {
			return nil, err
		}
		return res.ColdArchives, nil
	}},
	{"a purge of a whole scope, its blocks", "purge", "blocks", true, false, func(ctx context.Context, f *erasureFixture) (*store.ColdArchives, error) {
		res, err := f.purge(ctx, store.PurgeQuery{Scope: f.scope})
		if err != nil {
			return nil, err
		}
		return res.ColdArchives, nil
	}},
	{"a purge of a whole scope, its rows without blocks", "purge", "scopes_without_blocks", false, false, func(ctx context.Context, f *erasureFixture) (*store.ColdArchives, error) {
		res, err := f.purge(ctx, store.PurgeQuery{Scope: f.scope})
		if err != nil {
			return nil, err
		}
		return res.ColdArchives, nil
	}},
	{"a clear of a tenant", "clear", "scopes", true, false, func(ctx context.Context, f *erasureFixture) (*store.ColdArchives, error) {
		res, err := store.ClearCallArchive(ctx, f.pool, store.ArchiveClear{TenantID: f.tenant, Scopes: []string{f.scope, f.other}, Stamp: f.stamp})
		return res.ColdArchives, err
	}},
	{"a clear of a scope by its name", "clear", "scopes", false, true, func(ctx context.Context, f *erasureFixture) (*store.ColdArchives, error) {
		res, err := store.ClearCallArchive(ctx, f.pool, store.ArchiveClear{Scopes: []string{f.scope}, Stamp: f.stamp})
		return res.ColdArchives, err
	}},
	{"the delete of a tenant, its blocks", "tenant_delete", "blocks", true, false, func(ctx context.Context, f *erasureFixture) (*store.ColdArchives, error) {
		if err := store.PruneTenant(ctx, f.pool, f.tenant, f.stamp); err != nil {
			return nil, err
		}
		return store.TenantColdArchives(ctx, f.pool, f.tenant), nil
	}},
	{"the delete of a tenant, its scopes", "tenant_delete", "scopes", false, false, func(ctx context.Context, f *erasureFixture) (*store.ColdArchives, error) {
		if err := store.PruneTenant(ctx, f.pool, f.tenant, f.stamp); err != nil {
			return nil, err
		}
		return store.TenantColdArchives(ctx, f.pool, f.tenant), nil
	}},
}

// file puts a file into the catalog that holds rows of the path.
func (p erasurePath) file(t *testing.T, f *erasureFixture, c testdb.ColdFile) string {
	t.Helper()
	c.Scopes = owned(f.scope, f.tenant, 3)
	if p.blocks {
		c.Blocks = append(c.Blocks, f.block)
	} else {
		c.WithoutBlocks = 3
	}
	if p.covers == "blocks" { // found by the block, whatever scope the rows name
		c.Scopes = owned("er-elsewhere", store.DefaultTenantID, 3)
	}
	return testdb.PutColdFile(t, f.pool, c)
}

// TestErasureOrdersNameTheFiles: each deletion names every published file that
// may hold its rows and no other, says so in its answer, and its order says
// who deleted what, as of when.
func TestErasureOrdersNameTheFiles(t *testing.T) {
	ctx := context.Background()
	for _, p := range erasurePaths {
		t.Run(p.name, func(t *testing.T) {
			f := newErasureFixture(t)
			keep := f.p547Fixture.block(t, "private", "er kept block")
			day := func(n int) time.Time { return erasureDay.AddDate(0, 0, n) }
			hits := map[string]string{
				"packed": p.file(t, f, testdb.ColdFile{Day: day(0)}),
				"cold":   p.file(t, f, testdb.ColdFile{Day: day(1), State: "cold"}),
			}
			misses := map[string]string{
				"a file of other blocks and scopes": testdb.PutColdFile(t, f.pool, testdb.ColdFile{Day: day(2), State: "cold",
					Scopes: owned("er-other", store.DefaultTenantID, 5), Blocks: []string{keep}, WithoutBlocks: 5}),
				"a file that is still being packed": p.file(t, f, testdb.ColdFile{Day: day(3), State: "packing"}),
				"a file that is empty by now":       p.file(t, f, testdb.ColdFile{Day: day(4), State: "empty"}),
				"a file that has expired":           p.file(t, f, testdb.ColdFile{Day: day(5), State: "expired"}),
			}
			if !p.blocks && p.reason == "purge" {
				misses["a file of the scope whose every row shows a block"] = testdb.PutColdFile(t, f.pool, testdb.ColdFile{Day: day(6),
					Scopes: owned(f.scope, f.tenant, 2), Blocks: []string{keep}})
			}
			before := time.Now()
			got, err := p.run(ctx, f)
			if err != nil {
				t.Fatal(err)
			}
			if want := (store.ColdArchives{Matched: 2, Pending: 2}); got == nil || *got != want {
				t.Errorf("the answer names %+v files, want %+v", got, want)
			}
			for what, id := range hits {
				os := f.orders(t, id)
				if i := slices.IndexFunc(os, func(o erasureOrder) bool { return o.Covers == p.covers }); i < 0 {
					t.Errorf("no order that covers %s names the %s file: %+v", p.covers, what, os)
				}
			}
			for what, id := range misses {
				if os := f.orders(t, id); len(os) != 0 {
					t.Errorf("%s is named by %+v", what, os)
				}
			}
			all := f.orders(t, "")
			if len(all) == 0 {
				t.Fatal("no order")
			}
			tenant := f.tenant
			if p.byName { // whoever owned the scope
				tenant = ""
			}
			for _, o := range all {
				if o.Deletion != all[0].Deletion || o.Reason != p.reason || o.Tenant != tenant || o.Actor != f.stamp.ActorKeyID || o.Request != f.stamp.RequestID || !o.Complete {
					t.Errorf("order %+v, want one deletion, reason %s, tenant %s, the stamp %+v, complete", o, p.reason, tenant, f.stamp)
				}
				if o.AsOf.Before(before.Add(-time.Minute)) || o.AsOf.After(time.Now().Add(time.Minute)) {
					t.Errorf("an order as of %s", o.AsOf)
				}
				switch o.Covers {
				case "blocks":
					if !slices.Equal(o.Blocks, []string{f.block}) {
						t.Errorf("an order for the blocks %v, want %s", o.Blocks, f.block)
					}
				case "scopes_without_blocks":
					if !slices.Equal(o.Scopes, []string{f.scope}) {
						t.Errorf("an order for the scopes %v, want %s", o.Scopes, f.scope)
					}
				case "scopes":
					if !slices.Contains(o.Scopes, f.scope) || slices.ContainsFunc(o.Scopes, func(s string) bool { return s != f.scope && s != f.other }) {
						t.Errorf("an order for the scopes %v, want those of the tenant", o.Scopes)
					}
				}
			}
		})
	}
}

// TestErasureOrdersWithoutAnyFile: the order is written although no file
// exists: it is the record a file that turns up later is held against.
func TestErasureOrdersWithoutAnyFile(t *testing.T) {
	for _, p := range erasurePaths {
		t.Run(p.name, func(t *testing.T) {
			f := newErasureFixture(t)
			if got, err := p.run(context.Background(), f); err != nil || got == nil || *got != (store.ColdArchives{}) {
				t.Fatalf("%+v, %v; want no file", got, err)
			}
			if os := f.orders(t, ""); !slices.ContainsFunc(os, func(o erasureOrder) bool { return o.Covers == p.covers && o.Complete }) {
				t.Errorf("orders %+v, want a complete one that covers %s", os, p.covers)
			}
		})
	}
}

// TestErasureOrderDryRun: a dry run of a purge says how many files the run
// would reach and how many of them wait already, and writes nothing.
func TestErasureOrderDryRun(t *testing.T) {
	ctx := context.Background()
	f := newErasureFixture(t)
	// A child of the block goes with it, although no filter of the test names it.
	if err := f.c547Link(f.pool, f.scope, "er child", f.block); err != nil {
		t.Fatal(err)
	}
	var child string
	if err := f.pool.QueryRow(ctx, `UPDATE context_blocks SET category = 'reference' WHERE title = 'er child' RETURNING id::text`).Scan(&child); err != nil {
		t.Fatal(err)
	}
	testdb.PutColdFile(t, f.pool, testdb.ColdFile{Day: erasureDay, Blocks: []string{child}})
	testdb.PutColdFile(t, f.pool, testdb.ColdFile{Day: erasureDay.AddDate(0, 0, 1), State: "cold", Scopes: owned(f.scope, f.tenant, 1), WithoutBlocks: 1})
	testdb.PutColdFile(t, f.pool, testdb.ColdFile{Day: erasureDay.AddDate(0, 0, 2), State: "empty", Blocks: []string{child}})
	dry := func(filter store.PurgeFilter) store.ColdArchives {
		t.Helper()
		res, err := store.PurgeScope(ctx, f.pool, store.PurgeQuery{Scope: f.scope, AllTenants: true, Filter: filter})
		if err != nil {
			t.Fatal(err)
		}
		return *res.ColdArchives
	}
	if got := dry(store.PurgeFilter{}); got != (store.ColdArchives{Matched: 2}) {
		t.Errorf("a dry run of the scope: %+v, want 2 files, none waiting", got)
	}
	if got := dry(store.PurgeFilter{Category: "learnings"}); got != (store.ColdArchives{Matched: 1}) {
		t.Errorf("a dry run with a filter: %+v, want the file with the block alone", got)
	}
	if os := f.orders(t, ""); len(os) != 0 {
		t.Errorf("dry runs wrote orders: %+v", os)
	}
	if _, err := store.ClearCallArchive(ctx, f.pool, store.ArchiveClear{TenantID: f.tenant, Scopes: []string{f.scope}}); err != nil {
		t.Fatal(err)
	}
	if got := dry(store.PurgeFilter{}); got != (store.ColdArchives{Matched: 2, Pending: 1}) {
		t.Errorf("a dry run after a clear: %+v, want 2 files, one of them waiting for the clear's order", got)
	}
}

// TestErasureLeavesTheFormerOwnersFiles: a scope name that belonged to another
// tenant before, whose files are still there: no deletion of the tenant that has
// it now names a file with rows of the former one alone, nor counts it, nor says
// that it waits for that one's delete. A file written while nobody owned the
// scope is named, and a server admin's clear by name reaches all of them.
func TestErasureLeavesTheFormerOwnersFiles(t *testing.T) {
	ctx := context.Background()
	for _, p := range erasurePaths {
		if p.covers == "blocks" {
			continue // a block has one owner for good
		}
		t.Run(p.name, func(t *testing.T) {
			f := newErasureFixture(t)
			former := "0195a000-0000-7000-8000-00000000f0f0"
			file := func(day int, owners map[string]int64) string {
				return testdb.PutColdFile(t, f.pool, testdb.ColdFile{Day: erasureDay.AddDate(0, 0, day), State: "cold",
					Scopes: map[string]map[string]int64{f.scope: owners, "er-former": {former: 1}}, WithoutBlocks: 2})
			}
			formers, both, nobodys := file(0, map[string]int64{former: 2}), file(1, map[string]int64{former: 1, f.tenant: 1}), file(2, map[string]int64{"": 2})
			// The former owner's delete, and one of a block of a third tenant in
			// the file of both: this tenant's dry run speaks of neither.
			if _, err := f.pool.Exec(ctx, `WITH e AS (INSERT INTO context_call_archive_erasures (deletion_id, reason, covers, scopes, as_of, completed_at, tenant_id)
			    VALUES (uuidv7(), 'tenant_delete', 'scopes', ARRAY[$1::text], now(), now(), $2::uuid) RETURNING id)
			  INSERT INTO context_call_archive_erasure_targets (erasure_id, archive_id) SELECT e.id, a::uuid FROM e, unnest($3::text[]) a`,
				f.scope, former, []string{formers, both}); err != nil {
				t.Fatal(err)
			}
			dry, err := store.PurgeScope(ctx, f.pool, store.PurgeQuery{Scope: f.scope, TenantID: f.tenant})
			if err != nil || *dry.ColdArchives != (store.ColdArchives{Matched: 2}) {
				t.Errorf("the dry run: %+v, %v; want 2 files, and nothing of what waits for others", dry.ColdArchives, err)
			}
			got, err := p.run(ctx, f)
			if err != nil {
				t.Fatal(err)
			}
			want := map[string]int{formers: 1, both: 2, nobodys: 1}
			if p.byName {
				want[formers] = 2
			}
			if n := int64(2 + want[formers] - 1); *got != (store.ColdArchives{Matched: n, Pending: n}) {
				t.Errorf("the answer: %+v, want %d files", got, n)
			}
			for file, n := range want {
				deletions := map[string]bool{}
				for _, o := range f.orders(t, file) {
					deletions[o.Deletion] = true
				}
				if len(deletions) != n {
					t.Errorf("file %s waits for %d deletions, want %d (former %s, both %s, nobody's %s)", file, len(deletions), n, formers, both, nobodys)
				}
			}
		})
	}
}

// erasureDrop is the transaction that takes the file's day out of the table.
type erasureDrop struct {
	conn *pgxpool.Conn
	tx   pgx.Tx
}

// lock takes the erase lock; it waits for the deletions that hold it.
func (f *erasureFixture) beginDrop(t *testing.T) *erasureDrop {
	t.Helper()
	conn, err := f.pool.Acquire(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	tx, err := conn.Begin(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	d := &erasureDrop{conn: conn, tx: tx}
	t.Cleanup(func() { _ = tx.Rollback(context.Background()); conn.Release() })
	return d
}

func (d *erasureDrop) lock(ctx context.Context) error {
	_, err := d.tx.Exec(ctx, testdb.HoldEraseLock)
	return err
}

// drop does the rest, up to the commit: the chunk, the rows the file lacks set
// aside, the chunk dropped, those rows back in, the catalog on cold.
func (d *erasureDrop) drop(ctx context.Context, file string, inFile []string) error {
	var chunk string
	if err := d.tx.QueryRow(ctx, `SELECT format('%I.%I', chunk_schema, chunk_name) FROM timescaledb_information.chunks
	  WHERE hypertable_name = 'context_call_archive' AND range_start = $1`, erasureDay).Scan(&chunk); err != nil {
		return fmt.Errorf("chunk: %w", err)
	}
	for _, s := range []string{
		`LOCK TABLE ` + chunk + ` IN ACCESS EXCLUSIVE MODE`,
		`CREATE TEMP TABLE er_rest ON COMMIT DROP AS SELECT * FROM ` + chunk + ` WHERE id <> ALL('{` + strings.Join(inFile, ",") + `}'::uuid[])`,
		`SELECT drop_chunks('context_call_archive', older_than => '2026-12-11Z'::timestamptz, newer_than => '2026-12-10Z'::timestamptz)`,
		`INSERT INTO context_call_archive SELECT * FROM er_rest`,
		`UPDATE context_call_archive_cold SET state = 'cold', cold_at = now() WHERE id = '` + file + `'`,
	} {
		if _, err := d.tx.Exec(ctx, s); err != nil {
			return fmt.Errorf("%.40s: %w", s, err)
		}
	}
	return nil
}

func erasureWait(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); !ok(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out: %s", what)
		}
	}
}

type erasureOutcome struct {
	cold *store.ColdArchives
	err  error
}

func (p erasurePath) start(ctx context.Context, f *erasureFixture) <-chan erasureOutcome {
	done := make(chan erasureOutcome, 1)
	go func() {
		cold, err := p.run(ctx, f)
		done <- erasureOutcome{cold, err}
	}()
	return done
}

// afterTheRace: no row of the path is left in the table, the straggler
// included, and the file, which is cold by now, is named.
func (p erasurePath) afterTheRace(t *testing.T, f *erasureFixture, file string, out erasureOutcome) {
	t.Helper()
	if out.err != nil {
		t.Fatalf("the deletion: %v", out.err)
	}
	if n := archiveRows(t, f.pool, `pipeline = 'er'`); n != 0 {
		t.Errorf("%d rows of the deletion are still in the table", n)
	}
	var state string
	if err := f.pool.QueryRow(context.Background(), `SELECT state FROM context_call_archive_cold WHERE id = $1::uuid`, file).Scan(&state); err != nil || state != "cold" {
		t.Errorf("the file is %q (%v), want cold: the day was not dropped", state, err)
	}
	if os := f.orders(t, file); !slices.ContainsFunc(os, func(o erasureOrder) bool { return o.Covers == p.covers }) {
		t.Errorf("the file holds rows of the deletion and no order that covers %s names it: %+v", p.covers, os)
	}
	if out.cold == nil || *out.cold != (store.ColdArchives{Matched: 1, Pending: 1}) {
		t.Errorf("the answer: %+v, want the one file", out.cold)
	}
}

// raceRows puts a row the file holds and one that came after it was written.
func (p erasurePath) raceRows(t *testing.T, f *erasureFixture) (inFile string) {
	t.Helper()
	var blocks []string
	if p.blocks {
		blocks = []string{f.block}
	}
	inFile = f.row(t, erasureDay.Add(10*time.Hour), []string{f.scope}, blocks...)
	f.row(t, erasureDay.Add(23*time.Hour), []string{f.scope}, blocks...)
	return inFile
}

// TestErasureWaitsForADayBeingDropped: a deletion that begins while the day is
// taken out of the table waits for the erase lock, before it holds anything the
// other transaction or a writer could need, and then finds the row that was put
// back and the file.
func TestErasureWaitsForADayBeingDropped(t *testing.T) {
	for _, p := range erasurePaths {
		t.Run(p.name, func(t *testing.T) {
			ctx := testdb.HangGuard(t)
			f := newErasureFixture(t)
			inFile := p.raceRows(t, f)
			file := p.file(t, f, testdb.ColdFile{Day: erasureDay})
			d := f.beginDrop(t)
			if err := d.lock(ctx); err != nil {
				t.Fatal(err)
			}
			if err := d.drop(ctx, file, []string{inFile}); err != nil {
				t.Fatal(err)
			}
			done := p.start(ctx, f)
			erasureWait(t, "the deletion waits for the erase lock", func() bool { return testdb.EraseLockWaiters(t, f.pool) == 1 })
			// It waits with nothing in hand but a tenant delete's turn.
			var held []string
			if err := f.pool.QueryRow(ctx, `SELECT coalesce(array_agg(l.locktype || ' ' || l.mode || coalesce(' ' || l.relation::regclass::text, '')), '{}') FROM pg_locks l
			  WHERE l.granted AND l.locktype <> 'virtualxid' AND l.pid IN (SELECT w.pid FROM pg_locks w WHERE NOT w.granted AND w.locktype = 'advisory')
			    AND NOT (l.locktype = 'advisory' AND l.classid = hashtext('ctx:tenant-delete-turn')::oid)`).Scan(&held); err != nil {
				t.Fatal(err)
			}
			if len(held) != 0 {
				t.Errorf("the deletion waits for the erase lock and holds %v", held)
			}
			if err := d.tx.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			p.afterTheRace(t, f, file, <-done)
		})
	}
}

// TestErasureHoldsOffADayBeingDropped is the other way round: the drop asks
// while the deletion is between its first statement and its commit, and gets
// the lock only after it. The deletion is stopped at the first order it writes
// by a lock on the orders' table.
func TestErasureHoldsOffADayBeingDropped(t *testing.T) {
	for _, p := range erasurePaths {
		t.Run(p.name, func(t *testing.T) {
			ctx := testdb.HangGuard(t)
			f := newErasureFixture(t)
			inFile := p.raceRows(t, f)
			file := p.file(t, f, testdb.ColdFile{Day: erasureDay})
			stop, err := f.pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = stop.Rollback(context.Background()) }()
			if _, err := stop.Exec(ctx, `LOCK TABLE context_call_archive_erasures IN SHARE MODE`); err != nil {
				t.Fatal(err)
			}
			done := p.start(ctx, f)
			erasureWait(t, "the deletion stands at its order", func() bool {
				var n int
				if err := f.pool.QueryRow(ctx, `SELECT count(*)::int FROM pg_locks WHERE NOT granted AND relation = 'context_call_archive_erasures'::regclass`).Scan(&n); err != nil {
					t.Fatal(err)
				}
				return n == 1
			})
			d := f.beginDrop(t)
			dropped := make(chan error, 1)
			go func() {
				err := d.lock(ctx)
				if err == nil {
					err = d.drop(ctx, file, []string{inFile})
				}
				if err == nil {
					err = d.tx.Commit(ctx)
				}
				dropped <- err
			}()
			erasureWait(t, "the drop waits for the deletion", func() bool { return testdb.EraseLockWaiters(t, f.pool) == 1 })
			if err := stop.Rollback(ctx); err != nil {
				t.Fatal(err)
			}
			if err := <-dropped; err != nil {
				t.Fatalf("the drop: %v", err)
			}
			p.afterTheRace(t, f, file, <-done)
		})
	}
}

// eraseLockProbe makes every statement that deletes from the archive fail in a
// transaction that does not hold the erase lock, and counts those that do; with
// failAt n the nth statement fails as a broken one would.
func eraseLockProbe(t *testing.T, pool *pgxpool.Pool, failAt int) (deletes func() int) {
	t.Helper()
	if _, err := pool.Exec(context.Background(), fmt.Sprintf(`CREATE SEQUENCE er_deletes;
	  CREATE FUNCTION er_probe() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN
	    IF NOT EXISTS (SELECT 1 FROM pg_locks l WHERE l.pid = pg_backend_pid() AND l.locktype = 'advisory' AND l.granted AND l.mode = 'ShareLock'
	                      AND l.objsubid = 2 AND l.classid = hashtext('ctx:archive-erase')::oid AND l.objid = 0) THEN
	      RAISE EXCEPTION 'a delete from the call archive without the erase lock';
	    END IF;
	    IF nextval('er_deletes') = %d THEN RAISE EXCEPTION 'the delete breaks here'; END IF;
	    RETURN NULL;
	  END $$;
	  CREATE TRIGGER er_probe BEFORE DELETE ON context_call_archive FOR EACH STATEMENT EXECUTE FUNCTION er_probe()`, failAt)); err != nil {
		t.Fatal(err)
	}
	return func() (n int) {
		if err := pool.QueryRow(context.Background(), `SELECT CASE WHEN is_called THEN last_value ELSE 0 END::int FROM er_deletes`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
}

// TestErasureHoldsTheLockInEveryTransaction: no statement of any path deletes
// from the archive before its transaction holds the erase lock.
func TestErasureHoldsTheLockInEveryTransaction(t *testing.T) {
	for _, p := range erasurePaths {
		t.Run(p.name, func(t *testing.T) {
			f := newErasureFixture(t)
			p.raceRows(t, f)
			deletes := eraseLockProbe(t, f.pool, 0)
			if _, err := p.run(context.Background(), f); err != nil {
				t.Fatal(err)
			}
			if deletes() == 0 {
				t.Error("the path deleted nothing: the probe saw no statement")
			}
		})
	}
}

// commitHook runs do after the nth commit that follows a statement with after
// in it on the pool it traces.
type commitHook struct {
	after  string
	seen   atomic.Int32
	within atomic.Bool
	do     func(n int)
}

func (h *commitHook) pool(t *testing.T, dsn string) *pgxpool.Pool {
	t.Helper()
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.Tracer = h
	pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func (h *commitHook) TraceQueryStart(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
	if strings.Contains(d.SQL, h.after) {
		h.within.Store(true)
	}
	return context.WithValue(ctx, commitHookKey{}, d.SQL == "commit" && h.within.Swap(false))
}

type commitHookKey struct{}

func (h *commitHook) TraceQueryEnd(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryEndData) {
	if after, _ := ctx.Value(commitHookKey{}).(bool); after {
		h.do(int(h.seen.Add(1)))
	}
}

// TestErasureOrderOfAStoppedPass: a pass over several batches opens its order
// before the first of them. One that stops leaves it open, with every file
// named that was there when a batch deleted: the one that was there from the
// start, and one packed between two batches. A file of rows younger than the
// order is not named. The same clear again finishes; the first order stays.
func TestErasureOrderOfAStoppedPass(t *testing.T) {
	ctx := context.Background()
	f := newErasureFixture(t)
	if _, err := f.pool.Exec(ctx, `INSERT INTO context_call_archive (created_at, pipeline, scopes)
	  SELECT $1::timestamptz + make_interval(secs => g), 'er', ARRAY[$2::text] FROM generate_series(1, 4500) g`, erasureDay, f.scope); err != nil {
		t.Fatal(err)
	}
	first := testdb.PutColdFile(t, f.pool, testdb.ColdFile{Day: erasureDay, Scopes: owned(f.scope, f.tenant, 4500), WithoutBlocks: 4500})
	deletes := eraseLockProbe(t, f.pool, 3) // batches of 2000: two go, the third breaks
	var between, younger string
	hooked := (&commitHook{after: "DELETE FROM context_call_archive x", do: func(n int) {
		if n == 1 {
			between = testdb.PutColdFile(t, f.pool, testdb.ColdFile{Day: erasureDay, Part: 2, Scopes: owned(f.scope, f.tenant, 2500), WithoutBlocks: 2500})
			younger = testdb.PutColdFile(t, f.pool, testdb.ColdFile{Day: time.Now().AddDate(0, 0, 2), Scopes: owned(f.scope, f.tenant, 1), WithoutBlocks: 1})
		}
	}}).pool(t, f.dsn)
	clearing := store.ArchiveClear{TenantID: f.tenant, Scopes: []string{f.scope, f.other}}
	res, err := store.ClearCallArchive(ctx, hooked, clearing)
	if err == nil || deletes() != 3 || res.Rows != 4000 {
		t.Fatalf("the clear: %+v, %v after %d deletes; want it to break in the third batch", res, err, deletes())
	}
	if between == "" || younger == "" {
		t.Fatal("premise: no file came between two batches")
	}
	stopped := f.orders(t, "")
	if len(stopped) != 1 || stopped[0].Complete || !slices.Equal(stopped[0].Scopes, []string{f.scope, f.other}) {
		t.Fatalf("orders after the stop: %+v, want one that is not complete", stopped)
	}
	for what, id := range map[string]string{"the file that was there": first, "the file packed between two batches": between} {
		if len(f.orders(t, id)) != 1 {
			t.Errorf("%s is not named by the clear that stopped", what)
		}
	}
	if os := f.orders(t, younger); len(os) != 0 {
		t.Errorf("a file whose every row is younger than the order is named: %+v", os)
	}
	if res.ColdArchives.Matched != 2 {
		t.Errorf("the clear that stopped says %+v, want its 2 files", res.ColdArchives)
	}

	again, err := store.ClearCallArchive(ctx, f.pool, clearing)
	if err != nil || again.Rows != 500 || again.ColdArchives.Matched != 2 {
		t.Fatalf("the clear again: %+v, %v; want the last 500 rows and the same 2 files", again, err)
	}
	if all := f.orders(t, ""); len(all) != 2 || all[0].Complete || !all[1].Complete {
		t.Errorf("orders: %+v, want the first as it was and a complete one", all)
	}
}

// TestErasureNamesAFileFromTheMiddleOfATenantDelete: a file that is published
// after the delete's pass over the archive, or after its sweeps, holds rows the
// pass or the sweeps came too late for in the table; the next step names it.
func TestErasureNamesAFileFromTheMiddleOfATenantDelete(t *testing.T) {
	for name, after := range map[string]string{
		"after the pass":   "SET completed_at = statement_timestamp()", // of the pass's order
		"after the sweeps": "DELETE FROM context_settings_audit",       // the last sweep
	} {
		t.Run(name, func(t *testing.T) {
			f := newErasureFixture(t)
			var file string
			h := &commitHook{after: after, do: func(n int) {
				if n == 1 {
					file = testdb.PutColdFile(t, f.pool, testdb.ColdFile{Day: erasureDay, Scopes: owned(f.scope, f.tenant, 1), WithoutBlocks: 1})
				}
			}}
			if err := store.PruneTenant(context.Background(), h.pool(t, f.dsn), f.tenant, f.stamp); err != nil {
				t.Fatal(err)
			}
			if file == "" {
				t.Fatal("premise: no file was published")
			}
			if os := f.orders(t, file); len(os) == 0 {
				t.Error("no order names the file")
			}
		})
	}
}

// TestErasureOrderOfAPurgeIsAsOfItsCount: what a whole-scope purge covers
// besides its blocks ends at the time it counted at, as in the table, not at
// the time it got to the archive.
func TestErasureOrderOfAPurgeIsAsOfItsCount(t *testing.T) {
	f := newErasureFixture(t)
	res, err := f.purge(context.Background(), store.PurgeQuery{Scope: f.scope})
	if err != nil {
		t.Fatal(err)
	}
	os := f.orders(t, "")
	if i := slices.IndexFunc(os, func(o erasureOrder) bool { return o.Covers == "scopes_without_blocks" }); i < 0 || !os[i].AsOf.Equal(res.AsOf) {
		t.Errorf("orders %+v, want one of the scope as of %s", os, res.AsOf)
	}
}

// TestErasureOrdersNameTheGivenTime: every order of a deletion that was given a time names
// it, that over the blocks as well. A block of then goes with what shows it.
func TestErasureOrdersNameTheGivenTime(t *testing.T) {
	ctx := context.Background()
	for name, run := range map[string]func(f *erasureFixture, at time.Time) error{
		"a purge": func(f *erasureFixture, at time.Time) error {
			_, err := f.purge(ctx, store.PurgeQuery{Scope: f.scope, AsOf: &at})
			return err
		},
		"a clear": func(f *erasureFixture, at time.Time) error {
			_, err := store.ClearCallArchive(ctx, f.pool, store.ArchiveClear{Scopes: []string{f.scope}, AsOf: &at})
			return err
		},
		"a delete of the tenant": func(f *erasureFixture, at time.Time) error {
			return store.PruneTenant(ctx, f.pool, f.tenant, f.stamp, store.PruneAsOf(at))
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newErasureFixture(t)
			var at time.Time
			if err := f.pool.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&at); err != nil {
				t.Fatal(err)
			}
			if err := run(f, at); err != nil {
				t.Fatal(err)
			}
			var covers []string
			for _, o := range f.orders(t, "") {
				covers = append(covers, o.Covers)
				if !o.AsOf.Equal(at) {
					t.Errorf("the order over %s names %s, want %s", o.Covers, o.AsOf, at)
				}
			}
			slices.Sort(covers)
			if want := map[string]string{"a purge": "[blocks scopes_without_blocks]", "a clear": "[scopes]", "a delete of the tenant": "[blocks scopes]"}[name]; fmt.Sprint(slices.Compact(covers)) != want {
				t.Errorf("orders over %v, want %s", covers, want)
			}
		})
	}
}

// TestErasureLockWithoutACallersHelp: the delete of the rows of blocks takes
// the lock itself: a caller that forgot it still deletes under it.
func TestErasureLockWithoutACallersHelp(t *testing.T) {
	ctx := context.Background()
	f := newErasureFixture(t)
	f.row(t, erasureDay, []string{f.scope}, f.block)
	deletes := eraseLockProbe(t, f.pool, 0)
	tx, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if n, err := store.DeleteArchiveOfBlocks(ctx, tx, f.tenant, []string{f.block}); err != nil || n != 1 || deletes() != 1 {
		t.Errorf("%d rows deleted, %v; want the one, under the lock", n, err)
	}
}

// TestErasurePurgeStopsInItsSecondBatch: the order of a batch of blocks goes
// with its batch: the first is written and names its file, the one that failed
// leaves none.
func TestErasurePurgeStopsInItsSecondBatch(t *testing.T) {
	ctx := context.Background()
	f := newErasureFixture(t)
	if _, err := f.pool.Exec(ctx, `INSERT INTO context_blocks (category, title, content, scope)
	  SELECT 'learnings', 'er ' || g, 'c', $1 FROM generate_series(1, 2500) g`, f.scope); err != nil {
		t.Fatal(err)
	}
	eraseLockProbe(t, f.pool, 2)
	res, err := f.purge(ctx, store.PurgeQuery{Scope: f.scope})
	if err == nil || res == nil || res.Deleted == nil || res.Deleted.Blocks != 2000 {
		t.Fatalf("the purge: %+v, %v; want it to stop after one batch", res, err)
	}
	os := f.orders(t, "")
	if len(os) != 1 || !os[0].Complete || len(os[0].Blocks) != 2000 {
		t.Fatalf("%d orders, want the first batch's with its 2000 blocks", len(os))
	}
	var left int
	if err := f.pool.QueryRow(ctx, `SELECT count(*)::int FROM context_blocks WHERE id = ANY($1::uuid[])`, os[0].Blocks).Scan(&left); err != nil || left != 0 {
		t.Errorf("%d blocks of the order still exist (%v)", left, err)
	}
}

// TestErasureOfASecondDeleteSparesTheNextOwner: a second delete of a tenant,
// late, finds the scope name in the hands of the next tenant. No order of it
// names a file of that tenant, nor the scope.
func TestErasureOfASecondDeleteSparesTheNextOwner(t *testing.T) {
	f := newErasureFixture(t)
	ctx := testdb.HangGuard(t)
	keys := false
	h := newPruneHold(func(sql string) bool {
		keys = keys || strings.Contains(sql, "DELETE FROM context_api_keys")
		return keys && isPruneTurn(sql)
	})
	second := make(chan error, 1)
	go func() { second <- store.PruneTenant(ctx, pruneHoldPool(t, f.dsn, h), f.tenant, store.AuditStamp{}) }()
	waitPruneHeld(t, h, second)
	if err := store.PruneTenant(ctx, f.pool, f.tenant, store.AuditStamp{}); err != nil {
		close(h.release)
		<-second
		t.Fatalf("first delete: %v", err)
	}
	firsts := len(f.orders(t, ""))
	next, err := store.CreateTenant(ctx, f.pool, "er", "er")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.AssignTenantScope(ctx, f.pool, next.ID, f.scope, nil); err != nil {
		t.Fatal(err)
	}
	f.row(t, time.Now(), []string{f.scope})
	file := testdb.PutColdFile(t, f.pool, testdb.ColdFile{Day: erasureDay, Scopes: owned(f.scope, next.ID, 1), WithoutBlocks: 1})

	close(h.release)
	if err := <-second; !errors.Is(err, store.ErrTenantNotFound) {
		t.Fatalf("the second delete: %v", err)
	}
	if os := f.orders(t, file); len(os) != 0 {
		t.Errorf("the second delete of a deleted tenant names the next owner's file: %+v", os)
	}
	if all := f.orders(t, ""); len(all) != firsts {
		t.Errorf("the second delete wrote orders: %+v", all[firsts:])
	}
	if n := archiveRows(t, f.pool, `pipeline = 'er'`); n != 1 {
		t.Errorf("%d of the next owner's rows left of 1", n)
	}
}

// TestErasureClearOfALostScope: a clear for a tenant, late, finds one of the
// scopes, or the only one, in the hands of the next tenant: it deletes none of
// that one's rows and names none of its files.
func TestErasureClearOfALostScope(t *testing.T) {
	ctx := context.Background()
	f := newErasureFixture(t)
	f.row(t, erasureDay, []string{"er-next"})
	next := f.p547Fixture.tenant(t, "er-n", "er-next", "")
	file := testdb.PutColdFile(t, f.pool, testdb.ColdFile{Day: erasureDay, Scopes: owned("er-next", next, 1), WithoutBlocks: 1})
	f.row(t, erasureDay, []string{f.scope})
	for want, scopes := range map[int64][]string{0: {"er-next"}, 1: {f.scope, "er-next"}} {
		res, err := store.ClearCallArchive(ctx, f.pool, store.ArchiveClear{TenantID: f.tenant, Scopes: scopes})
		if err != nil || res.Rows != want || archiveRows(t, f.pool, `scopes = '{er-next}'`) != 1 {
			t.Errorf("the clear of %v took %d rows (%v), %d of the next owner's one left", scopes, res.Rows, err, archiveRows(t, f.pool, `scopes = '{er-next}'`))
		}
	}
	if os := f.orders(t, file); len(os) != 0 {
		t.Errorf("the clear names the next owner's file: %+v", os)
	}
	if os := f.orders(t, ""); len(os) != 1 || !slices.Equal(os[0].Scopes, []string{f.scope}) {
		t.Errorf("orders %+v, want one over the scope that is still the tenant's", os)
	}
}

// TestErasureFilesOfBlocksReadsNoList: the files of a list of blocks are found
// by the index alone, whatever the planner thinks of a catalog of this size: no
// file's list is read. Each is 16 bytes per block of its day, and the planner
// does not count what reading it costs: a scan of the catalog took seconds for a
// purge batch beside a year of files, and minutes for blocks no file has.
func TestErasureFilesOfBlocksReadsNoList(t *testing.T) {
	ctx := context.Background()
	f := newErasureFixture(t)
	testdb.PutColdFile(t, f.pool, testdb.ColdFile{Day: erasureDay})
	if _, err := f.pool.Exec(ctx, `CREATE TABLE er_ids AS SELECT n, gen_random_uuid() AS id FROM generate_series(1, 20000) n;
	  INSERT INTO context_call_archive_cold SELECT (jsonb_populate_record(c, jsonb_build_object('id', gen_random_uuid(), 'part', 1 + p))).* FROM context_call_archive_cold c, generate_series(1, 40) p WHERE part = 1;
	  UPDATE context_call_archive_cold SET block_ids = (SELECT array_agg(id ORDER BY id) FROM er_ids WHERE n % 10 = part % 10) WHERE part > 1`); err != nil {
		t.Fatal(err)
	}
	if _, err := f.pool.Exec(ctx, `VACUUM ANALYZE context_call_archive_cold`); err != nil {
		t.Fatal(err)
	}
	// read runs sql, which counts files, and says how many lists were read for it.
	read := func(t *testing.T, sql string) (files, lists int) {
		t.Helper()
		tx, err := f.pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		// Of this session, with what it has not reported yet: the difference counts.
		scans := func() (n int) {
			if err := tx.QueryRow(ctx, `SELECT coalesce(sum(coalesce(s.seq_scan, 0) + coalesce(s.idx_scan, 0)), 0)::int FROM pg_stat_xact_all_tables s
			   JOIN pg_class c ON c.reltoastrelid = s.relid WHERE c.relname = 'context_call_archive_cold'`).Scan(&n); err != nil {
				t.Fatal(err)
			}
			return n
		}
		before := scans()
		if err := tx.QueryRow(ctx, sql).Scan(&files); err != nil {
			t.Fatal(err)
		}
		return files, scans() - before
	}
	for _, c := range []struct {
		name, blocks string
		files        int
	}{
		{"one block", `SELECT id FROM er_ids WHERE n = 3`, 4},
		{"a hundred blocks", `SELECT id FROM er_ids WHERE n <= 100`, 40},
		{"five batches of blocks", `SELECT id FROM er_ids WHERE n <= 10000`, 40},
		{"blocks no file has", `SELECT gen_random_uuid() FROM generate_series(1, 5000)`, 0},
		{"no block", `SELECT id FROM er_ids WHERE false`, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			if files, lists := read(t, `SELECT count(*)::int FROM ctx_call_archive_files_of(ARRAY(`+c.blocks+`))`); files != c.files || lists != 0 {
				t.Errorf("%d files, %d lists read; want %d and none", files, lists, c.files)
			}
		})
	}
	if files, lists := read(t, `SELECT count(*)::int FROM context_call_archive_cold WHERE cardinality(block_ids) + length(block_ids::text) > 10`); files != 40 || lists < 40 {
		t.Fatalf("premise: a scan that reads %d lists counts as %d", files, lists)
	}
}

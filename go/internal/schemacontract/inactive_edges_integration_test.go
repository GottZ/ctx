//go:build integration

package schemacontract

import (
	"context"
	"errors"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/testdb"
)

// The edges of an index build that the first round of issue #753 read wrong
// (review of PR #757): the REINDEX CONCURRENTLY that repairs a leftover, the
// commit that ends a build, a second read that kept parts of the first, and
// what the pause before it costs and breaks.

// The REINDEX that repairs a leftover of scopeUpdatedIndex, the second way
// PostgreSQL's documentation names for an invalid index.
const scopeUpdatedRIC = `REINDEX INDEX CONCURRENTLY ` + scopeUpdatedIndex

// The phase of a REINDEX CONCURRENTLY after it swapped the new index in: the
// declared name is the new, valid index; the old one is <name>_ccold.
const phaseWaitReadersBeforeDead = "waiting for readers before marking dead"

// rolePool opens a pool on the database of dsn as role, a LOGIN role without
// superuser that the setup statements (run by admin, %s = the role) give its
// rights. A role is cluster-wide: another test of this binary may have made
// it.
func rolePool(t *testing.T, admin *pgxpool.Pool, dsn, role string, setup ...string) *pgxpool.Pool {
	t.Helper()
	ctx := context.Background()
	stmts := append([]string{`DO $$ BEGIN IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = '` + role +
		`') THEN CREATE ROLE ` + role + ` LOGIN PASSWORD 'role757' NOSUPERUSER; END IF; END $$`}, setup...)
	for _, sql := range stmts {
		if _, err := admin.Exec(ctx, strings.ReplaceAll(sql, "%s", role)); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatalf("parse dsn: %v", err)
	}
	u.User = url.UserPassword(role, "role757")
	pool, err := pgxpool.New(ctx, u.String())
	if err != nil {
		t.Fatalf("pool of %s: %v", role, err)
	}
	t.Cleanup(pool.Close)
	return pool
}

// ownerPool is a role with the rights of ctx's role in the reference
// deployment: no superuser, no pg_read_all_stats, owner of context_blocks and
// so of its indexes. It sees the progress rows of its own builds in full.
func ownerPool(t *testing.T, admin *pgxpool.Pool, dsn string) *pgxpool.Pool {
	t.Helper()
	pool := rolePool(t, admin, dsn, "contract_owner_757",
		`GRANT USAGE, CREATE ON SCHEMA public TO %s`,
		`GRANT SELECT ON _migrations TO %s`,
		`ALTER TABLE context_blocks OWNER TO %s`)
	wantStats(t, pool, false)
	return pool
}

// statsPool is a role granted pg_read_all_stats, as docs/operations.md
// suggests for ctx's role: it sees every progress row in full.
func statsPool(t *testing.T, admin *pgxpool.Pool, dsn string) *pgxpool.Pool {
	t.Helper()
	pool := rolePool(t, admin, dsn, "contract_stats_757",
		`GRANT pg_read_all_stats TO %s`,
		`GRANT SELECT ON _migrations TO %s`)
	wantStats(t, pool, true)
	return pool
}

func wantStats(t *testing.T, pool *pgxpool.Pool, want bool) {
	t.Helper()
	var stats, super bool
	if err := pool.QueryRow(context.Background(), `SELECT pg_has_role('pg_read_all_stats', 'USAGE'),
		(SELECT rolsuper FROM pg_roles WHERE rolname = current_user)`).Scan(&stats, &super); err != nil {
		t.Fatalf("role rights: %v", err)
	}
	if stats != want || super {
		t.Fatalf("pg_read_all_stats=%v superuser=%v, want %v/false", stats, super, want)
	}
}

// waitForCommandPhase polls pg_stat_progress_create_index through pool (a
// role that reads every row) until a build of command reports phase, and
// returns its pid.
func waitForCommandPhase(t *testing.T, pool *pgxpool.Pool, command, phase string) int {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		var pid int
		err := pool.QueryRow(context.Background(),
			`SELECT pid FROM pg_stat_progress_create_index WHERE command = $1 AND phase = $2`, command, phase).Scan(&pid)
		if err == nil {
			return pid
		}
		if time.Now().After(deadline) {
			t.Fatalf("no %s in phase %q after 30s (last: %v)", command, phase, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// buildConn sends ddl on a connection of its own to dsn and returns the
// backend's pid and the outcome.
func buildConn(t *testing.T, dsn, ddl string) (uint32, <-chan error) {
	t.Helper()
	conn, err := pgx.Connect(context.Background(), dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close(context.Background()) })
	out := make(chan error, 1)
	go func() {
		_, err := conn.Exec(context.Background(), ddl)
		out <- err
	}()
	return conn.PgConn().PID(), out
}

// holdAdvisoryLock takes the session advisory lock key on a connection of
// its own; the returned func releases it.
func holdAdvisoryLock(t *testing.T, pool *pgxpool.Pool, key int) func() {
	t.Helper()
	ctx := context.Background()
	conn, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	if _, err := conn.Exec(ctx, `SELECT pg_advisory_lock($1)`, key); err != nil {
		conn.Release()
		t.Fatalf("advisory lock: %v", err)
	}
	done := false
	release := func() {
		if !done {
			done = true
			_, _ = conn.Exec(ctx, `SELECT pg_advisory_unlock($1)`, key)
			conn.Release()
		}
	}
	t.Cleanup(release)
	return release
}

// waitBlockedOnAdvisory waits until the backend pid waits for an advisory
// lock.
func waitBlockedOnAdvisory(t *testing.T, pool *pgxpool.Pool, pid uint32) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		var we string
		_ = pool.QueryRow(context.Background(), `SELECT coalesce(wait_event_type || ':' || wait_event, '') FROM pg_stat_activity WHERE pid = $1`,
			int(pid)).Scan(&we)
		if we == "Lock:advisory" {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("backend %d does not wait for the advisory lock (wait event %q)", pid, we)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// countSecondReads counts the pauses before a second read of the indexes;
// wrap, if not nil, runs in the pause instead of the wait.
func countSecondReads(t *testing.T, wrap func(ctx context.Context) error) *int {
	t.Helper()
	n := new(int)
	saved := recheckInvalidIndexWait
	t.Cleanup(func() { recheckInvalidIndexWait = saved })
	recheckInvalidIndexWait = func(ctx context.Context) error {
		*n++
		if wrap != nil {
			return wrap(ctx)
		}
		return saved(ctx)
	}
	return n
}

func wantNoBreaking(t *testing.T, view string, report Report) {
	t.Helper()
	for _, d := range report.Drifts {
		if d.Severity == SeverityBreaking {
			t.Errorf("%s: breaking drift, an enforce boot would refuse to start: %+v", view, d)
		}
	}
}

// TestCheck_InvalidIndex_ReindexConcurrentlyRepairsALeftover: REINDEX INDEX
// CONCURRENTLY of a leftover keeps the leftover INVALID and builds a copy,
// <name>_ccnew, which it swaps in at the end. From its build phase on its
// progress row names the copy, not the leftover; a role that reads the row
// (the building role itself, or one with pg_read_all_stats) read the
// leftover with no build of it, and an enforce boot during the repair
// refused to start, with a detail that said to drop the index. The REINDEX
// holds a session lock on the index it replaces through every phase; that
// lock is what ties the row to the leftover. Seen from the building role
// (the owner of the table, as ctx's role is), from a role with
// pg_read_all_stats and from a role without it, in the phases a test can
// hold: before the build (the row names the leftover), after it (the row
// names the copy: the state of the build and validation phases as well) and
// after the swap (the declared name is valid; the old index is _ccold).
func TestCheck_InvalidIndex_ReindexConcurrentlyRepairsALeftover(t *testing.T) {
	for _, tc := range []struct {
		phase   string
		hold    func(t *testing.T, pool *pgxpool.Pool) func()
		swapped bool
	}{
		{phaseWaitWriters, func(t *testing.T, pool *pgxpool.Pool) func() { return holdWriter(t, pool, "context_blocks") }, false},
		{phaseWaitSnapshots, holdSnapshot, false},
		// A reader of the table in READ COMMITTED: it holds ACCESS SHARE and
		// no snapshot, so the REINDEX passes every phase up to the swap and
		// waits for it before it marks the old index dead.
		{phaseWaitReadersBeforeDead, func(t *testing.T, pool *pgxpool.Pool) func() {
			return holdTx(t, pool, `BEGIN; SELECT count(*) FROM context_blocks`)
		}, true},
	} {
		t.Run(tc.phase, func(t *testing.T) {
			admin, dsn := testdb.SetupTestDBWithDSN(t)
			owner := ownerPool(t, admin, dsn)
			views := []struct {
				name string
				pool *pgxpool.Pool
			}{{"building role", owner}, {"pg_read_all_stats", statsPool(t, admin, dsn)}, {"reader role", readerPool(t, admin, dsn)}}
			abortedBuild(t, admin, phaseWaitWriters)

			release := tc.hold(t, admin)
			outcome := startBuild(t, owner, scopeUpdatedRIC)
			waitForCommandPhase(t, admin, "REINDEX CONCURRENTLY", tc.phase)

			reads := countSecondReads(t, nil)
			for _, v := range views {
				report := mustCheck(t, v.pool)
				wantNoBreaking(t, v.name, report)
				if tc.swapped {
					if d := findDrift(report.Drifts, "index:"+scopeUpdatedIndex); d != nil {
						t.Errorf("%s: the declared index after the swap: %+v, want no drift", v.name, d)
					}
					if d := findDrift(report.Drifts, "index:"+scopeUpdatedIndex+"_ccold"); d == nil || d.Class != ClassUnknownObject {
						t.Errorf("%s: the old index after the swap: %+v, want unknown_object", v.name, d)
					}
					continue
				}
				says := "REINDEX CONCURRENTLY, phase " + tc.phase
				if v.name == "reader role" {
					says = "cannot read"
				}
				wantInactive(t, report, "index:"+scopeUpdatedIndex, SeverityParam, "being built", says)
				// The role that sees the REINDEX is told to let it finish, not
				// to drop the index (the reader role cannot tell the two apart
				// and says both).
				if d := findDrift(report.Drifts, "index:"+scopeUpdatedIndex); v.name != "reader role" && d != nil && strings.Contains(d.Detail, "Drop it") {
					t.Errorf("%s: the detail says to drop the index in repair: %s", v.name, d.Detail)
				}
			}

			if *reads != 0 {
				t.Errorf("%d second reads while every view sees the build, want 0", *reads)
			}
			release()
			if err := <-outcome; err != nil {
				t.Fatalf("the REINDEX after the holder ended: %v", err)
			}
			for _, v := range views {
				if after := mustCheck(t, v.pool); after.Status != StatusOK {
					t.Errorf("%s after the REINDEX: status=%s drifts=%+v, want ok", v.name, after.Status, after.Drifts)
				}
			}
		})
	}
}

// TestCheck_InvalidIndex_BuildCommittingIsNotALeftover: a build ends its
// progress row and its session lock, then commits the change that makes its
// index valid. While that commit is not visible (a slow synchronous standby,
// a stalled fsync, here: an event trigger that waits), the index reads as
// invalid with no build. The pause before the second read covered only a
// second of it; a commit that took longer read as the leftover of an
// aborted build. The pg_index row of the index is updated by the build's
// transaction, which holds its transaction id until it commits: that is the
// build, however long its commit takes.
func TestCheck_InvalidIndex_BuildCommittingIsNotALeftover(t *testing.T) {
	admin, dsn := testdb.SetupTestDBWithDSN(t)
	reader := readerPool(t, admin, dsn)
	ctx := context.Background()
	for _, sql := range []string{
		// Outside public, where the contract does not read.
		`CREATE SCHEMA probe_753`,
		`CREATE FUNCTION probe_753.hold_create_index() RETURNS event_trigger LANGUAGE plpgsql AS
			$$ BEGIN PERFORM pg_advisory_xact_lock(753); END $$`,
		`CREATE EVENT TRIGGER hold_create_index_753 ON ddl_command_end WHEN TAG IN ('CREATE INDEX')
			EXECUTE FUNCTION probe_753.hold_create_index()`,
		`DROP INDEX ` + scopeUpdatedIndex,
	} {
		if _, err := admin.Exec(ctx, sql); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	release := holdAdvisoryLock(t, admin, 753)
	pid, outcome := buildConn(t, dsn, scopeUpdatedCIC)
	waitBlockedOnAdvisory(t, admin, pid)

	var progress bool
	if err := admin.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_stat_progress_create_index WHERE pid = $1)`, int(pid)).Scan(&progress); err != nil || progress {
		t.Fatalf("the build still has its progress row (%v, %v): not the state under test", progress, err)
	}
	if valid, _ := indexState(t, admin, scopeUpdatedIndex); valid {
		t.Fatal("the index reads as valid before the build committed: not the state under test")
	}
	for _, v := range []struct {
		name string
		pool *pgxpool.Pool
	}{{"building role", admin}, {"reader role", reader}} {
		report := mustCheck(t, v.pool)
		wantNoBreaking(t, v.name, report)
		wantOnly(t, report, 1)
		wantInactive(t, report, "index:"+scopeUpdatedIndex, SeverityParam, "being built", "not committed")
	}

	release()
	if err := <-outcome; err != nil {
		t.Fatalf("the build after its commit: %v", err)
	}
	if after := mustCheck(t, reader); after.Status != StatusOK {
		t.Errorf("after the commit: status=%s drifts=%+v, want ok", after.Status, after.Drifts)
	}
}

// TestCheck_InvalidIndex_UnknownLeftoverIsReadOnce: the _ccnew an aborted
// REINDEX CONCURRENTLY of a valid index leaves is no index of the manifest,
// and an invalid index of a declared name and another definition is not the
// declared index. Their drifts (unknown_object, definition_drift) are the
// same whatever a second read says, so they do not pause the check (the
// _ccnew paused every check, a second each, until someone dropped it).
func TestCheck_InvalidIndex_UnknownLeftoverIsReadOnce(t *testing.T) {
	for _, tc := range []struct {
		name   string
		object string
		class  DriftClass
		make   func(t *testing.T, pool *pgxpool.Pool)
	}{
		{"the _ccnew of an aborted REINDEX", "index:" + scopeUpdatedIndex + "_ccnew", ClassUnknownObject, func(t *testing.T, pool *pgxpool.Pool) {
			release := holdSnapshot(t, pool)
			outcome := startBuild(t, pool, scopeUpdatedRIC)
			cancelBuild(t, pool, waitForCommandPhase(t, pool, "REINDEX CONCURRENTLY", phaseWaitSnapshots), outcome)
			release()
		}},
		{"a declared name of another definition", "index:" + scopeUpdatedIndex, ClassDefinitionDrift, func(t *testing.T, pool *pgxpool.Pool) {
			if _, err := pool.Exec(context.Background(), `DROP INDEX `+scopeUpdatedIndex); err != nil {
				t.Fatalf("drop: %v", err)
			}
			release := holdSnapshot(t, pool)
			outcome := startBuild(t, pool, `CREATE INDEX CONCURRENTLY `+scopeUpdatedIndex+` ON context_blocks (title)`)
			cancelBuild(t, pool, waitForPhase(t, pool, scopeUpdatedIndex, phaseWaitSnapshots), outcome)
			release()
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pool := testdb.SetupTestDB(t)
			tc.make(t, pool)
			reads := countSecondReads(t, nil)
			report := mustCheck(t, pool)
			wantOnly(t, report, 1)
			if d := findDrift(report.Drifts, tc.object); d == nil || d.Class != tc.class || !strings.Contains(d.Detail, "INVALID") {
				t.Errorf("%s: %+v, want %s naming INVALID", tc.object, d, tc.class)
			}
			if *reads != 0 {
				t.Errorf("%d second reads, want 0", *reads)
			}
		})
	}
}

// TestCheck_InvalidIndex_SecondReadReplacesTheFirst: the second read is the
// later state of every index, not of the ones the first read found without a
// build only.
func TestCheck_InvalidIndex_SecondReadReplacesTheFirst(t *testing.T) {
	t.Run("a build first seen in the second read", func(t *testing.T) {
		pool := testdb.SetupTestDB(t)
		abortedBuild(t, pool, phaseWaitWriters)
		var release func()
		var outcome <-chan error
		countSecondReads(t, func(ctx context.Context) error {
			release = holdWriter(t, pool, "context_blocks")
			outcome = startBuild(t, pool, scopeUpdatedRIC)
			waitForCommandPhase(t, pool, "REINDEX CONCURRENTLY", phaseWaitWriters)
			return nil
		})
		wantInactive(t, mustCheck(t, pool), "index:"+scopeUpdatedIndex, SeverityParam, "being built", "REINDEX CONCURRENTLY")
		release()
		if err := <-outcome; err != nil {
			t.Fatalf("the REINDEX: %v", err)
		}
	})

	t.Run("a build seen first that is cancelled in the pause", func(t *testing.T) {
		pool := testdb.SetupTestDB(t)
		ctx := context.Background()
		abortedBuild(t, pool, phaseWaitWriters)
		const other = "idx_blocks_dream_eligible"
		var def string
		if err := pool.QueryRow(ctx, `SELECT pg_get_indexdef('public.`+other+`'::regclass)`).Scan(&def); err != nil {
			t.Fatalf("definition of %s: %v", other, err)
		}
		if _, err := pool.Exec(ctx, `DROP INDEX `+other); err != nil {
			t.Fatalf("drop %s: %v", other, err)
		}
		release := holdSnapshot(t, pool)
		outcome := startBuild(t, pool, concurrentBuild(def))
		pid := waitForPhase(t, pool, other, phaseWaitSnapshots)
		var pauses *int
		pauses = countSecondReads(t, func(ctx context.Context) error {
			if *pauses == 1 {
				cancelBuild(t, pool, pid, outcome)
			}
			return nil
		})
		report := mustCheck(t, pool)
		release()
		wantOnly(t, report, 2)
		wantInactive(t, report, "index:"+scopeUpdatedIndex, SeverityBreaking, "leftover of an aborted")
		wantInactive(t, report, "index:"+other, SeverityBreaking, "leftover of an aborted")
		// The cancelled build's index reads as a leftover first in the
		// second read: that read may meet the commit that ends a build, so it
		// is read once more (issue #761).
		if *pauses != 2 {
			t.Errorf("%d pauses, want 2", *pauses)
		}
	})

	t.Run("replaced in the pause by another definition", func(t *testing.T) {
		pool := testdb.SetupTestDB(t)
		abortedBuild(t, pool, phaseWaitWriters)
		countSecondReads(t, func(ctx context.Context) error {
			_, err := pool.Exec(ctx, `DROP INDEX `+scopeUpdatedIndex+`; CREATE INDEX `+scopeUpdatedIndex+` ON context_blocks (title)`)
			return err
		})
		report := mustCheck(t, pool)
		wantOnly(t, report, 1)
		if d := findDrift(report.Drifts, "index:"+scopeUpdatedIndex); d == nil || d.Class != ClassDefinitionDrift {
			t.Errorf("the index replaced in the pause: %+v, want definition_drift", d)
		}
	})
}

// indexOID reads the OID of a public index.
func indexOID(t *testing.T, pool *pgxpool.Pool, name string) uint32 {
	t.Helper()
	var oid uint32
	if err := pool.QueryRow(context.Background(), `SELECT ('public.'||quote_ident($1))::regclass::oid`, name).Scan(&oid); err != nil {
		t.Fatalf("oid of %s: %v", name, err)
	}
	return oid
}

// TestCheck_InvalidIndex_LeftoverFirstSeenInALaterRead (issue #761, point
// 1): the operator drops the leftover and starts the runbook's CREATE INDEX
// CONCURRENTLY inside the pause, and the second read meets the new index in
// the moment between the commit that makes it visible and the progress row
// that names it: invalid, no build seen, and its first observation. The
// second read replaced the first by name and called it the leftover, so a
// boot in mode enforce exited. An index counts as a leftover only when two
// reads a pause apart saw the same index (its OID) as one; a candidate a read
// sees first is read once more. Here the pause replaces the leftover by
// another one (another OID, as the new index of the runbook reads in that
// moment) and the next pause decides what that index is by the next read.
func TestCheck_InvalidIndex_LeftoverFirstSeenInALaterRead(t *testing.T) {
	replace := func(t *testing.T, pool *pgxpool.Pool) {
		t.Helper()
		before := indexOID(t, pool, scopeUpdatedIndex)
		abortedBuild(t, pool, phaseWaitSnapshots)
		if indexOID(t, pool, scopeUpdatedIndex) == before {
			t.Fatal("the replacement has the leftover's OID: not the case under test")
		}
	}
	for _, tc := range []struct {
		name   string
		next   func(t *testing.T, pool *pgxpool.Pool) func() // the second pause; returns what ends its holder
		pauses int
		want   func(t *testing.T, report Report)
	}{
		{"built by the next read", func(t *testing.T, pool *pgxpool.Pool) func() {
			if _, err := pool.Exec(context.Background(), `REINDEX INDEX `+scopeUpdatedIndex); err != nil {
				t.Fatalf("reindex: %v", err)
			}
			return func() {}
		}, 2, func(t *testing.T, report Report) {
			if report.Status != StatusOK {
				t.Errorf("status=%s drifts=%+v, want ok", report.Status, report.Drifts)
			}
		}},
		{"being built at the next read", func(t *testing.T, pool *pgxpool.Pool) func() {
			release := holdWriter(t, pool, "context_blocks")
			outcome := startBuild(t, pool, scopeUpdatedRIC)
			waitForCommandPhase(t, pool, "REINDEX CONCURRENTLY", phaseWaitWriters)
			return func() {
				release()
				if err := <-outcome; err != nil {
					t.Errorf("the REINDEX: %v", err)
				}
			}
		}, 2, func(t *testing.T, report Report) {
			wantNoBreaking(t, "the replacement being built", report)
			wantInactive(t, report, "index:"+scopeUpdatedIndex, SeverityParam, "being built", "REINDEX CONCURRENTLY")
		}},
		{"still a leftover at the next read", func(t *testing.T, pool *pgxpool.Pool) func() {
			return func() {}
		}, 2, func(t *testing.T, report Report) {
			wantOnly(t, report, 1)
			wantInactive(t, report, "index:"+scopeUpdatedIndex, SeverityBreaking, "leftover of an aborted")
		}},
		// A leftover replaced in every pause: the reads end after
		// maxIndexReads, and the last one counts as it reads.
		{"replaced in every pause", func(t *testing.T, pool *pgxpool.Pool) func() {
			replace(t, pool)
			return func() {}
		}, maxIndexReads - 1, func(t *testing.T, report Report) {
			wantOnly(t, report, 1)
			wantInactive(t, report, "index:"+scopeUpdatedIndex, SeverityBreaking, "leftover of an aborted")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pool := testdb.SetupTestDB(t)
			abortedBuild(t, pool, phaseWaitWriters)
			end := func() {}
			var pauses *int
			pauses = countSecondReads(t, func(ctx context.Context) error {
				if *pauses == 1 {
					replace(t, pool)
				} else {
					end = tc.next(t, pool)
				}
				return nil
			})
			report := mustCheck(t, pool)
			end()
			if *pauses != tc.pauses {
				t.Errorf("%d pauses, want %d", *pauses, tc.pauses)
			}
			tc.want(t, report)
		})
	}
}

// TestCheck_InvalidIndex_BuildInAnotherDatabaseDoesNotExcuseALeftover: two
// databases of one cluster cloned from one template carry the same OIDs.
// A build in the other database, hidden from the reader role, holds a lock
// on the other database's context_blocks, whose OID is this database's
// context_blocks' too. Only the progress row's database tells them apart.
func TestCheck_InvalidIndex_BuildInAnotherDatabaseDoesNotExcuseALeftover(t *testing.T) {
	pool, dsn := testdb.SetupTestDBWithDSN(t)
	other := testdb.SetupTestDB(t)
	ctx := context.Background()
	var here, there uint32
	if err := pool.QueryRow(ctx, `SELECT 'public.context_blocks'::regclass::oid`).Scan(&here); err != nil {
		t.Fatalf("oid here: %v", err)
	}
	if err := other.QueryRow(ctx, `SELECT 'public.context_blocks'::regclass::oid`).Scan(&there); err != nil {
		t.Fatalf("oid there: %v", err)
	}
	if here != there {
		t.Fatalf("context_blocks has OID %d here and %d in the other database: the case under test needs them equal", here, there)
	}
	reader := readerPool(t, pool, dsn)
	abortedBuild(t, pool, phaseWaitSnapshots)

	release := holdSnapshot(t, other)
	outcome := startBuild(t, other, `CREATE INDEX CONCURRENTLY idx_probe_753 ON context_blocks (title)`)
	waitForPhase(t, other, "idx_probe_753", phaseWaitSnapshots)

	wantInactive(t, mustCheck(t, reader), "index:"+scopeUpdatedIndex, SeverityBreaking, "leftover of an aborted")
	release()
	if err := <-outcome; err != nil {
		t.Fatalf("the build in the other database: %v", err)
	}
}

// TestCheck_InvalidIndex_BuildOfATransactionThatReadTheTableDoesNotExcuseALeftover:
// a transaction that planned a query on context_blocks holds a lock on each
// of its indexes, the leftover too, until it ends. A build that transaction
// then runs on another table, seen by the reader, is no build of the
// leftover: only a REINDEX CONCURRENTLY ties a lock on an index to a build
// of it.
func TestCheck_InvalidIndex_BuildOfATransactionThatReadTheTableDoesNotExcuseALeftover(t *testing.T) {
	pool, dsn := testdb.SetupTestDBWithDSN(t)
	ctx := context.Background()
	abortedBuild(t, pool, phaseWaitSnapshots)
	for _, sql := range []string{
		// Outside public, where the contract does not read.
		`CREATE SCHEMA probe_753`,
		`CREATE TABLE probe_753.t (x int)`,
		`INSERT INTO probe_753.t VALUES (1)`,
		`CREATE FUNCTION probe_753.wait(int) RETURNS int LANGUAGE plpgsql IMMUTABLE AS
			$$ BEGIN PERFORM pg_advisory_lock_shared(753); RETURN $1; END $$`,
	} {
		if _, err := pool.Exec(ctx, sql); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	release := holdAdvisoryLock(t, pool, 753)

	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close(context.Background()) })
	if _, err := conn.Exec(ctx, `BEGIN; SELECT count(*) FROM context_blocks`); err != nil {
		t.Fatalf("the reading transaction: %v", err)
	}
	var holds bool
	if err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_locks WHERE pid = $1 AND relation = 'public.`+scopeUpdatedIndex+`'::regclass)`,
		int(conn.PgConn().PID())).Scan(&holds); err != nil || !holds {
		t.Fatalf("the reading transaction holds no lock on the leftover (%v, %v): not the case under test", holds, err)
	}
	outcome := make(chan error, 1)
	go func() {
		_, err := conn.Exec(context.Background(), `CREATE INDEX idx_probe_753 ON probe_753.t (probe_753.wait(x))`)
		outcome <- err
	}()
	waitBlockedOnAdvisory(t, pool, conn.PgConn().PID())

	report := mustCheck(t, pool)
	wantOnly(t, report, 1)
	wantInactive(t, report, "index:"+scopeUpdatedIndex, SeverityBreaking, "leftover of an aborted")
	release()
	if err := <-outcome; err != nil {
		t.Fatalf("the build on probe_753.t: %v", err)
	}
}

// TestCheck_InvalidIndex_HypertableOfAnotherSchemaIsNotThisTable: the
// contract reads the schema public; a hypertable of the same name in another
// schema neither makes the public table a hypertable (a definition drift)
// nor changes the advice for its leftover to the build without CONCURRENTLY.
func TestCheck_InvalidIndex_HypertableOfAnotherSchemaIsNotThisTable(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	abortedBuild(t, pool, phaseWaitSnapshots)
	for _, sql := range []string{
		`CREATE SCHEMA probe_753`,
		`CREATE TABLE probe_753.context_blocks (t timestamptz NOT NULL)`,
		`SELECT create_hypertable('probe_753.context_blocks', by_range('t'))`,
	} {
		if _, err := pool.Exec(ctx, sql); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	report := mustCheck(t, pool)
	wantOnly(t, report, 1)
	wantInactive(t, report, "index:"+scopeUpdatedIndex, SeverityBreaking, "DROP INDEX CONCURRENTLY public."+scopeUpdatedIndex)
}

// TestRunCheckSingleFlight_CallerGoneKeepsTheStoredReport: a caller that
// goes away while the check runs (a ?refresh=1 client that timed out; the
// pause before the second read of a leftover made that window a second
// long) cancels the check on its own context. That says nothing about the
// schema: the stored report, which the re-check and /api/contract serve,
// stays, and is not replaced by an unchecked one without drifts. A deadline
// that runs out is a check that could not run: unchecked, as before.
func TestRunCheckSingleFlight_CallerGoneKeepsTheStoredReport(t *testing.T) {
	t.Setenv(EnvContractMode, "")
	pool := testdb.SetupTestDB(t)
	abortedBuild(t, pool, phaseWaitSnapshots)
	saved := recheckInvalidIndexWait
	for _, tc := range []struct {
		name   string
		end    func(context.Context) (context.Context, func())
		err    error
		stored string
	}{
		{"cancelled", func(ctx context.Context) (context.Context, func()) { return context.WithCancel(ctx) }, context.Canceled, StatusDrift},
		// The deadline runs out in the pause at the latest (it is shorter
		// than the pause).
		{"deadline", func(ctx context.Context) (context.Context, func()) {
			return context.WithTimeout(ctx, 300*time.Millisecond)
		}, context.DeadlineExceeded, StatusUnchecked},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := RunCheckSingleFlight(context.Background(), pool); err != nil {
				t.Fatalf("first check: %v", err)
			}
			ctx, end := tc.end(context.Background())
			defer end()
			countSecondReads(t, func(ctx context.Context) error {
				if errors.Is(tc.err, context.Canceled) {
					end()
				}
				return saved(ctx)
			})
			if _, err := RunCheckSingleFlight(ctx, pool); err == nil || !errors.Is(ctx.Err(), tc.err) {
				t.Fatalf("err=%v ctx=%v, want a failed check on %v", err, ctx.Err(), tc.err)
			}
			stored, ok := LatestReport()
			if !ok || stored.Status != tc.stored {
				t.Fatalf("stored report: ok=%v status=%s drifts=%+v, want %s", ok, stored.Status, stored.Drifts, tc.stored)
			}
			if tc.stored == StatusDrift {
				wantInactive(t, stored, "index:"+scopeUpdatedIndex, SeverityBreaking, "leftover of an aborted")
			}
		})
	}
}

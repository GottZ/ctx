//go:build integration

package schemacontract

import (
	"context"
	"errors"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/testdb"
)

// Issue #753: objects the contract read as present while PostgreSQL does not
// use them. The fixtures go the operator's way, not through the catalog: an
// index of migration 195 is dropped and built again with the
// CREATE INDEX CONCURRENTLY of its runbook, which is then cancelled or held in
// one of its phases; triggers and not-null constraints are changed with the
// ALTER TABLE an operator (or migration 186 above its threshold) runs.

// The index of migration 195 the tests rebuild, and the build of its runbook.
const (
	scopeUpdatedIndex = "idx_blocks_scope_updated"
	scopeUpdatedCIC   = `CREATE INDEX CONCURRENTLY idx_blocks_scope_updated ON context_blocks (scope, updated_at DESC, id DESC) WHERE NOT is_archived`
	// The phase a build reports while a writer holds the table: the catalog
	// entry is committed, indisready and indisvalid are false.
	phaseWaitWriters = "waiting for writers before build"
	// The phase a build reports while an older snapshot lives: the index is
	// built and maintained by every write (indisready), not yet valid.
	phaseWaitSnapshots = "waiting for old snapshots"
)

// holdWriter opens a transaction that holds ROW EXCLUSIVE on table: a
// concurrent build waits for it in phaseWaitWriters. The returned func ends it.
func holdWriter(t *testing.T, pool *pgxpool.Pool, table string) func() {
	t.Helper()
	return holdTx(t, pool, `BEGIN; LOCK TABLE `+table+` IN ROW EXCLUSIVE MODE`)
}

// holdSnapshot opens a REPEATABLE READ transaction that has taken its
// snapshot and holds no lock on context_blocks: a concurrent build builds and
// then waits for it in phaseWaitSnapshots.
func holdSnapshot(t *testing.T, pool *pgxpool.Pool) func() {
	t.Helper()
	return holdTx(t, pool, `BEGIN ISOLATION LEVEL REPEATABLE READ; SELECT count(*) FROM _migrations`)
}

func holdTx(t *testing.T, pool *pgxpool.Pool, sql string) func() {
	t.Helper()
	ctx := context.Background()
	conn, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatalf("acquire holder: %v", err)
	}
	if _, err := conn.Exec(ctx, sql); err != nil {
		conn.Release()
		t.Fatalf("holder %q: %v", sql, err)
	}
	done := false
	release := func() {
		if done {
			return
		}
		done = true
		_, _ = conn.Exec(ctx, `ROLLBACK`)
		conn.Release()
	}
	t.Cleanup(release)
	return release
}

// startBuild sends ddl on a connection of its own and returns its outcome.
func startBuild(t *testing.T, pool *pgxpool.Pool, ddl string) <-chan error {
	t.Helper()
	out := make(chan error, 1)
	go func() {
		_, err := pool.Exec(context.Background(), ddl)
		out <- err
	}()
	return out
}

// waitForPhase polls pg_stat_progress_create_index through pool (a role that
// reads every row) until the build of index reports phase, and returns the
// pid of the building backend.
func waitForPhase(t *testing.T, pool *pgxpool.Pool, index, phase string) int {
	t.Helper()
	ctx := context.Background()
	deadline := time.Now().Add(30 * time.Second)
	for {
		var pid int
		err := pool.QueryRow(ctx, `
SELECT p.pid FROM pg_stat_progress_create_index p
  JOIN pg_class c ON c.oid = p.index_relid
 WHERE c.relname = $1 AND p.phase = $2`, index, phase).Scan(&pid)
		if err == nil {
			return pid
		}
		if time.Now().After(deadline) {
			t.Fatalf("no build of %s in phase %q after 30s (last: %v)", index, phase, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// cancelBuild cancels the build on pid and waits for its 57014.
func cancelBuild(t *testing.T, pool *pgxpool.Pool, pid int, outcome <-chan error) {
	t.Helper()
	var ok bool
	if err := pool.QueryRow(context.Background(), `SELECT pg_cancel_backend($1)`, pid).Scan(&ok); err != nil || !ok {
		t.Fatalf("pg_cancel_backend(%d) = %v, %v", pid, ok, err)
	}
	err := <-outcome
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "57014" {
		t.Fatalf("cancelled build ended with %v, want 57014", err)
	}
}

// indexState reads indisvalid and indisready of a public index.
func indexState(t *testing.T, pool *pgxpool.Pool, name string) (valid, ready bool) {
	t.Helper()
	if err := pool.QueryRow(context.Background(), `
SELECT i.indisvalid, i.indisready FROM pg_index i
  JOIN pg_class c ON c.oid = i.indexrelid
 WHERE c.relname = $1 AND c.relnamespace = 'public'::regnamespace`, name).Scan(&valid, &ready); err != nil {
		t.Fatalf("reading pg_index of %s: %v", name, err)
	}
	return valid, ready
}

// abortedBuild leaves scopeUpdatedIndex as an aborted CREATE INDEX
// CONCURRENTLY leaves it: dropped, built again by the runbook's statement,
// and cancelled in phase (behind a writer: neither ready nor valid; behind
// an old snapshot: ready, not valid).
func abortedBuild(t *testing.T, pool *pgxpool.Pool, phase string) {
	t.Helper()
	if _, err := pool.Exec(context.Background(), `DROP INDEX `+scopeUpdatedIndex); err != nil {
		t.Fatalf("drop %s: %v", scopeUpdatedIndex, err)
	}
	var release func()
	if phase == phaseWaitWriters {
		release = holdWriter(t, pool, "context_blocks")
	} else {
		release = holdSnapshot(t, pool)
	}
	outcome := startBuild(t, pool, scopeUpdatedCIC)
	cancelBuild(t, pool, waitForPhase(t, pool, scopeUpdatedIndex, phase), outcome)
	release()
}

// readerPool opens a pool on the same database as a role without
// pg_read_all_stats, the way ctx connects in production: it reads the catalog
// and _migrations, but the progress row of another role's build shows only
// its pid and database.
func readerPool(t *testing.T, admin *pgxpool.Pool, dsn string) *pgxpool.Pool {
	t.Helper()
	ctx := context.Background()
	for _, sql := range []string{
		`CREATE ROLE contract_reader_753 LOGIN PASSWORD 'reader'`,
		`GRANT SELECT ON _migrations TO contract_reader_753`,
	} {
		if _, err := admin.Exec(ctx, sql); err != nil {
			var pgErr *pgconn.PgError
			if errors.As(err, &pgErr) && pgErr.Code == "42710" { // role exists: another test of this binary made it
				continue
			}
			t.Fatalf("%s: %v", sql, err)
		}
	}
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatalf("parse dsn: %v", err)
	}
	u.User = url.UserPassword("contract_reader_753", "reader")
	pool, err := pgxpool.New(ctx, u.String())
	if err != nil {
		t.Fatalf("reader pool: %v", err)
	}
	t.Cleanup(pool.Close)
	var stats bool
	if err := pool.QueryRow(ctx, `SELECT pg_has_role('pg_read_all_stats', 'USAGE') OR (SELECT rolsuper FROM pg_roles WHERE rolname = current_user)`).Scan(&stats); err != nil || stats {
		t.Fatalf("reader role reads every progress row (%v, %v): the hidden path is not under test", stats, err)
	}
	return pool
}

func mustCheck(t *testing.T, pool *pgxpool.Pool) Report {
	t.Helper()
	report, err := Check(context.Background(), pool)
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	return report
}

// wantInactive asserts the one drift of object: class inactive_object, the
// severity, and the substrings its detail must carry.
func wantInactive(t *testing.T, report Report, object string, sev Severity, detail ...string) {
	t.Helper()
	d := findDrift(report.Drifts, object)
	if d == nil {
		t.Fatalf("no drift for %s (status %s) — drifts: %+v", object, report.Status, report.Drifts)
	}
	if d.Class != ClassInactiveObject || d.Severity != sev {
		t.Errorf("%s: class=%s severity=%s, want inactive_object/%s", object, d.Class, d.Severity, sev)
	}
	for _, s := range detail {
		if !strings.Contains(d.Detail, s) {
			t.Errorf("%s: detail does not name %q: %s", object, s, d.Detail)
		}
	}
	if report.Status != StatusDrift {
		t.Errorf("status = %s, want drift", report.Status)
	}
}

// wantOnly asserts the number of drifts: a state read for more objects than
// the one the test changed is a wrong match, not a finding.
func wantOnly(t *testing.T, report Report, n int) {
	t.Helper()
	if len(report.Drifts) != n {
		t.Errorf("%d drifts, want %d: %+v", len(report.Drifts), n, report.Drifts)
	}
}

// TestCheck_InvalidIndex_AbortedBuildIsBreaking is the reproduction of
// #753: a cancelled CREATE INDEX CONCURRENTLY of the runbook leaves the index
// of 195 with its exact definition and indisvalid false. No read uses it, so
// for the store it is missing (its readiness probe sends the statements
// before 195); the contract read it as present and reported ok. It is
// breaking, as a missing index is: in mode enforce a boot refuses to start on
// it, and the detail says what to do.
func TestCheck_InvalidIndex_AbortedBuildIsBreaking(t *testing.T) {
	for _, tc := range []struct {
		phase string
		ready bool
		says  string
	}{
		{phaseWaitWriters, false, "indisready=false"},
		{phaseWaitSnapshots, true, "indisready=true"},
	} {
		t.Run(tc.phase, func(t *testing.T) {
			pool := testdb.SetupTestDB(t)
			abortedBuild(t, pool, tc.phase)
			if valid, ready := indexState(t, pool, scopeUpdatedIndex); valid || ready != tc.ready {
				t.Fatalf("after the cancelled build: valid=%v ready=%v, want false/%v", valid, ready, tc.ready)
			}
			report := mustCheck(t, pool)
			wantOnly(t, report, 1)
			wantInactive(t, report, "index:"+scopeUpdatedIndex, SeverityBreaking,
				"INVALID", tc.says,
				"DROP INDEX CONCURRENTLY public."+scopeUpdatedIndex,
				"CREATE INDEX CONCURRENTLY "+scopeUpdatedIndex+" ON public.context_blocks USING btree (scope, updated_at DESC, id DESC) WHERE (NOT is_archived)",
				"195_blocks_scope_updated_index.sql")
		})
	}
}

// TestCheck_InvalidIndex_BuildInProgressIsNotBreaking: a running CREATE INDEX
// CONCURRENTLY is indisvalid false too, for as long as it runs (minutes to
// hours on a large table). The contract reports it (no read uses the index
// yet) but not as breaking, so a boot in mode enforce during the runbook's
// build starts; once the build ends the contract is ok. Seen from the
// building role and from a role without pg_read_all_stats, which sees the
// progress row without its target and matches it by the lock the build holds
// on the index's table.
func TestCheck_InvalidIndex_BuildInProgressIsNotBreaking(t *testing.T) {
	for _, tc := range []struct {
		name   string
		phase  string
		reader bool
		says   string
	}{
		{"own role, behind a writer", phaseWaitWriters, false, phaseWaitWriters},
		{"own role, behind a snapshot", phaseWaitSnapshots, false, phaseWaitSnapshots},
		{"reader role, behind a writer", phaseWaitWriters, true, "cannot read"},
		{"reader role, behind a snapshot", phaseWaitSnapshots, true, "cannot read"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pool, dsn := testdb.SetupTestDBWithDSN(t)
			checker := pool
			if tc.reader {
				checker = readerPool(t, pool, dsn)
			}
			if _, err := pool.Exec(context.Background(), `DROP INDEX `+scopeUpdatedIndex); err != nil {
				t.Fatalf("drop: %v", err)
			}
			var release func()
			if tc.phase == phaseWaitWriters {
				release = holdWriter(t, pool, "context_blocks")
			} else {
				release = holdSnapshot(t, pool)
			}
			outcome := startBuild(t, pool, scopeUpdatedCIC)
			waitForPhase(t, pool, scopeUpdatedIndex, tc.phase)

			report := mustCheck(t, checker)
			wantInactive(t, report, "index:"+scopeUpdatedIndex, SeverityParam, "being built", tc.says)
			for _, d := range report.Drifts {
				if d.Severity == SeverityBreaking {
					t.Errorf("breaking drift during the build, an enforce boot would refuse to start: %+v", d)
				}
			}

			release()
			if err := <-outcome; err != nil {
				t.Fatalf("build after the holder ended: %v", err)
			}
			if after := mustCheck(t, checker); after.Status != StatusOK {
				t.Errorf("after the build: status=%s drifts=%+v, want ok", after.Status, after.Drifts)
			}
		})
	}
}

// TestCheck_InvalidIndex_AnotherBuildDoesNotExcuseALeftover: the build of
// another index does not make a leftover read as a build in progress: one the
// reader role cannot see, on another table, and one the building role sees,
// on the leftover's own table (its progress row names its own index).
func TestCheck_InvalidIndex_AnotherBuildDoesNotExcuseALeftover(t *testing.T) {
	for _, tc := range []struct {
		name   string
		reader bool
		ddl    string
	}{
		{"hidden, another table", true, `CREATE INDEX CONCURRENTLY idx_probe_753 ON context_settings (key)`},
		{"seen, the same table", false, `CREATE INDEX CONCURRENTLY idx_probe_753 ON context_blocks (title)`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pool, dsn := testdb.SetupTestDBWithDSN(t)
			checker := pool
			if tc.reader {
				checker = readerPool(t, pool, dsn)
			}
			abortedBuild(t, pool, phaseWaitSnapshots)

			release := holdSnapshot(t, pool)
			outcome := startBuild(t, pool, tc.ddl)
			waitForPhase(t, pool, "idx_probe_753", phaseWaitSnapshots)

			wantInactive(t, mustCheck(t, checker), "index:"+scopeUpdatedIndex, SeverityBreaking, "INVALID")
			release()
			if err := <-outcome; err != nil {
				t.Fatalf("build of the other index: %v", err)
			}
		})
	}
}

// TestCheck_InvalidIndex_BuildEndingBetweenTheReads: a build ends its
// progress row before the commit that makes its index valid, so one read can
// see the index invalid with no build. The index that reads so is read again
// after a pause; when it is valid by then (here: the REINDEX that ends in the
// pause), it is no drift.
func TestCheck_InvalidIndex_BuildEndingBetweenTheReads(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	abortedBuild(t, pool, phaseWaitSnapshots)

	waits := 0
	saved := recheckInvalidIndexWait
	t.Cleanup(func() { recheckInvalidIndexWait = saved })
	recheckInvalidIndexWait = func(ctx context.Context) error {
		waits++
		_, err := pool.Exec(ctx, `REINDEX INDEX `+scopeUpdatedIndex)
		return err
	}
	if report := mustCheck(t, pool); report.Status != StatusOK || waits != 1 {
		t.Errorf("status=%s waits=%d drifts=%+v, want ok after one second read", report.Status, waits, report.Drifts)
	}
}

// TestCheck_InvalidIndex_HypertableBuiltChunkByChunk: TimescaleDB refuses
// CREATE INDEX CONCURRENTLY on a hypertable; WITH
// (timescaledb.transaction_per_chunk) commits the hypertable's index INVALID
// first and builds one chunk per transaction, locking the chunk, not the
// hypertable, and holding the index for the whole build. While it waits for a
// chunk the build is seen by a reader role through its lock on the index;
// cancelled, it leaves the index INVALID, and the advice drops and builds it
// without CONCURRENTLY.
func TestCheck_InvalidIndex_HypertableBuiltChunkByChunk(t *testing.T) {
	pool, dsn := testdb.SetupTestDBWithDSN(t)
	reader := readerPool(t, pool, dsn)
	ctx := context.Background()
	const index = "idx_llm_log_pipeline"
	if _, err := pool.Exec(ctx, `INSERT INTO context_llm_log (id, created_at, pipeline, model, host, metadata) VALUES
		(gen_random_uuid(), '2026-01-05 10:00+00', 'query', 'm', 'h', '{}'),
		(gen_random_uuid(), '2026-02-05 10:00+00', 'query', 'm', 'h', '{}')`); err != nil {
		t.Fatalf("rows in two chunks: %v", err)
	}
	if _, err := pool.Exec(ctx, `DROP INDEX `+index); err != nil {
		t.Fatalf("drop %s: %v", index, err)
	}
	var chunk string
	if err := pool.QueryRow(ctx, `SELECT format('%I.%I', chunk_schema, chunk_name) FROM timescaledb_information.chunks
		WHERE hypertable_name = 'context_llm_log' ORDER BY range_start DESC LIMIT 1`).Scan(&chunk); err != nil {
		t.Fatalf("newest chunk: %v", err)
	}
	release := holdWriter(t, pool, chunk)
	outcome := startBuild(t, pool, `CREATE INDEX `+index+` ON context_llm_log (pipeline, created_at DESC) WITH (timescaledb.transaction_per_chunk)`)
	pid := waitForPhase(t, pool, index, "building index")

	wantInactive(t, mustCheck(t, pool), "index:"+index, SeverityParam, "being built", "building index")
	wantInactive(t, mustCheck(t, reader), "index:"+index, SeverityParam, "being built", "cannot read", "public.context_llm_log")

	cancelBuild(t, pool, pid, outcome)
	release()
	wantInactive(t, mustCheck(t, reader), "index:"+index, SeverityBreaking,
		"INVALID", "transaction_per_chunk", "DROP INDEX public."+index+";")
	if d := findDrift(mustCheck(t, pool).Drifts, "index:"+index); d == nil || strings.Contains(d.Detail, "CONCURRENTLY public.") {
		t.Errorf("hypertable advice: %+v, want a drop without CONCURRENTLY", d)
	}
}

// TestCheck_DisabledTriggerIsBreaking: pg_get_triggerdef does not carry
// pg_trigger.tgenabled, so a declared trigger that no longer fires read as
// present. A trigger that does not fire in an ordinary session (DISABLE, or
// ENABLE REPLICA) is missing for every write: breaking, as a missing trigger
// is. ENABLE ALWAYS fires in every session and is no drift.
func TestCheck_DisabledTriggerIsBreaking(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	const trigger = "trg_block_counts_ins"
	for _, tc := range []struct {
		alter string
		want  bool
	}{
		{"DISABLE TRIGGER " + trigger, true},
		{"ENABLE REPLICA TRIGGER " + trigger, true},
		{"ENABLE ALWAYS TRIGGER " + trigger, false},
		{"ENABLE TRIGGER " + trigger, false},
	} {
		if _, err := pool.Exec(ctx, `ALTER TABLE context_blocks `+tc.alter); err != nil {
			t.Fatalf("%s: %v", tc.alter, err)
		}
		report := mustCheck(t, pool)
		if !tc.want {
			if report.Status != StatusOK {
				t.Errorf("after %s: status=%s drifts=%+v, want ok", tc.alter, report.Status, report.Drifts)
			}
			continue
		}
		wantInactive(t, report, "trigger:context_blocks."+trigger, SeverityBreaking, "does not fire", "ENABLE TRIGGER "+trigger)
		wantOnly(t, report, 1)
	}
}

// TestCheck_NotNullNotValidIsReported: migration 186 above its threshold
// (and its runbook before the VALIDATE) leaves a not-null constraint NOT
// VALID. PostgreSQL 18 sets attnotnull for it all the same, so the column read
// as not null although no scan has proven its old rows. Param, as a not-null
// difference is; VALIDATE CONSTRAINT ends it.
func TestCheck_NotNullNotValidIsReported(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	for _, sql := range []string{
		`ALTER TABLE context_blocks DROP CONSTRAINT context_blocks_created_at_not_null`,
		`ALTER TABLE context_blocks ADD CONSTRAINT context_blocks_created_at_not_null NOT NULL created_at NOT VALID`,
	} {
		if _, err := pool.Exec(ctx, sql); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	report := mustCheck(t, pool)
	wantInactive(t, report, "table:context_blocks.created_at", SeverityParam,
		"NOT VALID", "VALIDATE CONSTRAINT context_blocks_created_at_not_null")
	wantOnly(t, report, 1)

	if _, err := pool.Exec(ctx, `ALTER TABLE context_blocks VALIDATE CONSTRAINT context_blocks_created_at_not_null`); err != nil {
		t.Fatalf("validate: %v", err)
	}
	if report := mustCheck(t, pool); report.Status != StatusOK {
		t.Errorf("after VALIDATE: status=%s drifts=%+v, want ok", report.Status, report.Drifts)
	}
}

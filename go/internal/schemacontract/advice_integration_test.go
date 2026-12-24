//go:build integration

package schemacontract

import (
	"context"
	"errors"
	"maps"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/testdb"
)

// follow runs the statements a detail gives between two of its phrases, one
// after the other on one connection, as somebody pastes them into psql.
func follow(t *testing.T, pool *pgxpool.Pool, detail, after, before string) {
	t.Helper()
	followOn(t, pool, detail, after, before, func(stmt string, err error) {
		t.Fatalf("the statement %q of the detail fails: %v\n%s", stmt, err, detail)
	})
}

// followOn goes on behind a statement that fails, as psql does.
func followOn(t *testing.T, pool *pgxpool.Pool, detail, after, before string, failed func(stmt string, err error)) {
	t.Helper()
	ctx := context.Background()
	conn, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	for _, s := range statementsOf(t, detail, after, before) {
		if _, err := conn.Exec(ctx, s); err != nil {
			failed(s, err)
		}
	}
}

// statementsOf are the statements between two phrases of a detail.
func statementsOf(t *testing.T, detail, after, before string) []string {
	t.Helper()
	_, stmts, ok := strings.Cut(detail, after)
	if !ok {
		t.Fatalf("%q is not in the detail: %s", after, detail)
	}
	if before != "" {
		if stmts, _, ok = strings.Cut(stmts, before); !ok {
			t.Fatalf("%q is not in the detail: %s", before, detail)
		}
	}
	// What follows the statements in brackets is about them.
	stmts = aboutHypertables.ReplaceAllString(stmts, "")
	var swap string
	if build, do, ok := strings.Cut(stmts, "; DO $$"); ok {
		stmts, swap = build, "DO $$"+do
	}
	return slices.DeleteFunc(append(strings.Split(stmts, "; "), swap), func(s string) bool { return s == "" })
}

var aboutHypertables = regexp.MustCompile(` \(on a hypertable[^;]*(; WITH \(.*\) builds it one chunk at a time)?\)`)

// adviceOn is the detail of the one finding about object.
func adviceOn(t *testing.T, pool *pgxpool.Pool, object string) string {
	t.Helper()
	d := findDrift(mustCheck(t, pool).Drifts, object)
	if d == nil {
		t.Fatalf("no finding about %s", object)
	}
	return d.Detail
}

// TestAdvice_AnotherIndexUnderADeclaredName: whoever follows the finding has the
// declared index, with its storage parameters, and nothing beside it. The advice
// of before was to rename the index and to leave the rest to ctxd, which builds
// some of ctx's indexes and not the others: one of those was gone then, and the
// other stood under its new name as an unknown one.
func TestAdvice_AnotherIndexUnderADeclaredName(t *testing.T) {
	ctx := context.Background()
	pool := testdb.SetupTestDB(t)
	row := func(day string) string { // a chunk of context_llm_log
		return `INSERT INTO context_llm_log (id, created_at, pipeline, model, host, metadata) VALUES (gen_random_uuid(), '` + day + `', 'query', 'm', 'h', '{}')`
	}
	execAll(t, pool, row("2026-01-05 10:00+00"))
	for name, other := range map[string]string{
		"idx_temporal_source_time":  `CREATE INDEX idx_temporal_source_time ON context_temporal (source_time)`,
		"uq_blocks_identity":        `CREATE UNIQUE INDEX uq_blocks_identity ON context_blocks (scope, category, title) WHERE NOT is_archived`,
		"idx_context_ts_de":         `CREATE INDEX idx_context_ts_de ON context_blocks (title)`,
		"idx_blocks_guard_keys":     `CREATE INDEX idx_blocks_guard_keys ON context_blocks (title)`,     // declared with a parameter, which is not all that differs
		"idx_blocks_dream_eligible": `CREATE INDEX idx_blocks_dream_eligible ON context_blocks (scope)`, // reads differently once it is built from its text
		"idx_llm_log_apikey":        `CREATE INDEX idx_llm_log_apikey ON context_llm_log (api_key_id)`,  // on a hypertable
	} {
		execAll(t, pool, `DROP INDEX `+name, other)
		detail := adviceOn(t, pool, "index:"+name)
		if spec := Embedded().Indexes[name]; !strings.Contains(detail, spec.Def) {
			t.Errorf("%s: the detail lacks the declared definition: %s", name, detail)
		}
		follow(t, pool, detail, "swap the two: ", ". The swap drops")
		reportHolds(t, pool, name+" after its advice", nil, nil)
	}
	var options []string
	if err := pool.QueryRow(ctx, `SELECT reloptions FROM pg_class WHERE oid = 'idx_context_ts_de'::regclass`).Scan(&options); err != nil || len(options) != 1 {
		t.Errorf("storage parameters of the rebuilt idx_context_ts_de: %v (%v), want the one of migration 215", options, err)
	}
	// The chunks have the index too, the one of before and the one to come.
	execAll(t, pool, row("2026-03-05 10:00+00"))
	var chunks, indexed int
	if err := pool.QueryRow(ctx, `SELECT count(DISTINCT h.inhrelid), count(DISTINCT i.indrelid) FROM pg_inherits h
		LEFT JOIN pg_index i ON i.indrelid = h.inhrelid AND i.indisvalid AND pg_get_indexdef(i.indexrelid) LIKE '%(api_key_id, created_at DESC)%'
		WHERE h.inhparent = 'context_llm_log'::regclass`).Scan(&chunks, &indexed); err != nil || chunks != 2 || indexed != chunks {
		t.Errorf("%d of %d chunks have the index (%v), want 2 of 2", indexed, chunks, err)
	}
}

// TestAdvice_ABuildThatFails: the statements stand behind one another in psql,
// which goes on after an error. The index that serves stays, valid, whatever
// became of the build.
func TestAdvice_ABuildThatFails(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	const name = "uq_blocks_identity"
	twin := `INSERT INTO context_blocks (scope, category, title, content) VALUES ('private', 'c', 'twice', 'x')`
	execAll(t, pool, `DROP INDEX `+name, `CREATE INDEX `+name+` ON context_blocks (title)`, twin, twin)
	detail := adviceOn(t, pool, "index:"+name)
	var failures []string
	followOn(t, pool, detail, "swap the two: ", ". The swap drops", func(_ string, err error) { failures = append(failures, err.Error()) })
	if len(failures) != 2 || !strings.Contains(failures[0], "could not create unique index") || !strings.Contains(failures[1], "DROP INDEX public."+name+"_declared") {
		t.Errorf("failures %q, want the build's and the swap's, which says what to do", failures)
	}
	if valid, _ := indexState(t, pool, name); !valid {
		t.Errorf("%s no longer serves", name)
	}
	reportHolds(t, pool, "after a build that failed", map[string]string{
		"index:" + name: "definition_drift/param", "index:" + name + "_declared": "unknown_object/param"}, nil)

	execAll(t, pool, `DELETE FROM context_blocks WHERE ctid = (SELECT min(ctid) FROM context_blocks WHERE title = 'twice')`, `DROP INDEX public.`+name+`_declared`)
	follow(t, pool, detail, "swap the two: ", ". The swap drops")
	reportHolds(t, pool, "built again", nil, nil)
}

// TestAdvice_TheSwapBehindAReader: a dump, or a report somebody left open, has
// read the table, and the DROP of the swap waits for it. It gives up, so that
// the readers that came behind it go on; the built index stands, and the swap
// alone, run again, ends the finding.
func TestAdvice_TheSwapBehindAReader(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), testdb.CommitHoldBound)
	defer cancel()
	pool := testdb.SetupTestDB(t)
	const name = "idx_blocks_scope_updated"
	execAll(t, pool, `DROP INDEX `+name, `CREATE INDEX `+name+` ON context_blocks (title)`)
	stmts := statementsOf(t, adviceOn(t, pool, "index:"+name), "swap the two: ", ". The swap drops")
	if len(stmts) != 2 {
		t.Fatalf("%d statements, want the build and the swap: %q", len(stmts), stmts)
	}
	build, swap := stmts[0], stmts[1]
	execAll(t, pool, build)

	reader, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reader.Rollback(context.Background()) }()
	count := `SELECT count(*) FROM context_blocks`
	if _, err := reader.Exec(ctx, count); err != nil {
		t.Fatal(err)
	}
	// The operator's own value, long enough to come behind the swap.
	patient := strings.Replace(swap, "'200ms'", "'2s'", 1)
	if patient == swap {
		t.Fatalf("no lock_timeout to choose in %s", swap)
	}
	done := make(chan struct{})
	var swapErr error
	go func() {
		defer close(done)
		_, swapErr = pool.Exec(ctx, patient)
	}()
	testdb.WaitBlockedBy(t, pool, reader.Conn().PgConn().PID(), done, "the swap", "relation")
	if _, err := pool.Exec(ctx, count); err != nil {
		t.Errorf("a reader behind the swap: %v, want it to go on", err)
	}
	<-done
	var pgErr *pgconn.PgError
	if !errors.As(swapErr, &pgErr) || pgErr.Code != "55P03" {
		t.Fatalf("the swap behind a reader: %v, want 55P03", swapErr)
	}
	reportHolds(t, pool, "after a swap that gave up", map[string]string{
		"index:" + name: "definition_drift/param", "index:" + name + "_declared": "unknown_object/param"}, nil)

	if err := reader.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	execAll(t, pool, swap)
	reportHolds(t, pool, "the swap run again", nil, nil)
}

// TestAdvice_AConstraintHoldsTheOtherIndex: the swap is refused and nothing
// changes; without the constraint it ends the finding.
func TestAdvice_AConstraintHoldsTheOtherIndex(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	const name = "uq_blocks_identity"
	execAll(t, pool, `DROP INDEX `+name, `ALTER TABLE context_blocks ADD CONSTRAINT `+name+` UNIQUE (scope, category, title)`)
	detail := adviceOn(t, pool, "index:"+name)
	var failures []string
	followOn(t, pool, detail, "swap the two: ", ". The swap drops", func(_ string, err error) { failures = append(failures, err.Error()) })
	if len(failures) != 1 || !strings.Contains(failures[0], "constraint "+name) {
		t.Errorf("failures %q, want the swap's, which names the constraint", failures)
	}
	if valid, _ := indexState(t, pool, name); !valid {
		t.Errorf("%s no longer serves", name)
	}
	stmts := statementsOf(t, detail, "swap the two: ", ". The swap drops")
	execAll(t, pool, `ALTER TABLE context_blocks DROP CONSTRAINT `+name, stmts[len(stmts)-1])
	reportHolds(t, pool, "without the constraint", nil, nil)
}

// TestAdvice_IsFollowed: every other statement the contract gives in a finding
// ends the finding and leaves everything declared in its place.
func TestAdvice_IsFollowed(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	invalid := func(index string) string {
		return `UPDATE pg_index SET indisvalid = false WHERE indexrelid = '` + index + `'::regclass`
	}
	for _, tc := range []struct {
		what          string
		damage        []string
		object        string
		after, before string
		notes         map[string]string
	}{
		{what: "a disabled trigger", damage: []string{`ALTER TABLE context_blocks DISABLE TRIGGER trg_block_fulltext`},
			object: "trigger:context_blocks.trg_block_fulltext", after: "did not pass it: "},
		{what: "a leftover index", damage: []string{invalid("idx_temporal_source_time")},
			object: "index:idx_temporal_source_time", after: "build it again: ", before: "; the migration"},
		{what: "a leftover index on a hypertable", damage: []string{invalid("idx_llm_log_apikey")},
			object: "index:idx_llm_log_apikey", after: "build it again: ", before: "; the migration"},
		{what: "a not-null constraint not valid", damage: []string{`ALTER TABLE context_sources ALTER file_path DROP NOT NULL`, `ALTER TABLE context_sources ADD CONSTRAINT zz_nn NOT NULL file_path NOT VALID`},
			object: "table:context_sources.file_path", after: "are not proven. ", before: " (a scan"},
		{what: "a CHECK not valid", damage: []string{`ALTER TABLE context_sources DROP CONSTRAINT chk_source_status`, `ALTER TABLE context_sources ADD CONSTRAINT chk_source_status ` + constraintDef(t, pool, "chk_source_status") + ` NOT VALID`},
			object: "constraint:context_sources.chk_source_status", after: "are not proven. ", before: " (a scan"},
		{what: "a table an extension took in", damage: []string{`CREATE EXTENSION pageinspect`, `ALTER EXTENSION pageinspect ADD TABLE context_sources`},
			object: "table:context_sources", after: "leaves it and its rows out. ", before: " gives it back",
			notes: map[string]string{"extension:pageinspect": "undeclared_extension"}},
	} {
		t.Run(tc.what, func(t *testing.T) {
			execAll(t, pool, tc.damage...)
			follow(t, pool, adviceOn(t, pool, tc.object), tc.after, tc.before)
			reportHolds(t, pool, "after the advice", nil, maps.Clone(tc.notes))
		})
	}
}

func constraintDef(t *testing.T, pool *pgxpool.Pool, name string) (def string) {
	t.Helper()
	if err := pool.QueryRow(context.Background(), `SELECT pg_get_constraintdef(oid) FROM pg_constraint WHERE conname = $1`, name).Scan(&def); err != nil {
		t.Fatal(err)
	}
	return def
}

// TestCheck_AParameterOnARestoredIndex: an index that a restore built, and that
// reads differently since, is the declared one with a parameter of the
// operator's; nothing is to be built.
func TestCheck_AParameterOnARestoredIndex(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	const name = "idx_blocks_dream_eligible"
	spec := Embedded().Indexes[name]
	if spec.RestoreHash == "" {
		t.Fatalf("%s reads the same after a restore: take another index", name)
	}
	execAll(t, pool, `DROP INDEX `+name, spec.Def, `ALTER INDEX `+name+` SET (fillfactor = 70)`)
	if detail := adviceOn(t, pool, "index:"+name); detail != "reloptions fillfactor: manifest= live=70" {
		t.Errorf("detail %q, want the parameter alone", detail)
	}
}

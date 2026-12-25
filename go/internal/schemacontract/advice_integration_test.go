//go:build integration

package schemacontract

import (
	"context"
	"errors"
	"maps"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// follow pastes the statements a detail gives between two of its phrases into
// psql, as they stand there: what is not SQL between them is an error.
func follow(t *testing.T, dsn, detail, after, before string) {
	t.Helper()
	if failures := testdb.Paste(t, dsn, statementsOf(t, detail, after, before)); len(failures) != 0 {
		t.Fatalf("the statements of the detail fail: %q\n%s", failures, detail)
	}
}

// statementsOf is what stands between two phrases of a detail.
func statementsOf(t *testing.T, detail, after, before string) string {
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
	return stmts
}

// buildAndSwap are the two halves of the advice about another index under a
// declared name.
func buildAndSwap(t *testing.T, detail string) (build, swap string) {
	t.Helper()
	build, swap, ok := strings.Cut(statementsOf(t, detail, "swap the two: ", " The swap drops"), " DO $$")
	if !ok {
		t.Fatalf("no swap in the detail: %s", detail)
	}
	return build, "DO $$" + swap
}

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
	pool, dsn := testdb.SetupTestDBWithDSN(t)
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
		follow(t, dsn, detail, "swap the two: ", " The swap drops")
		reportHolds(t, pool, name+" after its advice", nil, nil)
	}
	if got := statisticsTarget(t, pool, "idx_blocks_guard_keys", 1); got != "0" {
		t.Errorf("statistics target of the rebuilt idx_blocks_guard_keys: %s, want the 0 of migration 208", got)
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
	pool, dsn := testdb.SetupTestDBWithDSN(t)
	const name = "uq_blocks_identity"
	twin := `INSERT INTO context_blocks (scope, category, title, content) VALUES ('private', 'c', 'twice', 'x')`
	execAll(t, pool, `DROP INDEX `+name, `CREATE INDEX `+name+` ON context_blocks (title)`, twin, twin)
	detail := adviceOn(t, pool, "index:"+name)
	failures := testdb.Paste(t, dsn, statementsOf(t, detail, "swap the two: ", " The swap drops"))
	if len(failures) != 2 || !strings.Contains(failures[0], "could not create unique index") || !strings.Contains(failures[1], "did not come about") {
		t.Errorf("failures %q, want the build's and the swap's, which says what to do", failures)
	}
	if valid, _ := indexState(t, pool, name); !valid {
		t.Errorf("%s no longer serves", name)
	}
	reportHolds(t, pool, "after a build that failed", map[string]string{
		"index:" + name: "definition_drift/param", "index:" + name + "_declared": "unknown_object/param"}, nil)

	execAll(t, pool, `DELETE FROM context_blocks WHERE ctid = (SELECT min(ctid) FROM context_blocks WHERE title = 'twice')`)
	_, undo, _ := strings.Cut(failures[1], "did not come about. ")
	undo, _, _ = strings.Cut(undo, " Then build it again")
	if failures := testdb.Paste(t, dsn, undo); len(failures) != 0 {
		t.Errorf("what the refused swap says to do, %q: %q", undo, failures)
	}
	follow(t, dsn, detail, "swap the two: ", " The swap drops")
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
	build, swap := buildAndSwap(t, adviceOn(t, pool, "index:"+name))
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
// changes; without the constraint, which the detail drops, it ends the finding.
func TestAdvice_AConstraintHoldsTheOtherIndex(t *testing.T) {
	pool, dsn := testdb.SetupTestDBWithDSN(t)
	const name = "uq_blocks_identity"
	execAll(t, pool, `DROP INDEX `+name, `ALTER TABLE context_blocks ADD CONSTRAINT `+name+` UNIQUE (scope, category, title)`)
	detail := adviceOn(t, pool, "index:"+name)
	build, swap := buildAndSwap(t, detail)
	failures := testdb.Paste(t, dsn, build+" "+swap)
	if len(failures) != 1 || !strings.Contains(failures[0], "constraint "+name) {
		t.Errorf("failures %q, want the swap's, which names the constraint", failures)
	}
	if valid, _ := indexState(t, pool, name); !valid {
		t.Errorf("%s no longer serves", name)
	}
	const after, before = "which has the same name: ", " Then run"
	givesUp(t, pool, dsn, `SELECT count(*) FROM context_blocks`, statementsOf(t, detail, after, before))
	follow(t, dsn, detail, after, before)
	execAll(t, pool, swap)
	reportHolds(t, pool, "without the constraint", nil, nil)
}

// TestAdvice_WhatCtxdSays: ctxd leaves alone what has the name of an index it
// keeps, and says what an operator does about it. Whoever does that has a
// contract that says ok, and ctxd nothing left to do.
func TestAdvice_WhatCtxdSays(t *testing.T) {
	ctx := context.Background()
	pool, dsn := testdb.SetupTestDBWithDSN(t)
	settle := func(pool *pgxpool.Pool) error {
		_, err := store.SettleIndexes(ctx, pool, true, 0)
		return err
	}
	for name := range Embedded().Indexes {
		if store.SettlesIndex(name) && !strings.Contains(otherIndexAdvice(name, Embedded().Indexes[name], LiveSnapshot{}), "swap the two: ") {
			t.Errorf("ctxd points to the statements of index:%s, and its finding has none", name)
		}
	}

	t.Run("another index", func(t *testing.T) {
		const name = "idx_blobs_scope_updated"
		execAll(t, pool, `DROP INDEX `+name, `CREATE INDEX `+name+` ON context_blobs (scope)`)
		err := settle(pool)
		if err == nil || strings.Contains(err.Error(), "rename") || !strings.Contains(err.Error(), "the finding index:"+name+" of `ctx contract`") {
			t.Fatalf("ctxd says %v, want it to point to the finding", err)
		}
		follow(t, dsn, adviceOn(t, pool, "index:"+name), "swap the two: ", " The swap drops")
		if err := settle(pool); err != nil {
			t.Errorf("ctxd afterwards: %v", err)
		}
		reportHolds(t, pool, "another index", nil, nil)
	})
	t.Run("no index", func(t *testing.T) {
		const name = "idx_blobs_scope_updated"
		execAll(t, pool, `DROP INDEX `+name, `CREATE VIEW `+name+` AS SELECT 1 AS x`)
		err := settle(pool)
		if err == nil {
			t.Fatal("ctxd says nothing about a view")
		}
		const after, before = "once it has another name: ", " (Behind"
		givesUp(t, pool, dsn, `SELECT count(*) FROM `+name, statementsOf(t, err.Error(), after, before))
		follow(t, dsn, err.Error(), after, before)
		if err := settle(pool); err != nil {
			t.Errorf("ctxd afterwards: %v", err)
		}
		reportHolds(t, pool, "no index", nil, nil)
	})
	t.Run("under a name of the way there", func(t *testing.T) {
		const name, before = "idx_embedding_pending_sens", `CREATE INDEX idx_embedding_pending_sens ON context_blocks (sensitivity, created_at, id) WHERE embedding IS NULL AND NOT is_archived AND NOT embed_excluded`
		execAll(t, pool, `DROP INDEX `+name, before, `CREATE INDEX `+name+`_new ON context_blocks (title)`,
			`CREATE INDEX uq_context_category_title_scope ON context_blocks (title)`) // the retired identity
		err := settle(pool)
		if err == nil {
			t.Fatal("ctxd says nothing")
		}
		for line := range strings.Lines(err.Error()) {
			follow(t, dsn, line, "once nobody needs it, ", " ends this")
		}
		if err := settle(pool); err != nil {
			t.Errorf("ctxd afterwards: %v", err)
		}
		reportHolds(t, pool, "under a name of the way there", nil, nil)
	})
	t.Run("under a retired name, held by a constraint", func(t *testing.T) {
		execAll(t, pool, `ALTER TABLE context_blocks ADD CONSTRAINT uq_context_category_title_scope UNIQUE (category, title, scope)`)
		err := settle(pool)
		if err == nil {
			t.Fatal("ctxd says nothing")
		}
		const after, before = "once nobody needs it, ", " ends this"
		givesUp(t, pool, dsn, `SELECT count(*) FROM context_blocks`, statementsOf(t, err.Error(), after, before))
		follow(t, dsn, err.Error(), after, before)
		if err := settle(pool); err != nil {
			t.Errorf("ctxd afterwards: %v", err)
		}
		reportHolds(t, pool, "under a retired name, held by a constraint", nil, nil)
	})
	t.Run("nothing but a setting", func(t *testing.T) {
		quoting := testdb.WithSessionSettings(t, pool, map[string]string{"quote_all_identifiers": "on"})
		execAll(t, pool, `CREATE UNIQUE INDEX uq_context_category_title_scope ON context_blocks (category, title, scope) WHERE NOT is_archived`,
			`DROP INDEX idx_blobs_scope_updated`)
		if err := settle(quoting); err != nil {
			t.Errorf("ctxd takes its own indexes for somebody else's: %v", err)
		}
		reportHolds(t, pool, "the retired index went, the missing one was built", nil, nil)
		for _, conn := range quoting.AcquireAllIdle(ctx) {
			var left string
			if err := conn.QueryRow(ctx, `SELECT current_setting('quote_all_identifiers')`).Scan(&left); err != nil || left != "on" {
				t.Errorf("the session's own setting afterwards: %s (%v), want on", left, err)
			}
			conn.Release()
		}
		// With nothing to build it asks for no lock another instance could hold.
		other, err := pool.Acquire(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer other.Release()
		if _, err := other.Exec(ctx, `SELECT pg_advisory_lock(hashtext('ctx:migrations'), hashtext('indexes'))`); err != nil {
			t.Fatal(err)
		}
		if err := settle(quoting); err != nil {
			t.Errorf("every index stands, and ctxd wants to build: %v", err)
		}
		if _, err := other.Exec(ctx, `SELECT pg_advisory_unlock_all()`); err != nil {
			t.Fatal(err)
		}
	})
}

// TestAdvice_IsFollowed: every other statement the contract gives in a finding
// ends the finding and leaves everything declared in its place.
func TestAdvice_IsFollowed(t *testing.T) {
	pool, dsn := testdb.SetupTestDBWithDSN(t)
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
			object: "trigger:context_blocks.trg_block_fulltext", after: "did not pass it: ", before: " (Behind"},
		{what: "a leftover index", damage: []string{invalid("idx_temporal_source_time")},
			object: "index:idx_temporal_source_time", after: "build it again: ", before: " The migration"},
		{what: "a missing index whose migration sets more", damage: []string{`DROP INDEX idx_blocks_guard_keys`},
			object: "index:idx_blocks_guard_keys", after: "Build it: ", before: " The migration"},
		{what: "a missing unique index", damage: []string{`DROP INDEX uq_blocks_identity`},
			object: "index:uq_blocks_identity", after: "Build it: ", before: " The migration"},
		{what: "a leftover index whose migration sets more", damage: []string{invalid("idx_blocks_guard_keys")},
			object: "index:idx_blocks_guard_keys", after: "build it again: ", before: " The migration"},
		{what: "a leftover index on a hypertable", damage: []string{invalid("idx_llm_log_apikey")},
			object: "index:idx_llm_log_apikey", after: "build it again: ", before: " The migration"},
		{what: "a not-null constraint not valid", damage: []string{`ALTER TABLE context_sources ALTER file_path DROP NOT NULL`, `ALTER TABLE context_sources ADD CONSTRAINT zz_nn NOT NULL file_path NOT VALID`},
			object: "table:context_sources.file_path", after: "are not proven. ", before: " (a scan"},
		{what: "a CHECK not valid", damage: []string{`ALTER TABLE context_sources DROP CONSTRAINT chk_source_status`, `ALTER TABLE context_sources ADD CONSTRAINT chk_source_status ` + constraintDef(t, pool, "chk_source_status") + ` NOT VALID`},
			object: "constraint:context_sources.chk_source_status", after: "are not proven. ", before: " (a scan"},
		{what: "a table an extension took in", damage: []string{`CREATE EXTENSION pageinspect`, `ALTER EXTENSION pageinspect ADD TABLE context_sources`},
			object: "table:context_sources", after: "leaves it and its rows out. ", before: " That leaves",
			notes: map[string]string{"extension:pageinspect": "undeclared_extension"}},
	} {
		t.Run(tc.what, func(t *testing.T) {
			execAll(t, pool, tc.damage...)
			follow(t, dsn, adviceOn(t, pool, tc.object), tc.after, tc.before)
			reportHolds(t, pool, "after the advice", nil, maps.Clone(tc.notes))
		})
	}
	if got := statisticsTarget(t, pool, "idx_blocks_guard_keys", 1); got != "0" {
		t.Errorf("statistics target of the rebuilt idx_blocks_guard_keys: %s, want the 0 of migration 208", got)
	}
}

// statisticsTarget is the statistics target of a column of a table or an index,
// "default" without one of its own.
func statisticsTarget(t *testing.T, pool *pgxpool.Pool, relation string, column int) (target string) {
	t.Helper()
	if err := pool.QueryRow(context.Background(), `SELECT COALESCE(attstattarget::text, 'default') FROM pg_attribute WHERE attrelid = $1::regclass AND attnum = $2`,
		relation, column).Scan(&target); err != nil {
		t.Fatal(err)
	}
	return target
}

// TestAdvice_TheRollbackAnchor: the two statements for an anchor that is not
// whole. (What ends the finding of a lost column is the cleanup behind it:
// TestContractRollbackAnchorColumnAddedAgain in handler.)
func TestAdvice_TheRollbackAnchor(t *testing.T) {
	pool, dsn := testdb.SetupTestDBWithDSN(t)
	const lost = "idx_embedding_pending_sens_old"
	execAll(t, pool, `ALTER TABLE context_blocks RENAME embedding TO embedding_old`, `ALTER TABLE context_blocks RENAME embedding_next TO embedding`,
		`ALTER TABLE context_blocks RENAME embed_model TO embed_model_old`, `ALTER TABLE context_blocks ADD embed_model text`,
		`ALTER INDEX idx_embedding_pending_sens RENAME TO `+lost,
		`INSERT INTO context_embed_models (model_key, family, native_dims, stored_dims) VALUES ('e4-from', 'f', 1024, 1024), ('e4-to', 'f', 1024, 1024)`,
		`INSERT INTO context_embed_migrations (from_model, to_model, to_backend, status, finished_at, verify_report)
		 SELECT 'e4-from', 'e4-to', 'b', 'done', now(), jsonb_build_object('rollback_anchor', jsonb_build_object(
		        'columns', '[{"name": "embedding_old", "of": "embedding"}, {"name": "embed_model_old", "of": "embed_model"}]'::jsonb,
		        'indexes', jsonb_build_array(jsonb_build_object('name', '`+lost+`', 'of', 'idx_embedding_pending_sens',
		            'definition', pg_get_indexdef('`+lost+`'::regclass)))))`)
	anchor := func() *Drift {
		return findDrift(mustCheck(t, pool).Drifts, "index:"+lost)
	}
	if d := anchor(); d != nil {
		t.Fatalf("the anchor as the confirm left it: %+v", d)
	}
	execAll(t, pool, `DROP INDEX `+lost)
	d := anchor()
	if d == nil {
		t.Fatal("no finding about an index of the anchor that is gone")
	}
	follow(t, dsn, d.Detail, "Build it again: ", " or give up")
	if d := anchor(); d != nil {
		t.Errorf("after the advice: %+v", d)
	}
	follow(t, dsn, d.Detail, "drop what is left of the anchor first: ", " (Behind")
	if columnAt(mustIntrospect(t, pool).Tables["context_blocks"], "embedding_old") >= 0 {
		t.Error("the anchor's column stands")
	}
}

func mustIntrospect(t *testing.T, pool *pgxpool.Pool) LiveSnapshot {
	t.Helper()
	live, err := Introspect(context.Background(), pool)
	if err != nil {
		t.Fatal(err)
	}
	return live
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

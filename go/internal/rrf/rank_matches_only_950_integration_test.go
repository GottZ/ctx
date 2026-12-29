//go:build integration

// Issue #950, point 3 (migration 217): the full-text arms of ctx_rrf and
// ctx_rrf_arms compute the rank of the question only for a candidate that
// matches it.
//
// With a date text (p_temporal) or an OR text (p_query_or) an arm takes blocks
// that need not match the question. ts_rank_cd is 0 for those, and computing
// that 0 walks every position of every word the block shares with the question:
// with the question's length grew the cost of a search that found nothing more.
//
// It also gives both functions SET plan_cache_mode = force_custom_plan. From
// the sixth call on a connection PL/pgSQL may keep one plan for every
// question, in which the question is parsed anew for each block and each
// expression: a long question with a date took seconds again there.
//
// Five pins:
//
//   - the installed bodies compute no rank of the question for a block that
//     does not match it, and none of the spaced form when that is the question
//     itself, counted by a stand-in for ts_rank_cd; the bodies of 147 do both;
//
//   - both functions answer as the bodies of 147, in rows and values, and
//     ctx_rrf in their order, for questions of one word to 1720 characters,
//     with and without a date text, an OR text (a negated one too) and the
//     request filters;
//
//   - the migration replaces both functions in place beside a transaction that
//     has run them, and the plan clause is all it changes beside the bodies;
//
//   - at the head of the chain both carry the clause, and on a warm connection
//     every call is planned with its own arguments. CREATE OR REPLACE without
//     the clause takes it away: a later migration that does so fails here;
//
//   - the clause leaves the settings of the caller's transaction alone.
//
//     go test -tags=integration ./internal/rrf/ -run 'TestMigration217|TestRRFFunctionsPlan' -count=1 -v
package rrf_test

import (
	"context"
	"fmt"
	"math/rand"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

const (
	m217Version = 217
	m217Scope   = "m217"
	m217Other   = "m217-other"
	m217Blocks  = 260
	// Compared by TestMigration217AnswersAsBefore, by both functions.
	m217Questions = 120
	m217Date      = "2026-12-27 OR 2026-12"
	// pg_proc.proconfig of both functions since 217.
	m217Clause = "{plan_cache_mode=force_custom_plan}"
)

var (
	m217Fns     = []string{"ctx_rrf", "ctx_rrf_arms"}
	m217Visible = []string{"knowledge", "reference"}

	// Invented German and English text: words both configurations keep, stop
	// words, and compounds with a hyphen, which the spaced form takes apart.
	m217Words = strings.Fields(`Datenbank Umzug Server Zustand Abfrage Speicher Werkzeug Nachricht Prüfung Sicherung
		Zeitplan Antwort Leitung Schlüssel Vorgang Bericht Messung Grenze Ordner Kapitel database storage message
		window release answer report cache worker branch n8n-db pre-commit read-only Zeit-Plan der die das und mit the and of`)
)

// m217Text is n words of the vocabulary, the front of it more often.
func m217Text(rng *rand.Rand, n int) string {
	w := make([]string, n)
	for i := range w {
		w[i] = m217Words[min(rng.Intn(len(m217Words)), rng.Intn(len(m217Words)))]
	}
	return strings.Join(w, " ")
}

// m217Seed writes the blocks and returns their contents. About half hold a
// date, one of them of another month.
func m217Seed(t *testing.T, pool *pgxpool.Pool) []string {
	t.Helper()
	ctx := context.Background()
	rng := rand.New(rand.NewSource(950))
	contents := make([]string, 0, m217Blocks)
	for i := range m217Blocks {
		content := m217Text(rng, 20+rng.Intn(280))
		switch i % 5 {
		case 0, 2:
			content += fmt.Sprintf(" am 2026-12-%02d. %s", 1+i%28, m217Text(rng, 5))
		case 4:
			content += " am 2026-11-03. " + m217Text(rng, 5)
		}
		scope, category, typeName := m217Scope, "eins", "knowledge"
		if i%9 == 8 {
			scope = m217Other
		}
		if i%3 == 0 {
			category = "zwei"
		}
		if i%4 == 0 {
			typeName = "reference"
		}
		if _, err := pool.Exec(ctx,
			`INSERT INTO context_blocks (id, category, title, content, scope, embedding, type_name, tags)
			 VALUES ($1::uuid, $2, $3, $4, $5, $6, $7, $8)`,
			fmt.Sprintf("019fb217-0000-7000-9000-0000000%05d", i), category,
			fmt.Sprintf("%s %03d", m217Text(rng, 3), i), content, scope, pgvNewHalfVec(bw1Embedding(i)),
			typeName, []string{[]string{"a", "b"}[i%2]}); err != nil {
			t.Fatalf("insert block %d: %v", i, err)
		}
		contents = append(contents, content)
	}
	if _, err := pool.Exec(ctx, "ANALYZE context_blocks"); err != nil {
		t.Fatal(err)
	}
	return contents
}

// m217Copy installs the body fn has now a second time as fn+suffix, with
// ts_rank_cd of the question going through rank.
func m217Copy(t *testing.T, pool *pgxpool.Pool, fn, suffix, rank string) {
	t.Helper()
	ctx := context.Background()
	var def string
	if err := pool.QueryRow(ctx,
		`SELECT pg_get_functiondef(p.oid) FROM pg_proc p WHERE p.proname = $1`, fn).Scan(&def); err != nil {
		t.Fatalf("read %s: %v", fn, err)
	}
	def = strings.Replace(def, "public."+fn+"(", "public."+fn+suffix+"(", 1)
	for _, col := range []string{"ts_de", "ts_en"} {
		call := "ts_rank_cd(cb." + col + ", plainto_tsquery("
		if n := strings.Count(def, call); n != 4 {
			t.Fatalf("%s ranks %s against the question at %d places, want 4 (question and spaced form, window and outer order)", fn, col, n)
		}
		def = strings.ReplaceAll(def, call, rank+"(cb."+col+", plainto_tsquery(")
	}
	if _, err := pool.Exec(ctx, def); err != nil {
		t.Fatalf("install %s%s: %v", fn, suffix, err)
	}
}

// m217Args is the 18-argument surface for one question.
func m217Args(q bw1Query, scopes []string, emb int) []any {
	args := bw1Args(q, bw1Embedding(emb), nil, 50)
	args[3], args[9] = scopes, m217Visible
	return args
}

// TestMigration217RanksOnlyWhatMatches counts the ranks an arm computes for
// the question. The stand-in for ts_rank_cd is declared IMMUTABLE as the
// original is, so that the planner still sees one expression in the window and
// in the outer order.
func TestMigration217RanksOnlyWhatMatches(t *testing.T) {
	pool := testdb.SetupTestDBUpTo(t, m217Version-1)
	ctx := context.Background()
	contents := m217Seed(t, pool)

	for _, s := range []string{
		`CREATE SEQUENCE m217_all MINVALUE 0`,
		`CREATE SEQUENCE m217_vain MINVALUE 0`,
		`CREATE FUNCTION m217_rank(v tsvector, q tsquery) RETURNS real LANGUAGE plpgsql IMMUTABLE AS $$
		BEGIN
		    PERFORM nextval('m217_all');
		    IF NOT v @@ q THEN PERFORM nextval('m217_vain'); END IF;
		    RETURN ts_rank_cd(v, q);
		END $$`,
	} {
		if _, err := pool.Exec(ctx, s); err != nil {
			t.Fatal(err)
		}
	}
	for _, fn := range m217Fns {
		m217Copy(t, pool, fn, "_before", "m217_rank")
	}
	if err := store.RunMigrationsUpTo(ctx, pool, m217Version); err != nil {
		t.Fatalf("apply migration %d: %v", m217Version, err)
	}
	for _, fn := range m217Fns {
		m217Copy(t, pool, fn, "_since", "m217_rank")
	}

	count := func(fn string, q bw1Query) (all, vain int) {
		t.Helper()
		if _, err := pool.Exec(ctx, `SELECT setval('m217_all', 0), setval('m217_vain', 0)`); err != nil {
			t.Fatal(err)
		}
		var rows int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM `+fn+`(`+bw1ArgList+`)`,
			m217Args(q, []string{m217Scope}, 1)...).Scan(&rows); err != nil {
			t.Fatalf("%s: %v", fn, err)
		}
		if err := pool.QueryRow(ctx, `SELECT a.last_value, v.last_value FROM m217_all a, m217_vain v`).Scan(&all, &vain); err != nil {
			t.Fatal(err)
		}
		return all, vain
	}
	// How many blocks an arm takes, and how many of them match the question.
	matching := func(q bw1Query) (n int) {
		t.Helper()
		if err := pool.QueryRow(ctx,
			`SELECT count(*) FILTER (WHERE ts_de @@ plainto_tsquery('german', $1)) + count(*) FILTER (WHERE ts_en @@ plainto_tsquery('english', $1))
			   FROM context_blocks WHERE scope = $2 AND type_name = ANY($3)`, q.text, m217Scope, m217Visible).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	long := string([]rune(strings.Join(contents[:12], " "))[:1720])
	for _, tc := range []struct {
		name     string
		q        bw1Query
		vainThen bool // the bodies of 147 rank blocks that do not match
	}{
		{"a long question with a date", bw1Query{text: long, spaced: strings.ReplaceAll(long, "-", " "), temporal: m217Date}, true},
		{"a compound with a date", bw1Query{text: "n8n-db Umzug", spaced: "n8n db Umzug", temporal: m217Date}, true},
		{"two words with an OR text", bw1Query{text: "Kapitel Ordner", spaced: "Kapitel Ordner", or: "Datenbank OR Server"}, true},
		{"one word with a date", bw1Query{text: "Ordner", spaced: "Ordner", temporal: m217Date}, true},
		{"one word", bw1Query{text: "Ordner", spaced: "Ordner"}, false},
	} {
		tc.q.mode = "exact"
		match := matching(tc.q)
		for _, fn := range m217Fns {
			allThen, vainThen := count(fn+"_before", tc.q)
			all, vain := count(fn+"_since", tc.q)
			t.Logf("%s, %s: %d blocks and arms match; before %d ranks, %d in vain; since %d ranks, %d in vain", tc.name, fn, match, allThen, vainThen, all, vain)
			if (vainThen > 0) != tc.vainThen {
				t.Errorf("%s, %s before %d: %d ranks of blocks that do not match, want some: %v — the case proves nothing", tc.name, fn, m217Version, vainThen, tc.vainThen)
			}
			if vain != 0 {
				t.Errorf("%s, %s: %d ranks of the question computed for blocks that do not match it, want 0", tc.name, fn, vain)
			}
			if tc.q.text == tc.q.spaced && all != match {
				t.Errorf("%s, %s: %d ranks of the question for %d blocks and arms that match it, want one each (the spaced form is the question)", tc.name, fn, all, match)
			}
		}
	}
}

// TestMigration217AnswersAsBefore compares both functions with the bodies of
// 147 for every question: the whole rows as text. PostgreSQL prints a float8 so
// that it reads back to the same bits, so equal text is equal value. The rows of
// ctx_rrf are compared in their order. ctx_rrf_arms has no ORDER BY and
// promises none (its reader sorts, armsweep.Fuse), so its rows are compared
// sorted.
func TestMigration217AnswersAsBefore(t *testing.T) {
	pool := testdb.SetupTestDBUpTo(t, m217Version-1)
	ctx := context.Background()
	contents := m217Seed(t, pool)
	for _, fn := range m217Fns {
		m217Copy(t, pool, fn, "_before", "ts_rank_cd")
	}
	if err := store.RunMigrationsUpTo(ctx, pool, m217Version); err != nil {
		t.Fatalf("apply migration %d: %v", m217Version, err)
	}
	// A plan for each call, which since 217 the functions ask for themselves:
	// under the generic plan the bodies of 147 take seconds for the long
	// questions, and the ann arm may sort where the planned one reads the index.
	pool = testdb.WithSessionSettings(t, pool, map[string]string{"plan_cache_mode": "force_custom_plan"})

	rows := func(fn string, args []any) string {
		t.Helper()
		row, order := "r::text", "ordinality"
		if strings.HasPrefix(fn, "ctx_rrf_arms") {
			row, order = "(to_jsonb(r) - 'ordinality')::text", "id"
		}
		var out string
		if err := pool.QueryRow(ctx,
			`SELECT coalesce(string_agg(`+row+`, E'\n' ORDER BY `+order+`), '') FROM `+fn+`(`+bw1ArgList+`) WITH ORDINALITY r`,
			args...).Scan(&out); err != nil {
			t.Fatalf("%s: %v", fn, err)
		}
		return out
	}

	rng := rand.New(rand.NewSource(217))
	pick := func(vs ...any) any { return vs[rng.Intn(len(vs))] }
	// One question in n, drawn anew for each choice: every kind of question
	// meets every kind of argument.
	one := func(n int) bool { return rng.Intn(n) == 0 }
	var pairs, withArms, onlyDate int
	for i := range m217Questions {
		content := []rune(contents[rng.Intn(len(contents))])
		var text string
		switch i % 6 {
		case 0:
			text = m217Words[rng.Intn(len(m217Words))]
		case 1:
			text = m217Text(rng, 2)
		case 2, 3: // a piece of a block: some block matches every word of it
			n := min(len(content), 15+rng.Intn(400))
			from := rng.Intn(len(content) - n + 1)
			text = string(content[from : from+n])
		case 4:
			text = string(content)
		case 5: // as long as the long questions of the issue
			text = string([]rune(strings.Repeat(m217Text(rng, 60)+" ", 8))[:1720])
		}
		q := bw1Query{text: text, spaced: strings.ReplaceAll(text, "-", " "), mode: []string{"exact", "ann"}[rng.Intn(2)]}
		if one(8) {
			q.spaced = m217Text(rng, 1+rng.Intn(3)) // the two forms need not agree
		}
		// Under a negation ts_rank_cd is above 0 for blocks that do not match:
		// the ranks of the date text and of the OR text stay untested.
		if !one(4) {
			q.temporal = pick(m217Date, m217Date, "2026-11-03 OR 2026-11", "2026", "Datenbank -Umzug", "")
		}
		if one(4) {
			q.or = pick("Datenbank OR Werkzeug", "Kapitel", "Server -Datenbank", "-Umzug", "")
		}
		if one(7) {
			q.category = "zwei"
		}
		if one(8) {
			q.tags = []string{"a"}
		}
		if one(10) {
			q.typesExclude = []string{"reference"}
		}
		scopes := [][]string{{m217Scope}, {m217Scope, m217Other}, {m217Other}}[rng.Intn(3)]
		args := m217Args(q, scopes, i)
		for _, fn := range m217Fns {
			pairs++
			if before, since := rows(fn+"_before", args), rows(fn, args); before != since {
				t.Errorf("question %d (%d characters, spaced %q, date %v, OR %v, scopes %v), %s answers otherwise than the body of 147:\n%s\nbefore:\n%s",
					i, len(text), bw1bTail(q.spaced, 40), q.temporal, q.or, scopes, fn, bw1bTail(since, 600), bw1bTail(before, 600))
			}
		}
		var inArms, dateOnly int
		if err := pool.QueryRow(ctx, `SELECT count(*), count(*) FILTER (WHERE NOT (cb.ts_de @@ plainto_tsquery('german', $19) OR cb.ts_en @@ plainto_tsquery('english', $19)))
			FROM ctx_rrf_arms(`+bw1ArgList+`) r JOIN context_blocks cb USING (id) WHERE coalesce(r.rank_fts_de, r.rank_fts_en) IS NOT NULL`,
			append(args, q.text)...).Scan(&inArms, &dateOnly); err != nil {
			t.Fatal(err)
		}
		if inArms > 0 {
			withArms++
		}
		if dateOnly > 0 {
			onlyDate++
		}
	}
	t.Logf("%d comparisons; the full-text arms hold blocks for %d of the %d questions, for %d of them blocks that do not match the question", pairs, withArms, m217Questions, onlyDate)
	if withArms < m217Questions/2 || onlyDate < m217Questions/3 {
		t.Errorf("the full-text arms hold blocks for %d questions and blocks that do not match for %d: too few to compare anything", withArms, onlyDate)
	}
}

// m217Proc is the catalog row of one of the two functions.
type m217Proc struct{ oid, owner, acl, args, result, config, body string }

func m217Procs(t *testing.T, pool *pgxpool.Pool) map[string]m217Proc {
	t.Helper()
	out := map[string]m217Proc{}
	for _, fn := range m217Fns {
		var p m217Proc
		if err := pool.QueryRow(context.Background(),
			`SELECT p.oid::text, p.proowner::regrole::text, coalesce(p.proacl::text, ''), pg_get_function_arguments(p.oid),
			        pg_get_function_result(p.oid), coalesce(p.proconfig::text, ''), p.prosrc
			   FROM pg_proc p WHERE p.proname = $1`, fn).Scan(&p.oid, &p.owner, &p.acl, &p.args, &p.result, &p.config, &p.body); err != nil {
			t.Fatalf("read %s: %v", fn, err)
		}
		out[fn] = p
	}
	return out
}

// TestMigration217ReplacesBothInPlace: beside an open transaction that has run
// both functions the file finishes within its lock_timeout, adds the plan clause,
// and keeps everything else of them but the body, and that transaction goes on.
// The way back is TestMigration217WayBack in internal/schemacontract.
func TestMigration217ReplacesBothInPlace(t *testing.T) {
	pool := testdb.SetupTestDBUpTo(t, m217Version-1)
	ctx := context.Background()
	m217Seed(t, pool)
	before := m217Procs(t, pool)

	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	args := m217Args(bw1Query{text: "Datenbank", spaced: "Datenbank", temporal: m217Date, mode: "exact"}, []string{m217Scope}, 3)
	use := func() {
		t.Helper()
		if _, err := bw1CallRRF(ctx, tx, args); err != nil {
			t.Fatalf("ctx_rrf in the open transaction: %v", err)
		}
		if _, err := bw1CallArms(ctx, tx, "ctx_rrf_arms", args, ""); err != nil {
			t.Fatalf("ctx_rrf_arms in the open transaction: %v", err)
		}
	}
	use()
	if err := store.RunMigrationsUpTo(ctx, pool, m217Version); err != nil {
		t.Fatalf("apply migration %d beside an open search: %v", m217Version, err)
	}
	use()
	since := m217Procs(t, pool)
	for _, fn := range m217Fns {
		b, s := before[fn], since[fn]
		if b.body == s.body {
			t.Errorf("%s keeps its body", fn)
		}
		b.body, s.body = "", ""
		b.config = m217Clause // the one thing beside the body that changes
		if b != s {
			t.Errorf("%s changed beside its body and its plan clause: %+v, before %+v", fn, s, b)
		}
	}
}

// m217Plans is a pool of one connection on the database of pool that keeps the
// plan of every statement a function runs (auto_explain), and a function that
// returns the plans since its last call.
func m217Plans(t *testing.T, pool *pgxpool.Pool, planCacheMode string) (*pgxpool.Pool, func() []string) {
	t.Helper()
	ctx := context.Background()
	var mu sync.Mutex
	var notices []string
	cfg := pool.Config() // a copy
	cfg.MaxConns = 1
	cfg.ConnConfig.OnNotice = func(_ *pgconn.PgConn, n *pgconn.Notice) {
		mu.Lock()
		notices = append(notices, n.Message)
		mu.Unlock()
	}
	p, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Close)
	for _, s := range []string{
		`LOAD 'auto_explain'`,
		`SET auto_explain.log_min_duration = 0`,
		`SET auto_explain.log_nested_statements = on`,
		`SET plan_cache_mode = ` + planCacheMode,
		`SET client_min_messages = log`,
	} {
		if _, err := p.Exec(ctx, s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
	return p, func() []string {
		mu.Lock()
		defer mu.Unlock()
		out := notices
		notices = nil
		return out
	}
}

// TestRRFFunctionsPlanEachCall runs both functions at the head of the migration
// chain, so a later migration that replaces one of them without the clause of
// 217 turns it red. Seven calls on one connection, one more than PostgreSQL
// plans by itself: each plan must hold the scope of its own call as a literal
// (a plan kept for all calls holds the parameter), also where the session asks
// for the kept plan. Without the clause that session gets it: the control that
// the reading tells the two apart, whatever the costs of the fixture.
func TestRRFFunctionsPlanEachCall(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	m217Seed(t, pool)
	for fn, p := range m217Procs(t, pool) {
		if p.config != m217Clause {
			t.Errorf("%s has the settings %q, want %q: a CREATE OR REPLACE FUNCTION without the clause takes it away", fn, p.config, m217Clause)
		}
	}

	// own says for each of seven calls whether its plan was made for it.
	own := func(p *pgxpool.Pool, plans func() []string, fn, mode string) (out []bool) {
		t.Helper()
		for i := range 7 {
			scope := []string{m217Scope, m217Other}[i%2]
			args := m217Args(bw1Query{text: "Datenbank Umzug", spaced: "Datenbank Umzug", temporal: m217Date, mode: mode}, []string{scope}, i)
			plans()
			var n int
			if err := p.QueryRow(ctx, `SELECT count(*) FROM `+fn+`(`+bw1ArgList+`)`, args...).Scan(&n); err != nil {
				t.Fatalf("%s: %v", fn, err)
			}
			if n == 0 {
				t.Fatalf("%s finds nothing in %s: the case proves nothing", fn, scope)
			}
			var search []string
			for _, s := range plans() {
				if strings.Contains(s, "WITH semantic_ann") {
					search = append(search, s)
				}
			}
			if len(search) != 1 {
				t.Fatalf("%s, call %d: %d plans of the search, want 1", fn, i+1, len(search))
			}
			out = append(out, strings.Contains(search[0], "'{"+scope+"}'::text[]"))
		}
		return out
	}
	each := []bool{true, true, true, true, true, true, true}
	for _, session := range []string{"auto", "force_generic_plan"} {
		p, plans := m217Plans(t, pool, session)
		for _, fn := range m217Fns {
			for _, mode := range []string{"ann", "exact"} {
				if got := own(p, plans, fn, mode); !slices.Equal(got, each) {
					t.Errorf("%s, %s, session at plan_cache_mode = %s: calls planned with their own arguments: %v, want all", fn, mode, session, got)
				}
			}
		}
	}

	for _, fn := range m217Fns {
		if _, err := pool.Exec(ctx, `DO $$ BEGIN EXECUTE 'ALTER FUNCTION ' || (SELECT oid::regprocedure FROM pg_proc WHERE proname = '`+fn+`') || ' RESET plan_cache_mode'; END $$`); err != nil {
			t.Fatal(err)
		}
		p, plans := m217Plans(t, pool, "force_generic_plan")
		if got := own(p, plans, fn, "ann"); slices.Contains(got, true) {
			t.Errorf("%s without the clause in a session that keeps one plan: calls planned with their own arguments: %v, want none — the reading does not tell the plans apart", fn, got)
		}
	}
}

// TestRRFFunctionsPlanClauseLeavesTheTransactionAlone: the clause holds for
// the call. The depth the caller set for its transaction (query.ef_search)
// stays, plan_cache_mode returns to the caller's, and what the ann arm sets for
// the transaction still outlives the call, which is what ctx_rrf_arms after
// ctx_rrf counts on (rrf.ArmRanksTx).
func TestRRFFunctionsPlanClauseLeavesTheTransactionAlone(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	m217Seed(t, pool)
	for _, fn := range m217Fns {
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		read := func() (got [3]string) {
			t.Helper()
			if err := tx.QueryRow(ctx, `SELECT current_setting('hnsw.ef_search'), current_setting('plan_cache_mode'), current_setting('hnsw.iterative_scan')`).Scan(&got[0], &got[1], &got[2]); err != nil {
				t.Fatal(err)
			}
			return got
		}
		if _, err := tx.Exec(ctx, `SELECT '[1]'::vector, set_config('hnsw.ef_search', '77', true), set_config('plan_cache_mode', 'force_generic_plan', true)`); err != nil {
			t.Fatal(err)
		}
		if got, want := read(), [3]string{"77", "force_generic_plan", "off"}; got != want {
			t.Fatalf("before %s: %v, want %v", fn, got, want)
		}
		for range 2 {
			if _, err := tx.Exec(ctx, `SELECT count(*) FROM `+fn+`(`+bw1ArgList+`)`,
				m217Args(bw1Query{text: "Datenbank", spaced: "Datenbank", mode: "ann"}, []string{m217Scope}, 3)...); err != nil {
				t.Fatalf("%s: %v", fn, err)
			}
			if got, want := read(), [3]string{"77", "force_generic_plan", "relaxed_order"}; got != want {
				t.Errorf("after %s the transaction runs with ef_search, plan_cache_mode, iterative_scan = %v, want %v", fn, got, want)
			}
		}
		if err := tx.Rollback(ctx); err != nil {
			t.Fatal(err)
		}
	}
}

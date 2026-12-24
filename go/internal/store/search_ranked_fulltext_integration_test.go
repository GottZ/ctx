//go:build integration

// The full-text search over the ranked types never pays for more than it has
// to (issue #342, the frequent word): what it reads for words of every
// frequency, beside empty and full pending lists, for a large and a small
// scope, in a small bitmap memory; that it answers what the statement answers
// under PostgreSQL's own settings, row for row; and that none of its settings
// outlives it.
//
//	go test -tags=integration ./internal/store/ -run TestSearchRankedFullText -count=1 -v
//	CTX_RANKED_MEASURE=12600,1000000 go test -tags=integration -p 1 ./internal/store/ -run TestSearchRankedFullTextMeasure -count=1 -v -timeout 2h
package store_test

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"os"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/blocktype"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// rankedShares are the words of rankedStore: "anteil5" stands in 5 % of the
// ranked blocks and of the checkpoint parts alike.
var rankedShares = []int{1, 5, 20, 50, 80, 100}

func rankedWord(share int) string { return fmt.Sprintf("anteil%d", share) }

// rankedStore is a store of n blocks: ranked ones and checkpoint parts in turn,
// the parts' vectors twice as large, six rows to a page as on the store of issue
// #342. Of a hundred blocks 80 are in scope "private", 15 in "zweite", and the
// rest in small scopes of 50 blocks each ("klein0", "klein1", ...). The vectors
// come from a pool of 800 texts and not from the write trigger, and the two
// indexes are built over the filled table, so a store of a million blocks takes
// minutes.
func rankedStore(n int) func(ctx context.Context, pool *pgxpool.Pool) error {
	return func(ctx context.Context, pool *pgxpool.Pool) error {
		conn, err := pool.Acquire(ctx)
		if err != nil {
			return err
		}
		defer conn.Release()
		shares := strings.Trim(strings.ReplaceAll(fmt.Sprint(rankedShares), " ", ","), "[]")
		for _, sql := range []string{
			`CREATE EXTENSION IF NOT EXISTS pageinspect`,
			`CREATE TEMP TABLE texte AS SELECT art, i, to_tsvector('german', t) AS de, to_tsvector('english', t) AS en FROM (
				SELECT art, i, (SELECT string_agg('w' || substr(md5((art * 1000000 + i * 977 + j)::text), 1, 5), ' ') FROM generate_series(1, 250 * (art + 1)) j)
					|| (SELECT COALESCE(string_agg(repeat(' anteil' || p, 1 + (i % 7 = 0)::int), ''), '') FROM unnest(ARRAY[` + shares + `]) p WHERE i % 100 < p) AS t
				  FROM generate_series(0, 799) i, generate_series(0, 1) art) x`,
			`CREATE UNIQUE INDEX ON texte (art, i)`,
			`ANALYZE texte`,
			`CREATE TEMP TABLE volltext AS SELECT pg_get_indexdef(oid) AS def FROM pg_class WHERE relname IN ('idx_context_ts_de', 'idx_context_ts_en')`,
			`DROP INDEX idx_context_ts_de, idx_context_ts_en`,
			`ALTER TABLE context_blocks DISABLE TRIGGER USER`,
			fmt.Sprintf(`INSERT INTO context_blocks (category, title, content, scope, type_name, metadata, ts_de, ts_en, created_at, updated_at)
				SELECT 'fach' || g %% 20, 'block ' || g, 'x',
				       CASE WHEN h < 80 THEN 'private' WHEN h < 95 THEN 'zweite' ELSE 'klein' || abs(hashint4(g + 7)) %% greatest(1, %[1]d / 1000) END,
				       CASE art WHEN 0 THEN 'knowledge' ELSE 'checkpoint' END,
				       jsonb_build_object('pad', (SELECT string_agg(md5(g::text || k), '') FROM generate_series(1, 27) k)),
				       de, en, now() - (%[1]d - g) * interval '1 s', now() - (%[1]d - g) * interval '1 s'
				  FROM (SELECT g, g %% 2 AS art, abs(hashint4(g)) %% 100 AS h, ((g / 2) * 37 + g / 200) %% 800 AS i FROM generate_series(1, %[1]d) g) b
				  JOIN texte USING (art, i) ORDER BY g`, n),
			`ALTER TABLE context_blocks ENABLE TRIGGER USER`,
			`SET maintenance_work_mem = '512MB'; SET max_parallel_maintenance_workers = 0`,
			`DO $$ DECLARE r record; BEGIN FOR r IN SELECT def FROM volltext LOOP EXECUTE r.def; END LOOP; END $$`,
			`DISCARD ALL`,
			`ALTER TABLE context_blocks SET (autovacuum_enabled = off)`, // it would empty the lists under test
			`VACUUM ANALYZE context_blocks`,
		} {
			if _, err := conn.Exec(ctx, sql); err != nil {
				return fmt.Errorf("%.60s: %w", sql, err)
			}
		}
		return nil
	}
}

// rankedFill stores small ranked blocks until both lists hold at least pages
// pages each, or as many as their limit lets them.
func rankedFill(t *testing.T, pool *pgxpool.Pool, pages int) (de, en int) {
	t.Helper()
	if _, err := pool.Exec(context.Background(), `ALTER INDEX idx_context_ts_de SET (gin_pending_list_limit = 4096);
		ALTER INDEX idx_context_ts_en SET (gin_pending_list_limit = 4096)`); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 5000; i++ {
		if de, en = ftPending(t, pool); de >= pages && en >= pages {
			return de, en
		}
		if _, err := pool.Exec(context.Background(), `INSERT INTO context_blocks (category, title, content, scope)
			SELECT 'nachtrag', 'nachtrag ' || $1 || ' ' || g, (SELECT string_agg('q' || substr(md5(($1 || g || j)::text), 1, 7), ' ') FROM generate_series(1, 330) j), 'private'
			  FROM generate_series(1, 4) g`, strconv.Itoa(pages)+"-"+strconv.Itoa(i)); err != nil {
			t.Fatal(err)
		}
	}
	t.Fatal("the lists did not fill")
	return 0, 0
}

// rankedCost is what one search read, and how.
type rankedCost struct {
	buffers, entries, rechecked, lossy int64
	ms, planMs                         float64
	plan                               string
}

// way names the indexes the plan reads, or the scan, and whether in parallel.
func (c rankedCost) way() string {
	var way []string
	for _, m := range rankedWay.FindAllStringSubmatch(c.plan, -1) {
		if w := strings.TrimPrefix(m[1]+m[2], "idx_"); !slices.Contains(way, w) {
			way = append(way, w)
		}
	}
	slices.Sort(way)
	return strings.Join(way, "+")
}

var rankedWay = regexp.MustCompile(`"Index Name": "([^"]+)"|"Node Type": "(Seq Scan|Gather Merge|Gather)"`)

// rankedExplain runs the search p as store.SearchBlocksPage sends it, and then
// the same statement once more, after the same settings, under EXPLAIN: with
// force_custom_plan or force_generic_plan, on connections with settings.
func rankedExplain(t *testing.T, db *pgxpool.Pool, settings map[string]string, generic bool, p store.SearchBlocksParams) rankedCost {
	t.Helper()
	ctx := context.Background()
	cfg := db.Config()
	tracer := &reviewTracer{}
	cfg.ConnConfig.Tracer = tracer
	cfg.MaxConns = 1
	for k, v := range settings {
		cfg.ConnConfig.RuntimeParams[k] = v
	}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if _, _, err := store.SearchBlocksPage(ctx, pool, nil, p.Query, p.ReadScopes, p.Category, p.Title, p.Tags, p.TagsAll, p.Limit, p.Compact,
		p.After, p.GrantedBlockIDs, p.Types, p.TypesExclude, p.Cluster, p.Sensitivity); err != nil {
		t.Fatal(err)
	}
	var setup []string
	for _, st := range tracer.take() {
		if strings.Contains(st.sql, "plainto_tsquery") {
			return rankedReplay(t, pool, generic, setup, st.sql, st.args)
		}
		if low := strings.ToLower(st.sql); !strings.HasPrefix(low, "begin") && low != "commit" {
			setup = append(setup, st.sql)
		}
	}
	t.Fatal("the search sent no full-text statement")
	return rankedCost{}
}

// rankedExplainBare is rankedExplain for a statement as it stands, without the
// settings a search runs it under.
func rankedExplainBare(t *testing.T, db *pgxpool.Pool, settings map[string]string, generic bool, sql string, args []any) rankedCost {
	t.Helper()
	pool := testdb.WithSessionSettings(t, db, settings)
	defer pool.Close()
	return rankedReplay(t, pool, generic, nil, sql, args)
}

// rankedReplay explains sql after the statements of setup, in one transaction.
func rankedReplay(t *testing.T, pool *pgxpool.Pool, generic bool, setup []string, sql string, args []any) rankedCost {
	t.Helper()
	ctx := context.Background()
	mode := "force_custom_plan"
	if generic {
		mode = "force_generic_plan"
	}
	var lits []string
	for _, a := range args {
		if _, ok := a.(pgx.QueryExecMode); !ok {
			lits = append(lits, rrLiteral(t, a))
		}
	}
	var raw []byte
	if err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		for _, st := range append(setup, "SET LOCAL plan_cache_mode = "+mode, "PREPARE ranked_explain AS "+sql) {
			if _, err := tx.Exec(ctx, st); err != nil {
				return fmt.Errorf("%.60s: %w", st, err)
			}
		}
		return tx.QueryRow(ctx, "EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON) EXECUTE ranked_explain("+strings.Join(lits, ", ")+")", pgx.QueryExecModeSimpleProtocol).Scan(&raw)
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, "DEALLOCATE ALL"); err != nil { // PREPARE outlives its transaction
		t.Fatal(err)
	}
	return rankedParse(t, raw)
}

func rankedParse(t *testing.T, raw []byte) rankedCost {
	t.Helper()
	var doc []struct {
		Plan          map[string]any
		ExecutionTime float64 `json:"Execution Time"`
		PlanningTime  float64 `json:"Planning Time"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil || len(doc) != 1 {
		t.Fatalf("explain json: %v", err)
	}
	c := rankedCost{plan: string(raw), ms: doc[0].ExecutionTime, planMs: doc[0].PlanningTime}
	num := func(n map[string]any, k string) int64 { v, _ := n[k].(float64); return int64(v) }
	c.buffers = num(doc[0].Plan, "Shared Hit Blocks") + num(doc[0].Plan, "Shared Read Blocks")
	var walk func(n map[string]any)
	walk = func(n map[string]any) {
		if n["Node Type"] == "Bitmap Index Scan" {
			c.entries += num(n, "Actual Rows")
		}
		c.rechecked += num(n, "Rows Removed by Index Recheck")
		c.lossy += num(n, "Lossy Heap Blocks")
		subs, _ := n["Plans"].([]any)
		for _, s := range subs {
			walk(s.(map[string]any))
		}
	}
	walk(doc[0].Plan)
	return c
}

func rankedSearch(set *blocktype.Set, word string, scopes ...string) store.SearchBlocksParams {
	return store.SearchBlocksParams{Query: word, ReadScopes: scopes, Limit: store.SearchDefaultLimit, Compact: true,
		TypesExclude: store.SearchTypesExclude(set, true, word, nil, nil)}
}

func rankedRegistry(t *testing.T, pool *pgxpool.Pool) *blocktype.Set {
	t.Helper()
	reg := blocktype.NewRegistry()
	reg.Boot(context.Background(), pool)
	if reg.Health() != blocktype.HealthOK {
		t.Fatalf("registry: %s", reg.Health())
	}
	return reg.Snapshot()
}

// TestSearchRankedFullTextFrequentWord: beside empty, half-full and full
// pending lists, for a word in 1 to 80 % of the ranked blocks, the search reads
// the vectors of the blocks that hold the word, the lists, and no others. The
// yardstick is the statement's generic plan beside empty lists: it knows no
// frequency and goes over the two full-text indexes for every word.
//
// A word in every ranked block is the one the planner takes for more rows than
// the store has (it adds up the rows of both indexes). It may read the table
// then: each ranked block tested once and ranked once, twice the yardstick.
func TestSearchRankedFullTextFrequentWord(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupSeededTestDB(t, "h1-ranked-8000", rankedStore(8000))
	set := rankedRegistry(t, pool)
	words := map[string]int{rankedWord(5) + " " + rankedWord(50): 5}
	for _, s := range rankedShares {
		words[rankedWord(s)] = s
	}
	yard := map[string]int64{}
	for word := range words {
		c := rankedExplain(t, pool, map[string]string{"random_page_cost": "1.1"}, true, rankedSearch(set, word, "private"))
		if c.way() != "context_ts_de+context_ts_en" {
			t.Fatalf("%s: the yardstick goes over %s", word, c.way())
		}
		yard[word] = c.buffers
	}
	for _, pages := range []int{0, 64, 124, 440} {
		de, en := rankedFill(t, pool, pages)
		for word, share := range words {
			for _, plan := range rrPlans {
				got := rankedExplain(t, pool, map[string]string{"random_page_cost": plan.rpc}, plan.generic, rankedSearch(set, word, "private"))
				bound := yard[word] + yard[word]/10 + int64(de+en) + 32
				if share == 100 {
					bound = 2*yard[word] + int64(de+en)
				}
				name := fmt.Sprintf("%s beside %d+%d pages, %s", word, de, en, rrPlanName(plan.rpc, plan.generic))
				t.Logf("%s: %d buffers over %s (%.1f ms), yardstick %d", name, got.buffers, got.way(), got.ms, yard[word])
				if got.buffers > bound {
					t.Errorf("%s: %d buffers over %s, more than %d: it reads the vectors of blocks without the word", name, got.buffers, got.way(), bound)
				}
				if strings.Contains(got.plan, `"Gather`) {
					t.Errorf("%s: parallel workers for %.1f ms", name, got.ms)
				}
			}
		}
	}
}

// TestSearchRankedFullTextSmallScope: a word in half of all blocks, for a key
// that reads one small scope. The full-text indexes hold the entries of every
// tenant, so the way over them costs what the store holds, though it reads few
// pages; the search takes the scope's own index.
func TestSearchRankedFullTextSmallScope(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupSeededTestDB(t, "h1-ranked-8000", rankedStore(8000))
	set := rankedRegistry(t, pool)
	var held int64
	if err := pool.QueryRow(context.Background(), `SELECT count(*) FROM context_blocks WHERE scope = 'klein0'`).Scan(&held); err != nil {
		t.Fatal(err)
	}
	for _, rpc := range testdb.RandomPageCosts {
		got := rankedExplain(t, pool, map[string]string{"random_page_cost": rpc}, false, rankedSearch(set, rankedWord(50), "klein0"))
		t.Logf("random_page_cost %s: %d index entries, %d buffers over %s for a scope of %d blocks", rpc, got.entries, got.buffers, got.way(), held)
		if got.entries > 2*held {
			t.Errorf("random_page_cost %s: %d index entries over %s for a scope of %d blocks: it reads other tenants' entries", rpc, got.entries, got.way(), held)
		}
	}
}

// TestSearchRankedFullTextBitmapMemory: where work_mem holds no bitmap of the
// table's pages, PostgreSQL would keep whole pages and test every row on them,
// its vectors first: those of the types the search leaves out as well.
func TestSearchRankedFullTextBitmapMemory(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupSeededTestDB(t, "h1-ranked-8000", rankedStore(8000))
	set := rankedRegistry(t, pool)
	if pages := unrankedHeapPages(t, pool); pages < 1200 {
		t.Fatalf("fixture: %d heap pages fit into the smallest work_mem", pages)
	}
	for _, plan := range rrPlans {
		roomy := rankedExplain(t, pool, map[string]string{"random_page_cost": plan.rpc}, plan.generic, rankedSearch(set, rankedWord(80), "private"))
		tight := rankedExplain(t, pool, map[string]string{"random_page_cost": plan.rpc, "work_mem": "64kB"}, plan.generic, rankedSearch(set, rankedWord(80), "private"))
		name := rrPlanName(plan.rpc, plan.generic)
		t.Logf("%s: %d buffers, at work_mem 64kB %d over %s, %d rows tested in vain", name, roomy.buffers, tight.buffers, tight.way(), tight.rechecked)
		if tight.rechecked > 0 || tight.lossy > 0 || tight.buffers > roomy.buffers+roomy.buffers/20 {
			t.Errorf("%s: %d buffers at work_mem 64kB against %d, %d lossy pages, %d rows tested in vain", name, tight.buffers, roomy.buffers, tight.lossy, tight.rechecked)
		}
	}
}

// rankedMixed is a small store with everything a search can filter by, written
// through the production triggers: ten words of falling frequency, many blocks
// of one rank, several types, categories, tags, scopes and levels, some
// archived.
func rankedMixed(ctx context.Context, pool *pgxpool.Pool) error {
	_, err := pool.Exec(ctx, `INSERT INTO context_blocks (category, title, content, scope, type_name, sensitivity, tags, is_archived, metadata)
		SELECT 'fach' || g % 7, 'Eintrag ' || g || CASE WHEN g % 11 = 0 THEN ' segel1' ELSE '' END,
		       (SELECT COALESCE(string_agg(repeat('segel' || w || ' ', 1 + (g * w) % 3), 'und '), 'leer') FROM generate_series(1, 10) w WHERE (g * 7919 + w * 104729) % 100 < 100 / w)
		         || ' houses Häuser running the die ' || CASE WHEN g % 3 = 0 THEN repeat('ballast' || g || ' ', 300) ELSE '' END,
		       (ARRAY['private', 'private', 'private', 'zweite', 'dritte'])[1 + (g / 3) % 5],
		       (ARRAY['knowledge', 'checkpoint', 'knowledge', 'system-meta', 'insight', 'reference', 'knowledge'])[1 + g % 7],
		       (ARRAY['public', 'internal', 'personal', 'credentials'])[1 + (g / 5) % 4],
		       ARRAY['t' || g % 5, 'u' || g % 13], g % 17 = 0, '{}'
		  FROM generate_series(1, 3000) g`)
	if err != nil {
		return err
	}
	_, err = pool.Exec(ctx, `VACUUM ANALYZE context_blocks`)
	return err
}

// TestSearchRankedFullTextSameAnswer: the search answers, row for row, column
// for column and in the same order, what its statement answers on a connection
// with the server's own settings, which is what it was before. 600 random
// searches over every filter.
func TestSearchRankedFullTextSameAnswer(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupSeededTestDB(t, "h1-ranked-mixed", rankedMixed)
	ctx := context.Background()
	set := rankedRegistry(t, pool)
	var ids []string
	if err := pool.QueryRow(ctx, `SELECT array_agg(id::text) FROM (SELECT id FROM context_blocks WHERE scope = 'dritte' ORDER BY id LIMIT 40) g`).Scan(&ids); err != nil {
		t.Fatal(err)
	}
	rng := rand.New(rand.NewPCG(342, 850))
	pick := func(from ...string) string { return from[rng.IntN(len(from))] }
	some := func(from []string) []string {
		var out []string
		for _, s := range from {
			if rng.IntN(2) == 0 {
				out = append(out, s)
			}
		}
		return out
	}
	now := func(share int) bool { return rng.IntN(100) < share }
	full, found := 0, 0
	for i := 0; i < 600; i++ {
		words := []string{pick("segel1", "segel2", "segel3", "segel5", "segel10", "segel7", "Häuser", "house", "the", "die", "nirgends", "Eintrag", "ballast33")}
		for now(40) {
			words = append(words, pick("segel1", "segel2", "segel4", "segel6", "running", "und"))
		}
		p := store.SearchBlocksParams{Query: strings.Join(words, " "), ReadScopes: append([]string{pick("private", "zweite")}, some([]string{"private", "zweite", "dritte", "fremd"})...),
			Limit: []int{0, 1, 5, 10, 50}[rng.IntN(5)], Compact: now(50)}
		if now(30) {
			p.Category = pick("fach1", "fach2", "fach9")
		}
		if now(25) {
			p.Tags = []string{pick("t1", "t2"), pick("u1", "u12")}
		}
		if now(20) {
			p.TagsAll = []string{pick("t3", "t4")}
		}
		if now(30) {
			p.Types = append([]string{pick("knowledge", "insight", "reference")}, some([]string{"knowledge", "reference", "gibtesnicht"})...)
		}
		if now(20) {
			p.GrantedBlockIDs = ids[:1+rng.IntN(len(ids))]
		}
		if now(20) {
			p.Sensitivity = &store.SearchSensitivityCeiling{Max: backends.Sensitivity(pick("public", "internal", "personal", "credentials")),
				Floor: map[string]backends.Sensitivity{"zweite": backends.SensPersonal}}
		}
		p.TypesExclude = store.SearchTypesExclude(set, true, p.Query, p.Types, some([]string{"reference", "insight"}))
		if !store.SearchRanksOverIndexesForTest(p) {
			t.Fatalf("%+v is not a search over the ranked types", p)
		}
		sql, args := store.SearchBlocksSQLForTest(p)
		want, err := store.RunSearchBlocksForTest(ctx, pool, set, sql, args, p.Compact)
		if err != nil {
			t.Fatalf("%+v: %v", p, err)
		}
		got, more, err := store.SearchBlocksPage(ctx, pool, set, p.Query, p.ReadScopes, p.Category, "", p.Tags, p.TagsAll, p.Limit, p.Compact, nil,
			p.GrantedBlockIDs, p.Types, p.TypesExclude, nil, p.Sensitivity)
		if err != nil || more {
			t.Fatalf("%+v: more %t, %v", p, more, err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("%+v: %d rows, want %d, or another order:\n%v\n%v", p, len(got), len(want), got, want)
		}
		if len(want) > 0 {
			found++
		}
		if len(want) == store.ClampLimit(p.Limit, store.SearchDefaultLimit, store.SearchMaxLimit) {
			full++
		}
	}
	t.Logf("600 searches, %d with an answer, %d of them cut at their limit", found, full)
	if found < 300 || full < 100 {
		t.Errorf("the searches compare too little: %d with an answer, %d cut at their limit", found, full)
	}
}

// TestSearchRankedFullTextSettingsEnd: the settings end with the search, also
// with one that is given up in the middle, and a search that is not over the
// ranked types runs without them.
func TestSearchRankedFullTextSettingsEnd(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	db := testdb.SetupSeededTestDB(t, "h1-ranked-mixed", rankedMixed)
	ctx := context.Background()
	set := rankedRegistry(t, db)
	cfg := db.Config()
	cfg.MaxConns = 1
	tracer := &reviewTracer{}
	cfg.ConnConfig.Tracer = tracer
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	changed := func() (out []string) {
		t.Helper()
		if err := pool.QueryRow(ctx, `SELECT COALESCE(array_agg(name || ' = ' || setting ORDER BY name), '{}') FROM pg_settings WHERE source = 'session'`).Scan(&out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	before := changed()
	search := func(ctx context.Context, p store.SearchBlocksParams) error {
		_, _, err := store.SearchBlocksPage(ctx, pool, set, p.Query, p.ReadScopes, "", "", nil, nil, 10, true, nil, nil, p.Types, p.TypesExclude, nil, nil)
		return err
	}
	if err := search(ctx, rankedSearch(set, "segel1", "private")); err != nil {
		t.Fatal(err)
	}
	if after := changed(); !reflect.DeepEqual(after, before) {
		t.Errorf("settings after a search: %v, before it: %v", after, before)
	}
	for i := 0; i < 20; i++ {
		short, cancel := context.WithTimeout(ctx, time.Duration(i)*100*time.Microsecond)
		_ = search(short, rankedSearch(set, "segel1 segel2", "private"))
		cancel()
		if after := changed(); !reflect.DeepEqual(after, before) {
			t.Fatalf("settings after a search given up after %d00 µs: %v, before it: %v", i, after, before)
		}
	}
	planned := 0
	for _, st := range tracer.take() {
		if strings.Contains(st.sql, "plainto_tsquery") {
			planned++
			if len(st.args) == 0 || st.args[0] != store.CustomPlanMode(pool) {
				t.Errorf("a search is sent with %v first, not planned with its word and scopes every time", st.args)
			}
		}
	}
	if planned == 0 {
		t.Error("no search was traced")
	}
	for _, p := range []store.SearchBlocksParams{
		{Query: "segel1", ReadScopes: []string{"private"}},
		{Query: "segel1", ReadScopes: []string{"private"}, Types: []string{"knowledge", "checkpoint"}},
		{ReadScopes: []string{"private"}, Types: []string{"knowledge"}},
	} {
		if err := search(ctx, p); err != nil {
			t.Fatal(err)
		}
	}
	for _, st := range tracer.take() {
		if strings.Contains(st.sql, "cpu_tuple_cost") {
			t.Errorf("a search that does not leave the never-ranked types out set %s", st.sql)
		}
	}
}

// TestSearchRankedFullTextMeasure prints the table of docs/operations.md for
// the store sizes of CTX_RANKED_MEASURE: what the statement read under the
// server's settings, and what the search reads.
func TestSearchRankedFullTextMeasure(t *testing.T) {
	sizes := os.Getenv("CTX_RANKED_MEASURE")
	if testing.Short() || sizes == "" {
		t.Skip("set CTX_RANKED_MEASURE to store sizes, such as 12600,1000000")
	}
	for _, size := range strings.Split(sizes, ",") {
		n, err := strconv.Atoi(size)
		if err != nil {
			t.Fatal(err)
		}
		pool := testdb.SetupSeededTestDB(t, "h1-ranked-"+size, rankedStore(n))
		set := rankedRegistry(t, pool)
		for _, pages := range []int{0, 64, 124, 440} {
			de, en := rankedFill(t, pool, pages)
			for _, scope := range []string{"private", "klein0"} {
				for _, share := range rankedShares {
					for _, plan := range rrPlans {
						settings := map[string]string{"random_page_cost": plan.rpc}
						if m := os.Getenv("CTX_RANKED_MEASURE_WORK_MEM"); m != "" {
							settings["work_mem"] = m
						}
						p := rankedSearch(set, rankedWord(share), scope)
						now := rankedExplain(t, pool, settings, plan.generic, p)
						sql, args := store.SearchBlocksSQLForTest(p)
						was := rankedExplainBare(t, pool, settings, plan.generic, sql, args)
						t.Logf("MEASURE blocks=%s lists=%d+%d scope=%s share=%d %s: before %d buffers %.1f ms %s, now %d buffers %.1f ms %s (planned in %.1f ms)", size, de, en, scope, share,
							rrPlanName(plan.rpc, plan.generic), was.buffers, was.ms, was.way(), now.buffers, now.ms, now.way(), now.planMs)
					}
				}
			}
		}
	}
}

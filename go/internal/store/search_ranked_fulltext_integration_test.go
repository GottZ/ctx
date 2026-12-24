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
// minutes. words bounds the vocabulary of the texts; 0 leaves it as large as
// they are varied.
func rankedStore(n, words int) func(ctx context.Context, pool *pgxpool.Pool) error {
	return func(ctx context.Context, pool *pgxpool.Pool) error {
		conn, err := pool.Acquire(ctx)
		if err != nil {
			return err
		}
		defer conn.Release()
		word := `substr(md5((art * 1000000 + i * 977 + j)::text), 1, 5)`
		if words > 0 {
			word = fmt.Sprintf(`(i * 977 + j * 31) %% %d`, words)
		}
		shares := strings.Trim(strings.ReplaceAll(fmt.Sprint(rankedShares), " ", ","), "[]")
		for _, sql := range []string{
			`CREATE EXTENSION IF NOT EXISTS pageinspect`,
			`CREATE TEMP TABLE texte AS SELECT art, i, to_tsvector('german', t) AS de, to_tsvector('english', t) AS en FROM (
				SELECT art, i, (SELECT string_agg('w' || ` + word + `, ' ') FROM generate_series(1, 250 * (art + 1)) j)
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
	walked                             []string // full-text indexes read without a word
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

// rankedExplain runs the search p as production sends it, and then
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
	if _, _, err := store.SearchForTest(ctx, pool, nil, p); err != nil {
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
			if name, _ := n["Index Name"].(string); n["Index Cond"] == nil && (name == ftDe || name == ftEn) {
				c.walked = append(c.walked, name)
			}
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

// rankedTypes is rankedSearch for a caller that names the ranked type instead of
// leaving the others out.
func rankedTypes(word string, scopes ...string) store.SearchBlocksParams {
	return store.SearchBlocksParams{Query: word, ReadScopes: scopes, Limit: store.SearchDefaultLimit, Compact: true, Types: []string{"knowledge"}}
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
// The planner counts a block that both indexes hold twice, so it leaves them for
// a word in more than half of the blocks it would test otherwise: a word in
// every block, or, for a search that names its type, one in most of the blocks
// of the type. Each ranked block is then tested once and those with the word
// ranked, at most two and a half times the yardstick.
func TestSearchRankedFullTextFrequentWord(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupSeededTestDB(t, "h1-ranked-8000", rankedStore(8000, 0))
	set := rankedRegistry(t, pool)
	words := map[string]int{rankedWord(5) + " " + rankedWord(50): 5}
	for _, s := range rankedShares {
		words[rankedWord(s)] = s
	}
	yard := map[string]int64{}
	for word := range words {
		c := rankedExplain(t, pool, map[string]string{"random_page_cost": "1.1"}, true, rankedSearch(set, word, "private"))
		if c.way() != "context_blocks_pkey+context_ts_de+context_ts_en" {
			t.Fatalf("%s: the yardstick goes over %s", word, c.way())
		}
		yard[word] = c.buffers
	}
	for _, pages := range []int{0, 64, 124, 440} {
		de, en := rankedFill(t, pool, pages)
		for word, share := range words {
			for _, plan := range rrPlans {
				for form, p := range map[string]store.SearchBlocksParams{"types left out": rankedSearch(set, word, "private"), "type named": rankedTypes(word, "private")} {
					got := rankedExplain(t, pool, map[string]string{"random_page_cost": plan.rpc}, plan.generic, p)
					bound := yard[word] + yard[word]/10 + int64(de+en) + 32
					if share == 100 || share >= 80 && len(p.Types) > 0 {
						bound = yard[word]*5/2 + int64(de+en)
					}
					name := fmt.Sprintf("%s beside %d+%d pages, %s, %s", word, de, en, form, rrPlanName(plan.rpc, plan.generic))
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
}

// TestSearchRankedFullTextSmallVocabulary: the planner takes a full-text index
// by a word alone, never to walk it from end to end for the ranked blocks. In a
// store of 600 different words that walk is short, and it looked cheaper than
// the word's own entries for a word in most of the blocks.
func TestSearchRankedFullTextSmallVocabulary(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupSeededTestDB(t, "h1-ranked-600-words", rankedStore(8000, 600))
	set := rankedRegistry(t, pool)
	for _, share := range []int{50, 80, 100} {
		for _, plan := range rrPlans {
			for _, p := range []store.SearchBlocksParams{rankedSearch(set, rankedWord(share), "private"), rankedTypes(rankedWord(share), "private")} {
				got := rankedExplain(t, pool, map[string]string{"random_page_cost": plan.rpc}, plan.generic, p)
				name := fmt.Sprintf("%s, types %v, %s", p.Query, p.Types, rrPlanName(plan.rpc, plan.generic))
				t.Logf("%s: %d buffers over %s (%.1f ms)", name, got.buffers, got.way(), got.ms)
				if len(got.walked) > 0 {
					t.Errorf("%s: walks %v from end to end, %d buffers", name, got.walked, got.buffers)
				}
			}
		}
	}
}

// rankedRare is rankedStore(8000, 0) with one ranked block in seventeen turned
// into an insight, whatever words it holds: a rare type.
func rankedRare(ctx context.Context, pool *pgxpool.Pool) error {
	if err := rankedStore(8000, 0)(ctx, pool); err != nil {
		return err
	}
	for _, sql := range []string{
		`ALTER TABLE context_blocks DISABLE TRIGGER USER`,
		`UPDATE context_blocks SET type_name = 'insight' WHERE type_name = 'knowledge' AND abs(hashtext(title)) % 17 = 0`,
		`ALTER TABLE context_blocks ENABLE TRIGGER USER`,
		`VACUUM ANALYZE context_blocks`,
	} {
		if _, err := pool.Exec(ctx, sql); err != nil {
			return fmt.Errorf("%.60s: %w", sql, err)
		}
	}
	return nil
}

// TestSearchRankedFullTextRareType: a search that names a rare type reads the
// vectors of the blocks of the type that hold its words, for words far more
// frequent than the type as well: it combines the index of the type with the
// full-text indexes. The planner took one of them for redundant beside the
// other (rankedTypesSQL) and tested every block of the type. Where another
// filter finds the rows, a row is asked for its type before its vectors.
func TestSearchRankedFullTextRareType(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupSeededTestDB(t, "h1b-ranked-rare", rankedRare)
	for _, words := range []string{rankedWord(5), rankedWord(20), rankedWord(50), rankedWord(20) + " " + rankedWord(50)} {
		var all, holding int64
		if err := pool.QueryRow(context.Background(), `SELECT count(*), count(*) FILTER (WHERE ts_en @@ plainto_tsquery('english', $1))
			FROM context_blocks WHERE type_name = 'insight' AND scope = 'private'`, words).Scan(&all, &holding); err != nil {
			t.Fatal(err)
		}
		for _, rpc := range testdb.RandomPageCosts {
			p := store.SearchBlocksParams{Query: words, ReadScopes: []string{"private"}, Limit: store.SearchDefaultLimit, Compact: true, Types: []string{"insight"}}
			got := rankedExplain(t, pool, map[string]string{"random_page_cost": rpc}, false, p)
			t.Logf("%s, random_page_cost %s: %d buffers over %s (%.1f ms), %d of %d blocks of the type hold it", words, rpc, got.buffers, got.way(), got.ms, holding, all)
			if bound := 9*holding + 100; got.buffers > bound {
				t.Errorf("%s, random_page_cost %s: %d buffers over %s, more than %d: it tests the blocks of the type without the word", words, rpc, got.buffers, got.way(), bound)
			}
		}
	}
	for _, rpc := range testdb.RandomPageCosts {
		p := rankedTypes(rankedWord(100), "zweite")
		p.Category = "fach4"
		got := rankedExplain(t, pool, map[string]string{"random_page_cost": rpc}, false, p)
		filter := rankedFilter.FindString(got.plan)
		if typ, text := strings.Index(filter, "array_position("), strings.Index(filter, "ts_de @@"); typ < 0 || text < 0 || typ > text {
			t.Errorf("random_page_cost %s: over %s a row's vectors are tested before its type: %s", rpc, got.way(), filter)
		}
	}
}

var rankedFilter = regexp.MustCompile(`"Filter": ".*ts_de @@.*"`)

// TestSearchRankedFullTextNotCompiled: the higher costs do not have the
// statement compiled, which takes longer than most searches run.
func TestSearchRankedFullTextNotCompiled(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupSeededTestDB(t, "h1-ranked-8000", rankedStore(8000, 0))
	var able bool
	if err := pool.QueryRow(context.Background(), `SELECT pg_jit_available()`).Scan(&able); err != nil {
		t.Fatal(err)
	}
	if !able {
		t.Skip("this server cannot compile a statement")
	}
	got := rankedExplain(t, pool, map[string]string{"jit": "on", "jit_above_cost": "0"}, false, rankedSearch(rankedRegistry(t, pool), rankedWord(50), "private"))
	if strings.Contains(got.plan, `"JIT"`) {
		t.Errorf("the search is compiled:\n%s", got.plan)
	}
}

// TestSearchRankedFullTextServerSettings: a search runs whatever values of the
// settings it changes the server has.
func TestSearchRankedFullTextServerSettings(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupSeededTestDB(t, "h1-ranked-mixed", rankedMixed)
	set := rankedRegistry(t, pool)
	for name, values := range map[string][]string{
		"parallel_setup_cost":  {"0", "1e+308"},
		"work_mem":             {"64kB", "2147483647kB"},
		"cpu_tuple_cost":       {"0", "1e+308"},
		"cpu_index_tuple_cost": {"0"},
		"jit":                  {"off"},
	} {
		for _, value := range values {
			rankedExplain(t, pool, map[string]string{name: value}, false, rankedSearch(set, "segel1", "private"))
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
	pool := testdb.SetupSeededTestDB(t, "h1-ranked-8000", rankedStore(8000, 0))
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
	pool := testdb.SetupSeededTestDB(t, "h1-ranked-8000", rankedStore(8000, 0))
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

// TestSearchRankedFullTextWorkMemMax: search.work_mem_max bounds the raise. A
// search it leaves too little for keeps whole pages, tests rows in vain and
// answers the same.
func TestSearchRankedFullTextWorkMemMax(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	db := testdb.SetupSeededTestDB(t, "h1-ranked-8000", rankedStore(8000, 0))
	set := rankedRegistry(t, db)
	need := unrankedHeapPages(t, db)*64/1024 + 1
	kB := func(n int64) *int64 { return &n }
	p := rankedSearch(set, rankedWord(80), "private")
	want, _, err := store.SearchForTest(context.Background(), db, set, p)
	if err != nil || len(want) == 0 {
		t.Fatalf("%d rows, %v", len(want), err)
	}
	for _, c := range []struct {
		server string
		max    *int64
		runs   string
		exact  bool
	}{
		{"64kB", nil, fmt.Sprintf("%dkB", need), true},
		{"64kB", kB(1 << 40), fmt.Sprintf("%dkB", need), true},
		{"64kB", kB(70), "70kB", false},
		{"64kB", kB(0), "64kB", false},
		{"4MB", kB(0), "4MB", true},
		{"4MB", kB(70), "4MB", true}, // the bound does not lower the server's value
	} {
		p.WorkMemMaxKB = c.max
		name := fmt.Sprintf("work_mem %s, bound %s", c.server, rankedBound(c.max))
		small := testdb.WithSessionSettings(t, db, map[string]string{"work_mem": c.server})
		pool, watch := testdb.WatchSetting(t, small, 1, "work_mem", func(sql string) bool { return strings.Contains(sql, "plainto_tsquery") })
		got, _, err := store.SearchForTest(context.Background(), pool, set, p)
		small.Close()
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if runs := watch.Take(); !slices.Equal(runs, []string{c.runs}) {
			t.Errorf("%s: ran with %v, want %s", name, runs, c.runs)
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s: another answer:\n%v\n%v", name, got, want)
		}
		cost := rankedExplain(t, db, map[string]string{"work_mem": c.server}, false, p)
		t.Logf("%s: %d buffers, %d lossy pages, %d rows tested in vain", name, cost.buffers, cost.lossy, cost.rechecked)
		if (cost.lossy == 0) != c.exact {
			t.Errorf("%s: %d lossy pages, want an exact bitmap: %t", name, cost.lossy, c.exact)
		}
	}
}

func rankedBound(kB *int64) string {
	if kB == nil {
		return "none"
	}
	return fmt.Sprintf("%d kB", *kB)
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
	_, err = pool.Exec(ctx, `INSERT INTO graph_cluster_topic (topic_id, scope, label, label_source, label_built_at, label_stale)
			VALUES ('`+rankedTopic+`', 'private', 'segel', 'fallback', now(), false);
		INSERT INTO graph_cluster_node (cluster_id, scope, size, repr_block_id, repr_title, repr_quality, category_counts, topic_id)
			VALUES ('019e6000-0000-7000-9000-00000000c001', 'private', 300, '019e6000-0000-7000-9000-00000000c001', 'segel', 1, '{}', '`+rankedTopic+`');
		INSERT INTO graph_cluster_member (block_id, cluster_id, scope)
			SELECT id, '019e6000-0000-7000-9000-00000000c001', 'private' FROM context_blocks WHERE scope = 'private' ORDER BY id LIMIT 300`)
	if err != nil {
		return err
	}
	_, err = pool.Exec(ctx, `VACUUM ANALYZE context_blocks`)
	return err
}

const rankedTopic = "019e6000-0000-7000-9000-000000000001"

// TestSearchRankedFullTextSameAnswer: the search answers, row for row, column
// for column and in the same order, what the statement before it answers on a
// connection with the server's own settings. 600 random searches over every
// filter.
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
			p.Types = append([]string{pick("knowledge", "insight", "reference")}, some([]string{"knowledge", "reference", "gibtesnicht", "NULL", `mit, "Komma" \ {und}`, ""})...)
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
		if now(15) {
			topic := rankedTopic
			p.Cluster = &topic
		}
		sql, args := store.SearchBlocksSQLForTest(p)
		if sql = store.RankedStatementBeforeForTest(sql, false); sql == "" {
			t.Fatalf("%+v: no statement to compare with", p)
		}
		want, err := store.RunSearchBlocksForTest(ctx, pool, set, sql, args, p.Compact)
		if err != nil {
			t.Fatalf("%+v: %v", p, err)
		}
		got, more, err := store.SearchForTest(ctx, pool, set, p)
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

// rankedInterrupt traces the statements and calls do once: when the statement
// that contains at starts, or when it has ended.
type rankedInterrupt struct {
	reviewTracer
	at  string
	end bool
	do  func()
}

type rankedInterruptKey struct{}

func (r *rankedInterrupt) TraceQueryStart(ctx context.Context, c *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
	if r.do != nil && strings.Contains(d.SQL, r.at) {
		if r.end {
			ctx = context.WithValue(ctx, rankedInterruptKey{}, true)
		} else {
			r.fire()
		}
	}
	return r.reviewTracer.TraceQueryStart(ctx, c, d)
}

func (r *rankedInterrupt) TraceQueryEnd(ctx context.Context, c *pgx.Conn, d pgx.TraceQueryEndData) {
	if r.do != nil && ctx.Value(rankedInterruptKey{}) != nil {
		r.fire()
	}
	r.reviewTracer.TraceQueryEnd(ctx, c, d)
}

func (r *rankedInterrupt) fire() {
	do := r.do
	r.do = nil
	do()
}

// TestSearchRankedFullTextSettingsEnd: the settings end with the search, also
// with one that is given up or panics on the way, on the same connection where
// it lives on, and a search that is not over the ranked types runs without
// them.
func TestSearchRankedFullTextSettingsEnd(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	db := testdb.SetupSeededTestDB(t, "h1-ranked-mixed", rankedMixed)
	ctx := context.Background()
	set := rankedRegistry(t, db)
	cfg := db.Config()
	cfg.MaxConns = 1
	tracer := &rankedInterrupt{}
	cfg.ConnConfig.Tracer = tracer
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	state := func() (pid int, changed []string) {
		t.Helper()
		if err := pool.QueryRow(ctx, `SELECT pg_backend_pid(), COALESCE((SELECT array_agg(name || ' = ' || setting ORDER BY name) FROM pg_settings WHERE source = 'session'), '{}')`).Scan(&pid, &changed); err != nil {
			t.Fatal(err)
		}
		return pid, changed
	}
	search := func(ctx context.Context, p store.SearchBlocksParams) error {
		_, _, err := store.SearchForTest(ctx, pool, set, p)
		return err
	}
	if err := search(ctx, rankedSearch(set, "segel1", "private")); err != nil {
		t.Fatal(err)
	}
	_, want := state()
	if len(want) > 0 {
		t.Errorf("settings after a search: %v", want)
	}
	for _, c := range []struct {
		at          string
		end, panics bool
		sameConn    bool // the search is given up between two statements
	}{
		{at: "cpu_tuple_cost"},
		{at: "cpu_tuple_cost", end: true, sameConn: true},
		{at: "plainto_tsquery"},
		{at: "plainto_tsquery", end: true},
		{at: "cpu_tuple_cost", end: true, panics: true, sameConn: true},
		{at: "plainto_tsquery", panics: true},
	} {
		name := fmt.Sprintf("given up at %q, ended %t, panic %t", c.at, c.end, c.panics)
		before, _ := state()
		short, cancel := context.WithCancel(ctx)
		tracer.at, tracer.end, tracer.do = c.at, c.end, func() {
			if c.panics {
				panic(name)
			}
			cancel()
		}
		func() {
			defer func() { _ = recover() }()
			_ = search(short, rankedSearch(set, "segel1", "private"))
		}()
		cancel()
		if tracer.do != nil {
			t.Fatalf("%s: the search never came by", name)
		}
		after, changed := state()
		if len(changed) > 0 {
			t.Errorf("%s: %v outlives the search", name, changed)
		}
		if c.sameConn && after != before {
			t.Errorf("%s: another connection, so nothing is shown", name)
		}
	}
	tracer.take()
	if err := search(ctx, rankedSearch(set, "segel1 segel2", "private")); err != nil {
		t.Fatal(err)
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
// the store sizes of CTX_RANKED_MEASURE: what the statement before read under
// the server's settings, and what the search reads.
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
		pool := testdb.SetupSeededTestDB(t, "h1-ranked-"+size, rankedStore(n, 0))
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
						was := rankedExplainBare(t, pool, settings, plan.generic, store.RankedStatementBeforeForTest(sql, false), args)
						t.Logf("MEASURE blocks=%s lists=%d+%d scope=%s share=%d %s: before %d buffers %.1f ms %s, now %d buffers %.1f ms %s (planned in %.1f ms)", size, de, en, scope, share,
							rrPlanName(plan.rpc, plan.generic), was.buffers, was.ms, was.way(), now.buffers, now.ms, now.way(), now.planMs)
					}
				}
			}
		}
	}
}

//go:build integration

// The search inside one root session ranks like the search over the stored
// vectors, whichever blocks have theirs (issue #343).
//
//	go test -tags=integration -p 1 ./internal/store/ -run 'TestSearchRootSession(RanksLike|Computes|LeavesGrantsOut|ReadsTheLists)' -count=1 -v
package store_test

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// rootWords are words both configurations stem, drop or leave alone, and what
// the parser takes for more than a word.
var rootWords = strings.Fields(`Haus Häuser häuslich laufen läuft gelaufen running runs ran the der die das und and
	session Sitzung Sitzungen error errors Fehler fehlerhaft go/internal/store/blocks.go v5.103.86 gz@example.org
	https://example.org/a/b?c=d 4217 0x1f rate-limit retry_after größte Größe naïve 数据库 ` + "`own`" + ` line lines lined`)

func rootText(r *rand.Rand, words int) string {
	out := make([]string, words)
	for i := range out {
		out[i] = rootWords[r.IntN(len(rootWords))]
	}
	return strings.Join(out, " ")
}

// rootSessionsSeed writes sessions sessions through the store's write path, the
// blocks of session n in the category "session-<n>", so that the search with
// that category is the search with root_session as it was before the field.
func rootSessionsSeed(t *testing.T, pool *pgxpool.Pool, r *rand.Rand, sessions int) {
	t.Helper()
	store1 := func(category, title, content string, metadata map[string]any) string {
		b, err := store.UpsertBlock(context.Background(), pool, category, title, content, nil, metadata, "rs-rank", true, store.SensitivityWrite{}, "checkpoint")
		if err != nil {
			t.Fatalf("seed %s: %v", title, err)
		}
		return b.ID
	}
	for n := 0; n < sessions; n++ {
		category, root := fmt.Sprintf("session-%d", n), fmt.Sprintf("root %d", n)
		named := map[string]any{"root_session_id": root}
		var listed []string
		for i := 0; i < 12+r.IntN(12); i++ {
			title, text := fmt.Sprintf("%s %d", rootText(r, r.IntN(4)), i), rootText(r, r.IntN(60))
			if i%3 == 0 {
				text = rootText(rand.New(rand.NewPCG(uint64(n), 7)), 9) // the same text again: ranks that tie
			}
			if i%2 == 0 {
				store1(category, title, text+" ", named)
			} else {
				listed = append(listed, store1(category, title, text+" ", nil))
			}
		}
		store1(category, "manifest "+root, rootText(r, 5), map[string]any{"root_session_id": root, "source_block_ids": listed})
	}
}

// rootWithoutVectors empties stored vectors of the blocks where says so:
// neither trigger that would compute them again runs.
func rootWithoutVectors(t *testing.T, pool *pgxpool.Pool, set, where string) {
	t.Helper()
	for _, sql := range []string{
		`ALTER TABLE context_blocks DISABLE TRIGGER trg_block_fulltext`,
		`UPDATE context_blocks SET ` + set + ` WHERE ` + where,
		`ALTER TABLE context_blocks ENABLE TRIGGER trg_block_fulltext`,
	} {
		if _, err := pool.Exec(context.Background(), sql); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
}

// The answer is that of the search over the stored vectors, and it stays the
// same, row for row and in its order, when some of the blocks or all of them
// have lost one of their vectors or both.
func TestSearchRootSessionRanksLikeTheStoredVectors(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupTestDB(t)
	r := rand.New(rand.NewPCG(343, 1224))
	const sessions = 8
	rootSessionsSeed(t, pool, r, sessions)
	ctx, scopes, checkpoint := context.Background(), []string{"rs-rank"}, []string{"checkpoint"}

	type answer struct {
		root, query string
		limit       int
		compact     bool
		rows        []store.BlockPreview
		more        bool
	}
	var answers []answer
	cut, empty := 0, 0
	compare := func(session int, query string, limit int, compact bool) {
		t.Helper()
		category, root := fmt.Sprintf("session-%d", session), fmt.Sprintf("root %d", session)
		want, wantMore, err := store.SearchBlocksPage(ctx, pool, nil, query, scopes, category, "", "", nil, nil, limit, compact, nil, nil, checkpoint, nil, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		got, more, err := store.SearchBlocksPage(ctx, pool, nil, query, scopes, "", "", root, nil, nil, limit, compact, nil, nil, checkpoint, nil, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got, want) || more != wantMore {
			t.Errorf("%q in session %d, limit %d, compact %v: the session answers %v (more %v), the stored vectors %v (more %v)", query, session, limit, compact, rootIDs(got), more, rootIDs(want), wantMore)
		}
		answers = append(answers, answer{root, query, limit, compact, want, wantMore})
		if len(want) == limit {
			cut++
		}
		if len(want) == 0 {
			empty++
		}
	}
	for i := 0; i < 600; i++ {
		compare(r.IntN(sessions), rootText(r, 1+r.IntN(3)), 1+r.IntN(12), i%2 == 0)
	}
	for session := 0; session < sessions; session++ {
		compare(session, "", 5, true)
		compare(session, "", 50, false)
	}
	compared := len(answers)
	t.Logf("%d answers compared, %d of them cut at their limit, %d empty", compared, cut, empty)
	if cut < 50 || empty == 0 || empty > compared/2 {
		t.Errorf("premise: of %d answers %d are cut at their limit and %d are empty", compared, cut, empty)
	}

	// The same searches again, with blocks beside each other that have both
	// vectors, one of the two and none, and then with no vector left.
	for _, state := range []struct {
		name, set string
		kinds     int
	}{
		{"some vectors gone", `ts_de = CASE WHEN n % 4 < 2 THEN ts_de END, ts_en = CASE WHEN n % 2 = 0 THEN ts_en END FROM (SELECT id AS block, row_number() OVER (ORDER BY id) AS n FROM context_blocks) AS numbered`, 4},
		{"every vector gone", `ts_de = NULL, ts_en = NULL FROM (SELECT id AS block FROM context_blocks) AS every`, 1},
	} {
		rootWithoutVectors(t, pool, state.set, "id = block")
		var kinds int
		if err := pool.QueryRow(ctx, `SELECT count(DISTINCT (ts_de IS NULL, ts_en IS NULL)) FROM context_blocks`).Scan(&kinds); err != nil || kinds != state.kinds {
			t.Fatalf("premise: %s: %d kinds of blocks (%v), want %d", state.name, kinds, err, state.kinds)
		}
		for _, a := range answers {
			got, more, err := store.SearchBlocksPage(ctx, pool, nil, a.query, scopes, "", "", a.root, nil, nil, a.limit, a.compact, nil, nil, checkpoint, nil, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, a.rows) || more != a.more {
				t.Errorf("%s: %q in %s, limit %d, compact %v: %v (more %v), with every vector %v (more %v)", state.name, a.query, a.root, a.limit, a.compact, rootIDs(got), more, rootIDs(a.rows), a.more)
			}
		}
	}
	// With them the search over the type finds nothing any more.
	over, _, err := store.SearchBlocksPage(ctx, pool, nil, "Haus", scopes, "session-3", "", "", nil, nil, 50, true, nil, nil, checkpoint, nil, nil, nil)
	if err != nil || len(over) != 0 {
		t.Errorf("premise: the search over the type without stored vectors: %v, %v; want no row", rootIDs(over), err)
	}
}

// TestSearchRootSessionComputesOnlyMissingVectors: a vector the block holds is
// read, not computed again. The two computations take some 10 ms for a part of
// 40 000 characters, and the search holds a connection of the pool for as long
// as they run. The blocks here are none a write leaves behind. Their vectors
// are not those of their text, so the answer shows which of the two was
// searched. And the text of the block that holds both is one PostgreSQL
// refuses to compute a vector from (54000), so a search that computed one all
// the same would fail.
func TestSearchRootSessionComputesOnlyMissingVectors(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	ids := map[string]string{}
	for _, title := range []string{"both", "german", "english", "none"} {
		b, err := store.UpsertBlock(ctx, pool, "k", title, "written", nil, map[string]any{"root_session_id": "r"}, "rs-stored", true, store.SensitivityWrite{}, "checkpoint")
		if err != nil {
			t.Fatal(err)
		}
		ids[b.ID] = title
	}
	rootWithoutVectors(t, pool, `ts_de = CASE WHEN title IN ('both', 'german') THEN to_tsvector('german', 'gespeichert') END,
		ts_en = CASE WHEN title IN ('both', 'english') THEN to_tsvector('english', 'stored') END`, "true")
	for _, sql := range []string{
		`ALTER TABLE context_blocks DISABLE TRIGGER trg_block_fulltext_text`,
		`UPDATE context_blocks SET content = (SELECT string_agg(md5(i::text), ' ') FROM generate_series(1, 40000) AS i) WHERE title = 'both'`,
	} {
		if _, err := pool.Exec(ctx, sql); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	var pgErr *pgconn.PgError
	if _, err := pool.Exec(ctx, `SELECT to_tsvector('german', content) FROM context_blocks WHERE title = 'both'`); !errors.As(err, &pgErr) || pgErr.Code != "54000" {
		t.Fatalf("premise: the vector of the long text: %v, want SQLSTATE 54000", err)
	}
	for query, want := range map[string]string{
		"gespeichert": "both german",
		"stored":      "both english",
		"written":     "english german none", // the vector the block lacks is that of its text
	} {
		rows, _, err := store.SearchBlocksPage(ctx, pool, nil, query, []string{"rs-stored"}, "", "", "r", nil, nil, 10, true, nil, nil, []string{"checkpoint"}, nil, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, r := range rows {
			got = append(got, ids[r.ID])
		}
		slices.Sort(got)
		if strings.Join(got, " ") != want {
			t.Errorf("%q answers the blocks with these vectors stored: %v, want %s", query, got, want)
		}
	}
}

// TestSearchRootSessionLeavesGrantsOutUnderACeiling: under a sensitivity
// ceiling a grant opens no block, because the floor of its scope is not among
// the resolved ones. Neither a part of the session that was granted nor one
// that a granted manifest lists is answered, as the search without
// root_session answers neither. The handlers resolve no grants under a
// ceiling; this holds the store to it as well.
func TestSearchRootSessionLeavesGrantsOutUnderACeiling(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	names := map[string]string{}
	seed := func(scope, title string, metadata map[string]any) string {
		b, err := store.UpsertBlock(ctx, pool, "k", title, "a passage", nil, metadata, scope, true, store.SensitivityWrite{Value: backends.SensPublic, Manual: true}, "checkpoint")
		if err != nil {
			t.Fatalf("seed %s: %v", title, err)
		}
		names[b.ID] = title
		return b.ID
	}
	named := map[string]any{"root_session_id": "r"}
	seed("rs-own", "own", named)
	listed := seed("rs-own", "own, listed by the granted manifest", nil)
	grants := []string{
		seed("rs-other", "granted", named),
		seed("rs-other", "granted manifest", map[string]any{"root_session_id": "r", "source_block_ids": []string{listed}}),
	}
	seed("rs-other", "not granted", named)
	for _, c := range []struct {
		name    string
		ceiling *store.SearchSensitivityCeiling
		want    []string
	}{
		{"no ceiling", nil, []string{"granted", "granted manifest", "own", "own, listed by the granted manifest"}},
		{"ceiling", &store.SearchSensitivityCeiling{Max: backends.SensCredentials}, []string{"own"}},
	} {
		for _, query := range []string{"passage", ""} {
			rows, _, err := store.SearchBlocksPage(ctx, pool, nil, query, []string{"rs-own"}, "", "", "r", nil, nil, 10, true, nil, grants, []string{"checkpoint"}, nil, nil, c.ceiling)
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, r := range rows {
				got = append(got, names[r.ID])
			}
			slices.Sort(got)
			if !slices.Equal(got, c.want) {
				t.Errorf("%s, query %q: answers %q, want %q", c.name, query, got, c.want)
			}
		}
	}
}

// TestSearchRootSessionReadsTheListsOfAClient: metadata.source_block_ids is
// what a client wrote, up to the bound of a block's metadata. Lists full of
// entries that name no block, or one block over and over, cost the time to read
// them and never the answer: gathered with every entry, 200 of these lists grew
// an array past the largest value PostgreSQL holds, and the search failed.
func TestSearchRootSessionReadsTheListsOfAClient(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	seed := func(title string, metadata map[string]any) string {
		b, err := store.UpsertBlock(ctx, pool, "k", title, "a passage", nil, metadata, "rs-lists", true, store.SensitivityWrite{}, "checkpoint")
		if err != nil {
			t.Fatalf("seed %s: %v", title, err)
		}
		return b.ID
	}
	part := seed("the part", nil)
	same := make([]string, 26000)
	for i := range same {
		same[i] = part
	}
	seed("no ids", map[string]any{"root_session_id": "r", "source_block_ids": make([]any, 200000)})
	seed("one id", map[string]any{"root_session_id": "r", "source_block_ids": same})
	tr := &exactTitleTracer{match: "WITH own"}
	cfg := pool.Config()
	cfg.ConnConfig.Tracer = tr
	tp, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer tp.Close()
	rows, _, err := store.SearchBlocksPage(ctx, tp, nil, "passage", []string{"rs-lists"}, "", "", "r", nil, nil, 10, true, nil, nil, []string{"checkpoint"}, nil, nil, nil)
	if err != nil || len(rows) != 3 {
		t.Fatalf("the session answers %v, %v; want the part and its two manifests", rootIDs(rows), err)
	}
	// The ids that reach the read by primary key are the three blocks'.
	cost := testdb.ExplainCustom(t, (&rrPlanners{t: t}).pool(pool, testdb.DeploymentRandomPageCost, tr.settings), tr.sql, tr.args...)
	if got := rootPlanOf(t, cost).listRows(); got != 3 {
		t.Errorf("%v ids reach the array, want 3: %s", got, headPlanChain(t, cost.Plan))
	}
}

func rootIDs(rows []store.BlockPreview) []string {
	ids := make([]string, len(rows))
	for i, r := range rows {
		ids[i] = r.ID
	}
	return ids
}

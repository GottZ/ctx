//go:build integration

// The search inside one root session ranks like the search over the stored
// vectors, and does not read them (issue #343).
//
//	go test -tags=integration -p 1 ./internal/store/ -run TestSearchRootSessionRanksLikeTheStoredVectors -count=1 -v
package store_test

import (
	"context"
	"fmt"
	"math/rand/v2"
	"reflect"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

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

func TestSearchRootSessionRanksLikeTheStoredVectors(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupTestDB(t)
	r := rand.New(rand.NewPCG(343, 1224))
	const sessions = 8
	rootSessionsSeed(t, pool, r, sessions)
	ctx, scopes, checkpoint := context.Background(), []string{"rs-rank"}, []string{"checkpoint"}

	cut, empty, compared := 0, 0, 0
	compare := func(session int, query string, limit int, compact bool) []store.BlockPreview {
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
		compared++
		if len(want) == limit {
			cut++
		}
		if len(want) == 0 {
			empty++
		}
		return got
	}
	for i := 0; i < 600; i++ {
		compare(r.IntN(sessions), rootText(r, 1+r.IntN(3)), 1+r.IntN(12), i%2 == 0)
	}
	for session := 0; session < sessions; session++ {
		compare(session, "", 5, true)
		compare(session, "", 50, false)
	}
	t.Logf("%d answers compared, %d of them cut at their limit, %d empty", compared, cut, empty)
	if cut < 50 || empty == 0 || empty > compared/2 {
		t.Errorf("premise: of %d answers %d are cut at their limit and %d are empty", compared, cut, empty)
	}

	// The session's search answers the same with the stored vectors gone.
	var before [][]store.BlockPreview
	queries := []string{"Haus", "error line", "Sitzung", "rate-limit"}
	for _, q := range queries {
		before = append(before, compare(3, q, 50, true))
	}
	for _, sql := range []string{
		`ALTER TABLE context_blocks DISABLE TRIGGER trg_block_fulltext`,
		`UPDATE context_blocks SET ts_de = NULL, ts_en = NULL`,
	} {
		if _, err := pool.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	for i, q := range queries {
		got, _, err := store.SearchBlocksPage(ctx, pool, nil, q, scopes, "", "", "root 3", nil, nil, 50, true, nil, nil, checkpoint, nil, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		if len(got) == 0 || !reflect.DeepEqual(rootIDs(got), rootIDs(before[i])) {
			t.Errorf("%q without stored vectors: %v, with them %v", q, rootIDs(got), rootIDs(before[i]))
		}
		over, _, err := store.SearchBlocksPage(ctx, pool, nil, q, scopes, "session-3", "", "", nil, nil, 50, true, nil, nil, checkpoint, nil, nil, nil)
		if err != nil || len(over) != 0 {
			t.Errorf("premise: %q over the type without stored vectors: %v, %v; want no row", q, rootIDs(over), err)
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

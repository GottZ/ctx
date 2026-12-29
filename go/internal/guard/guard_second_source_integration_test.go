//go:build integration

// Issue #783: the second candidate source of a check through the HNSW index
// (secondsource.go). A duplicate the graph does not hold an element of is
// found by the key of its content or of its title, through the production
// path (store.UpsertBlock, store.StoreEmbedding, RunGuardBatch), with every
// candidate predicate of the check and at a bounded cost.
package guard_test

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/blocktype"
	"github.com/GottZ/ctx/internal/embedmigration"
	"github.com/GottZ/ctx/internal/guard"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// ssBlock is one block of a fixture: category and content are free, unlike
// epWrite's.
type ssBlock struct {
	scope, typeName, category, title, content string
	vec                                       []float32
}

func ssWrite(t *testing.T, pool *pgxpool.Pool, b ssBlock) string {
	t.Helper()
	ctx := context.Background()
	if b.typeName == "" {
		b.typeName = "knowledge"
	}
	if b.category == "" {
		b.category = "ss783"
	}
	w, err := store.UpsertBlock(ctx, pool, b.category, b.title, b.content, nil, nil, b.scope, true, store.SensitivityWrite{}, b.typeName)
	if err != nil {
		t.Fatalf("upsert %q: %v", b.title, err)
	}
	if err := store.StoreEmbedding(ctx, pool, w.ID, "ss783-model", b.vec); err != nil {
		t.Fatalf("embed %q: %v", b.title, err)
	}
	return w.ID
}

// ssGraphTakes switches whether idx_embedding_hnsw takes new entries: a row
// written while it does not has no element in the graph, which is what no
// window reaches (an element without an incoming edge looks the same to a
// search). Reads go on using the index.
func ssGraphTakes(t *testing.T, pool *pgxpool.Pool, takes bool) {
	t.Helper()
	if _, err := pool.Exec(context.Background(),
		`UPDATE pg_index SET indisready = $1 WHERE indexrelid = 'idx_embedding_hnsw'::regclass`, takes); err != nil {
		t.Fatalf("indisready %v: %v", takes, err)
	}
}

// ssClear archives blocks of scope and takes what is left of them out of the
// key index, so that no case starts with the entries of the cases before it
// behind its keys: a probe reads a random sample of about
// guard.exact_max_candidates of them.
func ssClear(t *testing.T, pool *pgxpool.Pool, scope string, ids ...string) {
	t.Helper()
	ctx := context.Background()
	for _, id := range ids {
		if _, err := store.DeleteBlock(ctx, pool, id, []string{scope}); err != nil {
			t.Fatalf("archive %s: %v", id, err)
		}
	}
	if _, err := pool.Exec(ctx, `VACUUM context_blocks`); err != nil {
		t.Fatalf("vacuum: %v", err)
	}
}

// ssSettle runs the guard over everything that waits.
func ssSettle(t *testing.T, own *pgxpool.Pool, set *blocktype.Set, search guard.Search) {
	t.Helper()
	for range 20 {
		if _, n := epRun(t, own, set, 100, search); n == 0 {
			return
		}
	}
	t.Fatal("the guard never ran out of blocks")
}

// ssIndexAnswer is the answer of the check through the graph alone, the
// first source, on the state the batch will meet.
func ssIndexAnswer(t *testing.T, pool *pgxpool.Pool, set *blocktype.Set, id, typeName string) *guard.GuardResult {
	t.Helper()
	ctx := context.Background()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	if _, err := tx.Exec(ctx, `SELECT set_config('hnsw.ef_search', '1000', true)`); err != nil {
		t.Fatal(err)
	}
	dup, review := set.GuardThresholds(typeName)
	r, err := guard.CheckBlockForTest(ctx, tx, id, dup, review, set.GuardCandidateTypes(), set.GuardSameScopeOnly(typeName), false)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// ssCircle fills scope past the exact limit with blocks far from everything,
// so that its checks go through the index.
func ssCircle(t *testing.T, pool *pgxpool.Pool, rng *rand.Rand, scope string, n int) {
	t.Helper()
	for i := range n {
		ssWrite(t, pool, ssBlock{scope: scope, typeName: "checkpoint", title: fmt.Sprintf("filler %s %d", scope, i),
			content: fmt.Sprintf("filler %s %d", scope, i), vec: epVec(rng)})
	}
}

// ssSearch is the shipped window with a small exact limit, so that a circle
// of a few dozen blocks goes through the index; the limit is the second
// source's budget too.
var ssSearch = guard.Search{EfSearch: guard.SearchDefaultForTest.EfSearch, ExactMaxCandidates: 30}

// TestGuardSecondSourceFindsWhatTheGraphMisses: the original of a duplicate
// has no element in the graph, so the check through the index answers clean
// at its largest window. The batch finds the original by the same content or
// by a close title, archives the duplicate against it and says so in the
// audit row; under guard.verdict = llm it flags the block and the verdict's
// candidates hold the original. A reworded text under an unrelated title
// stays the graph's alone: clean. All of it with and without a serving model.
func TestGuardSecondSourceFindsWhatTheGraphMisses(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	rng := rand.New(rand.NewSource(7831))
	set := blocktype.NewRegistry().Snapshot()
	own := epOwnPool(t, pool, nil)
	ssCircle(t, pool, rng, "private", ssSearch.ExactMaxCandidates+10)

	original := ssBlock{scope: "private", title: "Quarterly backup report of the storage host, October",
		content: "The nightly dump of the storage host failed twice and was repeated by hand."}
	// Without a serving model, then bound to the one the vectors carry: the
	// batch and the verdict then send their statements of that model.
	for _, bound := range []bool{false, true} {
		if bound {
			servingRegister(t, pool, "ss783-model", &embedmigration.Calibration{Guard: blocktype.ShippedGuardCalibration(), Source: "test"})
			servingSwitch(t, pool, "ss783-model")
		}
		for _, c := range []struct {
			name  string
			dup   ssBlock
			found bool
		}{
			{"same content, another title", ssBlock{title: "Notes 17", content: original.content}, true},
			{"close title, another content", ssBlock{title: "Quarterly backup report of the storage host, October (copy)", content: "The dump of the storage host failed two times; it was repeated manually."}, true},
			{"same title in another case and category", ssBlock{category: "ss783-other", title: strings.ToUpper(original.title), content: "Two dumps of the storage host failed."}, true},
			{"another content under an unrelated title", ssBlock{title: "Zwei Fehlschläge am Dienstag", content: "Two dumps of that machine went wrong."}, false},
		} {
			for _, llm := range []bool{false, true} {
				t.Run(fmt.Sprintf("bound=%v/%s/llm=%v", bound, c.name, llm), func(t *testing.T) {
					scope := fmt.Sprintf("ss-%s-%v-%v", strings.ReplaceAll(c.name[:9], " ", ""), llm, bound)
					epTenant(t, pool, strings.ToLower(scope), scope)
					ssCircle(t, pool, rng, scope, ssSearch.ExactMaxCandidates+10)
					ssSettle(t, own, set, ssSearch)

					v := epVec(rng)
					orig, dup := original, c.dup
					orig.scope, orig.vec = scope, v
					dup.scope, dup.vec = scope, epNear(rng, v, 0.99)
					ssGraphTakes(t, pool, false)
					origID := ssWrite(t, pool, orig)
					ssSettle(t, own, set, ssSearch)
					ssGraphTakes(t, pool, true)
					dupID := ssWrite(t, pool, dup)
					// The title and the content are every case's.
					t.Cleanup(func() { ssClear(t, pool, scope, origID, dupID) })

					if r := ssIndexAnswer(t, pool, set, dupID, "knowledge"); r.Decision != "clean" || (r.MatchedID != nil && *r.MatchedID == origID) {
						t.Fatalf("fixture: the graph alone answers %+v, want clean without the original", r)
					}

					search := ssSearch
					search.LLMVerdict = llm
					p, n := epRun(t, own, set, 10, search)
					if n != 1 || p.indexChecks != 1 {
						t.Fatalf("processed %d blocks, %d of them through the index, want 1 and 1", n, p.indexChecks)
					}
					// The source runs with its sample size, the statements
					// after it without.
					if want := []string{strconv.Itoa(ssSearch.ExactMaxCandidates)}; !slices.Equal(p.ginLimitAtSource, want) || p.ginLimitAtCommit != "0" {
						t.Errorf("gin_fuzzy_search_limit %v at the source's statement and %q at the commit, want %v and 0", p.ginLimitAtSource, p.ginLimitAtCommit, want)
					}
					got := epVerdictOf(t, pool, dupID)
					want := epVerdict{decision: "near_duplicate", sim: got.sim, matched: origID, status: "archived_dup", archived: true}
					if llm {
						want.decision, want.status, want.archived = "needs_review", "needs_review", false
					}
					if !c.found {
						want = epVerdict{decision: "clean", sim: got.sim, matched: got.matched, status: "clean"}
					}
					if got != want {
						t.Errorf("verdict %+v, want %+v", got, want)
					}
					if !llm {
						return
					}
					_, review := set.GuardThresholds("knowledge")
					verdictSet, err := guard.BindServing(ctx, pool, set)
					if err != nil {
						t.Fatal(err)
					}
					if labels := verdictSet.GuardServingLabels(); (labels != nil) != bound {
						t.Fatalf("the verdict's set is bound to %v, want bound=%v", labels, bound)
					}
					cands, err := guard.VerdictCandidates(ctx, pool, verdictSet, dupID, 3, ssSearch.EfSearch, ssSearch.ExactMaxCandidates, review, nil)
					if err != nil {
						t.Fatal(err)
					}
					if has := slices.ContainsFunc(cands, func(n guard.VerdictNeighbour) bool { return n.ID == origID }); has != c.found {
						t.Errorf("the verdict's candidates are %+v, the original among them: %v, want %v", cands, has, c.found)
					}
				})
			}
		}
	}
}

// TestGuardSecondSourceKeepsTheCandidateRules: a twin (same content, same
// title, same vector, no element in the graph) that breaks one rule of the
// check's candidates is not found by the second source either: another
// tenant's, one of an unowned scope, another scope of the tenant for a
// same-scope type, archived, a stale vector, a type that is no candidate,
// another embedding model for a batch bound to one, superseded by a third
// block. The control twins break none and are found, across the tenant's
// scopes as well.
func TestGuardSecondSourceKeepsTheCandidateRules(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	rng := rand.New(rand.NewSource(7832))
	set := blocktype.NewRegistry().Snapshot()
	own := epOwnPool(t, pool, nil)
	epTenant(t, pool, "ss-own", "ss-own", "ss-own2")
	epTenant(t, pool, "ss-foreign", "ss-foreign")
	ssCircle(t, pool, rng, "ss-own", ssSearch.ExactMaxCandidates+10)
	ssSettle(t, own, set, ssSearch)

	for i, c := range []struct {
		name     string
		twin     string // its scope
		typeName string // of the checked block and the twin
		twinType string
		labels   []string
		spoil    func(t *testing.T, id string, v []float32)
		found    bool
	}{
		{name: "control", twin: "ss-own", found: true},
		{name: "control, another scope of the tenant", twin: "ss-own2", found: true},
		{name: "control, bound to the twin's model", twin: "ss-own", labels: []string{"ss783-model"}, found: true},
		{name: "another tenant", twin: "ss-foreign"},
		{name: "an unowned scope", twin: "ss-orphan"},
		{name: "another scope of the tenant, same-scope type", twin: "ss-own2", typeName: "issue"},
		{name: "control, same-scope type", twin: "ss-own", typeName: "issue", found: true},
		{name: "a type that is no candidate", twin: "ss-own", twinType: "checkpoint"},
		{name: "archived", twin: "ss-own", spoil: func(t *testing.T, id string, _ []float32) {
			if _, err := store.DeleteBlock(ctx, pool, id, []string{"ss-own"}); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "a stale vector", twin: "ss-own", spoil: func(t *testing.T, id string, _ []float32) {
			if _, err := pool.Exec(ctx, `UPDATE context_blocks SET embedding_stale = true WHERE id = $1::uuid`, id); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "another embedding model", twin: "ss-own", labels: []string{"ss783-model"}, spoil: func(t *testing.T, id string, _ []float32) {
			if _, err := pool.Exec(ctx, `UPDATE context_blocks SET embed_model = 'ss783-other' WHERE id = $1::uuid`, id); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "superseded by a third block", twin: "ss-own", spoil: func(t *testing.T, id string, v []float32) {
			if _, err := store.UpsertBlockSupersedes(ctx, pool, "ss783-sup", "replaces "+id, "replaces "+id, nil, nil, "ss-own", true,
				store.SensitivityWrite{}, "knowledge", store.SupersedesDeclaration{TargetID: id, APIKeyID: "ss783", Types: set}); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			if c.typeName == "" {
				c.typeName = "knowledge"
			}
			if c.twinType == "" {
				c.twinType = c.typeName
			}
			title := fmt.Sprintf("Certificate rotation of the edge proxies, case %s", strings.Repeat(string(rune('a'+i)), 5))
			content := fmt.Sprintf("The certificates of the edge proxies were rotated, case %d.", i)
			v := epVec(rng)
			ssGraphTakes(t, pool, false)
			twin := ssWrite(t, pool, ssBlock{scope: c.twin, typeName: c.twinType, category: "ss783-twin", title: title, content: content, vec: v})
			if c.spoil != nil {
				c.spoil(t, twin, v)
			}
			ssGraphTakes(t, pool, true)
			checked := ssWrite(t, pool, ssBlock{scope: "ss-own", typeName: c.typeName, title: title, content: content, vec: epNear(rng, v, 0.995)})

			tx, err := pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback(ctx) //nolint:errcheck
			dup, review := set.GuardThresholds(c.typeName)
			sso := set.GuardSameScopeOnly(c.typeName)
			index, err := guard.CheckBlockOfForTest(ctx, tx, checked, dup, review, set.GuardCandidateTypes(), sso, false, c.labels)
			if err != nil {
				t.Fatal(err)
			}
			if index.MatchedID != nil && *index.MatchedID == twin {
				t.Fatalf("fixture: the graph finds the twin")
			}
			got, err := guard.CheckSecondSourceForTest(ctx, tx, index, set.GuardCandidateTypes(), sso, c.labels, ssSearch.ExactMaxCandidates)
			if err != nil {
				t.Fatal(err)
			}
			if found := got.MatchedID != nil && *got.MatchedID == twin; found != c.found || (got.Decision == "near_duplicate") != c.found {
				t.Errorf("answer %+v, the twin found %v, want %v", got, found, c.found)
			}
			// The exact check of the whole circle is the reference: with the
			// second source the answer is its decision.
			exact, err := guard.CheckBlockOfForTest(ctx, tx, checked, dup, review, set.GuardCandidateTypes(), sso, true, c.labels)
			if err != nil {
				t.Fatal(err)
			}
			if got.Decision != exact.Decision {
				t.Errorf("both sources decide %s, the exact check of the circle %s", got.Decision, exact.Decision)
			}
		})
	}
}

// TestGuardSecondSourceReadsPastArchivedCopies: a content that came again
// and again leaves more archived copies than a probe examines, written before
// the live original. The source finds the original: the index holds no
// archived block. (Until a VACUUM it holds the versions from before their
// archive, which take their share of a probe's sample.)
func TestGuardSecondSourceReadsPastArchivedCopies(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	rng := rand.New(rand.NewSource(7835))
	set := blocktype.NewRegistry().Snapshot()
	const content = "The heartbeat of the backup job arrived."
	v := epVec(rng)
	for i := range ssSearch.ExactMaxCandidates + 10 {
		id := ssWrite(t, pool, ssBlock{scope: "private", title: fmt.Sprintf("Copy %d", i), content: content, vec: v})
		if _, err := store.DeleteBlock(ctx, pool, id, []string{"private"}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := pool.Exec(ctx, `VACUUM context_blocks`); err != nil {
		t.Fatal(err)
	}
	original := ssWrite(t, pool, ssBlock{scope: "private", title: "Heartbeat", content: content, vec: v})
	checked := ssWrite(t, pool, ssBlock{scope: "private", title: "Lebenszeichen", content: content, vec: epNear(rng, v, 0.995)})
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	none := &guard.GuardResult{BlockID: checked, Decision: "clean", ThresholdDuplicate: 0.98, ThresholdReview: 0.92}
	got, err := guard.CheckSecondSourceForTest(ctx, tx, none, set.GuardCandidateTypes(), false, nil, ssSearch.ExactMaxCandidates)
	if err != nil {
		t.Fatal(err)
	}
	if got.Decision != "near_duplicate" || got.MatchedID == nil || *got.MatchedID != original {
		t.Errorf("the source alone answers %+v, want near_duplicate against %s", got, original)
	}
}

// ssPlan is a node of an EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON) tree.
type ssPlan struct {
	Node     string   `json:"Node Type"`
	Relation string   `json:"Relation Name"`
	Index    string   `json:"Index Name"`
	Rows     float64  `json:"Actual Rows"`
	Loops    float64  `json:"Actual Loops"`
	Hit      int64    `json:"Shared Hit Blocks"`
	Read     int64    `json:"Shared Read Blocks"`
	Plans    []ssPlan `json:"Plans"`
}

func (p ssPlan) walk(f func(ssPlan)) {
	f(p)
	for _, c := range p.Plans {
		c.walk(f)
	}
}

// ssExplain runs one of the source's statements with its plan switches, as a
// custom or a generic plan: params are its parameter types, args its
// arguments as SQL.
func ssExplain(t *testing.T, pool *pgxpool.Pool, planOn, stmt, params, args, planMode string) ssPlan {
	t.Helper()
	ctx := context.Background()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	for _, s := range []string{planOn, "SET LOCAL jit = off", "SET LOCAL plan_cache_mode = " + planMode, "DEALLOCATE ALL",
		"PREPARE ss783(" + params + ") AS " + stmt} {
		if _, err := tx.Exec(ctx, s, pgx.QueryExecModeSimpleProtocol); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
	var raw []byte
	for range 2 { // the first run fills the connection's catalog caches
		if err := tx.QueryRow(ctx, "EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON) EXECUTE ss783("+args+")", pgx.QueryExecModeSimpleProtocol).Scan(&raw); err != nil {
			t.Fatal(err)
		}
	}
	var doc []struct {
		Plan ssPlan `json:"Plan"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	return doc[0].Plan
}

// TestGuardSecondSourceCostIsBounded: a tenant of 8 000 blocks beside 20 000
// of others, 6 000 of them under the checked block's own title and with its
// content. On a custom and a generic plan and at both page costs the source
// reaches the store's rows through its own index only (and the checked block
// through the primary key), the index hands a probe a sample of the key's
// rows however many blocks carry it, the probe examines at most the budget's
// rows, and the exact statement reads the named blocks through the primary
// key, not the circle.
func TestGuardSecondSourceCostIsBounded(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	rng := rand.New(rand.NewSource(7833))
	epTenant(t, pool, "ss-own", "ss-own")
	const title, content = "Weekly status of the machine room, calendar week 51", "Nothing to report."
	crowded := ssWrite(t, pool, ssBlock{scope: "ss-own", title: title, content: content, vec: epVec(rng)})
	plain := ssWrite(t, pool, ssBlock{scope: "ss-own", title: "Aushang zum Umbau im Treppenhaus", content: "Der Umbau dauert zwei Wochen.", vec: epVec(rng)})
	// The mass goes in without trigger work and without entries in the graph:
	// neither is read here.
	if _, err := pool.Exec(ctx, `ALTER TABLE context_blocks DISABLE TRIGGER USER`); err != nil {
		t.Fatal(err)
	}
	ssGraphTakes(t, pool, false)
	if _, err := pool.Exec(ctx, `INSERT INTO context_blocks (category, title, content, scope, lifecycle_state, type_name, embedding)
		SELECT 'mass', CASE WHEN i <= 6000 THEN $1 ELSE 'mass ' || md5(i::text) || ' ' || md5((i * 7)::text) END,
		       CASE WHEN i <= 6000 THEN $2 ELSE 'mass ' || i END,
		       CASE WHEN i <= 20000 THEN 'ss-mass-' || i ELSE 'ss-own' END, 'knowledge', 'knowledge',
		       CASE WHEN i > 20000 THEN ('[' || i || repeat(',1', 1023) || ']')::vector(1024) END
		  FROM generate_series(1, 28000) i`, title, content); err != nil {
		t.Fatal(err)
	}
	ssGraphTakes(t, pool, true)
	if _, err := pool.Exec(ctx, `ALTER TABLE context_blocks ENABLE TRIGGER USER; ANALYZE context_blocks`); err != nil {
		t.Fatal(err)
	}
	var named string // forty blocks of the circle, as many as one probe keeps
	if err := pool.QueryRow(ctx, `SELECT array_agg(id)::text FROM (SELECT id FROM context_blocks WHERE scope = 'ss-own' ORDER BY id DESC LIMIT 40) x`).Scan(&named); err != nil {
		t.Fatal(err)
	}
	const budget = 40
	const types = `ARRAY['knowledge','issue']`
	source, among := guard.SecondSourceSQLForTest()
	sample := guard.SecondSourceOnForTest(budget)
	probe := func(id string) string {
		return fmt.Sprintf(`'%s', %s, false, %d, %d`, id, types, budget, budget/guard.GuardKeysMaxForTest)
	}
	for _, c := range []struct {
		name, on, stmt, params, args string
		indexes                      []string // it has to read, besides those every form may
		buffers                      int64
	}{
		// Ten probes: a descent and a posting list each (6 000 entries: a few
		// pages), and at most 40 rows of the table.
		{"a title and content 6 000 foreign blocks share", sample, source, "uuid, text[], boolean, int, int", probe(crowded),
			[]string{"idx_blocks_guard_keys"}, guard.GuardKeysMaxForTest * (budget + 40)},
		{"a title nobody shares", sample, source, "uuid, text[], boolean, int, int", probe(plain),
			[]string{"idx_blocks_guard_keys"}, 200},
		// A descent, a heap page, the vector and the supersedes probe per
		// named block.
		{"the exact statement among 40 blocks", "SELECT 1", among, "uuid, real, real, text[], boolean, uuid[]",
			fmt.Sprintf(`'%s', 0.98, 0.92, %s, false, '%s'`, crowded, types, named), nil, 40 * 16},
	} {
		for _, cost := range testdb.RandomPageCosts {
			at := testdb.WithRandomPageCost(t, pool, cost)
			for _, mode := range []string{"force_custom_plan", "force_generic_plan"} {
				where := fmt.Sprintf("%s, random_page_cost %v, %s", c.name, cost, mode)
				plan := ssExplain(t, at, c.on, c.stmt, c.params, c.args, mode)
				read, most, sampled := map[string]bool{}, 0.0, 0.0
				plan.walk(func(n ssPlan) {
					if n.Loops == 0 {
						return
					}
					if n.Index != "" {
						read[n.Index] = true
					}
					if n.Relation == "context_blocks" {
						if n.Node == "Seq Scan" {
							t.Errorf("%s: a sequential scan of context_blocks", where)
						}
						most = max(most, n.Rows)
					}
					if n.Node == "Bitmap Index Scan" {
						sampled = max(sampled, n.Rows)
					}
				})
				t.Logf("%s: %d buffers, at most %.0f rows a scan, %.0f addresses from the index", where, plan.Hit+plan.Read, most, sampled)
				// A random sample of a size the index estimates: far below the
				// 6 000 that carry the key.
				if sampled > 10*budget {
					t.Errorf("%s: the index hands a probe %.0f row addresses, want about %d", where, sampled, budget)
				}
				allowed := append([]string{"context_blocks_pkey", "pg_index_indexrelid_index", "context_tenant_scopes_pkey", "idx_tenant_scopes_tenant",
					"idx_dream_links_target", "idx_dream_links_supersedes", "context_dream_links_pkey"}, c.indexes...)
				for name := range read {
					if !slices.Contains(allowed, name) {
						t.Errorf("%s: the plan reads %s", where, name)
					}
				}
				for _, name := range c.indexes {
					if !read[name] {
						t.Errorf("%s: the plan does not read %s", where, name)
					}
				}
				if most > budget {
					t.Errorf("%s: a scan examined %.0f rows, want at most %d", where, most, budget)
				}
				if b := plan.Hit + plan.Read; b > c.buffers {
					t.Errorf("%s: %d buffers, want at most %d", where, b, c.buffers)
				}
			}
		}
	}
}

// TestGuardSecondSourceWithoutItsIndex: while idx_blocks_guard_keys does not
// stand as migration 208 builds it, the check goes on without the second
// source: another definition under the name, INVALID, and dropped behind the
// back of a connection that has the statement prepared, as a DROP INDEX
// beside a running batch does. The source then names nobody — with the
// readiness outside its statement it would find the original by computing the
// keys of the whole store.
func TestGuardSecondSourceWithoutItsIndex(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	set := blocktype.NewRegistry().Snapshot()
	rng := rand.New(rand.NewSource(7834))
	v := epVec(rng)
	original := ssWrite(t, pool, ssBlock{scope: "private", title: "Plan of the move", content: "The move is on Friday.", vec: v})
	checked := ssWrite(t, pool, ssBlock{scope: "private", title: "Plan of the move (2)", content: "The move is on Friday.", vec: epNear(rng, v, 0.995)})
	conn, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	source := func() *guard.GuardResult {
		t.Helper()
		tx, err := conn.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx) //nolint:errcheck
		none := &guard.GuardResult{BlockID: checked, Decision: "clean", ThresholdDuplicate: 0.98, ThresholdReview: 0.92}
		got, err := guard.CheckSecondSourceForTest(ctx, tx, none, set.GuardCandidateTypes(), false, nil, 400)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	const build = `CREATE INDEX idx_blocks_guard_keys ON context_blocks USING gin (ctx_guard_keys(title, content_hash)) WITH (fastupdate = off) WHERE NOT is_archived AND lifecycle_state <> 'chunk'`
	for _, c := range []struct {
		name  string
		sql   []string
		found bool
	}{
		{"as built", nil, true},
		{"dropped beside a prepared statement", []string{`DROP INDEX CONCURRENTLY idx_blocks_guard_keys`}, false},
		{"another definition", []string{`CREATE INDEX idx_blocks_guard_keys ON context_blocks USING gin (ctx_guard_keys(title, content_hash))`}, false},
		{"built again", []string{`DROP INDEX idx_blocks_guard_keys`, build}, true},
		{"invalid", []string{`UPDATE pg_index SET indisvalid = false WHERE indexrelid = 'idx_blocks_guard_keys'::regclass`}, false},
	} {
		for _, s := range c.sql {
			if _, err := pool.Exec(ctx, s); err != nil {
				t.Fatalf("%s: %v", c.name, err)
			}
		}
		for range 7 { // past the custom plans of a prepared statement
			if got := source(); (got.MatchedID != nil && *got.MatchedID == original) != c.found {
				t.Fatalf("%s: the source answers %+v, the original found %v, want %v", c.name, got, !c.found, c.found)
			}
		}
	}
}

// TestGuardSecondSourceNeverComputesTheStoresKeys: whatever keeps the planner
// from the index, the source computes the checked block's keys at most, never
// those of the store (counted by pg_stat_xact_user_functions). A session that
// plans no bitmap scans finds the original all the same; an index the planner
// may not use yet for a transaction older than its build (indcheckxmin) is no
// source until that transaction ends.
func TestGuardSecondSourceNeverComputesTheStoresKeys(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	set := blocktype.NewRegistry().Snapshot()
	rng := rand.New(rand.NewSource(7836))
	v := epVec(rng)
	for i := range 200 {
		if _, err := store.UpsertBlock(ctx, pool, "ss783", fmt.Sprintf("mass %d", i), fmt.Sprintf("mass %d", i), nil, nil, "private", true, store.SensitivityWrite{}, "knowledge"); err != nil {
			t.Fatal(err)
		}
	}
	original := ssWrite(t, pool, ssBlock{scope: "private", title: "Plan of the move", content: "The move is on Friday.", vec: v})
	checked := ssWrite(t, pool, ssBlock{scope: "private", title: "Plan of the move (2)", content: "The move is on Friday.", vec: epNear(rng, v, 0.995)})
	source := func(t *testing.T, on *pgxpool.Pool) (found bool, calls int64) {
		t.Helper()
		tx, err := on.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx) //nolint:errcheck
		if _, err := tx.Exec(ctx, `SET LOCAL track_functions = 'all'`); err != nil {
			t.Fatal(err)
		}
		// The counter keeps a connection's earlier calls for a while.
		counted := func() (n int64) {
			t.Helper()
			if err := tx.QueryRow(ctx, `SELECT coalesce(sum(calls), 0)::bigint FROM pg_stat_xact_user_functions WHERE funcname = 'ctx_guard_keys'`).Scan(&n); err != nil {
				t.Fatal(err)
			}
			return n
		}
		before := counted()
		none := &guard.GuardResult{BlockID: checked, Decision: "clean", ThresholdDuplicate: 0.98, ThresholdReview: 0.92}
		got, err := guard.CheckSecondSourceForTest(ctx, tx, none, set.GuardCandidateTypes(), false, nil, 400)
		if err != nil {
			t.Fatal(err)
		}
		return got.MatchedID != nil && *got.MatchedID == original, counted() - before
	}
	expect := func(t *testing.T, on *pgxpool.Pool, want bool) {
		t.Helper()
		found, calls := source(t, on)
		if found != want || calls > 1 {
			t.Errorf("found the original %v with %d computations of keys, want %v with at most 1", found, calls, want)
		}
	}
	t.Run("as built", func(t *testing.T) { expect(t, pool, true) })
	t.Run("a session without bitmap scans", func(t *testing.T) {
		expect(t, epOwnPool(t, pool, map[string]string{"enable_bitmapscan": "off"}), true)
	})
	t.Run("an index younger than a running transaction", func(t *testing.T) {
		old, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer old.Rollback(ctx) //nolint:errcheck
		if _, err := old.Exec(ctx, `SELECT pg_current_xact_id()`); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `UPDATE pg_index SET indcheckxmin = true WHERE indexrelid = 'idx_blocks_guard_keys'::regclass`); err != nil {
			t.Fatal(err)
		}
		expect(t, pool, false)
		if err := old.Rollback(ctx); err != nil {
			t.Fatal(err)
		}
		expect(t, pool, true)
	})
}

// TestGuardKeys: what migration 208's header says of ctx_guard_keys. The
// first key is the content's, the second the title's whole trigram set,
// whatever case, punctuation or word order; a title without a letter or digit
// leaves the first alone; two titles share one of the title's keys about as
// often as MinHash with eight bands of five says for their trigram sets.
func TestGuardKeys(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	for _, c := range []struct {
		a, b string
		same bool
	}{
		{"Backup report, October", "backup REPORT october", true},
		{"alpha beta gamma", "gamma alpha beta", true},
		{"Größe der Öfen", "größe der öfen!", true},
		{"Backup report, October", "Backup report, November", false},
	} {
		var title, content, other bool
		if err := pool.QueryRow(ctx, `SELECT (ctx_guard_keys($1, 'h1'))[2] = (ctx_guard_keys($2, 'h2'))[2],
			(ctx_guard_keys($1, 'h1'))[1] = (ctx_guard_keys($2, 'h1'))[1],
			(ctx_guard_keys($1, 'h1'))[1] = (ctx_guard_keys($2, 'h2'))[1]`, c.a, c.b).Scan(&title, &content, &other); err != nil {
			t.Fatal(err)
		}
		if title != c.same || !content || other {
			t.Errorf("%q and %q: the key of the whole set shared %v (want %v), of the same content %v (want true), of another content %v (want false)",
				c.a, c.b, title, c.same, content, other)
		}
	}
	for title, want := range map[string]int{"": 1, "???": 1, " -- ": 1, "Abc": 2, "Weekly status of the machine room": guard.GuardKeysMaxForTest} {
		var n int
		if err := pool.QueryRow(ctx, `SELECT cardinality(ctx_guard_keys($1, 'h'))`, title).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n != want {
			t.Errorf("the title %q has %d keys, want %d", title, n, want)
		}
	}
	// Pairs that differ in one word: the share of pairs with a common key
	// against the one MinHash predicts, 1 - (1 - p)^8, p the chance that five
	// random members of the two sets together lie in both (s^5 for large
	// sets, less for the few trigrams of a short title).
	for _, words := range []int{2, 4, 7, 12} {
		var pairs int
		var s, shared, predicted float64
		if err := pool.QueryRow(ctx, `
			WITH w AS (SELECT i, j, substr(md5(i || ':' || j), 1, 5 + j % 4) AS word FROM generate_series(1, 3000) i, generate_series(1, $1::int) j),
			     p AS (SELECT string_agg(word, ' ' ORDER BY j) AS a,
			                  string_agg(CASE WHEN j = 1 + i % $1::int THEN reverse(word) || 'q' ELSE word END, ' ' ORDER BY j) AS b FROM w GROUP BY i),
			     s AS (SELECT similarity(a, b)::float8 AS s, ctx_guard_keys(a, 'h1') && ctx_guard_keys(b, 'h2') AS hit,
			                  cardinality(show_trgm(a)) + cardinality(show_trgm(b)) AS n FROM p),
			     u AS (SELECT s, hit, n / (1 + s) AS u, s * n / (1 + s) AS k FROM s)
			SELECT count(*)::int, avg(s)::float8, avg(hit::int)::float8,
			       avg(1 - (1 - greatest(k - 4, 0) * (k - 3) * (k - 2) * (k - 1) * k / ((u - 4) * (u - 3) * (u - 2) * (u - 1) * u)) ^ 8)::float8 FROM u`,
			words).Scan(&pairs, &s, &shared, &predicted); err != nil {
			t.Fatal(err)
		}
		t.Logf("%d pairs of %d words, mean similarity %.2f: %.3f share a key, MinHash predicts %.3f", pairs, words, s, shared, predicted)
		if d := shared - predicted; d < -0.05 || d > 0.05 {
			t.Errorf("%.3f of the pairs of %d words share a key, MinHash predicts %.3f", shared, words, predicted)
		}
	}
}

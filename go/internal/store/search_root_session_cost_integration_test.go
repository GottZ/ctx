//go:build integration

// What the search inside one root session costs beside 100 000 saved
// checkpoint blocks (issue #343).
//
// Before the filter an agent that looked for a passage searched the type
// checkpoint in the whole store. No full-text index holds a row of that type,
// so the search read the stored vectors of every one of them, whichever session
// it was after. With root_session it reads idx_blocks_checkpoint_root for the
// session's head, manifests and older parts and the listed parts by primary
// key, with the vectors of these alone.
//
// TestSearchRootSessionCost seeds rootSessions sessions of rootBlocks blocks
// beside small tenants, sends each search through store.SearchBlocksPage and
// EXPLAINs the statement it sent, under the settings it sent it with, as a
// generic and as a custom plan, at both random_page_cost values.
// TestSearchRootSessionInAStoreOfFewSessions does the same where the share a
// session has of the index misleads the planner, and
// TestSearchRootSessionBeforeTheStatisticsKnowOne where its statistics are
// older than the sessions. TestSearchRootSessionMeasure prints the same table for other stores:
//
//	go test -tags=integration ./internal/store/ -run 'TestSearchRootSession(Cost|InAStoreOfFewSessions|BeforeTheStatisticsKnowOne)' -count=1 -v
//	CTX_ROOT_MEASURE=20000:50:100:0:400,30:50:0:1000000:400 go test -tags=integration -p 1 ./internal/store/ -run TestSearchRootSessionMeasure -count=1 -v -timeout 2h
package store_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/blocktype"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

const (
	rootSessions  = 2000
	rootBlocks    = 50 // blocks of one session: a head, rootManifests manifests, parts
	rootManifests = 3
	rootScope     = "rs-read"
	rootForeign   = "rs-foreign" // a scope no search here reads, with the session rootShared too
	rootCategory  = "compaction-checkpoints"
	// rootShared is a session id that rootSharedBy tenants use as well, as the
	// plugin's "unknown" is.
	rootShared   = "session-000001"
	rootSharedBy = 300
	rootPassage  = "xylophone"
)

func rootOf(session int) string { return fmt.Sprintf("session-%06d", session) }

func rootBlockID(i int) string { return fmt.Sprintf("019a0000-0000-7000-8000-%012d", i) }

// rootStore is a fixture: sessions sessions of blocks blocks in rootScope, the
// parts of every second one without a session of their own (ctx_checkpoint from
// 0.15.0), tenants small scopes with 100 blocks each, others blocks of a ranked
// type in rootScope, and width characters of text in a part.
//
// stale: the statistics are from before the sessions were saved.
type rootStore struct {
	sessions, blocks, tenants, others, width int
	stale                                    bool
}

func (s rootStore) key() string {
	return fmt.Sprintf("i343-root-%d-%d-%d-%d-%d-%v", s.sessions, s.blocks, s.tenants, s.others, s.width, s.stale)
}

func (s rootStore) row(i int) []any {
	ts := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC).Add(-time.Duration(i) * time.Second)
	id, scope, category, typeName := rootBlockID(i), rootScope, rootCategory, "checkpoint"
	title, tags, metadata := "", []string{"hermes", "compaction", "source-evidence", "control"}, map[string]any{"platform": "cli"}
	passage := ""
	if i%10 == 9 {
		passage = rootPassage
	}
	content := fmt.Sprintf("### Message %d user says %s and block%d ", i, passage, i)
	saved := s.sessions * s.blocks
	switch {
	case i < saved:
		session, n := i/s.blocks, i%s.blocks
		parts := s.blocks - 1 - rootManifests
		switch {
		case n == 0:
			title, tags = "Compaction checkpoint head "+rootOf(session), []string{"hermes", "compaction", "checkpoint-head", "ctx", "control"}
			metadata = map[string]any{"root_session_id": rootOf(session), "latest_manifest_id": rootBlockID(i + 1)}
		case n <= rootManifests:
			title, tags = fmt.Sprintf("Compaction source %s manifest %d", rootOf(session), n), []string{"hermes", "compaction", "checkpoint-manifest", "ctx", "control"}
			var listed []string
			for p := 0; p < parts; p++ {
				if p%rootManifests == n-1 {
					listed = append(listed, rootBlockID(session*s.blocks+1+rootManifests+p))
				}
			}
			metadata = map[string]any{"root_session_id": rootOf(session), "source_block_ids": listed}
		default:
			title = fmt.Sprintf("Compaction source part %032x", i)
			if session%2 == 0 {
				metadata["root_session_id"] = rootOf(session)
			}
			for w := i; len(content) < s.width; w++ {
				content += fmt.Sprintf("word%d token%d the session said something about line %d and then went on ", w*7919%50000, w*104729%200000, w%997)
			}
		}
	case i < saved+rootSharedBy:
		scope, title, metadata = rootForeign, fmt.Sprintf("Compaction source part %032x", i), map[string]any{"root_session_id": rootShared}
	case i < saved+rootSharedBy+s.tenants*100:
		o := i - saved - rootSharedBy
		scope, category, typeName, tags = fmt.Sprintf("rs-tenant-%d", o/100), fmt.Sprintf("t%d-%d", o/100, o%20), "knowledge", []string{"note"}
		title, metadata = fmt.Sprintf("note %d", o), map[string]any{}
	default:
		category, typeName, tags = fmt.Sprintf("category-%d", i%40), "knowledge", []string{"note", "control"}
		title, metadata = fmt.Sprintf("note %d", i), map[string]any{}
	}
	return []any{id, category, title, content, scope, typeName, "personal", "manual", ts, ts, metadata, tags}
}

func (s rootStore) seed(ctx context.Context, pool *pgxpool.Pool) error {
	saved := s.sessions * s.blocks
	total := saved + rootSharedBy + s.tenants*100 + s.others
	if !s.stale {
		if err := s.copyRows(ctx, pool, 0, total); err != nil {
			return err
		}
		_, err := pool.Exec(ctx, `VACUUM (ANALYZE) context_blocks`)
		return err
	}
	if _, err := pool.Exec(ctx, `ALTER TABLE context_blocks SET (autovacuum_enabled = false)`); err != nil {
		return err
	}
	if err := s.copyRows(ctx, pool, saved+rootSharedBy, total); err != nil {
		return err
	}
	if _, err := pool.Exec(ctx, `VACUUM (ANALYZE) context_blocks`); err != nil {
		return err
	}
	return s.copyRows(ctx, pool, 0, saved+rootSharedBy)
}

// copyRows writes the rows from up to and without to.
func (s rootStore) copyRows(ctx context.Context, pool *pgxpool.Pool, from, to int) error {
	const workers = 4
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for wk := 0; wk < workers; wk++ {
		wg.Add(1)
		go func(next int) {
			defer wg.Done()
			_, err := pool.CopyFrom(ctx, pgx.Identifier{"context_blocks"},
				[]string{"id", "category", "title", "content", "scope", "type_name", "sensitivity", "sensitivity_source", "created_at", "updated_at", "metadata", "tags"},
				pgx.CopyFromFunc(func() ([]any, error) {
					if next >= to {
						return nil, nil
					}
					r := s.row(next)
					next += workers
					return r, nil
				}))
			if err != nil {
				errs <- fmt.Errorf("copy: %w", err)
			}
		}(from + wk)
	}
	wg.Wait()
	close(errs)
	return <-errs
}

// rootCase is one search as a caller sends it.
type rootCase struct {
	name                   string
	root, query            string
	category               string
	tags, tagsAll, exclude []string
	after                  bool
	grants                 int // that many granted blocks of rootForeign
	ceiling                backends.Sensitivity
	rows                   int // the rows of the answer, -1 for any
}

// rootCases are the searches held to the bound, in a store of rootBlocks blocks
// a session. An even session holds parts that name it, an odd one parts that
// its manifests list.
func rootCases(session int) []rootCase {
	even := session - session%2
	odd := even + 1
	return []rootCase{
		{name: "passage, parts that name the session", root: rootOf(even), query: rootPassage, rows: 5},
		{name: "passage, parts the manifests list", root: rootOf(odd), query: rootPassage, rows: 5},
		{name: "passage as the plugin asks for it", root: rootOf(odd), query: rootPassage, category: rootCategory, rows: 5},
		{name: "passage with tags", root: rootOf(odd), query: rootPassage, category: rootCategory, tags: []string{"source-evidence"}, tagsAll: []string{"hermes", "control"}, rows: 5},
		{name: "passage of no block", root: rootOf(odd), query: "nowhere", rows: 0},
		{name: "passage under a ceiling", root: rootOf(odd), query: rootPassage, ceiling: backends.SensPersonal, rows: 5},
		{name: "passage with 100 granted blocks", root: rootOf(odd), query: rootPassage, grants: 100, rows: 5},
		{name: "listing", root: rootOf(odd), rows: 10},
		{name: "listing, a later page", root: rootOf(even), after: true, rows: 10},
		{name: "a session that is not there", root: "session-of-nobody", query: rootPassage, rows: 0},
		{name: "a session id 300 other blocks use", root: rootShared, query: rootPassage, rows: 5},
	}
}

// rootSessionRun sends c through the search and explains the statement it sent,
// under the settings it sent it with, for each kind of plan and
// random_page_cost value.
func rootSessionRun(t *testing.T, pool *pgxpool.Pool, planners *rrPlanners, c rootCase, report func(kind, rpc string, cost testdb.PlanCost)) {
	t.Helper()
	ctx := context.Background()
	reg := blocktype.NewRegistry()
	reg.Boot(ctx, pool)
	tr := &exactTitleTracer{match: "WITH own"}
	cfg := pool.Config()
	cfg.ConnConfig.Tracer = tr
	tp, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer tp.Close()
	var grants []string
	if c.grants > 0 {
		rows, err := pool.Query(ctx, `SELECT id::text FROM context_blocks WHERE scope = $1 ORDER BY updated_at DESC LIMIT $2`, rootForeign, c.grants)
		if err == nil {
			grants, err = pgx.CollectRows(rows, pgx.RowTo[string])
		}
		if err != nil || len(grants) != c.grants {
			t.Fatalf("%s: grants: %v (%d)", c.name, err, len(grants))
		}
	}
	var ceiling *store.SearchSensitivityCeiling
	if c.ceiling != "" {
		ceiling = &store.SearchSensitivityCeiling{Max: c.ceiling}
	}
	search := func(after *store.SearchCursor) []store.BlockPreview {
		got, _, err := store.SearchBlocksPage(ctx, tp, reg.Snapshot(), c.query, []string{rootScope}, c.category, "", c.root, c.tags, c.tagsAll, 10, true, after, grants, []string{"checkpoint"}, c.exclude, nil, ceiling)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		return got
	}
	got := search(nil)
	if c.after {
		last := got[len(got)-1]
		got = search(&store.SearchCursor{UpdatedAt: last.UpdatedAt, ID: last.ID})
	}
	if c.rows >= 0 && len(got) != c.rows {
		t.Fatalf("%s: %d rows, want %d", c.name, len(got), c.rows)
	}
	if tr.sql == "" || tr.err != nil {
		t.Fatalf("%s: no statement for the session was sent, or its settings were not read: %v", c.name, tr.err)
	}
	// The CI image has no JIT, so its plans cannot show it.
	if tr.settings["jit"] != "off" {
		t.Errorf("%s: the statement runs with jit %s", c.name, tr.settings["jit"])
	}
	for _, rpc := range testdb.RandomPageCosts {
		planner := planners.pool(pool, rpc, tr.settings)
		report("generic", rpc, testdb.ExplainGeneric(t, planner, tr.sql, tr.args...))
		report("custom", rpc, testdb.ExplainCustom(t, planner, tr.sql, tr.args...))
	}
}

// rootSessionBound is the most buffers a search in a session of rootBlocks
// blocks may read. The searches read 60 to 146: a descent of the index of the
// sessions and of the primary key, and a page for each block that is not on the
// page before it. The 300 blocks of other tenants under the same session id
// add a page each (360).
const rootSessionBound = 500

// rootPlanNode is the part of a plan node rootSessionReads and listRows read.
type rootPlanNode struct {
	Relation   string         `json:"Relation Name"`
	Index      string         `json:"Index Name"`
	Subplan    string         `json:"Subplan Name"`
	ActualRows float64        `json:"Actual Rows"`
	TotalCost  float64        `json:"Total Cost"`
	Plans      []rootPlanNode `json:"Plans"`
}

// listRows is the number of ids the statement gathers into its array, -1 where
// the plan does not show it.
func (n rootPlanNode) listRows() float64 {
	if strings.HasPrefix(n.Subplan, "InitPlan") {
		return n.ActualRows
	}
	for _, p := range n.Plans {
		if rows := p.listRows(); rows >= 0 {
			return rows
		}
	}
	return -1
}

// rootSessionReads lists how the plan reads context_blocks: the index of each
// scan, "table" for a scan without one.
func (n rootPlanNode) rootSessionReads() (reads []string) {
	switch {
	case n.Index != "":
		reads = append(reads, n.Index)
	case n.Relation == "context_blocks":
		reads = append(reads, "table")
	}
	for _, p := range n.Plans {
		reads = append(reads, p.rootSessionReads()...)
	}
	return reads
}

func rootPlanOf(t *testing.T, cost testdb.PlanCost) rootPlanNode {
	t.Helper()
	var doc []struct {
		Plan rootPlanNode `json:"Plan"`
	}
	if err := json.Unmarshal([]byte(cost.Plan), &doc); err != nil || len(doc) != 1 {
		t.Fatalf("plan: %v", err)
	}
	return doc[0].Plan
}

// rootSessionHold holds every search of rootCases to the bound, and to its two
// ways into the table. A bound alone would not show a scan of the scope's or
// the type's index beside them: a page of such an index holds a thousand
// blocks, and the store of this test is small.
func rootSessionHold(t *testing.T, pool *pgxpool.Pool, session int) {
	t.Helper()
	planners := &rrPlanners{t: t}
	for _, c := range rootCases(session) {
		rootSessionRun(t, pool, planners, c, func(kind, rpc string, cost testdb.PlanCost) {
			t.Logf("%s (rpc %s, %s plan): %d buffers, %.2f ms, bound %d: %s", c.name, rpc, kind, cost.Buffers, cost.ExecMs, rootSessionBound, headPlanChain(t, cost.Plan))
			if cost.Buffers > rootSessionBound {
				t.Errorf("%s (rpc %s, %s plan): %d buffers, more than %d: %s", c.name, rpc, kind, cost.Buffers, rootSessionBound, headPlanChain(t, cost.Plan))
			}
			if reads := rootPlanOf(t, cost).rootSessionReads(); !slices.Equal(reads, []string{"idx_blocks_checkpoint_root", "context_blocks_pkey"}) {
				t.Errorf("%s (rpc %s, %s plan): reads context_blocks by %v, want the index of the sessions and then the primary key: %s", c.name, rpc, kind, reads, headPlanChain(t, cost.Plan))
			}
		})
	}
}

func TestSearchRootSessionCost(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	s := rootStore{sessions: rootSessions, blocks: rootBlocks, tenants: 100, width: 400}
	pool := testdb.SetupSeededTestDB(t, s.key(), s.seed)
	// The premise: the search over the type reads the vectors of every block.
	sql, args := store.SearchBlocksSQLForTest(store.SearchBlocksParams{Query: rootPassage, ReadScopes: []string{rootScope}, Category: rootCategory, Types: []string{"checkpoint"}, Limit: 10, Compact: true})
	ranked := testdb.ExplainCustom(t, (&rrPlanners{t: t}).pool(pool, testdb.DeploymentRandomPageCost, nil), sql, args...)
	t.Logf("the passage in every session: %d buffers, %.0f ms: %s", ranked.Buffers, ranked.ExecMs, headPlanChain(t, ranked.Plan))
	if ranked.Buffers < rootSessions*rootBlocks/10 {
		t.Errorf("premise: the search over the type reads %d buffers, the fixture does not show its cost", ranked.Buffers)
	}
	rootSessionHold(t, pool, rootSessions/2)
}

// TestSearchRootSessionInAStoreOfFewSessions: the planner knows the session ids
// from the rows of idx_blocks_checkpoint_root alone and takes their shares of
// the index for shares of the table. Four sessions beside 100 000 other blocks
// look like a quarter of the store each, and left to the cost the planner read
// every entry of the type's or of the scope's index beside theirs.
func TestSearchRootSessionInAStoreOfFewSessions(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	s := rootStore{sessions: 4, blocks: rootBlocks, others: 100000, width: 400}
	pool := testdb.SetupSeededTestDB(t, s.key(), s.seed)
	rootSessionHold(t, pool, 2)
}

// TestSearchRootSessionBeforeTheStatisticsKnowOne: 20 000 saved blocks came
// after the last ANALYZE of a store of 100 000, which autovacuum repeats only
// after some 10 000 changes, 100 000 in a store of a million. The planner takes
// the type to be next to empty, and as long as the statement named it beside
// the ids it read every block of the type instead of the ids.
func TestSearchRootSessionBeforeTheStatisticsKnowOne(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	s := rootStore{sessions: 400, blocks: rootBlocks, others: 100000, width: 400, stale: true}
	pool := testdb.SetupSeededTestDB(t, s.key(), s.seed)
	rootSessionHold(t, pool, 200)
}

func TestSearchRootSessionMeasure(t *testing.T) {
	stores := os.Getenv("CTX_ROOT_MEASURE")
	if testing.Short() || stores == "" {
		t.Skip("measurement; set CTX_ROOT_MEASURE to <sessions>:<blocks a session>:<tenants>:<other blocks>:<characters a part>, comma separated")
	}
	for _, f := range strings.Split(stores, ",") {
		var s rootStore
		if n, err := fmt.Sscanf(f, "%d:%d:%d:%d:%d", &s.sessions, &s.blocks, &s.tenants, &s.others, &s.width); n != 5 || s.sessions < 4 || s.blocks < 20 {
			t.Fatalf("store %q: %v", f, err)
		}
		start := time.Now()
		pool := testdb.SetupSeededTestDB(t, s.key(), s.seed)
		t.Logf("%s seeded in %s", s.key(), time.Since(start).Round(time.Second))
		planners := &rrPlanners{t: t}
		sql, args := store.SearchBlocksSQLForTest(store.SearchBlocksParams{Query: rootPassage, ReadScopes: []string{rootScope}, Category: rootCategory, Types: []string{"checkpoint"}, Limit: 10, Compact: true})
		ranked := testdb.ExplainCustom(t, planners.pool(pool, testdb.DeploymentRandomPageCost, nil), sql, args...)
		t.Logf("ROOT %s | every session, stored vectors | %d buffers | %.2f ms | %s", s.key(), ranked.Buffers, ranked.ExecMs, headPlanChain(t, ranked.Plan))
		for _, c := range rootCases(s.sessions / 2) {
			c.rows = -1 // they follow the blocks a session holds
			rootSessionRun(t, pool, planners, c, func(kind, rpc string, cost testdb.PlanCost) {
				t.Logf("ROOT %s | %s | rpc %s %s | %d buffers | %.2f ms | cost %.0f | %s", s.key(), c.name, rpc, kind, cost.Buffers, cost.ExecMs, rootPlanOf(t, cost).TotalCost, headPlanChain(t, cost.Plan))
			})
		}
	}
}

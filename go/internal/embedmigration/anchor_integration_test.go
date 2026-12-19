//go:build integration

// Review round 1 of #644: the lookups of anchor.go (FindAnchor,
// FindSharedBlock) — the blocks the space checks send to a row.
//
// Run: `go test -tags=integration ./internal/embedmigration/ -run 'TestFindAnchor|TestFindSharedBlock' -count=1 -v`.
package embedmigration_test

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/pgvector/pgvector-go"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/embedmigration"
	"github.com/GottZ/ctx/internal/testdb"
)

const anchorTestModel = "anchor-test-model"

// insertStoredBlock inserts a live block that carries a migration vector of
// anchorTestModel (and a serving vector), created age ago, and returns its id.
func insertStoredBlock(t *testing.T, pool *pgxpool.Pool, title, sensitivity, scope string, age time.Duration) string {
	t.Helper()
	vec := make([]float32, 1024)
	for i := range vec {
		vec[i] = float32(i%7) * 0.01
	}
	var id string
	if err := pool.QueryRow(context.Background(),
		`INSERT INTO context_blocks (category, title, content, scope, sensitivity, embedding, embed_model,
		                             embedding_next, embed_model_next, created_at, updated_at)
		 VALUES ('learnings', $1, 'content of '||$1, $2, $3, $4, 'anchor-old-model', $4, $5, now() - $6::interval, now())
		 RETURNING id::text`,
		title, scope, sensitivity, pgvector.NewVector(vec), anchorTestModel, age.String()).Scan(&id); err != nil {
		t.Fatalf("insert stored block %s: %v", title, err)
	}
	return id
}

// raceQuerier is the pool with a write committed right before the first
// statement that reads an anchor's text — the moment between the lookup
// that admitted the block and the read of what is sent. match picks that
// statement (FindAnchor's read when empty).
type raceQuerier struct {
	*pgxpool.Pool
	before func(ctx context.Context, args []any)
	match  string
	fired  bool
}

func (q *raceQuerier) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	match := q.match
	if match == "" {
		match = "title, content, embedding_next FROM context_blocks"
	}
	if !q.fired && strings.Contains(sql, match) {
		q.fired = true
		q.before(ctx, args)
	}
	return q.Pool.QueryRow(ctx, sql, args...)
}

// T3: FindAnchor admitted a block on one read and took its text on another;
// a sensitivity raised between the two sent the text with the sensitivity
// of before, above the row's trust. The text and the sensitivity it is
// judged by now come from one read, and a block raised meanwhile is passed
// over for the next one the row may see.
func TestFindAnchorJudgesTheTextItReads(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	raised := insertStoredBlock(t, pool, "anchor-raised", "internal", "shared", 2*time.Hour)
	next := insertStoredBlock(t, pool, "anchor-next", "internal", "shared", time.Hour)
	row := &backends.Backend{Name: "embed-nocred", Trust: backends.TrustNoCredentials}
	q := &raceQuerier{Pool: pool, before: func(ctx context.Context, _ []any) {
		if _, err := pool.Exec(ctx, `UPDATE context_blocks SET sensitivity = 'credentials' WHERE id = $1::uuid`, raised); err != nil {
			t.Errorf("raise the sensitivity: %v", err)
		}
	}}
	a, err := embedmigration.FindAnchor(ctx, q, anchorTestModel, true, row, nil, nil)
	if err != nil {
		t.Fatalf("FindAnchor: %v", err)
	}
	if !q.fired {
		t.Fatal("precondition: the raise did not run before the text was read")
	}
	if a == nil {
		t.Fatalf("anchor = nil, want %s (the next block the row may see)", next)
	}
	if a.BlockID == raised {
		t.Fatalf("anchor = %s with required %q: its text was read at sensitivity credentials, which %s's trust %q does not admit",
			raised, a.Required, row.Name, row.Trust)
	}
	if a.BlockID != next || a.Required != backends.SensInternal {
		t.Errorf("anchor = %s at %q, want %s at internal", a.BlockID, a.Required, next)
	}
}

// floorTestScope's blocks rise to credentials under floorTest.
const floorTestScope = "floored"

func floorTest(s backends.Sensitivity, scope string) backends.Sensitivity {
	if scope == floorTestScope {
		return backends.SensCredentials
	}
	return s
}

// T2: the lookups read the 32 oldest candidates the trust admits before
// the scope floor and stopped there. When those are in a scope whose floor
// the row's trust does not admit, a block it may see behind them was never
// reached — in the window and in the whole table, which read the same 32
// again — and the row's check paused after 20 cycles though one exists.
func TestFindAnchorGoesOnPastTheBlocksAFloorRejects(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	const behind = 40
	for i := range behind {
		insertStoredBlock(t, pool, fmt.Sprintf("floored-%02d", i), "public", floorTestScope, time.Duration(1000-i)*time.Minute)
	}
	admitted := insertStoredBlock(t, pool, "admitted", "public", "shared", time.Minute)
	pub := &backends.Backend{Name: "embed-public", Trust: backends.TrustPublic}
	other := &backends.Backend{Name: "embed-public-2", Trust: backends.TrustPublic}
	for _, whole := range []bool{false, true} {
		a, err := embedmigration.FindAnchor(ctx, pool, anchorTestModel, whole, pub, floorTest, nil)
		if err != nil {
			t.Fatalf("FindAnchor(whole=%t): %v", whole, err)
		}
		if a == nil || a.BlockID != admitted {
			t.Errorf("FindAnchor(whole=%t) = %v, want %s behind %d blocks the floor rejects", whole, a, admitted, behind)
		}
	}
	blk, err := embedmigration.FindSharedBlock(ctx, pool, pub, other, floorTest)
	if err != nil {
		t.Fatalf("FindSharedBlock: %v", err)
	}
	if blk == nil || blk.BlockID != admitted {
		t.Errorf("FindSharedBlock = %v, want %s behind %d blocks the floor rejects", blk, admitted, behind)
	}
}

// Issue #650 point 7: the reads of the text took a block that grew between
// the lookup and the read — the lookup holds a block to 8 192 bytes of title
// and content, the read did not. An edit keeps the serving vector (stale)
// while indexes stand, so the shared block's read returned the larger text,
// and a row whose context the stored block fits failed the check on it.
// Both reads apply the limit again and pass such a block over.
func TestTheAnchorReadsHoldTheSizeTheLookupHeld(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	full := &backends.Backend{Name: "embed-full", Trust: backends.TrustFull}
	other := &backends.Backend{Name: "embed-full-2", Trust: backends.TrustFull}
	grow := func(id string) func(context.Context, []any) {
		return func(ctx context.Context, _ []any) {
			if _, err := pool.Exec(ctx, `UPDATE context_blocks SET content = repeat('x', 9000) WHERE id = $1::uuid`, id); err != nil {
				t.Errorf("grow the block: %v", err)
			}
		}
	}

	t.Run("shared_block", func(t *testing.T) {
		grown := insertStoredBlock(t, pool, "shared-grown", "internal", "shared", 4*time.Hour)
		next := insertStoredBlock(t, pool, "shared-next", "internal", "shared", 3*time.Hour)
		q := &raceQuerier{Pool: pool, match: "title, content FROM context_blocks WHERE id", before: grow(grown)}
		blk, err := embedmigration.FindSharedBlock(ctx, q, full, other, nil)
		if err != nil {
			t.Fatalf("FindSharedBlock: %v", err)
		}
		if !q.fired {
			t.Fatal("precondition: the block did not grow before its text was read")
		}
		if blk == nil || blk.BlockID != next {
			got := "nil"
			if blk != nil {
				got = fmt.Sprintf("%s (%d bytes of text)", blk.BlockID, len(blk.Text))
			}
			t.Fatalf("shared block = %s, want %s (the next block within the limit)", got, next)
		}
	})

	t.Run("anchor", func(t *testing.T) {
		grown := insertStoredBlock(t, pool, "anchor-grown", "internal", "shared", 2*time.Hour)
		next := insertStoredBlock(t, pool, "anchor-next-small", "internal", "shared", time.Hour)
		// The lookup must see these two first: the blocks of the subtest
		// before are older, so it leaves them out.
		exclude := []string{}
		rows, err := pool.Query(ctx, `SELECT id::text FROM context_blocks WHERE id <> ALL($1::uuid[])`, []string{grown, next})
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				t.Fatal(err)
			}
			exclude = append(exclude, id)
		}
		rows.Close()
		q := &raceQuerier{Pool: pool, before: grow(grown)}
		a, err := embedmigration.FindAnchor(ctx, q, anchorTestModel, true, full, nil, exclude)
		if err != nil {
			t.Fatalf("FindAnchor: %v", err)
		}
		if !q.fired {
			t.Fatal("precondition: the block did not grow before its text was read")
		}
		if a == nil || a.BlockID != next {
			got := "nil"
			if a != nil {
				got = fmt.Sprintf("%s (%d bytes of text)", a.BlockID, len(a.Text))
			}
			t.Fatalf("anchor = %s, want %s (the next block within the limit)", got, next)
		}
	})
}

// #680 layer 3: the block a space check sends carries its scope, read with
// its text, so the call archive's row of the check names the block's scope.
func TestTheAnchorReadsNameTheBlocksScope(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	id := insertStoredBlock(t, pool, "anchor-scoped", "internal", "anchor-scope-x", time.Hour)
	full := &backends.Backend{Name: "embed-full", Trust: backends.TrustFull}
	other := &backends.Backend{Name: "embed-full-2", Trust: backends.TrustFull}
	a, err := embedmigration.FindAnchor(ctx, pool, anchorTestModel, true, full, nil, nil)
	if err != nil || a == nil || a.BlockID != id || a.Scope != "anchor-scope-x" {
		t.Errorf("FindAnchor = %+v, %v; want block %s in scope anchor-scope-x", a, err, id)
	}
	blk, err := embedmigration.FindSharedBlock(ctx, pool, full, other, nil)
	if err != nil || blk == nil || blk.BlockID != id || blk.Scope != "anchor-scope-x" {
		t.Errorf("FindSharedBlock = %+v, %v; want block %s in scope anchor-scope-x", blk, err, id)
	}
}

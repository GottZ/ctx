//go:build integration

package store_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// TestNextIssueNumber: the number of the next issue over the numbers a scope
// holds (nextLocalSeq). One at the top of the range, where the highest has no
// successor, is what a caller wrote before the key was ctx's, or what ctx
// counted up from one.
func TestNextIssueNumber(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	const top = 2147483647
	for i, c := range []struct {
		held  []float64
		want  int64
		taken []int64 // numbers whose title another block has
	}{
		{want: 1},
		{held: []float64{1, 2, 3}, want: 4},
		{held: []float64{1, 7}, want: 8},
		{held: []float64{top - 1}, want: top},
		{held: []float64{top}, want: 1},
		{held: []float64{1, 2, top}, want: 3},
		{held: []float64{1, 2, 2, top}, want: 3},
		{held: []float64{1, 2, 9, top - 2, top - 1, top}, want: 10},
		{held: []float64{1, 2, top + 1}, want: 3},
		{held: []float64{-4}, want: 1},
		{held: []float64{1, 7.5}, want: 2},
		{held: []float64{1}, want: 4, taken: []int64{2, 3}},
		{held: []float64{1, top - 2, top}, want: 3, taken: []int64{top - 1, 2}},
	} {
		scope := fmt.Sprintf("nin-%d", i)
		for _, n := range c.held {
			if _, err := pool.Exec(ctx, `INSERT INTO context_blocks (category, title, content, scope, type_name, metadata, is_archived)
				VALUES ('issue', 'held', 'x', $2, 'issue', jsonb_build_object('local_seq', $1::float8), true)`, n, scope); err != nil {
				t.Fatal(err)
			}
		}
		for _, n := range c.taken {
			if _, err := pool.Exec(ctx, `INSERT INTO context_blocks (category, title, content, scope) VALUES ('issue', '#L' || $1::bigint || ' next', 'x', $2)`, n, scope); err != nil {
				t.Fatal(err)
			}
		}
		var b *store.Block
		err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) (err error) {
			b, err = store.InsertIssueBlock(ctx, tx, store.IssueFields{Scope: scope, Title: "next", Content: "x"}, []string{scope})
			return err
		})
		if err != nil {
			t.Errorf("over %v beside %v: %v", c.held, c.taken, err)
			continue
		}
		if b.Title != fmt.Sprintf("#L%d next", c.want) || b.Metadata["local_seq"] != float64(c.want) {
			t.Errorf("over %v beside %v the next issue is %q with %v, want number %d", c.held, c.taken, b.Title, b.Metadata, c.want)
		}
	}
}

// TestNextIssueNumberBelowTheTopReadsTheScopeOnce: with a number at the top of
// a scope of many issues the gap below it is found in one pass over them. A
// comparison of every number with every other took 40 s at this size.
func TestNextIssueNumberBelowTheTopReadsTheScopeOnce(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	const many = 20_000
	if _, err := pool.Exec(ctx, `INSERT INTO context_blocks (category, title, content, scope, type_name, metadata, is_archived)
		SELECT 'issue', 'held', 'x', 'nin', 'issue', jsonb_build_object('local_seq', CASE WHEN n > $1 THEN 2147483647 ELSE n END), true
		  FROM generate_series(1, $1::int + 1) AS n`, many); err != nil {
		t.Fatal(err)
	}
	var b *store.Block
	if err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) (err error) {
		if _, err := tx.Exec(ctx, `SET LOCAL statement_timeout = '8s'`); err != nil {
			return err
		}
		b, err = store.InsertIssueBlock(ctx, tx, store.IssueFields{Scope: "nin", Title: "next", Content: "x"}, []string{"nin"})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if want := fmt.Sprintf("#L%d next", many+1); b.Title != want {
		t.Errorf("the next issue is %q, want %q", b.Title, want)
	}
}

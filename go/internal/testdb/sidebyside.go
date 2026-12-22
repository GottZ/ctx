//go:build integration

package testdb

import (
	"context"
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/sync/errgroup"
)

// Statement is one statement of ExecSideBySide.
type Statement struct {
	SQL  string
	Args []any
}

// ExecSideBySide runs the INSERTs of a large seed at the same time, each on a
// connection of its own (as many at once as the pool has), and fails the test
// when one fails. A row of context_blocks costs its triggers and close to
// fifty indexes, all of it in the one backend that inserts it, so a seed of
// several INSERTs one after the other leaves every other core idle. The rows
// are the same either way; their order in the heap is not, so a test that
// reads physical order must not seed with this.
func ExecSideBySide(t *testing.T, pool *pgxpool.Pool, stmts []Statement) {
	t.Helper()
	var g errgroup.Group
	for _, s := range stmts {
		g.Go(func() error {
			if _, err := pool.Exec(context.Background(), s.SQL, s.Args...); err != nil {
				return fmt.Errorf("statement with the arguments %v: %w", s.Args, err)
			}
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		t.Fatalf("testdb: side by side: %v", err)
	}
}

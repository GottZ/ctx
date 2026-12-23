//go:build integration

// Issue #509, migration 213: a pull locks the block and its mapping and then
// writes the block, whose trigger takes the lock of the project's mappings
// (trg_block_sync_ahead). It has that lock before the mapping, or it met whoever
// writes all mappings of the project in a deadlock.
//
//	go test -tags=integration ./internal/forge/ -run TestPullBesideAProjectsMappings -count=1 -v
package forge

import (
	"context"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

func TestPullBesideAProjectsMappings(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	proj := seedIFProject(t, pool, "m213pull")
	issue, comment := i452Pulled(t, pool, proj, true)
	a := applierWithRegistry(pool)
	for _, c := range []struct {
		name, block string
		pull        func(body string) (ApplyResult, error)
	}{
		{"an issue", issue, func(body string) (ApplyResult, error) {
			return a.ApplyIssues(ctx, proj, []IssueRemote{{Number: 5, Title: "Crane", Body: body, State: "open", UpdatedAt: time.Now().UTC()}})
		}},
		{"a comment", comment, func(body string) (ApplyResult, error) {
			return a.ApplyComments(ctx, proj, []CommentRemote{{ID: 700, IssueNumber: 5, Body: body, UpdatedAt: time.Now().UTC()}})
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			if _, err := pool.Exec(ctx, `UPDATE context_project_sync_map SET forge_updated_at = to_timestamp(1)`); err != nil { // for the reset to drop
				t.Fatal(err)
			}
			watch := testdb.NewLockWatcher(t, pool)
			reset, err := pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = reset.Rollback(ctx) }()
			// Where a reset stands between its lock and its first mapping.
			if _, err := reset.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('ctx:sync-map'), hashtext($1::uuid::text))`, proj.ID); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() { _, err := c.pull("edited on the forge"); done <- err }()
			watch.Wait(t, 1)
			if _, _, _, err := store.ResetForgeStamps(ctx, reset, proj.ID, proj.Scope, ""); err != nil {
				t.Fatalf("the reset: %v", err)
			}
			if err := reset.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			if err := <-done; err != nil {
				t.Fatalf("the pull: %v", err)
			}
			if b := getBlock(t, pool, proj.Scope, c.block); b.Content != "edited on the forge" {
				t.Errorf("the block holds %q after the pull", b.Content)
			}
		})
	}
}

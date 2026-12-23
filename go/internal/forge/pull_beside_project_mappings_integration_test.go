//go:build integration

// Issue #509, migration 213: a pull locks the block and its mapping and then
// writes both, the mapping twice, once by the block's trigger. It has the project
// row and the lock of the project's mappings before the mapping
// (store.LockSyncMap), or it met whoever has one of them and waits for the other
// in a deadlock.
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
	a := applierWithRegistry(pool)
	resolver := NewResolver(pool, nil)
	for i, w := range []struct {
		name  string
		write func(p store.ProjectRow) error
	}{
		{"a stamp reset", func(p store.ProjectRow) error {
			_, err := resolver.ResetStamps(ctx, p, "", store.APIStamp("", "m213"))
			return err
		}},
		{"another repository", func(p store.ProjectRow) error {
			_, _, err := store.UpdateProject(ctx, pool, p.ID, nil, lockOrderForge(lockOrderB), store.ForgeHistoryNew)
			return err
		}},
		{"the project's delete", func(p store.ProjectRow) error {
			_, err := store.DeleteProject(ctx, pool, p.ID)
			return err
		}},
	} {
		for _, kind := range []string{"issue", "comment"} {
			t.Run(w.name+", "+kind, func(t *testing.T) {
				p := lockOrderProject(t, pool, "m213pull"+string(rune('a'+i))+kind[:1])
				issue, comment := i452Pulled(t, pool, p, true)
				block := issue
				pull := func() (ApplyResult, error) {
					return a.ApplyIssues(ctx, p, []IssueRemote{{Number: 5, Title: "Crane", Body: "edited on the forge", State: "open", UpdatedAt: time.Now().UTC()}})
				}
				if kind == "comment" {
					block = comment
					pull = func() (ApplyResult, error) {
						return a.ApplyComments(ctx, p, []CommentRemote{{ID: 700, IssueNumber: 5, Body: "edited on the forge", UpdatedAt: time.Now().UTC()}})
					}
				}
				watch := testdb.NewLockWatcher(t, pool)
				// The pull stands at its mapping with everything it took before.
				held, err := pool.Begin(ctx)
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = held.Rollback(ctx) }()
				if _, err := held.Exec(ctx, `SELECT 1 FROM context_project_sync_map WHERE block_id = $1::uuid FOR NO KEY UPDATE`, block); err != nil {
					t.Fatal(err)
				}
				pulled, wrote := make(chan error, 1), make(chan error, 1)
				go func() { _, err := pull(); pulled <- err }()
				watch.Wait(t, 1)
				go func() { wrote <- w.write(p) }()
				watch.Wait(t, 2)
				if err := held.Rollback(ctx); err != nil {
					t.Fatal(err)
				}
				if err := within(t, "the pull", pulled); err != nil {
					t.Errorf("the pull: %v", err)
				}
				if err := within(t, w.name, wrote); err != nil {
					t.Errorf("%s: %v", w.name, err)
				}
				// A pull that a deadlock ended says so in its result alone.
				if b := getBlock(t, pool, p.Scope, block); b.Content != "edited on the forge" {
					t.Errorf("the block holds %q after the pull", b.Content)
				}
			})
		}
	}
}

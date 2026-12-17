//go:build integration

// The serving space of the vector write (harrier W1d), at the store: a vector
// reaches context_blocks.embedding only under the model the serving column
// holds once a re-embed migration exists (embedmigration.ServingModel), read
// under a lock that orders the write against a confirm's or a rollback's swap
// — a swap that commits while the write waits is seen, a swap that starts
// after the write's lock waits for it and moves the vector with the column.
// Without a migration nothing changes. These cases use the seeding form
// StoreEmbedding(model): the vector of a row without an equivalence proof.
//
//	go test -tags=integration ./internal/store/ -run TestServingSpaceWindow -count=1 -v
package store_test

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

const (
	w1dFrom = "w1d-from"
	w1dTo   = "w1d-to"
)

func w1dVec() []float32 {
	v := make([]float32, 1024)
	for i := range v {
		v[i] = float32(i%5) - 2
	}
	return v
}

// w1dWaitForLock waits until a statement of another session waits for a
// lock.
func w1dWaitForLock(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		var n int
		if err := pool.QueryRow(context.Background(),
			`SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'`).Scan(&n); err != nil {
			t.Fatalf("lock probe: %v", err)
		}
		if n > 0 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("no session waited for a lock within 10 s")
}

type w1dFixture struct {
	t    *testing.T
	pool *pgxpool.Pool
}

func (f w1dFixture) reset() {
	f.t.Helper()
	for _, sql := range []string{`DELETE FROM context_embed_failures`, `DELETE FROM context_embed_migrations`, `DELETE FROM context_blocks`} {
		if _, err := f.pool.Exec(context.Background(), sql); err != nil {
			f.t.Fatalf("reset (%s): %v", sql, err)
		}
	}
	for _, m := range []string{w1dFrom, w1dTo} {
		if _, err := f.pool.Exec(context.Background(),
			`INSERT INTO context_embed_models (model_key, family, native_dims, stored_dims)
			 VALUES ($1, 'w1d', 1024, 1024) ON CONFLICT (model_key) DO NOTHING`, m); err != nil {
			f.t.Fatalf("seed model %s: %v", m, err)
		}
	}
}

func (f w1dFixture) migration(status string) string {
	f.t.Helper()
	var id string
	if err := f.pool.QueryRow(context.Background(),
		`INSERT INTO context_embed_migrations (from_model, to_model, to_backend, status, started_at, verify_started_at)
		 VALUES ($1, $2, 'w1d-backend', $3, now(), now()) RETURNING id::text`, w1dFrom, w1dTo, status).Scan(&id); err != nil {
		f.t.Fatalf("seed migration %s: %v", status, err)
	}
	return id
}

func (f w1dFixture) block(title string) string {
	f.t.Helper()
	b, err := store.UpsertBlock(context.Background(), f.pool, "learnings", title, "the text of "+title, nil, nil,
		"private", true, store.SensitivityWrite{}, "knowledge")
	if err != nil {
		f.t.Fatalf("seed block: %v", err)
	}
	return b.ID
}

// label is the model label of the block's serving vector, "" without one.
func (f w1dFixture) label(id string) string {
	f.t.Helper()
	var m *string
	if err := f.pool.QueryRow(context.Background(),
		`SELECT CASE WHEN embedding IS NOT NULL THEN embed_model END FROM context_blocks WHERE id = $1::uuid`, id).Scan(&m); err != nil {
		f.t.Fatalf("read label: %v", err)
	}
	if m == nil {
		return ""
	}
	return *m
}

// swap commits what a confirm (to "done") or a rollback (to "rolled_back")
// does to what the serving check reads, under the swap's lock on
// context_blocks; release blocks it after the lock until the caller lets it
// commit.
func (f w1dFixture) swap(id, status string, release <-chan struct{}) <-chan error {
	done := make(chan error, 1)
	go func() {
		ctx := context.Background()
		tx, err := f.pool.Begin(ctx)
		if err != nil {
			done <- err
			return
		}
		defer func() { _ = tx.Rollback(ctx) }()
		if _, err := tx.Exec(ctx, `LOCK TABLE context_blocks IN ACCESS EXCLUSIVE MODE`); err != nil {
			done <- err
			return
		}
		if _, err := tx.Exec(ctx, `UPDATE context_embed_migrations SET status = $2 WHERE id = $1::uuid`, id, status); err != nil {
			done <- err
			return
		}
		if release != nil {
			<-release
		}
		done <- tx.Commit(ctx)
	}()
	return done
}

func TestServingSpaceWindow_Integration(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	f := w1dFixture{t: t, pool: pool}

	t.Run("no_migration_any_model", func(t *testing.T) {
		f.reset()
		id := f.block("w1d no migration")
		if err := store.StoreEmbedding(ctx, pool, id, "whatever-model", w1dVec()); err != nil {
			t.Fatalf("without a migration a write is refused: %v", err)
		}
		if got := f.label(id); got != "whatever-model" {
			t.Fatalf("label = %q, want whatever-model", got)
		}
	})

	// The column holds from_model before the confirm and after a rollback or
	// an abort, to_model once the migration is done.
	for _, tc := range []struct{ status, serving, other string }{
		{"running", w1dFrom, w1dTo},
		{"verifying", w1dFrom, w1dTo},
		{"done", w1dTo, w1dFrom},
		{"rolled_back", w1dFrom, w1dTo},
		{"aborted", w1dFrom, w1dTo},
	} {
		t.Run(tc.status, func(t *testing.T) {
			f.reset()
			f.migration(tc.status)
			id := f.block("w1d " + tc.status)
			err := store.StoreEmbedding(ctx, pool, id, tc.other, w1dVec())
			if got := f.label(id); got != "" || err == nil {
				t.Fatalf("migration %s: a vector of %q was written (label %q, err %v), but the serving column holds %q",
					tc.status, tc.other, got, err, tc.serving)
			}
			if err := store.StoreEmbedding(ctx, pool, id, tc.serving, w1dVec()); err != nil {
				t.Fatalf("migration %s: the serving model's vector was refused: %v", tc.status, err)
			}
			if got := f.label(id); got != tc.serving {
				t.Fatalf("label = %q, want %q", got, tc.serving)
			}
		})
	}

	// The swap holds context_blocks when the write arrives (the write chose
	// its model before the swap): the write waits and then sees the commit.
	for _, tc := range []struct{ name, before, after, stale string }{
		{"confirm_commits_while_the_write_waits", "verifying", "done", w1dFrom},
		{"rollback_commits_while_the_write_waits", "done", "rolled_back", w1dTo},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f.reset()
			mig := f.migration(tc.before)
			id := f.block("w1d " + tc.name)
			release := make(chan struct{})
			// The release is registered before the probes (issue #653, point
			// 4): a probe that fails ends the subtest before the release
			// below, and the held swap would keep context_blocks locked —
			// the next subtest's reset waited for it until the test timed out.
			letGo := sync.OnceFunc(func() { close(release) })
			t.Cleanup(letGo)
			swapped := f.swap(mig, tc.after, release)
			w1dWaitForSwapLock(t, pool)
			wrote := make(chan error, 1)
			go func() { wrote <- store.StoreEmbedding(context.Background(), pool, id, tc.stale, w1dVec()) }()
			w1dWaitForLock(t, pool)
			letGo()
			if err := <-swapped; err != nil {
				t.Fatalf("swap: %v", err)
			}
			err := <-wrote
			if got := f.label(id); got != "" || err == nil {
				t.Fatalf("the write of %q that waited for the swap to %s landed (label %q, err %v) — it chose its model before the swap and wrote after it",
					tc.stale, tc.after, got, err)
			}
		})
	}

	// The write holds its lock first: the swap waits for its commit, and the
	// vector is written for the column of before the swap (the real swap
	// renames it away with that column).
	t.Run("write_before_the_swap_is_ordered_ahead_of_it", func(t *testing.T) {
		f.reset()
		mig := f.migration("verifying")
		id := f.block("w1d write first")
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		if err := store.StoreEmbedding(ctx, tx, id, w1dFrom, w1dVec()); err != nil {
			t.Fatalf("write before the swap: %v", err)
		}
		swapped := f.swap(mig, "done", nil)
		w1dWaitForLock(t, pool)
		select {
		case err := <-swapped:
			t.Fatalf("the swap committed while the write held context_blocks (err %v)", err)
		default:
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatalf("commit the write: %v", err)
		}
		if err := <-swapped; err != nil {
			t.Fatalf("swap after the write: %v", err)
		}
		if got := f.label(id); got != w1dFrom {
			t.Fatalf("label = %q, want %q (written before the swap)", got, w1dFrom)
		}
	})
}

// w1dWaitForSwapLock waits until a session holds ACCESS EXCLUSIVE on
// context_blocks.
func w1dWaitForSwapLock(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		var held bool
		if err := pool.QueryRow(context.Background(),
			`SELECT EXISTS (SELECT 1 FROM pg_locks WHERE relation = 'context_blocks'::regclass
			                  AND mode = 'AccessExclusiveLock' AND granted)`).Scan(&held); err != nil {
			t.Fatalf("swap lock probe: %v", err)
		}
		if held {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("the swap did not take its lock within 10 s")
}
